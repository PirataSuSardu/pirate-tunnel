package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui/logo.png ui/icon-192.png ui/icon-512.png
var uiFiles embed.FS

//go:embed ui/index.html
var indexHTML []byte

type Web struct {
	dir   string
	store *Store
	mgr   *Manager
	mon   *Monitor
	alert *Alerter
	speed *SpeedTest
	maint *Maintainer
	tg    *Telegram
	frida *Frida
	upd   *Updater
	rep   *Reporter

	mu        sync.Mutex
	sessions  map[string]time.Time
	fails     map[string]*failRec
	srv       *http.Server
	localOnce sync.Once
	port      int
}

type failRec struct {
	n     int
	until time.Time
	first time.Time
}

const sessionTTL = 12 * time.Hour

func (w *Web) loadCert() (tls.Certificate, error) {
	cp, kp := filepath.Join(w.dir, "cert.pem"), filepath.Join(w.dir, "key.pem")
	if c, err := tls.LoadX509KeyPair(cp, kp); err == nil {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	sn, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: sn,
		Subject:      pkix.Name{CommonName: "PirateTunnel"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	os.WriteFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
	os.WriteFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0600)
	return tls.LoadX509KeyPair(cp, kp)
}

func (w *Web) Start(port int) error {
	cert, err := w.loadCert()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           w.routes(),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(nullWriter{}, "", 0),
	}
	w.mu.Lock()
	w.srv, w.port = srv, port
	w.mu.Unlock()
	go srv.ServeTLS(ln, "", "")
	log.Printf("panel on https://:%d", port)
	w.localOnce.Do(func() {
		// plain-HTTP panel on loopback only, for the phone's own browser (no cert warning)
		lln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", LocalPanelPort))
		if err != nil {
			log.Printf("local panel: %v", err)
			return
		}
		lsrv := &http.Server{Handler: w.routes(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(nullWriter{}, "", 0)}
		go lsrv.Serve(lln)
		log.Printf("local panel on http://127.0.0.1:%d", LocalPanelPort)
	})
	return nil
}

// LocalPanelPort serves the panel over plain HTTP on 127.0.0.1 only.
const LocalPanelPort = 21444

type nullWriter struct{}

func (nullWriter) Write(p []byte) (int, error) { return len(p), nil }

// Restart moves the panel to a new port (old server shut down after reply).
func (w *Web) Restart(port int) error {
	w.mu.Lock()
	old := w.srv
	w.mu.Unlock()
	if err := w.Start(port); err != nil {
		return err
	}
	go func() {
		time.Sleep(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		old.Shutdown(ctx)
	}()
	return nil
}

func remoteIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

func writeJSON(rw http.ResponseWriter, code int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	json.NewEncoder(rw).Encode(v)
}

func jerr(rw http.ResponseWriter, code int, msg string) {
	writeJSON(rw, code, map[string]string{"error": msg})
}

func (w *Web) authed(r *http.Request) bool {
	ck, err := r.Cookie("pps")
	if err != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	exp, ok := w.sessions[ck.Value]
	if !ok || time.Now().After(exp) {
		delete(w.sessions, ck.Value)
		return false
	}
	return true
}

func (w *Web) secure(h http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if !w.authed(r) {
			jerr(rw, 401, "not logged in")
			return
		}
		if r.Method != "GET" && r.Header.Get("X-PP") != "1" {
			jerr(rw, 403, "missing header")
			return
		}
		h(rw, r)
	}
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
}

func (w *Web) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		rw.Header().Set("Cache-Control", "no-store")
		rw.Header().Set("X-Frame-Options", "DENY")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		rw.Write(indexHTML)
	})
	mux.HandleFunc("POST /api/login", w.login)
	mux.HandleFunc("POST /api/logout", func(rw http.ResponseWriter, r *http.Request) {
		if ck, err := r.Cookie("pps"); err == nil {
			w.mu.Lock()
			delete(w.sessions, ck.Value)
			w.mu.Unlock()
		}
		http.SetCookie(rw, &http.Cookie{Name: "pps", Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
		writeJSON(rw, 200, map[string]bool{"ok": true})
	})
	// ping: lets the Android app see that a panel runs and whether it is the app's own process
	mux.HandleFunc("GET /api/ping", func(rw http.ResponseWriter, r *http.Request) {
		exe, _ := os.Executable()
		writeJSON(rw, 200, map[string]any{"name": "PirateTunnel", "version": version, "system_service": !strings.HasPrefix(exe, "/data/app/")})
	})
	mux.HandleFunc("GET /api/me", func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]bool{"logged_in": w.authed(r)})
	})
	mux.HandleFunc("GET /api/status", w.secure(w.status))
	mux.HandleFunc("GET /api/battery", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, ReadBattery(filepath.Dir(w.store.path)))
	}))
	mux.HandleFunc("GET /api/history", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, w.mon.History())
	}))
	mux.HandleFunc("GET /api/config", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		c := w.store.Get()
		writeJSON(rw, 200, map[string]any{
			"admin_user": c.Admin.Username, "settings": c.Settings,
			"listeners": c.Listeners, "users": c.Users, "alerts": c.Alerts, "automation": c.Automation,
		})
	}))
	mux.HandleFunc("POST /api/listeners", w.secure(w.saveListener))
	mux.HandleFunc("DELETE /api/listeners/{id}", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		c, err := w.store.Update(func(c *Config) error {
			out := c.Listeners[:0]
			for _, l := range c.Listeners {
				if l.ID != id {
					out = append(out, l)
				}
			}
			c.Listeners = out
			return nil
		})
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		w.mgr.Apply(c)
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/users", w.secure(w.saveUser))
	mux.HandleFunc("POST /api/users/{id}/reset-usage", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		for _, u := range w.store.Get().Users {
			if u.ID == r.PathValue("id") {
				w.mgr.ResetUsage(u.Username)
				writeJSON(rw, 200, map[string]bool{"ok": true})
				return
			}
		}
		jerr(rw, 404, "user not found")
	}))
	mux.HandleFunc("POST /api/automation", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var a Automation
		if err := decode(r, &a); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		if _, err := w.store.Update(func(c *Config) error { c.Automation = a; return nil }); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/report", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]string{"text": w.rep.Text()})
	}))
	mux.HandleFunc("POST /api/report", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		w.alert.emit("info", "Report", w.rep.Text())
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/backup", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct{ Password string }
		if err := decode(r, &in); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		f, err := MakeBackup(w.store.Get(), in.Password)
		if err != nil {
			jerr(rw, 500, err.Error())
			return
		}
		log.Printf("backup downloaded by %s (encrypted=%v)", remoteIP(r), f.Encrypted)
		rw.Header().Set("Content-Disposition", `attachment; filename="piratetunnel-backup-`+time.Now().Format("2006-01-02")+`.json"`)
		writeJSON(rw, 200, f)
	}))
	mux.HandleFunc("POST /api/restore", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			File     BackupFile `json:"file"`
			Password string     `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(&in); err != nil {
			jerr(rw, 400, "this is not a valid backup file")
			return
		}
		nc, err := ReadBackup(in.File, in.Password)
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		old := w.store.Get()
		if nc.Settings.PanelPort != old.Settings.PanelPort {
			if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", nc.Settings.PanelPort)); err != nil {
				jerr(rw, 409, fmt.Sprintf("panel port %d from the backup is not available: %v", nc.Settings.PanelPort, err))
				return
			} else {
				ln.Close()
			}
		}
		c, err := w.store.Update(func(c *Config) error { *c = nc; return nil })
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		log.Printf("configuration restored from backup by %s", remoteIP(r))
		w.mgr.Apply(c)
		setWakeLock(c.Settings.KeepAwake)
		writeJSON(rw, 200, map[string]any{"ok": true, "panel_port": c.Settings.PanelPort, "users": len(c.Users), "listeners": len(c.Listeners)})
		if c.Settings.PanelPort != old.Settings.PanelPort {
			go func() {
				time.Sleep(time.Second)
				if err := w.Restart(c.Settings.PanelPort); err != nil {
					log.Printf("restore: panel port: %v", err)
				}
			}()
		}
	}))
	mux.HandleFunc("DELETE /api/users/{id}", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		c, err := w.store.Update(func(c *Config) error {
			out := c.Users[:0]
			for _, u := range c.Users {
				if u.ID != id {
					out = append(out, u)
				}
			}
			c.Users = out
			for i := range c.Listeners {
				l := &c.Listeners[i]
				keep := l.Users[:0]
				for _, uid := range l.Users {
					if uid != id {
						keep = append(keep, uid)
					}
				}
				l.Users = keep
			}
			return nil
		})
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		w.mgr.Apply(c)
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/alerts", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var a Alerts
		if err := decode(r, &a); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		a.Topic = strings.Trim(strings.TrimSpace(a.Topic), "/")
		a.TelegramToken = strings.TrimSpace(a.TelegramToken)
		a.TelegramChat = strings.TrimSpace(a.TelegramChat)
		if _, err := w.store.Update(func(c *Config) error {
			// Telegram connection + allowlist are managed by their own endpoints
			a.TelegramToken, a.TelegramChat, a.TelegramUsers = c.Alerts.TelegramToken, c.Alerts.TelegramChat, c.Alerts.TelegramUsers
			c.Alerts = a
			return nil
		}); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/telegram/connect", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"token"`
		}
		decode(r, &in)
		in.Token = strings.TrimSpace(in.Token)
		if in.Token == "" {
			jerr(rw, 400, "paste the bot token from @BotFather first")
			return
		}
		st, err := w.tg.Connect(in.Token)
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, st)
	}))
	mux.HandleFunc("GET /api/telegram/connect", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, w.tg.ConnectStatus())
	}))
	mux.HandleFunc("POST /api/telegram/disconnect", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		w.store.Update(func(c *Config) error {
			c.Alerts.TelegramToken, c.Alerts.TelegramChat, c.Alerts.TelegramCommands = "", "", false
			c.Alerts.TelegramUsers = []TGUser{}
			return nil
		})
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/telegram/users", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]any{"users": w.store.Get().Alerts.TelegramUsers, "pending": w.tg.Pending()})
	}))
	mux.HandleFunc("POST /api/telegram/users", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Users []TGUser `json:"users"`
		}
		if err := decode(r, &in); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		clean := []TGUser{}
		seen := map[string]bool{}
		for _, u := range in.Users {
			u.ID = strings.TrimSpace(u.ID)
			if _, err := strconv.ParseInt(u.ID, 10, 64); err != nil {
				jerr(rw, 400, "user ID must be a number, e.g. 123456789")
				return
			}
			if !seen[u.ID] {
				seen[u.ID] = true
				u.Name = strings.TrimSpace(u.Name)
				clean = append(clean, u)
			}
		}
		if _, err := w.store.Update(func(c *Config) error { c.Alerts.TelegramUsers = clean; return nil }); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/telegram/find", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"token"`
		}
		decode(r, &in)
		if in.Token == "" {
			in.Token = w.store.Get().Alerts.TelegramToken
		}
		if in.Token == "" {
			jerr(rw, 400, "enter the bot token first")
			return
		}
		chats, err := w.tg.FindChat(strings.TrimSpace(in.Token))
		if err != nil {
			jerr(rw, 502, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]any{"chats": chats})
	}))
	mux.HandleFunc("POST /api/telegram/test", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		a := w.store.Get().Alerts
		if a.TelegramToken == "" || a.TelegramChat == "" {
			jerr(rw, 400, "save a bot token and chat first")
			return
		}
		if err := w.tg.Send(tgAlertText("Test", "Telegram alerts from your PirateTunnel panel work.", "ok")); err != nil {
			jerr(rw, 502, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/alerts/test", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		if w.store.Get().Alerts.Topic == "" {
			jerr(rw, 400, "set an ntfy topic first")
			return
		}
		if err := w.alert.Send("Test", "Test notification from your PirateTunnel panel", "info"); err != nil {
			jerr(rw, 502, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/settings", w.secure(w.saveSettings))
	mux.HandleFunc("POST /api/admin", w.secure(w.saveAdmin))
	mux.HandleFunc("POST /api/action", w.secure(w.action))
	mux.HandleFunc("GET /api/frida", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]any{"status": w.frida.Status(), "config": w.store.Get().Frida, "public_ip": w.mon.Current().PublicIP, "local_ip": w.mon.Current().LocalIP})
	}))
	mux.HandleFunc("POST /api/frida/config", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Port          int  `json:"port"`
			AutoStopHours int  `json:"auto_stop_hours"`
			StartOnBoot   bool `json:"start_on_boot"`
			NewToken      bool `json:"new_token"`
		}
		if err := decode(r, &in); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		if in.AutoStopHours < 0 || in.AutoStopHours > 720 {
			jerr(rw, 400, "auto-stop must be 0-720 hours")
			return
		}
		if _, err := w.store.Update(func(c *Config) error {
			c.Frida.Port, c.Frida.AutoStopHours, c.Frida.StartOnBoot = in.Port, in.AutoStopHours, in.StartOnBoot
			if in.NewToken {
				c.Frida.Token = defaultFrida().Token
			}
			return nil
		}); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/frida/{op}", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var err error
		switch r.PathValue("op") {
		case "start":
			err = w.frida.Start("panel " + remoteIP(r))
		case "stop":
			w.frida.Stop("stopped from the panel")
		case "stop_others":
			writeJSON(rw, 200, map[string]int{"stopped": w.frida.StopOthers()})
			return
		case "install":
			var in struct {
				Version string `json:"version"`
			}
			decode(r, &in)
			err = w.frida.Install(in.Version)
		default:
			jerr(rw, 404, "unknown action")
			return
		}
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/frida/cert", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		b, err := w.frida.Cert()
		if err != nil {
			jerr(rw, 500, err.Error())
			return
		}
		rw.Header().Set("Content-Type", "application/x-pem-file")
		rw.Header().Set("Content-Disposition", `attachment; filename="pixel-frida.crt"`)
		rw.Write(b)
	}))
	mux.HandleFunc("GET /api/resources", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, GetResources(w.mon.Current()))
	}))
	mux.HandleFunc("GET /api/apps", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, ListBloat())
	}))
	mux.HandleFunc("POST /api/apps", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		if !isRoot {
			jerr(rw, 400, "this needs root")
			return
		}
		var in struct {
			Pkg     string `json:"pkg"`
			Disable bool   `json:"disable"`
		}
		if err := decode(r, &in); err != nil || !SetAppDisabled(in.Pkg, in.Disable) {
			jerr(rw, 400, "unknown app")
			return
		}
		log.Printf("app %s disabled=%v by %s", in.Pkg, in.Disable, remoteIP(r))
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/update", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("check") == "1" {
			writeJSON(rw, 200, w.upd.Check())
			return
		}
		writeJSON(rw, 200, w.upd.Info())
	}))
	mux.HandleFunc("POST /api/update", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		log.Printf("update requested by %s", remoteIP(r))
		if err := w.upd.Apply(); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/maintenance", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, map[string]any{"config": w.store.Get().Maintenance, "status": w.maint.Status()})
	}))
	mux.HandleFunc("POST /api/maintenance", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		if !isRoot {
			jerr(rw, 400, "this needs root")
			return
		}
		var in Maintenance
		if err := decode(r, &in); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		if _, err := w.store.Update(func(c *Config) error { c.Maintenance = in; return nil }); err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		go w.maint.Apply()
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/maintenance/cleanup", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		if !isRoot {
			jerr(rw, 400, "this needs root")
			return
		}
		writeJSON(rw, 200, map[string]string{"message": w.maint.Cleanup()})
	}))
	mux.HandleFunc("POST /api/speedtest/engine", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Engine string `json:"engine"`
			Accept bool   `json:"accept"`
		}
		if err := decode(r, &in); err != nil {
			jerr(rw, 400, "bad request")
			return
		}
		if in.Engine == "ookla" {
			if !in.Accept {
				jerr(rw, 400, "accept the Speedtest by Ookla terms first")
				return
			}
			if err := w.speed.InstallOokla(); err != nil {
				jerr(rw, 502, "could not install Speedtest.net CLI: "+err.Error())
				return
			}
		} else {
			in.Engine = "cloudflare"
		}
		_, err := w.store.Update(func(c *Config) error {
			c.Settings.SpeedEngine = in.Engine
			if in.Engine == "ookla" {
				c.Settings.OoklaAccepted = true
			}
			return nil
		})
		if err != nil {
			jerr(rw, 400, err.Error())
			return
		}
		log.Printf("speed test engine set to %s by %s", in.Engine, remoteIP(r))
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/speedtest", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, 200, w.speed.State())
	}))
	mux.HandleFunc("POST /api/speedtest", w.secure(func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			AllowMobile bool `json:"allow_mobile"`
		}
		decode(r, &in)
		if err := w.speed.Start(in.AllowMobile); err != nil {
			jerr(rw, 409, err.Error())
			return
		}
		log.Printf("speed test started from %s", remoteIP(r))
		writeJSON(rw, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /manifest.webmanifest", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/manifest+json")
		rw.Write([]byte(`{"name":"PirateTunnel","short_name":"PirateTunnel","start_url":"/","display":"standalone","background_color":"#070b10","theme_color":"#070b10","icons":[{"src":"/icon-192.png","sizes":"192x192","type":"image/png"},{"src":"/icon-512.png","sizes":"512x512","type":"image/png"}]}`))
	})
	for path, file := range map[string]string{"GET /logo.png": "ui/logo.png", "GET /icon-192.png": "ui/icon-192.png", "GET /icon-512.png": "ui/icon-512.png", "GET /favicon.ico": "ui/icon-192.png"} {
		b, _ := uiFiles.ReadFile(file)
		mux.HandleFunc(path, func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("Content-Type", "image/png")
			rw.Header().Set("Cache-Control", "max-age=86400")
			rw.Write(b)
		})
	}
	return mux
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	ip := remoteIP(r)
	w.mu.Lock()
	f := w.fails[ip]
	if f != nil && time.Now().Before(f.until) {
		w.mu.Unlock()
		jerr(rw, 429, fmt.Sprintf("too many attempts, try again in %d minutes", int(time.Until(f.until).Minutes())+1))
		return
	}
	w.mu.Unlock()
	var in struct{ Username, Password string }
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	if !w.store.Get().Admin.Check(in.Username, in.Password) {
		w.mu.Lock()
		if f == nil || time.Since(f.first) > time.Hour {
			f = &failRec{first: time.Now()}
			w.fails[ip] = f
		}
		f.n++
		if f.n >= 5 {
			f.until = time.Now().Add(15 * time.Minute)
			f.n = 0
			f.first = time.Now()
		}
		w.mu.Unlock()
		log.Printf("failed panel login from %s", ip)
		time.Sleep(700 * time.Millisecond)
		jerr(rw, 401, "wrong username or password")
		return
	}
	b := make([]byte, 32)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	w.mu.Lock()
	delete(w.fails, ip)
	for k, exp := range w.sessions {
		if time.Now().After(exp) {
			delete(w.sessions, k)
		}
	}
	w.sessions[tok] = time.Now().Add(sessionTTL)
	w.mu.Unlock()
	http.SetCookie(rw, &http.Cookie{Name: "pps", Value: tok, Path: "/", HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
	writeJSON(rw, 200, map[string]bool{"ok": true})
}

func (w *Web) status(rw http.ResponseWriter, r *http.Request) {
	us := w.mgr.Stats.Snapshot()
	sort.Slice(us, func(i, j int) bool { return us[i].Username < us[j].Username })
	writeJSON(rw, 200, map[string]any{
		"sample":    w.mon.Current(),
		"listeners": w.mgr.States(),
		"users":     us,
		"alerts":    w.alert.Recent(),
		"checks":    w.mgr.Checks(),
		"version":   version,
		"root":      isRoot,
	})
}

func (w *Web) saveListener(rw http.ResponseWriter, r *http.Request) {
	var in Listener
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	if in.Users == nil {
		in.Users = []string{}
	}
	if in.AllowIPs == nil {
		in.AllowIPs = []string{}
	}
	c, err := w.store.Update(func(c *Config) error {
		if in.ID == "" {
			in.ID = newID()
			c.Listeners = append(c.Listeners, in)
			return nil
		}
		for i := range c.Listeners {
			if c.Listeners[i].ID == in.ID {
				c.Listeners[i] = in
				return nil
			}
		}
		return errors.New("listener not found")
	})
	if err != nil {
		jerr(rw, 400, err.Error())
		return
	}
	w.mgr.Apply(c)
	time.Sleep(200 * time.Millisecond)
	for _, s := range w.mgr.States() {
		if s.ID == in.ID && s.Error != "" {
			jerr(rw, 409, "saved, but could not start: "+s.Error)
			return
		}
	}
	writeJSON(rw, 200, map[string]any{"ok": true, "id": in.ID})
}

func (w *Web) saveUser(rw http.ResponseWriter, r *http.Request) {
	var in User
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	c, err := w.store.Update(func(c *Config) error {
		if in.ID == "" {
			in.ID = newID()
			in.Created = time.Now().Unix()
			if in.Password == "" {
				in.Password = randomPassword(14)
			}
			c.Users = append(c.Users, in)
			return nil
		}
		for i := range c.Users {
			if c.Users[i].ID == in.ID {
				in.Created = c.Users[i].Created
				if in.Password == "" {
					in.Password = c.Users[i].Password
				}
				c.Users[i] = in
				return nil
			}
		}
		return errors.New("user not found")
	})
	if err != nil {
		jerr(rw, 400, err.Error())
		return
	}
	w.mgr.Apply(c)
	writeJSON(rw, 200, map[string]any{"ok": true, "id": in.ID})
}

func (w *Web) saveSettings(rw http.ResponseWriter, r *http.Request) {
	var in Settings
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	old := w.store.Get().Settings
	if in.PanelPort != old.PanelPort {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", in.PanelPort))
		if err != nil {
			jerr(rw, 409, "port not available: "+err.Error())
			return
		}
		ln.Close()
	}
	if _, err := w.store.Update(func(c *Config) error {
		// the speed test engine is saved by its own endpoint
		in.SpeedEngine, in.OoklaAccepted = c.Settings.SpeedEngine, c.Settings.OoklaAccepted
		c.Settings = in
		return nil
	}); err != nil {
		jerr(rw, 400, err.Error())
		return
	}
	setWakeLock(in.KeepAwake)
	if in.PanelPort != old.PanelPort {
		if err := w.Restart(in.PanelPort); err != nil {
			jerr(rw, 500, err.Error())
			return
		}
	}
	writeJSON(rw, 200, map[string]any{"ok": true, "panel_port": in.PanelPort})
}

func (w *Web) saveAdmin(rw http.ResponseWriter, r *http.Request) {
	var in struct {
		Current     string `json:"current"`
		Username    string `json:"username"`
		NewPassword string `json:"new_password"`
	}
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	c := w.store.Get()
	if !c.Admin.Check(c.Admin.Username, in.Current) {
		jerr(rw, 403, "current password is wrong")
		return
	}
	in.Username = strings.TrimSpace(in.Username)
	if in.Username == "" {
		jerr(rw, 400, "username required")
		return
	}
	if in.NewPassword != "" && len(in.NewPassword) < 8 {
		jerr(rw, 400, "new password must be at least 8 characters")
		return
	}
	_, err := w.store.Update(func(c *Config) error {
		c.Admin.Username = in.Username
		if in.NewPassword != "" {
			c.Admin.SetPassword(in.NewPassword)
		}
		return nil
	})
	if err != nil {
		jerr(rw, 400, err.Error())
		return
	}
	if in.NewPassword != "" {
		os.Remove(filepath.Join(w.dir, "initial-admin-password.txt"))
		// log out every other session
		cur, _ := r.Cookie("pps")
		w.mu.Lock()
		for k := range w.sessions {
			if cur == nil || k != cur.Value {
				delete(w.sessions, k)
			}
		}
		w.mu.Unlock()
	}
	writeJSON(rw, 200, map[string]bool{"ok": true})
}

func (w *Web) action(rw http.ResponseWriter, r *http.Request) {
	var in struct{ Action string }
	if err := decode(r, &in); err != nil {
		jerr(rw, 400, "bad request")
		return
	}
	log.Printf("action %s from %s", in.Action, remoteIP(r))
	if !isRoot && (in.Action == "reconnect_wifi" || in.Action == "reboot") {
		jerr(rw, 400, "this needs root")
		return
	}
	switch in.Action {
	case "restart_proxies":
		w.mgr.RestartAll()
	case "reconnect_wifi":
		go reconnectWifi()
	case "reboot":
		go rebootPhone()
	case "refresh_ip":
		go w.mon.RefreshIP()
	default:
		jerr(rw, 400, "unknown action")
		return
	}
	writeJSON(rw, 200, map[string]bool{"ok": true})
}
