// apply.go acts on the classification Plan returns: under a lock in the git
// common directory it classifies afresh, then removes every merged tree with
// its local branch, saves and comments unmerged work before removing its
// tree, and removes closed goal dirs, aged scratch, empty dirs and expired
// hidden refs. Nothing here forces a removal or touches a remote.

package worktreesweep

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// lockFileName is the sweep lock, in the git common directory. Every Apply
// of the repository holds it for its whole pass.
const lockFileName = "lotan-worktree-sweep.lock"

// ledgerFileName is the comment-receipt ledger, in the git common directory:
// one "<bead> <ref> <hash>" line per saved-work comment the sweep posted. It
// is read and written only under the sweep lock.
const ledgerFileName = "lotan-worktree-sweep-commented"

// branchRefPrefix is where local branches live.
const branchRefPrefix = "refs/heads/"

// Apply takes the sweep lock, classifies every candidate exactly as Plan
// does, and acts on each reap verdict. It returns the classification with
// every entry's Outcome set: removed, kept (a keep or report verdict, or a
// reap that a re-check or git refused) or failed (Err says why).
//
// Entries are acted on trees first, then goal dirs, then scratch and empty
// dirs, then hidden refs, each group in Report order; one entry's failure
// never stops the next. Before a tree is touched its bead, the board, the
// in-use probe and its identity are read again; then it is moved aside to
// .lotan-sweep-<base> beside it and re-read there, and put back on any
// change. Work that is not merged is saved under a hidden ref and commented
// on its bead before its tree is removed. Removal never forces and a local
// branch is deleted only while it still points at the commit the sweep
// classified or saved. The pass ends with `git worktree prune`.
//
// The error is non-nil only when the lock could not be taken or the
// candidates could not be listed; nothing has been acted on then.
func (s *Sweeper) Apply() (Report, error) {
	if s.cfg == nil || s.store == nil || s.beads == nil {
		return Report{}, errIncomplete
	}
	runner := lockFreeRunner{inner: s.runner}
	common, err := gitCommonDir(runner, s.cfg.RepoRoot)
	if err != nil {
		return Report{}, err
	}
	unlock, err := lockSweep(filepath.Join(common, lockFileName))
	if err != nil {
		return Report{}, err
	}
	defer unlock()

	report, err := s.classify()
	if err != nil {
		return report, err
	}
	a := &applier{
		s:       s,
		runner:  runner,
		repo:    s.cfg.RepoRoot,
		ledger:  readLedger(filepath.Join(common, ledgerFileName)),
		saved:   map[string]bool{},
		entries: report.Entries,
	}
	a.act()
	return report, nil
}

// gitCommonDir is the absolute git common directory of repo.
func gitCommonDir(runner process.Runner, repo string) (string, error) {
	result, err := runner.Run([]string{
		worktrees.GitBin, "-C", repo, "rev-parse", "--path-format=absolute", "--git-common-dir",
	}, process.Options{})
	if err != nil {
		return "", fmt.Errorf("worktreesweep: locating the git common dir of %s: %w", repo, err)
	}
	dir := strings.TrimSpace(result.Stdout)
	if dir == "" {
		return "", fmt.Errorf("worktreesweep: locating the git common dir of %s: git printed nothing", repo)
	}
	return dir, nil
}

// lockSweep blocks until it holds an exclusive flock on path, creating the
// file when missing, and returns the release. The lock belongs to the open
// file, so two Apply calls in one process exclude each other as two
// processes do.
func lockSweep(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: opening the sweep lock: %w", err)
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("worktreesweep: taking the sweep lock %s: %w", path, err)
	}
	return func() { _ = file.Close() }, nil
}

// applier is one Apply pass's working state. saved holds every hidden ref
// this pass wrote, which it never expires.
type applier struct {
	s       *Sweeper
	runner  process.Runner
	repo    string
	ledger  *ledger
	saved   map[string]bool
	entries []Entry
	// note is a sentence actOn adds to the current entry's Detail: a
	// bookkeeping failure that did not change its Outcome.
	note string
}

