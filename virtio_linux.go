//go:build linux

package main

// THE LINUX SIDE OF THE easyvm-agent PROTOCOL: a virtio-serial port.
//
// = THE SAME SECURITY PROPERTY AS WINDOWS ===============================================
//
//	qemu  -chardev socket,id=agent0,path=agent.sock,server=on,wait=off
//	      -device virtio-serial
//	      -device virtserialport,chardev=agent0,name=org.easyvm.agent.0
//
// The host side is a unix socket the daemon owns (0700). The guest side is a character device the
// virtio_console driver creates: `/dev/virtio-ports/org.easyvm.agent.0`. There is no TCP port, so
// `ss -ltn` inside the guest shows nothing listening and nothing on any network can reach `exec`.
// That - a device node, not a socket - is why this transport is used for a root shell.
//
// = WHY IT IS A LINK AND NOT A DIRECTORY WALK ===========================================
//
// The kernel names the port after the `name=` qemu attached it with, as a SYMLINK into a numbered
// device under `/dev/virtio-ports/`. So the path is deterministic: `<name>` is the whole story, and a
// `-virtio-serial` flag with the wrong qemu `-device` fails at open with a message that names both.
//
// = PERMISSIONS ========================================================================
//
// The device is created `root:root` 0600 by the kernel (the virtio-ports class sets it). The agent
// runs as root at boot, so it opens it directly; there is no ACL to harden the way Windows needed one
// (an unprivileged local user cannot open a 0600 root device). If a distro's udev rule widens it, the
// open still requires root OR that widened group - and since the agent is the only root reader, this
// is the boundary. `os.Stat` is checked before open so a widened node is REFUSED, not trusted.

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

// portPath is the virtio-serial port this agent claims. It is OUR name (`org.easyvm.agent.0`), not
// qemu-guest-agent's (`org.qemu.guest_agent.0`), so the two can coexist on one guest if a leg needs
// both - exactly as on Windows.
const portPath = "/dev/virtio-ports/org.easyvm.agent.0"

// runVirtioSerial is what main.go calls for `-virtio-serial`.
func runVirtioSerial(token string) error {
	// STARTUP FAILURES GO SOMEWHERE A HOST CAN READ THEM. Under systemd the journal has them, but a
	// leg that runs the agent from a bare init or a container may have no journal; a file next to the
	// port is the thing an operator can look at when the host only sees a timeout.
	//
	// THE LOG IS NOT `defer`-CLOSED, AND THE REASON IS A MEASURED BUG: `log.Fatalf` in main.go calls
	// `os.Exit`, which does NOT run deferred functions - so a deferred Close never flushed and the
	// startup failure vanished. The file is written and closed HERE, before returning the error, so the
	// reason is on disk whichever way main exits.
	logTo := filepath.Join(os.TempDir(), "easyvm-agent-run.log")
	logFile, ferr := os.OpenFile(logTo, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if ferr == nil {
		log.SetOutput(io.MultiWriter(logFile, os.Stderr))
	}
	finish := func() {
		if logFile != nil {
			_ = logFile.Sync()
			_ = logFile.Close()
		}
	}
	log.Printf("%s %s on the virtio-serial port %s (protocol v%d)",
		protoName, version, portPath, protoVersion)

	if err := checkPortPerms(); err != nil {
		log.Printf("virtio-serial: %v", err)
		finish()
		return err
	}
	f, err := os.OpenFile(portPath, os.O_RDWR, 0)
	if err != nil {
		err = fmt.Errorf("opening %s: %w. The virtio_console driver must be loaded and qemu must "+
			"attach the port with -device virtserialport,chardev=...,name=org.easyvm.agent.0",
			portPath, err)
		log.Printf("virtio-serial: %v", err)
		finish()
		return err
	}
	defer f.Close()
	serr := servePort(f, f, token)
	finish()
	return serr
}

// checkPortPerms refuses a device that an unprivileged local user could open. The kernel creates the
// virtio-ports node root:root 0600; a udev rule that widens it would hand a group a root shell, so
// this fails closed LOUDLY rather than serving. A missing node is left to openPort's message (it says
// the qemu device is absent, which is the common case and a different problem).
func checkPortPerms() error {
	st, err := os.Stat(portPath)
	if err != nil {
		return nil // not our error to explain; OpenFile below reports the missing device
	}
	mode := st.Mode().Perm()
	if mode&0o077 != 0 {
		return fmt.Errorf("REFUSING TO RUN: %s is mode %04o, which lets a non-root local user open "+
			"it - that would hand them a root shell. Restore it to 0600 (a udev rule widened it)",
			portPath, mode)
	}
	return nil
}

// servePort is the request loop. It is transport-agnostic - only the two io ends are Linux's, and
// here they are the SAME *os.File (a character device reads and writes on one handle).
func servePort(in io.Reader, out io.Writer, token string) error {
	s := newServer(token)
	for {
		var req Request
		if err := ReadFrame(in, &req); err != nil {
			if errors.Is(err, errBadFrame) {
				_ = WriteFrame(out, Reply{ID: req.ID, OK: false,
					Error: &ProtoErr{Code: ErrBadFrame, Message: err.Error()}})
			}
			return err
		}
		reply := s.handle(req)
		if err := WriteFrame(out, reply); err != nil {
			return err
		}
	}
}

// silence the unused-import vet if time is only used in a future timeout; keep it referenced.
var _ = time.Second
