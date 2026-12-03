package main

// THE REVERSE CHANNEL: THE GUEST DIALS OUT TO THE DAEMON, AND THE PROTOCOL RUNS OVER THAT CONNECTION.
//
// = WHY THIS IS THE NAT-ONLY TRANSPORT ==================================================
//
// The pipeline is NAT-only. Under NAT nothing outside can open a connection INTO the guest without a
// per-port DNAT, so an agent that LISTENS (HTTP on :47590, or a virtio device the host dials) cannot
// be reached the way NAT actually forwards traffic. What NAT DOES forward is an ordinary outbound
// connection the guest opens. So the guest's agent DIALS the daemon at boot:
//
//	guest agent:  easyvm-agent -connect 172.30.0.1:47590
//	              -> net.Dial("tcp", "172.30.0.1:47590")   (an outbound connection, SNAT'd)
//	daemon:       listens on the bridge address and ACCEPTS it (see internal/daemon/reverse.go)
//
// Nothing in the guest listens, so no process inside the guest can reach `exec`; nothing on any
// network can connect in; and no NAT rule, DNAT or hostfwd is needed - the connection is the one NAT
// already knows how to carry.
//
// = IT RECONNECTS, BECAUSE THE DAEMON MAY RESTART ======================================
//
// A daemon restart (a CI retry, a redeploy) drops the connection. The agent re-dials with backoff so
// a dropped channel heals itself rather than needing the guest to reboot. Each connection is one
// `servePort` session; when it returns, the agent waits and dials again.
//
// = THE TRANSPORT IS `net.Conn`, WHICH IS WHY THIS FILE HAS NO BUILD TAGS ===============
//
// Everything the protocol needs is an io.Reader and an io.Writer; a TCP connection is both. So this
// is the SAME servePort the virtio-serial transport uses - only the two ends come from net.Dial
// instead of a device node. It compiles and behaves identically on Linux, Windows, macOS, the BSDs,
// Android and illumos, because TCP is everywhere and needs no driver.

import (
	"fmt"
	"io"
	"log"
	"net"
	"time"
)

// runReverseConnect dials addr and serves the protocol over the connection, reconnecting forever.
// It does not return except on a fatal, unrecoverable error (a malformed -connect value); a daemon
// that is down is a backoff, not an exit.
func runReverseConnect(addr, token string) error {
	// A BAD ADDRESS IS A CONFIGURATION ERROR AND SHOULD FAIL LOUDLY ONCE, not retry forever.
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("-connect needs host:port, got %q: %w", addr, err)
	}

	backoff := time.Second
	for {
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			log.Printf("connect: dialing %s: %v (retrying in %s)", addr, err, backoff)
			time.Sleep(backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second // a successful connect resets the backoff
		log.Printf("%s %s connected out to %s (reverse channel, protocol v%d)",
			protoName, version, addr, protoVersion)
		// SERVE UNTIL THE CONNECTION ENDS. servePort returns when the daemon closes the socket or a
		// frame is unreadable; either way the answer is to dial again.
		err = servePort(conn, conn, token)
		_ = conn.Close()
		if err != nil && err != io.EOF {
			log.Printf("connect: session on %s ended: %v (reconnecting)", addr, err)
		}
		time.Sleep(backoff)
	}
}
