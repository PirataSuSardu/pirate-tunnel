package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Reporter keeps running totals between reports (uptime, outages, traffic per
// user, self-check results), sends the daily/weekly report and runs the
// scheduled speed test.

type reportState struct {
	Since      int64            `json:"since"`
	Observed   int64            `json:"observed"`    // seconds the panel was running
	OfflineSec int64            `json:"offline_sec"` // seconds without internet while running
	Outages    int              `json:"outages"`
	Restarts   int              `json:"restarts"` // phone restarts
	SelfFails  int              `json:"self_fails"`
	SelfRest   int              `json:"self_restarts"`
	Traffic    map[string]int64 `json:"traffic"` // per user, bytes
	LastReport string           `json:"last_report"`
	LastSpeed  string           `json:"last_speed"`
}

type Reporter struct {
	mu      sync.Mutex
	path    string
	st      reportState
	store   *Store
	mon     *Monitor
	mgr     *Manager
	speed   *SpeedTest
	alert   *Alerter
	last    map[string]int64
	online  bool
	started bool
}

func NewReporter(dir string, store *Store, mon *Monitor, mgr *Manager, speed *SpeedTest, alert *Alerter) *Reporter {
	r := &Reporter{path: filepath.Join(dir, "report-state.json"), store: store, mon: mon, mgr: mgr, speed: speed, alert: alert,
		last: map[string]int64{}, online: true}
	if b, err := os.ReadFile(r.path); err == nil {
		_ = json.Unmarshal(b, &r.st)
	}
	if r.st.Since == 0 {
		r.st.Since = time.Now().Unix()
	}
	if r.st.Traffic == nil {
		r.st.Traffic = map[string]int64{}
	}
	return r
}

func (r *Reporter) saveLocked() {
	if b, err := json.Marshal(r.st); err == nil {
		tmp := r.path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			os.Rename(tmp, r.path)
		}
	}
}

func (r *Reporter) NoteRestart() {
	r.mu.Lock()
	r.st.Restarts++
	r.saveLocked()
	r.mu.Unlock()
}

func (r *Reporter) NoteSelfCheck(fail, restart bool) {
	r.mu.Lock()
	if fail {
		r.st.SelfFails++
	}
	if restart {
		r.st.SelfRest++
	}
	r.mu.Unlock()
}

func (r *Reporter) tick(n int) {
	s := r.mon.Current()
	online := s.WifiUp && s.PublicIP != ""
	r.mu.Lock()
	r.st.Observed += 60
	if !online {
		r.st.OfflineSec += 60
		if r.online {
			r.st.Outages++
		}
	}
	r.online = online
	for _, u := range r.mgr.Stats.Snapshot() {
		tot := u.BytesUp + u.BytesDown
		d := tot - r.last[u.Username]
		if d < 0 || !r.started {
			d = 0 // first tick after start: counters begin at zero anyway
			if !r.started {
				d = tot
			}
		}
		r.last[u.Username] = tot
		if d > 0 {
			r.st.Traffic[u.Username] += d
		}
	}
	r.started = true
	if n%5 == 0 {
		r.saveLocked()
	}
	r.mu.Unlock()
}

func dayKey(t time.Time) string { return t.Format("2006-01-02") }

