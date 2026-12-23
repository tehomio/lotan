package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/repos"
)

// The reconcile record: per install scope, which release last reconciled it.
//
// It lives OUTSIDE every scope, in the user's XDG state directory
// ($XDG_STATE_HOME/lotan/reconciled, else ~/.local/state/lotan/reconciled; see
// RecordDir),
// one "<scope>-<hash of the resolved root>.json" file per scope plus a
// ".lock" beside it. Outside the repo-local scope it can never dirty a
// checkout; ~/.local/state is not a payload root, so user-scope `verify` never
// sees it; and it is not in the payload. Only a release build records, and
// every read, compare, reconcile and write happens under an exclusive flock
// on the scope's lock file, so two writers serialise and neither sees a torn
// record. The lock is taken with a bound (RecordLockWait, see record_lock.go):
// a lock still held after it fails the reconcile with a *RecordLockBusyError
// naming the lock path and, when /proc/locks shows it, the holder; init and
// update then exit 2 and the loop's start reconcile reports the failure and
// leaves the scope for its next start. The loop's start reconcile
// (reconcileIfBehind) never downgrades: it skips a scope whose record is as
// new as its own release. An explicit CLI reconcile (ReconcileRecorded) always
// writes its own payload and records its own version, even over a newer
// record; a newer loop's next start brings the scope back up. Every init that
// writes nothing records only an absent or older record, never over an equal
// or newer one (recordIfBehind): its no-op (every asset already matches)
// through RecordMatching, and a refusal-only install (InstallRecorded with
// nothing written) the same way. An init that wrote something records its own
// version, as the CLI reconcile does.
//
// Each recorded reconcile takes exactly one lock, its own scope's, and reads
// and writes only that scope's record. A record file in the directory named
// for any other scope (such as a "harness-" record an earlier release wrote) is
// never opened, locked, written or removed.
//
// One user scope owns each harness directory. The user scope's lock is keyed
// by its resolved root (the home directory), but its harness entries land in
// the harness directories (PI_CODING_AGENT_DIR, else <home>/.pi/agent), which
// can lie outside that root. Two user scopes with different home directories
// that resolve the same harness directory are not serialised against each
// other, so their harness writes can interleave. Do not point two homes at
// one PI_CODING_AGENT_DIR. Harness writes are also not serialised against a
// binary from before the user scope took sole ownership: that binary still
// writes the harness directory from the repo scope under its own "harness-"
// lock, so restart any loop still running one after upgrading.

// recordFileMax caps a record read; a real one is well under 1 KiB.
const recordFileMax = 4096

type scopeRecord struct {
	Scope   string `json:"scope"`
	Root    string `json:"root"`
	Version string `json:"version"`
}

// Reconcile record locations under the XDG state base.
const (
	recordAppDir = "lotan"
	recordLeaf   = "reconciled"
)

// RecordDir is the directory holding the per-scope reconcile records:
// <state>/lotan/reconciled, where <state> is an absolute XDG_STATE_HOME, else
// ~/.local/state.
func RecordDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, ok := fspath.ExpandUser("~")
		if !ok || !filepath.IsAbs(home) {
			return "", errors.New("reconcile record: the home directory cannot be resolved")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, recordAppDir, recordLeaf), nil
}

// recordKey is t's root with symlinks resolved, so one scope reached by two
// paths shares one record (two records could let an older loop downgrade).
func recordKey(t install.Target) string {
	if r, err := filepath.EvalSymlinks(t.Root); err == nil {
		return r
	}
	return t.Root
}

// RecordName is the record file name for t, without extension.
func RecordName(t install.Target) string {
	sum := sha256.Sum256([]byte(string(t.Scope) + "\x00" + recordKey(t)))
	return string(t.Scope) + "-" + hex.EncodeToString(sum[:16])
}

// lockedRecord is one record held under its lock.
type lockedRecord struct {
	dirFd  int
	file   string
	target install.Target
}

// withRecordLock runs fn holding the exclusive lock for t's record. fn gets
// the record directory's fd (opened O_NOFOLLOW) and the record file name.
func withRecordLock(t install.Target, fn func(dirFd int, file string) error) error {
	dir, err := RecordDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("reconcile record: %w", err)
	}
	dirFd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("reconcile record: %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(dirFd) }()
	name := RecordName(t)
	lockPath := filepath.Join(dir, name+".lock")
	lockFd, err := unix.Openat(dirFd, name+".lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("reconcile record: %s: %w", lockPath, err)
	}
	defer func() { _ = unix.Close(lockFd) }() // closing releases the flock
	if err := flockRecord(lockFd, lockPath, RecordLockWait); err != nil {
		return err
	}
	return fn(dirFd, name+".json")
}

