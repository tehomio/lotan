//go:build integration

package itest_test

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// socketShims are the short-lived request/response shims accelerated through
// the in-process Unix-socket server instead of re-execing the race-instrumented
// test binary on every call. Interactive harness shims (pi, agy) and special
// sandbox/env shims stay on bins.Self so process-group signals and child
// environments are unchanged.
var socketShims = map[string]bool{
	"bd":        true,
	"gh":        true,
	"hc":        true,
	condBdTool:  true,
	condGhTool:  true,
	trustBdTool: true,
	trustGhTool: true,
}

type shimRequest struct {
	Tool       string   `json:"tool"`
	Dir        string   `json:"dir"`
	Cwd        string   `json:"cwd"`
	Args       []string `json:"args"`
	BeadsActor string   `json:"beads_actor,omitempty"`
}

// shimServer accepts connections from shimclient over a Unix domain socket and
// executes the requested shim handler in-process using the caller's passed
// stdin/stdout/stderr file descriptors.
type shimServer struct {
	dir  string
	sock string
	ln   *net.UnixListener
	wg   sync.WaitGroup
}

func startShimServer() (*shimServer, error) {
	// Short temp dir because Unix socket paths are length-limited (104/108 bytes).
	dir, err := os.MkdirTemp("", "lit-sh-")
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "s.sock")
	addr, err := net.ResolveUnixAddr("unix", sock)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s := &shimServer{dir: dir, sock: sock, ln: ln}
	s.wg.Add(1)
	go s.serve()
	return s, nil
}

func (s *shimServer) close() {
	_ = s.ln.Close()
	s.wg.Wait()
	_ = os.RemoveAll(s.dir)
}

func (s *shimServer) serve() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(conn)
		}()
	}
}

func (s *shimServer) handle(conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()

	var hdr [4]byte
	oob := make([]byte, syscall.CmsgSpace(3*4))
	n, oobn, _, _, err := conn.ReadMsgUnix(hdr[:], oob)
	if err != nil {
		return
	}
	if n < len(hdr) {
		if _, err := io.ReadFull(conn, hdr[n:]); err != nil {
			return
		}
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return
	}
	var fds []int
	for _, m := range msgs {
		if got, err := syscall.ParseUnixRights(&m); err == nil {
			fds = append(fds, got...)
		}
	}
	if len(fds) != 3 {
		for _, fd := range fds {
			_ = syscall.Close(fd)
		}
		return
	}
	stdin := os.NewFile(uintptr(fds[0]), "shim-stdin")
	stdout := os.NewFile(uintptr(fds[1]), "shim-stdout")
	stderr := os.NewFile(uintptr(fds[2]), "shim-stderr")
	closeFDs := func() {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
	}

	size := binary.BigEndian.Uint32(hdr[:])
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		closeFDs()
		return
	}
	var req shimRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		_, _ = fmt.Fprintf(stderr, "itest shim server: decode request: %v\n", err)
		closeFDs()
		_, _ = conn.Write([]byte{1})
		return
	}

	code := runShimRequest(req, stdin, stdout, stderr)
	closeFDs()
	_, _ = conn.Write([]byte{byte(code)})
}

func runShimRequest(req shimRequest, stdin io.Reader, stdout, stderr io.Writer) int {
	h, ok := shimHandlers[req.Tool]
	if !ok || req.Dir == "" {
		_, _ = fmt.Fprintf(stderr, "itest shim %q: unknown tool or empty state dir\n", req.Tool)
		return 127
	}
	return h(&shimIO{
		tool:   req.Tool,
		dir:    req.Dir,
		args:   req.Args,
		cwd:    req.Cwd,
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
		env: func(k string) string {
			if k == "BEADS_ACTOR" {
				return req.BeadsActor
			}
			return ""
		},
	})
}

// shimClientSource is compiled once (without -race) by TestMain into a tiny
// binary that forwards short-lived shim invocations over the Unix socket to
// the in-process shimServer, avoiding a ~54MB -race test-binary exec per call.
const shimClientSource = `package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"syscall"
)

type request struct {
	Tool       string   ` + "`json:\"tool\"`" + `
	Dir        string   ` + "`json:\"dir\"`" + `
	Cwd        string   ` + "`json:\"cwd\"`" + `
	Args       []string ` + "`json:\"args\"`" + `
	BeadsActor string   ` + "`json:\"beads_actor,omitempty\"`" + `
}

func main() {
	if len(os.Args) < 4 {
		os.Exit(127)
	}
	sock, tool, dir := os.Args[1], os.Args[2], os.Args[3]
	cwd, _ := os.Getwd()
	payload, err := json.Marshal(request{
		Tool:       tool,
		Dir:        dir,
		Cwd:        cwd,
		Args:       os.Args[4:],
		BeadsActor: os.Getenv("BEADS_ACTOR"),
	})
	if err != nil {
		os.Exit(127)
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		_, _ = os.Stderr.WriteString("itest shimclient dial: " + err.Error() + "\n")
		os.Exit(127)
	}
	defer conn.Close()
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	rights := syscall.UnixRights(0, 1, 2)
	if _, _, err := conn.WriteMsgUnix(hdr[:], rights, nil); err != nil {
		_, _ = os.Stderr.WriteString("itest shimclient send fds: " + err.Error() + "\n")
		os.Exit(127)
	}
	if _, err := conn.Write(payload); err != nil {
		_, _ = os.Stderr.WriteString("itest shimclient send payload: " + err.Error() + "\n")
		os.Exit(127)
	}
	var code [1]byte
	if _, err := io.ReadFull(conn, code[:]); err != nil {
		_, _ = os.Stderr.WriteString("itest shimclient read exit: " + err.Error() + "\n")
		os.Exit(127)
	}
	os.Exit(int(code[0]))
}
`
