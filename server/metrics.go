package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Sample struct {
	Time        int64    `json:"time"`
	BattLevel   int      `json:"batt_level"`
	BattTemp    float64  `json:"batt_temp"`
	BattStatus  string   `json:"batt_status"`
	Plugged     string   `json:"plugged"` // "", "AC", "USB", "Wireless"
	BattHealth  string   `json:"batt_health"`
	CPUTemp     float64  `json:"cpu_temp"`
	SkinTemp    float64  `json:"skin_temp"`
	WifiUp      bool     `json:"wifi_up"`
	SSID        string   `json:"ssid"`
	RSSI        int      `json:"rssi"`
	LinkMbps    int      `json:"link_mbps"`
	FreqMHz     int      `json:"freq_mhz"`
	LocalIP     string   `json:"local_ip"`
	Gateway     string   `json:"gateway"`
	PublicIP    string   `json:"public_ip"`
	MemTotalMB  int      `json:"mem_total_mb"`
	MemAvailMB  int      `json:"mem_avail_mb"`
	Load1       float64  `json:"load1"`
	UptimeSec   int64    `json:"uptime_sec"`
	PanelUpSec  int64    `json:"panel_up_sec"`
	ActiveConns int64    `json:"active_conns"`
	RateUp      float64  `json:"rate_up"`   // bytes/s client->internet
	RateDown    float64  `json:"rate_down"` // bytes/s internet->client
	TotalUp     int64    `json:"total_up"`
	TotalDown   int64    `json:"total_down"`
	DNS         []string `json:"dns"`
}

type HistPoint struct {
	T        int64   `json:"t"`
	BattTemp float64 `json:"bt"`
	CPUTemp  float64 `json:"ct"`
	Level    int     `json:"lv"`
	RSSI     int     `json:"rs"`
	Up       float64 `json:"up"`
	Down     float64 `json:"dn"`
	Conns    int64   `json:"cn"`
}

type Monitor struct {
	mu       sync.RWMutex
	cur      Sample
	hist     []HistPoint // 1/min, 24h
	mgr      *Manager
	dns      *DNS
	store    *Store
	started  time.Time
	lastUp   int64
	lastDown int64
	lastT    time.Time
	pubIPAt  time.Time
	OnSample func(Sample)
	acc      []Sample
	cmu      sync.Mutex
	n        int
	lastOper string
	dir      string
	devDNS   []string
}

// RefreshIP forces a public-IP lookup now.
func (m *Monitor) RefreshIP() {
	m.cmu.Lock()
	m.pubIPAt = time.Time{}
	m.cmu.Unlock()
	m.collect(false)
}

func NewMonitor(mgr *Manager, dns *DNS, store *Store) *Monitor {
	return &Monitor{mgr: mgr, dns: dns, store: store, started: time.Now()}
}

func (m *Monitor) Current() Sample {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cur
}

func (m *Monitor) History() []HistPoint {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]HistPoint{}, m.hist...)
}

func (m *Monitor) Run() {
	m.collect(true)
	t := time.NewTicker(10 * time.Second)
	n := 0
	for range t.C {
		n++
		// battery mode: refresh every 30 s instead of 10 s while unplugged
		if onBatterySaver(m.store, m.Current()) && n%3 != 0 {
			continue
		}
		m.collect(false)
	}
}

func run(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, name, args...).Output()
	return string(out)
}

var (
	reSSID = regexp.MustCompile(`SSID: "([^"]*)"`)
	reRSSI = regexp.MustCompile(`RSSI: (-?\d+)`)
	reLink = regexp.MustCompile(`Link speed: (\d+)Mbps`)
	reFreq = regexp.MustCompile(`Frequency: (\d+)MHz`)
	reIP   = regexp.MustCompile(`IP: /([0-9.]+)`)
)

