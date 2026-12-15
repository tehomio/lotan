// Package homemigration moves a user's pre-Lotan trees to their Lotan names
// as one attended, journaled, recoverable transaction, and rolls such a
// transaction back:
//
//   - ~/.shachar -> ~/.lotan (the private home root),
//   - $XDG_CONFIG_HOME/shachar -> $XDG_CONFIG_HOME/lotan (else ~/.config/...),
//     with every SHACHAR_TELEMETRY_* key of the staged otlp.env renamed
//     LOTAN_TELEMETRY_*,
//   - $XDG_STATE_HOME/shachar -> $XDG_STATE_HOME/lotan (else ~/.local/state/...).
//
// An absent tree is skipped. Preview is read-only. Apply refuses, before it
// changes anything, when any tree or entry in it is a symbolic link (every
// open is O_NOFOLLOW), a special file, foreign-owned or a mount point; when a
// destination already exists; or when another process holds a lock of the
// private home (usage.lock, hub-server.lock, or a repository's conductor
// loop.lock / scheduler.lock): every running loop and hub server must be
// stopped first. The locks stay held for the whole transaction:
//
//	intent -> staged -> originals-held -> committed
//
// The journal ($XDG_STATE_HOME/lotan-home-migration.json, outside every tree
// it moves) records each tree's identity before anything moves. Each tree is
// copied into a sibling stage (.lotan-migrate-stage-<tx>), the original is
// renamed aside to <name>.pre-lotan-backup-<tx>, and the stage is promoted to
// the destination, every rename a no-replace rename within one directory.
// Originals are never modified or deleted. An interrupted Apply resumes from
// the journal. Rollback parks the new trees under <name>.rolled-back-<tx>
// (never deleting them) and renames the originals back:
//
//	rollback-intent -> new-tree-parked -> rolled-back
//
// The package is Expand-only: it goes away with the legacy ~/.shachar
// fallback.
package homemigration

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Schema identifies the JSON document a migrate-home command emits from a Plan or Result.
const Schema = "lotan.migrate-home/v1"

// Tree names.
const (
	treeHome   = "home"
	treeConfig = "config"
	treeState  = "state"
)

// otlpFileName is the user OTLP config file at the top of the config tree.
const otlpFileName = "otlp.env"

// Refusals. Each is wrapped with the paths involved; errors.Is selects the class. A symbolic link
// or unsafe object is refused with fspath.ErrUnsafePrivatePath.
var (
	ErrLocksHeld         = errors.New("homemigration: a scheduler loop or hub server is running; stop every loop and hub server first")
	ErrDestinationExists = errors.New("homemigration: the destination already exists")
	ErrNothingToMigrate  = errors.New("homemigration: there is no legacy shachar tree to migrate")
	ErrAlreadyMigrated   = errors.New("homemigration: the home is already migrated")
	ErrNothingToRollBack = errors.New("homemigration: there is no migration to roll back")
	ErrRecoveryBlocked   = errors.New("homemigration: the journal and the disk disagree; nothing more was moved")
)

var errNoReplaceUnsupported = errors.New("homemigration: this platform or filesystem has no no-replace rename, so the migration cannot guarantee it never replaces data; nothing was moved")

// Options locates the trees. Every path must be absolute and clean; DefaultOptions resolves them
// for this user.
type Options struct {
	// Home is the canonical user home holding .shachar / .lotan.
	Home string
	// ConfigHome is the XDG config base holding shachar / lotan.
	ConfigHome string
	// StateHome is the XDG state base holding shachar / lotan and the journal.
	StateHome string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// DefaultOptions resolves this user's trees: the home as fspath sees it, an absolute
// XDG_CONFIG_HOME / XDG_STATE_HOME verbatim (else ~/.config and ~/.local/state), each with
// symlinks in its existing prefix resolved. A nil getenv reads nothing.
func DefaultOptions(getenv func(string) string) (Options, error) {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	home, ok := fspath.ExpandUser("~")
	if !ok || !filepath.IsAbs(home) {
		return Options{}, errors.New("homemigration: the user's home directory is unavailable or not absolute")
	}
	base := func(env, fallback string) (string, error) {
		p := getenv(env)
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, fallback)
		}
		return fspath.ResolvePrefix(filepath.Clean(p))
	}
	var o Options
	var err error
	if o.Home, err = fspath.ResolvePrefix(home); err != nil {
		return Options{}, err
	}
	if o.ConfigHome, err = base("XDG_CONFIG_HOME", ".config"); err != nil {
		return Options{}, err
	}
	if o.StateHome, err = base("XDG_STATE_HOME", filepath.Join(".local", "state")); err != nil {
		return Options{}, err
	}
	return o, nil
}