// Text builds the report for the period since the last report.
func (r *Reporter) Text() string {
	r.mu.Lock()
	st := r.st
	traffic := map[string]int64{}
	for k, v := range r.st.Traffic {
		traffic[k] = v
	}
	r.mu.Unlock()

	now := time.Now()
	period := now.Unix() - st.Since
	if period < 60 {
		period = 60
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s → %s (%s)\n", time.Unix(st.Since, 0).Format("Mon 2 Jan 15:04"), now.Format("Mon 2 Jan 15:04"), fmtDur(time.Duration(period)*time.Second))

	// offline + time the phone/panel was not running (2 min grace: the counter ticks once a minute)
	down := st.OfflineSec + max(0, period-st.Observed-120)
	if down > period {
		down = period
	}
	pct := 100 * float64(period-down) / float64(period)
	icon := "🟢"
	if pct < 99 {
		icon = "🟠"
	}
	if pct < 90 {
		icon = "🔴"
	}
	fmt.Fprintf(&sb, "%s Online %.1f%%", icon, pct)
	if st.Outages > 0 || down > 120 {
		fmt.Fprintf(&sb, " · %d outage(s), %s offline", st.Outages, fmtDur(time.Duration(down)*time.Second))
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "🔁 Phone restarts: %d · self-check: %d failure(s), %d restart(s)\n", st.Restarts, st.SelfFails, st.SelfRest)

	// traffic per user
	type ut struct {
		name string
		n    int64
	}
	var list []ut
	var total int64
	for k, v := range traffic {
		if k == selfCheckUser {
			continue
		}
		list = append(list, ut{k, v})
		total += v
	}
	sort.Slice(list, func(i, j int) bool { return list[i].n > list[j].n })
	fmt.Fprintf(&sb, "📊 Traffic: %s", fmtBytes(total))
	users := map[string]User{}
	for _, u := range r.store.Get().Users {
		users[u.Username] = u
	}
	for i, u := range list {
		if i == 10 {
			fmt.Fprintf(&sb, "\n   … and %d more", len(list)-10)
			break
		}
		line := fmt.Sprintf("\n   %s: %s", u.name, fmtBytes(u.n))
		if cu, ok := users[u.name]; ok && cu.QuotaGB > 0 {
			line += fmt.Sprintf(" (month %s / %g GB)", fmtBytes(r.mgr.Stats.user(u.name).Month.Load()), cu.QuotaGB)
		}
		sb.WriteString(line)
	}
	sb.WriteString("\n")

	b := ReadBattery(filepath.Dir(r.store.path))
	if b.Source == "" {
		goto speed
	}
	fmt.Fprintf(&sb, "🔋 Battery %d%% · %.1f°C", b.Level, b.TempC)
	if b.CapacityPct > 0 {
		fmt.Fprintf(&sb, " · health %.0f%%", b.CapacityPct)
	}
	if b.Cycles > 0 {
		fmt.Fprintf(&sb, " · %d cycles", b.Cycles)
	}
	if b.Plugged == "" {
		sb.WriteString(" · ⚠️ no charger")
	}
	sb.WriteString("\n")

speed:
	if r.speed != nil {
		var n int
		var sum float64
		var lastOK *SpeedResult
		hist := r.speed.State().History
		for i := range hist {
			h := hist[i]
			if h.Error != "" || h.DownMbps <= 0 {
				continue
			}
			if lastOK == nil {
				lastOK = &hist[i]
			}
			if h.Time >= st.Since {
				n++
				sum += h.DownMbps
			}
		}
		if lastOK != nil {
			fmt.Fprintf(&sb, "⚡ Speed: ↓ %.0f / ↑ %.0f Mbps (%s)", lastOK.DownMbps, lastOK.UpMbps, time.Unix(lastOK.Time, 0).Format("Mon 2 Jan 15:04"))
			if n > 1 {
				fmt.Fprintf(&sb, " · average ↓ %.0f Mbps over %d tests", sum/float64(n), n)
			}
			sb.WriteString("\n")
		}
	}
	s := r.mon.Current()
	fmt.Fprintf(&sb, "🌐 Public IP %s", s.PublicIP)
	if s.SSID != "" {
		fmt.Fprintf(&sb, " · Wi-Fi %s", s.SSID)
	}
	return sb.String()
}

func (r *Reporter) sendReport(kind string) {
	title := "Daily report"
	if kind == "weekly" {
		title = "Weekly report"
	}
	r.alert.emit("info", title, r.Text())
	r.mu.Lock()
	r.st = reportState{Since: time.Now().Unix(), Traffic: map[string]int64{}, LastReport: dayKey(time.Now()), LastSpeed: r.st.LastSpeed}
	r.saveLocked()
	r.mu.Unlock()
}

func due(now time.Time, every string, hour, day int, last string) bool {
	if now.Hour() != hour || dayKey(now) == last {
		return false
	}
	return every == "daily" || int(now.Weekday()) == day
}

// Run ticks every minute.
func (r *Reporter) Run() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	n := 0
	for range t.C {
		n++
		r.tick(n)
		a := r.store.Get().Automation
		now := time.Now()
		r.mu.Lock()
		lastRep, lastSpeed := r.st.LastReport, r.st.LastSpeed
		r.mu.Unlock()
		if a.Report != "off" && due(now, a.Report, a.ReportHour, a.ReportDay, lastRep) {
			r.sendReport(a.Report)
		}
		if a.SpeedAuto && due(now, a.SpeedEvery, a.SpeedHour, a.SpeedDay, lastSpeed) && !r.speed.State().Running {
			s := r.mon.Current()
			if onBatterySaver(r.store, s) { // skip: a test costs a lot of power and data
				r.mu.Lock()
				r.st.LastSpeed = dayKey(now)
				r.saveLocked()
				r.mu.Unlock()
				log.Printf("scheduled speed test skipped: on battery")
				continue
			}
			// do not disturb heavy proxy use; try again in a later minute of this hour
			if s.RateDown+s.RateUp > 2e6 && now.Minute() < 50 {
				continue
			}
			r.mu.Lock()
			r.st.LastSpeed = dayKey(now)
			r.saveLocked()
			r.mu.Unlock()
			go r.scheduledSpeed(a)
		}
	}
}

