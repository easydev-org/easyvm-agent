package main

// THE OPS: WHAT THE easyvm-agent PROTOCOL v2 CAN DO - dispatch on the protobuf oneof.
//
// THIS FILE IS PORTABLE ON PURPOSE. Only the port open (and the shell/kill/shutdown commands) differ by
// OS; the vocabulary and its semantics do not. The per-OS bits are the small functions in
// platform_*.go and the shell choice below.

import (
	"crypto/sha256"
	"fmt"
	"hash"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	agentpb "github.com/easydev-org/easyeditfs/agent/proto/gen"
)

func newServer(token string) *server {
	return &server{token: token, jobs: map[uint64]*Job{}, streams: map[uint32]*stream{}}
}

type server struct {
	token string

	mu      sync.Mutex
	jobs    map[uint64]*Job
	streams map[uint32]*stream
	nextStr uint32
}

// stream is an open large-file transfer. READ holds an *os.File to read forward; WRITE holds one to
// write into, plus a running sha256 and byte count for the close-time checksum.
type stream struct {
	f     *os.File
	mode  agentpb.Mode
	bytes uint64
	h     hash.Hash
}

// handle answers exactly one Request frame. It reads Request.op (the oneof), never a string.
func (s *server) handle(f *agentpb.Frame) *agentpb.Frame {
	req := f.GetReq()
	if req == nil {
		return errFrame(f.GetId(), "bad_frame", "frame has no `req`")
	}
	if s.token != "" && req.GetAuth() != s.token {
		return errFrame(f.GetId(), "unauth", "missing or wrong `auth`")
	}

	switch op := req.GetOp().(type) {
	case *agentpb.Request_Ping:
		return okFrame(f.GetId(), &agentpb.Reply_Ping{Ping: &agentpb.PingReply{Pong: true}})

	case *agentpb.Request_Info:
		return okFrame(f.GetId(), &agentpb.Reply_Info{Info: &agentpb.InfoReply{
			Version: version, Protocol: 2, Os: runtime.GOOS, Arch: runtime.GOARCH,
			Privileged: isPrivileged(), Ops: supportedOps(),
		}})

	case *agentpb.Request_Exec:
		return s.opExec(f.GetId(), op.Exec)
	case *agentpb.Request_ExecStatus:
		return s.opExecStatus(f.GetId(), op.ExecStatus)
	case *agentpb.Request_Job:
		return s.opJob(f.GetId(), op.Job)
	case *agentpb.Request_Kill:
		return s.opKill(f.GetId(), op.Kill)

	case *agentpb.Request_FileGet:
		return s.opFileGet(f.GetId(), op.FileGet)
	case *agentpb.Request_FilePut:
		return s.opFilePut(f.GetId(), op.FilePut)
	case *agentpb.Request_FileStat:
		return s.opFileStat(f.GetId(), op.FileStat)
	case *agentpb.Request_FileList:
		return s.opFileList(f.GetId(), op.FileList)
	case *agentpb.Request_FileOpen:
		return s.opFileOpen(f.GetId(), op.FileOpen)
	case *agentpb.Request_FileRead:
		return s.opFileRead(f.GetId(), op.FileRead)
	case *agentpb.Request_FileWriteStart:
		return s.opFileWriteStart(f.GetId(), op.FileWriteStart)
	case *agentpb.Request_FileClose:
		return s.opFileClose(f.GetId(), op.FileClose)

	case *agentpb.Request_Shutdown:
		return s.opShutdown(f.GetId(), op.Shutdown)
	case *agentpb.Request_NetIfaces:
		return s.opNetIfaces(f.GetId())
	}
	return errFrame(f.GetId(), "unknown_op", "this frame's op is not one this agent runs")
}

// handleChunk writes one FileChunk into its open WRITE stream. It is separate from handle because a
// chunk carries no Request - it is data for a stream the caller already opened.
func (s *server) handleChunk(f *agentpb.Frame) *agentpb.Frame {
	ch := f.GetChunk()
	if ch == nil {
		return errFrame(f.GetId(), "bad_frame", "frame has no `chunk`")
	}
	s.mu.Lock()
	st := s.streams[ch.GetStream()]
	s.mu.Unlock()
	if st == nil || st.mode != agentpb.Mode_WRITE {
		return errFrame(f.GetId(), "no_stream", "no write stream "+itoa64(uint64(ch.GetStream())))
	}
	if _, err := st.f.WriteAt(ch.GetData(), int64(ch.GetOffset())); err != nil {
		return errFrame(f.GetId(), "bad_body", err.Error())
	}
	st.bytes += uint64(len(ch.GetData()))
	if st.h != nil {
		st.h.Write(ch.GetData())
	}
	return okFrame(f.GetId(), nil) // acknowledgement: flow control for window=1 write
}

