// Guard for pre-home shachar state: the per-checkout .scheduler directory and
// config that the home layout replaces.
//
// Nothing here moves or reads a legacy file's payload. InspectLegacy only
// lstat-s names; CheckLegacy turns "anything legacy exists" into the one
// refusal every normal path (Load, the CLI) shares, so no command can run
// against a half-migrated repository; AcquireStoppedState proves, with real
// flock leases and registration liveness, that nothing is still running
// against the state a migration is about to move. The migration itself is
// `shachar init --migrate-state`'s.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/strictjson"
)

// Migration journal identity. A journal whose kind or version this binary does not know is
// refused outright rather than guessed at: it was written by something that may hold a
// transaction open.
const (
	// MigrationJournalKind is the journal's "kind" value.
	MigrationJournalKind = "shachar.state-migration"
	// MigrationJournalVersion is the journal schema version this binary understands.
	MigrationJournalVersion = 1
	// MigrationPhaseCommitted, MigrationPhaseAborted and MigrationPhaseRolledBack are the terminal
	// phases; any other non-empty phase is an unfinished transaction. A rolled-back transaction
	// restored the legacy .scheduler, which keeps the guard active by itself.
	MigrationPhaseCommitted  = "committed"
	MigrationPhaseAborted    = "aborted"
	MigrationPhaseRolledBack = "rolled-back"

	maxJournalBytes = 1 << 20
)

// migrationJournal is the part of the journal detection reads.
type migrationJournal struct {
	Kind    string `json:"kind"`
	Version int    `json:"version"`
	Phase   string `json:"phase"`
}

// LegacyPlan is what InspectLegacy found: every legacy source for one repository identity.
type LegacyPlan struct {
	// Layout is the layout the plan was inspected for.
	Layout Layout
	// Worktrees are the canonical registered worktrees (just RepoRoot for a non-Git directory).
	// SourceRoots and StateDirs also cover the canonical selected root when it is a subdirectory.
	Worktrees []string
	// SourceRoots are the worktrees that hold a legacy .scheduler/config.toml entry.
	SourceRoots []string
	// StateDirs are the legacy .scheduler entries that are non-empty (or not a plain directory).
	// Empty directories are not listed.
	StateDirs []string
	// Journal is the migration journal's path when it records an UNFINISHED transaction; empty
	// when there is none or it is terminal.
	Journal string
	// Lock is the migration lock path, <MigrationDir>/<RepoKey>.lock, always set.
	Lock string
}

// Pending reports whether anything legacy remains: a legacy config, a non-empty legacy state
// directory, or an unfinished migration transaction.
func (p LegacyPlan) Pending() bool {
	return len(p.SourceRoots) > 0 || len(p.StateDirs) > 0 || p.Journal != ""
}

// InspectLegacy looks for legacy state across every canonical registered worktree of the layout's
// Git identity, and for an unfinished migration journal. It is metadata-only: names, types and the
// journal's kind/version/phase, never a legacy file's payload. An entry git or the filesystem
// will not let it examine is an error, not "absent".
func InspectLegacy(l Layout) (LegacyPlan, error) {
	worktrees := []string{l.RepoRoot}
	if l.GitCommonDir != "" {
		listed, err := listWorktrees(l.RepoRoot)
		if err != nil {
			return LegacyPlan{}, err
		}
		worktrees = listed
	}
	return inspectLegacyWith(l, worktrees)
}