func (r *Reporter) scheduledSpeed(a Automation) {
	if err := r.speed.Start(false); err != nil {
		log.Printf("scheduled speed test not started: %v", err)
		r.alert.emit("warn", "Scheduled speed test", "Not started: "+err.Error())
		return
	}
	time.Sleep(2 * time.Second)
	for r.speed.State().Running {
		time.Sleep(2 * time.Second)
	}
	st := r.speed.State()
	cur := st.Current
	if cur.Error != "" || cur.DownMbps <= 0 {
		r.alert.emit("warn", "Scheduled speed test", "The test failed: "+cur.Error)
		return
	}
	var prev []float64
	for _, h := range st.History {
		if h.Time == cur.Time || h.Error != "" || h.DownMbps <= 0 {
			continue
		}
		prev = append(prev, h.DownMbps)
		if len(prev) == 7 {
			break
		}
	}
	usual := 0.0
	if len(prev) >= 2 {
		sort.Float64s(prev)
		usual = prev[len(prev)/2]
	}
	slow := ""
	if a.SpeedMinMbps > 0 && cur.DownMbps < a.SpeedMinMbps {
		slow = fmt.Sprintf("below your minimum of %.0f Mbps", a.SpeedMinMbps)
	} else if usual > 0 && a.SpeedDropPct > 0 && cur.DownMbps < usual*float64(a.SpeedDropPct)/100 {
		slow = fmt.Sprintf("usually about %.0f Mbps", usual)
	}
	if slow != "" {
		r.alert.emit("warn", "Line slower than usual", fmt.Sprintf("Scheduled speed test: ↓ %.0f / ↑ %.0f Mbps, ping %.0f ms (%s).", cur.DownMbps, cur.UpMbps, cur.PingMs, slow))
	} else {
		log.Printf("scheduled speed test ok: %.0f/%.0f Mbps", cur.DownMbps, cur.UpMbps)
	}
}

// onBatterySaver is true when battery mode is enabled and no charger is connected.
func onBatterySaver(store *Store, s Sample) bool {
	return store.Get().Automation.BatterySaver && s.Plugged == "" && s.BattLevel > 0
}
