package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Per-user limits: monthly data quota, speed cap, max connections, expiry date.
// Monthly usage is kept in usage.json so it survives restarts and updates.

var errQuota = errors.New("monthly data limit reached")

// rateLimiter is a token bucket shared by all connections of one user.
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second
	tokens float64
	last   time.Time
}

func (l *rateLimiter) setRate(r float64) {
	l.mu.Lock()
	l.rate = r
	l.mu.Unlock()
}

func (l *rateLimiter) wait(n int) {
	l.mu.Lock()
	if l.rate <= 0 {
		l.mu.Unlock()
		return
	}
	now := time.Now()
	burst := l.rate / 4
	if burst < 64<<10 {
		burst = 64 << 10
	}
	if l.last.IsZero() {
		l.tokens = burst
	} else {
		l.tokens += now.Sub(l.last).Seconds() * l.rate
		if l.tokens > burst {
			l.tokens = burst
		}
	}
	l.last = now
	l.tokens -= float64(n)
	var d time.Duration
	if l.tokens < 0 {
		d = time.Duration(-l.tokens / l.rate * float64(time.Second))
	}
	l.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
}

func thisMonth() string { return time.Now().Format("2006-01") }

type usageFile struct {
	Month    string            `json:"month"`
	Bytes    map[string]int64  `json:"bytes"`    // username -> bytes this month
	Notified map[string]string `json:"notified"` // username -> what was already announced
}

type Usage struct {
	mu       sync.Mutex
	path     string
	month    string
	notified map[string]string
}

// applyLimits copies the configured limits onto the live per-user stats.
func (m *Manager) applyLimits(c Config) {
	for _, u := range c.Users {
		us := m.Stats.user(u.Username)
		us.quota.Store(int64(u.QuotaGB * 1e9))
		rate := u.MaxMbps * 125000 // Mbit/s -> bytes/s
		for _, l := range []*rateLimiter{&us.limUp, &us.limDown} {
			l.setRate(rate)
		}
		us.capped.Store(rate > 0)
	}
}

// checkLimits returns why a user with a valid password may not connect right now.
func (m *Manager) checkLimits(u User, us *UserStat) string {
	if u.Expires > 0 && time.Now().Unix() >= u.Expires {
		return "account expired"
	}
	if q := us.quota.Load(); q > 0 && us.Month.Load() >= q {
		return errQuota.Error()
	}
	if u.MaxConns > 0 && us.Conns.Load() >= int64(u.MaxConns) {
		return fmt.Sprintf("too many connections (max %d)", u.MaxConns)
	}
	return ""
}

func (m *Manager) loadUsage(dir string) {
	u := &Usage{path: filepath.Join(dir, "usage.json"), month: thisMonth(), notified: map[string]string{}}
	var f usageFile
	if b, err := os.ReadFile(u.path); err == nil && json.Unmarshal(b, &f) == nil && f.Month == u.month {
		for name, n := range f.Bytes {
			m.Stats.user(name).Month.Store(n)
		}
		if f.Notified != nil {
			u.notified = f.Notified
		}
	}
	m.usage = u
}

func (m *Manager) saveUsage() {
	u := m.usage
	if u == nil {
		return
	}
	f := usageFile{Month: u.month, Bytes: map[string]int64{}, Notified: map[string]string{}}
	m.Stats.mu.Lock()
	for name, s := range m.Stats.users {
		if n := s.Month.Load(); n > 0 {
			f.Bytes[name] = n
		}
	}
	m.Stats.mu.Unlock()
	u.mu.Lock()
	f.Month = u.month
	for k, v := range u.notified {
		f.Notified[k] = v
	}
	u.mu.Unlock()
	if b, err := json.Marshal(f); err == nil {
		tmp := u.path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			os.Rename(tmp, u.path)
		}
	}
}

// ResetUsage sets a user's monthly counter back to zero.
func (m *Manager) ResetUsage(username string) {
	m.Stats.user(username).Month.Store(0)
	if m.usage != nil {
		m.usage.mu.Lock()
		delete(m.usage.notified, username)
		m.usage.mu.Unlock()
	}
	m.saveUsage()
}

// RunUsage saves usage every minute, starts a new month on the 1st and
// announces users that hit their quota, are about to expire or have expired.
func (m *Manager) RunUsage(dir string, notify func(level, title, body string)) {
	if m.usage == nil {
		m.loadUsage(dir)
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for range t.C {
		u := m.usage
		if mo := thisMonth(); mo != u.month {
			m.Stats.mu.Lock()
			for _, s := range m.Stats.users {
				s.Month.Store(0)
			}
			m.Stats.mu.Unlock()
			u.mu.Lock()
			u.month, u.notified = mo, map[string]string{}
			u.mu.Unlock()
			log.Printf("usage: new month %s, counters reset", mo)
		}
		now := time.Now().Unix()
		for _, usr := range m.store.Get().Users {
			s := m.Stats.user(usr.Username)
			var key, level, title, body string
			switch {
			case usr.Expires > 0 && now >= usr.Expires:
				key, level, title = fmt.Sprintf("expired:%d", usr.Expires), "warn", "User expired"
				body = fmt.Sprintf("Proxy user %s expired on %s and can no longer connect.", usr.Username, time.Unix(usr.Expires, 0).Format("Mon 2 Jan 15:04"))
			case usr.Expires > 0 && usr.Expires-now < 3*86400:
				key, level, title = fmt.Sprintf("expiring:%d", usr.Expires), "info", "User expires soon"
				body = fmt.Sprintf("Proxy user %s expires on %s.", usr.Username, time.Unix(usr.Expires, 0).Format("Mon 2 Jan 15:04"))
			case s.quota.Load() > 0 && s.Month.Load() >= s.quota.Load():
				key, level, title = "quota:"+u.month, "warn", "Data limit reached"
				body = fmt.Sprintf("Proxy user %s used %s this month (limit %g GB) and is blocked until the 1st.", usr.Username, fmtBytes(s.Month.Load()), usr.QuotaGB)
			case s.quota.Load() > 0 && s.Month.Load() >= s.quota.Load()*9/10:
				key, level, title = "quota90:"+u.month, "info", "Data limit almost reached"
				body = fmt.Sprintf("Proxy user %s used %s of %g GB this month.", usr.Username, fmtBytes(s.Month.Load()), usr.QuotaGB)
			}
			if key == "" {
				continue
			}
			u.mu.Lock()
			seen := u.notified[usr.Username] == key
			u.notified[usr.Username] = key
			u.mu.Unlock()
			if !seen && notify != nil {
				notify(level, title, body)
			}
		}
		m.saveUsage()
	}
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1e12:
		return fmt.Sprintf("%.2f TB", float64(n)/1e12)
	case n >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.0f MB", float64(n)/1e6)
	default:
		return fmt.Sprintf("%d kB", n/1000)
	}
}