// applyRanks is the number of ranks applyRank returns, 0 through
// applyRanks-1.
const applyRanks = 4

// applyRank orders the entry kinds: trees, goal dirs, scratch and other
// dirs, hidden refs.
func applyRank(kind string) int {
	switch kind {
	case KindSchedulerTree, KindWorkflowTree:
		return 0
	case KindGoalDir:
		return 1
	case KindHiddenRef:
		return 3
	default:
		return 2
	}
}

// act sets every entry's Outcome, rank by rank, then prunes the worktree
// registrations of anything removed.
func (a *applier) act() {
	for rank := range applyRanks {
		for i := range a.entries {
			if applyRank(a.entries[i].Kind) == rank {
				a.actOn(&a.entries[i])
			}
		}
	}
	_, _ = a.runner.Run([]string{worktrees.GitBin, "-C", a.repo, "worktree", "prune"}, process.Options{NoCheck: true})
}

func (a *applier) actOn(e *Entry) {
	if e.Verdict != VerdictReap {
		e.Outcome = OutcomeKept
		return
	}
	switch e.Reason {
	case ReasonMerged, ReasonSavedAfterGrace, ReasonSavedClean:
		a.reapTree(e)
	case ReasonGoalClosed:
		a.reapGoalDir(e)
	case ReasonEmptyDir:
		a.reapEmptyDir(e)
	case ReasonScratchAged:
		a.reapScratch(e)
	case ReasonRefExpired:
		a.reapRef(e)
	default:
		keptAs(e, fmt.Sprintf("Kept: the sweep has no action for %q.", e.Reason))
	}
	if a.note != "" {
		e.Detail += " " + a.note
		a.note = ""
	}
}

func keptAs(e *Entry, detail string) {
	e.Outcome, e.Detail = OutcomeKept, detail
}

func failedAs(e *Entry, detail string, err error) {
	e.Outcome, e.Detail, e.Err = OutcomeFailed, detail, err.Error()
}

func removedAs(e *Entry, detail string) {
	e.Outcome, e.Detail = OutcomeRemoved, detail
}

// absent reports whether nothing answers at path. Any other stat failure
// is not absence.
func absent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// reapTree removes a merged tree, or saves and comments an unmerged one and
// then removes it, with its local branch. See Apply for the order of the
// re-checks around it.
func (a *applier) reapTree(e *Entry) {
	if absent(e.Path) {
		removedAs(e, "Already gone.")
		return
	}
	if why := a.boundary(e); why != "" {
		keptAs(e, "Kept: "+why+"; nothing was saved, moved or removed.")
		return
	}
	q, why := a.quarantine(e)
	if why != "" {
		keptAs(e, "Kept: "+why+".")
		return
	}
	head, dirty, err := a.reread(q)
	if err != nil {
		a.restore(e, q, fmt.Sprintf("it could not be re-read after being moved aside (%v)", err))
		return
	}
	base := filepath.Base(quarantineMapPath(e.Path))
	var guard string
	var ok bool
	switch e.Reason {
	case ReasonMerged:
		guard, ok = a.guardMerged(e, q, base, head, dirty)
	case ReasonSavedClean:
		guard, ok = a.guardSavedClean(e, q, base, head, dirty)
	default:
		guard, ok = a.guardSaved(e, q, base)
	}
	if !ok {
		return
	}
	if why := a.retiredNow(e); why != "" {
		a.restore(e, q, why)
		return
	}
	a.removeTree(e, q, guard)
}

