//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

func setNoWindow(*exec.Cmd) {}

func killTree(j *Job) {
	if j.cmd != nil && j.cmd.Process != nil {
		_ = j.cmd.Process.Kill()
	}
}

func doShutdown() {
	// whichever this platform has; the agent is not the place to decide policy
	for _, c := range [][]string{{"shutdown", "-p", "now"}, {"poweroff"}, {"halt", "-p"}} {
		if _, err := exec.LookPath(c[0]); err == nil {
			_ = exec.Command(c[0], c[1:]...).Run()
			return
		}
	}
	_ = syscall.Kill(1, syscall.SIGTERM)
}
