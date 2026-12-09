// Rollback: park the new tree under a distinct private name and rename the
// original .scheduler back, never replacing anything.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// Where the new tree was when a rollback started.
const (
	parkFromRepo  = "repo"
	parkFromStage = "stage"
)

// ParkedPath is where a rollback keeps (or will keep) the new tree; "" when there is none.
func (p *Preview) ParkedPath() string {
	if p.journal == nil || p.journal.Rollback == nil {
		return ""
	}
	return filepath.Join(p.StageParent, p.journal.parkedName())
}

// RecoveryPath is the transaction's kept original; "" without a transaction.
func (p *Preview) RecoveryPath() string {
	if p.journal == nil {
		return ""
	}
	return filepath.Join(p.RecoveryDir, p.journal.recoveryName(), recoveredName)
}

func planRollback(l config.Layout) (*Preview, error) {
	p := basePreview(l, Rollback)
	if err := requireGitLayout(l); err != nil {
		return nil, err
	}
	j, err := loadJournal(l)
	if err != nil {
		return nil, err
	}
	if j == nil {
		return nil, fmt.Errorf("there is no migration journal for this repository (%s); nothing to roll back", p.JournalPath)
	}
	p.journal = j
	p.Phase = j.Phase
	if j.Phase == phaseRolledBack || j.Phase == phaseAborted {
		p.Done, p.DoneReason = true, "this repository's migration was already rolled back"
		p.fingerprint = "done:" + j.Transaction
		return p, nil
	}
	if j.SourceRoot != l.RepoRoot {
		return nil, fmt.Errorf("the migration (journal %s) was made from %s; run the rollback from that worktree", p.JournalPath, j.SourceRoot)
	}
	legacy, err := config.InspectLegacy(l)
	if err != nil {
		return nil, err
	}
	p.legacy = legacy
	_, srcErr := os.Lstat(p.Source)
	p.SourcePresent = srcErr == nil
	if !p.SourcePresent && !errors.Is(srcErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%s: cannot examine: %w", p.Source, srcErr)
	}
	if p.SourcePresent && !sameIdent(p.Source, j.Source) {
		return nil, fmt.Errorf("%s exists again; a rollback never merges into or replaces it — move it aside by hand (it may be new state), then run the rollback again", p.Source)
	}
	p.HasConfig = j.HasConfig
	home, err := homeLayer(l)
	if err != nil {
		return nil, err
	}
	if home == nil {
		// Not committed: the legacy config is in place, held in recovery or staged.
		if home, err = journalConfigLayer(p, j); err != nil {
			return nil, err
		}
	}
	inputs, err := gatherStateInputs(l, legacy.Worktrees, home, "", "")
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

// sameIdent reports whether path (not followed) is the object with identity want.
func sameIdent(path string, want ident) bool {
	var st unix.Stat_t
	return unix.Lstat(path, &st) == nil && identOf(&st) == want
}

// homeLayer reads the home-local config, when present, for its state_dir.
func homeLayer(l config.Layout) (*layerSource, error) {
	f, err := fspath.OpenPrivateRegular(l.LocalConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: the home-local config is not trustworthy: %w", l.LocalConfigPath, err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxLayerBytes+1))
	if err != nil || len(data) > maxLayerBytes {
		return nil, fmt.Errorf("%s: cannot read the home-local config", l.LocalConfigPath)
	}
	return &layerSource{label: l.LocalConfigPath, data: data}, nil
}

// rollback drives the rollback from wherever the journal stands.
func (t *txn) rollback() error {
	if err := t.verifyAnchors(); err != nil {
		return err
	}
	for {
		var err error
		switch t.j.Phase {
		case phaseIntent, phaseStaged, phaseOriginalsHeld, phaseCommitted:
			err = t.beginRollback()
		case phaseRollbackIntent:
			err = t.park()
		case phaseNewTreeParked:
			err = t.restore()
		case phaseRolledBack:
			return nil
		default:
			return blocked("the journal is in phase %q, which a rollback cannot continue", t.j.Phase)
		}
		if err != nil {
			return err
		}
	}
}

// beginRollback attributes the new tree and the originals, then records the rollback intent.
func (t *txn) beginRollback() error {
	rec := &rollbackRecord{FromPhase: t.j.Phase}
	tx, err := newTransaction()
	if err != nil {
		return err
	}
	rec.Transaction = tx
	dest := filepath.Base(t.p.Layout.RepoDir)
	destID, destOK, err := identAt(t.reposFd, dest)
	if err != nil {
		return err
	}
	stageID, stageOK, err := identAt(t.reposFd, t.j.stageName())
	if err != nil {
		return err
	}
	switch {
	case !t.j.Stage.zero() && destOK && destID == t.j.Stage:
		rec.ParkFrom = parkFromRepo
	case t.j.Phase == phaseCommitted:
		return blocked("%s is not the tree this migration committed", t.p.Layout.RepoDir)
	case !t.j.Stage.zero() && stageOK && stageID == t.j.Stage:
		rec.ParkFrom = parkFromStage
	case stageOK:
		empty, _, err := dirEmptyAt(t.reposFd, t.j.stageName(), stageID)
		if err != nil || !empty {
			return blocked("%s exists but is not the staging directory the journal recorded", t.stagePath())
		}
		if err := unix.Unlinkat(t.reposFd, t.j.stageName(), unix.AT_REMOVEDIR); err != nil {
			return err
		}
	}
	inPlace, held, err := t.originalsLocation()
	if err != nil {
		return err
	}
	rec.Restore = held && !inPlace
	t.j.Rollback = rec
	t.j.Phase = phaseRollbackIntent
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault(phaseRollbackIntent)
}

// park renames the new tree to the rollback's distinct private name.
func (t *txn) park() error {
	rec := t.j.Rollback
	if rec.ParkFrom != "" {
		from := t.j.stageName()
		if rec.ParkFrom == parkFromRepo {
			from = filepath.Base(t.p.Layout.RepoDir)
		}
		parked := t.j.parkedName()
		fromID, fromOK, err := identAt(t.reposFd, from)
		if err != nil {
			return err
		}
		parkID, parkOK, err := identAt(t.reposFd, parked)
		if err != nil {
			return err
		}
		switch {
		case fromOK && fromID == t.j.Stage && !parkOK:
			if err := renameNoReplace(t.reposFd, from, t.reposFd, parked); err != nil {
				return fmt.Errorf("cannot park the new tree at %s: %w", filepath.Join(t.p.StageParent, parked), err)
			}
			if err := requireMoved(t.reposFd, parked, t.j.Stage, filepath.Join(t.p.StageParent, parked)); err != nil {
				return err
			}
			if err := fault("park-moved"); err != nil {
				return err
			}
			if err := unix.Fsync(t.reposFd); err != nil {
				return err
			}
		case !fromOK && parkOK && parkID == t.j.Stage:
			// Parked by a run that stopped before its journal caught up.
		default:
			return blocked("neither %s nor %s is the new tree the journal recorded", filepath.Join(t.p.StageParent, from), filepath.Join(t.p.StageParent, parked))
		}
	}
	t.j.Phase = phaseNewTreeParked
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault(phaseNewTreeParked)
}

// restore renames the original .scheduler back from recovery when the transaction had set it
// aside.
func (t *txn) restore() error {
	if t.j.Rollback.Restore {
		inPlace, held, err := t.originalsLocation()
		if err != nil {
			return err
		}
		if held {
			recFd, ok, err := t.openRecovery()
			if err != nil {
				return err
			}
			if !ok {
				return blocked("the recovery directory %s vanished", t.recoveryPath())
			}
			err = renameNoReplace(recFd, recoveredName, t.rootFd, config.LocalConfigRelDir)
			if err == nil {
				err = requireMoved(t.rootFd, config.LocalConfigRelDir, t.j.Source, filepath.Join(t.p.SourceRoot, config.LocalConfigRelDir))
			}
			if err == nil {
				err = fault("restore-moved")
				if err == nil {
					err = syncAll(recFd, t.rootFd)
				}
			} else {
				err = fmt.Errorf("cannot restore %s: %w", filepath.Join(t.p.SourceRoot, config.LocalConfigRelDir), err)
			}
			_ = unix.Close(recFd)
			if err != nil {
				return err
			}
		} else if !inPlace {
			return blocked("the original .scheduler is not where the journal says")
		}
	}
	t.j.Phase = phaseRolledBack
	if err := t.store.write(t.j); err != nil {
		return err
	}
	return fault(phaseRolledBack)
}
