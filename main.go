// Command easyeditfs-agent is a minimal, dependency-free HTTP agent that runs INSIDE an appliance
// guest so a HOST-side script can edit a disk image attached to that guest.
//
// = WHY IT EXISTS ==========================================================================
//
// libguestfs drives an appliance over a private channel. The QEMU Guest Agent would do, but on
// FreeBSD/NetBSD `qemu-guest-agent` is a PYTHON program that drags in python3 + glib (~1.5 GiB
// unpacked, MEASURED), which is absurd inside a minimal appliance - and it left the UFS dirty on
// shutdown, making the published disk unbootable. So this is the replacement: ONE static Go binary,
// a handful of HTTP endpoints, no dependencies, identical on Linux, FreeBSD and NetBSD.
//
// = WHY HTTP OVER QEMU USER-NETWORK ========================================================
//
// The transport has to work on all three OSes with no privileges and no configuration inside the
// guest. qemu's user-mode network gives the guest a fixed 10.0.2.15 and lets the host forward a local
// port to a guest port:
//
//	-netdev user,id=n0,hostfwd=tcp:127.0.0.1:PORT-:AGENT_PORT
//
// so the host reaches `http://127.0.0.1:PORT` and the agent listens on `:AGENT_PORT` (default 47590).
// The forward binds 127.0.0.1 on the HOST, so nothing but the launching process can reach the agent -
// that local-only binding is the security boundary; a token is still required as defence in depth.
//
// = ROOT, ALWAYS, AT BOOT =================================================================
//
// The appliance image starts this from its init (systemd/rc.d) as root, `Restart=always`. It does not
// drop privileges: it exists to run `mount`, `mkfs`, `chroot`, `zpool` on the target disk, which are
// root operations by definition - that is the whole point of an appliance.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const defaultPort = 47590

// version is stamped by the Makefile/CI (`-X main.version=...`); "dev" for a plain `go build`.
var version = "dev"

func main() {
	port := flag.Int("port", envInt("AGENT_PORT", defaultPort), "listen port (default $AGENT_PORT or 47590)")
	addr := flag.String("addr", "0.0.0.0", "listen address")
	token := flag.String("token", os.Getenv("AGENT_TOKEN"), "required X-Agent-Token (empty disables the check)")
	serial := flag.Bool("virtio-serial", false, "serve the easyvm-agent protocol (proto.go) on the "+
		`virtio-serial port \\.\Global\org.easyvm.agent.0 instead of HTTP; Windows only. This is `+
		"the transport with no network at all: the host side is a unix socket the daemon owns, the "+
		"guest side is a device node, and nothing on a wire can reach `exec`")
	connect := flag.String("connect", "", "dial OUT to host:port and serve the easyvm-agent protocol "+
		"over that TCP connection (the NAT-only reverse channel: the guest reaches the daemon by an "+
		"ordinary outbound connection, and nothing can connect INTO the guest). Empty disables it")
	flag.Parse()

	if os.Geteuid() != 0 && runtime.GOOS != "windows" {
		log.Printf("WARNING: not running as root; mount/mkfs/chroot against the target will fail")
	}

	// THE virtio-serial TRANSPORT HAS NO NETWORK, which is the point: see proto.go for the protocol
	// (ours - length-prefixed frames, jobs instead of pid polling) and virtio_windows.go for why its
	// boundary is a device node rather than a TCP port.
	if *serial {
		if err := runVirtioSerial(*token); err != nil {
			log.Fatalf("virtio-serial: %v", err)
		}
		return
	}

	// THE REVERSE CHANNEL (NAT-ONLY): DIAL OUT TO THE DAEMON AND SERVE THE PROTOCOL OVER THAT TCP
	// CONNECTION. The pipeline is NAT-only, so the guest cannot be connected INTO; instead the guest
	// opens an ordinary outbound connection to the daemon's bridge listener (172.30.0.1:47590) at
	// boot. Nothing on the guest listens, and nothing on any network can reach `exec`.
	if *connect != "" {
		if err := runReverseConnect(*connect, *token); err != nil {
			log.Fatalf("connect: %v", err)
		}
		return
	}

	mux := http.NewServeMux()
	a := &agent{token: *token}
	mux.HandleFunc("/healthz", a.healthz)
	mux.HandleFunc("/exec", a.exec)
	mux.HandleFunc("/files", a.listFiles)
	mux.HandleFunc("/file", a.file)
	mux.HandleFunc("/shutdown", a.shutdown)

	srv := &http.Server{
		Addr:              *addr + ":" + strconv.Itoa(*port),
		Handler:           logMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("easyeditfs-agent %s listening on %s:%d (root=%v)", version, *addr, *port, os.Geteuid() == 0)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

type agent struct{ token string }

// authOK enforces the token when one is configured. An empty token (image had none) is allowed so a
// hand-run agent on a laptop works; the launch path always sets one.
func (a *agent) authOK(w http.ResponseWriter, r *http.Request) bool {
	if a.token == "" {
		return true
	}
	if r.Header.Get("X-Agent-Token") != a.token {
		http.Error(w, "bad or missing X-Agent-Token", http.StatusForbidden)
		return false
	}
	return true
}

// GET /healthz - the host polls this to know the agent is up (and it answers as root).
func (a *agent) healthz(w http.ResponseWriter, r *http.Request) {
	if !a.authOK(w, r) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "root": os.Geteuid() == 0, "version": version})
}