func inspectLegacyWith(l Layout, worktrees []string) (LegacyPlan, error) {
	plan := LegacyPlan{
		Layout:    l,
		Worktrees: slices.Clone(worktrees),
		Lock:      filepath.Join(l.MigrationDir, l.RepoKey+".lock"),
	}
	// Every registered checkout top, plus the canonical selected policy root: when that is a
	// subdirectory of a checkout, the old default state and local layer sat at <root>/.scheduler,
	// which no checkout top names. Deduplicated, in a stable order, without changing the identity
	// or the policy root.
	roots := slices.Clone(worktrees)
	if l.RepoRoot != "" && !slices.Contains(roots, l.RepoRoot) {
		roots = append(roots, l.RepoRoot)
	}
	for _, wt := range roots {
		dir := filepath.Join(wt, LocalConfigRelDir)
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}
			return LegacyPlan{}, errs.Configf("%s: cannot examine the legacy state directory: %v", dir, err)
		}
		if !info.IsDir() {
			// A symlink or file where the legacy directory was: never silently ignored.
			plan.StateDirs = append(plan.StateDirs, dir)
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return LegacyPlan{}, errs.Configf("%s: cannot read the legacy state directory: %v", dir, err)
		}
		if len(entries) == 0 {
			continue
		}
		plan.StateDirs = append(plan.StateDirs, dir)
		if _, err := os.Lstat(filepath.Join(dir, "config.toml")); err == nil {
			plan.SourceRoots = append(plan.SourceRoots, wt)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return LegacyPlan{}, errs.Configf("%s: cannot examine the legacy config: %v", dir, err)
		}
	}
	journal, err := unfinishedJournal(filepath.Join(l.MigrationDir, l.RepoKey+".json"))
	if err != nil {
		return LegacyPlan{}, err
	}
	plan.Journal = journal
	return plan, nil
}

// unfinishedJournal returns path when it holds an unfinished migration journal, "" when it is
// absent or terminal. The journal must be a private regular file of a known kind and version; one
// that is not, or that cannot be parsed, is an error (fail closed).
func unfinishedJournal(path string) (string, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", errs.Configf("%s: the migration journal is not trustworthy: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil || len(data) > maxJournalBytes {
		return "", errs.Configf("%s: the migration journal cannot be read", path)
	}
	var journal migrationJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		return "", errs.Configf("%s: the migration journal is not valid JSON", path)
	}
	if journal.Kind != MigrationJournalKind || journal.Version != MigrationJournalVersion {
		return "", errs.Configf("%s: the migration journal has an unknown kind or version", path)
	}
	switch journal.Phase {
	case MigrationPhaseCommitted, MigrationPhaseAborted, MigrationPhaseRolledBack:
		return "", nil
	case "":
		return "", errs.Configf("%s: the migration journal names no phase", path)
	}
	return path, nil
}

// CheckLegacy returns one config error directing the operator to `shachar init --migrate-state`
// when InspectLegacy finds anything pending, and nil otherwise. Normal config loading runs it
// before any layer is used or any runtime directory is created, so no path activates beside
// legacy state, whichever worktree holds it and whatever state directory was asked for.
func CheckLegacy(l Layout) error {
	plan, err := InspectLegacy(l)
	if err != nil {
		return err
	}
	return legacyPending(plan)
}

func checkLegacyWith(l Layout, worktrees []string) error {
	plan, err := inspectLegacyWith(l, worktrees)
	if err != nil {
		return err
	}
	return legacyPending(plan)
}

func legacyPending(plan LegacyPlan) error {
	if !plan.Pending() {
		return nil
	}
	found := append(slices.Clone(plan.StateDirs), plan.SourceRoots...)
	if plan.Journal != "" {
		found = append(found, plan.Journal)
	}
	fix := fmt.Sprintf("stop every shachar loop for this repository, then run `%s init --migrate-state`", Program)
	if plan.Layout.GitCommonDir == "" {
		fix = "this directory is not a Git repository, so its legacy state cannot be migrated: " +
			"move or remove it by hand once nothing is running against it"
	}
	return errs.Configf("legacy shachar state exists (%d found: %v); per-repository state now lives under %s. To continue, %s",
		len(found), found, plan.Layout.RepoDir, fix)
}

