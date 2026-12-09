// Package statemigration moves a repository's legacy per-checkout scheduler
// state (<worktree>/.scheduler) into the home layout (~/.shachar/repos/<key>)
// as one attended, journaled, recoverable transaction, rolls such a
// transaction back, and seeds the home-local telemetry source.
//
// Plan is read-only: it inspects the legacy tree, the destination, the
// configuration inputs and liveness, and returns a path-only Preview. Apply
// takes the per-repository migration lock, re-plans and refuses if anything
// changed since the preview, proves every involved loop is stopped, and then
// runs the transaction:
//
//	intent -> staged -> originals-held -> committed
//
// The journal (<MigrationDir>/<RepoKey>.json) records, before each effect, the
// identity of the object that will move and where it will land, so a retry
// recognises an effect that already happened only when the journal, the
// expected identity and what is on disk agree. Anything else is a blocked
// recovery that moves and deletes nothing. Originals are never copied over,
// merged or deleted: the whole legacy .scheduler is renamed into a private
// recovery directory on its own filesystem, and the staged copy is committed
// by a no-replace rename. Rollback parks the new tree under a distinct name
// and renames the original back:
//
//	rollback-intent -> new-tree-parked -> rolled-back
package statemigration

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// Mode selects the operation a Preview describes.
type Mode int

const (
	// Migrate moves the legacy state into the home layout.
	Migrate Mode = iota + 1
	// Rollback undoes a migration transaction.
	Rollback
)

func (m Mode) String() string {
	switch m {
	case Migrate:
		return "migrate"
	case Rollback:
		return "rollback"
	}
	return "unknown"
}

// errNoReplaceUnsupported reports a platform or filesystem without a no-replace rename.
var errNoReplaceUnsupported = errors.New("this platform or filesystem has no supported no-replace rename, so the migration cannot guarantee it never replaces data; nothing was moved")

// ErrChanged reports that the situation differs from the preview the operator approved.
var ErrChanged = errors.New("the legacy state, destination, journal or configuration changed since the preview; nothing was done — run the command again to preview the current plan")

// BlockedError is a recovery that cannot proceed because what is on disk does not agree with the
// journal. Nothing was removed. Moved is set when the disagreement was found right after a rename
// had already moved an object; otherwise nothing was moved either.
type BlockedError struct {
	Reason string
	Moved  bool
}

func (e *BlockedError) Error() string {
	if e.Moved {
		return "blocked recovery: " + e.Reason + "; an object was moved and then found not to be the expected one; " +
			"nothing else was changed and nothing was removed, and every original, staged and journal entry is kept for the operator"
	}
	return "blocked recovery: " + e.Reason + "; nothing was moved or removed, and every original, staged and journal entry is kept for the operator"
}

func blocked(format string, a ...any) error {
	return &BlockedError{Reason: fmt.Sprintf(format, a...)}
}

// faultHook, when set, runs at each journal boundary and effect; a non-nil error stops the
// operation there exactly as a crash would (no cleanup runs). A test seam.
var faultHook func(point string) error

func fault(point string) error {
	if faultHook == nil {
		return nil
	}
	return faultHook(point)
}

// Preview is a read-only description of what Apply would do. It names paths and counts only:
// never configuration bytes or values.
type Preview struct {
	Mode   Mode
	Layout config.Layout
	// Done is true when there is nothing to do; DoneReason says why.
	Done       bool
	DoneReason string
	// Phase is the unfinished journal phase being resumed ("" for a new transaction).
	Phase string
	// Source is the legacy .scheduler and SourceRoot the worktree holding it.
	Source     string
	SourceRoot string
	// SourcePresent is false when a resumed transaction already set the source aside.
	SourcePresent bool
	// HasConfig is true when the legacy tree holds a config that becomes LocalConfigPath.
	HasConfig bool
	// Files, Dirs and Bytes count the runtime entries copied into DefaultStateDir.
	Files, Dirs int
	Bytes       int64
	// Skipped are the top-level entries not carried over (the ephemeral conductor lock).
	Skipped []string
	// EmptyDestination is true when an existing empty RepoDir will be removed and replaced.
	EmptyDestination bool
	// ExplicitStateDirs are explicit state directories outside the moved tree: checked for
	// liveness, never touched.
	ExplicitStateDirs []string
	// RecoveryDir holds the per-transaction recovery directories; StageParent holds the stage.
	RecoveryDir string
	StageParent string
	// JournalPath is the transaction journal.
	JournalPath string

	legacy      config.LegacyPlan
	journal     *journal
	manifest    *manifest
	fingerprint string
}

