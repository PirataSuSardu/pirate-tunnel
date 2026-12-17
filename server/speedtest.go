package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Speed test against Cloudflare's speed endpoints, measured from the phone
// over its own (Wi-Fi) connection.

const (
	stBase        = "https://speed.cloudflare.com"
	stDownStreams = 6
	stUpStreams   = 4
	stDownSecs    = 10
	stUpSecs      = 8
	stWarmupSecs  = 2
)

type SpeedResult struct {
	Time      int64   `json:"time"`
	PingMs    float64 `json:"ping_ms"`
	JitterMs  float64 `json:"jitter_ms"`
	DownMbps  float64 `json:"down_mbps"`
	UpMbps    float64 `json:"up_mbps"`
	DataMB    float64 `json:"data_mb"`
	Server    string  `json:"server"`
	SSID      string  `json:"ssid"`
	PublicIP  string  `json:"public_ip"`
	Error     string  `json:"error,omitempty"`
	Engine    string  `json:"engine"`
	ResultURL string  `json:"result_url,omitempty"`
}

type SpeedState struct {
	Running  bool          `json:"running"`
	Phase    string        `json:"phase"` // ping | download | upload | done | error
	Progress float64       `json:"progress"`
	LiveMbps float64       `json:"live_mbps"`
	Current  SpeedResult   `json:"current"`
	History  []SpeedResult `json:"history"`
	Engine   string        `json:"engine"`
	Ookla    bool          `json:"ookla_installed"`
}

type SpeedTest struct {
	mu    sync.Mutex
	state SpeedState
	path  string
	mgr   *Manager
	mon   *Monitor
	store *Store
}

func NewSpeedTest(dir string, mgr *Manager, mon *Monitor, store *Store) *SpeedTest {
	st := &SpeedTest{path: filepath.Join(dir, "speedtests.json"), mgr: mgr, mon: mon, store: store}
	if b, err := os.ReadFile(st.path); err == nil {
		json.Unmarshal(b, &st.state.History)
	}
	if st.state.History == nil {
		st.state.History = []SpeedResult{}
	}
	return st
}

func (st *SpeedTest) State() SpeedState {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.state
	s.History = append([]SpeedResult{}, st.state.History...)
	s.Engine = st.engine()
	s.Ookla = st.OoklaInstalled()
	return s
}

func (st *SpeedTest) set(fn func(s *SpeedState)) {
	st.mu.Lock()
	fn(&st.state)
	st.mu.Unlock()
}

func (st *SpeedTest) Start(allowMobile bool) error {
	cur := st.mon.Current()
	if !cur.WifiUp && !allowMobile {
		return errors.New("Wi-Fi is not connected: the test would use mobile data")
	}
	st.mu.Lock()
	if st.state.Running {
		st.mu.Unlock()
		return errors.New("a speed test is already running")
	}
	st.state.Running = true
	st.state.Phase = "ping"
	st.state.Progress = 0
	st.state.LiveMbps = 0
	st.state.Current = SpeedResult{Time: time.Now().Unix(), SSID: cur.SSID, PublicIP: cur.PublicIP}
	st.mu.Unlock()
	go st.run()
	return nil
}

func (st *SpeedTest) client() *http.Client {
	tr := &http.Transport{
		DialContext:         st.mgr.dialer.DialContext,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{}, // force HTTP/1.1: one TCP connection per stream
		MaxIdleConnsPerHost: 16,
		DisableCompression:  true,
	}
	return &http.Client{Transport: uaTransport{tr}, Timeout: 60 * time.Second}
}

// uaTransport sets a browser User-Agent (some mirrors drop Go's default UA).
type uaTransport struct{ *http.Transport }

func (u uaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 17) PirateTunnel")
	return u.Transport.RoundTrip(r)
}

