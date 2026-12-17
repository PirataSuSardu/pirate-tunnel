//go:build linux

package main

import (
	"os/exec"
	"syscall"
)

func detach(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func killPID(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