func supportedOps() []string {
	return []string{"ping", "info", "exec", "exec_status", "job", "kill",
		"file_get", "file_put", "file_stat", "file_list",
		"file_open", "file_read", "file_write_start", "file_close",
		"shutdown", "net_ifaces"}
}

// ---- frame helpers ----

func okFrame(id uint64, body any) *agentpb.Frame {
	r := &agentpb.Reply{Ok: true}
	switch b := body.(type) {
	case *agentpb.Reply_Ping:
		r.Body = b
	case *agentpb.Reply_Info:
		r.Body = b
	case *agentpb.Reply_Exec:
		r.Body = b
	case *agentpb.Reply_ExecStatus:
		r.Body = b
	case *agentpb.Reply_Job:
		r.Body = b
	case *agentpb.Reply_FileGet:
		r.Body = b
	case *agentpb.Reply_FilePut:
		r.Body = b
	case *agentpb.Reply_FileStat:
		r.Body = b
	case *agentpb.Reply_FileList:
		r.Body = b
	case *agentpb.Reply_FileOpen:
		r.Body = b
	case *agentpb.Reply_FileClose:
		r.Body = b
	case *agentpb.Reply_Shutdown:
		r.Body = b
	case *agentpb.Reply_NetIfaces:
		r.Body = b
	case nil:
		// no body (e.g. an ack)
	default:
		panic(fmt.Sprintf("okFrame: unhandled body %T", body))
	}
	return &agentpb.Frame{Id: id, Msg: &agentpb.Frame_Reply{Reply: r}}
}

func errFrame(id uint64, code, msg string) *agentpb.Frame {
	return &agentpb.Frame{Id: id, Msg: &agentpb.Frame_Reply{Reply: &agentpb.Reply{
		Ok: false, Error: &agentpb.Error{Code: code, Message: msg}}}}
}

// ============================ execute ============================

func (s *server) opExec(id uint64, b *agentpb.ExecRequest) *agentpb.Frame {
	var cmd *exec.Cmd
	if len(b.GetArgv()) > 0 {
		cmd = exec.Command(b.GetArgv()[0], b.GetArgv()[1:]...)
	} else if b.GetShell() != "" {
		// defaultShell is the argv PREFIX (`sh -c` / `cmd /d /s /c`); the line is the final argument.
		argv := append(defaultShell(), b.GetShell())
		cmd = exec.Command(argv[0], argv[1:]...)
	} else {
		return errFrame(id, "bad_body", "`exec` needs `shell` or `argv`")
	}
	if b.GetCwd() != "" {
		cmd.Dir = b.GetCwd()
	}
	if len(b.GetEnv()) > 0 {
		cmd.Env = append(shellEnv(), b.GetEnv()...)
	} else {
		// ALWAYS hand the child a usable environment: an agent started by `nohup` has no PATH, so
		// bare tool names (getprop/settings/awk/...) would be 'command not found'. shellEnv() fills a
		// PATH from the dirs that exist here (Android /system/bin, nixos /run/current-system/sw/bin, ...).
		cmd.Env = shellEnv()
	}
	setNoWindow(cmd)
	var stdout, stderr lockedBuf
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Start(); err != nil {
		return errFrame(id, "bad_body", "starting the command: "+err.Error())
	}

	s.mu.Lock()
	pid := uint64(cmd.Process.Pid)
	job := &Job{cmd: cmd, done: make(chan struct{})}
	s.jobs[pid] = job
	s.mu.Unlock()

	go func() {
		err := cmd.Wait()
		job.mu.Lock()
		job.stdout, job.stderr = stdout.Bytes(), stderr.Bytes()
		job.mu.Unlock()
		job.code = exitCode(err)
		close(job.done)
	}()

	return okFrame(id, &agentpb.Reply_Exec{Exec: &agentpb.ExecReply{Pid: pid}})
}