// guardMerged checks a merged tree's re-read HEAD and status against what
// classification saw, and saves a detached one's HEAD. It returns the commit
// the branch delete is guarded on and whether removal may go on; otherwise
// the tree is moved back and the entry's Outcome is set.
func (a *applier) guardMerged(e *Entry, q, base, head, dirty string) (string, bool) {
	switch {
	case head != e.Head:
		a.restore(e, q, fmt.Sprintf("its HEAD moved from %s to %s", short(e.Head), short(head)))
		return "", false
	case dirty != "":
		a.restore(e, q, "it gained modified or untracked files")
		return "", false
	}
	if e.Branch == "" && !a.saveDetached(e, q, base) {
		return "", false
	}
	return e.Head, true
}

// guardSavedClean checks a clean unmerged tree's re-read HEAD and status
// against what classification saw — work that arrived since it was judged
// clean keeps the tree — and then saves and comments it as guardSaved does.
func (a *applier) guardSavedClean(e *Entry, q, base, head, dirty string) (string, bool) {
	switch {
	case head != e.Head:
		a.restore(e, q, fmt.Sprintf("its HEAD moved from %s to %s", short(e.Head), short(head)))
		return "", false
	case dirty != "":
		a.restore(e, q, "it gained modified or untracked files")
		return "", false
	}
	return a.guardSaved(e, q, base)
}

// guardSaved saves and comments an unmerged tree's work, then re-reads it
// once more. It returns the saved commit the branch delete is guarded on and
// whether removal may go on; otherwise the tree is moved back and the
// entry's Outcome is set.
func (a *applier) guardSaved(e *Entry, q, base string) (string, bool) {
	if !a.saveAndComment(e, q, base) {
		return "", false
	}
	guard := e.SavedHash
	head, dirty, err := a.reread(q)
	if err != nil {
		a.restore(e, q, fmt.Sprintf("it could not be re-read after its save (%v)", err))
		return "", false
	}
	switch {
	case head != guard:
		a.restore(e, q, fmt.Sprintf("its HEAD moved from the saved %s to %s", short(guard), short(head)))
		return "", false
	case dirty != "":
		a.restore(e, q, "it gained modified or untracked files after its save")
		return "", false
	}
	return guard, true
}

// saveDetached saves a merged detached tree's HEAD under its hidden ref, so
// a commit made on it after classification is not lost, and reads HEAD once
// more after that write. It reports whether removal may go on; otherwise
// the entry's Outcome is set.
func (a *applier) saveDetached(e *Entry, q, base string) bool {
	ref := hiddenRefFor("", base)
	hash, err := saveWork(a.runner, a.repo, q, ref)
	if err != nil {
		a.restoreFailed(e, q, "Failed: its work could not be saved", err)
		return false
	}
	e.SavedRef, e.SavedHash = ref, hash
	a.saved[ref] = true
	head, _, err := a.reread(q)
	switch {
	case err != nil:
		a.restore(e, q, fmt.Sprintf("it could not be re-read after its save (%v)", err))
		return false
	case head != hash:
		a.restore(e, q, fmt.Sprintf("its HEAD moved from the saved %s to %s", short(hash), short(head)))
		return false
	}
	return true
}

// saveAndComment saves a tree's work under its hidden ref and comments the
// hash and ref on its bead. It reports whether removal may go on; on a
// failure the tree is moved back and the entry failed.
func (a *applier) saveAndComment(e *Entry, q, base string) bool {
	ref := hiddenRefFor(e.Branch, base)
	hash, err := saveWork(a.runner, a.repo, q, ref)
	if err != nil {
		a.restoreFailed(e, q, "Failed: its work could not be saved", err)
		return false
	}
	e.SavedRef, e.SavedHash = ref, hash
	a.saved[ref] = true
	if err := a.comment(e, ref, hash, base); err != nil {
		a.restoreFailed(e, q, fmt.Sprintf("Failed: its work is saved under %s at %s, but bead %s could not be told", ref, short(hash), e.BeadID), err)
		return false
	}
	return true
}

