//go:build !linux

package main

import (
	"os"
	"os/exec"
)

func detach(c *exec.Cmd) {}

func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}
