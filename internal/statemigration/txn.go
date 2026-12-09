// The forward transaction: reserve, stage, set the originals aside, commit.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// probeNames are the empty directories the no-replace capability probe creates for one
// repository. ~/.shachar/repos is shared by every repository while the migration lock is per
// repository, so the names carry the repository key and a probe only ever touches its own.
func probeNames(repoKey string) (a, b string) {
	prefix := ".noreplace-probe-" + repoKey + "-"
	return prefix + "a", prefix + "b"
}

// txn holds the verified directory descriptors one Apply works through.
type txn struct {
	p         *Preview
	j         *journal
	store     journalStore
	migFd     int // ~/.shachar/migrations
	reposFd   int // the stage/RepoDir parent
	rootFd    int // the source worktree root
	recParent int // <common>/shachar-state-recovery, -1 until opened
}

func openTxn(p *Preview) (*txn, error) {
	t := &txn{p: p, j: p.journal, migFd: -1, reposFd: -1, rootFd: -1, recParent: -1}
	mig, err := fspath.OpenPrivateDir(p.Layout.MigrationDir, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.Layout.MigrationDir, err)
	}
	t.migFd, err = unix.Dup(int(mig.Fd()))
	_ = mig.Close()
	if err != nil {
		return nil, err
	}
	t.store = journalStore{dirFd: t.migFd, name: journalName(p.Layout)}
	repos, err := fspath.OpenPrivateDir(p.StageParent, true)
	if err != nil {
		t.close()
		return nil, fmt.Errorf("%s: %w", p.StageParent, err)
	}
	t.reposFd, err = unix.Dup(int(repos.Fd()))
	_ = repos.Close()
	if err != nil {
		t.close()
		return nil, err
	}
	if t.rootFd, err = openAbsDir(p.SourceRoot); err != nil {
		t.close()
		return nil, fmt.Errorf("cannot open the worktree root: %w", err)
	}
	if _, err := requireTrustedDir(t.rootFd, p.SourceRoot, false); err != nil {
		t.close()
		return nil, err
	}
	return t, nil
}

func (t *txn) close() {
	for _, fd := range []int{t.migFd, t.reposFd, t.rootFd, t.recParent} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

func fdIdent(fd int) (ident, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return ident{}, err
	}
	return identOf(&st), nil
}

// openRecoveryParent opens (creating when create is set) the private recovery container in the
// Git common directory.
func (t *txn) openRecoveryParent(create bool) error {
	if t.recParent >= 0 {
		return nil
	}
	common, err := openAbsDir(t.p.Layout.GitCommonDir)
	if err != nil {
		return fmt.Errorf("cannot open the Git common directory: %w", err)
	}
	defer func() { _ = unix.Close(common) }()
	if _, err := requireTrustedDir(common, t.p.Layout.GitCommonDir, false); err != nil {
		return err
	}
	if create {
		t.recParent, err = ensurePrivateDirAt(common, recoveryContainerName, t.p.RecoveryDir)
		return err
	}
	fd, err := openDirAt(common, recoveryContainerName)
	if err != nil {
		return blocked("the recovery directory %s cannot be opened: %v", t.p.RecoveryDir, err)
	}
	if _, err := requireTrustedDir(fd, t.p.RecoveryDir, true); err != nil {
		_ = unix.Close(fd)
		return err
	}
	t.recParent = fd
	return nil
}

// openRecovery opens this transaction's recovery directory; ok=false when it does not exist.
func (t *txn) openRecovery() (fd int, ok bool, err error) {
	if err := t.openRecoveryParent(false); err != nil {
		return -1, false, err
	}
	id, exists, err := identAt(t.recParent, t.j.recoveryName())
	if err != nil {
		return -1, false, err
	}
	if !exists {
		return -1, false, nil
	}
	if !t.j.Recovery.zero() && id != t.j.Recovery {
		return -1, false, blocked("%s is not the recovery directory this transaction created", t.recoveryPath())
	}
	fd, err = openDirAt(t.recParent, t.j.recoveryName())
	if err != nil {
		return -1, false, blocked("the recovery directory %s cannot be opened: %v", t.recoveryPath(), err)
	}
	return fd, true, nil
}

