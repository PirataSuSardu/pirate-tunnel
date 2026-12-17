package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// updateRepo is the GitHub repo used for updates (override at build time with
// -ldflags "-X main.updateRepo=owner/repo").
var updateRepo = "PirataSuSardu/pirate-tunnel"

type UpdateInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	Newer     bool   `json:"newer"`
	Notes     string `json:"notes"`
	URL       string `json:"url"`
	APKURL    string `json:"apk_url"`
	SelfApply bool   `json:"self_apply"` // the panel can replace its own binary
	Checked   int64  `json:"checked"`
	Error     string `json:"error"`
}

type Updater struct {
	mu       sync.Mutex
	mgr      *Manager
	alert    *Alerter
	info     UpdateInfo
	assets   map[string]string
	notified string
	busy     bool
}

func NewUpdater(mgr *Manager, alert *Alerter) *Updater {
	return &Updater{mgr: mgr, alert: alert, info: UpdateInfo{Current: version}}
}

func (u *Updater) client(t time.Duration) *http.Client {
	return &http.Client{Timeout: t, Transport: &http.Transport{DialContext: u.mgr.dialer.DialContext, Proxy: nil}}
}

func assetName() string {
	arch := runtime.GOARCH
	if arch == "arm" {
		arch = "armv7"
	}
	return "piratetunnel-linux-" + arch
}

// selfPath returns the binary path if the panel may replace it (root + not inside an APK).
func selfPath() string {
	exe, err := os.Executable()
	if err != nil || !isRoot || strings.HasPrefix(exe, "/data/app/") {
		return ""
	}
	return exe
}

func newerVersion(latest, cur string) bool {
	p := func(v string) [3]int {
		var r [3]int
		for i, x := range strings.SplitN(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".", 3) {
			r[i], _ = strconv.Atoi(strings.TrimFunc(x, func(c rune) bool { return c < '0' || c > '9' }))
		}
		return r
	}
	a, b := p(latest), p(cur)
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func (u *Updater) Check() UpdateInfo {
	info := UpdateInfo{Current: version, SelfApply: selfPath() != "", Checked: time.Now().Unix()}
	req, _ := http.NewRequest("GET", "https://api.github.com/repos/"+updateRepo+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "PirateTunnel/"+version)
	resp, err := u.client(20 * time.Second).Do(req)
	if err == nil && resp.StatusCode != 200 {
		err = fmt.Errorf("GitHub answered %s", resp.Status)
		resp.Body.Close()
	}
	if err != nil {
		info.Error = err.Error()
	} else {
		var rel struct {
			Tag    string `json:"tag_name"`
			Body   string `json:"body"`
			URL    string `json:"html_url"`
			Assets []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			} `json:"assets"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&rel)
		resp.Body.Close()
		assets := map[string]string{}
		for _, a := range rel.Assets {
			assets[a.Name] = a.URL
			if strings.HasSuffix(a.Name, ".apk") {
				info.APKURL = a.URL
			}
		}
		info.Latest, info.Notes, info.URL = strings.TrimPrefix(rel.Tag, "v"), rel.Body, rel.URL
		info.Newer = newerVersion(rel.Tag, version)
		u.mu.Lock()
		u.assets = assets
		u.mu.Unlock()
	}
	u.mu.Lock()
	u.info = info
	notify := info.Newer && u.notified != info.Latest
	if notify {
		u.notified = info.Latest
	}
	u.mu.Unlock()
	if notify {
		u.alert.emit("info", "Update available", fmt.Sprintf("Version %s is available (you have %s). Open the panel → Settings → Update.", info.Latest, version))
	}
	return info
}

func (u *Updater) Info() UpdateInfo {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.info
}

// Run checks once after start and then every 12 hours.
func (u *Updater) Run() {
	time.Sleep(2 * time.Minute)
	for {
		u.Check()
		time.Sleep(12 * time.Hour)
	}
}

// Apply downloads the new binary, verifies its SHA-256 against SHA256SUMS,
// swaps it in and exits so the supervisor restarts the new version.
func (u *Updater) Apply() error {
	exe := selfPath()
	if exe == "" {
		return errors.New("this install cannot update itself: install the new APK instead")
	}
	u.mu.Lock()
	if u.busy {
		u.mu.Unlock()
		return errors.New("an update is already running")
	}
	u.busy = true
	u.mu.Unlock()
	defer func() { u.mu.Lock(); u.busy = false; u.mu.Unlock() }()

	info := u.Check()
	if info.Error != "" {
		return errors.New(info.Error)
	}
	if !info.Newer {
		return errors.New("you already have the newest version")
	}
	u.mu.Lock()
	binURL, sumURL := u.assets[assetName()], u.assets["SHA256SUMS"]
	u.mu.Unlock()
	if binURL == "" || sumURL == "" {
		return fmt.Errorf("release %s has no %s or SHA256SUMS", info.Latest, assetName())
	}
	cl := u.client(5 * time.Minute)
	// expected hash
	resp, err := cl.Get(sumURL)
	if err != nil {
		return err
	}
	want := ""
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == assetName() {
			want = strings.ToLower(f[0])
		}
	}
	resp.Body.Close()
	if len(want) != 64 {
		return errors.New("no checksum for this binary in SHA256SUMS")
	}
	// binary
	resp, err = cl.Get(binURL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download failed: %s", resp.Status)
	}
	tmp := exe + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 100<<20))
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(tmp)
		return errors.New("checksum mismatch: update rejected")
	}
	if v := strings.TrimSpace(run(tmp, "-version")); !strings.Contains(v, info.Latest) {
		os.Remove(tmp)
		return fmt.Errorf("new binary does not start correctly (%q)", v)
	}
	os.Rename(exe, exe+".old")
	if err := os.Rename(tmp, exe); err != nil {
		os.Rename(exe+".old", exe)
		return err
	}
	updateModuleProp(filepath.Dir(exe), info.Latest)
	log.Printf("updated %s -> %s, restarting", version, info.Latest)
	u.alert.emit("info", "Updating", fmt.Sprintf("Updating %s → %s. Back in a few seconds.", version, info.Latest))
	go func() {
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0) // supervisor starts the new binary
	}()
	return nil
}

// updateModuleProp keeps the Magisk module's version in step after a self-update,
// so the Magisk app does not offer the same update again.
func updateModuleProp(dir, v string) {
	p := filepath.Join(dir, "module.prop")
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "version="):
			lines[i] = "version=v" + v
		case strings.HasPrefix(l, "versionCode="):
			lines[i] = "versionCode=" + strings.ReplaceAll(v, ".", "")
		}
	}
	os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0644)
}