// Result is what Apply did.
type Result struct {
	Mode Mode
	// Done is true when there was nothing to do.
	Done bool
	// Phase is the journal phase reached.
	Phase string
	// Recovery is where the original .scheduler is kept after a migration; Parked where a
	// rollback kept the new tree.
	Recovery string
	Parked   string
	Journal  string
}

// Plan previews mode for the layout. It is read-only: it creates, locks and changes nothing.
func Plan(l config.Layout, mode Mode) (*Preview, error) {
	switch mode {
	case Migrate:
		return planMigrate(l)
	case Rollback:
		return planRollback(l)
	}
	return nil, fmt.Errorf("unknown migration mode")
}

// Apply carries out a preview the operator confirmed. It takes the migration lock, re-plans and
// refuses with ErrChanged when the plan differs, holds the stopped-state proof for the whole
// operation, and resumes an unfinished transaction from its journal.
func Apply(p *Preview) (*Result, error) {
	if p == nil {
		return nil, fmt.Errorf("no preview to apply")
	}
	if p.Done {
		// Nothing to do: confirm it still holds without taking (or creating) the lock.
		q, err := Plan(p.Layout, p.Mode)
		if err != nil {
			return nil, err
		}
		if q.Done && q.fingerprint == p.fingerprint {
			res := &Result{Mode: q.Mode, Done: true, Journal: q.JournalPath}
			if q.journal != nil {
				res.Phase = q.journal.Phase
			}
			return res, nil
		}
		return nil, ErrChanged
	}
	lock, err := acquireLock(p.Layout)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	q, err := Plan(p.Layout, p.Mode)
	if err != nil {
		return nil, err
	}
	if q.fingerprint != p.fingerprint {
		return nil, ErrChanged
	}
	res := &Result{Mode: q.Mode, Journal: q.JournalPath}
	if q.Done {
		res.Done = true
		if q.journal != nil {
			res.Phase = q.journal.Phase
		}
		return res, nil
	}
	release, err := config.AcquireStoppedState(q.legacy, q.ExplicitStateDirs)
	if err != nil {
		return nil, err
	}
	defer func() { _ = release() }()
	t, err := openTxn(q)
	if err != nil {
		return nil, err
	}
	defer t.close()
	if q.Mode == Migrate {
		err = t.migrate(q)
	} else {
		err = t.rollback()
	}
	if t.j == nil {
		return res, err
	}
	res.Phase = t.j.Phase
	res.Recovery = filepath.Join(q.RecoveryDir, t.j.recoveryName(), recoveredName)
	if t.j.Rollback != nil {
		res.Parked = filepath.Join(q.StageParent, t.j.parkedName())
	}
	return res, err
}

// lockPath is the per-repository migration lock, shared by migrate, rollback and seed.
func lockPath(l config.Layout) string { return filepath.Join(l.MigrationDir, l.RepoKey+".lock") }

// acquireLock takes the exclusive, non-blocking migration lock. The caller keeps the file open for
// as long as the lock must be held.
func acquireLock(l config.Layout) (*os.File, error) {
	if l.RepoKey == "" || l.MigrationDir == "" {
		return nil, fmt.Errorf("the home layout is incomplete; refusing to lock")
	}
	f, err := fspath.CreatePrivateRegular(lockPath(l))
	if err != nil {
		return nil, fmt.Errorf("%s: cannot open the migration lock: %w", lockPath(l), err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: another migration, rollback or seed is running for this repository", lockPath(l))
		}
		return nil, fmt.Errorf("%s: cannot take the migration lock: %w", lockPath(l), err)
	}
	return f, nil
}

