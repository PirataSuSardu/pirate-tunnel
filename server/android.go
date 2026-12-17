package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// isRoot is true when the panel runs as root (Magisk service or the app in root
// mode). Without root (plain Android app) features that need system access are
// switched off and device info comes from the companion app (device.json).
var isRoot = os.Geteuid() == 0

// DeviceInfo is written every few seconds by the Android app (no-root mode).
type DeviceInfo struct {
	Time          int64    `json:"time"`
	BattLevel     int      `json:"batt_level"`
	BattTemp      float64  `json:"batt_temp"`
	BattStatus    string   `json:"batt_status"`
	BattHealth    string   `json:"batt_health"`
	Plugged       string   `json:"plugged"`
	BattTech      string   `json:"batt_tech"`
	BattVoltage   float64  `json:"batt_voltage"`
	BattCurrentMA int      `json:"batt_current_ma"`
	BattChargeMAh int      `json:"batt_charge_mah"`
	BattCycles    int      `json:"batt_cycles"`
	WifiUp        bool     `json:"wifi_up"`
	SSID          string   `json:"ssid"`
	RSSI          int      `json:"rssi"`
	LinkMbps      int      `json:"link_mbps"`
	FreqMHz       int      `json:"freq_mhz"`
	LocalIP       string   `json:"local_ip"`
	Gateway       string   `json:"gateway"`
	DNS           []string `json:"dns"`
}

func loadDeviceInfo(dir string) *DeviceInfo {
	if dir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "device.json"))
	if err != nil {
		return nil
	}
	var d DeviceInfo
	if json.Unmarshal(b, &d) != nil || time.Since(time.UnixMilli(d.Time)) > 2*time.Minute {
		return nil
	}
	return &d
}

// applyDeviceInfo fills fields the panel could not read itself.
func (m *Monitor) applyDeviceInfo(s *Sample) {
	d := loadDeviceInfo(m.dir)
	m.devDNS = nil
	if d == nil {
		return
	}
	if s.BattLevel == 0 && s.BattTemp == 0 {
		s.BattLevel, s.BattTemp, s.BattStatus, s.BattHealth = d.BattLevel, d.BattTemp, d.BattStatus, d.BattHealth
	}
	if s.Plugged == "" {
		s.Plugged = d.Plugged
	}
	if !s.WifiUp && s.SSID == "" {
		s.WifiUp, s.SSID, s.RSSI, s.LinkMbps, s.FreqMHz, s.LocalIP = d.WifiUp, d.SSID, d.RSSI, d.LinkMbps, d.FreqMHz, d.LocalIP
	}
	if s.Gateway == "" {
		s.Gateway = d.Gateway
	}
	for _, x := range d.DNS {
		if x = strings.TrimSpace(x); net.ParseIP(x) != nil {
			m.devDNS = append(m.devDNS, net.JoinHostPort(x, "53"))
		}
	}
}
