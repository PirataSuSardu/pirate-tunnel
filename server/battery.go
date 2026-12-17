package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BatteryInfo is a detailed battery health report. Fields the phone does not
// expose stay zero/empty and are hidden in the UI.
type BatteryInfo struct {
	Source      string  `json:"source"` // "sysfs" (root) or "app"
	Level       int     `json:"level"`
	Status      string  `json:"status"`
	Health      string  `json:"health"`
	Technology  string  `json:"technology"`
	TempC       float64 `json:"temp_c"`
	VoltageV    float64 `json:"voltage_v"`
	CurrentMA   int     `json:"current_ma"` // + charging, - discharging
	PowerW      float64 `json:"power_w"`
	ChargeMAh   int     `json:"charge_mah"`      // charge left now
	FullMAh     int     `json:"full_mah"`        // what a full charge holds today
	DesignMAh   int     `json:"design_mah"`      // what it held when new
	CapacityPct float64 `json:"capacity_pct"`    // full / design
	VendorPct   int     `json:"vendor_pct"`      // manufacturer health index (Pixel)
	Cycles      int     `json:"cycles"`          // charge cycles
	Cycles30d   int     `json:"cycles_30d"`      // cycles in the last 30 days (from history)
	ResistanceM int     `json:"resistance_mohm"` // internal resistance
	RuntimeH    float64 `json:"runtime_h"`       // estimated hours on battery at current drain
	Plugged     string  `json:"plugged"`
	ChargerV    float64 `json:"charger_v"`
	ChargerMA   int     `json:"charger_ma"`
	Made        int64   `json:"made"`      // manufacturing date (unix)
	FirstUse    int64   `json:"first_use"` // first use date (unix)
	AgeDays     int     `json:"age_days"`
	Rating      string  `json:"rating"` // Excellent / Good / Worn / Replace soon
	Advice      string  `json:"advice"`
}

const psBatt = "/sys/class/power_supply/battery/"

