// Rollback: park the new trees and put the originals back.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package homemigration

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Rollback undoes the journal's transaction from whatever forward phase it reached (or resumes an
// interrupted rollback). Under the same locks as Apply, every destination present is parked under
// <name>.rolled-back-<tx> — never deleted, so anything written to it since the migration is kept
// — any stage this transaction made is removed, and every original is renamed back from its
// backup.
func Rollback(o Options) (Result, error) {
	o, err := o.normalized()
	if err != nil {
		return Result{}, err
	}
	j, err := readJournal(o)
	switch {
	case errors.Is(err, errNoJournal):
		return Result{}, ErrNothingToRollBack
	case err != nil:
		return Result{}, err
	case j.Phase == PhaseRolledBack:
		return Result{}, fmt.Errorf("%w: transaction %s is already rolled back", ErrNothingToRollBack, j.Transaction)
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
	if j.Rollback == nil {
		now := o.Now()
		tx, err := newTransaction(now)
		if err != nil {
			return Result{}, err
		}
		j.Rollback = &rollbackRecord{Transaction: tx, FromPhase: j.Phase}
		if err := j.write(o, PhaseRollbackIntent, now); err != nil {
			return Result{}, err
		}
	}
	res := Result{Schema: Schema, Action: "rollback", Transaction: j.Transaction}
	if j.Phase == PhaseRollbackIntent {
		if err := parkNewTrees(j, p); err != nil {
			return Result{}, err
		}
		if err := j.write(o, PhaseNewTreeParked, o.Now()); err != nil {
			return Result{}, err
		}
	}
	if err := restoreOriginals(j, p); err != nil {
		return Result{}, err
	}
	if err := j.write(o, PhaseRolledBack, o.Now()); err != nil {
		return Result{}, err
	}
	res.Phase = j.Phase
	for _, t := range j.Trees {
		tr := TreeResult{Name: t.Name, Source: filepath.Join(t.Parent, t.From), Destination: filepath.Join(t.Parent, t.To)}
		if _, ok, _ := lstatAt(p[t.Name], j.parkedName(t.To)); ok {
			tr.Parked = filepath.Join(t.Parent, j.parkedName(t.To))
		}
		res.Trees = append(res.Trees, tr)
	}
	return res, nil
}

// parkNewTrees renames each destination that exists to its parked name and removes any stage of
// this transaction still present. A destination is a directory (a link is refused, not parked).
func parkNewTrees(j *journal, p parents) error {
	stage := stageName(j.Transaction)
	for _, t := range j.Trees {
		pfd := p[t.Name]
		if pfd < 0 {
			continue
		}
		dest := filepath.Join(t.Parent, t.To)
		st, ok, err := lstatAt(pfd, t.To)
		if err != nil {
			return err
		}
		if ok {
			if uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR {
				return unsafePath(dest, "not a directory (a symbolic link?); move it away and roll back again")
			}
			name := j.parkedName(t.To)
			if err := renameNoReplace(pfd, t.To, name); err != nil {
				return fmt.Errorf("homemigration: park %s: %w", dest, err)
			}
		}
		if _, ok, err := lstatAt(pfd, stage); err != nil {
			return err
		} else if ok {
			if err := removeOwnTree(pfd, stage, ident{}); err != nil {
				return fmt.Errorf("homemigration: remove the stage in %s: %w", t.Parent, err)
			}
		}
		if err := unix.Fsync(pfd); err != nil {
			return err
		}
	}
	return nil
}

// restoreOriginals renames each backup back to its original name. An original already in place
// with the recorded identity is accepted; anything else at the original name blocks the restore.
func restoreOriginals(j *journal, p parents) error {
	for _, t := range j.Trees {
		pfd := p[t.Name]
		src := filepath.Join(t.Parent, t.From)
		if pfd < 0 {
			return fmt.Errorf("%w: %s is gone", ErrRecoveryBlocked, t.Parent)
		}
		id, ok, err := identAt(pfd, t.From)
		if err != nil {
			return err
		}
		if ok {
			if id == t.Source {
				continue
			}
			return fmt.Errorf("%w: something else now occupies %s", ErrRecoveryBlocked, src)
		}
		backup := backupName(t.From, j.Transaction)
		if id, ok, err := identAt(pfd, backup); err != nil || !ok || id != t.Source {
			return fmt.Errorf("%w: the backup %s of %s is missing or replaced", ErrRecoveryBlocked, filepath.Join(t.Parent, backup), src)
		}
		if err := renameNoReplace(pfd, backup, t.From); err != nil {
			return fmt.Errorf("homemigration: restore %s: %w", src, err)
		}
		if err := unix.Fsync(pfd); err != nil {
			return err
		}
	}
	return nil
}