// ValidateLegacyConfigSource is the positive-evidence check a migration must pass before it may
// read root's legacy .scheduler/config.toml: the file is a regular, single-link file (no symlink,
// no hardlink), and git POSITIVELY confirms nothing tracked resolves to .scheduler/ at or above
// root, using the same listing and case-folding protections the old local layer was loaded under.
// A git that cannot answer, a non-work-tree and a tracked folding entry are all refusals. It reads
// no payload bytes.
func ValidateLegacyConfigSource(root string) error {
	path := filepath.Join(root, LocalConfigRelPath)
	var st unix.Stat_t
	// The legacy directory itself must be a real directory: a symlinked .scheduler would let
	// the "file" resolve anywhere.
	if err := unix.Lstat(filepath.Join(root, LocalConfigRelDir), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errs.Configf("%s: the legacy state directory is not a plain directory", filepath.Join(root, LocalConfigRelDir))
	}
	if err := unix.Lstat(path, &st); err != nil {
		return errs.Configf("%s: cannot examine the legacy config: %v", path, err)
	}
	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return errs.Configf("%s: the legacy config is not a regular file (or is a symlink)", path)
	case st.Nlink != 1:
		return errs.Configf("%s: the legacy config has %d hard links", path, st.Nlink)
	}
	confirmed, err := refuseTrackedLocalLayer(root, path)
	if err != nil {
		return err
	}
	if !confirmed {
		return errs.Configf("%s: git did not positively confirm the legacy config is untracked", path)
	}
	return nil
}

// ValidateLegacyStateSource is ValidateLegacyConfigSource for the legacy .scheduler directory as a
// whole, whether or not it holds a config: it must be a plain directory (not a symlink), and git
// must POSITIVELY confirm nothing tracked resolves to .scheduler/ at or above root. It reads no
// payload bytes.
func ValidateLegacyStateSource(root string) error {
	dir := filepath.Join(root, LocalConfigRelDir)
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errs.Configf("%s: the legacy state directory is not a plain directory", dir)
	}
	confirmed, err := refuseTrackedLocalLayer(root, dir)
	if err != nil {
		return err
	}
	if !confirmed {
		return errs.Configf("%s: git did not positively confirm the legacy state directory is untracked", dir)
	}
	return nil
}

// processSignal is kill(pid, 0); a variable so a test can answer for a PID it does not own.
var processSignal = fleets.KillSignal()

// AcquireStoppedState proves nothing is running against the state a migration is about to move, and
// holds that proof until release is called. For every legacy state directory in plan, the layout's
// default (destination) state directory and each of extraDirs (the deliberate overrides the caller
// discovered), it takes a non-blocking exclusive flock on the existing conductor loop.lock inode
// (opened no-follow, read-write), and checks every fleet registration's recorded LoopPID so a
// follower is not missed. A missing lock in an already-existing, owner-owned state directory that
// is not writable by others is created privately (0600) so the lease can be held; a missing state
// directory is skipped. No pid is written and no process is signalled beyond kill(pid, 0).
//
// Refusals, never "stale": a held flock, a live or unanswerable PID (only ESRCH means stale),
// permission denied, a malformed registry or lock, a symlinked or non-directory state path. The
// caller must keep release referenced: an unreferenced lock file is finalized by the garbage
// collector and the lease silently drops.
func AcquireStoppedState(plan LegacyPlan, extraDirs []string) (release func() error, err error) {
	return stoppedState(plan, extraDirs, true)
}

// PreviewStoppedState is AcquireStoppedState for a preview: it probes only locks that already
// exist, creates nothing, and holds nothing on return.
func PreviewStoppedState(plan LegacyPlan, extraDirs []string) error {
	release, err := stoppedState(plan, extraDirs, false)
	if err != nil {
		return err
	}
	return release()
}

func stoppedState(plan LegacyPlan, extraDirs []string, create bool) (func() error, error) {
	dirs := slices.Clone(plan.StateDirs)
	if plan.Layout.DefaultStateDir != "" {
		dirs = append(dirs, plan.Layout.DefaultStateDir)
	}
	dirs = append(dirs, extraDirs...)
	for i := range dirs {
		dirs[i] = filepath.Clean(dirs[i])
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)

	var leases []*os.File
	release := func() error {
		var first error
		for _, f := range leases {
			if err := f.Close(); err != nil && first == nil {
				first = err
			}
		}
		leases = nil
		return first
	}
	for _, dir := range dirs {
		lease, err := probeStateDir(dir, create)
		if err != nil {
			_ = release()
			return nil, err
		}
		if lease != nil {
			leases = append(leases, lease)
		}
	}
	return release, nil
}

// stateOwnerUID is the owner a state directory and its conductor lock must have. A variable so a
// test can stand in a foreign owner without root.
var stateOwnerUID = os.Geteuid

