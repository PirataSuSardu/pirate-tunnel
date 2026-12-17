package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Listener struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Type     string   `json:"type"` // "http" | "socks5"
	Port     int      `json:"port"`
	Enabled  bool     `json:"enabled"`
	Users    []string `json:"users"`     // user IDs allowed; empty = all users
	AllowIPs []string `json:"allow_ips"` // client IP/CIDR allowlist; empty = any
}

type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Password string `json:"password"`
	Enabled  bool   `json:"enabled"`
	Note     string `json:"note"`
	Created  int64  `json:"created"`
	// limits (0 = unlimited / never)
	QuotaGB  float64 `json:"quota_gb"`  // data per calendar month (up + down)
	MaxMbps  float64 `json:"max_mbps"`  // speed cap per direction, shared by all connections of this user
	MaxConns int     `json:"max_conns"` // simultaneous connections
	Expires  int64   `json:"expires"`   // unix time; the account stops working after this
}

// Automation: proxy self-check, scheduled reports and scheduled speed tests.
type Automation struct {
	SelfCheck    bool    `json:"self_check"`
	SelfCheckMin int     `json:"self_check_min"` // minutes between checks
	Report       string  `json:"report"`         // off | daily | weekly
	ReportHour   int     `json:"report_hour"`
	ReportDay    int     `json:"report_day"` // 0 = Sunday (weekly report)
	SpeedAuto    bool    `json:"speed_auto"`
	SpeedEvery   string  `json:"speed_every"` // daily | weekly
	SpeedHour    int     `json:"speed_hour"`
	SpeedDay     int     `json:"speed_day"`      // 0 = Sunday (weekly test)
	SpeedDropPct int     `json:"speed_drop_pct"` // alert when download < this % of the usual speed
	SpeedMinMbps float64 `json:"speed_min_mbps"` // and/or below this absolute value (0 = off)
	BatterySaver bool    `json:"battery_saver"`  // lighter work while the charger is disconnected
}

func defaultAutomation() Automation {
	return Automation{SelfCheck: true, SelfCheckMin: 5, Report: "weekly", ReportHour: 9, ReportDay: 1,
		SpeedAuto: false, SpeedEvery: "daily", SpeedHour: 3, SpeedDay: 1, SpeedDropPct: 50, BatterySaver: true}
}

// TGUser is a Telegram user allowed to use the bot (private chat id == user id).
type TGUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Admin struct {
	Username string `json:"username"`
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
}

type Alerts struct {
	NtfyURL          string   `json:"ntfy_url"`
	Topic            string   `json:"topic"`
	BatteryTempMax   float64  `json:"battery_temp_max"`
	CPUTempMax       float64  `json:"cpu_temp_max"`
	BatteryMin       int      `json:"battery_min"`
	OnUnplug         bool     `json:"on_unplug"`
	OnWifiLost       bool     `json:"on_wifi_lost"`
	OnIPChange       bool     `json:"on_ip_change"`
	OnProxyError     bool     `json:"on_proxy_error"`
	TelegramToken    string   `json:"telegram_token"`
	TelegramChat     string   `json:"telegram_chat"`
	TelegramCommands bool     `json:"telegram_commands"`
	TelegramUsers    []TGUser `json:"telegram_users"`
}

type Settings struct {
	PanelPort     int      `json:"panel_port"`
	KeepAwake     bool     `json:"keep_awake"`
	ExtraDNS      []string `json:"extra_dns"`
	SpeedEngine   string   `json:"speed_engine"`
	OoklaAccepted bool     `json:"ookla_accepted"`
}

type Config struct {
	Admin       Admin       `json:"admin"`
	Settings    Settings    `json:"settings"`
	Listeners   []Listener  `json:"listeners"`
	Users       []User      `json:"users"`
	Alerts      Alerts      `json:"alerts"`
	Maintenance Maintenance `json:"maintenance"`
	Frida       FridaConfig `json:"frida"`
	Automation  Automation  `json:"automation"`
}