func basePreview(l config.Layout, mode Mode) *Preview {
	return &Preview{
		Mode:        mode,
		Layout:      l,
		Source:      filepath.Join(l.RepoRoot, config.LocalConfigRelDir),
		SourceRoot:  l.RepoRoot,
		RecoveryDir: filepath.Join(l.GitCommonDir, recoveryContainerName),
		StageParent: filepath.Dir(l.RepoDir),
		JournalPath: filepath.Join(l.MigrationDir, journalName(l)),
	}
}

// requireGitLayout refuses the non-Git namespace: its legacy state cannot be attributed to a
// repository identity, so the legacy guard tells the operator to move it by hand.
func requireGitLayout(l config.Layout) error {
	if l.GitCommonDir == "" {
		return fmt.Errorf("%s is not a Git repository: its legacy state cannot be migrated; move or remove it by hand once nothing is running against it", l.RepoRoot)
	}
	if !noReplaceSupported {
		return errNoReplaceUnsupported
	}
	return nil
}

func loadJournal(l config.Layout) (*journal, error) {
	j, err := readJournal(l)
	if errors.Is(err, errNoJournal) {
		return nil, nil
	}
	return j, err
}

func planMigrate(l config.Layout) (*Preview, error) {
	p := basePreview(l, Migrate)
	if err := requireGitLayout(l); err != nil {
		return nil, err
	}
	j, err := loadJournal(l)
	if err != nil {
		return nil, err
	}
	p.journal = j
	legacy, err := config.InspectLegacy(l)
	if err != nil {
		return nil, err
	}
	p.legacy = legacy
	if j != nil {
		switch j.Phase {
		case phaseCommitted:
			if len(legacy.StateDirs) > 0 {
				return nil, fmt.Errorf("legacy state %v appeared after this repository was migrated (journal %s); "+
					"it is new evidence, not something to merge: stop whatever wrote it and reconcile it by hand", legacy.StateDirs, p.JournalPath)
			}
			p.Done, p.DoneReason = true, "this repository was already migrated"
			p.fingerprint = "done:" + j.Transaction
			return p, nil
		case phaseRollbackIntent, phaseNewTreeParked:
			return nil, fmt.Errorf("a rollback of this repository's migration was interrupted (journal %s); finish it with `%s init --rollback-state`", p.JournalPath, config.Program)
		case phaseIntent, phaseStaged, phaseOriginalsHeld:
			if j.SourceRoot != l.RepoRoot {
				return nil, fmt.Errorf("an unfinished migration (journal %s) started from %s; run the command from that worktree", p.JournalPath, j.SourceRoot)
			}
			p.Phase = j.Phase
		}
	}
	resuming := p.Phase != ""
	if !resuming && !legacy.Pending() {
		p.Done, p.DoneReason = true, "there is no legacy state to migrate"
		p.fingerprint = "done:none"
		return p, nil
	}
	if err := p.checkSourceSelection(resuming); err != nil {
		return nil, err
	}
	if p.SourcePresent && p.Phase != phaseOriginalsHeld {
		if err := p.inspectSource(); err != nil {
			return nil, err
		}
	}
	if err := p.checkDestination(); err != nil {
		return nil, err
	}
	if err := p.checkRecovery(); err != nil {
		return nil, err
	}
	var home *layerSource
	movedConfig := ""
	if p.HasConfig {
		movedConfig = filepath.Join(p.Source, legacyConfigName)
		data, err := p.readLegacyConfig()
		if err != nil {
			return nil, err
		}
		home = &layerSource{label: movedConfig, data: data}
	} else if j != nil && j.HasConfig && !p.SourcePresent {
		// The legacy config already moved (held in recovery, or staged): its state_dir still
		// decides which explicit state directories must be proved stopped.
		p.HasConfig = true
		if home, err = journalConfigLayer(p, j); err != nil {
			return nil, err
		}
	}
	moved := ""
	if p.SourcePresent {
		moved = p.Source
	}
	inputs, err := gatherStateInputs(l, legacy.Worktrees, home, moved, movedConfig)
	if err != nil {
		return nil, err
	}
	p.ExplicitStateDirs = inputs.explicit
	if err := config.PreviewStoppedState(legacy, p.ExplicitStateDirs); err != nil {
		return nil, err
	}
	p.fingerprint = p.computeFingerprint()
	return p, nil
}