// comment posts the saved-work comment on e's bead unless the ledger shows
// this pass, or an earlier one, already posted it for this bead, ref and
// hash; a posted comment is then recorded. A receipt that cannot be written
// does not stop the removal (the comment is on the bead); it only lets a
// later save of the same work comment again, and is noted in the Detail.
func (a *applier) comment(e *Entry, ref, hash, base string) error {
	if a.ledger.has(e.BeadID, ref, hash) {
		return nil
	}
	name := e.Branch
	if name == "" {
		name = base
	}
	text := fmt.Sprintf("lotan-sweep-saved %s: lotan worktree sweep saved %s at %s under %s; restore with git branch %s %s",
		hash, e.Path, hash, ref, name, ref)
	if err := a.s.beads.Comment(e.BeadID, text); err != nil {
		return err
	}
	if err := a.ledger.record(e.BeadID, ref, hash); err != nil {
		a.note = fmt.Sprintf("Its comment receipt could not be recorded (%v), so a later save of the same work may comment again.", err)
	}
	return nil
}

// boundary re-reads what classification read about a tree just before any
// mutation of it: the bead is still closed (for a retired root: it is still
// past its retirement grace), no live run names it or its path, no process sits in it, and it is still its own registered worktree.
// It returns what changed, or "" when the tree may be touched.
func (a *applier) boundary(e *Entry) string {
	if e.BeadID == "" {
		return "it names no bead to re-read"
	}
	// A retired root's goal bead stays open while a later generation runs,
	// so it is held by its own path and its retirement grace instead.
	bead := ""
	if !e.retired {
		if why := a.beadClosedNow(e.BeadID); why != "" {
			return why
		}
		bead = e.BeadID
	}
	if why := a.retiredNow(e); why != "" {
		return why
	}
	if why := a.liveRunNaming(bead, e.Path, false); why != "" {
		return why
	}
	if why := a.inUseNow(e.Path); why != "" {
		return why
	}
	ok, err := worktrees.VerifyIdentity(a.runner, a.repo, e.Path)
	switch {
	case err != nil:
		return fmt.Sprintf("its identity could not be re-read (%v)", err)
	case !ok:
		return "it is no longer its own registered worktree of this repository"
	}
	return ""
}

// beadClosedNow re-reads bead id and says why it may not be acted on when
// it cannot be read or is no longer closed; "" when it is still closed.
func (a *applier) beadClosedNow(id string) string {
	rec, err := a.s.beads.Show(id)
	switch {
	case err != nil:
		return fmt.Sprintf("bead %s could not be re-read (%v)", id, err)
	case rec.Status != beads.StatusClosed:
		return fmt.Sprintf("bead %s is now %s", id, rec.Status)
	}
	return ""
}

// liveRunNaming re-reads the board and names a live run whose bead is bead
// or whose worktree is path (or, with under, lies inside path).
func (a *applier) liveRunNaming(bead, path string, under bool) string {
	board, err := a.s.store.LoadBoard()
	if err != nil {
		return fmt.Sprintf("the board could not be re-read (%v)", err)
	}
	canon := canonicalPath(quarantineMapPath(path))
	for _, id := range slices.Sorted(maps.Keys(board.Runs)) {
		run := board.Runs[id]
		wt := recordPath(run.Worktree)
		switch {
		case bead != "" && run.BeadID == bead:
			return fmt.Sprintf("live run %s now names bead %s", run.RunID, bead)
		case wt != "" && (wt == canon || wt == canonicalPath(path)):
			return fmt.Sprintf("live run %s now names its path", run.RunID)
		case wt != "" && under && strings.HasPrefix(wt, canon+string(filepath.Separator)):
			return fmt.Sprintf("live run %s now has a worktree inside it", run.RunID)
		}
	}
	return ""
}

// inUseNow re-reads which directories processes sit in and says so when
// one is inside path, or when that cannot be read.
func (a *applier) inUseNow(path string) string {
	busy, err := busyPathsAt(a.s.procRoot)
	switch {
	case err != nil:
		return fmt.Sprintf("which directories processes sit in could not be read (%v)", err)
	case inUse(busy, path):
		return "a running process now has its working directory inside it"
	}
	return ""
}

