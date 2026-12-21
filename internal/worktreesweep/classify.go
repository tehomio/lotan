// classify.go holds the sweep rule: the one classification Plan returns and
// Apply acts on. It only reads — git read commands, bd show, the gh
// merged-PR read and /proc — and runs every git command with
// GIT_OPTIONAL_LOCKS=0.

package worktreesweep

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// mergedRef is what "merged" is judged against. It is fixed: the configured
// base_ref may name a branch whose work never reached main.
const mergedRef = "refs/remotes/origin/main"

// day is the length of one day of sweep_grace_days and
// sweep_ref_retention_days.
const day = 24 * time.Hour

// lockFreeRunner runs every git command under config.GitEnv, which carries
// GIT_OPTIONAL_LOCKS=0, so no read refreshes or writes an index; a caller's
// own Env is kept with that variable added. Other commands pass through
// unchanged.
type lockFreeRunner struct{ inner process.Runner }

func (r lockFreeRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 0 && filepath.Base(argv[0]) == worktrees.GitBin {
		var env map[string]string
		if opts.Env == nil {
			env = config.GitEnv()
		} else {
			env = maps.Clone(opts.Env)
		}
		env["GIT_OPTIONAL_LOCKS"] = "0"
		opts.Env = env
	}
	return r.inner.Run(argv, opts)
}

// classify inventories every candidate and hidden ref and applies the sweep
// rule to each. It returns an error only when the candidates, the hidden
// refs or the commits that pin a hidden ref could not be listed; a read
// failure about one entry becomes that entry's keep.
func (s *Sweeper) classify() (Report, error) {
	if s.cfg == nil || s.store == nil || s.beads == nil {
		return Report{}, errIncomplete
	}
	runner := lockFreeRunner{inner: s.runner}
	cands, err := inventory(s.cfg, s.store, runner)
	if err != nil {
		return Report{}, err
	}
	refs, err := listHiddenRefs(runner, s.cfg.RepoRoot)
	if err != nil {
		return Report{}, err
	}
	var pinned map[string]bool
	if len(refs) > 0 {
		if pinned, err = pinnedCommits(s.cfg, runner); err != nil {
			return Report{}, err
		}
	}
	busy, busyErr := busyPathsAt(s.procRoot)
	p := &pass{
		cfg:      s.cfg,
		goalRoot: canonicalPath(filepath.Join(s.cfg.RepoRoot, goalRootName)),
		beads:    s.beads,
		runner:   runner,
		now:      s.clock(),
		busy:     busy,
		busyErr:  busyErr,
		shown:    map[string]beadRead{},
	}
	return Report{Entries: p.judge(cands, refs, pinned)}, nil
}

// pinnedCommits is every commit some worktree has checked out (the primary
// included) or some local branch points at.
func pinnedCommits(cfg *config.Config, runner process.Runner) (map[string]bool, error) {
	registered, err := worktrees.List(cfg, runner)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: reading worktree HEADs: %w", err)
	}
	pinned := map[string]bool{}
	for _, reg := range registered {
		if reg.Head != "" {
			pinned[reg.Head] = true
		}
	}
	result, err := runner.Run([]string{
		worktrees.GitBin, "-C", cfg.RepoRoot, "for-each-ref", "--format=%(objectname)", "refs/heads/",
	}, process.Options{})
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: reading local branch tips: %w", err)
	}
	for _, line := range strings.Fields(result.Stdout) {
		pinned[line] = true
	}
	return pinned, nil
}

// beadRead is one bd show result, cached for the pass.
type beadRead struct {
	rec beads.Record
	err error
}

// pass is one classification's inputs and bead cache.
type pass struct {
	goalRoot string
	cfg      *config.Config
	beads    beads.Client
	runner   process.Runner
	now      time.Time
	busy     map[string]bool
	busyErr  error
	shown    map[string]beadRead
}

