package main

// PROTOCOL v2: framing, exec, streamed file transfer with checksum, and concurrency - over net.Pipe.

import (
	"bufio"
	"crypto/sha256"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

type cli struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex
	id uint64
}

func newCli(c net.Conn) *cli { return &cli{c: c, r: bufio.NewReader(c)} }

func (c *cli) send(f *agentpb.Frame) {
	c.mu.Lock()
	c.id++
	f.Id = c.id
	c.mu.Unlock()
	if err := writeFrame(c.c, f); err != nil {
		panic(err)
	}
}
func (c *cli) recv(t *testing.T) *agentpb.Frame {
	t.Helper()
	f, err := readFrame(c.r)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	return f
}

func reqPing(auth string) *agentpb.Frame {
	return &agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{Auth: auth,
		Op: &agentpb.Request_Ping{Ping: &agentpb.PingRequest{}}}}}
}
func reqExec(shell string) *agentpb.Frame {
	return &agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_Exec{Exec: &agentpb.ExecRequest{Shell: shell}}}}}
}

func start(t *testing.T) *cli {
	host, guest := net.Pipe()
	t.Cleanup(func() { host.Close(); guest.Close() })
	go servePort(guest, guest, "")
	return newCli(host)
}

func TestPingAndInfo(t *testing.T) {
	c := start(t)
	c.send(reqPing(""))
	f := c.recv(t)
	if !f.GetReply().GetOk() || !f.GetReply().GetPing().GetPong() {
		t.Fatalf("ping: %v", f)
	}
	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_Info{Info: &agentpb.InfoRequest{}}}}})
	f = c.recv(t)
	if f.GetReply().GetInfo().GetProtocol() != 2 {
		t.Fatalf("info protocol != 2: %v", f.GetReply().GetInfo())
	}
}

func TestExecAndJobWait(t *testing.T) {
	c := start(t)
	c.send(reqExec("echo hello-v2; exit 3"))
	f := c.recv(t)
	pid := f.GetReply().GetExec().GetPid()
	if pid == 0 {
		t.Fatalf("no pid: %v", f)
	}
	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_Job{Job: &agentpb.JobRequest{Pid: pid, Wait: true}}}}})
	j := c.recv(t).GetReply().GetJob()
	if j.GetState() != "exited" || j.GetCode() != 3 {
		t.Fatalf("job: %v", j)
	}
	if string(j.GetStdout()) != "hello-v2\n" {
		t.Fatalf("stdout=%q", j.GetStdout())
	}
}

func TestStreamedFileRoundTripWithChecksum(t *testing.T) {
	c := start(t)
	// Write a 10 MiB file via streamed chunks (offset-addressed, window=1).
	const total = 10 << 20
	payload := make([]byte, total)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	path := t.TempDir() + "/big.bin"

	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_FileOpen{FileOpen: &agentpb.FileOpenRequest{Path: path, Mode: agentpb.Mode_WRITE}}}}})
	sid := c.recv(t).GetReply().GetFileOpen().GetStream()
	if sid == 0 {
		t.Fatal("no stream id")
	}

	const chunk = 4 << 20
	for off := 0; off < total; off += chunk {
		end := off + chunk
		if end > total {
			end = total
		}
		c.send(&agentpb.Frame{Msg: &agentpb.Frame_Chunk{Chunk: &agentpb.FileChunk{
			Stream: sid, Offset: uint64(off), Data: payload[off:end], Eof: end == total}}})
		if r := c.recv(t); !r.GetReply().GetOk() {
			t.Fatalf("chunk ack not ok: %v", r.GetReply())
		}
	}
	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_FileClose{FileClose: &agentpb.FileCloseRequest{Stream: sid}}}}})
	cl := c.recv(t).GetReply().GetFileClose()
	want := sha256.Sum256(payload)
	if cl.GetBytes() != total || string(cl.GetSha256()) != string(want[:]) {
		t.Fatalf("close: bytes=%d sha ok=%v", cl.GetBytes(), string(cl.GetSha256()) == string(want[:]))
	}

	// Read it back in 4 MiB pulls.
	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_FileOpen{FileOpen: &agentpb.FileOpenRequest{Path: path, Mode: agentpb.Mode_READ}}}}})
	rsid := c.recv(t).GetReply().GetFileOpen().GetStream()
	var got []byte
	var off uint64
	for {
		c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
			Op: &agentpb.Request_FileRead{FileRead: &agentpb.FileReadRequest{Stream: rsid, Offset: off, Max: chunk}}}}})
		ch := c.recv(t).GetChunk()
		got = append(got, ch.GetData()...)
		off += uint64(len(ch.GetData()))
		if ch.GetEof() {
			break
		}
	}
	if string(got) != string(payload) {
		t.Fatalf("read-back mismatch: %d vs %d bytes", len(got), len(payload))
	}
}

func TestSlowJobDoesNotBlockPing(t *testing.T) {
	c := start(t)
	c.send(reqExec("sleep 2"))
	pid := c.recv(t).GetReply().GetExec().GetPid()
	// job wait (slow) + ping (fast) back to back; ping must answer first.
	c.send(&agentpb.Frame{Msg: &agentpb.Frame_Req{Req: &agentpb.Request{
		Op: &agentpb.Request_Job{Job: &agentpb.JobRequest{Pid: pid, Wait: true}}}}})
	waitID := c.id
	c.send(reqPing(""))
	pingID := c.id

	start := time.Now()
	first := c.recv(t)
	elapsed := time.Since(start)
	if first.GetId() != pingID {
		t.Fatalf("expected ping id %d first, got %d after %s (slow job blocked it)", pingID, first.GetId(), elapsed)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("ping took %s: it queued behind the slow job", elapsed)
	}
	if second := c.recv(t); second.GetId() != waitID {
		t.Fatalf("expected job.wait id %d, got %d", waitID, second.GetId())
	}
}

var _ = io.EOF