// quarantine moves the tree at e.Path aside to .lotan-sweep-<base> in the
// same parent, so nothing can adopt it by its old path, and returns that
// path. A tree already under a quarantine name stays where it is. When git
// refuses the move it returns why, and the tree is where it was.
func (a *applier) quarantine(e *Entry) (string, string) {
	name := filepath.Base(e.Path)
	if _, quarantined := cutQuarantine(name); quarantined {
		return e.Path, ""
	}
	q := filepath.Join(filepath.Dir(e.Path), quarantinePrefix+name)
	if why := a.moveTree(e.Path, q); why != "" {
		return "", "git refused to move it aside to " + q + " (" + why + ")"
	}
	return q, ""
}

// moveTree runs `git worktree move from to` and returns git's reason when
// it did not succeed.
func (a *applier) moveTree(from, to string) string {
	result, err := a.runner.Run([]string{worktrees.GitBin, "-C", a.repo, "worktree", "move", from, to}, process.Options{NoCheck: true})
	switch {
	case err != nil:
		return err.Error()
	case !result.OK():
		return result.Describe()
	}
	return ""
}

// restore moves a quarantined tree back to e.Path and keeps it because of
// why. A failed move-back fails the entry, naming both paths.
func (a *applier) restore(e *Entry, q, why string) {
	if q == e.Path {
		keptAs(e, "Kept: "+why+".")
		return
	}
	if fail := a.moveTree(q, e.Path); fail != "" {
		failedAs(e, "Failed: "+why+", and it could not be moved back.",
			fmt.Errorf("moving %s back to %s: %s", q, e.Path, fail))
		return
	}
	keptAs(e, "Kept and moved back: "+why+".")
}

// restoreFailed moves a quarantined tree back after err and fails the entry
// with detail; a failed move-back is added to the error.
func (a *applier) restoreFailed(e *Entry, q, detail string, err error) {
	if q != e.Path {
		if fail := a.moveTree(q, e.Path); fail != "" {
			err = fmt.Errorf("%w; moving %s back to %s: %s", err, q, e.Path, fail)
			failedAs(e, detail+"; it could not be moved back.", err)
			return
		}
	}
	failedAs(e, detail+"; the tree and its branch are kept.", err)
}

// reread reads a tree's HEAD and its `status --porcelain` (non-empty when it
// has any modified or untracked file).
func (a *applier) reread(tree string) (head, status string, err error) {
	result, err := a.runner.Run([]string{worktrees.GitBin, "-C", tree, "rev-parse", "HEAD"}, process.Options{})
	if err != nil {
		return "", "", err
	}
	head = strings.TrimSpace(result.Stdout)
	if head == "" {
		return "", "", errors.New("git printed no HEAD")
	}
	result, err = a.runner.Run([]string{worktrees.GitBin, "-C", tree, "status", "--porcelain"}, process.Options{})
	if err != nil {
		return "", "", err
	}
	return head, strings.TrimSpace(result.Stdout), nil
}

// removeTree removes the quarantined tree without forcing, then deletes its
// local branch only while it still points at guard. A refusal of either
// keeps what git refused to drop.
func (a *applier) removeTree(e *Entry, q, guard string) {
	if ok, reason := worktrees.RemoveClean(a.s.cfg, q, a.runner); !ok && !absent(q) {
		a.restore(e, q, "git refused to remove it ("+reason+")")
		return
	}
	if e.Branch == "" {
		removedAs(e, "Removed.")
		return
	}
	ref := branchRefPrefix + e.Branch
	result, err := a.runner.Run([]string{worktrees.GitBin, "-C", a.repo, "update-ref", "-d", ref, guard}, process.Options{NoCheck: true})
	switch {
	case err != nil:
		failedAs(e, fmt.Sprintf("Failed: the tree was removed, but its branch %s could not be deleted.", e.Branch), err)
		return
	case result.OK():
		removedAs(e, fmt.Sprintf("Removed, with its branch %s.", e.Branch))
		return
	}
	if _, exists, readErr := readRef(a.runner, a.repo, ref); readErr == nil && !exists {
		removedAs(e, fmt.Sprintf("Removed; its branch %s was already gone.", e.Branch))
		return
	}
	keptAs(e, fmt.Sprintf("Kept the branch: the tree was removed, but git refused to delete branch %s guarded on %s (%s).",
		e.Branch, short(guard), result.Describe()))
}