func (s *server) opExecStatus(id uint64, b *agentpb.ExecStatusRequest) *agentpb.Frame {
	s.mu.Lock()
	j := s.jobs[b.GetPid()]
	s.mu.Unlock()
	if j == nil {
		return errFrame(id, "no_job", "no job for pid "+itoa64(b.GetPid()))
	}
	select {
	case <-j.done:
		j.mu.Lock()
		out, errOut := j.stdout, j.stderr
		code := j.code
		j.mu.Unlock()
		return okFrame(id, &agentpb.Reply_ExecStatus{ExecStatus: &agentpb.ExecStatusReply{
			Exited: true, Exitcode: int32(code), OutData: out, ErrData: errOut,
		}})
	default:
		return okFrame(id, &agentpb.Reply_ExecStatus{ExecStatus: &agentpb.ExecStatusReply{Exited: false}})
	}
}

func (s *server) opJob(id uint64, b *agentpb.JobRequest) *agentpb.Frame {
	s.mu.Lock()
	j := s.jobs[b.GetPid()]
	s.mu.Unlock()
	if j == nil {
		return errFrame(id, "no_job", "no job for pid "+itoa64(b.GetPid()))
	}
	if b.GetWait() {
		<-j.done
	}
	select {
	case <-j.done:
		j.mu.Lock()
		out, errOut := j.stdout, j.stderr
		code := j.code
		j.mu.Unlock()
		return okFrame(id, &agentpb.Reply_Job{Job: &agentpb.JobReply{
			State: "exited", Code: int32(code), Stdout: out, Stderr: errOut}})
	default:
		return okFrame(id, &agentpb.Reply_Job{Job: &agentpb.JobReply{State: "running"}})
	}
}

func (s *server) opKill(id uint64, b *agentpb.KillRequest) *agentpb.Frame {
	s.mu.Lock()
	j := s.jobs[b.GetPid()]
	s.mu.Unlock()
	if j == nil {
		return errFrame(id, "no_job", "no job for pid "+itoa64(b.GetPid()))
	}
	killTree(j)
	return okFrame(id, nil)
}

// ============================ files ============================

func (s *server) opFileGet(id uint64, b *agentpb.FileGetRequest) *agentpb.Frame {
	data, err := os.ReadFile(b.GetPath())
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	off := b.GetOffset()
	if off > uint64(len(data)) {
		off = uint64(len(data))
	}
	data = data[off:]
	if c := b.GetCount(); c > 0 && uint64(c) < uint64(len(data)) {
		return okFrame(id, &agentpb.Reply_FileGet{FileGet: &agentpb.FileGetReply{Data: data[:c], Eof: false}})
	}
	return okFrame(id, &agentpb.Reply_FileGet{FileGet: &agentpb.FileGetReply{Data: data, Eof: true}})
}

