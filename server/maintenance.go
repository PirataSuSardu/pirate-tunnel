package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Android has no zoneinfo Go can read
)

const chargerDir = "/sys/devices/platform/google,charger/"

type Maintenance struct {
	// battery care
	ChargeLimit bool    `json:"charge_limit"`
	ChargeStop  int     `json:"charge_stop"`
	ChargeStart int     `json:"charge_start"`
	HeatPause   bool    `json:"heat_pause"`
	HeatPauseAt float64 `json:"heat_pause_at"`
	HeatResume  float64 `json:"heat_resume"`
	// cleanup
	DailyCleanup bool `json:"daily_cleanup"`
	CleanupHour  int  `json:"cleanup_hour"`
	// connectivity
	WifiWatchdog     bool `json:"wifi_watchdog"`
	RebootOnWifiFail bool `json:"reboot_on_wifi_fail"`
	// scheduled reboot
	WeeklyReboot bool `json:"weekly_reboot"`
	RebootDay    int  `json:"reboot_day"` // 0=Sunday
	RebootHour   int  `json:"reboot_hour"`
	// power saving / safety (applied when switched on)
	BlockOTA          bool `json:"block_ota"`
	DisableBluetooth  bool `json:"disable_bluetooth"`
	DisableNFC        bool `json:"disable_nfc"`
	DisableLocation   bool `json:"disable_location"`
	DisableMobileData bool `json:"disable_mobile_data"`
	// lean mode
	LeanAnimations bool `json:"lean_animations"`
	LeanScreen     bool `json:"lean_screen"`
	EcoCPU         bool `json:"eco_cpu"`
	KillBackground bool `json:"kill_background"`
}

func defaultMaintenance() Maintenance {
	return Maintenance{
		ChargeLimit: true, ChargeStop: 60, ChargeStart: 50,
		HeatPause: true, HeatPauseAt: 42, HeatResume: 38,
		DailyCleanup: true, CleanupHour: 4,
		WifiWatchdog: true,
		RebootDay:    0, RebootHour: 5,
		BlockOTA: true,
	}
}

type MaintStatus struct {
	ChargeSupported bool   `json:"charge_supported"`
	ChargeStopNow   int    `json:"charge_stop_now"`
	ChargeStartNow  int    `json:"charge_start_now"`
	HeatPaused      bool   `json:"heat_paused"`
	LastCleanup     int64  `json:"last_cleanup"`
	LastCleanupMsg  string `json:"last_cleanup_msg"`
	NetOK           bool   `json:"net_ok"`
	NetFailSince    int64  `json:"net_fail_since"`
	WifiReconnects  int    `json:"wifi_reconnects"`
	LastReboot      int64  `json:"last_reboot"`
	Timezone        string `json:"timezone"`
	NextCleanup     int64  `json:"next_cleanup"`
	NextReboot      int64  `json:"next_reboot"`
}

type Maintainer struct {
	mu             sync.Mutex
	st             MaintStatus
	store          *Store
	mon            *Monitor
	mgr            *Manager
	alert          *Alerter
	dir            string
	lastCleanDay   string
	lastRebootDay  string
	reconnectAt    []time.Time
	ecoApplied     bool
	outageRebooted bool
}

func NewMaintainer(dir string, store *Store, mon *Monitor, mgr *Manager, alert *Alerter) *Maintainer {
	m := &Maintainer{dir: dir, store: store, mon: mon, mgr: mgr, alert: alert}
	_, err := os.Stat(chargerDir + "charge_stop_level")
	m.st.ChargeSupported = err == nil
	m.st.NetOK = true
	if b, err := os.ReadFile(dir + "/maint_state"); err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 1 {
			m.lastCleanDay = f[0]
		}
		if len(f) >= 2 {
			m.lastRebootDay = f[1]
		}
	}
	// an outage that was still going on when the phone restarted
	if b, err := os.ReadFile(dir + "/outage-since"); err == nil {
		if t, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && t > 0 {
			m.st.NetOK = false
			m.st.NetFailSince = t
			m.outageRebooted = true
		}
	}
	return m
}

func (m *Maintainer) Status() MaintStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.st
	s.ChargeStopNow, s.ChargeStartNow = readInt(chargerDir+"charge_stop_level"), readInt(chargerDir+"charge_start_level")
	s.Timezone = time.Local.String()
	c := m.store.Get().Maintenance
	if c.DailyCleanup {
		s.NextCleanup = nextAt(-1, c.CleanupHour).Unix()
	}
	if c.WeeklyReboot {
		s.NextReboot = nextAt(c.RebootDay, c.RebootHour).Unix()
	}
	return s
}

func nextAt(weekday, hour int) time.Time {
	now := time.Now()
	t := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, time.Local)
	for !t.After(now) || (weekday >= 0 && int(t.Weekday()) != weekday) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