// reapGoalDir removes a closed goal dir once a fresh look shows nothing
// under it that must stay. It never removes a worktree.
func (a *applier) reapGoalDir(e *Entry) {
	if absent(e.Path) {
		removedAs(e, "Already gone.")
		return
	}
	if why := a.goalDirBlocker(e); why != "" {
		keptAs(e, "Kept: "+why+".")
		return
	}
	if err := os.RemoveAll(e.Path); err != nil {
		failedAs(e, "Failed: the goal dir could not be removed.", err)
		return
	}
	removedAs(e, "Removed, with the scratch under it.")
}

// goalDirBlocker re-reads a goal dir's bead and the board, the worktrees git
// has registered, this pass's outcomes under it and the dir itself, and
// names the first thing that must stay, or "" when the dir may go.
func (a *applier) goalDirBlocker(e *Entry) string {
	if why := a.beadClosedNow(e.BeadID); why != "" {
		return why
	}
	if why := a.liveRunNaming(e.BeadID, e.Path, true); why != "" {
		return why
	}
	if why := a.inUseNow(e.Path); why != "" {
		return why
	}
	if why := a.contentsBlocker(e.Path); why != "" {
		return why
	}
	refreshed, err := a.s.classify()
	if err != nil {
		return fmt.Sprintf("the goal could not be reclassified (%v)", err)
	}
	for _, current := range refreshed.Entries {
		if current.Path == e.Path {
			if current.Verdict != VerdictReap || current.Reason != ReasonGoalClosed {
				return "the goal no longer classifies for removal"
			}
			return a.directChildOfGoalRoot(e.Path)
		}
	}
	return "the goal is no longer listed"
}

// contentsBlocker names what under a goal dir must stay: an entry this pass
// kept or failed, a worktree git still registers, or a checkout found by
// walking it. It returns "" when nothing does.
func (a *applier) contentsBlocker(path string) string {
	prefix := path + string(filepath.Separator)
	for _, other := range a.entries {
		if strings.HasPrefix(other.Path, prefix) && (other.Outcome == OutcomeKept || other.Outcome == OutcomeFailed) {
			return fmt.Sprintf("%s remains under it (%s)", strings.TrimPrefix(other.Path, prefix), other.Outcome)
		}
	}
	if why := a.registeredUnder(path); why != "" {
		return why
	}
	_, gitAt, err := walkScratch(path)
	switch {
	case err != nil:
		return fmt.Sprintf("it could not be walked (%v)", err)
	case gitAt != "":
		return fmt.Sprintf("it holds a checkout (%s)", gitAt)
	}
	return ""
}

// registeredUnder re-reads the worktrees git has registered and names one
// at or under path, or says the list could not be read.
func (a *applier) registeredUnder(path string) string {
	registered, err := worktrees.List(a.s.cfg, a.runner)
	if err != nil {
		return fmt.Sprintf("the registered worktrees could not be re-read (%v)", err)
	}
	prefix := path + string(filepath.Separator)
	for _, reg := range registered {
		at := canonicalPath(reg.Path)
		if at == path || strings.HasPrefix(at, prefix) {
			return fmt.Sprintf("git still registers a worktree at %s", reg.Path)
		}
	}
	return ""
}

// goalRoot is <RepoRoot>/.worktrees, symlink-resolved as inventory lists it.
func (a *applier) goalRoot() string {
	return canonicalPath(filepath.Join(a.repo, goalRootName))
}

