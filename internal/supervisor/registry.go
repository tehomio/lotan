// Package supervisor is the same-host supervisor registry and the
// cross-conductor skill brief: which supervisor sessions run on this host,
// and delivering one soft-refresh notice per (supervisor, skill digest) into
// their panes however many repo conductors notice the change.
//
// # Files
//
// Everything lives in the private supervisor directory (config.SupervisorDir,
// 0700) as 0600 files replaced atomically (temp file and rename), so a crash
// never leaves a truncated file and a reader never sees a partial one:
//
//   - registry.json: the live local supervisors, written under an flock on
//     registry.lock. Entries older than StaleAfter are ignored when read and
//     dropped when written.
//   - skill-briefs.json: the digest each supervisor was last briefed with,
//     under an flock on skill-briefs.lock.
//
// Paths go through the fspath private helpers: a symlinked, foreign-owned or
// over-permissive component fails closed and nothing is modified. A registry
// or brief file that merely fails to parse is treated as empty and rewritten
// by the next write: the registry is rebuilt by heartbeats and a lost brief
// record costs at most one repeated notice.
//
// # Imports
//
// The package imports internal/hubserver and the multiplexer types; nothing
// those import may import it (internal/conductor in particular reaches it
// only through a callback wired in internal/cli).
package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

const (
	// StaleAfter is how long after its last heartbeat a registry entry stops
	// counting as live: twice the supervisor's 10-minute heartbeat cadence.
	StaleAfter = 20 * time.Minute

	// LocalMachine is the terminal_machine of a terminal on this host's own
	// multiplexer.
	LocalMachine = "local"

	registrySchemaVersion = 1
	registryFileName      = "registry.json"
	registryLockName      = "registry.lock"

	// maxStateBytes bounds how much of a state file is read.
	maxStateBytes = 1 << 20
)

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// errCorrupt marks a state file that is private and readable but not valid.
var errCorrupt = errors.New("supervisor: corrupt state file")

// lockTimeout bounds how long a writer waits for a host lock. A variable so
// a test can shorten it.
var lockTimeout = 30 * time.Second

// Entry is one live supervisor session on this host.
type Entry struct {
	// SupervisorID is the stable supervisor id (the heartbeat's id).
	SupervisorID string `json:"supervisor_id"`
	// Host is the machine's host name.
	Host string `json:"host"`
	// TerminalID is the supervisor's terminal (pane) id in its multiplexer.
	TerminalID string `json:"terminal_id"`
	// TerminalMachine is the machine hosting the terminal; LocalMachine for
	// one on this host.
	TerminalMachine string `json:"terminal_machine"`
	// MuxBackend names the multiplexer backend the terminal lives in
	// (multiplexer.Backend); "" when unknown.
	MuxBackend string `json:"mux_backend"`
	// Session is the multiplexer session name, "" when it has none.
	Session string `json:"session"`
	// LastSeen is the last heartbeat that refreshed the entry.
	LastSeen time.Time `json:"last_seen"`
}

type registryFile struct {
	SchemaVersion int              `json:"schema_version"`
	Supervisors   map[string]Entry `json:"supervisors"`
}

// UpsertRegistry records e in the local registry under home, stamping
// LastSeen with now when it is zero and TerminalMachine with LocalMachine
// when empty, and drops every entry StaleAfter old as of now.
func UpsertRegistry(home string, e Entry, now time.Time) error {
	if e.SupervisorID == "" {
		return errors.New("supervisor: registry entry has no supervisor id")
	}
	if e.LastSeen.IsZero() {
		e.LastSeen = now.UTC()
	}
	if e.TerminalMachine == "" {
		e.TerminalMachine = LocalMachine
	}
	return updateRegistry(home, true, now, func(f *registryFile) { f.Supervisors[e.SupervisorID] = e })
}

// RemoveRegistry deletes the supervisor id from the local registry under
// home, and drops stale entries. A registry that does not exist is success.
func RemoveRegistry(home, id string, now time.Time) error {
	return updateRegistry(home, false, now, func(f *registryFile) { delete(f.Supervisors, id) })
}