func (t *txn) recoveryPath() string { return filepath.Join(t.p.RecoveryDir, t.j.recoveryName()) }
func (t *txn) heldPath() string     { return filepath.Join(t.recoveryPath(), recoveredName) }
func (t *txn) stagePath() string    { return filepath.Join(t.p.StageParent, t.j.stageName()) }

// verifyAnchors checks that the directories the journal recorded are the ones opened now.
func (t *txn) verifyAnchors() error {
	rootID, err := fdIdent(t.rootFd)
	if err != nil {
		return err
	}
	reposID, err := fdIdent(t.reposFd)
	if err != nil {
		return err
	}
	if rootID != t.j.SourceParent {
		return blocked("the worktree root %s is not the directory the journal recorded", t.p.SourceRoot)
	}
	if reposID != t.j.DestinationParent {
		return blocked("%s is not the directory the journal recorded", t.p.StageParent)
	}
	if !t.j.RecoveryParent.zero() {
		if err := t.openRecoveryParent(false); err != nil {
			return err
		}
		recID, err := fdIdent(t.recParent)
		if err != nil {
			return err
		}
		if recID != t.j.RecoveryParent {
			return blocked("%s is not the directory the journal recorded", t.p.RecoveryDir)
		}
	}
	return nil
}

// begin writes the intent journal for a new transaction, keeping a previous terminal record.
func (t *txn) begin() error {
	if t.j != nil {
		if err := t.store.archive(t.j); err != nil {
			return err
		}
		if err := fault("archived"); err != nil {
			return err
		}
	}
	tx, err := newTransaction()
	if err != nil {
		return err
	}
	l := t.p.Layout
	src, ok, err := identAt(t.rootFd, config.LocalConfigRelDir)
	if err != nil || !ok {
		return ErrChanged
	}
	rootID, err := fdIdent(t.rootFd)
	if err != nil {
		return err
	}
	reposID, err := fdIdent(t.reposFd)
	if err != nil {
		return err
	}
	j := &journal{
		Phase: phaseIntent, Transaction: tx, RepoKey: l.RepoKey, GitCommonDir: l.GitCommonDir,
		SourceRoot: l.RepoRoot, RepoDir: l.RepoDir, HasConfig: t.p.HasConfig,
		Source: src, SourceParent: rootID, DestinationParent: reposID,
	}
	if t.p.EmptyDestination {
		id, ok, err := identAt(t.reposFd, filepath.Base(l.RepoDir))
		if err != nil || !ok {
			return ErrChanged
		}
		j.EmptyDestination = id
	}
	t.j = j
	if err := t.store.write(j); err != nil {
		return err
	}
	return fault(phaseIntent)
}

// migrate drives the forward transaction from wherever the journal stands.
func (t *txn) migrate(p *Preview) error {
	if err := t.probeFilesystems(); err != nil {
		return err
	}
	if t.j == nil || t.j.Phase == phaseRolledBack || t.j.Phase == phaseAborted {
		if err := t.begin(); err != nil {
			return err
		}
	} else if err := t.verifyAnchors(); err != nil {
		return err
	}
	for {
		var err error
		switch t.j.Phase {
		case phaseIntent, phaseStaged:
			err = t.stageAndSetAside(p)
		case phaseOriginalsHeld:
			err = t.commit()
		case phaseCommitted:
			return nil
		default:
			return blocked("the journal is in phase %q, which a migration cannot continue", t.j.Phase)
		}
		if err != nil {
			return err
		}
	}
}

