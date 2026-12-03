//go:build windows

package main

// THE WINDOWS SIDE OF THE easyvm-agent PROTOCOL: a virtio-serial port.
//
// = THE SECURITY PROPERTY, AGAIN, BECAUSE IT IS THE WHOLE REASON =====================
//
//	qemu  -chardev socket,id=agent0,path=agent.sock,server=on,wait=off
//	      -device virtio-serial
//	      -device virtserialport,chardev=agent0,name=org.easyvm.agent.0
//
// The host side is a unix socket the daemon owns (0700). The guest side is a device object with a
// security descriptor. There is no TCP port: nothing on any network can reach this, and
// `netstat -an` inside the guest shows nothing.
//
// hardenACL narrows the device's DACL to SYSTEM + Administrators and FAILS CLOSED if it cannot,
// because an `exec` endpoint an unprivileged guest process can open is worse than none at all - the
// guest would expose a SYSTEM shell to its own users.

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// portPath is the virtio-serial port this agent claims. It is OUR name (`org.easyvm.agent.0`), not
// qemu-guest-agent's (`org.qemu.guest_agent.0`), so the two can coexist on one guest if a leg ever
// needs both.
const portPath = `\\.\Global\org.easyvm.agent.0`

var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	advapi32       = syscall.NewLazyDLL("advapi32.dll")
	procCreateFile = kernel32.NewProc("CreateFileW")
	procReadFile   = kernel32.NewProc("ReadFile")
	procWriteFile  = kernel32.NewProc("WriteFile")
	procCloseH     = kernel32.NewProc("CloseHandle")
	procConvertSD  = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procSetFileSec = advapi32.NewProc("SetFileSecurityW")
	procLocalFree  = kernel32.NewProc("LocalFree")
)

const (
	genericRead            = 0x80000000
	genericWrite           = 0x40000000
	openExisting           = 3
	fileAttrNormal         = 0x80
	daclSecurityDescriptor = 0x4 // SE_DACL_PRESENT
	sddlRevision1          = 1
)

// openPort opens the virtio-serial port for reading and writing (it is a character device; one
// handle serves both directions and the reads block).
func openPort() (syscall.Handle, error) {
	name, err := syscall.UTF16PtrFromString(portPath)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	h, _, e := procCreateFile.Call(
		uintptr(unsafe.Pointer(name)),
		genericRead|genericWrite,
		0, // one agent, one port
		0, // default security - narrowed below
		openExisting,
		fileAttrNormal,
		0,
	)
	if syscall.Handle(h) == syscall.InvalidHandle {
		return syscall.InvalidHandle, fmt.Errorf("opening %s: %v. The virtio-serial driver must be "+
			"installed and the port must exist (qemu attaches it with "+
			"-device virtserialport,chardev=...,name=org.easyvm.agent.0)", portPath, e)
	}
	return syscall.Handle(h), nil
}

// hardenACL sets a PROTECTED DACL: SYSTEM and Builtin Administrators, generic-all, nothing else.
//
// D:P = protected (no inherited ACEs, so the driver's default cannot widen it back).
func hardenACL() error {
	p, err := syscall.UTF16PtrFromString(portPath)
	if err != nil {
		return err
	}
	sddl, err := syscall.UTF16PtrFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)")
	if err != nil {
		return err
	}
	var sd uintptr
	ok, _, e := procConvertSD.Call(uintptr(unsafe.Pointer(sddl)), sddlRevision1,
		uintptr(unsafe.Pointer(&sd)), 0)
	if ok == 0 || sd == 0 {
		return fmt.Errorf("building the security descriptor for %s: %v", portPath, e)
	}
	defer procLocalFree.Call(sd)

	ok, _, e = procSetFileSec.Call(uintptr(unsafe.Pointer(p)), daclSecurityDescriptor, sd)
	if ok == 0 {
		return fmt.Errorf("applying the DACL to %s: %v. REFUSING TO RUN: an `exec` endpoint "+
			"that an unprivileged guest process could open would hand it SYSTEM", portPath, e)
	}
	return nil
}

// portReader / portWriter adapt the Win32 handle to io.Reader / io.Writer so proto.ReadFrame and
// proto.WriteFrame do not need to know what a HANDLE is.
type portReader struct{ h syscall.Handle }

func (r portReader) Read(p []byte) (int, error) {
	var got uint32
	ok, _, e := procReadFile.Call(uintptr(r.h), uintptr(unsafe.Pointer(&p[0])),
		uintptr(len(p)), uintptr(unsafe.Pointer(&got)), 0)
	if ok == 0 {
		return 0, e
	}
	if got == 0 {
		// A zero-length read on a blocking handle is not EOF; yield and ask again.
		time.Sleep(5 * time.Millisecond)
		return 0, nil
	}
	return int(got), nil
}

type portWriter struct {
	h  syscall.Handle
	mu sync.Mutex
}

func (w portWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var wrote uint32
	ok, _, e := procWriteFile.Call(uintptr(w.h), uintptr(unsafe.Pointer(&p[0])),
		uintptr(len(p)), uintptr(unsafe.Pointer(&wrote)), 0)
	if ok == 0 {
		return 0, e
	}
	return int(wrote), nil
}

// runVirtioSerial is what main.go calls for `-virtio-serial`.
func runVirtioSerial(token string) error {
	// EVERY STARTUP FAILURE IS WRITTEN WHERE A HOST CAN READ IT. The task runs this with no console
	// and no stdout, so `log.Fatalf` went nowhere when the first Windows leg tried it: the task said
	// SUCCESS, the agent exited, and the only symptom was a timeout on the host. MEASURED - and the
	// reason this file exists.
	logTo := filepath.Join(os.Getenv("TEMP"), "easyvm-agent-run.log")
	if f, err := os.OpenFile(logTo, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
		defer f.Close()
	}
	log.Printf("%s %s on the virtio-serial port %s (protocol v%d)",
		protoName, version, portPath, protoVersion)
	if err := hardenACL(); err != nil {
		return err
	}
	h, err := openPort()
	if err != nil {
		return err
	}
	defer procCloseH.Call(uintptr(h))
	return servePort(portReader{h: h}, portWriter{h: h}, token)
}

// servePort is the request loop. It is transport-agnostic - only the two io ends are Windows'.
func servePort(in io.Reader, out io.Writer, token string) error {
	s := newServer(token)
	for {
		var req Request
		if err := ReadFrame(in, &req); err != nil {
			if errors.Is(err, errBadFrame) {
				// A frame the host cannot write is not worth answering on the same stream twice:
				// say so once, then stop. The host will see the error and restart the connection.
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

