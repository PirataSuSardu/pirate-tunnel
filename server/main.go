package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"
)

const version = "1.7.2"

func main() {
	dir := flag.String("dir", "/data/adb/piratetunnel", "data directory")
	resetAdmin := flag.Bool("reset-admin", false, "set a new random admin password and print it")
	showVer := flag.Bool("version", false, "print version")
	flag.Parse()
	if *showVer {
		fmt.Println("piratetunnel", version)
		return
	}
	os.MkdirAll(*dir, 0700)
	// Android keeps CA certs outside Go's default search paths
	if os.Getenv("SSL_CERT_DIR") == "" {
		os.Setenv("SSL_CERT_DIR", "/apex/com.android.conscrypt/cacerts:/system/etc/security/cacerts:/etc/ssl/certs")
	}
	signal.Ignore(syscall.SIGHUP)
	// keep the panel small: soft memory cap + more frequent GC
	debug.SetMemoryLimit(48 << 20)
	debug.SetGCPercent(50)
	setTimezone()
	store, err := LoadStore(*dir)
	if err != nil {
		log.Fatal(err)
	}
	if *resetAdmin {
		pw := randomPassword(16)
		c, err := store.Update(func(c *Config) error { c.Admin.SetPassword(pw); return nil })
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("admin user: %s\nnew password: %s\n(restart the panel to log out old sessions)\n", c.Admin.Username, pw)
		return
	}

	lf, err := os.OpenFile(filepath.Join(*dir, "panel.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err == nil {
		if st, _ := lf.Stat(); st != nil && st.Size() > 5<<20 {
			lf.Truncate(0)
		}
		log.SetOutput(lf)
	}
	log.Printf("PirateTunnel %s starting (root=%v)", version, isRoot)
	pidFile := filepath.Join(*dir, "piratetunnel.pid")
	os.WriteFile(pidFile, []byte(fmt.Sprint(os.Getpid())), 0644)
	defer os.Remove(pidFile)

	dns := &DNS{}
	dns.Set([]string{"1.1.1.1:53", "8.8.8.8:53"})
	mgr := NewManager(store, dns)
	alert := NewAlerter(store, mgr)
	mgr.OnError = alert.OnProxyError
	mon := NewMonitor(mgr, dns, store)
	mon.dir = *dir
	mon.OnSample = alert.OnSample

	cfg := store.Get()
	setWakeLock(cfg.Settings.KeepAwake)
	mon.collect(true) // get Wi-Fi DNS before starting proxies
	mgr.loadUsage(*dir)
	mgr.Apply(cfg)
	mgr.onBattery = func() bool { s := mon.Current(); return s.Plugged == "" && s.BattLevel > 0 }
	go mon.Run()
	maint := NewMaintainer(*dir, store, mon, mgr, alert)
	go maint.Run()

	tg := NewTelegram(store, mgr)
	alert.TG = tg
	speed := NewSpeedTest(*dir, mgr, mon, store)
	tg.mon, tg.speed = mon, speed
	rep := NewReporter(*dir, store, mon, mgr, speed, alert)
	tg.rep = rep
	go tg.Run()
	go rep.Run()
	go mgr.RunUsage(*dir, alert.emit)
	go mgr.RunSelfCheck(alert.emit, rep.NoteSelfCheck)
	upd := NewUpdater(mgr, alert)
	go upd.Run()
	go func() { // tell the owner when the phone itself has rebooted
		time.Sleep(45 * time.Second)
		if b, err := os.ReadFile("/proc/uptime"); err == nil {
			var up float64
			fmt.Sscan(string(b), &up)
			if up > 0 && up < 15*60 {
				rep.NoteRestart()
				alert.emit("info", "Phone restarted", fmt.Sprintf("PirateTunnel %s is running again (phone up for %d min)", version, int(up/60)))
			}
		}
	}()
	frida := NewFrida(*dir, store, mgr, alert)
	go frida.Run()
	web := &Web{dir: *dir, store: store, mgr: mgr, mon: mon, alert: alert, speed: speed, maint: maint, tg: tg, frida: frida, upd: upd, rep: rep,
		sessions: map[string]time.Time{}, fails: map[string]*failRec{}}
	if err := web.Start(cfg.Settings.PanelPort); err != nil {
		log.Fatalf("panel: %v", err)
	}
	alert.emit("info", "Started", fmt.Sprintf("Panel %s started", version))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	log.Printf("shutting down")
	setWakeLock(false)
}
