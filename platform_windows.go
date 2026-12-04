//go:build windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

// setNoWindow keeps a child from flashing a console window: this agent has no interactive desktop.
func setNoWindow(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }

// defaultShell is the argv PREFIX a `shell` line is appended to: `cmd /d /s /c <line>`.
func defaultShell() []string { return []string{"cmd.exe", "/d", "/s", "/c"} }

// shellEnv is the environment a `shell` line runs with. Windows always has a usable PATH from the
// process environment (a service gets SystemRoot\System32), so this just returns it.
func shellEnv() []string { return os.Environ() }

// killTree takes the whole process tree, because `exec` usually starts a shell whose children would
// survive killing only the shell.
func killTree(j *Job) {
	if j.cmd != nil && j.cmd.Process != nil {
		_ = exec.Command("taskkill.exe", "/F", "/T", "/PID",
			strconv.Itoa(j.cmd.Process.Pid)).Run()
	}
}

func doShutdown(mode agentpb.Mode2) {
	flag := "/s"
	if mode == agentpb.Mode2_REBOOT {
		flag = "/r"
	}
	_ = exec.Command("shutdown.exe", flag, "/t", "0", "/f").Run()
}