// POST /exec {"argv":["mkfs.ext4","-F","/dev/vdb"], "timeout":600}
//
//	or {"sh":"mount /dev/vdb /mnt", "timeout":600}
//
// runs the program as root and returns {code,stdout,stderr}.
func (a *agent) exec(w http.ResponseWriter, r *http.Request) {
	if !a.authOK(w, r) {
		return
	}
	var req struct {
		Argv    []string `json:"argv"`
		Sh      string   `json:"sh"`
		Timeout int      `json:"timeout"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	var cmd *exec.Cmd
	switch {
	case len(req.Argv) > 0:
		cmd = exec.Command(req.Argv[0], req.Argv[1:]...)
	case strings.TrimSpace(req.Sh) != "":
		shell := []string{"/bin/sh", "-c", req.Sh}
		if runtime.GOOS == "windows" {
			shell = []string{"cmd.exe", "/c", req.Sh}
		}
		cmd = exec.Command(shell[0], shell[1:]...)
	default:
		http.Error(w, "need `argv` or `sh`", http.StatusBadRequest)
		return
	}
	// A LONG CHILD (mkfs on a 128 GiB image) is not tied to the host's HTTP connection: this handler
	// waits for it (exec is synchronous), and a caller that gave up only stops waiting - the process
	// keeps running until `cmd.Wait()` returns or the timeout kills it with Process.Kill().
	// CAPPED OUTPUT: a command like `cat hugefile` or `rsync -v` can print gigabytes, and an
	// unbounded strings.Builder would grow to match and OOM the appliance. 2 MiB per stream is far
	// more than mkfs/mount/list ever print; past it, output is truncated with a marker.
	out := &capped{limit: 2 << 20}
	errb := &capped{limit: 2 << 20}
	cmd.Stdout = out
	cmd.Stderr = errb

	if err := cmd.Start(); err != nil {
		writeJSON(w, map[string]any{"code": 127, "stdout": "", "stderr": err.Error()})
		return
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 3600
	}
	select {
	case err := <-done:
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = 1
			}
		}
		writeJSON(w, map[string]any{"code": code, "stdout": out.String(), "stderr": errb.String()})
	case <-time.After(time.Duration(timeout) * time.Second):
		_ = cmd.Process.Kill()
		writeJSON(w, map[string]any{"code": 124, "stdout": out.String(),
			"stderr": errb.String() + "\n(easyeditfs-agent: timed out)"})
	}
}

// GET /files?path=/mnt/etc -> {entries:[{name,size,mode,is_dir,symlink}]}
func (a *agent) listFiles(w http.ResponseWriter, r *http.Request) {
	if !a.authOK(w, r) {
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		p = "/"
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type entry struct {
		Name    string `json:"name"`
		Size    int64  `json:"size"`
		Mode    string `json:"mode"`
		IsDir   bool   `json:"is_dir"`
		Symlink bool   `json:"symlink"`
	}
	out := make([]entry, 0, len(ents))
	for _, e := range ents {
		info, _ := e.Info()
		var size int64
		if info != nil {
			size = info.Size()
		}
		out = append(out, entry{
			Name:    e.Name(),
			Size:    size,
			Mode:    e.Type().String(),
			IsDir:   e.IsDir(),
			Symlink: e.Type()&os.ModeSymlink != 0,
		})
	}
	writeJSON(w, map[string]any{"path": p, "entries": out})
}

// GET  /file?path=/mnt/x   -> the bytes
// PUT  /file?path=/mnt/x   -> write the request body (creating parents)
// DELETE /file?path=/mnt/x -> remove
func (a *agent) file(w http.ResponseWriter, r *http.Request) {
	if !a.authOK(w, r) {
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		http.Error(w, "need ?path=", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodGet:
		f, err := os.Open(p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, f)
	case http.MethodPut:
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		n, err := io.Copy(f, r.Body)
		f.Close()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"wrote": n, "path": p})
	case http.MethodDelete:
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"removed": path.Clean(p)})
	default:
		http.Error(w, "GET/PUT/DELETE only", http.StatusMethodNotAllowed)
	}
}

// POST /shutdown - power the guest off. Replies first, then halts, so the caller sees 200.
func (a *agent) shutdown(w http.ResponseWriter, r *http.Request) {
	if !a.authOK(w, r) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "shutting_down": true})
	go func() {
		time.Sleep(300 * time.Millisecond)
		// Try, in order, whatever this OS has. All are root operations, which is why this agent is root.
		for _, c := range [][]string{
			{"shutdown", "-p", "now"}, {"poweroff"}, {"halt", "-p"}, {"systemctl", "poweroff"},
		} {
			if _, err := exec.LookPath(c[0]); err == nil {
				_ = exec.Command(c[0], c[1:]...).Run()
			}
		}
	}()
}

// --- helpers ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// capped is an io.Writer that keeps at most `limit` bytes and silently drops the rest, so a chatty
// command cannot OOM the appliance. It never returns a short write, so the child is never killed by
// SIGPIPE for a full buffer - the bytes are read and discarded past the limit.
type capped struct {
	buf       strings.Builder
	limit     int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	room := c.limit - c.buf.Len()
	if room <= 0 {
		c.truncated = true
		return n, nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return n, nil
	}
	c.buf.Write(p)
	return n, nil
}

func (c *capped) String() string {
	if c.truncated {
		return c.buf.String() + "\n(easyeditfs-agent: output truncated at limit)"
	}
	return c.buf.String()
}