// directChildOfGoalRoot returns "" when path is a real directory (not a
// symlink) directly inside <RepoRoot>/.worktrees, and otherwise why it is
// not removed.
func (a *applier) directChildOfGoalRoot(path string) string {
	if filepath.Dir(path) != a.goalRoot() {
		return "it is not directly inside " + a.goalRoot()
	}
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return fmt.Sprintf("it could not be read (%v)", err)
	case !info.IsDir():
		return "it is not a directory"
	}
	return ""
}

// reapEmptyDir removes an empty directory with os.Remove, which refuses one
// that gained entries.
func (a *applier) reapEmptyDir(e *Entry) {
	if isGenerationDir(filepath.Base(e.Path)) && e.BeadID != "" {
		if why := a.retiredNow(e); why != "" {
			keptAs(e, "Kept: "+why+".")
			return
		}
	}
	if absent(e.Path) {
		removedAs(e, "Already gone.")
		return
	}
	if why := a.inUseNow(e.Path); why != "" {
		keptAs(e, "Kept: "+why+".")
		return
	}
	err := os.Remove(e.Path)
	switch {
	case err == nil:
		removedAs(e, "Removed.")
	case errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST):
		keptAs(e, "Kept: it is no longer empty.")
	case errors.Is(err, fs.ErrNotExist):
		removedAs(e, "Already gone.")
	default:
		failedAs(e, "Failed: it could not be removed.", err)
	}
}

// retiredNow re-reads retirement sources immediately before removal and
// says why the entry may not be touched: it is retired and was not
// classified as a retired root past its grace, or it was but its
// retirement time is now unknown or inside the grace again. It returns ""
// when the entry is not retired, or is a retired root still past its grace.
func (a *applier) retiredNow(e *Entry) string {
	records, err := loadRunRecords(a.s.cfg, a.s.store)
	if err != nil {
		return fmt.Sprintf("retirements could not be re-read (%v)", err)
	}
	c := candidate{Kind: e.Kind, Path: e.Path, BeadID: e.BeadID, Branch: e.Branch}
	if c.Kind == "" {
		c.Kind = kindScratch
	}
	ret, _ := indexRetired(records).match(c, a.goalRoot())
	if c.BeadID != "" {
		rec, err := a.s.beads.Show(c.BeadID)
		if err != nil {
			return fmt.Sprintf("bead retirement could not be re-read (%v)", err)
		}
		ret = ret.merge(beadRetirement(c, rec, a.goalRoot()))
	}
	switch {
	case !ret.matched:
		return ""
	case !e.retired:
		return ret.why + " is retired"
	case ret.unknown || ret.at.IsZero():
		return ret.why + " no longer has a readable retirement time"
	case a.s.clock().Before(ret.at.Add(time.Duration(a.s.cfg.Worktree.SweepGraceDays) * day)):
		return ret.why + " is inside its retirement grace"
	}
	return ""
}

// reapScratch removes aged scratch after walking it again: it must hold no
// .git entry at any depth, walk cleanly and still be past the grace.
func (a *applier) reapScratch(e *Entry) {
	if !filepath.IsAbs(e.Path) || filepath.Clean(e.Path) != e.Path {
		keptAs(e, "Kept: scratch path is not clean and absolute.")
		return
	}
	if absent(e.Path) {
		removedAs(e, "Already gone.")
		return
	}
	if why := a.scratchSafety(e); why != "" {
		keptAs(e, "Kept: "+why)
		return
	}
	if why := a.inUseNow(e.Path); why != "" {
		keptAs(e, "Kept: "+why+".")
		return
	}
	newest, gitAt, err := walkScratch(e.Path)
	switch {
	case err != nil:
		keptAs(e, fmt.Sprintf("Kept: it could not be walked again (%v).", err))
		return
	case gitAt != "":
		keptAs(e, fmt.Sprintf("Kept: it now holds a checkout (%s).", gitAt))
		return
	}
	ages := newest.Add(time.Duration(a.s.cfg.Worktree.SweepGraceDays) * day)
	if a.s.clock().Before(ages) {
		keptAs(e, fmt.Sprintf("Kept: it was modified %s, inside the grace.", newest.UTC().Format(time.RFC3339)))
		return
	}
	if err := os.RemoveAll(e.Path); err != nil {
		failedAs(e, "Failed: it could not be removed.", err)
		return
	}
	removedAs(e, "Removed.")
}

