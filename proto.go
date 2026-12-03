package main

// THE easyvm-agent WIRE PROTOCOL, v1 - OURS, NOT qemu-guest-agent's.
//
// = WHY A PROTOCOL AND NOT AN HTTP PORT ==============================================
//
// The HTTP transport works (a published Windows disk ran `ver` and returned
// "Microsoft Windows [Version 10.0.19045.2965]"), but its boundary is "whoever can route to
// 172.30.0.2:47590" - the whole 172.30.0.0/24 plus every process in the guest. For a service that
// executes commands as SYSTEM that is the wrong shape.
//
// THIS PROTOCOL TRAVELS ON A VIRTIO-SERIAL PORT. The host side is a unix socket the daemon owns
// (0700); the guest side is a device node. No TCP port exists, `netstat` shows nothing, and a packet
// from anywhere cannot reach it. That property is qemu's plumbing, and it is the part worth reusing.
//
// = THE PROTOCOL ITSELF IS OURS =====================================================
//
// It is deliberately NOT qemu-guest-agent's:
//
//	QGA                             easyvm-agent v1
//	{"execute":"guest-exec",        {"id":7,"op":"exec","auth":"…",
//	 "arguments":{…}}                "body":{"shell":"ver"}}
//	{"return":{"pid":123}}          {"id":7,"ok":true,"body":{"job":"j1"}}
//	(host polls guest-exec-status)  {"id":8,"op":"job.wait","body":{"job":"j1"}}
//	                                {"id":8,"ok":true,"body":{"state":"exited","code":0,…}}
//
// THREE THINGS THAT DIFFERENCE BUYS:
//
//	1  A JOB, NOT A PID. `exec` starts work and names it; `job.wait` blocks ON THE GUEST SIDE until
//	   it finishes. QGA makes the host poll `guest-exec-status` in a loop, which is the host's clock
//	   and the host's timeout budget being spent on the guest's work. One request, one answer.
//	2  LENGTH-PREFIXED FRAMES. `uint32 big-endian length` then that many bytes of UTF-8 JSON, so a
//	   payload may contain a newline without the framing caring, and a reader never has to scan for
//	   one. QGA's newline-delimited JSON cannot carry an embedded newline in a field unless it is
//	   escaped twice over.
//	3  `id` ON EVERY FRAME. Replies are correlated by construction, so a future pipelined or
//	   multiplexed agent needs no protocol change - the field is already there.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
)

// maxFrame is the largest frame this agent will read. A file write is the biggest thing the protocol
// carries, and 64 MiB is far more than any caller needs while still refusing a stream that would
// exhaust the guest's memory.
const maxFrame = 64 << 20

// protoName and protoVersion are announced by `info` so a host can refuse a guest it cannot talk to.
const (
	protoName    = "easyvm-agent"
	protoVersion = 1
)

// Request is one frame from the host.
type Request struct {
	ID   int64           `json:"id"`
	Op   string          `json:"op"`
	Auth string          `json:"auth,omitempty"`
	Body json.RawMessage `json:"body,omitempty"`
}

// Reply is one frame back. Exactly one of Body/Error is meaningful, chosen by OK.
type Reply struct {
	ID    int64      `json:"id"`
	OK    bool       `json:"ok"`
	Body  any        `json:"body,omitempty"`
	Error *ProtoErr  `json:"error,omitempty"`
}

// ProtoErr is a refusal: a stable machine-readable Code and a human Message. THE CODE IS THE
// CONTRACT - a caller branches on it, and the message is free to change.
type ProtoErr struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The codes this agent can answer with.
const (
	ErrBadFrame = "bad_frame"  // not a frame this agent can read
	ErrBadJSON  = "bad_json"   // framing was fine, the JSON was not
	ErrUnauth   = "unauth"     // missing or wrong `auth`
	ErrNoOp     = "no_op"      // `op` is empty
	ErrUnknown  = "unknown_op" // `op` is not one this agent runs
	ErrBadBody  = "bad_body"   // the op needs a field that is missing or wrong
	ErrNoJob    = "no_job"     // no job with that id
)

// --- framing -------------------------------------------------------------------------------

// WriteFrame writes one length-prefixed frame. THE LENGTH IS THE FRAME, so a JSON string containing
// a newline needs no escaping beyond JSON's own.
func WriteFrame(w io.Writer, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(body)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

// ReadFrame reads one length-prefixed frame into v.
//
// EVERY REASON A FRAME CANNOT BE READ IS NAMED, because this is the one place a guest and a host can
// silently disagree: a length of zero, a length past maxFrame, and a frame that ends early are three
// different bugs and should not all read as "read failed".
func ReadFrame(r io.Reader, v any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 {
		return fmt.Errorf("%w: zero-length frame", errBadFrame)
	}
	if n > maxFrame {
		return fmt.Errorf("%w: frame of %d bytes exceeds the %d-byte limit", errBadFrame, n, maxFrame)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return fmt.Errorf("%w: frame of %d bytes ended after %v", errBadFrame, n, err)
	}
	return json.Unmarshal(buf, v)
}

// itoa is used by the platform's killTree.
func itoa(n int) string { return strconv.Itoa(n) }

// errBadFrame lets ReadFrame's own failures be told from a bad payload by errors.Is.
var errBadFrame = fmt.Errorf("bad frame")

// --- the job table -------------------------------------------------------------------------

// Job is one `exec` the agent is running or has finished.
//
// THE OUTPUT IS HELD UNTIL IT IS ASKED FOR ONCE, then dropped: a host that waits for a job gets its
// answer, and an agent that kept every past command's output would grow with the host's history.
type Job struct {
	shell string
	cmd   *exec.Cmd

	mu     sync.Mutex
	done   chan struct{}
	code   int
	stdout []byte
	stderr []byte

	// answerGuard makes "collect the result" one-shot against concurrent job.wait calls, so two
	// waiters cannot both receive the same output and then have it freed from under one of them.
	answerGuard sync.Mutex
	answered    bool
}