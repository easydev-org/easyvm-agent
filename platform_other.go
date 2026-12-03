//go:build !windows

package main

import (
	"os/exec"
	"syscall"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

func setNoWindow(*exec.Cmd) {}

// defaultShell is the argv PREFIX a `shell` line is appended to: `sh -c <line>`.
func defaultShell() []string { return []string{"/bin/sh", "-c"} }

func killTree(j *Job) {
	if j.cmd != nil && j.cmd.Process != nil {
		// The whole process group, so a shell's children die with it.
		_ = syscall.Kill(-j.cmd.Process.Pid, syscall.SIGKILL)
		_ = j.cmd.Process.Kill()
	}
}

// doShutdown runs the platform's shutdown for the requested mode.
func doShutdown(mode agentpb.Mode2) {
	var cmds [][]string
	switch mode {
	case agentpb.Mode2_REBOOT:
		cmds = [][]string{{"systemctl", "reboot"}, {"shutdown", "-r", "now"}, {"reboot"}}
	case agentpb.Mode2_HALT:
		cmds = [][]string{{"systemctl", "halt"}, {"halt", "-p"}, {"shutdown", "-h", "now"}}
	default: // POWERDOWN
		cmds = [][]string{{"systemctl", "poweroff"}, {"poweroff"}, {"shutdown", "-p", "now"}}
	}
	for _, c := range cmds {
		if _, err := exec.LookPath(c[0]); err == nil {
			_ = exec.Command(c[0], c[1:]...).Run()
			return
		}
	}
	_ = syscall.Kill(1, syscall.SIGTERM)
}
