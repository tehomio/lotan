package worktreesweep

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
)

// Why real git: the rule's inputs are git's own answers — which trees are
// registered, what their tips are, whether a tip is in origin/main, whether a
// tree is dirty, how old a hidden ref is. Only gh (the network) and /proc
// (other processes) are scripted.

// sweepRunner runs git for real and scripts gh: a `pr list --head <branch>`
// gets answers[branch], or an empty list when none is set. It records every
// call and its Options.
type sweepRunner struct {
	answers map[string]ghAnswer
	calls   [][]string
	opts    []process.Options
}

type ghAnswer struct {
	stdout string
	code   int
}

func (r *sweepRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.calls = append(r.calls, slices.Clone(argv))
	r.opts = append(r.opts, opts)
	if len(argv) > 0 && argv[0] == github.Bin {
		answer, ok := r.answers[flagValue(argv, "--head")]
		if !ok {
			answer = ghAnswer{stdout: "[]"}
		}
		return process.CommandResult{Argv: slices.Clone(argv), ReturnCode: answer.code, Stdout: answer.stdout}, nil
	}
	return process.Default.Run(argv, opts)
}

// ghHeads is the --head of every gh call, in call order.
func (r *sweepRunner) ghHeads() []string {
	var heads []string
	for _, call := range r.calls {
		if call[0] == github.Bin {
			heads = append(heads, flagValue(call, "--head"))
		}
	}
	return heads
}

func flagValue(argv []string, flag string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag {
			return argv[i+1]
		}
	}
	return ""
}

// sweepFixture is an inventory fixture with a github.com origin whose
// origin/main is the base commit, an empty fake /proc, a fake bead tracker
// and a clock fixed at now.
type sweepFixture struct {
	inventoryFixture
	proc   string
	beads  *beads.Fake
	runner *sweepRunner
	now    time.Time
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	f := &sweepFixture{
		inventoryFixture: newInventoryFixture(t),
		proc:             fakeProc(t),
		beads:            beads.NewFake(),
		runner:           &sweepRunner{answers: map[string]ghAnswer{}},
		now:              time.Now().Truncate(time.Second),
	}
	git(t, f.repo, "remote", "add", "origin", "https://github.com/tehomio/tevel.git")
	git(t, f.repo, "update-ref", mergedRef, f.base)
	f.cfg.Worktree.SweepGraceDays = 7
	f.cfg.Worktree.SweepRefRetentionDays = 30
	return f
}

func (f *sweepFixture) sweeper() *Sweeper {
	return New(Deps{Config: &f.cfg, Store: f.st, Beads: f.beads, Runner: f.runner, Clock: func() time.Time { return f.now }})
}

// plan runs Plan and returns its entries by Path, failing on an unsorted
// report.
func (f *sweepFixture) plan(t *testing.T) map[string]Entry {
	t.Helper()
	got, err := f.sweeper().Plan()
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	byPath := map[string]Entry{}
	for i, e := range got.Entries {
		if i > 0 && got.Entries[i-1].Path >= e.Path {
			t.Errorf("entries not sorted by Path at %d: %q then %q", i, got.Entries[i-1].Path, e.Path)
		}
		byPath[e.Path] = e
	}
	return byPath
}

// closeBead closes id, closed ago before now.
func (f *sweepFixture) closeBead(id string, ago time.Duration) {
	f.beads.Statuses[id] = beads.StatusClosed
	f.beads.Records[id] = beads.Record{ID: id, ClosedAt: f.now.Add(-ago).UTC().Format(time.RFC3339)}
}

// tree adds a sibling worktree tevel-sched-<slug> on branch sched/<slug> at
// start (detached when branch is false) that an archived run of bead names.
func (f *sweepFixture) tree(t *testing.T, slug, bead, start string, branch bool) string {
	t.Helper()
	path := filepath.Join(f.root, "tevel-sched-"+slug)
	name := ""
	if branch {
		name = "sched/" + slug
		git(t, f.repo, "worktree", "add", "-q", "-b", name, path, start)
	} else {
		git(t, f.repo, "worktree", "add", "-q", "--detach", path, start)
	}
	f.archivedRun(t, "run-"+slug, bead, path, name)
	return path
}

// commit makes a commit in dir and returns it.
func commit(t *testing.T, dir, name string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), name+"\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", name)
	return git(t, dir, "rev-parse", "HEAD")
}

// age sets the access and modification times of path and everything under
// it to when.
func age(t *testing.T, path string, when time.Time) {
	t.Helper()
	err := filepath.Walk(path, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, when, when)
	})
	if err != nil {
		t.Fatalf("age %s: %v", path, err)
	}
}