// readRecord returns the release recorded for t. A missing, malformed,
// foreign or non-release record reads as absent (ok false): only a release
// build ever writes one, so such a record is never "newer".
func readRecord(dirFd int, file string, t install.Target) (Version, bool, error) {
	fd, err := unix.Openat(dirFd, file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return Version{}, false, nil
	}
	if err != nil {
		return Version{}, false, fmt.Errorf("reconcile record: %s: %w", file, err)
	}
	f := os.NewFile(uintptr(fd), file)
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return Version{}, false, fmt.Errorf("reconcile record: %s: not a regular file", file)
	}
	buf, err := io.ReadAll(io.LimitReader(f, recordFileMax+1))
	if err != nil {
		return Version{}, false, fmt.Errorf("reconcile record: %s: %w", file, err)
	}
	var rec scopeRecord
	if len(buf) > recordFileMax || json.Unmarshal(buf, &rec) != nil || rec.Scope != string(t.Scope) || rec.Root != recordKey(t) {
		return Version{}, false, nil
	}
	v, err := ParseVersion(rec.Version)
	return v, err == nil, nil
}

// writeRecord atomically (exclusive-create temp + fsync + rename in dirFd)
// records v for t, through fspath.WriteFileAt.
func writeRecord(dirFd int, file string, t install.Target, v Version) error {
	body, err := json.Marshal(scopeRecord{Scope: string(t.Scope), Root: recordKey(t), Version: v.String()})
	if err != nil {
		return err
	}
	if err := fspath.WriteFileAt(dirFd, file, append(body, '\n'),
		fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}); err != nil {
		return fmt.Errorf("reconcile record: %w", err)
	}
	return nil
}

// ReconcileUser reconciles the user scope from entries. When the user core root
// (~/.lotan/user-assets) holds no install yet, but the host has a legacy
// home-root core, a user-scope reconcile record, or a registered repository in
// ~/.lotan/repos.json, it creates the root privately and runs a fresh
// install.Install so an upgraded host populates the new user core automatically;
// otherwise it runs the gated install.Reconcile.
func ReconcileUser(t install.Target, entries []archive.Entry) (install.ReconcileReport, error) {
	if t.Scope == install.ScopeUser && t.UserLayerDir != "" && userCoreEmpty(t, entries) && hostHasLegacyUserState(t) {
		if err := fspath.EnsurePrivateDir(t.Root); err != nil {
			return install.ReconcileReport{}, err
		}
		return install.Install(t, entries)
	}
	return install.Reconcile(t, entries)
}

func userCoreEmpty(t install.Target, entries []archive.Entry) bool {
	if _, err := os.Stat(t.Root); errors.Is(err, os.ErrNotExist) {
		return true
	}
	rep, err := install.Verify(t, entries)
	if err != nil {
		return false
	}
	return install.NeverInstalled(rep)
}

func hostHasLegacyUserState(t install.Target) bool {
	if home := t.Harness.Home; home != "" {
		if legacy, err := install.LegacyUserCore(home); err == nil && len(legacy) > 0 {
			return true
		}
		if list, err := repos.List(home); err == nil && len(list) > 0 {
			return true
		}
	}
	return hasUserScopeRecord()
}

