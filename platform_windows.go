//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// setNoWindow keeps a child from flashing a console window: this agent has no interactive desktop.
func setNoWindow(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }

// killTree takes the whole process tree, because `exec` usually starts a shell whose children would
// survive killing only the shell.
func killTree(j *Job) {
	if j.cmd != nil && j.cmd.Process != nil {
		_ = exec.Command("taskkill.exe", "/F", "/T", "/PID",
			itoa(j.cmd.Process.Pid)).Run()
	}
}

func doShutdown() { _ = exec.Command("shutdown.exe", "/s", "/t", "0", "/f").Run() }
