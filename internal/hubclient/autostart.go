package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// ServerBinary is the hub executable AutoStart launches.
const ServerBinary = "lotan-server"

// LegacyServerBinary is the pre-rename hub executable AutoStart falls back to
// when no ServerBinary is installed.
const LegacyServerBinary = "shachar-server"

const (
	autoStartEvery = 30 * time.Second
	startupWait    = 10 * time.Second
)

// Starter launches a local hub. It is a seam so tests can count launches.
type Starter struct {
	// Address is the configured hub address.
	Address string
	// Home is the user's home; the lock and log live in its private root
	// (<Home>/.lotan, or the legacy <Home>/.shachar; fspath.PrivateRootUnder).
	// "" is the user's own home (fspath.ActivePrivateRoot).
	Home string
	// TokenFile is the [server] token_file; anything other than ""
	// or config.DefaultServerTokenFile is passed as --token-file.
	TokenFile string
	// Warn receives one-line warnings; nil discards them.
	Warn func(string)
	// Executable is the running shachar binary; "" resolves os.Executable.
	Executable string
	// LookPath finds a binary on PATH; nil is exec.LookPath.
	LookPath func(string) (string, error)
	// Start starts cmd; nil is (*exec.Cmd).Start.
	Start func(cmd *exec.Cmd) error

	mu         sync.Mutex
	last       time.Time
	warnedMiss bool
}

// AutoStart is the Options.OnUnreachable callback for address: when address is
// loopback and nothing answers there, it launches `lotan-server serve
// --listen <address> [--token-file <TokenFile>]` (or the legacy shachar-server
// when no lotan-server is installed) detached (its own session, stdin
// /dev/null, output appended to hub-server.log in the private root, ~/.lotan or
// the legacy ~/.shachar). An flock on hub-server.lock there keeps concurrent loops to one launch, held until
// the child answers, exits or 10 s pass; launches are rate-limited to one per
// 30 s per process. A non-loopback address never starts anything.
func (s *Starter) AutoStart(ctx context.Context) {
	if !config.IsLoopbackAddress(s.Address) {
		return
	}
	s.mu.Lock()
	if !s.last.IsZero() && time.Since(s.last) < autoStartEvery {
		s.mu.Unlock()
		return
	}
	s.last = time.Now()
	s.mu.Unlock()
	if answers(s.Address) {
		return
	}
	dir, err := s.privateRoot()
	if err != nil {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	lock, err := os.OpenFile(filepath.Join(dir, "hub-server.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil { //nolint:gosec // an fd fits an int
		return // another loop is starting it
	}
	if answers(s.Address) {
		return
	}
	bin, ok := s.find()
	if !ok {
		return
	}
	logf, err := os.OpenFile(filepath.Join(dir, "hub-server.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = logf.Close() }()
	args := []string{"serve", "--listen", s.Address}
	if s.TokenFile != "" && s.TokenFile != config.DefaultServerTokenFile() {
		args = append(args, "--token-file", s.TokenFile)
	}
	cmd := exec.Command(bin, args...) //nolint:gosec // the hub binary beside this one or on PATH
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	start := s.Start
	if start == nil {
		start = (*exec.Cmd).Start
	}
	if err := start(cmd); err != nil {
		s.warn(fmt.Sprintf("could not start %s: %v", bin, err))
		return
	}
	exited := make(chan struct{})
	if cmd.Process != nil {
		go func() { _ = cmd.Wait(); close(exited) }()
	}
	s.warn(fmt.Sprintf("started %s on %s (log: %s)", bin, s.Address, logf.Name()))
	deadline := time.Now().Add(startupWait)
	for time.Now().Before(deadline) && ctx.Err() == nil && !answers(s.Address) {
		select {
		case <-exited:
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *Starter) warn(msg string) {
	if s.Warn != nil {
		s.Warn(msg)
	}
}

// privateRoot is the directory holding the lock and log: the private root
// under Home, or the user's own when Home is "".
func (s *Starter) privateRoot() (string, error) {
	if s.Home == "" {
		dir, _, err := fspath.ActivePrivateRoot()
		return dir, err
	}
	dir, _ := fspath.PrivateRootUnder(s.Home)
	return dir, nil
}

// find resolves the hub binary: lotan-server, then the legacy shachar-server,
// beside the running executable (symlinks resolved), then the same two on
// PATH. A binary beside this one is preferred over PATH because it came from
// the same release. A miss warns once.
func (s *Starter) find() (string, bool) {
	names := []string{ServerBinary, LegacyServerBinary}
	exe := s.Executable
	if exe == "" {
		exe, _ = os.Executable()
	}
	var dir string
	if exe != "" {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		dir = filepath.Dir(exe)
		for _, name := range names {
			beside := filepath.Join(dir, name)
			if fi, err := os.Stat(beside); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
				return beside, true
			}
		}
	}
	look := s.LookPath
	if look == nil {
		look = exec.LookPath
	}
	for _, name := range names {
		if p, err := look(name); err == nil {
			return p, true
		}
	}
	s.mu.Lock()
	warned := s.warnedMiss
	s.warnedMiss = true
	s.mu.Unlock()
	if !warned {
		s.warn(fmt.Sprintf("no %s or %s in %s or on PATH; start the hub yourself or run `%s update`",
			ServerBinary, LegacyServerBinary, dir, config.Program))
	}
	return "", false
}

// answers reports whether something accepts TCP connections at address.
func answers(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// MachineID is an app-scoped id of this machine: the hex of the first 16
// bytes of sha256("shachar-hub\x00" + the host's machine id), so the raw
// machine id is never sent. The "shachar-hub" salt is kept through the rename
// so an upgraded loop keeps its client row on a running hub. Without a readable machine id the host name
// stands in.
func MachineID() string {
	raw := ""
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
			raw = strings.TrimSpace(string(b))
			break
		}
	}
	if raw == "" {
		raw, _ = os.Hostname()
	}
	sum := sha256.Sum256([]byte("shachar-hub\x00" + raw))
	return hex.EncodeToString(sum[:16])
}