func hasUserScopeRecord() bool {
	dir, err := RecordDir()
	if err != nil {
		return false
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	prefix := string(install.ScopeUser) + "-"
	for _, ent := range ents {
		if !ent.IsDir() && strings.HasPrefix(ent.Name(), prefix) && strings.HasSuffix(ent.Name(), ".json") {
			return true
		}
	}
	return false
}

// ReconcileRecorded is the CLI's reconcile (`update --assets-only`, and the
// not-swapped `update`): it always reconciles t from entries (an explicit
// command) and, for a release build, does so under t's record lock and then
// records version as the release that last reconciled t — when t is installed.
// A dev (non-release) version reconciles without touching any record at all.
func ReconcileRecorded(t install.Target, version string, entries []archive.Entry) (install.ReconcileReport, error) {
	return writeRecorded(t, version, entries, ReconcileUser, recordAlways)
}

// InstallRecorded is init's write: ReconcileRecorded through install.Install, so
// it also installs a scope from nothing, and a release build records version as
// the release that last reconciled t (a dev build records nothing). When Install
// wrote nothing (every write it would make was refused) it records like
// RecordMatching instead: only where the record is absent or older, never over
// an equal or newer one, since nothing was reconciled.
func InstallRecorded(t install.Target, version string, entries []archive.Entry) (install.ReconcileReport, error) {
	return writeRecorded(t, version, entries, install.Install, keepNewerOnNoWrite)
}

// RecordMatching is init's no-op record: when every asset of t already matches
// this binary's payload, so nothing is written, a release build records version
// for t when its record is absent or older. It never writes over an equal or
// newer record (nothing was reconciled, so a newer release's record stands), and
// it re-verifies t under the lock and records nothing when any asset is Missing
// or Modified by then. A dev
// (non-release) version touches no record at all; any other version that fails
// to parse is returned as an error and records nothing.
func RecordMatching(t install.Target, version string, entries []archive.Entry) error {
	v, err := ParseVersion(version)
	if errors.Is(err, ErrDevBuild) {
		return nil // a dev (non-release) build records nothing
	}
	if err != nil {
		return err
	}
	return withRecordLock(t, func(dirFd int, file string) error {
		rep, err := install.Verify(t, entries)
		if err != nil {
			return err
		}
		if c := rep.Counts(); c.Missing+c.Modified > 0 {
			return nil
		}
		return recordIfBehind(lockedRecord{dirFd: dirFd, file: file, target: t}, v)
	})
}

// recordIfBehind records v on r when it is absent or older than v, and leaves
// an equal or newer one untouched (not even rewritten): the rule for every
// init that wrote nothing.
func recordIfBehind(r lockedRecord, v Version) error {
	cur, ok, err := readRecord(r.dirFd, r.file, r.target)
	if err != nil {
		return err
	}
	if ok && Compare(cur, v) >= 0 {
		return nil
	}
	return writeRecord(r.dirFd, r.file, r.target, v)
}

// recordPolicy is how writeRecorded records a write that wrote nothing.
type recordPolicy int

const (
	// recordAlways records version unconditionally, even over a newer record
	// and even when nothing was written: the CLI reconcile.
	recordAlways recordPolicy = iota
	// keepNewerOnNoWrite records through recordIfBehind when nothing was
	// written: init's write.
	keepNewerOnNoWrite
)

// writeRecorded runs write under t's record lock and, for a release build,
// records version on t when t is installed. Under keepNewerOnNoWrite with nothing written (init's refusal-only
// install) it records through recordIfBehind instead; otherwise (the CLI
// reconcile, or an init that wrote) it records version unconditionally, even
// over a newer record.
func writeRecorded(t install.Target, version string, entries []archive.Entry,
	write func(install.Target, []archive.Entry) (install.ReconcileReport, error),
	policy recordPolicy) (install.ReconcileReport, error) {
	v, err := ParseVersion(version)
	if err != nil {
		return write(t, entries)
	}
	var rep install.ReconcileReport
	err = withRecordLock(t, func(dirFd int, file string) error {
		var rerr error
		if rep, rerr = write(t, entries); rerr != nil {
			return rerr
		}
		if !rep.Installed || assetTransitionIncomplete(rep) {
			return nil
		}
		if policy == keepNewerOnNoWrite && len(rep.Written) == 0 {
			return recordIfBehind(lockedRecord{dirFd: dirFd, file: file, target: t}, v)
		}
		return writeRecord(dirFd, file, t, v)
	})
	return rep, err
}

// assetTransitionIncomplete prevents an incomplete transition from advancing the
// release record, including failure to write Lotan after retirement or retire a shadowing Pi persona.
func assetTransitionIncomplete(rep install.ReconcileReport) bool {
	transition := func(path string) bool {
		return path == ".lotan/harness/pi/extensions/tevel-telemetry" || path == ".lotan/harness/pi/extensions/lotan/index.js"
	}
	for _, refusal := range rep.Refused {
		if transition(refusal.Path) {
			return true
		}
	}
	for _, asset := range rep.After.Assets {
		if asset.IsLegacyPersona() || (transition(asset.Path) && asset.State != install.Matches) {
			return true
		}
	}
	return false
}

// reconcileIfBehind is the loop's start-of-image reconcile: under t's record
// lock it reconciles t from this binary's payload only when no release is
// recorded for t or the recorded one is older than cur, then records cur.
// ran is false when it skipped (recorded == cur: local edits survive;
// recorded newer: never downgrade).
func reconcileIfBehind(t install.Target, cur Version, entries func() ([]archive.Entry, error),
	reconcile func(install.Target, []archive.Entry) (install.ReconcileReport, error)) (rep install.ReconcileReport, ran bool, err error) {
	err = withRecordLock(t, func(dirFd int, file string) error {
		recorded, ok, rerr := readRecord(dirFd, file, t)
		if rerr != nil || (ok && Compare(recorded, cur) >= 0) {
			return rerr
		}
		es, rerr := entries()
		if rerr != nil {
			return rerr
		}
		ran = true
		if rep, rerr = reconcile(t, es); rerr != nil || !rep.Installed || assetTransitionIncomplete(rep) {
			return rerr
		}
		return writeRecord(dirFd, file, t, cur)
	})
	return rep, ran, err
}
