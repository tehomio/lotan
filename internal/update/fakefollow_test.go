package update

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDrain is a loop's work gate: busy is work in flight.
type fakeDrain struct {
	reason string
	busy   bool
}

func (d *fakeDrain) SetDraining(reason string) { d.reason = reason }
func (d *fakeDrain) Drained() bool             { return !d.busy }

// fakeHost is one host's shared follow state: every Follower built from it
// uses the same private root and sees every pid as alive. apply and rollback
// record the updater's calls; snaps is the host's snapshots.
type fakeHost struct {
	t        *testing.T
	dir      string
	now      time.Time
	snaps    []SnapshotManifest
	applied  []Request
	rolled   []RollbackRequest
	rbFailed bool
	// applyErr fails every install.
	applyErr error
	// onRollback runs when the updater rolls back, before it returns.
	onRollback func()
	notes      []string
}

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	// Host settings live under the private root, which must sit in HOME.
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	return &fakeHost{t: t, dir: filepath.Join(home, ".lotan"), now: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
}

// repoHome is a private repository home directory under the host's root.
func (h *fakeHost) repoHome(key string) string {
	h.t.Helper()
	dir := filepath.Join(h.dir, "repos", key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	return dir
}

// follower builds a Follower for the process pid running version.
func (h *fakeHost) follower(pid int, role FollowRole, version, repo, repoHome string, drain DrainGate) *Follower {
	f := NewFollower(FollowOptions{
		Dir: h.dir, Role: role, Repo: repo, RepoHomeDir: repoHome,
		Request: Request{Current: version}, Drain: drain,
		Notify: func(m string) { h.notes = append(h.notes, m) },
	})
	f.pid = pid
	f.alive = func(int) bool { return true }
	f.now = func() time.Time { return h.now }
	f.snapshots = func() ([]SnapshotManifest, error) { return h.snaps, nil }
	f.apply = func(r Request) (Result, error) {
		h.applied = append(h.applied, r)
		if h.applyErr != nil {
			return Result{From: r.Current}, h.applyErr
		}
		return Result{From: r.Current, To: r.Version, Swapped: true}, nil
	}
	f.rollback = func(_ context.Context, r RollbackRequest) (RollbackResult, error) {
		h.rolled = append(h.rolled, r)
		if h.onRollback != nil {
			h.onRollback()
		}
		if h.rbFailed {
			// Rollback persists a failed_rollback hold, as the real one does.
			if err := WriteHold(RollbackHold{BlockedVersion: r.BlockedVersion, SnapshotID: r.SnapshotID, FailedRollback: true}); err != nil {
				h.t.Fatal(err)
			}
			return RollbackResult{FailedRollback: true}, os.ErrInvalid
		}
		return RollbackResult{SnapshotID: r.SnapshotID, RestoredVersion: "1.2.0", RolledBack: true}, nil
	}
	return f
}

func (h *fakeHost) state() FollowState {
	h.t.Helper()
	st, err := (&Follower{o: FollowOptions{Dir: h.dir}}).readState()
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func (h *fakeHost) noted(sub string) bool {
	for _, n := range h.notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

// lifecycle is the repository home's lifecycle.toml ("" when absent).
func lifecycle(t *testing.T, repoHome string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoHome, "lifecycle.toml"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