type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func randomPassword(n int) string {
	const chars = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

func hashPassword(pw, saltHex string) string {
	salt, _ := hex.DecodeString(saltHex)
	k, _ := pbkdf2.Key(sha256.New, pw, salt, 210000, 32)
	return hex.EncodeToString(k)
}

func (a *Admin) SetPassword(pw string) {
	s := make([]byte, 16)
	rand.Read(s)
	a.Salt = hex.EncodeToString(s)
	a.Hash = hashPassword(pw, a.Salt)
}

func (a Admin) Check(user, pw string) bool {
	h := hashPassword(pw, a.Salt)
	okU := subtle.ConstantTimeCompare([]byte(user), []byte(a.Username)) == 1
	okP := subtle.ConstantTimeCompare([]byte(h), []byte(a.Hash)) == 1
	return okU && okP
}

func defaultConfig() (Config, string) {
	adminPw := randomPassword(16)
	proxyPw := randomPassword(12)
	c := Config{
		Admin:    Admin{Username: "admin"},
		Settings: Settings{PanelPort: 21443, KeepAwake: true},
		Listeners: []Listener{
			{ID: newID(), Name: "HTTP proxy", Type: "http", Port: 21128, Enabled: true, Users: []string{}, AllowIPs: []string{}},
			{ID: newID(), Name: "SOCKS5 proxy", Type: "socks5", Port: 21080, Enabled: true, Users: []string{}, AllowIPs: []string{}},
		},
		Users: []User{
			{ID: newID(), Username: "proxy", Password: proxyPw, Enabled: true, Created: time.Now().Unix()},
		},
		Alerts: Alerts{
			NtfyURL: "https://ntfy.sh", BatteryTempMax: 45, CPUTempMax: 85, BatteryMin: 20,
			OnUnplug: true, OnWifiLost: true, OnIPChange: true, OnProxyError: true,
		},
	}
	c.Maintenance = defaultMaintenance()
	c.Frida = defaultFrida()
	c.Automation = defaultAutomation()
	c.Admin.SetPassword(adminPw)
	return c, "admin / " + adminPw + "\nproxy user: proxy / " + proxyPw
}

func LoadStore(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "config.json")}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		cfg, pw := defaultConfig()
		s.cfg = cfg
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		os.WriteFile(filepath.Join(dir, "initial-admin-password.txt"),
			[]byte("panel login: "+pw+"\n"), 0600)
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.cfg); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	normalize(&s.cfg)
	if !strings.Contains(string(b), `"frida"`) {
		s.cfg.Frida = defaultFrida()
		s.saveLocked()
	}
	if !strings.Contains(string(b), `"automation"`) {
		s.cfg.Automation = defaultAutomation()
		s.saveLocked()
	} else if !strings.Contains(string(b), `"battery_saver"`) {
		s.cfg.Automation.BatterySaver = true
		s.saveLocked()
	}
	if !strings.Contains(string(b), `"maintenance"`) {
		s.cfg.Maintenance = defaultMaintenance()
		s.saveLocked()
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	b, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Get returns a deep-enough copy of the config.
func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg)
}

func cloneConfig(c Config) Config {
	b, _ := json.Marshal(c)
	var out Config
	json.Unmarshal(b, &out)
	return out
}

