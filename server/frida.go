package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Remote frida-server, always with TLS + token, started/stopped from the panel.

type FridaConfig struct {
	Port          int    `json:"port"`
	Token         string `json:"token"`
	AutoStopHours int    `json:"auto_stop_hours"` // 0 = keep running
	StartOnBoot   bool   `json:"start_on_boot"`
}

func defaultFrida() FridaConfig {
	b := make([]byte, 16)
	rand.Read(b)
	return FridaConfig{Port: 21042, Token: hex.EncodeToString(b), AutoStopHours: 4}
}

type FridaStatus struct {
	Installed bool   `json:"installed"`
	Version   string `json:"version"`
	Running   bool   `json:"running"`
	PID       int    `json:"pid"`
	StartedAt int64  `json:"started_at"`
	StopAt    int64  `json:"stop_at"`
	Error     string `json:"error"`
	Others    []int  `json:"others"` // other frida-server processes (not started by the panel)
}

type Frida struct {
	mu      sync.Mutex
	dir     string
	store   *Store
	mgr     *Manager
	alert   *Alerter
	cmd     *exec.Cmd
	started time.Time
	stopAt  time.Time
	lastErr string
	version string
}

func NewFrida(dir string, store *Store, mgr *Manager, alert *Alerter) *Frida {
	f := &Frida{dir: dir, store: store, mgr: mgr, alert: alert}
	// adopt the binary that is already on the phone
	if !f.installed() {
		if b, err := os.ReadFile("/data/local/tmp/frida-server"); err == nil && len(b) > 1<<20 {
			os.WriteFile(f.bin(), b, 0755)
		}
	}
	return f
}

func (f *Frida) bin() string      { return filepath.Join(f.dir, "frida-server") }
func (f *Frida) pemPath() string  { return filepath.Join(f.dir, "frida.pem") }
func (f *Frida) certPath() string { return filepath.Join(f.dir, "frida.crt") }

func (f *Frida) installed() bool {
	fi, err := os.Stat(f.bin())
	return err == nil && fi.Size() > 1<<20
}

func (f *Frida) Version() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.version == "" && f.installed() {
		f.version = strings.TrimSpace(run(f.bin(), "--version"))
	}
	return f.version
}

