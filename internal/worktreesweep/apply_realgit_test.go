package worktreesweep

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// Why real git: Apply's safety rests on what git itself refuses — a
// `worktree move` or a non-forced `worktree remove` of a tree with new
// files, an `update-ref -d` whose branch moved, a `rev-parse` that names an
// enclosing checkout for a plain dir. Only gh (the network) and /proc are
// scripted. Every test skips when git is absent (newSweepFixture).

// hookRunner runs inner, first calling before with each argv. before may
// answer the command itself (handled true) instead of running it.
type hookRunner struct {
	inner  process.Runner
	before func(argv []string) (process.CommandResult, bool)
}

func (r hookRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if r.before != nil {
		if result, handled := r.before(argv); handled {
			if !result.OK() && !opts.NoCheck {
				return result, &process.CommandFailed{Result: result}
			}
			return result, nil
		}
	}
	return r.inner.Run(argv, opts)
}

// gitSub reports whether argv is `git -C <dir> <sub...>`.
func gitSub(argv []string, sub ...string) bool {
	return len(argv) >= 3+len(sub) && argv[0] == "git" && argv[1] == "-C" && slices.Equal(argv[3:3+len(sub)], sub)
}

// applyWith runs Apply through runner and bd and returns its entries by
// Path.
func (f *sweepFixture) applyWith(t *testing.T, runner process.Runner, bd beads.Client) map[string]Entry {
	t.Helper()
	s := New(Deps{Config: &f.cfg, Store: f.st, Beads: bd, Runner: runner, Clock: func() time.Time { return f.now }})
	report, err := s.Apply()
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	byPath := map[string]Entry{}
	for _, e := range report.Entries {
		if e.Outcome == "" {
			t.Errorf("Apply left no Outcome on %+v", e)
		}
		byPath[e.Path] = e
	}
	return byPath
}

func (f *sweepFixture) apply(t *testing.T) map[string]Entry {
	t.Helper()
	return f.applyWith(t, f.runner, f.beads)
}

// refAt is ref's commit, or "" when it does not exist.
func refAt(t *testing.T, repo, ref string) string {
	t.Helper()
	result, err := process.Default.Run([]string{"git", "-C", repo, "rev-parse", "--verify", "-q", ref}, process.Options{NoCheck: true})
	if err != nil {
		t.Fatalf("rev-parse %s: %v", ref, err)
	}
	return strings.TrimSpace(result.Stdout)
}