func readInt(p string) int {
	b, err := os.ReadFile(p)
	if err != nil {
		return -1
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func writeInt(p string, v int) error {
	return os.WriteFile(p, []byte(strconv.Itoa(v)), 0644)
}

// setTimezone makes time.Local follow the phone's timezone.
func setTimezone() {
	tz := strings.TrimSpace(run("getprop", "persist.sys.timezone"))
	if tz == "" {
		return
	}
	if loc, err := time.LoadLocation(tz); err == nil {
		time.Local = loc
	}
}

func (m *Maintainer) saveState() {
	os.WriteFile(m.dir+"/maint_state", []byte(m.lastCleanDay+" "+m.lastRebootDay+"\n"), 0600)
}

// Apply pushes settings to the system (called at start and on every change).
func (m *Maintainer) Apply() {
	c := m.store.Get().Maintenance
	m.applyCharge(c, false)
	applyLean(c)
	if c.BlockOTA {
		run("settings", "put", "global", "ota_disable_automatic_update", "1")
	}
	if c.DisableBluetooth {
		run("cmd", "bluetooth_manager", "disable")
	}
	if c.DisableNFC {
		run("svc", "nfc", "disable")
	}
	if c.DisableLocation {
		run("settings", "put", "secure", "location_mode", "0")
	}
	if c.DisableMobileData {
		run("svc", "data", "disable")
	}
}

// applyCharge sets the charge window; when paused for heat, stops charging at the current level.
func (m *Maintainer) applyCharge(c Maintenance, paused bool) {
	if !m.st.ChargeSupported {
		return
	}
	stop, start := 100, 0
	if c.ChargeLimit {
		stop, start = c.ChargeStop, c.ChargeStart
	}
	if paused {
		lvl := m.mon.Current().BattLevel
		if lvl > 0 && lvl < stop {
			stop = lvl
		}
		if start >= stop {
			start = stop - 5
		}
	}
	if start < 0 {
		start = 0
	}
	if readInt(chargerDir+"charge_stop_level") == stop && readInt(chargerDir+"charge_start_level") == start {
		return
	}
	// order matters: keep start < stop at every step
	writeInt(chargerDir+"charge_start_level", 0)
	writeInt(chargerDir+"charge_stop_level", stop)
	writeInt(chargerDir+"charge_start_level", start)
	log.Printf("charging window set: start %d%% stop %d%% (heat pause %v)", start, stop, paused)
}

func (m *Maintainer) Run() {
	if !isRoot {
		return // charge control, cleanup and watchdog need root
	}
	m.Apply()
	t := time.NewTicker(time.Minute)
	for {
		m.tick()
		<-t.C
	}
}

func (m *Maintainer) tick() {
	c := m.store.Get().Maintenance
	s := m.mon.Current()
	now := time.Now()

	// heat pause
	m.mu.Lock()
	paused := m.st.HeatPaused
	m.mu.Unlock()
	if c.HeatPause && s.BattTemp > 0 {
		if !paused && s.BattTemp >= c.HeatPauseAt {
			paused = true
			m.alert.emit("warn", "Charging paused", fmt.Sprintf("Battery %.1f°C: charging paused to cool down", s.BattTemp))
		} else if paused && s.BattTemp <= c.HeatResume {
			paused = false
			m.alert.emit("ok", "Charging resumed", fmt.Sprintf("Battery cooled to %.1f°C", s.BattTemp))
		}
	} else {
		paused = false
	}
	m.mu.Lock()
	m.st.HeatPaused = paused
	m.mu.Unlock()
	m.applyCharge(c, paused)

	// eco CPU (re-applied every minute; only restores if the panel capped it)
	if c.EcoCPU {
		applyEcoCPU(true)
		m.ecoApplied = true
	} else if m.ecoApplied {
		applyEcoCPU(false)
		m.ecoApplied = false
	}

	// daily cleanup
	day := now.Format("2006-01-02")
	if c.DailyCleanup && now.Hour() == c.CleanupHour && m.lastCleanDay != day {
		m.lastCleanDay = day
		m.saveState()
		go m.Cleanup()
	}

	// connectivity watchdog
	if c.WifiWatchdog {
		m.watchdog(c, s, now)
	}

	// weekly reboot
	if c.WeeklyReboot && int(now.Weekday()) == c.RebootDay && now.Hour() == c.RebootHour &&
		m.lastRebootDay != day && s.UptimeSec > 3600 {
		m.lastRebootDay = day
		m.saveState()
		m.alert.emit("info", "Scheduled reboot", "Weekly maintenance reboot")
		go rebootPhone()
	}
}

func internetOK(d *net.Dialer) bool {
	for _, a := range []string{"1.1.1.1:443", "8.8.8.8:443"} {
		dd := *d
		dd.Timeout = 5 * time.Second
		if c, err := dd.Dial("tcp", a); err == nil {
			c.Close()
			return true
		}
	}
	return false
}

func (m *Maintainer) watchdog(c Maintenance, s Sample, now time.Time) {
	ok := s.WifiUp && internetOK(m.mgr.dialer)
	m.mu.Lock()
	if ok {
		if !m.st.NetOK {
			since := m.st.NetFailSince
			rebooted := m.outageRebooted
			m.st.NetOK = true
			m.st.NetFailSince = 0
			m.outageRebooted = false
			m.mu.Unlock()
			os.Remove(m.dir + "/outage-since")
			msg := "Wi-Fi and internet are back"
			if since > 0 {
				msg = fmt.Sprintf("Back online after %s (offline %s → %s)", fmtDur(now.Sub(time.Unix(since, 0))),
					time.Unix(since, 0).Format("Mon 15:04"), now.Format("15:04"))
				if rebooted {
					msg += "\nThe phone restarted during the outage."
				}
			}
			m.alert.emit("ok", "Connection restored", msg)
			return
		}
		m.mu.Unlock()
		return
	}
	if m.st.NetOK {
		m.st.NetOK = false
		m.st.NetFailSince = now.Unix()
		os.WriteFile(m.dir+"/outage-since", []byte(strconv.FormatInt(now.Unix(), 10)), 0o600)
	}
	down := now.Sub(time.Unix(m.st.NetFailSince, 0))
	// keep reconnect attempts from the last hour
	recent := m.reconnectAt[:0]
	for _, t := range m.reconnectAt {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	m.reconnectAt = recent
	var action string
	if down >= 3*time.Minute && (len(recent) == 0 || now.Sub(recent[len(recent)-1]) >= 10*time.Minute) {
		if len(recent) >= 3 && c.RebootOnWifiFail && s.UptimeSec > 1800 {
			action = "reboot"
		} else {
			action = "reconnect"
			m.reconnectAt = append(m.reconnectAt, now)
			m.st.WifiReconnects++
		}
	}
	m.mu.Unlock()
	switch action {
	case "reconnect":
		m.alert.emit("warn", "Watchdog", fmt.Sprintf("No Wi-Fi/internet for %d min: reconnecting Wi-Fi", int(down.Minutes())))
		go reconnectWifi()
	case "reboot":
		m.alert.emit("warn", "Watchdog", "Wi-Fi reconnects did not help: rebooting phone")
		m.mu.Lock()
		m.st.LastReboot = now.Unix()
		m.mu.Unlock()
		go rebootPhone()
	}
}

func fmtDur(d time.Duration) string {
	d = d.Round(time.Minute)
	if d < time.Minute {
		return "less than a minute"
	}
	h, mnt := int(d.Hours()), int(d.Minutes())%60
	switch {
	case h >= 24:
		return fmt.Sprintf("%dd %dh %dm", h/24, h%24, mnt)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, mnt)
	}
	return fmt.Sprintf("%d min", mnt)
}

func freeMB() int64 {
	out := run("df", "-k", "/data")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		return 0
	}
	f := strings.Fields(lines[len(lines)-1])
	if len(f) < 4 {
		return 0
	}
	kb, _ := strconv.ParseInt(f[3], 10, 64)
	return kb / 1024
}

// Cleanup removes caches, old logs and crash dumps. Safe: only regenerable data.
func (m *Maintainer) Cleanup() string {
	before := freeMB()
	if m.store.Get().Maintenance.KillBackground {
		run("am", "kill-all") // only cached/background processes
	}
	run("pm", "trim-caches", "999G")
	run("logcat", "-c")
	for _, d := range []string{"/data/tombstones", "/data/anr", "/data/system/dropbox"} {
		run("find", d, "-type", "f", "-mtime", "+7", "-delete")
	}
	for _, f := range []string{"panel.log", "crash.log"} {
		p := m.dir + "/" + f
		if st, err := os.Stat(p); err == nil && st.Size() > 2<<20 {
			if b, err := os.ReadFile(p); err == nil {
				os.WriteFile(p, b[len(b)-(512<<10):], 0600)
			}
		}
	}
	run("sm", "fstrim")
	freed := freeMB() - before
	if freed < 0 {
		freed = 0
	}
	msg := fmt.Sprintf("Caches, logs and old crash reports cleared, %d MB freed, storage trimmed", freed)
	m.mu.Lock()
	m.st.LastCleanup = time.Now().Unix()
	m.st.LastCleanupMsg = msg
	m.mu.Unlock()
	m.alert.emit("info", "Cleanup", msg)
	return msg
}