// openStateDir opens dir, an absolute path, one component at a time with no-follow directory opens
// from the root, so a symlink at ANY component is refused (O_NOFOLLOW alone covers only the last).
// ok=false (no error) means a component does not exist. The returned descriptor is the verified
// directory every later check is anchored to.
func openStateDir(dir string) (fd int, ok bool, err error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return -1, false, errs.Configf("%s: the state path is not an absolute, clean path; refusing to probe it", dir)
	}
	cur, oerr := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if oerr != nil {
		return -1, false, errs.Configf("%s: cannot open the filesystem root: %v", dir, oerr)
	}
	for _, component := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		if component == "" {
			continue
		}
		next, oerr := unix.Openat(cur, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(cur)
		if oerr != nil {
			switch {
			case errors.Is(oerr, unix.ENOENT):
				return -1, false, nil
			case errors.Is(oerr, unix.ELOOP), errors.Is(oerr, unix.ENOTDIR):
				return -1, false, errs.Configf("%s: a component of the state path is a symlink or not a directory; refusing to probe it", dir)
			}
			return -1, false, errs.Configf("%s: cannot open the state directory: %v", dir, oerr)
		}
		cur = next
	}
	return cur, true, nil
}

// requireSafeStateDir accepts a state directory only when this user owns it and neither group nor
// others can write to it: otherwise another user could swap the lock or registry between the probe
// and the migration, so a lock held here would prove nothing.
func requireSafeStateDir(dirFd int, dir string) error {
	var st unix.Stat_t
	if err := unix.Fstat(dirFd, &st); err != nil {
		return errs.Configf("%s: cannot examine the state directory: %v", dir, err)
	}
	if int(st.Uid) != stateOwnerUID() || st.Mode&0o022 != 0 {
		return errs.Configf("%s: the state directory is not owned by this user or is writable by group or others; refusing to rely on a lock in it", dir)
	}
	return nil
}

// requireSameDirectory refuses unless the path still names the directory dirFd refers to, so the
// pathname-based registry reader looks at the directory that was verified and locked.
func requireSameDirectory(dirFd int, dir string) error {
	var held, named unix.Stat_t
	if err := unix.Fstat(dirFd, &held); err != nil {
		return errs.Configf("%s: cannot examine the state directory: %v", dir, err)
	}
	if err := unix.Lstat(dir, &named); err != nil || named.Dev != held.Dev || named.Ino != held.Ino {
		return errs.Configf("%s: the state directory was replaced while it was being probed", dir)
	}
	return nil
}

// maxHolderRecord bounds the holder record read from a conductor lock.
const maxHolderRecord = 32

// refuseLiveHolderRecord validates the informational holder record the election writes into the
// lock (a decimal pid, no newline) without moving or rewriting it. Only a 0-byte record is empty; a
// malformed one is a refusal, and so is a pid that is running or whose liveness cannot be
// established — only ESRCH means the holder is gone. Reading by offset leaves the file untouched.
func refuseLiveHolderRecord(fd int, lockPath string) error {
	buf := make([]byte, maxHolderRecord+1)
	n, err := unix.Pread(fd, buf, 0)
	if err != nil {
		return errs.Configf("%s: cannot read the conductor lock's holder record: %v", lockPath, err)
	}
	if n == 0 {
		return nil // only a truly empty record is empty
	}
	// One trailing newline after the digits is tolerated; a newline alone, or any other content
	// that is not a full decimal pid, is malformed.
	record := strings.TrimSuffix(string(buf[:n]), "\n")
	pid, perr := strconv.ParseUint(record, 10, 31)
	if n > maxHolderRecord || perr != nil || pid == 0 || record != strconv.FormatUint(pid, 10) {
		return errs.Configf("%s: the conductor lock holds a malformed holder record; refusing to treat it as stale", lockPath)
	}
	if serr := processSignal(int(pid)); !errors.Is(serr, syscall.ESRCH) {
		return errs.Configf("%s: the conductor lock records pid %d, which is running or could not be checked; stop it first", lockPath, pid)
	}
	return nil
}

