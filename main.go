// Command easyvm-agent is THE in-guest control channel: ONE process that serves the easyvm-agent
// protocol over a REVERSE TCP connection to the host.
//
// = ONE MODE: -connect =======================================================================
//
// The agent DIALS OUT to the daemon at boot and serves the length-prefixed protocol (proto.go /
// framing.go) over that one TCP connection. The pipeline is NAT-only: nothing can connect INTO the
// guest, so the guest opens an ordinary outbound connection (which NAT forwards) to the daemon's bridge
// listener. There is NO listening mode and NO virtio-serial mode any more - those were removed so the
// binary has exactly one behaviour and one attack surface to reason about.
//
// = ROOT, AT BOOT ===========================================================================
//
// It runs as root and does not drop privileges: it exists to run commands, read/write files and power
// off, which are root operations by definition. The boundary is the daemon-owned connection and the
// bootstrap that starts it, not a privilege drop.
package main

import (
	"flag"
	"log"
	"os"
	"runtime"
)

// version is stamped by the Makefile/CI (`-X main.version=...`); "dev" for a plain `go build`.
var version = "dev"

func main() {
	connect := flag.String("connect", os.Getenv("AGENT_CONNECT"),
		"host:port to DIAL OUT to (the daemon's bridge listener). Required: the agent has no other mode")
	token := flag.String("token", os.Getenv("AGENT_TOKEN"),
		"shared secret presented in every frame's `auth` (empty disables the check)")
	flag.Parse()

	if os.Geteuid() != 0 && runtime.GOOS != "windows" {
		log.Printf("WARNING: not running as root; mount/mkfs/chroot against the target will fail")
	}
	if *connect == "" {
		log.Fatalf("easyvm-agent %s: -connect host:port is required (this build has only the reverse "+
			"channel; there is no listening or virtio-serial mode)", version)
	}
	if err := runReverseConnect(*connect, *token); err != nil {
		log.Fatalf("connect: %v", err)
	}
}