// checkSourceSelection requires exactly one legacy tree, at this worktree.
func (p *Preview) checkSourceSelection(resuming bool) error {
	dirs := p.legacy.StateDirs
	switch {
	case len(dirs) > 1:
		return fmt.Errorf("legacy state exists in more than one place (%s); a migration takes exactly one source, so "+
			"reconcile them by hand (keep one, move the others out of the checkouts) and run it again; nothing was changed",
			strings.Join(dirs, ", "))
	case len(dirs) == 1 && dirs[0] != p.Source:
		return fmt.Errorf("the legacy state is at %s; run the migration from that worktree (`%s --repo %s init --migrate-state`) so its relative paths keep their meaning",
			dirs[0], config.Program, filepath.Dir(dirs[0]))
	case len(dirs) == 0 && !resuming:
		return fmt.Errorf("an unfinished migration journal exists but no legacy state; nothing to migrate")
	}
	p.SourcePresent = len(dirs) == 1
	if !p.SourcePresent && resuming && p.Phase != phaseOriginalsHeld {
		// The source is gone mid-transaction: Apply decides from the journal whether it was set
		// aside by this transaction (a crash before the journal caught up) or is missing.
		if p.journal.Stage.zero() {
			return blocked("the original %s is missing but the journal records no staged copy", p.Source)
		}
	}
	if p.SourcePresent {
		if err := config.ValidateLegacyStateSource(p.SourceRoot); err != nil {
			return err
		}
		if slices.Contains(p.legacy.SourceRoots, p.SourceRoot) {
			if err := config.ValidateLegacyConfigSource(p.SourceRoot); err != nil {
				return err
			}
		}
	}
	return nil
}

// inspectSource scans the legacy tree for unsupported objects and builds its manifest.
func (p *Preview) inspectSource() error {
	rootFd, srcFd, err := openSource(p.SourceRoot)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(rootFd); _ = unix.Close(srcFd) }()
	m, err := scanTree(srcFd, p.Source)
	if err != nil {
		return err
	}
	p.manifest = m
	p.HasConfig = m.hasConfig
	p.Files, p.Dirs, p.Bytes = m.files, m.dirs, m.bytes
	p.Skipped = slices.Clone(m.skipped)
	return nil
}

// openSource opens the worktree root and its .scheduler without following links, and requires
// both to be this user's and not writable by group or others.
func openSource(root string) (rootFd, srcFd int, err error) {
	rootFd, err = openAbsDir(root)
	if err != nil {
		return -1, -1, fmt.Errorf("cannot open the worktree root: %w", err)
	}
	if _, err := requireTrustedDir(rootFd, root, false); err != nil {
		_ = unix.Close(rootFd)
		return -1, -1, fmt.Errorf("%w; refusing to move state out of it", err)
	}
	src := filepath.Join(root, config.LocalConfigRelDir)
	srcFd, err = openDirAt(rootFd, config.LocalConfigRelDir)
	if err != nil {
		_ = unix.Close(rootFd)
		return -1, -1, fmt.Errorf("%s: cannot open the legacy state directory without following a link: %w", src, err)
	}
	if _, err := requireTrustedDir(srcFd, src, false); err != nil {
		_ = unix.Close(rootFd)
		_ = unix.Close(srcFd)
		return -1, -1, err
	}
	return rootFd, srcFd, nil
}

// readLegacyConfig reads the legacy config's bytes (only for its state_dir; never printed).
func (p *Preview) readLegacyConfig() ([]byte, error) {
	rootFd, srcFd, err := openSource(p.SourceRoot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(rootFd); _ = unix.Close(srcFd) }()
	f, err := openRegularAt(srcFd, legacyConfigName, p.manifest.entries[legacyConfigName].id)
	if err != nil {
		return nil, errSourceChanged
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxLayerBytes+1))
	if err != nil || len(data) > maxLayerBytes {
		return nil, fmt.Errorf("%s: the legacy config cannot be read or is too large", filepath.Join(p.Source, legacyConfigName))
	}
	return data, nil
}

