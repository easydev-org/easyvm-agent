package main

// THE PROTOCOL'S CONTRACT, TESTED WITHOUT WINDOWS.
//
// proto.go and the ops in virtio_windows.go's `server` are transport-agnostic; only the port open is
// Windows. These tests pin the wire format and the op semantics on any platform, so a regression is
// a failing test on Linux rather than a broken Windows leg discovered twenty minutes into a run.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// oneRequestRoundTripsThroughFraming is the property every op relies on: what WriteFrame wrote,
// ReadFrame reads back identically - including a body with an embedded newline, which is exactly
// what a newline-delimited protocol like QGA's cannot do without double escaping.
func TestFramingSurvivesAnEmbeddedNewline(t *testing.T) {
	var buf bytes.Buffer
	want := Request{ID: 7, Op: "exec", Auth: "tok",
		Body: json.RawMessage(`{"shell":"echo a\nb"}`)}
	if err := WriteFrame(&buf, want); err != nil {
		t.Fatal(err)
	}
	var got Request
	if err := ReadFrame(&buf, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Op != want.Op || got.Auth != want.Auth {
		t.Fatalf("framing lost fields: got %+v want %+v", got, want)
	}
	if string(got.Body) != string(want.Body) {
		t.Fatalf("framing changed the body: got %q want %q", got.Body, want.Body)
	}
}

// THE LENGTH IS THE FRAME: a truncated stream must be an error, not a short read that a caller
// mistakes for a complete frame.
func TestReadFrameRefusesATruncatedFrame(t *testing.T) {
	var buf bytes.Buffer
	WriteFrame(&buf, Reply{ID: 1, OK: true})
	all := buf.Bytes()
	cut := all[:len(all)-3]
	if err := ReadFrame(bytes.NewReader(cut), &struct{}{}); err == nil {
		t.Fatal("a frame that ends early was read as complete")
	}
}

func TestReadFrameRefusesAnOversizedLength(t *testing.T) {
	// a length header claiming more than the limit, with no body
	hdr := []byte{0x7f, 0xff, 0xff, 0xff}
	err := ReadFrame(bytes.NewReader(hdr), &struct{}{})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("an oversized length was not refused: %v", err)
	}
}

// THE AUTH FIELD IS THE TOKEN CHECK, and an empty configured token disables it - the same rule the
// HTTP transport already has, so a guest behaves identically on both.
func TestAuthIsEnforcedOnlyWhenConfigured(t *testing.T) {
	s := newServer("secret")
	if r := s.handle(Request{ID: 1, Op: "ping"}); r.OK {
		t.Fatal("ping without auth was allowed on a server with a token")
	}
	if r := s.handle(Request{ID: 2, Op: "ping", Auth: "wrong"}); r.OK {
		t.Fatal("ping with the wrong auth was allowed")
	}
	if r := s.handle(Request{ID: 3, Op: "ping", Auth: "secret"}); !r.OK {
		t.Fatalf("ping with the right auth was refused: %+v", r.Error)
	}

	open := newServer("")
	if r := open.handle(Request{ID: 4, Op: "ping"}); !r.OK {
		t.Fatal("an empty token must disable the check, as it does on HTTP")
	}
}

// AN UNKNOWN OP IS NAMED, NOT SILENTLY IGNORED: a host that sends `exec` to an agent that only knows
// `ping` must hear which op it does not have.
func TestUnknownOpSaysWhichCodesExist(t *testing.T) {
	s := newServer("")
	r := s.handle(Request{ID: 1, Op: "launch_missiles"})
	if r.OK || r.Error == nil || r.Error.Code != ErrUnknown {
		t.Fatalf("unknown op was not refused with %s: %+v", ErrUnknown, r)
	}
	if !strings.Contains(r.Error.Message, "ping") {
		t.Fatalf("the refusal does not name the ops that exist: %q", r.Error.Message)
	}
}

// THE POINT OF `job`: one request starts work, one request waits for it. No polling.
func TestExecAndJobWait(t *testing.T) {
	s := newServer("")
	body, _ := json.Marshal(map[string]any{"argv": []string{"sh", "-c", "printf hello"}})
	r := s.handle(Request{ID: 1, Op: "exec", Body: body})
	if !r.OK {
		t.Fatalf("exec refused: %+v", r.Error)
	}
	jobName := r.Body.(map[string]any)["job"].(string)

	wait, _ := json.Marshal(map[string]any{"job": jobName, "wait": true})
	r = s.handle(Request{ID: 2, Op: "job", Body: wait})
	if !r.OK {
		t.Fatalf("job refused: %+v", r.Error)
	}
	got := r.Body.(map[string]any)
	if got["state"] != "exited" || got["code"] != 0 {
		t.Fatalf("job did not report a clean exit: %+v", got)
	}
	if got["stdout"] != "hello" {
		t.Fatalf("job lost the output: %q", got["stdout"])
	}

	// AND IT IS ONE-SHOT: asking again must not hand out the same buffer twice.
	r = s.handle(Request{ID: 3, Op: "job", Body: wait})
	if got := r.Body.(map[string]any); got["state"] != "collected" {
		t.Fatalf("a second status call was not 'collected': %+v", got)
	}
}

func TestJobRefusesAnUnknownName(t *testing.T) {
	s := newServer("")
	body, _ := json.Marshal(map[string]any{"job": "j99"})
	r := s.handle(Request{ID: 1, Op: "job", Body: body})
	if r.OK || r.Error.Code != ErrNoJob {
		t.Fatalf("an unknown job was not refused with %s: %+v", ErrNoJob, r)
	}
}

// A FAILING COMMAND IS A RESULT, NOT A TRANSPORT ERROR: `code` is non-zero and `ok` stays true,
// because the agent did what it was asked.
func TestExecReportsANonZeroCodeAsAResult(t *testing.T) {
	s := newServer("")
	body, _ := json.Marshal(map[string]any{"argv": []string{"sh", "-c", "echo oops >&2; exit 3"}})
	r := s.handle(Request{ID: 1, Op: "exec", Body: body})
	jobName := r.Body.(map[string]any)["job"].(string)
	wait, _ := json.Marshal(map[string]any{"job": jobName, "wait": true})
	r = s.handle(Request{ID: 2, Op: "job", Body: wait})
	got := r.Body.(map[string]any)
	if !r.OK || got["code"] != 3 || got["stderr"] != "oops\n" {
		t.Fatalf("a failing command was not reported as a result: ok=%v body=%+v", r.OK, got)
	}
}

// FILE BYTES ARE NOT ASSUMED TO BE UTF-8. The protocol carries them base64-encoded, and this pins
// that a byte that is not valid UTF-8 survives.
func TestFilePutAndGetRoundTripRawBytes(t *testing.T) {
	s := newServer("")
	dir := t.TempDir()
	path := dir + "/blob.bin"
	raw := []byte{0x00, 0xff, 0xfe, 0x0a, 0x0d, 0x80}

	put, _ := json.Marshal(map[string]any{"path": path, "data": b64(raw)})
	if r := s.handle(Request{ID: 1, Op: "file.put", Body: put}); !r.OK {
		t.Fatalf("file.put refused: %+v", r.Error)
	}
	get, _ := json.Marshal(map[string]any{"path": path})
	r := s.handle(Request{ID: 2, Op: "file.get", Body: get})
	if !r.OK {
		t.Fatalf("file.get refused: %+v", r.Error)
	}
	got, err := unb64(r.Body.(map[string]any)["data"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("bytes changed through the protocol: got %x want %x", got, raw)
	}
}