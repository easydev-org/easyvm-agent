package main

// THE OPS: WHAT THE easyvm-agent PROTOCOL CAN DO.
//
// THIS FILE IS PORTABLE ON PURPOSE. Only the port open is Windows (virtio_windows.go); the vocabulary
// and its semantics are not, so they are testable on any platform and a future Linux virtio-serial
// transport (or an SSH transport, or a unix socket) reuses them unchanged.
//
// THE ONE COMMAND THAT DIFFERS BY PLATFORM IS `exec`'s SHELL. "Run this line" is `cmd.exe /c` on
// Windows and `/bin/sh -c` everywhere else - which is the SAME distinction the daemon's `qga exec`
// already makes from `os`, so a caller does not have to think about it.

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

// --- the ops -------------------------------------------------------------------------------

// newServer builds the job table. Every op that runs work goes through it.
func newServer(token string) *server {
	return &server{token: token, jobs: map[string]*Job{}, nextJob: 1}
}

type server struct {
	token string

	mu      sync.Mutex
	jobs    map[string]*Job
	nextJob int
}

// handle answers exactly one request. The ops are the protocol's whole vocabulary.
func (s *server) handle(req Request) Reply {
	if req.Op == "" {
		return errReply(req.ID, ErrNoOp, "`op` is empty")
	}
	if s.token != "" && req.Auth != s.token {
		return errReply(req.ID, ErrUnauth, "missing or wrong `auth`")
	}

	switch req.Op {
	case "ping":
		return Reply{ID: req.ID, OK: true, Body: map[string]any{"pong": true}}

	case "info":
		return Reply{ID: req.ID, OK: true, Body: map[string]any{
			"name":       protoName,
			"version":    version,
			"protocol":   protoVersion,
			"os":         runtime.GOOS,
			"privileged": isPrivileged(),
			"ops":        []string{"ping", "info", "exec", "job", "kill", "file.get", "file.put", "shutdown"},
		}}

	case "exec":
		return s.opExec(req)

	case "job":
		return s.opJob(req)

	case "kill":
		return s.opKill(req)

	case "file.get":
		return s.opFileGet(req)

	case "file.put":
		return s.opFilePut(req)

	case "shutdown":
		// ANSWER FIRST, THEN ACT: the reply must reach the host before the machine stops.
		go func() {
			time.Sleep(200 * time.Millisecond)
			doShutdown()
		}()
		return Reply{ID: req.ID, OK: true, Body: map[string]any{"shutting_down": true}}
	}
	return errReply(req.ID, ErrUnknown, "this agent runs ping, info, exec, job, kill, file.get, "+
		"file.put and shutdown")
}

func errReply(id int64, code, msg string) Reply {
	return Reply{ID: id, OK: false, Error: &ProtoErr{Code: code, Message: msg}}
}

// opExec starts a command and returns its job name. It does NOT wait: `job` (optionally with
// `"wait":true`) is what waits, so a slow command does not hold the request loop.
func (s *server) opExec(req Request) Reply {
	var b struct {
		Shell string   `json:"shell"` // a command line, run through the platform's shell
		Argv  []string `json:"argv"`  // or a program and its arguments, run directly
		Cwd   string   `json:"cwd"`
	}
	if err := jsonUnmarshalBody(req.Body, &b); err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	if b.Shell == "" && len(b.Argv) == 0 {
		return errReply(req.ID, ErrBadBody, "`exec` needs `shell` or `argv`")
	}

	var cmd *exec.Cmd
	if len(b.Argv) > 0 {
		cmd = exec.Command(b.Argv[0], b.Argv[1:]...)
	} else {
		// THE PLATFORM'S SHELL, because "run this line" is what a caller means.
		if runtime.GOOS == "windows" {
			cmd = exec.Command("cmd.exe", "/c", b.Shell)
		} else {
			cmd = exec.Command("/bin/sh", "-c", b.Shell)
		}
	}
	if b.Cwd != "" {
		cmd.Dir = b.Cwd
	}
	// NO CONSOLE WINDOW, and the child inherits this agent's token - SYSTEM when the service runs,
	// which is the authority `exec` is FOR.
	setNoWindow(cmd)
	var stdout, stderr lockedBuf
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Start(); err != nil {
		return errReply(req.ID, ErrBadBody, "starting the command: "+err.Error())
	}

	s.mu.Lock()
	id := fmt.Sprintf("j%d", s.nextJob)
	s.nextJob++
	job := &Job{shell: b.Shell, cmd: cmd, done: make(chan struct{})}
	s.jobs[id] = job
	s.mu.Unlock()

	go func() {
		err := cmd.Wait()
		job.mu.Lock()
		job.stdout, job.stderr = stdout.Bytes(), stderr.Bytes()
		job.mu.Unlock()
		job.code = exitCode(err)
		close(job.done)
	}()

	return Reply{ID: req.ID, OK: true, Body: map[string]any{"job": id}}
}