// scratchSafety verifies containment and the additional generation protections.
func (a *applier) scratchSafety(e *Entry) string {
	parent := filepath.Dir(e.Path)
	if filepath.Dir(parent) == a.goalRoot() {
		return ""
	}
	if !isGenerationDir(filepath.Base(parent)) || !beads.ValidID(filepath.Base(filepath.Dir(parent))) || filepath.Dir(filepath.Dir(parent)) != a.goalRoot() {
		return "it is not scratch inside " + a.goalRoot() + "."
	}
	for _, path := range []string{filepath.Dir(parent), parent, e.Path} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "generation scratch has an unreadable or symlink component."
		}
	}
	if why := a.retiredNow(e); why != "" {
		return why + "."
	}
	return ""
}

// reapRef deletes an expired hidden ref while it still points at its listed
// commit, and drops its ledger lines. A ref this pass saved work under is
// never deleted.
func (a *applier) reapRef(e *Entry) {
	if a.saved[e.Path] {
		keptAs(e, "Kept: this pass saved a tree's work under it.")
		return
	}
	if err := deleteHiddenRef(a.runner, a.repo, e.Path, e.Head); err != nil {
		if now, exists, readErr := readRef(a.runner, a.repo, e.Path); readErr == nil && exists && now != e.Head {
			keptAs(e, fmt.Sprintf("Kept: it moved to %s since it was listed.", short(now)))
			return
		}
		failedAs(e, "Failed: it could not be deleted.", err)
		return
	}
	if err := a.ledger.drop(e.Path); err != nil {
		a.note = fmt.Sprintf("Its comment receipts could not be dropped (%v).", err)
	}
	removedAs(e, "Deleted.")
}

// ledger is the comment-receipt file. An unreadable ledger reads as empty:
// the worst that follows is a repeated comment, never work removed without
// one.
type ledger struct {
	path  string
	lines []string
}

// readLedger reads the receipts of the ledger at path.
func readLedger(path string) *ledger {
	l := &ledger{path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		return l
	}
	for line := range strings.Lines(string(data)) {
		if line = strings.TrimSpace(line); line != "" && !slices.Contains(l.lines, line) {
			l.lines = append(l.lines, line)
		}
	}
	return l
}

func ledgerLine(bead, ref, hash string) string {
	return bead + " " + ref + " " + hash
}

// has reports whether the ledger holds exactly this receipt.
func (l *ledger) has(bead, ref, hash string) bool {
	return slices.Contains(l.lines, ledgerLine(bead, ref, hash))
}

// record adds a receipt and writes the ledger.
func (l *ledger) record(bead, ref, hash string) error {
	l.lines = append(l.lines, ledgerLine(bead, ref, hash))
	return l.write()
}

// drop removes every receipt for ref and writes the ledger when any went.
func (l *ledger) drop(ref string) error {
	kept := slices.DeleteFunc(slices.Clone(l.lines), func(line string) bool {
		fields := strings.Fields(line)
		return len(fields) == 3 && fields[1] == ref
	})
	if len(kept) == len(l.lines) {
		return nil
	}
	l.lines = kept
	return l.write()
}

// write replaces the ledger file through a temp file and a rename, so a
// reader never sees half of it.
func (l *ledger) write() error {
	tmp, err := os.CreateTemp(filepath.Dir(l.path), ledgerFileName+".*")
	if err != nil {
		return err
	}
	var body strings.Builder
	for _, line := range l.lines {
		body.WriteString(line + "\n")
	}
	_, err = tmp.WriteString(body.String())
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), l.path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
