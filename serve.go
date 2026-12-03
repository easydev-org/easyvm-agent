package main

// THE REQUEST LOOP, SHARED BY EVERY TRANSPORT - AND CONCURRENT.
//
// Each Frame is handled in its own goroutine and replies are written under one lock, matched to
// requests by Frame.id. So a blocking `job{wait}` or a large streamed `file_read` does NOT stall a
// `ping` or `exec` sent on the same connection. An in-flight cap is the backpressure that stops a
// flood from spawning unbounded goroutines/processes inside the guest.
//
// (See framing.go for the wire: varint length + protobuf Frame.)

import (
	"bufio"
	"io"
	"sync"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

// maxInFlight bounds how many requests are handled at once on one connection: the backpressure that
// stops a flood from spawning unbounded goroutines/processes.
const maxInFlight = 64

// servePort reads Frames and writes replies until the connection ends.
func servePort(in io.Reader, out io.Writer, token string) error {
	s := newServer(token)
	r := bufio.NewReader(in)

	var writeMu sync.Mutex
	writeFrameLocked := func(f *agentpb.Frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeFrame(out, f)
	}

	sem := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup
	var (
		errMu sync.Mutex
		werr  error
	)
	setErr := func(e error) {
		errMu.Lock()
		if werr == nil {
			werr = e
		}
		errMu.Unlock()
	}
	getErr := func() error { errMu.Lock(); defer errMu.Unlock(); return werr }

	for {
		f, err := readFrame(r)
		if err != nil {
			if isBadFrame(err) {
				_ = writeFrameLocked(errFrame(0, "bad_frame", err.Error()))
			}
			break // EOF, a bad frame, or the host closed
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(f *agentpb.Frame) {
			defer wg.Done()
			defer func() { <-sem }()
			var reply *agentpb.Frame
			if f.GetChunk() != nil {
				reply = s.handleChunk(f) // a data block for an open write stream
			} else {
				reply = s.handle(f)
			}
			if err := writeFrameLocked(reply); err != nil {
				setErr(err)
			}
		}(f)
	}
	wg.Wait()
	return getErr()
}
