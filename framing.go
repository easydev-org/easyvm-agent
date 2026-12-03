package main

// PROTOCOL v2 WIRE: a varint length, then that many bytes of a serialized Frame.
//
// protobuf is not self-delimiting, so the length prefix is ours - a varint, which is what proto uses
// internally anyway. One Frame per frame: a reader reads a varint, then exactly that many bytes, then
// decodes the Frame.
//
// = WHY A CHUNK IS ITS OWN FRAME, NOT A FIELD IN A BIGGER ONE ==========================
//
// A streamed file is many FileChunk messages, each its own Frame. That is what lets the guest hold ONE
// chunk in memory at any file size, and lets a large transfer interleave with control messages on the
// same connection (the transport handles requests concurrently). A single "file put" message that
// carried the whole file could not do either.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
	"google.golang.org/protobuf/proto"
)

// maxFrame is the largest single Frame this agent will read. It is a per-CHUNK bound now, not a
// per-file one: a 10 GiB file is many 4 MiB chunks, so this only has to be big enough for a sane chunk
// and small enough that one bad length cannot exhaust the guest. 16 MiB allows a 8 MiB chunk plus the
// small control fields and room to spare.
const maxFrame = 16 << 20

// Protocol identity, announced by `info` and logged on connect.
const (
	protoName    = "easyvm-agent"
	protoVersion = 2
)

// errBadFrame lets a framing failure be told from a payload failure by errors.Is.
var errBadFrame = fmt.Errorf("bad frame")

// writeFrame serializes one Frame and writes varint(len) + payload.
func writeFrame(w io.Writer, f *agentpb.Frame) error {
	body, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	if len(body) > maxFrame {
		return fmt.Errorf("%w: frame of %d bytes exceeds the %d-byte limit", errBadFrame, len(body), maxFrame)
	}
	var hdr [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(hdr[:], uint64(len(body)))
	if _, err := w.Write(hdr[:n]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// readFrame reads varint(len) + payload and decodes a Frame.
//
// EVERY REASON A FRAME CANNOT BE READ IS NAMED, because this is where a guest and a host can silently
// disagree: a zero length, a length past maxFrame, and a frame that ends early are three bugs that
// should not all read as "read failed".
func readFrame(r *bufio.Reader) (*agentpb.Frame, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, err // EOF / truncated header: the connection is done
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: zero-length frame", errBadFrame)
	}
	if n > maxFrame {
		return nil, fmt.Errorf("%w: frame of %d bytes exceeds the %d-byte limit", errBadFrame, n, maxFrame)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, fmt.Errorf("%w: frame of %d bytes ended after %v", errBadFrame, n, err)
	}
	var f agentpb.Frame
	if err := proto.Unmarshal(buf, &f); err != nil {
		return nil, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	return &f, nil
}

// isBadFrame reports whether err is a framing failure (worth one error reply, then close) rather than
// an EOF (the connection is simply gone).
func isBadFrame(err error) bool { return errors.Is(err, errBadFrame) }