// registered reports whether git lists a worktree at path.
func registered(t *testing.T, repo, path string) bool {
	t.Helper()
	return strings.Contains(git(t, repo, "worktree", "list", "--porcelain")+"\n", "worktree "+path+"\n")
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep removes merged trees
func TestApplyRemovesAMergedTreeAndItsBranch(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.tree(t, "merged", "tevel-merged", "main", true)
	f.closeBead("tevel-merged", 30*day)

	e := wantOutcome(t, f.apply(t), tree, OutcomeRemoved)
	if e.SavedRef != "" {
		t.Errorf("a merged tree on a branch was saved under %s", e.SavedRef)
	}
	if !absent(tree) || registered(t, f.repo, tree) {
		t.Errorf("tree still present or registered")
	}
	if at := refAt(t, f.repo, "refs/heads/sched/merged"); at != "" {
		t.Errorf("branch sched/merged still at %s", at)
	}
	if refs := git(t, f.repo, "for-each-ref", hiddenRefPrefix); refs != "" {
		t.Errorf("hidden refs written: %s", refs)
	}
	if len(f.beads.Comments) != 0 {
		t.Errorf("commented: %v", f.beads.Comments)
	}
}

func TestApplySavesThenRemovesAMergedDetachedTree(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.tree(t, "det", "tevel-det", "main", false)
	f.closeBead("tevel-det", 30*day)
	branches := git(t, f.repo, "for-each-ref", "refs/heads/")

	e := wantOutcome(t, f.apply(t), tree, OutcomeRemoved)
	ref := hiddenRefPrefix + "detached/lotan-det"
	if e.SavedRef != ref || e.SavedHash != f.base || refAt(t, f.repo, ref) != f.base {
		t.Errorf("entry %+v, %s at %q; want the tree's HEAD %s saved there", e, ref, refAt(t, f.repo, ref), f.base)
	}
	if !absent(tree) || registered(t, f.repo, tree) {
		t.Errorf("tree still present or registered")
	}
	if after := git(t, f.repo, "for-each-ref", "refs/heads/"); after != branches {
		t.Errorf("branches changed:\n%s\n->\n%s", branches, after)
	}
	if len(f.beads.Comments) != 0 {
		t.Errorf("a merged detached tree was commented: %v", f.beads.Comments)
	}
}

// dirtyUnmerged adds a tree on sched/<slug> with a commit of its own, a
// modified tracked file and an untracked file, whose bead closed 30 days ago.
func (f *sweepFixture) dirtyUnmerged(t *testing.T, slug, bead string) string {
	t.Helper()
	tree := f.tree(t, slug, bead, "main", true)
	commit(t, tree, "work.txt")
	writeFile(t, filepath.Join(tree, "tracked.txt"), "changed\n")
	writeFile(t, filepath.Join(tree, "new", "untracked.txt"), "untracked\n")
	f.closeBead(bead, 30*day)
	return tree
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep saves unmerged or dirty work
func TestApplySavesCommentsThenRemovesADirtyUnmergedTree(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.dirtyUnmerged(t, "dirty", "tevel-dirty")

	e := wantOutcome(t, f.apply(t), tree, OutcomeRemoved)
	ref := hiddenRefPrefix + "sched/dirty"
	if e.SavedRef != ref || e.SavedHash == "" || refAt(t, f.repo, ref) != e.SavedHash {
		t.Fatalf("entry %+v; %s at %q", e, ref, refAt(t, f.repo, ref))
	}
	if got := git(t, f.repo, "show", e.SavedHash+":new/untracked.txt"); got != "untracked" {
		t.Errorf("untracked file in the saved commit: %q", got)
	}
	if got := git(t, f.repo, "show", e.SavedHash+":tracked.txt"); got != "changed" {
		t.Errorf("modified file in the saved commit: %q", got)
	}
	comments := f.beads.Comments["tevel-dirty"]
	if len(comments) != 1 || !strings.Contains(comments[0], e.SavedHash) || !strings.Contains(comments[0], ref) {
		t.Errorf("comments %q; want one naming %s and %s", comments, e.SavedHash, ref)
	}
	if !absent(tree) || registered(t, f.repo, tree) || refAt(t, f.repo, "refs/heads/sched/dirty") != "" {
		t.Errorf("tree or branch left behind")
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep plan and apply share one classification
func TestApplyConcurrentPassesSaveOnce(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.dirtyUnmerged(t, "dirty", "tevel-dirty")
	bd := &loggingBeads{Fake: f.beads, shows: map[string]int{}}

	reports := make([]Report, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := New(Deps{
				Config: &f.cfg, Store: store.New(f.cfg, nil), Beads: bd,
				Runner: &sweepRunner{answers: map[string]ghAnswer{}},
				Clock:  func() time.Time { return f.now },
			})
			reports[i], errs[i] = s.Apply()
		}()
	}
	wg.Wait()

	removed, listed := 0, 0
	for i, report := range reports {
		if errs[i] != nil {
			t.Fatalf("Apply %d: %v", i, errs[i])
		}
		for _, e := range report.Entries {
			if e.Outcome == OutcomeFailed {
				t.Errorf("Apply %d failed %s: %s (%s)", i, e.Path, e.Detail, e.Err)
			}
			if e.Path == tree {
				listed++
				if e.Outcome == OutcomeRemoved {
					removed++
				}
			}
		}
	}
	// Serialized, the second pass classifies after the first finished and
	// finds the tree simply absent: it is not even listed.
	if removed != 1 || listed != 1 {
		t.Errorf("the tree was listed by %d passes and removed by %d, want 1 and 1", listed, removed)
	}
	if refs := strings.Fields(git(t, f.repo, "for-each-ref", "--format=%(refname)", hiddenRefPrefix)); len(refs) != 1 {
		t.Errorf("hidden refs %v, want one", refs)
	}
	if n := len(f.beads.Comments["tevel-dirty"]); n != 1 {
		t.Errorf("%d comments, want one", n)
	}
}

func TestApplyKeepsAClosedGoalDirWhenItsTreesSaveOrCommentFails(t *testing.T) {
	for _, failing := range []string{"save", "comment"} {
		t.Run(failing, func(t *testing.T) {
			f := newSweepFixture(t)
			goal := filepath.Join(f.repo, goalRootName, "tevel-goal")
			build := filepath.Join(goal, "build")
			git(t, f.repo, "worktree", "add", "-q", "-b", "goal/build", build, "main")
			commit(t, build, "build.txt")
			writeFile(t, filepath.Join(build, "untracked.txt"), "x\n")
			f.closeBead("tevel-goal", 30*day)
			switch failing {
			case "save":
				// The ref already holds other work, so saveWork refuses.
				hiddenRefAt(t, f.repo, hiddenRefPrefix+"goal/build", looseCommit(t, f.repo, "other"), f.now)
			case "comment":
				f.beads.CommentErrors = map[string]error{"tevel-goal": os.ErrDeadlineExceeded}
			}

			got := f.apply(t)
			wantOutcome(t, got, build, OutcomeFailed)
			e := wantOutcome(t, got, goal, OutcomeKept)
			if e.Verdict != VerdictReap || !strings.Contains(e.Detail, "build remains under it (failed)") {
				t.Errorf("goal dir entry %+v; want the reap verdict kept, naming the failed child", e)
			}
			if absent(build) || !registered(t, f.repo, build) || absent(filepath.Join(build, "untracked.txt")) {
				t.Errorf("the child worktree is not back in place")
			}
			if !absent(filepath.Join(goal, quarantinePrefix+"build")) {
				t.Errorf("the quarantine dir is left")
			}
			if absent(goal) {
				t.Errorf("the goal dir was removed")
			}
		})
	}
}

func TestApplyNeverSavesIntoAPlainDirSwappedInAtATreesPath(t *testing.T) {
	f := newSweepFixture(t)
	goal := filepath.Join(f.repo, goalRootName, "tevel-swap")
	build := filepath.Join(goal, "build")
	git(t, f.repo, "worktree", "add", "-q", "-b", "goal/swap", build, "main")
	commit(t, build, "swap.txt")
	writeFile(t, filepath.Join(build, "untracked.txt"), "x\n")
	f.closeBead("tevel-swap", 30*day)

	index := filepath.Join(f.repo, ".git", "index")
	indexBefore, headBefore := readFile(t, index), git(t, f.repo, "rev-parse", "HEAD")
	bd := &loggingBeads{Fake: f.beads, shows: map[string]int{}}
	bd.onShow = func(id string, n int) {
		if id == "tevel-swap" && n == 2 {
			// After classification: the tree is replaced by a plain dir.
			if err := os.RemoveAll(build); err != nil {
				t.Errorf("RemoveAll: %v", err)
			}
			writeFile(t, filepath.Join(build, "plain.txt"), "plain\n")
		}
	}

	got := f.applyWith(t, f.runner, bd)
	e := wantOutcome(t, got, build, OutcomeKept)
	if !strings.Contains(e.Detail, "no longer its own registered worktree") || e.SavedRef != "" {
		t.Errorf("entry %+v; want kept on identity, nothing saved", e)
	}
	wantOutcome(t, got, goal, OutcomeKept)
	if readFile(t, index) != indexBefore || git(t, f.repo, "rev-parse", "HEAD") != headBefore {
		t.Errorf("the enclosing checkout's index or HEAD changed")
	}
	if refs := git(t, f.repo, "for-each-ref", hiddenRefPrefix); refs != "" {
		t.Errorf("hidden refs written: %s", refs)
	}
	if readFile(t, filepath.Join(build, "plain.txt")) != "plain\n" {
		t.Errorf("the plain dir changed")
	}
}

func TestApplyKeepsWhatAWriteAfterTheRereadAdds(t *testing.T) {
	t.Run("untracked file before removal", func(t *testing.T) {
		f := newSweepFixture(t)
		tree := f.tree(t, "late", "tevel-late", "main", true)
		f.closeBead("tevel-late", 30*day)
		q := filepath.Join(f.root, quarantinePrefix+"lotan-late")
		runner := hookRunner{inner: f.runner, before: func(argv []string) (process.CommandResult, bool) {
			if gitSub(argv, "worktree", "remove") {
				writeFile(t, filepath.Join(q, "late.txt"), "late\n")
			}
			return process.CommandResult{}, false
		}}

		e := wantOutcome(t, f.applyWith(t, runner, f.beads), tree, OutcomeKept)
		if !strings.Contains(e.Detail, "refused to remove") {
			t.Errorf("Detail %q does not carry git's refusal", e.Detail)
		}
		if readFile(t, filepath.Join(tree, "late.txt")) != "late\n" || !registered(t, f.repo, tree) {
			t.Errorf("the late file or its tree is not back in place")
		}
		if refAt(t, f.repo, "refs/heads/sched/late") != f.base {
			t.Errorf("branch moved or deleted")
		}
	})
	t.Run("commit before the branch delete", func(t *testing.T) {
		f := newSweepFixture(t)
		tree := f.tree(t, "late", "tevel-late", "main", true)
		f.closeBead("tevel-late", 30*day)
		var late string
		runner := hookRunner{inner: f.runner, before: func(argv []string) (process.CommandResult, bool) {
			if gitSub(argv, "update-ref", "-d", "refs/heads/sched/late") {
				late = looseCommit(t, f.repo, "late")
				git(t, f.repo, "update-ref", "refs/heads/sched/late", late)
			}
			return process.CommandResult{}, false
		}}

		e := wantOutcome(t, f.applyWith(t, runner, f.beads), tree, OutcomeKept)
		if !strings.Contains(e.Detail, "refused to delete branch sched/late") {
			t.Errorf("Detail %q", e.Detail)
		}
		if late == "" || refAt(t, f.repo, "refs/heads/sched/late") != late {
			t.Errorf("the late commit's branch is not kept")
		}
		if !absent(tree) {
			t.Errorf("the clean tree was not removed")
		}
	})
}

func TestApplyRetryKeepsTheRefItSavedAndCommentsOnce(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.dirtyUnmerged(t, "retry", "tevel-retry")
	ref := hiddenRefPrefix + "sched/retry"
	refuse := true
	runner := hookRunner{inner: f.runner, before: func(argv []string) (process.CommandResult, bool) {
		if refuse && gitSub(argv, "worktree", "remove") {
			return process.CommandResult{Argv: argv, ReturnCode: 128, Stderr: "fatal: simulated refusal"}, true
		}
		return process.CommandResult{}, false
	}}

	first := wantOutcome(t, f.applyWith(t, runner, f.beads), tree, OutcomeKept)
	if first.SavedHash == "" || refAt(t, f.repo, ref) != first.SavedHash || absent(tree) {
		t.Fatalf("first pass: %+v; want the work saved and the tree moved back", first)
	}

	refuse = false
	f.now = f.now.Add(40 * day)
	got := f.applyWith(t, runner, f.beads)
	second := wantOutcome(t, got, tree, OutcomeRemoved)
	if second.SavedHash != first.SavedHash {
		t.Errorf("retry saved %s, first pass %s", second.SavedHash, first.SavedHash)
	}
	r := wantOutcome(t, got, ref, OutcomeKept)
	if r.Reason != ReasonRefInUse {
		t.Errorf("hidden ref on the retry: %s %s (%s), want keep ref-in-use", r.Verdict, r.Reason, r.Detail)
	}
	if refAt(t, f.repo, ref) != first.SavedHash {
		t.Errorf("hidden ref gone or moved")
	}
	if msgs := reflogMessages(t, f.repo, ref); len(msgs) == 0 || msgs[0] != savedAgainMessage {
		t.Errorf("reflog %q; want a fresh %q entry", msgs, savedAgainMessage)
	}
	if n := len(f.beads.Comments["tevel-retry"]); n != 1 {
		t.Errorf("%d comments over the two passes, want 1", n)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep ages hidden refs and scratch
func TestApplyKeepsACheckoutNestedInScratch(t *testing.T) {
	f := newSweepFixture(t)
	old := f.now.Add(-30 * day)
	goal := filepath.Join(f.repo, goalRootName, "tevel-nest")
	goalScratch := filepath.Join(goal, "scratch")
	shared := filepath.Join(f.repo, goalRootName, "_briefs", "deep")
	for _, at := range []string{goalScratch, shared} {
		other := filepath.Join(at, "a", "other")
		git(t, f.root, "init", "-q", "-b", "main", other)
		writeFile(t, filepath.Join(other, "dirty.txt"), "work\n")
		age(t, at, old)
	}
	f.closeBead("tevel-nest", 30*day)

	got := f.apply(t)
	wantOutcome(t, got, goalScratch, OutcomeKept)
	wantOutcome(t, got, shared, OutcomeKept)
	wantOutcome(t, got, goal, OutcomeKept)
	for _, at := range []string{goalScratch, shared} {
		if readFile(t, filepath.Join(at, "a", "other", "dirty.txt")) != "work\n" {
			t.Errorf("nested checkout under %s lost its work", at)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Worktree sweep ages hidden refs and scratch
func TestApplyDeletesAnExpiredHiddenRef(t *testing.T) {
	f := newSweepFixture(t)
	ref := hiddenRefPrefix + "sched/expired"
	hiddenRefAt(t, f.repo, ref, looseCommit(t, f.repo, "expired"), f.now.Add(-40*day))
	kept := hiddenRefPrefix + "sched/retained"
	hiddenRefAt(t, f.repo, kept, looseCommit(t, f.repo, "retained"), f.now.Add(-day))

	got := f.apply(t)
	wantOutcome(t, got, ref, OutcomeRemoved)
	wantOutcome(t, got, kept, OutcomeKept)
	if refAt(t, f.repo, ref) != "" || refAt(t, f.repo, kept) == "" {
		t.Errorf("expired ref present or retained ref gone")
	}
}

func TestApplyRemovesTheRecordedCfem7z15GoalShape(t *testing.T) {
	f := newSweepFixture(t)
	goal := filepath.Join(f.repo, goalRootName, "tevel-cfem7z.15")
	stale := filepath.Join(goal, "stale-native-persistence-ab12")
	writeFile(t, filepath.Join(stale, "state.json"), "{}\n")
	writeFile(t, filepath.Join(stale, ".cache", "entry"), "x\n")
	age(t, stale, f.now.Add(-30*day))
	brief := filepath.Join(goal, "brief.md")
	writeFile(t, brief, "fresh\n")
	f.closeBead("tevel-cfem7z.15", 30*day)

	got := f.apply(t)
	wantOutcome(t, got, goal, OutcomeRemoved)
	wantOutcome(t, got, stale, OutcomeRemoved)
	wantOutcome(t, got, brief, OutcomeKept)
	if !absent(goal) {
		t.Errorf("goal dir still present")
	}
}

// strandedRun journals a run of bead on tree (branch) that was released and
// archived without a run.reaped, the way the dead-worker release and the
// throttle handoff leave it, and moves its run dir into the archive.
func (f *sweepFixture) strandedRun(t *testing.T, runID, bead, tree, branch, reason string, data map[string]any) {
	t.Helper()
	record := func(kind string, payload map[string]any) {
		if _, err := f.st.Record(runID, kind, payload, events.ActorScheduler); err != nil {
			t.Fatalf("record %s: %v", kind, err)
		}
	}
	record(events.RunClaimed, map[string]any{"bead": bead})
	record(events.RunWorktreeReady, map[string]any{"path": tree, "branch": branch})
	released := map[string]any{"reason": reason}
	for k, v := range data {
		released[k] = v
	}
	record(events.RunReleased, released)
	when := f.now.Add(-time.Hour)
	target, err := archive.Plan(f.cfg.ArchiveDir(), runID, when)
	if err != nil {
		t.Fatalf("archive.Plan: %v", err)
	}
	record(events.RunArchived, map[string]any{"path": target})
	run, err := f.st.LoadRun(runID)
	if err != nil {
		t.Fatalf("LoadRun: %v", err)
	}
	if _, err := archive.WriteSummary(f.cfg.RunDir(runID), run); err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	if _, err := archive.Move(f.cfg.RunDir(runID), f.cfg.ArchiveDir(), runID, when); err != nil {
		t.Fatalf("archive.Move: %v", err)
	}
	journal := readFile(t, filepath.Join(target, "journal.jsonl"))
	if !strings.Contains(journal, events.RunReleased) || strings.Contains(journal, events.RunReaped) {
		t.Fatalf("archived journal does not show a release without a reap:\n%s", journal)
	}
}

// stranded runs the archive-without-reap scenario: a merged and an
// unmerged tree, each left by an archived run, are kept while their beads
// are open; once the beads are closed (past the grace) Apply removes the
// merged one and saves, then removes, the unmerged one.
func stranded(t *testing.T, reason string, data map[string]any) {
	f := newSweepFixture(t)
	mergedTree := filepath.Join(f.root, "lotan-merged")
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/merged", mergedTree, "main")
	f.strandedRun(t, "tevel-merged", "tevel-merged", mergedTree, "sched/merged", reason, data)
	unmergedTree := filepath.Join(f.root, "lotan-unmerged")
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/unmerged", unmergedTree, "main")
	commit(t, unmergedTree, "work.txt")
	writeFile(t, filepath.Join(unmergedTree, "scratch.txt"), "x\n")
	f.strandedRun(t, "tevel-unmerged", "tevel-unmerged", unmergedTree, "sched/unmerged", reason, data)
	f.beads.Statuses["tevel-merged"] = beads.StatusInProgress
	f.beads.Statuses["tevel-unmerged"] = beads.StatusOpen

	planned := f.plan(t)
	e := wantEntry(t, planned, mergedTree, VerdictKeep, ReasonBeadOpen)
	if e.RunID != "tevel-merged" {
		t.Errorf("merged tree mapped to run %q, want the archived run", e.RunID)
	}
	wantEntry(t, planned, unmergedTree, VerdictKeep, ReasonBeadOpen)

	f.closeBead("tevel-merged", 30*day)
	f.closeBead("tevel-unmerged", 30*day)
	got := f.apply(t)
	wantOutcome(t, got, mergedTree, OutcomeRemoved)
	u := wantOutcome(t, got, unmergedTree, OutcomeRemoved)
	if u.Reason != ReasonSavedAfterGrace || u.SavedRef != hiddenRefPrefix+"sched/unmerged" || refAt(t, f.repo, u.SavedRef) != u.SavedHash {
		t.Errorf("unmerged entry %+v; want its work saved under its hidden ref", u)
	}
	if git(t, f.repo, "show", u.SavedHash+":scratch.txt") != "x" {
		t.Errorf("the untracked file is not in the saved commit")
	}
	if len(f.beads.Comments["tevel-unmerged"]) != 1 {
		t.Errorf("unmerged bead comments %v", f.beads.Comments["tevel-unmerged"])
	}
	for _, tree := range []string{mergedTree, unmergedTree} {
		if !absent(tree) || registered(t, f.repo, tree) {
			t.Errorf("%s still present or registered", tree)
		}
	}
	for _, branch := range []string{"sched/merged", "sched/unmerged"} {
		if at := refAt(t, f.repo, "refs/heads/"+branch); at != "" {
			t.Errorf("branch %s still at %s", branch, at)
		}
	}
}

func TestApplyStrandedByADeadWorkerRelease(t *testing.T) {
	stranded(t, "dead worker: pane gone and no wrapper alive", nil)
}

func TestApplyStrandedByAThrottleHandoff(t *testing.T) {
	stranded(t, "usage throttle handoff at 97% (level hard)", map[string]any{"pane_id": "%7"})
}