func (s *server) opFilePut(id uint64, b *agentpb.FilePutRequest) *agentpb.Frame {
	flags := os.O_CREATE | os.O_WRONLY
	if b.GetAppend() {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	mode := os.FileMode(0o644)
	if b.GetMode() != 0 {
		mode = os.FileMode(b.GetMode())
	}
	os.MkdirAll(filepath.Dir(b.GetPath()), 0o755)
	f, err := os.OpenFile(b.GetPath(), flags, mode)
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	defer f.Close()
	n, err := f.Write(b.GetData())
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	return okFrame(id, &agentpb.Reply_FilePut{FilePut: &agentpb.FilePutReply{Wrote: uint64(n)}})
}

func (s *server) opFileStat(id uint64, b *agentpb.FileStatRequest) *agentpb.Frame {
	fi, err := os.Lstat(b.GetPath())
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	return okFrame(id, &agentpb.Reply_FileStat{FileStat: &agentpb.FileStatReply{
		Size: uint64(fi.Size()), Mode: uint32(fi.Mode()), MtimeUnix: fi.ModTime().Unix(),
		IsDir: fi.IsDir(), Symlink: fi.Mode()&os.ModeSymlink != 0,
	}})
}

func (s *server) opFileList(id uint64, b *agentpb.FileListRequest) *agentpb.Frame {
	ents, err := os.ReadDir(b.GetPath())
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	out := make([]*agentpb.DirEntry, 0, len(ents))
	for _, e := range ents {
		info, _ := e.Info()
		var size uint64
		var mode uint32
		if info != nil {
			size = uint64(info.Size())
			mode = uint32(info.Mode())
		}
		out = append(out, &agentpb.DirEntry{
			Name: e.Name(), Size: size, Mode: mode,
			IsDir: e.IsDir(), Symlink: e.Type()&os.ModeSymlink != 0,
		})
	}
	return okFrame(id, &agentpb.Reply_FileList{FileList: &agentpb.FileListReply{Entries: out}})
}

// ---- streamed transfer ----

func (s *server) opFileOpen(id uint64, b *agentpb.FileOpenRequest) *agentpb.Frame {
	flag := os.O_RDONLY
	if b.GetMode() == agentpb.Mode_WRITE {
		flag = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		os.MkdirAll(filepath.Dir(b.GetPath()), 0o755)
	}
	f, err := os.OpenFile(b.GetPath(), flag, 0o644)
	if err != nil {
		return errFrame(id, "bad_body", err.Error())
	}
	s.mu.Lock()
	s.nextStr++
	sid := s.nextStr
	st := &stream{f: f, mode: b.GetMode()}
	if b.GetMode() == agentpb.Mode_WRITE {
		st.h = sha256.New()
	}
	s.streams[sid] = st
	s.mu.Unlock()

	var size uint64
	if b.GetMode() == agentpb.Mode_READ {
		if fi, err := f.Stat(); err == nil {
			size = uint64(fi.Size())
		}
	}
	return okFrame(id, &agentpb.Reply_FileOpen{FileOpen: &agentpb.FileOpenReply{Stream: sid, Size: size}})
}

// opFileRead answers with ONE FileChunk frame (not a Reply): the guest reads at most `max` bytes at
// `offset` and sends them as a chunk with the request's id. The host pulls the next chunk only after
// consuming this one, so the guest holds one chunk at a time at any file size.
func (s *server) opFileRead(id uint64, b *agentpb.FileReadRequest) *agentpb.Frame {
	s.mu.Lock()
	st := s.streams[b.GetStream()]
	s.mu.Unlock()
	if st == nil || st.mode != agentpb.Mode_READ {
		return errFrame(id, "no_stream", "no read stream "+itoa64(uint64(b.GetStream())))
	}
	sz := b.GetMax()
	if sz == 0 {
		sz = 4 << 20
	}
	buf := make([]byte, sz)
	n, err := st.f.ReadAt(buf, int64(b.GetOffset()))
	if err != nil && n == 0 && err.Error() != "EOF" {
		return errFrame(id, "bad_body", err.Error())
	}
	eof := int64(n) < int64(sz) // short read = end of file
	return &agentpb.Frame{Id: id, Msg: &agentpb.Frame_Chunk{Chunk: &agentpb.FileChunk{
		Stream: b.GetStream(), Offset: b.GetOffset(), Eof: eof, Data: buf[:n]}}}
}

func (s *server) opFileWriteStart(id uint64, b *agentpb.FileWriteStart) *agentpb.Frame {
	s.mu.Lock()
	st := s.streams[b.GetStream()]
	s.mu.Unlock()
	if st == nil || st.mode != agentpb.Mode_WRITE {
		return errFrame(id, "no_stream", "no write stream "+itoa64(uint64(b.GetStream())))
	}
	// The chunk frames that follow carry the data; this is just the ack of the previous chunk and the
	// promise the next may come. (window=1: the host sends one chunk, waits for this reply, repeats.)
	return okFrame(id, nil)
}

func (s *server) opFileClose(id uint64, b *agentpb.FileCloseRequest) *agentpb.Frame {
	s.mu.Lock()
	st := s.streams[b.GetStream()]
	delete(s.streams, b.GetStream())
	s.mu.Unlock()
	if st == nil {
		return errFrame(id, "no_stream", "no stream "+itoa64(uint64(b.GetStream())))
	}
	_ = st.f.Sync()
	_ = st.f.Close()
	var sum []byte
	if st.h != nil {
		sum = st.h.Sum(nil)
	}
	return okFrame(id, &agentpb.Reply_FileClose{FileClose: &agentpb.FileCloseReply{
		Bytes: st.bytes, Sha256: sum}})
}

// ============================ power / query ============================

func (s *server) opShutdown(id uint64, b *agentpb.ShutdownRequest) *agentpb.Frame {
	go func() {
		time.Sleep(200 * time.Millisecond)
		doShutdown(b.GetMode())
	}()
	return okFrame(id, &agentpb.Reply_Shutdown{Shutdown: &agentpb.ShutdownReply{Accepted: true}})
}

// --- small shared helpers -------------------------------------------------------------------

type lockedBuf struct {
	mu sync.Mutex
	b  []byte
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b = append(l.b, p...)
	return len(p), nil
}
func (l *lockedBuf) Bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]byte, len(l.b))
	copy(out, l.b)
	return out
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 1
}

func isPrivileged() bool { return os.Geteuid() == 0 || runtime.GOOS == "windows" }