// LoadLiveLocal returns the registry entries under home no older than
// StaleAfter as of now, sorted by supervisor id. A missing registry is empty;
// an unsafe path or an unreadable or unparseable file is an error.
func LoadLiveLocal(home string, now time.Time) ([]Entry, error) {
	f, err := readRegistry(home)
	if err != nil {
		return nil, err
	}
	return liveEntries(f, now), nil
}

func liveEntries(f registryFile, now time.Time) []Entry {
	out := make([]Entry, 0, len(f.Supervisors))
	for id, e := range f.Supervisors {
		if e.SupervisorID == "" {
			e.SupervisorID = id
		}
		if live(e.LastSeen, now) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SupervisorID < out[j].SupervisorID })
	return out
}

// live is whether a heartbeat at seen still counts as of now. A heartbeat
// from the future (clock step) counts.
func live(seen, now time.Time) bool {
	return !seen.IsZero() && now.Sub(seen) <= StaleAfter
}

func readRegistry(home string) (registryFile, error) {
	var f registryFile
	raw, err := readPrivate(config.SupervisorRegistryPath(home))
	if err != nil {
		if isNotExist(err) {
			return emptyRegistry(), nil
		}
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.SchemaVersion != registrySchemaVersion {
		return f, fmt.Errorf("%w: %s is not a schema-%d registry", errCorrupt, config.SupervisorRegistryPath(home), registrySchemaVersion)
	}
	if f.Supervisors == nil {
		f.Supervisors = map[string]Entry{}
	}
	return f, nil
}

func emptyRegistry() registryFile {
	return registryFile{SchemaVersion: registrySchemaVersion, Supervisors: map[string]Entry{}}
}

// updateRegistry applies change to the registry under the host lock and
// writes it back without stale entries. With create false a missing
// supervisor directory is left uncreated and nothing is written.
func updateRegistry(home string, create bool, now time.Time, change func(*registryFile)) error {
	lock, err := openLocked(config.SupervisorDir(home), registryLockName, create)
	if err != nil {
		if !create && isNotExist(err) {
			return nil
		}
		return err
	}
	defer lock.release()

	f, err := readRegistry(home)
	switch {
	case errors.Is(err, errCorrupt):
		f = emptyRegistry() // unparseable: rebuilt by heartbeats
	case err != nil:
		return err
	}
	change(&f)
	for id, e := range f.Supervisors {
		if !live(e.LastSeen, now) {
			delete(f.Supervisors, id)
		}
	}
	return writePrivate(lock.dir, registryFileName, f)
}

// hostLock is a held flock on a lock file inside the private supervisor
// directory, with that directory open for descriptor-relative writes.
type hostLock struct {
	dir  *os.File
	lock *os.File
}

func (l *hostLock) release() {
	_ = unix.Flock(int(l.lock.Fd()), unix.LOCK_UN)
	_ = l.lock.Close()
	_ = l.dir.Close()
}

// openLocked opens the private directory dirPath (creating it when create)
// and takes an exclusive flock on lockName inside it, waiting up to
// lockTimeout.
func openLocked(dirPath, lockName string, create bool) (*hostLock, error) {
	dir, err := fspath.OpenPrivateDir(dirPath, create)
	if err != nil {
		return nil, err
	}
	lock, err := fspath.CreatePrivateRegular(filepath.Join(dirPath, lockName))
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	deadline := time.Now().Add(lockTimeout)
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &hostLock{dir: dir, lock: lock}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = lock.Close()
			_ = dir.Close()
			return nil, fmt.Errorf("supervisor: lock %s: %w", lockName, err)
		}
		if time.Now().After(deadline) {
			_ = lock.Close()
			_ = dir.Close()
			return nil, fmt.Errorf("supervisor: lock %s: timed out after %s", lockName, lockTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readPrivate reads the private regular file at path; a missing file wraps
// fs.ErrNotExist.
func readPrivate(path string) ([]byte, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes))
	if err != nil {
		return nil, fmt.Errorf("supervisor: read %s: %w", path, err)
	}
	return raw, nil
}

// writePrivate atomically replaces name in dir with v as indented JSON, 0600.
func writePrivate(dir *os.File, name string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("supervisor: encode %s: %w", name, err)
	}
	raw = append(raw, '\n')
	o := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), name, raw, o); err != nil {
		return fmt.Errorf("supervisor: write %s: %w", name, err)
	}
	return nil
}