func sysStr(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func sysNum(p string) (int64, bool) {
	v, err := strconv.ParseInt(sysStr(p), 10, 64)
	return v, err == nil
}

// battery history: one point per day, used for the 30-day cycle count.
type battPoint struct {
	Time   int64   `json:"t"`
	Cycles int     `json:"c"`
	CapPct float64 `json:"p,omitempty"`
}

var battHistMu sync.Mutex

func battHistory(dir string, b *BatteryInfo) {
	if dir == "" || b.Cycles <= 0 {
		return
	}
	battHistMu.Lock()
	defer battHistMu.Unlock()
	f := filepath.Join(dir, "battery-history.json")
	var h []battPoint
	if raw, err := os.ReadFile(f); err == nil {
		_ = json.Unmarshal(raw, &h)
	}
	now := time.Now().Unix()
	if len(h) == 0 || now-h[len(h)-1].Time >= 86400 {
		h = append(h, battPoint{Time: now, Cycles: b.Cycles, CapPct: b.CapacityPct})
		if len(h) > 400 {
			h = h[len(h)-400:]
		}
		if raw, err := json.Marshal(h); err == nil {
			_ = os.WriteFile(f, raw, 0o600)
		}
	}
	// oldest point that is at most ~30 days old
	for _, p := range h {
		if now-p.Time <= 31*86400 {
			if d := b.Cycles - p.Cycles; d >= 0 {
				b.Cycles30d = d
			}
			break
		}
	}
}

// ReadBattery collects a battery report: from sysfs when running as root,
// otherwise from what the Android app writes to device.json.
func ReadBattery(dir string) BatteryInfo {
	var b BatteryInfo
	if v, ok := sysNum(psBatt + "capacity"); ok && isRoot {
		b.Source = "sysfs"
		b.Level = int(v)
		b.Status = sysStr(psBatt + "status")
		b.Health = sysStr(psBatt + "health")
		b.Technology = sysStr(psBatt + "technology")
		if t, ok := sysNum(psBatt + "temp"); ok {
			b.TempC = float64(t) / 10
		}
		if v, ok := sysNum(psBatt + "voltage_now"); ok {
			b.VoltageV = float64(v) / 1e6
		}
		cur, ok := sysNum(psBatt + "current_avg")
		if !ok || cur == 0 {
			cur, _ = sysNum(psBatt + "current_now")
		}
		b.CurrentMA = int(cur / 1000)
		if v, ok := sysNum(psBatt + "charge_counter"); ok {
			b.ChargeMAh = int(v / 1000)
		}
		if v, ok := sysNum(psBatt + "charge_full"); ok && v > 0 {
			b.FullMAh = int(v / 1000)
		}
		if v, ok := sysNum(psBatt + "charge_full_design"); ok && v > 0 {
			b.DesignMAh = int(v / 1000)
		}
		if v, ok := sysNum(psBatt + "cycle_count"); ok {
			b.Cycles = int(v)
		}
		if v, ok := sysNum(psBatt + "health_index"); ok && v > 0 && v <= 100 {
			b.VendorPct = int(v)
		}
		if v, ok := sysNum(psBatt + "resistance_avg"); ok && v > 0 {
			b.ResistanceM = int(v / 1000)
		} else if v, ok := sysNum(psBatt + "resistance"); ok && v > 0 {
			b.ResistanceM = int(v / 1000)
		}
		if v, ok := sysNum(psBatt + "manufacturing_date"); ok && v > 1e9 {
			b.Made = v
		}
		if v, ok := sysNum(psBatt + "first_usage_date"); ok && v > 1e9 {
			b.FirstUse = v
		}
		for _, p := range []struct{ dev, name string }{{"usb", "USB"}, {"wireless", "Wireless"}, {"dc", "AC"}} {
			if sysStr("/sys/class/power_supply/"+p.dev+"/present") == "1" || sysStr("/sys/class/power_supply/"+p.dev+"/online") == "1" {
				b.Plugged = p.name
				if v, ok := sysNum("/sys/class/power_supply/" + p.dev + "/voltage_now"); ok && v > 0 {
					b.ChargerV = float64(v) / 1e6
				}
				if v, ok := sysNum("/sys/class/power_supply/" + p.dev + "/current_now"); ok && v > 0 {
					b.ChargerMA = int(v / 1000)
				}
				break
			}
		}
	} else if d := loadDeviceInfo(dir); d != nil {
		b.Source = "app"
		b.Level, b.Status, b.Health, b.TempC, b.Plugged = d.BattLevel, d.BattStatus, d.BattHealth, d.BattTemp, d.Plugged
		b.Technology, b.VoltageV, b.CurrentMA, b.ChargeMAh, b.Cycles = d.BattTech, d.BattVoltage, d.BattCurrentMA, d.BattChargeMAh, d.BattCycles
	}

	// Some kernels report current in the opposite sign; trust the status.
	if b.Status == "Discharging" && b.CurrentMA > 0 || b.Status == "Charging" && b.CurrentMA < 0 {
		b.CurrentMA = -b.CurrentMA
	}
	if b.VoltageV > 0 && b.CurrentMA != 0 {
		b.PowerW = math.Round(b.VoltageV*float64(b.CurrentMA)/10) / 100
	}
	if b.FullMAh > 0 && b.DesignMAh > 0 {
		b.CapacityPct = math.Round(float64(b.FullMAh)*1000/float64(b.DesignMAh)) / 10
	}
	if b.CurrentMA < 0 && b.ChargeMAh > 0 {
		b.RuntimeH = math.Round(float64(b.ChargeMAh)/float64(-b.CurrentMA)*10) / 10
	}
	if since := b.FirstUse; since > 0 || b.Made > 0 {
		if since == 0 {
			since = b.Made
		}
		b.AgeDays = int((time.Now().Unix() - since) / 86400)
	}
	battHistory(dir, &b)
	b.Rating, b.Advice = rateBattery(b)
	return b
}

func rateBattery(b BatteryInfo) (string, string) {
	pct := b.CapacityPct
	if b.VendorPct > 0 && (pct == 0 || float64(b.VendorPct) < pct) {
		pct = float64(b.VendorPct)
	}
	h := strings.ToLower(b.Health)
	switch {
	case h != "" && h != "good" && h != "unknown":
		return "Problem", "The phone reports battery health \"" + b.Health + "\". Check it and consider replacing the battery."
	case pct == 0:
		return "", ""
	case pct >= 90:
		return "Excellent", fmt.Sprintf("Holds %.0f%% of its original capacity.", pct)
	case pct >= 80:
		return "Good", fmt.Sprintf("Holds %.0f%% of its original capacity. Normal wear.", pct)
	case pct >= 70:
		return "Worn", fmt.Sprintf("Holds %.0f%% of its original capacity. Fine on a charger, but a power cut drains it faster.", pct)
	default:
		return "Replace soon", fmt.Sprintf("Holds only %.0f%% of its original capacity. Plan a battery replacement; watch for swelling.", pct)
	}
}
