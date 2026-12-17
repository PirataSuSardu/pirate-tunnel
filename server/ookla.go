package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Optional engine: the official Speedtest by Ookla CLI. It is only downloaded
// and used after the owner accepts Ookla's terms in the panel.

const (
	ooklaURL    = "https://install.speedtest.net/app/cli/ookla-speedtest-1.2.0-linux-aarch64.tgz"
	ooklaSHA256 = "3953d231da3783e2bf8904b6dd72767c5c6e533e163d3742fd0437affa431bd3"
)

func (st *SpeedTest) ooklaBin() string { return filepath.Join(filepath.Dir(st.path), "speedtest") }

func (st *SpeedTest) OoklaInstalled() bool {
	fi, err := os.Stat(st.ooklaBin())
	return err == nil && fi.Size() > 100000
}

// InstallOokla downloads and verifies the CLI.
func (st *SpeedTest) InstallOokla() error {
	if st.OoklaInstalled() {
		return nil
	}
	cl := &http.Client{Timeout: 90 * time.Second, Transport: &http.Transport{DialContext: st.mgr.dialer.DialContext}}
	resp, err := cl.Get(ooklaURL)
	if err != nil {
		return fmt.Errorf("download failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download failed: %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != ooklaSHA256 {
		return errors.New("downloaded file failed the checksum check")
	}
	gz, err := gzip.NewReader(strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return errors.New("speedtest binary not found in archive")
		}
		if filepath.Base(h.Name) != "speedtest" {
			continue
		}
		tmp := st.ooklaBin() + ".tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(tr, 30<<20)); err != nil {
			f.Close()
			return err
		}
		f.Close()
		return os.Rename(tmp, st.ooklaBin())
	}
}

type ooklaLine struct {
	Type  string `json:"type"`
	Level string `json:"level"`
	Msg   string `json:"message"`
	Error string `json:"error"`
	Ping  struct {
		Jitter   float64 `json:"jitter"`
		Latency  float64 `json:"latency"`
		Progress float64 `json:"progress"`
	} `json:"ping"`
	Download ooklaBW `json:"download"`
	Upload   ooklaBW `json:"upload"`
	Server   struct {
		Name     string `json:"name"`
		Location string `json:"location"`
	} `json:"server"`
	ISP    string `json:"isp"`
	Result struct {
		URL string `json:"url"`
	} `json:"result"`
}

type ooklaBW struct {
	Bandwidth float64 `json:"bandwidth"` // bytes/s
	Bytes     int64   `json:"bytes"`
	Progress  float64 `json:"progress"`
}

// runOokla fills res; returns false if the engine could not run at all.
func (st *SpeedTest) runOokla(res *SpeedResult) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dir := filepath.Dir(st.path)
	cmd := exec.CommandContext(ctx, st.ooklaBin(), "--accept-license", "--accept-gdpr", "-f", "jsonl", "-p", "yes")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return false
	}
	var got bool
	var lastErr string
	var lastDown float64
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		var l ooklaLine
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		switch l.Type {
		case "testStart":
			got = true
			res.Server = strings.TrimSpace(l.Server.Name + ", " + l.Server.Location)
			st.set(func(s *SpeedState) { s.Phase = "ping"; s.Current.Server = res.Server })
		case "ping":
			st.set(func(s *SpeedState) { s.Progress = 0.1 * l.Ping.Progress; s.Current.PingMs = round1(l.Ping.Latency) })
		case "download":
			lastDown = round1(l.Download.Bandwidth * 8 / 1e6)
			st.set(func(s *SpeedState) {
				s.Phase = "download"
				s.LiveMbps = lastDown
				s.Progress = 0.1 + 0.45*l.Download.Progress
			})
		case "upload":
			st.set(func(s *SpeedState) {
				s.Phase = "upload"
				s.LiveMbps = round1(l.Upload.Bandwidth * 8 / 1e6)
				s.Progress = 0.55 + 0.45*l.Upload.Progress
				s.Current.DownMbps = lastDown
			})
		case "result":
			got = true
			res.PingMs = round1(l.Ping.Latency)
			res.JitterMs = round1(l.Ping.Jitter)
			res.DownMbps = round1(l.Download.Bandwidth * 8 / 1e6)
			res.UpMbps = round1(l.Upload.Bandwidth * 8 / 1e6)
			res.DataMB = round1(float64(l.Download.Bytes+l.Upload.Bytes) / 1e6)
			if l.ISP != "" {
				res.Server += " · ISP " + l.ISP
			}
			res.ResultURL = l.Result.URL
		case "log":
			if l.Level == "error" {
				lastErr = l.Msg
			}
		}
		if l.Error != "" {
			lastErr = l.Error
		}
	}
	cmd.Wait()
	if !got {
		return false
	}
	if res.DownMbps == 0 && res.UpMbps == 0 && lastErr != "" {
		res.Error = "Speedtest.net: " + lastErr
	}
	return true
}