func (o Options) normalized() (Options, error) {
	for _, p := range []string{o.Home, o.ConfigHome, o.StateHome} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return o, fmt.Errorf("homemigration: %q is not an absolute, clean path", p)
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o, nil
}

// treeSpec is one tree: from and to are sibling names inside parent.
type treeSpec struct {
	name, parent, from, to string
}

func (o Options) specs() []treeSpec {
	return []treeSpec{
		{treeHome, o.Home, fspath.LegacyAppDirName, fspath.AppDirName},
		{treeConfig, o.ConfigHome, telemetry.LegacyXDGAppDir, telemetry.XDGAppDir},
		{treeState, o.StateHome, telemetry.LegacyXDGAppDir, telemetry.XDGAppDir},
	}
}

func (o Options) spec(name string) treeSpec {
	for _, s := range o.specs() {
		if s.name == name {
			return s
		}
	}
	return treeSpec{}
}

// TreePlan is one tree as Preview found it.
type TreePlan struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Present     bool   `json:"present"`
	Files       int    `json:"files"`
	Dirs        int    `json:"dirs"`
	Bytes       int64  `json:"bytes"`
}

// Plan is Preview's read-only answer. Apply would refuse while Blockers is non-empty.
type Plan struct {
	Schema  string     `json:"schema"`
	Journal string     `json:"journal"`
	Trees   []TreePlan `json:"trees"`
	// Pending is the phase of an unfinished transaction's journal, "" when there is none.
	Pending  string   `json:"pending_phase,omitempty"`
	Blockers []string `json:"blockers,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// TreeResult is one tree a transaction moved.
type TreeResult struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	// Backup is where Apply holds the original; Parked is where Rollback moved the new tree.
	Backup string `json:"backup,omitempty"`
	Parked string `json:"parked,omitempty"`
}

// Result is what Apply or Rollback did.
type Result struct {
	Schema      string       `json:"schema"`
	Action      string       `json:"action"`
	Transaction string       `json:"transaction"`
	Phase       string       `json:"phase"`
	Trees       []TreeResult `json:"trees"`
	Warnings    []string     `json:"warnings,omitempty"`
}

// parents holds an open no-follow descriptor of each tree's parent directory, -1 when absent.
type parents map[string]int

func openParents(o Options) (parents, error) {
	p := parents{}
	for _, s := range o.specs() {
		fd, ok, err := openAbsDir(s.parent)
		if err != nil {
			p.close()
			return nil, err
		}
		if !ok {
			fd = -1
		}
		p[s.name] = fd
	}
	return p, nil
}

func (p parents) close() {
	for _, fd := range p {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

// lockHomes takes every lock of both private homes (the legacy and the new one). A lock another
// process holds is an ErrLocksHeld naming each such path.
func lockHomes(o Options, p parents, locks *heldLocks) error {
	fd := p[treeHome]
	if fd < 0 {
		return nil
	}
	var held []string
	for _, name := range []string{fspath.LegacyAppDirName, fspath.AppDirName} {
		h, err := locks.lockTree(fd, name, filepath.Join(o.Home, name))
		held = append(held, h...)
		if err != nil {
			return err
		}
	}
	if len(held) > 0 {
		return fmt.Errorf("%w: held: %v", ErrLocksHeld, held)
	}
	return nil
}

// inspect examines one tree for Apply: present=false when it does not exist. It refuses a source
// that is a link, not a directory, foreign-owned or a mount point, any unsafe entry below it,
// and an existing destination. It changes nothing.
func inspect(s treeSpec, parentFd int) (w *walker, src ident, present bool, err error) {
	if parentFd < 0 {
		return nil, ident{}, false, nil
	}
	display := filepath.Join(s.parent, s.from)
	st, ok, err := lstatAt(parentFd, s.from)
	if err != nil || !ok {
		return nil, ident{}, false, err
	}
	var parentSt unix.Stat_t
	if err := unix.Fstat(parentFd, &parentSt); err != nil {
		return nil, ident{}, false, err
	}
	switch {
	case uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK:
		return nil, ident{}, true, unsafePath(display, "a symbolic link")
	case uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR:
		return nil, ident{}, true, unsafePath(display, "not a directory")
	case int(st.Uid) != ownerUID():
		return nil, ident{}, true, unsafePath(display, "owned by another user")
	case st.Dev != parentSt.Dev:
		return nil, ident{}, true, fmt.Errorf("homemigration: %s is a mount point; it cannot be renamed in place", display)
	}
	if _, exists, err := lstatAt(parentFd, s.to); err != nil {
		return nil, ident{}, true, err
	} else if exists {
		return nil, ident{}, true, fmt.Errorf("%w: %s", ErrDestinationExists, filepath.Join(s.parent, s.to))
	}
	fd, err := openDirAt(parentFd, s.from)
	if err != nil {
		return nil, ident{}, true, fmt.Errorf("homemigration: open %s: %w", display, err)
	}
	defer func() { _ = unix.Close(fd) }()
	w = &walker{tree: s.name, display: display, dev: uint64(st.Dev)} //nolint:unconvert // Dev is int32 on darwin
	if err := w.walk(fd, "", -1); err != nil {
		return nil, ident{}, true, err
	}
	return w, identOf(&st), true, nil
}

// Preview reports what Apply would do and every reason it would refuse. It moves, creates and
// rewrites nothing; it only probes the locks (taking and at once releasing each free one).
func Preview(o Options) (Plan, error) {
	o, err := o.normalized()
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Schema: Schema, Journal: filepath.Join(o.StateHome, JournalName)}
	j, err := readJournal(o)
	switch {
	case errors.Is(err, errNoJournal):
	case err != nil:
		plan.Blockers = append(plan.Blockers, err.Error())
	case j.Phase == PhaseCommitted:
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("%v (transaction %s)", ErrAlreadyMigrated, j.Transaction))
	case j.Phase != PhaseRolledBack:
		plan.Pending = j.Phase
		plan.Blockers = append(plan.Blockers, fmt.Sprintf("transaction %s stopped at %s; apply resumes it, rollback undoes it", j.Transaction, j.Phase))
	}
	p, err := openParents(o)
	if err != nil {
		return plan, err
	}
	defer p.close()
	locks := &heldLocks{}
	if err := lockHomes(o, p, locks); err != nil {
		plan.Blockers = append(plan.Blockers, err.Error())
	}
	locks.release()
	present := false
	for _, s := range o.specs() {
		tp := TreePlan{Name: s.name, Source: filepath.Join(s.parent, s.from), Destination: filepath.Join(s.parent, s.to)}
		w, _, ok, err := inspect(s, p[s.name])
		tp.Present = ok
		present = present || ok
		if err != nil {
			plan.Blockers = append(plan.Blockers, err.Error())
		}
		if w != nil {
			tp.Files, tp.Dirs, tp.Bytes = w.files, w.dirs, w.bytes
			plan.Warnings = append(plan.Warnings, w.warnings...)
		}
		plan.Trees = append(plan.Trees, tp)
	}
	if !present && plan.Pending == "" {
		plan.Blockers = append(plan.Blockers, ErrNothingToMigrate.Error())
	}
	return plan, nil
}

// Apply runs (or resumes) the migration transaction; see the package doc.
func Apply(o Options) (Result, error) {
	o, err := o.normalized()
	if err != nil {
		return Result{}, err
	}
	j, err := readJournal(o)
	switch {
	case errors.Is(err, errNoJournal):
		j = nil
	case err != nil:
		return Result{}, err
	case j.Phase == PhaseCommitted:
		return Result{}, fmt.Errorf("%w (transaction %s); roll it back to undo it", ErrAlreadyMigrated, j.Transaction)
	case j.Phase == PhaseRollbackIntent, j.Phase == PhaseNewTreeParked:
		return Result{}, fmt.Errorf("%w: the rollback of transaction %s was interrupted; run the rollback again", ErrRecoveryBlocked, j.Transaction)
	case j.Phase == PhaseRolledBack:
		j = nil
	}
	p, err := openParents(o)
	if err != nil {
		return Result{}, err
	}
	defer p.close()
	locks := &heldLocks{}
	defer locks.release()
	if err := lockHomes(o, p, locks); err != nil {
		return Result{}, err
	}
	if j == nil {
		if j, err = begin(o, p); err != nil {
			return Result{}, err
		}
	}
	var warnings []string
	if j.Phase == PhaseIntent || j.Phase == PhaseStaged {
		// A staged copy from an interrupted run may predate later writes: stage again.
		if warnings, err = stage(o, j, p); err != nil {
			return Result{}, err
		}
		if err := j.write(o, PhaseStaged, o.Now()); err != nil {
			return Result{}, err
		}
	}
	if j.Phase == PhaseStaged {
		if err := holdOriginals(j, p); err != nil {
			return Result{}, err
		}
		if err := j.write(o, PhaseOriginalsHeld, o.Now()); err != nil {
			return Result{}, err
		}
	}
	if err := promote(j, p); err != nil {
		return Result{}, err
	}
	if err := j.write(o, PhaseCommitted, o.Now()); err != nil {
		return Result{}, err
	}
	res := Result{Schema: Schema, Action: "apply", Transaction: j.Transaction, Phase: j.Phase, Warnings: warnings}
	for _, t := range j.Trees {
		res.Trees = append(res.Trees, TreeResult{
			Name: t.Name, Source: filepath.Join(t.Parent, t.From), Destination: filepath.Join(t.Parent, t.To),
			Backup: filepath.Join(t.Parent, backupName(t.From, j.Transaction)),
		})
	}
	return res, nil
}

// begin inspects every tree and records the intent journal. Nothing has moved when it fails.
func begin(o Options, p parents) (*journal, error) {
	now := o.Now()
	tx, err := newTransaction(now)
	if err != nil {
		return nil, err
	}
	j := &journal{Kind: journalKind, Version: journalVersion, Transaction: tx}
	for _, s := range o.specs() {
		_, src, present, err := inspect(s, p[s.name])
		if err != nil {
			return nil, err
		}
		if present {
			j.Trees = append(j.Trees, journalTree{Name: s.name, Parent: s.parent, From: s.from, To: s.to, Source: src})
		}
	}
	if len(j.Trees) == 0 {
		return nil, ErrNothingToMigrate
	}
	if err := j.write(o, PhaseIntent, now); err != nil {
		return nil, err
	}
	return j, nil
}

// stage copies every recorded tree into its sibling stage, replacing a stage an interrupted run
// left, and records each stage's identity.
func stage(o Options, j *journal, p parents) ([]string, error) {
	var warnings []string
	name := stageName(j.Transaction)
	for i := range j.Trees {
		t := &j.Trees[i]
		s := o.spec(t.Name)
		pfd := p[t.Name]
		display := filepath.Join(t.Parent, t.From)
		if pfd < 0 {
			return nil, fmt.Errorf("%w: %s is gone", ErrRecoveryBlocked, t.Parent)
		}
		if _, ok, err := lstatAt(pfd, name); err != nil {
			return nil, err
		} else if ok {
			if err := removeOwnTree(pfd, name, ident{}); err != nil {
				return nil, fmt.Errorf("homemigration: cannot clear the earlier stage in %s: %w", t.Parent, err)
			}
		}
		w, src, present, err := inspect(s, pfd)
		if err != nil {
			return nil, err
		}
		if !present || src != t.Source {
			return nil, fmt.Errorf("%w: %s is not the tree the journal recorded", ErrRecoveryBlocked, display)
		}
		if err := unix.Mkdirat(pfd, name, 0o700); err != nil {
			return nil, fmt.Errorf("homemigration: create the stage in %s: %w", t.Parent, err)
		}
		werr := copyInto(pfd, t.From, name, w)
		if werr == nil {
			t.Stage, _, werr = identAt(pfd, name)
		}
		if werr == nil {
			werr = unix.Fsync(pfd)
		}
		if werr != nil {
			_ = removeOwnTree(pfd, name, ident{})
			return nil, werr
		}
		warnings = append(warnings, w.warnings...)
	}
	return warnings, nil
}

// copyInto copies the tree from (inside pfd) into the new stage directory, giving the stage the
// source's permission bits.
func copyInto(pfd int, from, stage string, w *walker) error {
	src, err := openDirAt(pfd, from)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(src) }()
	dst, err := openDirAt(pfd, stage)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dst) }()
	cw := &walker{tree: w.tree, display: w.display, dev: w.dev}
	if err := cw.walk(src, "", dst); err != nil {
		return err
	}
	w.warnings = cw.warnings
	var st unix.Stat_t
	if err := unix.Fstat(src, &st); err != nil {
		return err
	}
	if err := unix.Fchmod(dst, uint32(st.Mode)&0o777); err != nil {
		return err
	}
	return unix.Fsync(dst)
}

// holdOriginals renames each original aside to its backup name. A tree already there (a resumed
// run) is accepted only when its identity is the recorded one.
func holdOriginals(j *journal, p parents) error {
	for _, t := range j.Trees {
		pfd := p[t.Name]
		backup := backupName(t.From, j.Transaction)
		if id, ok, err := identAt(pfd, t.From); err != nil {
			return err
		} else if ok && id == t.Source {
			if err := renameNoReplace(pfd, t.From, backup); err != nil {
				return fmt.Errorf("homemigration: move %s aside: %w", filepath.Join(t.Parent, t.From), err)
			}
		} else if id, ok, err := identAt(pfd, backup); err != nil || !ok || id != t.Source {
			return fmt.Errorf("%w: %s is neither in place nor held as %s", ErrRecoveryBlocked, filepath.Join(t.Parent, t.From), backup)
		}
		if err := unix.Fsync(pfd); err != nil {
			return err
		}
	}
	return nil
}

// promote renames each stage to its destination with a no-replace rename. A destination that is
// already the recorded stage (a resumed run) is accepted; anything else there is refused.
func promote(j *journal, p parents) error {
	name := stageName(j.Transaction)
	for _, t := range j.Trees {
		pfd := p[t.Name]
		dest := filepath.Join(t.Parent, t.To)
		if id, ok, err := identAt(pfd, t.To); err != nil {
			return err
		} else if ok {
			if id == t.Stage {
				continue
			}
			return fmt.Errorf("%w: %s (created while the originals were held?); roll back, remove it, and apply again", ErrDestinationExists, dest)
		}
		if id, ok, err := identAt(pfd, name); err != nil || !ok || id != t.Stage {
			return fmt.Errorf("%w: the stage for %s is missing", ErrRecoveryBlocked, dest)
		}
		if err := renameNoReplace(pfd, name, t.To); err != nil {
			return fmt.Errorf("homemigration: promote the stage to %s: %w", dest, err)
		}
		if err := unix.Fsync(pfd); err != nil {
			return err
		}
	}
	return nil
}