// originalsLocation reports where the original .scheduler is: in place, set aside in recovery,
// or neither (blocked).
func (t *txn) originalsLocation() (inPlace, held bool, err error) {
	srcID, srcOK, err := identAt(t.rootFd, config.LocalConfigRelDir)
	if err != nil {
		return false, false, err
	}
	var heldID ident
	heldOK := false
	if !t.j.RecoveryParent.zero() {
		recFd, ok, err := t.openRecovery()
		if err != nil {
			return false, false, err
		}
		if ok {
			heldID, heldOK, err = identAt(recFd, recoveredName)
			_ = unix.Close(recFd)
			if err != nil {
				return false, false, err
			}
		}
	}
	switch {
	case srcOK && srcID == t.j.Source && !heldOK:
		return true, false, nil
	case !srcOK && heldOK && heldID == t.j.Source:
		return false, true, nil
	case srcOK && heldOK:
		return false, false, blocked("both %s and %s exist", filepath.Join(t.p.SourceRoot, config.LocalConfigRelDir), t.heldPath())
	case srcOK:
		return false, false, blocked("%s is not the directory the journal recorded", filepath.Join(t.p.SourceRoot, config.LocalConfigRelDir))
	case heldOK:
		return false, false, blocked("%s is not the original the journal recorded", t.heldPath())
	}
	return false, false, blocked("the original .scheduler is neither at %s nor at %s", t.p.SourceRoot, t.heldPath())
}

// stageAndSetAside (re)stages the legacy tree and renames the originals into recovery.
func (t *txn) stageAndSetAside(p *Preview) error {
	inPlace, held, err := t.originalsLocation()
	if err != nil {
		return err
	}
	if held {
		// The rename happened and the journal did not catch up.
		if t.j.Phase != phaseStaged {
			return blocked("the originals were set aside before the journal recorded a complete stage")
		}
		t.j.Phase = phaseOriginalsHeld
		return t.store.write(t.j)
	}
	if !inPlace || p.manifest == nil {
		return ErrChanged
	}
	if err := t.reserve(); err != nil {
		return err
	}
	stageFd, err := openDirAt(t.reposFd, t.j.stageName())
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(stageFd) }()
	rootFd, srcFd, err := openSource(t.p.SourceRoot)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(rootFd); _ = unix.Close(srcFd) }()
	if id, err := fdIdent(srcFd); err != nil || id != t.j.Source {
		return ErrChanged
	}
	c := &copier{m: p.manifest, source: p.Source}
	if err := c.stageTree(srcFd, stageFd); err != nil {
		return err
	}
	if err := unix.Fsync(t.reposFd); err != nil {
		return err
	}
	if err := fault("copied"); err != nil {
		return err
	}
	// Revalidate: the tree must still be exactly what was previewed and copied.
	again, err := scanTree(srcFd, p.Source)
	if err != nil {
		return err
	}
	if again.fingerprint() != p.manifest.fingerprint() {
		return errSourceChanged
	}
	t.j.Phase = phaseStaged
	if err := t.store.write(t.j); err != nil {
		return err
	}
	if err := fault(phaseStaged); err != nil {
		return err
	}
	return t.setAside()
}

// reserve creates this transaction's stage and recovery directories (removing only a stage this
// transaction recorded, or an empty unrecorded one), records their identities, and proves the
// no-replace rename works on both filesystems before anything original moves.
func (t *txn) reserve() error {
	if err := t.clearStage(); err != nil {
		return err
	}
	stageID, err := mkdirPrivateAt(t.reposFd, t.j.stageName())
	if err != nil {
		return fmt.Errorf("%s: cannot create the staging directory: %w", t.stagePath(), err)
	}
	if err := t.openRecoveryParent(true); err != nil {
		return err
	}
	recParentID, err := fdIdent(t.recParent)
	if err != nil {
		return err
	}
	if !t.j.RecoveryParent.zero() && recParentID != t.j.RecoveryParent {
		return blocked("%s is not the directory the journal recorded", t.p.RecoveryDir)
	}
	recID, err := t.reserveRecovery()
	if err != nil {
		return err
	}
	t.j.Stage, t.j.RecoveryParent, t.j.Recovery = stageID, recParentID, recID
	t.j.Phase = phaseIntent
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault("reserved")
}