func wantEntry(t *testing.T, got map[string]Entry, path string, verdict Verdict, reason string) Entry {
	t.Helper()
	e, ok := got[path]
	if !ok {
		t.Errorf("no entry for %s", path)
		return e
	}
	if e.Verdict != verdict || e.Reason != reason {
		t.Errorf("%s: %s %s (%s), want %s %s", path, e.Verdict, e.Reason, e.Detail, verdict, reason)
	}
	if e.Detail == "" {
		t.Errorf("%s: empty Detail", path)
	}
	return e
}

func TestClassifyTreesByMergeGraceAndBead(t *testing.T) {
	f := newSweepFixture(t)
	repo := f.repo
	recent, past := time.Hour, 8*24*time.Hour

	merged := f.tree(t, "merged", "tevel-merged", "main", true)
	f.closeBead("tevel-merged", recent)

	prMerged := f.tree(t, "pr", "tevel-pr", "main", true)
	prTip := commit(t, prMerged, "pr.txt")
	f.runner.answers["sched/pr"] = ghAnswer{stdout: fmt.Sprintf(`[{"number":1,"headRefOid":%q}]`, prTip)}
	f.closeBead("tevel-pr", recent)

	// A child merged into its epic integration branch counts as landed too,
	// while one merged into some other branch does not.
	epicMerged := f.tree(t, "epicpr", "tevel-epicpr", "main", true)
	epicTip := commit(t, epicMerged, "epic.txt")
	f.runner.answers["sched/epicpr"] = ghAnswer{stdout: fmt.Sprintf(`[{"number":5,"headRefOid":%q,"baseRefName":"epic/tevel-7j8"}]`, epicTip)}
	f.closeBead("tevel-epicpr", recent)
	otherBase := f.tree(t, "otherbase", "tevel-otherbase", "main", true)
	otherTip := commit(t, otherBase, "other.txt")
	f.runner.answers["sched/otherbase"] = ghAnswer{stdout: fmt.Sprintf(`[{"number":6,"headRefOid":%q,"baseRefName":"release/1.x"}]`, otherTip)}
	f.closeBead("tevel-otherbase", recent)

	// A merged PR whose head is not the tip: the branch moved after its merge.
	moved := f.tree(t, "moved", "tevel-moved", "main", true)
	commit(t, moved, "moved.txt")
	f.runner.answers["sched/moved"] = ghAnswer{stdout: fmt.Sprintf(`[{"number":2,"headRefOid":%q}]`, f.base)}
	f.closeBead("tevel-moved", recent)

	pastGrace := f.tree(t, "pastgrace", "tevel-pastgrace", "main", true)
	commit(t, pastGrace, "pastgrace.txt")
	f.closeBead("tevel-pastgrace", past)

	mergedDirty := f.tree(t, "dirty", "tevel-dirty", "main", true)
	writeFile(t, filepath.Join(mergedDirty, "untracked.txt"), "x\n")
	f.closeBead("tevel-dirty", past)

	noClosedAt := f.tree(t, "noclosedat", "tevel-noclosedat", "main", true)
	commit(t, noClosedAt, "noclosedat.txt")
	f.beads.Statuses["tevel-noclosedat"] = beads.StatusClosed

	ghDown := f.tree(t, "ghdown", "tevel-ghdown", "main", true)
	commit(t, ghDown, "ghdown.txt")
	f.runner.answers["sched/ghdown"] = ghAnswer{code: 1}
	f.closeBead("tevel-ghdown", past)

	// A tip in the configured base_ref but not in origin/main is unmerged.
	git(t, repo, "branch", "release", "main")
	releaseTip := commit(t, f.tree(t, "rel-src", "tevel-relsrc", "release", false), "release.txt")
	git(t, repo, "update-ref", "refs/heads/release", releaseTip)
	f.cfg.Worktree.BaseRef = "release"
	alt := f.tree(t, "alt", "tevel-alt", "release", true)
	f.closeBead("tevel-alt", recent)

	detMerged := f.tree(t, "detmerged", "tevel-detmerged", "main", false)
	f.closeBead("tevel-detmerged", recent)
	detUnmerged := f.tree(t, "detunmerged", "tevel-detunmerged", "main", false)
	commit(t, detUnmerged, "det.txt")
	f.closeBead("tevel-detunmerged", recent)

	got := f.plan(t)

	e := wantEntry(t, got, merged, VerdictReap, ReasonMerged)
	if !strings.Contains(e.Detail, "sched/merged") {
		t.Errorf("merged Detail %q does not name the branch", e.Detail)
	}
	if e.Branch != "sched/merged" || e.Head != f.base || e.BeadID != "tevel-merged" || e.RunID != "run-merged" || e.Kind != KindSchedulerTree {
		t.Errorf("merged entry fields: %+v", e)
	}
	if e.Outcome != "" || e.SavedRef != "" || e.SavedHash != "" || e.Err != "" {
		t.Errorf("Plan set acting fields: %+v", e)
	}
	wantEntry(t, got, prMerged, VerdictReap, ReasonMerged)
	wantEntry(t, got, epicMerged, VerdictReap, ReasonMerged)
	wantEntry(t, got, otherBase, VerdictKeep, ReasonGracePending)
	wantEntry(t, got, moved, VerdictKeep, ReasonGracePending)
	e = wantEntry(t, got, pastGrace, VerdictReap, ReasonSavedAfterGrace)
	if !strings.Contains(e.Detail, "refs/shachar/reaped/sched/pastgrace") {
		t.Errorf("saved-after-grace Detail %q does not name the hidden ref", e.Detail)
	}
	wantEntry(t, got, mergedDirty, VerdictReap, ReasonSavedAfterGrace)
	wantEntry(t, got, noClosedAt, VerdictKeep, ReasonClosedAtUnknown)
	wantEntry(t, got, ghDown, VerdictKeep, ReasonMergeUnknown)
	wantEntry(t, got, alt, VerdictKeep, ReasonGracePending)
	e = wantEntry(t, got, detMerged, VerdictReap, ReasonMerged)
	if !strings.Contains(e.Detail, "detached") {
		t.Errorf("detached merged Detail %q", e.Detail)
	}
	wantEntry(t, got, detUnmerged, VerdictKeep, ReasonGracePending)

	// gh is asked only about branches whose tip is not in origin/main.
	heads := f.runner.ghHeads()
	slices.Sort(heads)
	want := []string{"sched/alt", "sched/epicpr", "sched/ghdown", "sched/moved", "sched/noclosedat", "sched/otherbase", "sched/pastgrace", "sched/pr"}
	if !slices.Equal(heads, want) {
		t.Errorf("gh asked about %v, want %v", heads, want)
	}
}

