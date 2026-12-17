package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Alerter struct {
	mu     sync.Mutex
	store  *Store
	mgr    *Manager
	state  map[string]bool
	lastIP string
	netKey string // "ssid|lan-ip" of the last network we reported
	TG     *Telegram
	// messages that could not be delivered (no internet); sent once it is back
	pending       []pendingMsg
	pendLoad      bool
	lastFlush     time.Time
	lastBattCheck time.Time
	recent        []AlertEvent
}

type AlertEvent struct {
	Time  int64  `json:"time"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Level string `json:"level"` // "warn" | "ok" | "info"
}

func NewAlerter(store *Store, mgr *Manager) *Alerter {
	a := &Alerter{store: store, mgr: mgr, state: map[string]bool{}}
	// remember which problems were already reported, so a restart of the
	// panel does not send "charger disconnected" (and the like) again
	if b, err := os.ReadFile(a.stateFile()); err == nil {
		_ = json.Unmarshal(b, &a.state)
	}
	return a
}

func (a *Alerter) stateFile() string {
	return filepath.Join(filepath.Dir(a.store.path), "alert-state.json")
}

func (a *Alerter) saveStateLocked() {
	if b, err := json.Marshal(a.state); err == nil {
		_ = os.WriteFile(a.stateFile(), b, 0o600)
	}
}

func (a *Alerter) Recent() []AlertEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]AlertEvent, len(a.recent))
	for i := range a.recent {
		out[i] = a.recent[len(a.recent)-1-i]
	}
	return out
}

func (a *Alerter) emit(level, title, body string) {
	a.mu.Lock()
	a.recent = append(a.recent, AlertEvent{time.Now().Unix(), title, body, level})
	if len(a.recent) > 100 {
		a.recent = a.recent[len(a.recent)-100:]
	}
	a.mu.Unlock()
	log.Printf("alert [%s] %s: %s", level, title, body)
	now := time.Now().Unix()
	go func() {
		if err := a.Send(title, body, level); err != nil {
			a.queue(pendingMsg{Time: now, Title: title, Body: body, Level: level, Ntfy: true})
		}
	}()
	if a.TG != nil {
		go func() {
			if err := a.TG.Send(tgAlertText(title, body, level)); err != nil {
				log.Printf("telegram: %v (kept, will retry when online)", err)
				a.queue(pendingMsg{Time: now, Title: title, Body: body, Level: level, TG: true})
			}
		}()
	}
}

// Send pushes a notification via ntfy if a topic is configured.
func (a *Alerter) Send(title, body, level string) error {
	c := a.store.Get().Alerts
	if c.Topic == "" {
		return nil
	}
	base := strings.TrimRight(c.NtfyURL, "/")
	if base == "" {
		base = "https://ntfy.sh"
	}
	req, err := http.NewRequest("POST", base+"/"+c.Topic, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Title", "PirateTunnel: "+title)
	switch level {
	case "warn":
		req.Header.Set("Priority", "high")
		req.Header.Set("Tags", "warning")
	case "ok":
		req.Header.Set("Tags", "white_check_mark")
	default:
		req.Header.Set("Tags", "information_source")
	}
	cl := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: a.mgr.dialer.DialContext}}
	resp, err := cl.Do(req)
	if err != nil {
		log.Printf("ntfy: %v", err)
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("ntfy returned %s", resp.Status)
	}
	return nil
}

// cond tracks a boolean condition and emits on transitions only.
func (a *Alerter) cond(key string, enabled, bad bool, title, badMsg, okMsg string) {
	a.mu.Lock()
	was := a.state[key]
	a.state[key] = bad && enabled
	if was != a.state[key] {
		a.saveStateLocked()
	}
	a.mu.Unlock()
	if !enabled {
		return
	}
	if bad && !was {
		a.emit("warn", title, badMsg)
	} else if !bad && was {
		a.emit("ok", title, okMsg)
	}
}

type pendingMsg struct {
	Time  int64  `json:"time"`
	Title string `json:"title"`
	Body  string `json:"body"`
	Level string `json:"level"`
	TG    bool   `json:"tg,omitempty"`
	Ntfy  bool   `json:"ntfy,omitempty"`
	Tries int    `json:"tries,omitempty"`
}

func (a *Alerter) pendingFile() string {
	return filepath.Join(filepath.Dir(a.store.path), "pending-alerts.json")
}

// loadPending must be called with a.mu held.
func (a *Alerter) loadPending() {
	if a.pendLoad {
		return
	}
	a.pendLoad = true
	if b, err := os.ReadFile(a.pendingFile()); err == nil {
		var p []pendingMsg
		if json.Unmarshal(b, &p) == nil {
			a.pending = append(p, a.pending...)
		}
	}
}

// savePending must be called with a.mu held.
func (a *Alerter) savePending() {
	if len(a.pending) == 0 {
		os.Remove(a.pendingFile())
		return
	}
	if b, err := json.Marshal(a.pending); err == nil {
		os.WriteFile(a.pendingFile(), b, 0o600)
	}
}

func (a *Alerter) queue(m pendingMsg) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.loadPending()
	a.pending = append(a.pending, m)
	if len(a.pending) > 40 {
		a.pending = a.pending[len(a.pending)-40:]
	}
	a.savePending()
}

// flushPending re-sends messages that failed while the phone was offline,
// marked with the time they actually happened.
func (a *Alerter) flushPending() {
	a.mu.Lock()
	a.loadPending()
	if len(a.pending) == 0 || time.Since(a.lastFlush) < 30*time.Second {
		a.mu.Unlock()
		return
	}
	a.lastFlush = time.Now()
	todo := a.pending
	a.pending = nil
	a.mu.Unlock()

	var keep []pendingMsg
	for _, m := range todo {
		if time.Since(time.Unix(m.Time, 0)) > 72*time.Hour {
			continue
		}
		when := time.Unix(m.Time, 0).Format("Mon 2 Jan 15:04")
		body := m.Body + "\n🕓 delayed: happened " + when
		var err error
		if m.TG && a.TG != nil {
			err = a.TG.Send(tgAlertText(m.Title, body, m.Level))
		}
		if m.Ntfy && err == nil {
			err = a.Send(m.Title, body, m.Level)
		}
		if err != nil {
			if m.Tries++; m.Tries < 5 {
				keep = append(keep, m)
			}
		}
	}
	a.mu.Lock()
	a.pending = append(keep, a.pending...)
	a.savePending()
	a.mu.Unlock()
}

func (a *Alerter) OnSample(s Sample) {
	c := a.store.Get().Alerts
	if s.WifiUp && s.PublicIP != "" {
		go a.flushPending()
	}
	a.cond("btemp", c.BatteryTempMax > 0, s.BattTemp >= c.BatteryTempMax, "Battery temperature",
		fmt.Sprintf("Battery is %.1f°C (limit %.0f°C)", s.BattTemp, c.BatteryTempMax),
		fmt.Sprintf("Battery back to %.1f°C", s.BattTemp))
	a.cond("ctemp", c.CPUTempMax > 0, s.CPUTemp >= c.CPUTempMax, "CPU temperature",
		fmt.Sprintf("CPU is %.1f°C (limit %.0f°C)", s.CPUTemp, c.CPUTempMax),
		fmt.Sprintf("CPU back to %.1f°C", s.CPUTemp))
	a.cond("blow", c.BatteryMin > 0, s.BattLevel > 0 && s.BattLevel <= c.BatteryMin, "Battery low",
		fmt.Sprintf("Battery at %d%%", s.BattLevel), fmt.Sprintf("Battery back at %d%%", s.BattLevel))
	a.cond("unplug", c.OnUnplug, s.Plugged == "", "Charger",
		"Charger disconnected, running on battery", "Charger connected again ("+s.Plugged+")")
	a.checkBatteryHealth()
	a.cond("wifi", c.OnWifiLost, !s.WifiUp, "Wi-Fi",
		"Wi-Fi disconnected, traffic may go over mobile data", "Wi-Fi connected again: "+s.SSID)

	if a.checkNetwork(s) {
		return // the new-network message already contains the new public IP
	}
	a.mu.Lock()
	prev := a.lastIP
	if s.PublicIP != "" {
		a.lastIP = s.PublicIP
	}
	a.mu.Unlock()
	if c.OnIPChange && prev != "" && s.PublicIP != "" && prev != s.PublicIP {
		a.emit("info", "Public IP changed", prev+" → "+s.PublicIP)
	}
}

// checkNetwork sends one message when the phone joins a different Wi-Fi network
// (for example after moving it to another location), with everything needed to
// set up port forwarding on the new router. The last network is kept on disk so
// a reboot on the way does not hide the message.
func (a *Alerter) checkNetwork(s Sample) bool {
	if !s.WifiUp || s.LocalIP == "" || s.PublicIP == "" {
		return false
	}
	key := s.SSID + "|" + s.LocalIP
	file := filepath.Join(filepath.Dir(a.store.path), "last-network")
	a.mu.Lock()
	if a.netKey == "" {
		if b, err := os.ReadFile(file); err == nil {
			a.netKey = strings.TrimSpace(string(b))
		}
	}
	prev := a.netKey
	changed := prev != key
	if changed {
		a.netKey = key
		a.lastIP = s.PublicIP
	}
	a.mu.Unlock()
	if !changed {
		return false
	}
	_ = os.WriteFile(file, []byte(key+"\n"), 0o600)
	if prev == "" {
		return false // first run: just remember the network
	}
	cfg := a.store.Get()
	ports := []string{strconv.Itoa(cfg.Settings.PanelPort) + " (panel)"}
	for _, l := range cfg.Listeners {
		if l.Enabled {
			ports = append(ports, fmt.Sprintf("%d (%s)", l.Port, l.Name))
		}
	}
	name := s.SSID
	if name == "" {
		name = "Wi-Fi"
	}
	a.emit("info", "New network: "+name, fmt.Sprintf(
		"LAN IP: %s\nPublic IP: %s\n\nOn this router:\n1. Reserve %s for this phone (DHCP reservation)\n2. Forward these TCP ports to %s: %s",
		s.LocalIP, s.PublicIP, s.LocalIP, s.LocalIP, strings.Join(ports, ", ")))
	return true
}

func (a *Alerter) OnProxyError(name, err string) {
	if a.store.Get().Alerts.OnProxyError {
		a.emit("warn", "Proxy error", name+": "+err)
	}
}

// checkBatteryHealth warns once (at most every 6 hours a check) when the battery
// is reported as unhealthy or has dropped below 80% of its design capacity.
func (a *Alerter) checkBatteryHealth() {
	a.mu.Lock()
	if time.Since(a.lastBattCheck) < 6*time.Hour {
		a.mu.Unlock()
		return
	}
	a.lastBattCheck = time.Now()
	a.mu.Unlock()
	b := ReadBattery(filepath.Dir(a.store.path))
	if b.Rating == "" {
		return
	}
	bad := b.Rating == "Problem" || b.Rating == "Replace soon"
	a.cond("batthealth", true, bad, "Battery health",
		"Battery: "+b.Rating+". "+b.Advice, "Battery health is back to normal ("+b.Rating+")")
}