// ensureCert creates an RSA cert+key for frida's TLS (identity is not checked
// by the frida client, so it stays valid when the IP changes).
func (f *Frida) ensureCert() error {
	if _, err := os.Stat(f.pemPath()); err == nil {
		if _, err := os.Stat(f.certPath()); err == nil {
			return nil
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	sn, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: "PirateTunnel Frida"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(f.pemPath(), append(append([]byte{}, certPEM...), keyPEM...), 0600); err != nil {
		return err
	}
	return os.WriteFile(f.certPath(), certPEM, 0644)
}

func (f *Frida) Cert() ([]byte, error) {
	if err := f.ensureCert(); err != nil {
		return nil, err
	}
	return os.ReadFile(f.certPath())
}

// otherPIDs lists frida-server processes the panel did not start.
func (f *Frida) otherPIDs() []int {
	out := []int{}
	ents, _ := os.ReadDir("/proc")
	f.mu.Lock()
	own := 0
	if f.cmd != nil && f.cmd.Process != nil {
		own = f.cmd.Process.Pid
	}
	f.mu.Unlock()
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == own {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/cmdline")
		if err != nil || len(b) == 0 {
			continue
		}
		arg0 := filepath.Base(strings.SplitN(string(b), "\x00", 2)[0])
		if arg0 == "frida-server" {
			out = append(out, pid)
		}
	}
	return out
}

func (f *Frida) Status() FridaStatus {
	st := FridaStatus{Installed: f.installed(), Version: f.Version(), Others: f.otherPIDs()}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil && f.cmd.Process != nil {
		st.Running, st.PID, st.StartedAt = true, f.cmd.Process.Pid, f.started.Unix()
		if !f.stopAt.IsZero() {
			st.StopAt = f.stopAt.Unix()
		}
	}
	st.Error = f.lastErr
	return st
}

func (f *Frida) Start(by string) error {
	if !isRoot {
		return errors.New("frida-server needs root")
	}
	if !f.installed() {
		return errors.New("frida-server is not installed: use Install first")
	}
	if err := f.ensureCert(); err != nil {
		return err
	}
	c := f.store.Get().Frida
	// stop stray instances (they would conflict and may listen without TLS/token)
	for _, pid := range f.otherPIDs() {
		killPID(pid)
	}
	f.mu.Lock()
	if f.cmd != nil {
		f.mu.Unlock()
		return errors.New("frida-server is already running")
	}
	cmd := exec.Command(f.bin(), "-l", fmt.Sprintf("0.0.0.0:%d", c.Port), "--token", c.Token, "--certificate", f.pemPath())
	detach(cmd)
	logf, _ := os.OpenFile(filepath.Join(f.dir, "frida.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		f.mu.Unlock()
		return err
	}
	f.cmd, f.started, f.lastErr = cmd, time.Now(), ""
	f.stopAt = time.Time{}
	if c.AutoStopHours > 0 {
		f.stopAt = time.Now().Add(time.Duration(c.AutoStopHours) * time.Hour)
	}
	f.mu.Unlock()
	go func() {
		err := cmd.Wait()
		if logf != nil {
			logf.Close()
		}
		f.mu.Lock()
		if f.cmd == cmd {
			f.cmd = nil
			if err != nil && !strings.Contains(err.Error(), "terminated") && !strings.Contains(err.Error(), "killed") {
				b, _ := os.ReadFile(filepath.Join(f.dir, "frida.log"))
				f.lastErr = strings.TrimSpace(lastLine(string(b)) + " (" + err.Error() + ")")
			}
		}
		f.mu.Unlock()
	}()
	log.Printf("frida-server started on :%d by %s", c.Port, by)
	f.alert.emit("info", "Frida started", fmt.Sprintf("frida-server listening on port %d (TLS + token)%s", c.Port, autoStopNote(c.AutoStopHours)))
	return nil
}

func autoStopNote(h int) string {
	if h > 0 {
		return fmt.Sprintf(", stops automatically after %d h", h)
	}
	return ""
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

func (f *Frida) Stop(reason string) {
	f.mu.Lock()
	cmd := f.cmd
	f.cmd = nil
	f.stopAt = time.Time{}
	f.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Signal(syscall.SIGTERM)
		go func() {
			time.Sleep(3 * time.Second)
			cmd.Process.Kill()
		}()
		log.Printf("frida-server stopped (%s)", reason)
		f.alert.emit("info", "Frida stopped", "frida-server stopped: "+reason)
	}
}

// StopOthers kills frida-server processes not managed by the panel.
func (f *Frida) StopOthers() int {
	n := 0
	for _, pid := range f.otherPIDs() {
		if killPID(pid) == nil {
			n++
		}
	}
	return n
}

// Run handles auto-stop and start-on-boot.
func (f *Frida) Run() {
	time.Sleep(20 * time.Second)
	if f.store.Get().Frida.StartOnBoot {
		if err := f.Start("boot"); err != nil {
			log.Printf("frida autostart: %v", err)
		}
	}
	for range time.Tick(30 * time.Second) {
		f.mu.Lock()
		due := f.cmd != nil && !f.stopAt.IsZero() && time.Now().After(f.stopAt)
		f.mu.Unlock()
		if due {
			f.Stop("auto-stop timer")
		}
	}
}

// Install downloads frida-server <version> for arm64 from GitHub (xz, unpacked with toybox xzcat).
func (f *Frida) Install(version string) error {
	version = strings.TrimSpace(version)
	if version == "" || strings.ContainsAny(version, "/ ") {
		return errors.New("enter a version like 17.31.1 (must match frida on your PC: frida --version)")
	}
	f.mu.Lock()
	running := f.cmd != nil
	f.mu.Unlock()
	if running {
		return errors.New("stop frida-server first")
	}
	url := fmt.Sprintf("https://github.com/frida/frida/releases/download/%s/frida-server-%s-android-arm64.xz", version, version)
	cl := &http.Client{Timeout: 3 * time.Minute, Transport: &http.Transport{DialContext: f.mgr.dialer.DialContext}}
	resp, err := cl.Get(url)
	if err != nil {
		return fmt.Errorf("download failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("version %s not found on GitHub (%s)", version, resp.Status)
	}
	xzPath := f.bin() + ".xz"
	out, err := os.Create(xzPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(resp.Body, 200<<20)); err != nil {
		out.Close()
		return err
	}
	out.Close()
	defer os.Remove(xzPath)
	tmp := f.bin() + ".new"
	if err := exec.Command("/system/bin/sh", "-c", "xzcat '"+xzPath+"' > '"+tmp+"'").Run(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("unpack failed: %v", err)
	}
	os.Chmod(tmp, 0755)
	v := strings.TrimSpace(run(tmp, "--version"))
	if v != version {
		os.Remove(tmp)
		return fmt.Errorf("downloaded binary reports version %q, expected %s", v, version)
	}
	if err := os.Rename(tmp, f.bin()); err != nil {
		return err
	}
	f.mu.Lock()
	f.version = v
	f.mu.Unlock()
	log.Printf("frida-server %s installed", v)
	return nil
}
