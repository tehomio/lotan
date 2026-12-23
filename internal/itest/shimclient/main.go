// Command shimclient forwards a short-lived integration-test shim invocation
// over a Unix domain socket to the in-process shimServer in internal/itest,
// passing stdin/stdout/stderr via SCM_RIGHTS so the test binary does not need
// to be re-exec'd with -race on every shim call.
package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
)

type request struct {
	Tool       string   `json:"tool"`
	Dir        string   `json:"dir"`
	Cwd        string   `json:"cwd"`
	Args       []string `json:"args"`
	BeadsActor string   `json:"beads_actor,omitempty"`
}

func main() {
	// Keep this tiny short-lived forwarder single-threaded to avoid OS thread
	// oversubscription when many shims run concurrently under low CPU budgets.
	runtime.GOMAXPROCS(1)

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
	defer func() { _ = conn.Close() }()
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