// judge returns one entry per candidate and hidden ref, sorted by Path. A
// goal dir is judged after everything under it, and a hidden ref after every
// tree whose work this pass would save.
func (p *pass) judge(cands []candidate, refs []hiddenRef, pinned map[string]bool) []Entry {
	entries := make([]Entry, 0, len(cands)+len(refs))
	var goals []candidate
	for _, c := range cands {
		if c.Kind == kindGoalDir {
			goals = append(goals, c)
			continue
		}
		entries = append(entries, p.judgeCandidate(c))
	}
	for _, g := range goals {
		entries = append(entries, p.judgeGoalDir(g, cands, entries))
	}
	saving := map[string]bool{}
	for _, e := range entries {
		if e.Reason == ReasonSavedAfterGrace || e.Reason == ReasonSavedClean {
			saving[plannedRef(e)] = true
		}
	}
	for _, r := range refs {
		entries = append(entries, p.judgeRef(r, pinned, saving))
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries
}

// plannedRef is the hidden ref a saved tree's work goes under,
// named for the path the tree had before any quarantine.
func plannedRef(e Entry) string {
	return hiddenRefFor(e.Branch, quarantineMapPath(e.Path))
}

func entryOf(c candidate) Entry {
	return Entry{Kind: c.Kind, Path: c.Path, BeadID: c.BeadID, RunID: c.RunID, Branch: c.Branch, Head: c.Head}
}

func keep(e Entry, reason, detail string) Entry {
	e.Verdict, e.Reason, e.Detail = VerdictKeep, reason, detail
	return e
}

func reap(e Entry, reason, detail string) Entry {
	e.Verdict, e.Reason, e.Detail = VerdictReap, reason, detail
	return e
}

func report(e Entry, reason, detail string) Entry {
	e.Verdict, e.Reason, e.Detail = VerdictReport, reason, detail
	return e
}

// judgeCandidate decides a candidate that is not a goal dir. The first check
// that matches wins: a retired root is judged by its retirement grace; a
// live run or process inside it keeps it; an unmapped dir is reaped when
// empty and otherwise reported; then its bead must be closed; then a tree is
// judged by merge state and grace, and scratch by its contents and age.
// Shared scratch has no bead to read.
func (p *pass) judgeCandidate(c candidate) Entry {
	e := entryOf(c)
	if ret, ok := p.retirement(c); ok {
		return p.judgeRetired(c, e, ret)
	}
	if held, ok := p.held(c, e); ok {
		return held
	}
	if c.Kind == kindUnmappedDir {
		if c.Empty && !c.BlocksGoal {
			return reap(e, ReasonEmptyDir, "An empty directory no run owns; it goes.")
		}
		why := c.Detail
		if why == "" {
			why = "no run owns it"
		}
		return report(e, ReasonUnmapped, fmt.Sprintf("Reported only (%s); the sweep never deletes it.", why))
	}
	if c.BeadID == "" {
		if c.Kind == kindScratch {
			return p.judgeScratch(e)
		}
		return report(e, ReasonUnmapped, "Reported only: its run record names no bead.")
	}
	rec, decided, ok := p.closedBead(e)
	if !ok {
		return decided
	}
	if c.Kind == kindScratch {
		return p.judgeScratch(e)
	}
	return p.judgeTree(c, e, rec)
}

// retirement folds every retirement that matches c: the board and archive
// ones inventory found and the ones its bead records. A bead that cannot be
// read adds nothing.
func (p *pass) retirement(c candidate) (retirement, bool) {
	var ret retirement
	if c.Retired {
		ret = retirement{matched: true, why: c.RetiredReason, at: c.RetiredAt, unknown: c.RetiredAt.IsZero()}
	}
	if c.BeadID != "" {
		if read := p.showBead(c.BeadID); read.err == nil {
			ret = ret.merge(beadRetirement(c, read.rec, p.goalRoot))
		}
	}
	return ret, ret.matched
}

// beadRetirement folds the retirements rec records that match c.
func beadRetirement(c candidate, rec beads.Record, goalRoot string) retirement {
	var ret retirement
	for _, root := range rec.RetiredRoots() {
		r := runRecord{path: recordPath(root.Worktree), beadID: c.BeadID, branch: root.Branch, retiredRoot: root.Root, generation: root.Generation, pkgPrefix: root.PackageWorktreePrefix, retiredAt: root.RetiredAt}
		if retiredMatch(c, r, goalRoot) {
			ret = ret.with(r)
		}
	}
	return ret
}

// judgeRetired decides a path under a retired molecule root. A live run or
// process inside it keeps it; so does a retirement with no readable time,
// and one still inside sweep_grace_days. Past the grace its tree is saved
// and reaped, its scratch is judged as scratch and an empty generation dir
// goes; anything else stays.
func (p *pass) judgeRetired(c candidate, e Entry, ret retirement) Entry {
	e.retired = true
	// A later generation's live run on the same goal bead does not own this
	// root; only a live run naming its path does.
	if c.LiveViaBead {
		c.LiveRunID = ""
	}
	if held, ok := p.held(c, e); ok {
		return held
	}
	if ret.unknown || ret.at.IsZero() {
		return keep(e, ReasonRetiredAtUnknown, ret.why+" has no readable retirement time, so it is kept.")
	}
	ends := ret.at.Add(time.Duration(p.cfg.Worktree.SweepGraceDays) * day)
	if p.now.Before(ends) {
		return keep(e, ReasonRetiredGracePending, fmt.Sprintf("%s was retired %s; its grace ends %s.", ret.why, ret.at.UTC().Format(time.RFC3339), ends.UTC().Format(time.RFC3339)))
	}
	switch {
	case c.Kind == kindSchedulerTree || c.Kind == kindWorkflowTree:
		if c.Head == "" {
			return report(e, ReasonUnmapped, "Reported only: git registers no worktree here, so it has no tip to judge.")
		}
		if c.BeadID == "" {
			return keep(e, ReasonRetiredRetained, ret.why+" is past its grace, but names no bead to record its saved work on.")
		}
		goes := "then the tree goes"
		if c.Branch != "" {
			goes = fmt.Sprintf("then the tree and its local branch %s go", c.Branch)
		}
		return reap(e, ReasonSavedAfterGrace, fmt.Sprintf("%s is past its retirement grace: the work is saved under %s, %s.", ret.why, plannedRef(e), goes))
	case c.Kind == kindScratch:
		return p.judgeScratch(e)
	case c.Kind == kindUnmappedDir && c.Empty && !c.BlocksGoal:
		return reap(e, ReasonEmptyDir, ret.why+" is past its grace and this directory is empty; it goes.")
	}
	return keep(e, ReasonRetiredRetained, ret.why+" is past its grace, but the sweep reaps only its worktrees, scratch and empty generation dirs.")
}

// held keeps a path a live run owns or a process sits in. A /proc probe
// that failed counts as a process in every path.
func (p *pass) held(c candidate, e Entry) (Entry, bool) {
	switch {
	case c.LiveRunID != "":
		return keep(e, ReasonLiveRun, fmt.Sprintf("Live run %s owns it.", c.LiveRunID)), true
	case p.busyErr != nil:
		return keep(e, ReasonInUse, fmt.Sprintf("Kept as in use: which directories processes sit in could not be read (%v).", p.busyErr)), true
	case inUse(p.busy, c.Path):
		return keep(e, ReasonInUse, "A running process has its working directory inside it."), true
	}
	return e, false
}

func (p *pass) showBead(id string) beadRead {
	read, cached := p.shown[id]
	if !cached {
		read.rec, read.err = p.beads.Show(id)
		p.shown[id] = read
	}
	return read
}

// closedBead returns the entry's bead when it is closed (ok), or else the
// entry's verdict: a bead bd reports missing is reported, one that cannot be
// read or is not closed is kept.
func (p *pass) closedBead(e Entry) (beads.Record, Entry, bool) {
	read := p.showBead(e.BeadID)
	switch {
	case errors.Is(read.err, beads.ErrNotFound):
		return beads.Record{}, report(e, ReasonBeadNotFound, fmt.Sprintf("Reported only: bd reports bead %s does not exist.", e.BeadID)), false
	case read.err != nil:
		return beads.Record{}, keep(e, ReasonBeadUnreadable, fmt.Sprintf("Bead %s could not be read (%v).", e.BeadID, read.err)), false
	case read.rec.Status != beads.StatusClosed:
		return beads.Record{}, keep(e, ReasonBeadOpen, fmt.Sprintf("Bead %s is %s, not closed.", e.BeadID, read.rec.Status)), false
	}
	return read.rec, e, true
}

// judgeTree decides a scheduler or workflow tree whose bead is closed: a
// merged, clean tree is reaped; an unmerged, clean tree is saved and reaped
// at once; an unknown merge state keeps it; a dirty tree is kept through the
// grace after closed_at and then reaped for saving.
func (p *pass) judgeTree(c candidate, e Entry, rec beads.Record) Entry {
	if c.Head == "" {
		return report(e, ReasonUnmapped, "Reported only: git registers no worktree here, so it has no tip to judge.")
	}
	merged, how, err := p.merged(c)
	if err != nil {
		return keep(e, ReasonMergeUnknown, fmt.Sprintf("Whether %s is merged could not be read (%v); retried on a later pass.", short(c.Head), err))
	}
	dirty, why := p.dirty(c.Path)
	if !dirty {
		if merged {
			goes := "the detached tree goes"
			if c.Branch != "" {
				goes = fmt.Sprintf("the tree and its local branch %s go", c.Branch)
			}
			return reap(e, ReasonMerged, fmt.Sprintf("Merged (%s) and clean: %s.", how, goes))
		}
		goes := "then the tree goes"
		if c.Branch != "" {
			goes = fmt.Sprintf("then the tree and its local branch %s go", c.Branch)
		}
		return reap(e, ReasonSavedClean, fmt.Sprintf("Unmerged and clean: its HEAD is saved under %s now, %s.", plannedRef(e), goes))
	}
	state := "Unmerged and " + why
	if merged {
		state = "Merged but " + why
	}
	closed, err := time.Parse(time.RFC3339, rec.ClosedAt)
	if err != nil {
		return keep(e, ReasonClosedAtUnknown, fmt.Sprintf("%s, and bead %s has no readable closed_at (%q).", state, c.BeadID, rec.ClosedAt))
	}
	ends := closed.Add(time.Duration(p.cfg.Worktree.SweepGraceDays) * day)
	if p.now.Before(ends) {
		return keep(e, ReasonGracePending, fmt.Sprintf("%s; its grace ends %s.", state, ends.UTC().Format(time.RFC3339)))
	}
	goes := "then the tree goes"
	if c.Branch != "" {
		goes = fmt.Sprintf("then the tree and its local branch %s go", c.Branch)
	}
	return reap(e, ReasonSavedAfterGrace, fmt.Sprintf("%s past its grace: the work is saved under %s, %s.", state, plannedRef(e), goes))
}

// merged reports whether c's tip is in origin/main or, for a tree on a
// branch, is the head of a pull request merged into main or an epic/*
// integration branch; how names which. An error
// means it could not be told.
func (p *pass) merged(c candidate) (merged bool, how string, err error) {
	result, err := p.runner.Run([]string{
		worktrees.GitBin, "-C", p.cfg.RepoRoot, "merge-base", "--is-ancestor", c.Head, mergedRef,
	}, process.Options{NoCheck: true})
	if err != nil {
		return false, "", err
	}
	switch result.ReturnCode {
	case 0:
		return true, "its tip is in origin/main", nil
	case 1:
	default:
		return false, "", errors.New(result.Describe())
	}
	if c.Branch == "" {
		return false, "", nil
	}
	ok, err := github.BranchMerged(p.runner, p.cfg.RepoRoot, c.Branch, c.Head)
	if err != nil || !ok {
		return false, "", err
	}
	return true, "a merged pull request's head is its tip", nil
}

// dirty reports whether the tree has any modified or untracked file, and
// how to say so. A status that cannot be read counts as dirty, so the tree
// is never removed as clean.
func (p *pass) dirty(tree string) (bool, string) {
	result, err := p.runner.Run([]string{worktrees.GitBin, "-C", tree, "status", "--porcelain"}, process.Options{NoCheck: true})
	switch {
	case err != nil:
		return true, fmt.Sprintf("its status could not be read (%v)", err)
	case !result.OK():
		return true, fmt.Sprintf("its status could not be read (%s)", result.Describe())
	case strings.TrimSpace(result.Stdout) != "":
		return true, "dirty"
	}
	return false, ""
}

// judgeScratch keeps scratch that holds a .git entry at any depth, or that
// cannot be walked, and otherwise reaps it once its newest modification is
// past the grace.
func (p *pass) judgeScratch(e Entry) Entry {
	newest, gitAt, err := walkScratch(e.Path)
	switch {
	case err != nil:
		return keep(e, ReasonContainsCheckout, fmt.Sprintf("Kept as if it held a checkout: it could not be walked (%v).", err))
	case gitAt != "":
		return keep(e, ReasonContainsCheckout, fmt.Sprintf("It holds a checkout (%s).", gitAt))
	}
	ages := newest.Add(time.Duration(p.cfg.Worktree.SweepGraceDays) * day)
	if p.now.Before(ages) {
		return keep(e, ReasonScratchFresh, fmt.Sprintf("Modified %s; it ages out %s.", newest.UTC().Format(time.RFC3339), ages.UTC().Format(time.RFC3339)))
	}
	return reap(e, ReasonScratchAged, fmt.Sprintf("Unmodified since %s, past the grace; it goes.", newest.UTC().Format(time.RFC3339)))
}

// walkScratch walks path without following symlinks and returns the newest
// modification time of anything in it (path itself included) and the first
// .git entry found at any depth. Any walk error is returned.
func walkScratch(path string) (newest time.Time, gitAt string, err error) {
	err = filepath.WalkDir(path, func(at string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Name() == ".git" {
			gitAt = at
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, gitAt, err
}

// judgeGoalDir decides a goal dir given the verdicts already reached for
// everything under it. A closed goal dir is reaped only when every entry
// under it is reaped or is fresh scratch (which goes with the dir) and none
// blocks the goal; otherwise it is kept and the Detail names what remains.
func (p *pass) judgeGoalDir(g candidate, cands []candidate, judged []Entry) Entry {
	e := entryOf(g)
	if held, ok := p.held(g, e); ok {
		return held
	}
	if _, decided, ok := p.closedBead(e); !ok {
		return decided
	}
	blocks := goalBlockers(cands)
	prefix := g.Path + string(filepath.Separator)
	var remain []string
	for _, child := range judged {
		if !strings.HasPrefix(child.Path, prefix) {
			continue
		}
		if goesWithDir(child) && !blocks[child.Path] {
			continue
		}
		remain = append(remain, fmt.Sprintf("%s (%s)", strings.TrimPrefix(child.Path, prefix), child.Reason))
	}
	if len(remain) > 0 {
		return keep(e, ReasonHasTrees, fmt.Sprintf("Bead closed, but these remain under it: %s.", strings.Join(remain, ", ")))
	}
	return reap(e, ReasonGoalClosed, "Bead closed and nothing but scratch is left under it: the dir and its scratch go.")
}

// goalBlockers returns the paths of the candidates that block their goal dir.
func goalBlockers(cands []candidate) map[string]bool {
	blocks := map[string]bool{}
	for _, c := range cands {
		if c.BlocksGoal {
			blocks[c.Path] = true
		}
	}
	return blocks
}

// goesWithDir reports whether a judged entry under a goal dir leaves with the
// dir: it is reaped, or it is fresh scratch.
func goesWithDir(child Entry) bool {
	return child.Verdict == VerdictReap ||
		(child.Kind == KindScratch && child.Reason == ReasonScratchFresh)
}

// judgeRef keeps a hidden ref whose commit a worktree or local branch still
// holds, or that this pass saves a tree's work under, and otherwise reaps it
// once its newest save is past the retention. Its entry carries its commit in
// Head.
func (p *pass) judgeRef(r hiddenRef, pinned, saving map[string]bool) Entry {
	e := Entry{Kind: KindHiddenRef, Path: r.Name, Head: r.Hash}
	switch {
	case pinned[r.Hash]:
		return keep(e, ReasonRefInUse, fmt.Sprintf("Its commit %s is still a worktree's HEAD or a local branch tip.", short(r.Hash)))
	case saving[r.Name]:
		return keep(e, ReasonRefInUse, "This pass saves a tree's work under it.")
	}
	expires := r.Created.Add(time.Duration(p.cfg.Worktree.SweepRefRetentionDays) * day)
	if p.now.Before(expires) {
		return keep(e, ReasonRefRetained, fmt.Sprintf("Saved %s; retained until %s.", r.Created.UTC().Format(time.RFC3339), expires.UTC().Format(time.RFC3339)))
	}
	return reap(e, ReasonRefExpired, fmt.Sprintf("Saved %s, past its retention; it is deleted.", r.Created.UTC().Format(time.RFC3339)))
}

// short is a commit id cut to twelve characters for a Detail sentence.
func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}