func TestClassifyGracePendingNamesTheDateAndZeroGraceSaves(t *testing.T) {
	f := newSweepFixture(t)
	tree := f.tree(t, "fresh", "tevel-fresh", "main", true)
	commit(t, tree, "fresh.txt")
	f.closeBead("tevel-fresh", time.Hour)

	e := wantEntry(t, f.plan(t), tree, VerdictKeep, ReasonGracePending)
	ends := f.now.Add(-time.Hour).Add(7 * day).UTC().Format(time.RFC3339)
	if !strings.Contains(e.Detail, ends) {
		t.Errorf("grace-pending Detail %q does not name %s", e.Detail, ends)
	}

	f.cfg.Worktree.SweepGraceDays = 0
	f.closeBead("tevel-fresh", 0)
	wantEntry(t, f.plan(t), tree, VerdictReap, ReasonSavedAfterGrace)
}

func TestClassifyKeepsWhatALiveRunOrAProcessHoldsOrABeadDoesNotClose(t *testing.T) {
	f := newSweepFixture(t)

	live := f.tree(t, "live", "tevel-live", "main", true)
	f.closeBead("tevel-live", 30*day)
	f.liveRun(t, "tevel-live-run", "tevel-live", "", "")

	busy := f.tree(t, "busy", "tevel-busy", "main", true)
	f.closeBead("tevel-busy", 30*day)
	mkdir(t, filepath.Join(busy, "sub"))
	addProc(t, f.proc, "4242", filepath.Join(busy, "sub"), statusFor("S", os.Getuid(), os.Getuid()))

	open := f.tree(t, "open", "tevel-open", "main", true)

	unreadable := f.tree(t, "unreadable", "tevel-unreadable", "main", true)
	f.beads.ShowErrors = map[string]error{
		"tevel-unreadable": errors.New("bd: connection refused"),
		"tevel-missing":    fmt.Errorf("%s: %w", "tevel-missing", beads.ErrNotFound),
	}
	missing := f.tree(t, "missing", "tevel-missing", "main", true)

	empty := filepath.Join(f.root, "tevel-sched-empty")
	mkdir(t, empty)
	full := filepath.Join(f.root, "tevel-sched-full")
	writeFile(t, filepath.Join(full, "notes.txt"), "x\n")

	got := f.plan(t)
	wantEntry(t, got, live, VerdictKeep, ReasonLiveRun)
	wantEntry(t, got, busy, VerdictKeep, ReasonInUse)
	wantEntry(t, got, open, VerdictKeep, ReasonBeadOpen)
	wantEntry(t, got, unreadable, VerdictKeep, ReasonBeadUnreadable)
	wantEntry(t, got, missing, VerdictReport, ReasonBeadNotFound)
	wantEntry(t, got, empty, VerdictReap, ReasonEmptyDir)
	e := wantEntry(t, got, full, VerdictReport, ReasonUnmapped)
	if !strings.Contains(e.Detail, detailNoRunRecord) {
		t.Errorf("unmapped Detail %q does not carry the candidate's detail", e.Detail)
	}
}