// opJob reports a job, and with `"wait":true` blocks on the guest until it finishes - which is the
// difference from QGA's poll `guest-exec-status`.
func (s *server) opJob(req Request) Reply {
	var b struct {
		Job  string `json:"job"`
		Wait bool   `json:"wait"`
	}
	if err := jsonUnmarshalBody(req.Body, &b); err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	s.mu.Lock()
	j := s.jobs[b.Job]
	s.mu.Unlock()
	if j == nil {
		return errReply(req.ID, ErrNoJob, "no job named "+b.Job)
	}

	if b.Wait {
		<-j.done
	}

	select {
	case <-j.done:
		// ONE-SHOT COLLECTION: the first status call that sees a finished job takes its output and
		// drops it, so a host that forgets cannot grow the agent, and two waiters cannot both read
		// the same buffer.
		j.answerGuard.Lock()
		if j.answered {
			j.answerGuard.Unlock()
			return Reply{ID: req.ID, OK: true, Body: map[string]any{"state": "collected"}}
		}
		j.answered = true
		j.answerGuard.Unlock()

		j.mu.Lock()
		out, errOut := j.stdout, j.stderr
		j.mu.Unlock()
		return Reply{ID: req.ID, OK: true, Body: map[string]any{
			"state":  "exited",
			"code":   j.code,
			"stdout": string(out),
			"stderr": string(errOut),
		}}
	default:
		return Reply{ID: req.ID, OK: true, Body: map[string]any{"state": "running"}}
	}
}

func (s *server) opKill(req Request) Reply {
	var b struct {
		Job string `json:"job"`
	}
	if err := jsonUnmarshalBody(req.Body, &b); err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	s.mu.Lock()
	j := s.jobs[b.Job]
	s.mu.Unlock()
	if j == nil {
		return errReply(req.ID, ErrNoJob, "no job named "+b.Job)
	}
	select {
	case <-j.done:
		return Reply{ID: req.ID, OK: true, Body: map[string]any{"killed": false, "already_exited": true}}
	default:
		// THE JOB HOLDS THE *exec.Cmd ONLY THROUGH ITS DONE CHANNEL, so kill by killing the tree the
		// agent started: `taskkill /T` is what also takes a shell's children with it.
		killTree(j)
		return Reply{ID: req.ID, OK: true, Body: map[string]any{"killed": true}}
	}
}

func (s *server) opFileGet(req Request) Reply {
	var b struct {
		Path string `json:"path"`
	}
	if err := jsonUnmarshalBody(req.Body, &b); err != nil || b.Path == "" {
		return errReply(req.ID, ErrBadBody, "`file.get` needs `path`")
	}
	data, err := os.ReadFile(b.Path)
	if err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	return Reply{ID: req.ID, OK: true, Body: map[string]any{
		"path": b.Path, "bytes": len(data), "data": b64(data)}}
}

func (s *server) opFilePut(req Request) Reply {
	var b struct {
		Path    string `json:"path"`
		Data    string `json:"data"`
		Append  bool   `json:"append"`
		Mode    int    `json:"mode"`
	}
	if err := jsonUnmarshalBody(req.Body, &b); err != nil || b.Path == "" {
		return errReply(req.ID, ErrBadBody, "`file.put` needs `path` and `data`")
	}
	data, err := unb64(b.Data)
	if err != nil {
		return errReply(req.ID, ErrBadBody, "`data` is not base64: "+err.Error())
	}
	flags := os.O_CREATE | os.O_WRONLY
	if b.Append {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	mode := os.FileMode(0o644)
	if b.Mode != 0 {
		mode = os.FileMode(b.Mode)
	}
	f, err := os.OpenFile(b.Path, flags, mode)
	if err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	defer f.Close()
	n, err := f.Write(data)
	if err != nil {
		return errReply(req.ID, ErrBadBody, err.Error())
	}
	return Reply{ID: req.ID, OK: true, Body: map[string]any{"wrote": n, "path": b.Path}}
}


// --- small shared helpers -------------------------------------------------------------------

// lockedBuf is a concurrency-safe buffer: the child's copier goroutine writes while the job's reader
// may be collecting.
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

// isPrivileged reports whether this agent can do SYSTEM/root-level work, which `info` announces.
func isPrivileged() bool { return os.Geteuid() == 0 || runtime.GOOS == "windows" }