// Update applies fn to a copy, validates, saves, and commits.
func (s *Store) Update(fn func(c *Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := cloneConfig(s.cfg)
	if err := fn(&c); err != nil {
		return Config{}, err
	}
	if err := validate(&c); err != nil {
		return Config{}, err
	}
	old := s.cfg
	s.cfg = c
	if err := s.saveLocked(); err != nil {
		s.cfg = old
		return Config{}, err
	}
	return cloneConfig(c), nil
}

func validate(c *Config) error {
	used := map[int]string{c.Settings.PanelPort: "panel", LocalPanelPort: "the local panel"}
	if c.Frida.Port < 1 || c.Frida.Port > 65535 || c.Frida.Port == c.Settings.PanelPort || c.Frida.Port == LocalPanelPort {
		return errors.New("Frida port must be 1-65535 and differ from the panel ports")
	}
	used[c.Frida.Port] = "Frida"
	if len(c.Frida.Token) < 12 {
		return errors.New("Frida token must be at least 12 characters")
	}
	if c.Settings.PanelPort == LocalPanelPort {
		return fmt.Errorf("port %d is reserved for the local panel", LocalPanelPort)
	}
	if c.Settings.PanelPort < 1 || c.Settings.PanelPort > 65535 {
		return errors.New("panel port must be 1-65535")
	}
	normalize(c)
	mt := &c.Maintenance
	if mt.ChargeStop < 50 || mt.ChargeStop > 100 || mt.ChargeStart < 0 || mt.ChargeStart >= mt.ChargeStop {
		return errors.New("charge limit: stop must be 50-100% and start below stop")
	}
	if mt.HeatPauseAt < 30 || mt.HeatPauseAt > 55 || mt.HeatResume >= mt.HeatPauseAt {
		return errors.New("heat pause: pause temperature must be 30-55°C and resume temperature below it")
	}
	if mt.CleanupHour < 0 || mt.CleanupHour > 23 || mt.RebootHour < 0 || mt.RebootHour > 23 || mt.RebootDay < 0 || mt.RebootDay > 6 {
		return errors.New("invalid schedule time")
	}
	au := &c.Automation
	if au.SelfCheckMin < 1 || au.SelfCheckMin > 120 {
		return errors.New("self-check interval must be 1-120 minutes")
	}
	if au.Report != "off" && au.Report != "daily" && au.Report != "weekly" {
		return errors.New("report must be off, daily or weekly")
	}
	if au.SpeedEvery != "daily" && au.SpeedEvery != "weekly" {
		return errors.New("speed test schedule must be daily or weekly")
	}
	if au.ReportHour < 0 || au.ReportHour > 23 || au.SpeedHour < 0 || au.SpeedHour > 23 || au.ReportDay < 0 || au.ReportDay > 6 || au.SpeedDay < 0 || au.SpeedDay > 6 {
		return errors.New("invalid report or speed test time")
	}
	if au.SpeedDropPct < 0 || au.SpeedDropPct > 100 || au.SpeedMinMbps < 0 {
		return errors.New("speed alert thresholds must be 0-100% and a positive Mbps value")
	}
	for i := range c.Listeners {
		l := &c.Listeners[i]
		l.Name = strings.TrimSpace(l.Name)
		if l.Type != "http" && l.Type != "socks5" {
			return fmt.Errorf("listener %q: type must be http or socks5", l.Name)
		}
		if l.Port < 1 || l.Port > 65535 {
			return fmt.Errorf("listener %q: port must be 1-65535", l.Name)
		}
		if other, ok := used[l.Port]; ok {
			return fmt.Errorf("port %d is already used by %s", l.Port, other)
		}
		used[l.Port] = "listener " + l.Name
		clean := l.AllowIPs[:0]
		for _, ip := range l.AllowIPs {
			ip = strings.TrimSpace(ip)
			if ip == "" {
				continue
			}
			if _, err := parseIPOrCIDR(ip); err != nil {
				return fmt.Errorf("listener %q: invalid IP/CIDR %q", l.Name, ip)
			}
			clean = append(clean, ip)
		}
		l.AllowIPs = clean
	}
	names := map[string]bool{}
	for i := range c.Users {
		u := &c.Users[i]
		u.Username = strings.TrimSpace(u.Username)
		if u.Username == "" || strings.ContainsAny(u.Username, ": ") || len(u.Username) > 255 {
			return errors.New("username must be non-empty, max 255 chars, without ':' or spaces")
		}
		if len(u.Password) < 4 || len(u.Password) > 255 {
			return fmt.Errorf("user %q: password must be 4-255 chars", u.Username)
		}
		if u.QuotaGB < 0 || u.MaxMbps < 0 || u.MaxConns < 0 || u.Expires < 0 {
			return fmt.Errorf("user %q: limits cannot be negative", u.Username)
		}
		if u.Username == selfCheckUser {
			return fmt.Errorf("username %q is reserved", u.Username)
		}
		if names[strings.ToLower(u.Username)] {
			return fmt.Errorf("username %q already exists", u.Username)
		}
		names[strings.ToLower(u.Username)] = true
	}
	return nil
}

func parseIPOrCIDR(s string) (*net.IPNet, error) {
	if !strings.Contains(s, "/") {
		ip := net.ParseIP(s)
		if ip == nil {
			return nil, errors.New("bad ip")
		}
		if ip.To4() != nil {
			s += "/32"
		} else {
			s += "/128"
		}
	}
	_, n, err := net.ParseCIDR(s)
	return n, err
}

// normalize replaces nil slices with empty ones so the UI always gets arrays.
func normalize(c *Config) {
	if c.Listeners == nil {
		c.Listeners = []Listener{}
	}
	if c.Users == nil {
		c.Users = []User{}
	}
	if c.Alerts.TelegramUsers == nil {
		c.Alerts.TelegramUsers = []TGUser{}
	}
	if c.Settings.ExtraDNS == nil {
		c.Settings.ExtraDNS = []string{}
	}
	for i := range c.Listeners {
		if c.Listeners[i].Users == nil {
			c.Listeners[i].Users = []string{}
		}
		if c.Listeners[i].AllowIPs == nil {
			c.Listeners[i].AllowIPs = []string{}
		}
	}
}