func TestClassifyKeepsEverythingInUseWhenProcCannotBeRead(t *testing.T) {
	f := newSweepFixture(t)
	merged := f.tree(t, "merged", "tevel-merged", "main", true)
	f.closeBead("tevel-merged", 30*day)
	empty := filepath.Join(f.root, "tevel-sched-empty")
	mkdir(t, empty)
	// A process of our own uid whose cwd cannot be read fails the probe.
	addProc(t, f.proc, "77", "", statusFor("S", os.Getuid(), os.Getuid()))

	got := f.plan(t)
	wantEntry(t, got, merged, VerdictKeep, ReasonInUse)
	wantEntry(t, got, empty, VerdictKeep, ReasonInUse)
}

func TestClassifyGoalDirsAndScratch(t *testing.T) {
	f := newSweepFixture(t)
	wt := filepath.Join(f.repo, ".worktrees")
	old := f.now.Add(-30 * day)

	// Closed goal with a merged tree and only scratch left: it goes.
	goalA := filepath.Join(wt, "tevel-ga")
	buildA := filepath.Join(goalA, "build-a")
	git(t, f.repo, "worktree", "add", "-q", "-b", "goal/build-a", buildA, "main")
	freshA := filepath.Join(goalA, "brief.md")
	writeFile(t, freshA, "x\n")
	agedA := filepath.Join(goalA, "stale")
	writeFile(t, filepath.Join(agedA, "data", "db.bin"), "x\n")
	age(t, agedA, old)
	f.closeBead("tevel-ga", 30*day)

	// Closed goal with an unregistered checkout child.
	goalB := filepath.Join(wt, "tevel-gb")
	rogue := filepath.Join(goalB, "rogue")
	writeFile(t, filepath.Join(rogue, ".git"), "gitdir: /nowhere\n")
	f.closeBead("tevel-gb", 30*day)

	// Closed goal whose tree is still in its grace.
	goalC := filepath.Join(wt, "tevel-gc")
	buildC := filepath.Join(goalC, "build-c")
	git(t, f.repo, "worktree", "add", "-q", "-b", "goal/build-c", buildC, "main")
	commit(t, buildC, "c.txt")
	f.closeBead("tevel-gc", time.Hour)

	// Closed goal whose scratch holds a checkout several levels down.
	goalD := filepath.Join(wt, "tevel-gd")
	nestedD := filepath.Join(goalD, "work")
	writeFile(t, filepath.Join(nestedD, "a", "b", "c", ".git", "HEAD"), "ref: refs/heads/main\n")
	age(t, nestedD, old)
	f.closeBead("tevel-gd", 30*day)

	// Shared scratch: each child its own entry.
	briefs := filepath.Join(wt, "_briefs")
	fresh := filepath.Join(briefs, "fresh.md")
	writeFile(t, fresh, "x\n")
	aged := filepath.Join(briefs, "old.md")
	writeFile(t, aged, "x\n")
	age(t, aged, old)
	deep := filepath.Join(briefs, "deep")
	writeFile(t, filepath.Join(deep, "x", "y", ".git", "HEAD"), "ref: refs/heads/main\n")
	age(t, deep, old)

	got := f.plan(t)

	wantEntry(t, got, buildA, VerdictReap, ReasonMerged)
	wantEntry(t, got, freshA, VerdictKeep, ReasonScratchFresh)
	wantEntry(t, got, agedA, VerdictReap, ReasonScratchAged)
	wantEntry(t, got, goalA, VerdictReap, ReasonGoalClosed)

	wantEntry(t, got, rogue, VerdictReport, ReasonUnmapped)
	e := wantEntry(t, got, goalB, VerdictKeep, ReasonHasTrees)
	if !strings.Contains(e.Detail, "rogue") {
		t.Errorf("has-trees Detail %q does not name rogue", e.Detail)
	}

	wantEntry(t, got, buildC, VerdictKeep, ReasonGracePending)
	e = wantEntry(t, got, goalC, VerdictKeep, ReasonHasTrees)
	if !strings.Contains(e.Detail, "build-c") {
		t.Errorf("has-trees Detail %q does not name build-c", e.Detail)
	}

	e = wantEntry(t, got, nestedD, VerdictKeep, ReasonContainsCheckout)
	if !strings.Contains(e.Detail, filepath.Join("a", "b", "c", ".git")) {
		t.Errorf("contains-checkout Detail %q does not name the .git", e.Detail)
	}
	wantEntry(t, got, goalD, VerdictKeep, ReasonHasTrees)

	wantEntry(t, got, fresh, VerdictKeep, ReasonScratchFresh)
	wantEntry(t, got, aged, VerdictReap, ReasonScratchAged)
	wantEntry(t, got, deep, VerdictKeep, ReasonContainsCheckout)
}

