//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

func setNoWindow(*exec.Cmd) {}

// defaultShell is the argv PREFIX a `shell` line is appended to.
//
// RUNTIME-DETECTED, NOT BUILD-TAGGED. The agent ships as ONE static linux/amd64 binary (a static Go
// binary has no libc dependency, so it runs on Android-x86's bionic userland exactly as it runs on
// Alpine/musl - MEASURED). But Android has no `/bin/sh`: its shell is `/system/bin/sh`. `GOOS=android`
// is NOT an option (it forces cgo). So the shell is chosen by what EXISTS on the running system:
// `/bin/sh` on Linux/BSD/illumos, `/system/bin/sh` on Android.
func defaultShell() []string {
	for _, sh := range []string{"/bin/sh", "/system/bin/sh", "/usr/bin/sh"} {
		if fi, err := os.Stat(sh); err == nil && !fi.IsDir() {
			return []string{sh, "-c"}
		}
	}
	return []string{"/bin/sh", "-c"} // last resort; exec will report the real error
}

// shellEnv returns the environment a `shell` line runs with, ENSURING A USEFUL PATH.
//
// A service unit (systemd) hands the agent its own PATH, but the agent may also be started by a bare
// `nohup ... &` from a bootstrap (Android has no systemd) with NO PATH - and then every bare tool name
// (`getprop`, `settings`, `awk`, ...) is 'command not found'. So when PATH is empty, a platform default
// is supplied: Android's system dirs if they exist, otherwise the usual POSIX dirs.
func shellEnv() []string {
	env := os.Environ()
	hasPath := false
	for _, e := range env {
		if len(e) >= 5 && e[:5] == "PATH=" && len(e) > 5 {
			hasPath = true
			break
		}
	}
	if hasPath {
		return env
	}
	// No usable PATH: build one from the dirs that actually exist here.
	var dirs []string
	for _, d := range []string{"/system/bin", "/system/xbin", "/vendor/bin", "/product/bin",
		"/run/current-system/sw/bin", "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin",
		"/sbin", "/bin"} {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return env
	}
	return append(env, "PATH="+joinPath(dirs))
}

func joinPath(dirs []string) string {
	out := ""
	for i, d := range dirs {
		if i > 0 {
			out += string(filepath.ListSeparator)
		}
		out += d
	}
	return out
}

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
		cmds = [][]string{{"reboot"}, {"systemctl", "reboot"}, {"shutdown", "-r", "now"}}
	case agentpb.Mode2_HALT:
		cmds = [][]string{{"halt", "-p"}, {"systemctl", "halt"}, {"shutdown", "-h", "now"}}
	default: // POWERDOWN
		cmds = [][]string{{"poweroff"}, {"systemctl", "poweroff"}, {"shutdown", "-p", "now"}}
	}
	for _, c := range cmds {
		if _, err := exec.LookPath(c[0]); err == nil {
			_ = exec.Command(c[0], c[1:]...).Run()
			return
		}
	}
	_ = syscall.Kill(1, syscall.SIGTERM)
}
