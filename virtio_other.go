//go:build !windows && !linux

package main

// THE virtio-serial TRANSPORT IS IMPLEMENTED FOR WINDOWS AND LINUX; THIS FILE COVERS THE REST.
//
// The FreeBSD, NetBSD, OpenBSD and macOS appliances keep the HTTP transport exactly as it was
// (Linux and Windows have the virtio-serial protocol transport). A flag
// that silently did nothing on those platforms would be worse than one that refuses.

import "fmt"

func runVirtioSerial(string) error {
	return fmt.Errorf("-virtio-serial is implemented for Windows only; this build speaks HTTP " +
		"(use -addr/-port). The protocol itself (proto.go) is portable; only the port open is not")
}