// probeStateDir checks one state directory and returns the held loop.lock lease (nil when the
// directory or its lock does not exist and may not be created). Everything is anchored to one
// verified directory descriptor: the path is walked without following links, the directory must be
// owned by this user and not writable by others, the lock is opened relative to it, must be a
// regular, single-link file of this user's, and the registry is read only while the path still
// names that same directory.
func probeStateDir(dir string, create bool) (*os.File, error) {
	dirFd, exists, err := openStateDir(dir)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	defer func() { _ = unix.Close(dirFd) }()
	if err := requireSafeStateDir(dirFd, dir); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, election.LockFilename)
	flags := unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := unix.Openat(dirFd, election.LockFilename, flags, 0)
	if errors.Is(err, unix.ENOENT) {
		if !create {
			return nil, refuseLiveRegistrations(dirFd, dir)
		}
		fd, err = unix.Openat(dirFd, election.LockFilename, flags|unix.O_CREAT, 0o600)
	}
	if err != nil {
		return nil, errs.Configf("%s: cannot open the conductor lock: %v", lockPath, err)
	}
	refuse := func(err error) (*os.File, error) {
		_ = unix.Close(fd)
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return refuse(errs.Configf("%s: the conductor lock is not a regular file", lockPath))
	}
	if st.Nlink != 1 || int(st.Uid) != stateOwnerUID() {
		return refuse(errs.Configf("%s: the conductor lock is hardlinked or not owned by this user", lockPath))
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return refuse(errs.Configf("%s: a running shachar loop holds the conductor lock; stop it first", lockPath))
		}
		return refuse(errs.Configf("%s: cannot probe the conductor lock: %v", lockPath, err))
	}
	if err := refuseLiveHolderRecord(fd, lockPath); err != nil {
		return refuse(err)
	}
	if err := refuseLiveRegistrations(dirFd, dir); err != nil {
		return refuse(err)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		return refuse(errs.Configf("%s: cannot hold the conductor lock: %v", lockPath, err))
	}
	return os.NewFile(uintptr(fd), lockPath), nil
}

// maxRegistrationBytes bounds one registration file read during the scan.
const maxRegistrationBytes = 1 << 20

// registryLoopPIDs reads the fleet registry of the directory dirFd refers to and returns every
// loop PID it records. Nothing is resolved by pathname: the registry directory is opened relative
// to dirFd without following links, its entries are listed from that descriptor, and every
// registration is opened relative to it (no-follow, non-blocking), fstat-ed and read from the
// opened descriptor. A swap of any ancestor of the state path therefore cannot redirect the scan,
// and the directory scanned is the one whose conductor lock is held. A registry that is not a plain
// directory, an entry that is not a regular file, a file that cannot be read or does not parse as
// a registration is an error (fail closed), not "no loop". A missing registry has no PIDs.
func registryLoopPIDs(dirFd int, dir string) (map[string]int, error) {
	regDir := fleets.RegistryDir(dir)
	regFd, err := unix.Openat(dirFd, fleets.RegistryDirname, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, errs.Configf("%s: the fleet registry is a symlink, not a directory or unreadable: %v", regDir, err)
	}
	listing := os.NewFile(uintptr(regFd), regDir)
	defer func() { _ = listing.Close() }()
	entries, err := listing.ReadDir(-1)
	if err != nil {
		return nil, errs.Configf("%s: cannot read the fleet registry: %v", regDir, err)
	}
	pids := map[string]int{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue // report directories and other siblings are not registrations
		}
		pid, err := registrationLoopPID(regFd, name, regDir)
		if err != nil {
			return nil, err
		}
		if pid != 0 {
			pids[strings.TrimSuffix(name, ".json")] = pid
		}
	}
	return pids, nil
}