// probeFilesystems proves, with throwaway directories that are removed again, that both
// filesystems the transaction renames on honour a no-replace rename, before any journal is
// written or anything is reserved.
func (t *txn) probeFilesystems() error {
	if err := fault("probe"); err != nil {
		return err
	}
	if err := probeNoReplace(t.reposFd, t.p.Layout.RepoKey); err != nil {
		return fmt.Errorf("%s: %w", t.p.StageParent, err)
	}
	common, err := openAbsDir(t.p.Layout.GitCommonDir)
	if err != nil {
		return fmt.Errorf("cannot open the Git common directory: %w", err)
	}
	defer func() { _ = unix.Close(common) }()
	if err := probeNoReplace(common, t.p.Layout.RepoKey); err != nil {
		return fmt.Errorf("%s: %w", t.p.Layout.GitCommonDir, err)
	}
	return nil
}

// clearStage removes a stage left by an earlier attempt of this transaction: the recorded one, or
// an empty one created before its identity could be recorded. Anything else is blocked.
func (t *txn) clearStage() error {
	name := t.j.stageName()
	id, ok, err := identAt(t.reposFd, name)
	if err != nil || !ok {
		return err
	}
	if !t.j.Stage.zero() && id == t.j.Stage {
		return removeOwnTree(t.reposFd, name, id)
	}
	empty, _, err := dirEmptyAt(t.reposFd, name, id)
	if err != nil || !empty {
		return blocked("%s exists but is not the staging directory the journal recorded", t.stagePath())
	}
	return unix.Unlinkat(t.reposFd, name, unix.AT_REMOVEDIR)
}