func (m *Monitor) collect(first bool) {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	s := Sample{Time: time.Now().Unix()}
	prev := m.Current()

	// battery: read sysfs directly (no process spawn); dumpsys only as fallback
	m.n++
	const ps = "/sys/class/power_supply/"
	if capb, err := os.ReadFile(ps + "battery/capacity"); err == nil {
		s.BattLevel, _ = strconv.Atoi(strings.TrimSpace(string(capb)))
		if t := readInt(ps + "battery/temp"); t > -1000 {
			s.BattTemp = float64(t) / 10
		}
		if b, err := os.ReadFile(ps + "battery/status"); err == nil {
			s.BattStatus = strings.TrimSpace(string(b))
		}
		if b, err := os.ReadFile(ps + "battery/health"); err == nil {
			s.BattHealth = strings.TrimSpace(string(b))
		}
		for _, p := range []struct{ dev, name string }{{"dc", "AC"}, {"usb", "USB"}, {"wireless", "Wireless"}} {
			if readInt(ps+p.dev+"/online") == 1 {
				s.Plugged = p.name
				break
			}
		}
	} else if isRoot {
		m.batteryDumpsys(&s)
	}

	// With a charge limit active Android reports "not powered" while the cable is in:
	// fall back to the USB/wireless "present" flags.
	if s.Plugged == "" {
		for _, ps := range []struct{ dev, name string }{{"usb", "USB"}, {"wireless", "Wireless"}, {"dc", "AC"}} {
			if b, err := os.ReadFile("/sys/class/power_supply/" + ps.dev + "/present"); err == nil && strings.TrimSpace(string(b)) == "1" {
				s.Plugged = ps.name
				if s.BattStatus == "Discharging" || s.BattStatus == "Full" || s.BattStatus == "Not charging" {
					s.BattStatus = "Holding (charge limit)"
				}
				break
			}
		}
	}

	// thermal zones
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
	for _, z := range zones {
		tb, _ := os.ReadFile(z + "/type")
		vb, _ := os.ReadFile(z + "/temp")
		typ := strings.TrimSpace(string(tb))
		v, err := strconv.ParseFloat(strings.TrimSpace(string(vb)), 64)
		if err != nil || v <= 0 {
			continue
		}
		if v > 1000 {
			v /= 1000
		}
		switch strings.ToUpper(typ) {
		case "BIG", "MID", "LITTLE", "SOC_THERM", "CPU", "CPU-THERM":
			if v > s.CPUTemp {
				s.CPUTemp = v
			}
		}
		lt := strings.ToLower(typ)
		if lt == "quiet_therm" || strings.Contains(lt, "skin") {
			if v > s.SkinTemp {
				s.SkinTemp = v
			}
		}
	}

	// wifi: full query every 30 s (or when wlan0 state flips); otherwise reuse
	oper := ""
	if b, err := os.ReadFile("/sys/class/net/wlan0/operstate"); err == nil {
		oper = strings.TrimSpace(string(b))
	}
	if m.n%3 != 1 && oper == m.lastOper && !first {
		s.WifiUp, s.SSID, s.RSSI, s.LinkMbps, s.FreqMHz, s.LocalIP, s.Gateway =
			prev.WifiUp, prev.SSID, prev.RSSI, prev.LinkMbps, prev.FreqMHz, prev.LocalIP, prev.Gateway
	} else if isRoot {
		m.lastOper = oper
		m.wifiQuery(&s)
	}
	if !isRoot {
		m.applyDeviceInfo(&s)
	}

	// DNS servers: Wi-Fi gateway first, then configured extras, then public fallbacks
	// (DNS servers reported by Android come first: the gateway is not always a resolver)
	var dns []string
	dns = append(dns, m.devDNS...)
	if s.Gateway != "" {
		if g := net.JoinHostPort(s.Gateway, "53"); !slices.Contains(dns, g) {
			dns = append(dns, g)
		}
	}
	for _, d := range m.store.Get().Settings.ExtraDNS {
		if d = strings.TrimSpace(d); d != "" {
			if _, _, err := net.SplitHostPort(d); err != nil {
				d = net.JoinHostPort(d, "53")
			}
			dns = append(dns, d)
		}
	}
	dns = append(dns, "1.1.1.1:53", "8.8.8.8:53")
	m.dns.Set(dns)
	s.DNS = dns

	// memory / load / uptime
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fl := strings.Fields(sc.Text())
			if len(fl) < 2 {
				continue
			}
			kb, _ := strconv.Atoi(fl[1])
			switch fl[0] {
			case "MemTotal:":
				s.MemTotalMB = kb / 1024
			case "MemAvailable:":
				s.MemAvailMB = kb / 1024
			}
		}
		f.Close()
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		s.Load1, _ = strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		u, _ := strconv.ParseFloat(strings.Fields(string(b))[0], 64)
		s.UptimeSec = int64(u)
	}
	s.PanelUpSec = int64(time.Since(m.started).Seconds())

	// traffic
	now := time.Now()
	up, down := m.mgr.Stats.Up.Load(), m.mgr.Stats.Down.Load()
	if !m.lastT.IsZero() {
		dt := now.Sub(m.lastT).Seconds()
		s.RateUp = float64(up-m.lastUp) / dt
		s.RateDown = float64(down-m.lastDown) / dt
	}
	m.lastUp, m.lastDown, m.lastT = up, down, now
	s.TotalUp, s.TotalDown = up, down
	s.ActiveConns = m.mgr.Stats.Act.Load()

	// public IP every 5 min, or immediately when wifi/gateway changed
	s.PublicIP = prev.PublicIP
	if first || time.Since(m.pubIPAt) > 5*time.Minute || s.Gateway != prev.Gateway || s.SSID != prev.SSID {
		if ip := m.publicIP(); ip != "" {
			s.PublicIP = ip
			m.pubIPAt = time.Now()
		} else {
			if s.SSID != prev.SSID || s.Gateway != prev.Gateway {
				s.PublicIP = "" // old network's IP is no longer valid
			}
			m.pubIPAt = time.Now().Add(-4*time.Minute - 30*time.Second) // retry in ~30 s
		}
	}

	m.mu.Lock()
	m.cur = s
	m.acc = append(m.acc, s)
	if len(m.acc) >= 6 { // ~1 minute
		var p HistPoint
		p.T = s.Time
		for _, a := range m.acc {
			p.BattTemp += a.BattTemp
			p.CPUTemp += a.CPUTemp
			p.Up += a.RateUp
			p.Down += a.RateDown
			if a.ActiveConns > p.Conns {
				p.Conns = a.ActiveConns
			}
		}
		n := float64(len(m.acc))
		p.BattTemp, p.CPUTemp, p.Up, p.Down = p.BattTemp/n, p.CPUTemp/n, p.Up/n, p.Down/n
		p.Level, p.RSSI = s.BattLevel, s.RSSI
		m.hist = append(m.hist, p)
		if len(m.hist) > 1440 {
			m.hist = m.hist[len(m.hist)-1440:]
		}
		m.acc = m.acc[:0]
	}
	m.mu.Unlock()
	if m.OnSample != nil {
		m.OnSample(s)
	}
}

