package herdr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// FreshStateFilename is the state file inside the scheduler state dir. It
// holds {"version":2,"roots":[...]}: the tab root panes created by
// NewTab/NewGroup that no NewPane has claimed yet. Version 2 added
// created_at; a version-1 file reads as empty, so its records are never
// claimed.
const FreshStateFilename = "herdr-fresh.json"

// FreshLockFilename is the flock file serializing access to
// FreshStateFilename through freshStore.
const FreshLockFilename = "herdr-fresh.lock"

const (
	freshStateVersion = 2
	maxFreshRoots     = 256     // records kept; the oldest are dropped first
	freshFileMax      = 1 << 20 // bytes read at most
)

// freshLockWait bounds how long lock waits for the flock, and
// freshLockPoll is the interval between non-blocking attempts. A holder
// keeps the lock for one load/save plus at most one herdr verb, so the wait
// is generous; past it the caller fails instead of hanging the tick. They
// are vars so tests can shorten them.
var (
	freshLockWait = 10 * time.Second
	freshLockPoll = 10 * time.Millisecond
)

// FreshRootMaxAge is how long a persisted fresh-root record stays claimable.
// herdr 0.9.5 reports no server instance token (no pid, start time or
// instance id). Adoption proof uses the socket's identity as a stand-in
// (ServerInstance, instance.go), but a fresh-root record is not bound to it,
// so after a herdr restart that reuses ids a leftover record could match an
// unrelated label-less pane. Nor can shachar tell an idle root shell from one
// a person has started using. A record exists only to bridge a scheduler
// restart between NewTab/NewGroup and the NewPane that claims the root, so it
// is given a lifetime instead: older records are dropped on read, and the
// pane they named is left alone (never claimed, never closed).
const FreshRootMaxAge = 30 * time.Minute

// freshClockSkew is how far in the future a record's created_at may lie and
// still be read, so a small wall-clock step back does not drop a record just
// written. A record further ahead is dropped like an expired one.
const freshClockSkew = time.Minute

// freshRoot records one unclaimed root pane of a herdr tab.
type freshRoot struct {
	// Server is the herdr server identity, e.g. "session:main" or
	// "socket:/run/herdr.sock".
	Server      string `json:"server"`
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	PaneID      string `json:"pane_id"`
	// CreatedAt is the Unix time, in seconds, the record was written. A
	// record is claimable only while it is younger than FreshRootMaxAge.
	CreatedAt int64 `json:"created_at"`
}

// freshFile is the on-disk document.
type freshFile struct {
	Version int         `json:"version"`
	Roots   []freshRoot `json:"roots"`
}

// freshStore persists freshRoot records under dir. It does pure file IO and
// makes no herdr calls.
type freshStore struct {
	dir string
	// now is the clock records are stamped and aged by; time.Now outside
	// tests.
	now func() time.Time
}

// newFreshStore returns nil when dir is empty (persistence disabled), else a
// store rooted at dir. It does no IO.
func newFreshStore(dir string) *freshStore {
	if dir == "" {
		return nil
	}
	return &freshStore{dir: dir, now: time.Now}
}

// stamp returns r with CreatedAt set to the store's current time.
func (s *freshStore) stamp(r freshRoot) freshRoot {
	r.CreatedAt = s.now().Unix()
	return r
}

func (s *freshStore) statePath() string { return filepath.Join(s.dir, FreshStateFilename) }
func (s *freshStore) lockPath() string  { return filepath.Join(s.dir, FreshLockFilename) }

// lock takes the exclusive flock, creating the dir and lock file as needed.
// It polls with LOCK_NB rather than blocking, so a lock held past
// freshLockWait (by a wedged or foreign same-user process) is an error, not
// a hung tick. The returned release is idempotent.
func (s *freshStore) lock() (release func(), err error) {
	path := s.lockPath()
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, fmt.Errorf("herdr fresh state lock %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("herdr fresh state lock %s: %w", path, err)
	}
	if err := flockWithin(f, freshLockWait, freshLockPoll); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("herdr fresh state lock %s: %w", path, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

// flockWithin takes an exclusive flock on f, retrying a contended LOCK_NB
// every poll until wait has elapsed.
func flockWithin(f *os.File, wait, poll time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("lock still held after %s", wait)
		}
		time.Sleep(poll)
	}
}