// reserveRecovery creates the transaction's recovery directory, or reuses its own empty one.
func (t *txn) reserveRecovery() (ident, error) {
	name := t.j.recoveryName()
	id, ok, err := identAt(t.recParent, name)
	if err != nil {
		return ident{}, err
	}
	if !ok {
		return mkdirPrivateAt(t.recParent, name)
	}
	if !t.j.Recovery.zero() && id != t.j.Recovery {
		return ident{}, blocked("%s is not the recovery directory the journal recorded", t.recoveryPath())
	}
	fd, err := openDirAt(t.recParent, name)
	if err != nil {
		return ident{}, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := removeProbes(fd, t.p.Layout.RepoKey); err != nil {
		return ident{}, err
	}
	names, err := listNames(fd)
	if err != nil {
		return ident{}, err
	}
	if len(names) > 0 {
		return ident{}, blocked("%s is not empty", t.recoveryPath())
	}
	return id, nil
}

// probeNoReplace proves the directory's filesystem honours a no-replace rename.
func probeNoReplace(dirFd int, repoKey string) error {
	if err := removeProbes(dirFd, repoKey); err != nil {
		return err
	}
	a, b := probeNames(repoKey)
	if err := unix.Mkdirat(dirFd, a, 0o700); err != nil {
		return err
	}
	err := renameNoReplace(dirFd, a, dirFd, b)
	if err != nil {
		_ = unix.Unlinkat(dirFd, a, unix.AT_REMOVEDIR)
		return err
	}
	return unix.Unlinkat(dirFd, b, unix.AT_REMOVEDIR)
}

// removeProbes removes this repository's empty probe directories a stopped run left behind;
// another repository's probes are never touched.
func removeProbes(dirFd int, repoKey string) error {
	a, b := probeNames(repoKey)
	for _, name := range []string{a, b} {
		if err := unix.Unlinkat(dirFd, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("cannot remove the leftover probe %s: %w", name, err)
		}
	}
	return nil
}

// setAside renames the whole original .scheduler into the recovery directory.
func (t *txn) setAside() error {
	inPlace, _, err := t.originalsLocation()
	if err != nil {
		return err
	}
	if !inPlace {
		return ErrChanged
	}
	recFd, ok, err := t.openRecovery()
	if err != nil {
		return err
	}
	if !ok {
		return blocked("the recovery directory %s vanished", t.recoveryPath())
	}
	defer func() { _ = unix.Close(recFd) }()
	if err := renameNoReplace(t.rootFd, config.LocalConfigRelDir, recFd, recoveredName); err != nil {
		return fmt.Errorf("cannot set the original %s aside: %w", filepath.Join(t.p.SourceRoot, config.LocalConfigRelDir), err)
	}
	if err := requireMoved(recFd, recoveredName, t.j.Source, t.heldPath()); err != nil {
		return err
	}
	if err := fault("originals-moved"); err != nil {
		return err
	}
	if err := syncAll(t.rootFd, recFd, t.recParent); err != nil {
		return err
	}
	t.j.Phase = phaseOriginalsHeld
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault(phaseOriginalsHeld)
}

// commit renames the stage to RepoDir without replacing anything.
func (t *txn) commit() error {
	if _, held, err := t.originalsLocation(); err != nil {
		return err
	} else if !held {
		return blocked("the journal says the originals are set aside, but %s does not hold them", t.heldPath())
	}
	dest := filepath.Base(t.p.Layout.RepoDir)
	stageID, stageOK, err := identAt(t.reposFd, t.j.stageName())
	if err != nil {
		return err
	}
	destID, destOK, err := identAt(t.reposFd, dest)
	if err != nil {
		return err
	}
	if !stageOK && destOK && destID == t.j.Stage {
		// Committed by a run that stopped before its journal caught up.
		return t.markCommitted()
	}
	if !stageOK || stageID != t.j.Stage {
		return blocked("the staging directory %s is not the one the journal recorded", t.stagePath())
	}
	if destOK {
		if t.j.EmptyDestination.zero() || destID != t.j.EmptyDestination {
			return blocked("%s appeared while the transaction was in progress", t.p.Layout.RepoDir)
		}
		empty, _, err := dirEmptyAt(t.reposFd, dest, t.j.EmptyDestination)
		if err != nil || !empty {
			return blocked("%s is no longer the empty directory the transaction approved", t.p.Layout.RepoDir)
		}
		if err := unix.Unlinkat(t.reposFd, dest, unix.AT_REMOVEDIR); err != nil {
			return blocked("cannot remove the approved empty %s: %v", t.p.Layout.RepoDir, err)
		}
		if err := fault("destination-cleared"); err != nil {
			return err
		}
	}
	if err := renameNoReplace(t.reposFd, t.j.stageName(), t.reposFd, dest); err != nil {
		return fmt.Errorf("cannot commit %s: %w", t.p.Layout.RepoDir, err)
	}
	if err := requireMoved(t.reposFd, dest, t.j.Stage, t.p.Layout.RepoDir); err != nil {
		return err
	}
	if err := fault("commit-moved"); err != nil {
		return err
	}
	return t.markCommitted()
}

func (t *txn) markCommitted() error {
	if err := unix.Fsync(t.reposFd); err != nil {
		return err
	}
	t.j.Phase = phaseCommitted
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault(phaseCommitted)
}

// requireMoved confirms that the object a no-replace rename just landed at name is the one the
// journal expected; a same-user swap in the window between the check and the rename is a blocked
// recovery, not a success.
func requireMoved(dirFd int, name string, want ident, display string) error {
	got, ok, err := identAt(dirFd, name)
	if err != nil {
		return err
	}
	if !ok || got != want {
		return &BlockedError{Reason: fmt.Sprintf("%s is not the object the journal expected after it was moved there", display), Moved: true}
	}
	return nil
}

func syncAll(fds ...int) error {
	var errsOut []error
	for _, fd := range fds {
		if fd >= 0 {
			if err := unix.Fsync(fd); err != nil {
				errsOut = append(errsOut, err)
			}
		}
	}
	return errors.Join(errsOut...)
}