// registrationLoopPID reads one registration relative to regFd and returns its loop PID (0 for none).
func registrationLoopPID(regFd int, name, regDir string) (int, error) {
	path := filepath.Join(regDir, name)
	fd, err := unix.Openat(regFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, errs.Configf("%s: the fleet registration is a symlink or unreadable: %v", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, errs.Configf("%s: the fleet registration is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRegistrationBytes+1))
	if err != nil || len(data) > maxRegistrationBytes {
		return 0, errs.Configf("%s: the fleet registration cannot be read", path)
	}
	parsed, err := strictjson.Decode(string(data))
	object, ok := parsed.(map[string]any)
	if err != nil || !ok {
		return 0, errs.Configf("%s: the fleet registration is not a JSON object", path)
	}
	pid, err := validateRegistration(object, strings.TrimSuffix(name, ".json"))
	if err != nil {
		return 0, errs.Configf("%s: the fleet registration is malformed: %v", path, err)
	}
	return pid, nil
}

// validateRegistration mirrors, rule for rule, the strict parse internal/fleets applies to a
// registration (parseRegistration and the require*Value helpers it routes through, plus Scan's
// check that the domain agrees with the file name). Whatever fleets refuses is refused here, so a
// registry fleets itself would call malformed can never be read as "no loop". It returns the
// recorded loop PID, 0 when none. This package cannot call fleets' unexported parser, and the
// rules are checked against fleets.Scan by TestHomeLegacyRegistrationRulesAgreeWithFleets, so a
// drift fails there.
func validateRegistration(object map[string]any, stem string) (int, error) {
	domain, ok := object["domain"].(string)
	if !ok {
		return 0, fmt.Errorf("domain must be a string")
	}
	normalized, err := fleets.NormalizeDomain(domain)
	if err != nil {
		return 0, err
	}
	if normalized != stem {
		return 0, fmt.Errorf("domain disagrees with the file name")
	}
	tabBase, ok := object["tab_base"].(string)
	if !ok {
		return 0, fmt.Errorf("tab_base must be a non-empty string")
	}
	if _, err := fleets.RequireTabBase(tabBase); err != nil {
		return 0, err
	}
	if v := object["home_pane_id"]; v != nil {
		if _, ok := v.(string); !ok {
			return 0, fmt.Errorf("home_pane_id must be a string or null")
		}
	}
	switch source, _ := object["source"].(string); source {
	case fleets.SourceConfig, fleets.SourceLoop, fleets.SourceServe, fleets.SourceAttach:
	default:
		return 0, fmt.Errorf("invalid source")
	}
	for _, field := range []string{"registered_at", "updated_at"} {
		if text, ok := object[field].(string); !ok || text == "" {
			return 0, fmt.Errorf("%s must be a non-empty string", field)
		}
	}
	if v := object["max_priority"]; v != nil {
		number, isNumber := v.(json.Number)
		level, err := int64(0), error(nil)
		if isNumber {
			level, err = number.Int64()
		}
		if !isNumber || err != nil || level < fleets.MinPriorityLevel || level > fleets.MaxPriorityLevel {
			return 0, fmt.Errorf("max_priority must be an integer 0-4 or null")
		}
	}
	if v := object["home_pane_session"]; v != nil {
		if text, ok := v.(string); !ok || text == "" {
			return 0, fmt.Errorf("home_pane_session must be a non-empty string or null")
		}
	}
	raw := object["loop_pid"]
	if raw == nil {
		return 0, nil
	}
	number, isNumber := raw.(json.Number)
	if !isNumber {
		return 0, fmt.Errorf("loop_pid must be a positive integer or null")
	}
	value, err := number.Int64()
	if err != nil || value < 1 || value > math.MaxInt32 {
		return 0, fmt.Errorf("loop_pid must be a positive integer or null")
	}
	return int(value), nil
}

// refuseLiveRegistrations refuses a state directory whose fleet registry is unreadable, malformed
// or not a plain directory, or names a loop PID that is not provably gone (only ESRCH is gone).
// The scan is anchored to dirFd (see registryLoopPIDs); the pathname is consulted only afterwards,
// to confirm it still names the directory whose registry was read.
func refuseLiveRegistrations(dirFd int, dir string) error {
	pids, err := registryLoopPIDs(dirFd, dir)
	if err != nil {
		return err
	}
	if err := requireSameDirectory(dirFd, dir); err != nil {
		return err
	}
	domains := make([]string, 0, len(pids))
	for domain := range pids {
		domains = append(domains, domain)
	}
	slices.Sort(domains)
	for _, domain := range domains {
		if err := processSignal(pids[domain]); !errors.Is(err, syscall.ESRCH) {
			return errs.Configf("%s: fleet %q names loop pid %d, which is running or could not be checked; stop it first",
				fleets.RegistryDir(dir), domain, pids[domain])
		}
	}
	return nil
}
