package main

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Proxy self-check: every few minutes the panel sends a small request through
// each of its own listeners. If a listener fails while the internet itself
// works, it is restarted and the owner is told.

const checkURL = "http://connectivitycheck.gstatic.com/generate_204"

type CheckState struct {
	OK       bool   `json:"ok"`
	At       int64  `json:"at"`
	Err      string `json:"err,omitempty"`
	Fails    int    `json:"fails"`
	Restarts int    `json:"restarts"`
	Skipped  bool   `json:"skipped,omitempty"` // no internet, not tested
	alerted  bool
}

// SelfCheckStats is used by the report.
type SelfCheckStats struct{ Fails, Restarts int }

func (m *Manager) testListener(l Listener) error {
	scheme := "http"
	if l.Type == "socks5" {
		scheme = "socks5"
	}
	pu := &url.URL{Scheme: scheme, Host: "127.0.0.1:" + strconv.Itoa(l.Port), User: url.UserPassword(selfCheckUser, m.selfPw)}
	cl := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true}}
	return getNoContent(cl)
}

func (m *Manager) testDirect() error {
	cl := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: m.dialer.DialContext, DisableKeepAlives: true}}
	return getNoContent(cl)
}

func getNoContent(cl *http.Client) error {
	resp, err := cl.Get(checkURL)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("unexpected answer %s", resp.Status)
	}
	return nil
}

// Checks returns the last self-check result per listener id.
func (m *Manager) Checks() map[string]CheckState {
	out := map[string]CheckState{}
	m.checks.Range(func(k, v any) bool {
		out[k.(string)] = v.(CheckState)
		return true
	})
	return out
}

func (m *Manager) checkOnce(notify func(level, title, body string), stats func(fail, restart bool)) {
	running := map[string]bool{}
	for _, s := range m.States() {
		if s.Running {
			running[s.ID] = true
		}
	}
	internet := -1 // unknown until needed
	for _, l := range m.store.Get().Listeners {
		if !l.Enabled || !running[l.ID] {
			m.checks.Delete(l.ID)
			continue
		}
		var st CheckState
		if v, ok := m.checks.Load(l.ID); ok {
			st = v.(CheckState)
		}
		st.At = time.Now().Unix()
		err := m.testListener(l)
		if err == nil {
			if st.alerted {
				notify("ok", "Proxy self-check", fmt.Sprintf("%s (port %d) works again.", l.Name, l.Port))
			}
			st.OK, st.Err, st.Fails, st.Skipped, st.alerted = true, "", 0, false, false
			m.checks.Store(l.ID, st)
			continue
		}
		if internet == -1 {
			internet = 0
			if m.testDirect() == nil {
				internet = 1
			}
		}
		if internet == 0 { // the line is down, not the proxy
			st.Skipped, st.Err = true, "no internet"
			m.checks.Store(l.ID, st)
			continue
		}
		st.OK, st.Skipped, st.Err = false, false, err.Error()
		st.Fails++
		stats(true, false)
		log.Printf("self-check: %s (port %d) failed (%d): %v", l.Name, l.Port, st.Fails, err)
		if st.Fails >= 2 {
			m.RestartOne(l.ID)
			st.Restarts++
			stats(false, true)
			time.Sleep(3 * time.Second)
			if err2 := m.testListener(l); err2 == nil {
				notify("info", "Proxy self-check", fmt.Sprintf("%s (port %d) did not answer and was restarted. It works again.", l.Name, l.Port))
				st.OK, st.Err, st.Fails = true, "", 0
			} else if !st.alerted {
				notify("warn", "Proxy self-check", fmt.Sprintf("%s (port %d) does not work, even after a restart: %v", l.Name, l.Port, err2))
				st.alerted = true
			}
		}
		m.checks.Store(l.ID, st)
	}
}

// RunSelfCheck runs the check on the configured interval.
func (m *Manager) RunSelfCheck(notify func(level, title, body string), stats func(fail, restart bool)) {
	time.Sleep(90 * time.Second) // let Wi-Fi and the listeners settle after start
	for {
		a := m.store.Get().Automation
		if a.SelfCheck {
			m.checkOnce(notify, stats)
		} else {
			m.checks.Range(func(k, _ any) bool { m.checks.Delete(k); return true })
		}
		mins := a.SelfCheckMin
		if mins < 1 {
			mins = 5
		}
		if a.BatterySaver && m.onBattery != nil && m.onBattery() && mins < 15 {
			mins = 15
		}
		time.Sleep(time.Duration(mins) * time.Minute)
	}
}