// load reads the state file; the caller holds the lock. A missing, oversize,
// unparsable or wrong-version file reads as empty. Records with an empty
// field, and records outside their lifetime (see liveRoots), are dropped. A
// non-regular file or symlink is an error. The open is O_NONBLOCK so a FIFO
// (or other special file) at the path cannot block it; the regular-file
// check then refuses it.
func (s *freshStore) load() (_ []freshRoot, err error) {
	path := s.statePath()
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("herdr fresh state %s: not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, freshFileMax+1))
	if err != nil {
		return nil, fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	if len(data) > freshFileMax {
		return nil, nil
	}
	var doc freshFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil
	}
	if doc.Version != freshStateVersion {
		return nil, nil
	}
	return liveRoots(completeRoots(doc.Roots), s.now()), nil
}

// liveRoots keeps, in order, the records created less than FreshRootMaxAge
// before now and at most freshClockSkew after it. A record with no created_at
// (zero) is far outside that window and is dropped.
func liveRoots(roots []freshRoot, now time.Time) []freshRoot {
	var out []freshRoot
	for _, r := range roots {
		age := now.Sub(time.Unix(r.CreatedAt, 0))
		if age < -freshClockSkew || age >= FreshRootMaxAge {
			continue
		}
		out = append(out, r)
	}
	return out
}

// completeRoots keeps the records with all four fields set, in order.
func completeRoots(roots []freshRoot) []freshRoot {
	var out []freshRoot
	for _, r := range roots {
		if r.Server == "" || r.WorkspaceID == "" || r.TabID == "" || r.PaneID == "" {
			continue
		}
		out = append(out, r)
	}
	return out
}

// save atomically replaces the state file (temp file + rename, mode 0o600);
// the caller holds the lock.
func (s *freshStore) save(roots []freshRoot) (err error) {
	path := s.statePath()
	if roots == nil {
		roots = []freshRoot{}
	}
	body, err := json.Marshal(freshFile{Version: freshStateVersion, Roots: roots})
	if err != nil {
		return fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	tmp, err := os.CreateTemp(s.dir, "."+FreshStateFilename+".tmp-*")
	if err != nil {
		return fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(name)
		}
	}()
	if _, err = tmp.Write(body); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		return fmt.Errorf("herdr fresh state %s: %w", path, err)
	}
	return nil
}

// read returns the stored records under the lock.
func (s *freshStore) read() ([]freshRoot, error) {
	release, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer release()
	return s.load()
}

// update runs fn over the stored records under the exclusive lock and saves
// the result when fn reports write=true. An fn error is returned unwrapped
// and nothing is saved. fn runs while the flock is held: it may run herdr
// verbs, but it must not call anything that takes this store's lock again (a
// second flock in the same process waits out freshLockWait, then fails).
func (s *freshStore) update(fn func(roots []freshRoot) (next []freshRoot, write bool, err error)) error {
	release, err := s.lock()
	if err != nil {
		return err
	}
	defer release()
	roots, err := s.load()
	if err != nil {
		return err
	}
	next, write, err := fn(roots)
	if err != nil {
		return err
	}
	if !write {
		return nil
	}
	return s.save(next)
}

// upsertFreshRoot returns a new slice without any record for r's server and
// tab, with r appended. Beyond maxFreshRoots the oldest (front) are dropped.
func upsertFreshRoot(roots []freshRoot, r freshRoot) []freshRoot {
	out := make([]freshRoot, 0, len(roots)+1)
	for _, x := range roots {
		if x.Server == r.Server && x.TabID == r.TabID {
			continue
		}
		out = append(out, x)
	}
	out = append(out, r)
	if len(out) > maxFreshRoots {
		out = out[len(out)-maxFreshRoots:]
	}
	return out
}

// removeFreshRoot returns a new slice without the records for server and tab.
func removeFreshRoot(roots []freshRoot, server string, tab multiplexer.TabID) []freshRoot {
	out := make([]freshRoot, 0, len(roots))
	for _, x := range roots {
		if x.Server == server && x.TabID == string(tab) {
			continue
		}
		out = append(out, x)
	}
	return out
}

// removeFreshRootPane returns a new slice without the records for server and pane.
func removeFreshRootPane(roots []freshRoot, server, pane string) []freshRoot {
	out := make([]freshRoot, 0, len(roots))
	for _, x := range roots {
		if x.Server == server && x.PaneID == pane {
			continue
		}
		out = append(out, x)
	}
	return out
}

// findFreshRoot returns the last record matching server and tab.
func findFreshRoot(roots []freshRoot, server string, tab multiplexer.TabID) (freshRoot, bool) {
	for i := len(roots) - 1; i >= 0; i-- {
		if roots[i].Server == server && roots[i].TabID == string(tab) {
			return roots[i], true
		}
	}
	return freshRoot{}, false
}
