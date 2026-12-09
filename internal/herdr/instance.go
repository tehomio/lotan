package herdr

// Measurement record (herdr 0.9.5, taken in an isolated probe session; the
// live session was never addressed): `herdr status server --json` prints a
// TOP-LEVEL object (not under "result") with "running" (bool) and "socket"
// (absolute path) among other fields. It works with the server down
// (running:false) and honours --session and HERDR_SOCKET_PATH exactly as the
// other verbs do. The socket gets a new inode and ctime on every server start
// (stop/start and kill -9/start) and keeps them across reload-config and
// workspace operations. Nothing in status, api snapshot, or the list verbs
// carries a pid, start time or instance token; a pane's terminal_id changes per
// restart but is per pane. The socket's identity is therefore the measured
// proxy for the server instance. status also reports "version" (null with the
// server down). Proof does not gate on it: the identity proxy assumes herdr
// recreates the socket on every start, which a supervisor holding the socket
// across restarts would break whatever the version
// (docs/scheduler-multiplexer-herdr.md).

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

// ServerInstance is the herdr server socket's identity
// "<dev>:<ino>:<ctime-sec>.<ctime-nsec 9 digits>", read with unix.Stat.
// With reuse true and a cached path it stats that path without asking
// herdr; the cache is cleared on entry to every call, so a path serves
// one reusing call at most and a failed stat leaves nothing cached.
// Otherwise it resolves the path with `herdr status server --json` and
// refuses (ErrHerdr) unless that verb succeeds, prints a JSON object
// with "running" true and an absolute "socket", and the stat succeeds;
// only then is the path cached. A reuse-false call therefore always runs
// the status verb. The reusing call does not check that the server is
// running, so a killed server's stale socket still carries the OLD
// identity there; that is safe only as the first call of a bracket whose
// second call passes reuse false — see multiplexer.Client.ServerInstance.
// The cache is one slot shared by every caller of this CLI: concurrent
// calls stay memory-safe (instanceMu) but may reuse each other's path,
// so reusing a path, which usually saves a bracket one status, assumes
// calls are not concurrent, as the scheduler's are today.
// It never returns ("", nil).
func (c *CLI) ServerInstance(reuse bool) (string, error) {
	c.instanceMu.Lock()
	socket := c.socket
	c.socket = ""
	c.instanceMu.Unlock()
	if reuse && socket != "" {
		return socketInstance(socket)
	}
	socket, err := c.resolveSocket()
	if err != nil {
		return "", err
	}
	id, err := socketInstance(socket)
	if err != nil {
		return "", err
	}
	c.instanceMu.Lock()
	c.socket = socket
	c.instanceMu.Unlock()
	return id, nil
}

// resolveSocket asks herdr for the server socket path and refuses (ErrHerdr)
// unless the verb succeeds, reports "running" true and an absolute "socket".
func (c *CLI) resolveSocket() (string, error) {
	stdout, _, err := c.run([]string{"status", "server", "--json"})
	if err != nil {
		return "", err
	}
	var reply struct {
		Running *bool   `json:"running"`
		Socket  *string `json:"socket"`
	}
	if err := json.Unmarshal([]byte(stdout), &reply); err != nil {
		return "", errs.Herdrf("herdr status server: unreadable output: %v", err)
	}
	if reply.Running == nil || !*reply.Running {
		return "", errs.Herdrf("herdr status server: the server is not running")
	}
	if reply.Socket == nil || *reply.Socket == "" {
		return "", errs.Herdrf("herdr status server reported no socket")
	}
	socket := *reply.Socket
	if !filepath.IsAbs(socket) {
		return "", errs.Herdrf("herdr status server reported a socket path that is not absolute: %s", term.Head(term.ScrubName(socket), errorCap))
	}
	return socket, nil
}

// socketInstance is the (dev, inode, ctime) identity of path. It does not
// check that path is a socket.
func socketInstance(path string) (string, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return "", errs.Wrap(errs.KindHerdr, err, "stat herdr socket %s", term.Head(term.ScrubName(path), errorCap))
	}
	return fmt.Sprintf("%d:%d:%d.%09d", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec), nil
}