func TestClassifyScratchThatCannotBeWalkedIsKeptAsACheckout(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	p := &pass{cfg: &cfg, now: time.Now(), busy: map[string]bool{}, shown: map[string]beadRead{}}
	gone := filepath.Join(t.TempDir(), "vanished")
	got := p.judge([]candidate{{Kind: kindScratch, Path: gone, Detail: detailSharedScratch}}, nil, nil)
	if len(got) != 1 || got[0].Verdict != VerdictKeep || got[0].Reason != ReasonContainsCheckout {
		t.Fatalf("judge = %+v, want keep contains-checkout", got)
	}
}

// hiddenRefAt creates ref at commit with a reflog entry dated when.
func hiddenRefAt(t *testing.T, repo, ref, commit string, when time.Time) {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "update-ref", "--create-reflog", "-m", "fixture", ref, commit)
	cmd.Env = append(os.Environ(), fmt.Sprintf("GIT_COMMITTER_DATE=@%d +0000", when.Unix()))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("update-ref %s: %v\n%s", ref, err, out)
	}
}

// looseCommit makes a commit no branch or worktree points at.
func looseCommit(t *testing.T, repo, msg string) string {
	t.Helper()
	return git(t, repo, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", msg)
}

func TestClassifyHiddenRefs(t *testing.T) {
	f := newSweepFixture(t)
	old := f.now.Add(-40 * day)

	expired := "refs/shachar/reaped/sched/expired"
	hiddenRefAt(t, f.repo, expired, looseCommit(t, f.repo, "expired"), old)
	retained := "refs/shachar/reaped/sched/retained"
	hiddenRefAt(t, f.repo, retained, looseCommit(t, f.repo, "retained"), f.now.Add(-day))

	// Still a detached tree's HEAD.
	treeHead := looseCommit(t, f.repo, "tree head")
	f.tree(t, "held", "tevel-held", treeHead, false)
	atHead := "refs/shachar/reaped/detached/tevel-sched-held"
	hiddenRefAt(t, f.repo, atHead, treeHead, old)

	// Still a local branch tip.
	tip := looseCommit(t, f.repo, "branch tip")
	git(t, f.repo, "branch", "keeper", tip)
	atTip := "refs/shachar/reaped/keeper"
	hiddenRefAt(t, f.repo, atTip, tip, old)

	// The ref this pass saves a tree's work under.
	saving := f.tree(t, "saving", "tevel-saving", "main", true)
	commit(t, saving, "saving.txt")
	f.closeBead("tevel-saving", 30*day)
	savingRef := "refs/shachar/reaped/sched/saving"
	hiddenRefAt(t, f.repo, savingRef, looseCommit(t, f.repo, "earlier save"), old)

	got := f.plan(t)
	e := wantEntry(t, got, expired, VerdictReap, ReasonRefExpired)
	if e.Kind != KindHiddenRef || e.Head == "" {
		t.Errorf("hidden-ref entry %+v: want Kind hidden-ref and its commit in Head", e)
	}
	wantEntry(t, got, retained, VerdictKeep, ReasonRefRetained)
	wantEntry(t, got, atHead, VerdictKeep, ReasonRefInUse)
	wantEntry(t, got, atTip, VerdictKeep, ReasonRefInUse)
	wantEntry(t, got, saving, VerdictReap, ReasonSavedAfterGrace)
	wantEntry(t, got, savingRef, VerdictKeep, ReasonRefInUse)
}
