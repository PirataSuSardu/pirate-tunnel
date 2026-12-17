package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Apps that are safe to disable on a dedicated proxy phone (pm disable-user,
// fully reversible with pm enable). Only these can be toggled from the panel.
var bloatApps = []struct{ Pkg, Label string }{
	{"com.google.android.youtube", "YouTube"},
	{"com.google.android.apps.youtube.music", "YouTube Music"},
	{"com.google.android.gm", "Gmail"},
	{"com.google.android.apps.maps", "Maps"},
	{"com.google.android.apps.photos", "Google Photos"},
	{"com.google.android.apps.docs", "Google Drive"},
	{"com.google.android.calendar", "Calendar"},
	{"com.google.android.keep", "Keep"},
	{"com.google.android.videos", "Google TV"},
	{"com.google.android.apps.tachyon", "Meet"},
	{"com.google.android.apps.messaging", "Messages"},
	{"com.google.android.GoogleCamera", "Camera"},
	{"com.google.android.apps.recorder", "Recorder"},
	{"com.google.android.apps.wellbeing", "Digital Wellbeing"},
	{"com.google.android.apps.nbu.files", "Files by Google"},
	{"com.google.android.apps.wallpaper", "Wallpaper & style"},
	{"com.google.android.apps.aiwallpapers", "AI wallpapers"},
	{"com.google.android.googlequicksearchbox", "Google app / Assistant"},
	{"com.google.android.tts", "Speech services"},
	{"com.google.android.apps.safetyhub", "Personal Safety"},
	{"com.google.android.apps.subscriptions.red", "Google One"},
	{"com.google.android.apps.walletnfcrel", "Google Wallet"},
	{"com.amazon.avod.thirdpartyclient", "Prime Video"},
}

type AppInfo struct {
	Pkg      string `json:"pkg"`
	Label    string `json:"label"`
	Disabled bool   `json:"disabled"`
}

func pkgSet(args ...string) map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Split(run("pm", append([]string{"list", "packages"}, args...)...), "\n") {
		if p := strings.TrimPrefix(strings.TrimSpace(l), "package:"); p != "" {
			m[p] = true
		}
	}
	return m
}

func ListBloat() []AppInfo {
	all, dis := pkgSet(), pkgSet("-d")
	out := []AppInfo{}
	for _, a := range bloatApps {
		if all[a.Pkg] {
			out = append(out, AppInfo{a.Pkg, a.Label, dis[a.Pkg]})
		}
	}
	return out
}

func SetAppDisabled(pkg string, disable bool) bool {
	if !isRoot {
		return false
	}
	ok := false
	for _, a := range bloatApps {
		if a.Pkg == pkg {
			ok = true
		}
	}
	if !ok {
		return false
	}
	if disable {
		run("am", "force-stop", pkg)
		run("pm", "disable-user", "--user", "0", pkg)
	} else {
		run("pm", "enable", pkg)
	}
	return true
}

type ProcMem struct {
	Name string `json:"name"`
	MB   int    `json:"mb"`
}

type Resources struct {
	PanelRSSMB  float64   `json:"panel_rss_mb"`
	PanelCPUPct float64   `json:"panel_cpu_pct"`
	MemTotalMB  int       `json:"mem_total_mb"`
	MemAvailMB  int       `json:"mem_avail_mb"`
	Top         []ProcMem `json:"top"`
	CPUCaps     []string  `json:"cpu_caps"`
}

var lastCPU struct {
	ticks int64
	at    time.Time
}

func selfCPU() float64 {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
	if len(f) < 13 {
		return 0
	}
	ut, _ := strconv.ParseInt(f[11], 10, 64)
	st, _ := strconv.ParseInt(f[12], 10, 64)
	t := ut + st
	now := time.Now()
	pct := 0.0
	if !lastCPU.at.IsZero() {
		pct = float64(t-lastCPU.ticks) / 100 / now.Sub(lastCPU.at).Seconds() * 100
	}
	lastCPU.ticks, lastCPU.at = t, now
	return round1(pct)
}

func GetResources(s Sample) Resources {
	r := Resources{MemTotalMB: s.MemTotalMB, MemAvailMB: s.MemAvailMB, PanelCPUPct: selfCPU()}
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "VmRSS:") {
				kb, _ := strconv.Atoi(strings.Fields(l)[1])
				r.PanelRSSMB = round1(float64(kb) / 1024)
			}
		}
	}
	// top processes by PSS (on demand only: dumpsys meminfo is expensive)
	inSec := false
	for _, l := range strings.Split(run("dumpsys", "meminfo"), "\n") {
		if strings.HasPrefix(l, "Total PSS by process") {
			inSec = true
			continue
		}
		if inSec {
			if strings.TrimSpace(l) == "" || strings.HasPrefix(l, "Total PSS by OOM") {
				break
			}
			k, rest, ok := strings.Cut(strings.TrimSpace(l), "K: ")
			if !ok {
				continue
			}
			kb, _ := strconv.Atoi(strings.ReplaceAll(k, ",", ""))
			name := rest
			if i := strings.Index(name, " (pid"); i > 0 {
				name = name[:i]
			}
			r.Top = append(r.Top, ProcMem{name, kb / 1024})
			if len(r.Top) >= 15 {
				break
			}
		}
	}
	r.CPUCaps = cpuCapsInfo()
	return r
}

// ---------- Eco CPU: cap the fast cores (less heat; a proxy needs little CPU) ----------

func cpuPolicies() []string {
	p, _ := filepath.Glob("/sys/devices/system/cpu/cpufreq/policy*")
	sort.Strings(p)
	return p
}

func cpuCapsInfo() []string {
	out := []string{}
	for _, p := range cpuPolicies() {
		cur, max := readInt(p+"/scaling_max_freq"), readInt(p+"/cpuinfo_max_freq")
		out = append(out, filepath.Base(p)+": "+strconv.Itoa(cur/1000)+" / "+strconv.Itoa(max/1000)+" MHz")
	}
	return out
}

// applyEcoCPU caps every policy whose max is above 2 GHz to ~60% (never below 1.2 GHz).
func applyEcoCPU(on bool) {
	for _, p := range cpuPolicies() {
		max := readInt(p + "/cpuinfo_max_freq")
		if max <= 0 {
			continue
		}
		target := max
		if on && max > 2000000 {
			target = 0
			want := max * 6 / 10
			if want < 1200000 {
				want = 1200000
			}
			b, _ := os.ReadFile(p + "/scaling_available_frequencies")
			for _, f := range strings.Fields(string(b)) {
				v, _ := strconv.Atoi(f)
				if v <= want && v > target {
					target = v
				}
			}
			if target == 0 {
				target = want
			}
		}
		if readInt(p+"/scaling_max_freq") != target {
			writeInt(p+"/scaling_max_freq", target)
		}
	}
}

// applyLean sets UI-related system settings that cost CPU/power on a headless phone.
func applyLean(c Maintenance) {
	if c.LeanAnimations {
		for _, k := range []string{"window_animation_scale", "transition_animation_scale", "animator_duration_scale"} {
			run("settings", "put", "global", k, "0")
		}
	} else if strings.TrimSpace(run("settings", "get", "global", "window_animation_scale")) == "0" {
		for _, k := range []string{"window_animation_scale", "transition_animation_scale", "animator_duration_scale"} {
			run("settings", "put", "global", k, "1")
		}
	}
	if c.LeanScreen {
		run("settings", "put", "secure", "doze_always_on", "0")
		run("settings", "put", "system", "screen_off_timeout", "15000")
	}
}