func (st *SpeedTest) run() {
	res := st.State().Current
	var totalBytes atomic.Int64
	defer func() {
		if r := recover(); r != nil {
			res.Error = fmt.Sprint(r)
		}
		if tb := totalBytes.Load(); tb > 0 {
			res.DataMB = math.Round(float64(tb)/1e6*10) / 10
		}
		st.set(func(s *SpeedState) {
			s.Running = false
			s.Current = res
			if res.Error != "" {
				s.Phase = "error"
			} else {
				s.Phase = "done"
				s.Progress = 1
			}
			s.History = append([]SpeedResult{res}, s.History...)
			if len(s.History) > 30 {
				s.History = s.History[:30]
			}
			b, _ := json.Marshal(s.History)
			os.WriteFile(st.path, b, 0600)
		})
		log.Printf("speedtest: down %.1f up %.1f Mbps ping %.0f ms (%s) %s", res.DownMbps, res.UpMbps, res.PingMs, res.Server, res.Error)
	}()

	if st.engine() == "ookla" {
		res.Engine = "Speedtest.net"
		if st.runOokla(&res) {
			return
		}
		res = SpeedResult{Time: res.Time, SSID: res.SSID, PublicIP: res.PublicIP}
		st.set(func(s *SpeedState) { s.Current = res; s.Phase = "ping"; s.Progress = 0 })
	}
	res.Engine = "Cloudflare"
	cl := st.client()
	defer cl.Transport.(uaTransport).CloseIdleConnections()

	// ---- ping: TCP connect time to the test server (pure network RTT) ----
	resp, err := cl.Get(stBase + "/__down?bytes=0")
	if err != nil {
		res.Error = "cannot reach speed test server: " + err.Error()
		return
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if ray := resp.Header.Get("Cf-Ray"); len(ray) > 4 {
		res.Server = "Cloudflare " + ray[len(ray)-3:]
	}
	var rtts []float64
	for i := 0; i < 10; i++ {
		t0 := time.Now()
		c, err := st.mgr.dialer.Dial("tcp", "speed.cloudflare.com:443")
		if err == nil {
			rtts = append(rtts, float64(time.Since(t0).Microseconds())/1000)
			c.Close()
		}
		st.set(func(s *SpeedState) { s.Progress = float64(i+1) / 10 * 0.1 })
		time.Sleep(100 * time.Millisecond)
	}
	if len(rtts) > 0 {
		sorted := append([]float64(nil), rtts...)
		sort.Float64s(sorted)
		res.PingMs = round1(sorted[len(sorted)/2])
		var j float64
		for i := 1; i < len(rtts); i++ {
			j += math.Abs(rtts[i] - rtts[i-1])
		}
		if len(rtts) > 1 {
			res.JitterMs = round1(j / float64(len(rtts)-1))
		}
	}
	st.set(func(s *SpeedState) { s.Current = res; s.Phase = "download" })

	// ---- download: Cloudflare, or a fallback when Cloudflare rate-limits this IP ----
	downURL, downName := pickDownload(cl)
	if downURL == "" {
		res.Error = "no download test server reachable (Cloudflare rate limit and fallbacks failed)"
		return
	}
	if downName != "" {
		res.Server += ", download via " + downName
	}
	res.DownMbps = st.measure(cl, stDownStreams, stDownSecs, 0.1, 0.55, &totalBytes, func(ctx context.Context, counter *atomic.Int64) error {
		req, _ := http.NewRequestWithContext(ctx, "GET", downURL, nil)
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("download server: %s", resp.Status)
		}
		buf := make([]byte, 64*1024)
		for {
			n, err := resp.Body.Read(buf)
			counter.Add(int64(n))
			if err != nil {
				return nil
			}
		}
	})
	st.set(func(s *SpeedState) { s.Current = res; s.Phase = "upload"; s.LiveMbps = 0 })

	// ---- upload ----
	res.UpMbps = st.measure(cl, stUpStreams, stUpSecs, 0.55, 1.0, &totalBytes, func(ctx context.Context, counter *atomic.Int64) error {
		const size = 25_000_000
		body := &countingZeroReader{left: size, counter: counter, ctx: ctx}
		req, _ := http.NewRequestWithContext(ctx, "POST", stBase+"/__up", body)
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil
	})
	if res.DownMbps == 0 && res.UpMbps == 0 {
		res.Error = "no data could be transferred"
	} else if res.DownMbps == 0 {
		res.Error = "download failed (server refused); try again later"
	}
}