func (m *Monitor) publicIP() string {
	tr := &http.Transport{DialContext: m.mgr.dialer.DialContext}
	cl := &http.Client{Timeout: 8 * time.Second, Transport: tr}
	defer tr.CloseIdleConnections()
	for _, u := range []string{"https://api.ipify.org", "https://ifconfig.me/ip", "https://icanhazip.com"} {
		resp, err := cl.Get(u)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
		resp.Body.Close()
		ip := strings.TrimSpace(string(b))
		if net.ParseIP(ip) != nil {
			return ip
		}
	}
	return ""
}

// ---------- system actions ----------

func setWakeLock(on bool) {
	if on {
		os.WriteFile("/sys/power/wake_lock", []byte("piratetunnel"), 0)
	} else {
		os.WriteFile("/sys/power/wake_unlock", []byte("piratetunnel"), 0)
	}
}

func reconnectWifi() {
	run("svc", "wifi", "disable")
	time.Sleep(3 * time.Second)
	run("svc", "wifi", "enable")
}

func rebootPhone() {
	time.Sleep(2 * time.Second)
	run("svc", "power", "reboot", "piratetunnel")
	run("reboot")
}

func (m *Monitor) wifiQuery(s *Sample) {
	ws := run("cmd", "wifi", "status")
	s.WifiUp = strings.Contains(ws, "Wifi is connected")
	if s.WifiUp {
		if mm := reSSID.FindStringSubmatch(ws); mm != nil {
			s.SSID = mm[1]
		}
		if mm := reRSSI.FindStringSubmatch(ws); mm != nil {
			s.RSSI, _ = strconv.Atoi(mm[1])
		}
		if mm := reLink.FindStringSubmatch(ws); mm != nil {
			s.LinkMbps, _ = strconv.Atoi(mm[1])
		}
		if mm := reFreq.FindStringSubmatch(ws); mm != nil {
			s.FreqMHz, _ = strconv.Atoi(mm[1])
		}
		if mm := reIP.FindStringSubmatch(ws); mm != nil {
			s.LocalIP = mm[1]
		}
	}
	for _, line := range strings.Split(run("ip", "route", "show", "table", "all"), "\n") {
		f := strings.Fields(line)
		if len(f) >= 5 && f[0] == "default" && f[1] == "via" && f[3] == "dev" && f[4] == "wlan0" {
			s.Gateway = f[2]
			break
		}
	}

}

func (m *Monitor) batteryDumpsys(s *Sample) {
	for _, line := range strings.Split(run("dumpsys", "battery"), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "AC powered":
			if v == "true" {
				s.Plugged = "AC"
			}
		case "USB powered":
			if v == "true" && s.Plugged == "" {
				s.Plugged = "USB"
			}
		case "Wireless powered":
			if v == "true" && s.Plugged == "" {
				s.Plugged = "Wireless"
			}
		case "Dock powered":
			if v == "true" && s.Plugged == "" {
				s.Plugged = "Dock"
			}
		case "level":
			s.BattLevel, _ = strconv.Atoi(v)
		case "temperature":
			t, _ := strconv.Atoi(v)
			s.BattTemp = float64(t) / 10
		case "status":
			s.BattStatus = map[string]string{"1": "Unknown", "2": "Charging", "3": "Discharging", "4": "Not charging", "5": "Full"}[v]
		case "health":
			s.BattHealth = map[string]string{"1": "Unknown", "2": "Good", "3": "Overheat", "4": "Dead", "5": "Over voltage", "6": "Failure", "7": "Cold"}[v]
		}
	}

}