// checkDestination refuses an occupied RepoDir. An existing, empty, private directory may be
// replaced within the transaction; anything else (config, state or unrelated data) is never
// merged or overwritten.
func (p *Preview) checkDestination() error {
	l := p.Layout
	parent, err := fspath.OpenPrivateDir(p.StageParent, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%s: the home destination is not safe: %w", p.StageParent, err)
	}
	defer func() { _ = parent.Close() }()
	name := filepath.Base(l.RepoDir)
	st, ok, err := lstatAt(int(parent.Fd()), name)
	if err != nil {
		return fmt.Errorf("%s: cannot examine the destination: %w", l.RepoDir, err)
	}
	if !ok {
		return nil
	}
	if id := identOf(&st); p.Phase != "" {
		if p.Phase == phaseOriginalsHeld && id == p.journal.Stage {
			return nil // committed by a run that stopped before its journal caught up; Apply records it
		}
		if p.journal.EmptyDestination.zero() || id != p.journal.EmptyDestination {
			return fmt.Errorf("%s exists but the unfinished transaction recorded no destination there; it is not merged or replaced — move it aside by hand, then run the migration again", l.RepoDir)
		}
	}
	dir, err := fspath.OpenPrivateDir(l.RepoDir, false)
	if err != nil {
		return fmt.Errorf("%s: the destination exists and is not a private directory of this user's (%w); it is not merged or replaced", l.RepoDir, err)
	}
	defer func() { _ = dir.Close() }()
	names, err := listNames(int(dir.Fd()))
	if err != nil {
		return fmt.Errorf("%s: cannot list the destination: %w", l.RepoDir, err)
	}
	if len(names) > 0 {
		return fmt.Errorf("%s already holds data (%d entries); a migration never merges into or overwrites it — move it aside by hand, then run the migration again", l.RepoDir, len(names))
	}
	p.EmptyDestination = true
	return nil
}

// checkRecovery requires the Git common directory (where the recovery directory goes) to be a
// trusted directory on the legacy tree's filesystem.
func (p *Preview) checkRecovery() error {
	common, err := openAbsDir(p.Layout.GitCommonDir)
	if err != nil {
		return fmt.Errorf("cannot open the Git common directory: %w", err)
	}
	defer func() { _ = unix.Close(common) }()
	cst, err := requireTrustedDir(common, p.Layout.GitCommonDir, false)
	if err != nil {
		return fmt.Errorf("%w; the recovery directory cannot be kept there", err)
	}
	root, err := openAbsDir(p.SourceRoot)
	if err != nil {
		return fmt.Errorf("cannot open the worktree root: %w", err)
	}
	defer func() { _ = unix.Close(root) }()
	var rst unix.Stat_t
	if err := unix.Fstat(root, &rst); err != nil {
		return err
	}
	if p.SourcePresent {
		if st, ok, err := lstatAt(root, config.LocalConfigRelDir); err == nil && ok {
			rst = st
		}
	}
	if identOf(&cst).Dev != identOf(&rst).Dev {
		return fmt.Errorf("the Git common directory %s is on another filesystem than %s; the originals must be kept on their own filesystem, so this layout cannot be migrated automatically", p.Layout.GitCommonDir, p.Source)
	}
	st, ok, err := lstatAt(common, recoveryContainerName)
	if err != nil {
		return fmt.Errorf("%s: cannot examine: %w", p.RecoveryDir, err)
	}
	if ok {
		fd, err := openDirAt(common, recoveryContainerName)
		if err != nil {
			return fmt.Errorf("%s: is a symlink or not a directory", p.RecoveryDir)
		}
		defer func() { _ = unix.Close(fd) }()
		if _, err := requireTrustedDir(fd, p.RecoveryDir, true); err != nil {
			return err
		}
		if identOf(&st).Dev != identOf(&rst).Dev {
			return fmt.Errorf("%s is on another filesystem than %s", p.RecoveryDir, p.Source)
		}
	}
	return nil
}

func (p *Preview) computeFingerprint() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%t|%t|%s", p.Mode, p.Phase, p.SourcePresent, p.EmptyDestination, strings.Join(p.ExplicitStateDirs, "\x00"))
	if p.journal != nil {
		fmt.Fprintf(&b, "|%s|%s", p.journal.Transaction, p.journal.Phase)
	}
	if p.manifest != nil {
		fmt.Fprintf(&b, "|%s", p.manifest.fingerprint())
	}
	return b.String()
}