// measure runs `streams` parallel workers for `secs` seconds, each repeating fn.
// Returns Mbps measured after the warm-up period.
func (st *SpeedTest) measure(cl *http.Client, streams, secs int, p0, p1 float64, total *atomic.Int64,
	fn func(ctx context.Context, counter *atomic.Int64) error) float64 {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(secs)*time.Second)
	defer cancel()
	var counter atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if err := fn(ctx, &counter); err != nil && ctx.Err() == nil {
					time.Sleep(300 * time.Millisecond)
				}
			}
		}()
	}
	start := time.Now()
	var warmBytes int64 = -1
	var warmAt time.Time
	lastB, lastT := int64(0), start
	tick := time.NewTicker(250 * time.Millisecond)
	for ctx.Err() == nil {
		<-tick.C
		now := time.Now()
		b := counter.Load()
		if warmBytes < 0 && now.Sub(start) >= stWarmupSecs*time.Second {
			warmBytes, warmAt = b, now
		}
		live := float64(b-lastB) * 8 / now.Sub(lastT).Seconds() / 1e6
		lastB, lastT = b, now
		prog := p0 + (p1-p0)*math.Min(1, now.Sub(start).Seconds()/float64(secs))
		st.set(func(s *SpeedState) { s.LiveMbps = round1(live); s.Progress = prog })
	}
	tick.Stop()
	end, endB := time.Now(), counter.Load()
	wg.Wait()
	total.Add(counter.Load())
	if warmBytes < 0 {
		warmBytes, warmAt = 0, start
	}
	el := end.Sub(warmAt).Seconds()
	if el <= 0 {
		return 0
	}
	return round1(float64(endB-warmBytes) * 8 / el / 1e6)
}

type countingZeroReader struct {
	left    int64
	counter *atomic.Int64
	ctx     context.Context
}

var zeroBuf = make([]byte, 64*1024)

func (r *countingZeroReader) Read(p []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, r.ctx.Err()
	}
	if r.left <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > len(zeroBuf) {
		n = len(zeroBuf)
	}
	if int64(n) > r.left {
		n = int(r.left)
	}
	copy(p, zeroBuf[:n])
	r.left -= int64(n)
	r.counter.Add(int64(n))
	return n, nil
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

// pickDownload returns the download URL to use: Cloudflare unless it refuses
// (it rate-limits an IP for ~1 hour after a few full tests), then fallbacks.
func pickDownload(cl *http.Client) (string, string) {
	cands := []struct{ probe, url, name string }{
		{stBase + "/__down?bytes=25000000", stBase + "/__down?bytes=25000000", ""},
		{"https://fsn1-speed.hetzner.com/1GB.bin", "https://fsn1-speed.hetzner.com/1GB.bin", "Hetzner (DE)"},
		{"https://proof.ovh.net/files/1Gb.dat", "https://proof.ovh.net/files/1Gb.dat", "OVH (FR)"},
	}
	for _, c := range cands {
		req, _ := http.NewRequest("GET", c.probe, nil)
		req.Header.Set("Range", "bytes=0-999")
		resp, err := cl.Do(req)
		if err != nil {
			continue
		}
		io.CopyN(io.Discard, resp.Body, 1000) // probe only; close early
		resp.Body.Close()
		if resp.StatusCode == 200 || resp.StatusCode == 206 {
			return c.url, c.name
		}
	}
	return "", ""
}

// engine returns "ookla" when the owner enabled it and the CLI is installed.
func (st *SpeedTest) engine() string {
	c := st.store.Get().Settings
	if c.SpeedEngine == "ookla" && c.OoklaAccepted && st.OoklaInstalled() {
		return "ookla"
	}
	return "cloudflare"
}
