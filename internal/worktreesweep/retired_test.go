package worktreesweep

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
)

func TestRetiredSourcesProtectGenerationsAndApply(t *testing.T) {
	for _, source := range []string{"archive", "board", "bead"} {
		for _, gen := range []int{1, 2, 10} {
			t.Run(fmt.Sprintf("%s-g%d", source, gen), func(t *testing.T) {
				testRetiredSourcesProtectGenerationsAndApply(t, source, gen)
			})
		}
	}
}

func testRetiredSourcesProtectGenerationsAndApply(t *testing.T, source string, gen int) {
	t.Helper()
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	goalDir := filepath.Join(f.repo, ".worktrees", goal)
	generationDir := goalDir
	if gen > 1 {
		generationDir = filepath.Join(goalDir, fmt.Sprintf("g%d", gen))
	}
	mkdir(t, generationDir)
	rootTree := filepath.Join(f.root, "tevel-sched-old")
	pkg := filepath.Join(generationDir, "pkg-a")
	branch := "sched/old"
	git(t, f.repo, "worktree", "add", "-q", "-b", branch, rootTree, f.base)
	git(t, f.repo, "worktree", "add", "-q", "-b", branch+"--pkg-a", pkg, f.base)
	manual := filepath.Join(goalDir, "build-old")
	git(t, f.repo, "worktree", "add", "-q", "-b", "manual/old", manual, f.base)
	recordRetiredSource(t, f, source, goal, rootTree, manual, branch, gen)
	scratch := ""
	if gen >= 2 {
		scratch = filepath.Join(generationDir, "scratch")
		mkdir(t, scratch)
		writeFile(t, filepath.Join(scratch, "file"), "x")
		age(t, scratch, f.now.Add(-30*24*time.Hour))
	}
	assertRetiredPlanAndApply(t, f, []string{rootTree, pkg, manual}, scratch, goalDir, branch)
}

func assertRetiredPlanAndApply(t *testing.T, f *sweepFixture, paths []string, scratch, goalDir, branch string) {
	t.Helper()
	got := f.plan(t)
	for _, path := range paths {
		wantEntry(t, got, path, VerdictKeep, ReasonRetiredRetained)
	}
	if scratch != "" {
		wantEntry(t, got, scratch, VerdictKeep, ReasonRetiredRetained)
	}
	wantEntry(t, got, goalDir, VerdictKeep, ReasonHasTrees)
	report, err := f.sweeper().Apply()
	if err != nil {
		t.Fatal(err)
	}
	_ = report
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("retired path %s: %v", path, err)
		}
	}
	if scratch != "" {
		if _, err := os.Stat(scratch); err != nil {
			t.Fatal(err)
		}
	}
	git(t, f.repo, "show-ref", "--verify", "refs/heads/"+branch+"--pkg-a")
}

func recordRetiredSource(t *testing.T, f *sweepFixture, source, goal, rootTree, manual, branch string, gen int) {
	t.Helper()
	switch source {
	case "archive":
		payload := fmt.Sprintf(`{"run_id":"run-old","bead_id":%q,"worktree":%q,"branch":%q,"retired":true,"retired_root":"tevel-old","generation":%d}`, goal, rootTree, branch, gen)
		writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-old-20260101T000000Z", "summary.json"), payload)
		writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-old-20260102T000000Z", "summary.json"), fmt.Sprintf(`{"run_id":"run-old","bead_id":%q,"worktree":%q}`, goal, filepath.Join(f.root, "tevel-sched-new")))
		writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-manual-20260101T000000Z", "summary.json"), fmt.Sprintf(`{"run_id":"run-manual","bead_id":%q,"worktree":%q,"branch":"manual/old","retired":true,"generation":%d}`, goal, manual, gen))
	case "board":
		for _, d := range []map[string]any{{"root": "tevel-old", "bead": goal, "generation": gen, "worktree": rootTree, "branch": branch}, {"root": "tevel-manual", "bead": goal, "generation": gen, "worktree": manual, "branch": "manual/old"}} {
			if _, err := f.st.Record(config.SchedulerRunID, events.MoleculeRetired, d, events.ActorScheduler); err != nil {
				t.Fatal(err)
			}
		}
	case "bead":
		f.archivedRun(t, "run-old", goal, rootTree, branch)
		entries := []beads.RetiredRootEntry{}
		for i, wt := range []string{rootTree, manual} {
			name := branch
			if i == 1 {
				name = "manual/old"
			}
			entries = append(entries, beads.RetiredRootEntry{Root: fmt.Sprintf("tevel-old%d", i), Generation: gen + i, Reason: beads.BuildTransitionReasonPolicyDrift, PolicyBase: strings.Repeat("a", 40), RetiredAt: f.now.Format(time.RFC3339), Worktree: wt, Branch: name})
		}
		meta, _ := json.Marshal(map[string]any{beads.BuildTransitionMetadataKey: beads.BuildTransitionMetadata{SchemaVersion: 1, NextGeneration: gen + 2, RetiredRoots: entries}})
		rec := f.beads.Records[goal]
		rec.Metadata = meta
		f.beads.Records[goal] = rec
	}
}

func TestGenerationScratchPlanAndApply(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	root := filepath.Join(f.repo, ".worktrees", goal)
	scratch := filepath.Join(root, "g2", "scratch")
	mkdir(t, scratch)
	writeFile(t, filepath.Join(scratch, "file"), "x")
	age(t, scratch, f.now.Add(-30*24*time.Hour))
	// An unregistered checkout blocks goal-dir removal so Apply must reap scratch itself.
	blocker := filepath.Join(root, "g2", "pkg-unregistered")
	mkdir(t, blocker)
	writeFile(t, filepath.Join(blocker, ".git"), "x")
	wantEntry(t, f.plan(t), scratch, VerdictReap, ReasonScratchAged)
	rep, err := f.sweeper().Apply()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rep.Entries {
		if e.Path == scratch && e.Outcome != OutcomeRemoved {
			t.Fatalf("scratch outcome: %+v", e)
		}
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch remains: %v", err)
	}
}

func TestRetiredGenerationDoesNotProtectFreshMergedGeneration(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	dir := filepath.Join(f.repo, ".worktrees", goal)
	mkdir(t, filepath.Join(dir, "g2"))
	old := filepath.Join(f.root, "tevel-sched-old")
	oldPkg := filepath.Join(dir, "pkg-old")
	fresh := filepath.Join(f.root, "tevel-sched-new")
	freshPkg := filepath.Join(dir, "g2", "pkg-new")
	for _, x := range []struct{ path, branch string }{{old, "sched/old"}, {oldPkg, "sched/old--pkg-old"}, {fresh, "sched/new"}, {freshPkg, "sched/new--pkg-new"}} {
		git(t, f.repo, "worktree", "add", "-q", "-b", x.branch, x.path, f.base)
	}
	writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-20260101T000000Z", "summary.json"), fmt.Sprintf(`{"run_id":"run","bead_id":%q,"worktree":%q,"branch":"sched/old","retired":true,"retired_root":"tevel-old","generation":1}`, goal, old))
	writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-20260102T000000Z", "summary.json"), fmt.Sprintf(`{"run_id":"run","bead_id":%q,"worktree":%q,"branch":"sched/new","generation":2}`, goal, fresh))
	plan := f.plan(t)
	for _, path := range []string{old, oldPkg} {
		wantEntry(t, plan, path, VerdictKeep, ReasonRetiredRetained)
	}
	for _, path := range []string{fresh, freshPkg} {
		wantEntry(t, plan, path, VerdictReap, ReasonMerged)
	}
	wantEntry(t, plan, dir, VerdictKeep, ReasonHasTrees)
	_, err := f.sweeper().Apply()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{old, oldPkg} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("retired path %s: %v", path, err)
		}
	}
	for _, path := range []string{fresh, freshPkg} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("fresh path remains %s: %v", path, err)
		}
	}
	git(t, f.repo, "show-ref", "--verify", "refs/heads/sched/old--pkg-old")
}

func TestLiveFreshRunDoesNotMaskRetiredGeneration(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	old := filepath.Join(f.root, "tevel-sched-old")
	git(t, f.repo, "worktree", "add", "-q", "-b", "sched/old", old, f.base)
	writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-old-20260101T000000Z", "summary.json"), fmt.Sprintf(`{"run_id":"run-old","bead_id":%q,"worktree":%q,"branch":"sched/old","retired":true,"generation":1}`, goal, old))
	f.liveRun(t, "run-new", goal, filepath.Join(f.root, "tevel-sched-new"), "sched/new")
	wantEntry(t, f.plan(t), old, VerdictKeep, ReasonRetiredRetained)
}

func TestRetiredGenerationScratchAndOutsidePathsStay(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	root := filepath.Join(f.repo, ".worktrees", goal)
	scratch := filepath.Join(root, "g2", "scratch")
	mkdir(t, scratch)
	writeFile(t, filepath.Join(scratch, "file"), "x")
	age(t, scratch, f.now.Add(-30*24*time.Hour))
	_, err := f.st.Record(config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "tevel-old", "bead": goal, "generation": 2}, events.ActorScheduler)
	if err != nil {
		t.Fatal(err)
	}
	wantEntry(t, f.plan(t), scratch, VerdictKeep, ReasonRetiredRetained)
	a := &applier{s: f.sweeper(), repo: f.repo, runner: f.runner}
	e := Entry{Path: scratch, BeadID: goal}
	a.reapScratch(&e)
	if e.Outcome != OutcomeKept {
		t.Fatalf("retired scratch: %+v", e)
	}
	outside := filepath.Join(f.root, "elsewhere", "g2", "scratch")
	mkdir(t, outside)
	age(t, outside, f.now.Add(-30*24*time.Hour))
	e = Entry{Path: outside, BeadID: goal}
	a.reapScratch(&e)
	if e.Outcome != OutcomeKept {
		t.Fatalf("outside scratch: %+v", e)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredBeadMatchesExplicitPrefixAndBranchWithOpenGoal(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.beads.Statuses[goal] = beads.StatusOpen
	prefix := filepath.Join(f.repo, ".worktrees", goal, "custom")
	root := beads.RetiredRootEntry{Root: "tevel-old", Generation: 1, Reason: beads.BuildTransitionReasonPolicyDrift, PolicyBase: strings.Repeat("a", 40), RetiredAt: f.now.Format(time.RFC3339), Worktree: filepath.Join(f.root, "tevel-sched-old"), Branch: "sched/old", PackageWorktreePrefix: prefix}
	meta, _ := json.Marshal(map[string]any{beads.BuildTransitionMetadataKey: beads.BuildTransitionMetadata{SchemaVersion: 1, NextGeneration: 2, RetiredRoots: []beads.RetiredRootEntry{root}}})
	f.beads.Records[goal] = beads.Record{ID: goal, Metadata: meta}
	p := &pass{beads: f.beads, goalRoot: filepath.Join(f.repo, ".worktrees"), shown: map[string]beadRead{}}
	for _, c := range []candidate{{Kind: kindWorkflowTree, Path: filepath.Join(prefix, "nested"), BeadID: goal}, {Kind: kindWorkflowTree, Path: filepath.Join(f.root, "elsewhere"), BeadID: goal, Branch: "sched/old--pkg-a"}} {
		e := p.judgeCandidate(c)
		if e.Reason != ReasonRetiredRetained || e.Verdict != VerdictKeep {
			t.Errorf("candidate %+v: %+v", c, e)
		}
	}
	root.PackageWorktreePrefix = filepath.Join(f.root, "alternate", "pkg-")
	meta, _ = json.Marshal(map[string]any{beads.BuildTransitionMetadataKey: beads.BuildTransitionMetadata{SchemaVersion: 1, NextGeneration: 2, RetiredRoots: []beads.RetiredRootEntry{root}}})
	rec := f.beads.Records[goal]
	rec.Metadata = meta
	f.beads.Records[goal] = rec
	p.shown = map[string]beadRead{}
	if _, ok := p.retiredFromBead(candidate{BeadID: goal, Path: root.PackageWorktreePrefix + "one"}); !ok {
		t.Error("explicit package name prefix not protected")
	}
	// Reset to a directory prefix for the boundary check.
	root.PackageWorktreePrefix = prefix
	meta, _ = json.Marshal(map[string]any{beads.BuildTransitionMetadataKey: beads.BuildTransitionMetadata{SchemaVersion: 1, NextGeneration: 2, RetiredRoots: []beads.RetiredRootEntry{root}}})
	rec.Metadata = meta
	f.beads.Records[goal] = rec
	p.shown = map[string]beadRead{}
	if _, ok := p.retiredFromBead(candidate{BeadID: goal, Path: prefix + "-other"}); ok {
		t.Fatal("explicit prefix must respect directory boundaries")
	}
}

func TestGenerationDirectoryNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{{"g1", false}, {"g2", true}, {"g9", true}, {"g10", true}, {"g20", true}, {"g99999999999999999999999999999999", true}, {"g01", false}, {"g02", false}, {"g2x", false}, {"2", false}} {
		if got := isGenerationDir(tc.name); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}

func TestReapGenerationScratchRefusesSymlinkParent(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	dir := filepath.Join(f.repo, ".worktrees", goal)
	mkdir(t, dir)
	outside := filepath.Join(f.root, "external")
	scratch := filepath.Join(outside, "scratch")
	mkdir(t, scratch)
	age(t, scratch, f.now.Add(-30*24*time.Hour))
	if err := os.Symlink(outside, filepath.Join(dir, "g2")); err != nil {
		t.Fatal(err)
	}
	a := &applier{s: f.sweeper(), repo: f.repo, runner: f.runner}
	e := Entry{Kind: KindScratch, Path: filepath.Join(dir, "g2", "scratch"), BeadID: goal}
	a.reapScratch(&e)
	if e.Outcome != OutcomeKept {
		t.Fatalf("symlink: %+v", e)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Fatal(err)
	}
}

func TestGoalOfGenerationNamedGoal(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".worktrees")
	p := inventoryPass{goalRoot: root}
	for _, path := range []string{filepath.Join(root, "g2", "pkg-a"), filepath.Join(root, "g2", "g10", "pkg-a")} {
		goal, ok := p.goalOf(path)
		if !ok || goal != "g2" {
			t.Errorf("%s: %q %v", path, goal, ok)
		}
	}
}

func TestEmptyRetiredGenerationContainerIsNotRemoved(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	dir := filepath.Join(f.repo, ".worktrees", goal)
	gen := filepath.Join(dir, "g2")
	mkdir(t, gen)
	if _, err := f.st.Record(config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "tevel-old", "bead": goal, "generation": 2}, events.ActorScheduler); err != nil {
		t.Fatal(err)
	}
	plan := f.plan(t)
	wantEntry(t, plan, gen, VerdictKeep, ReasonRetiredRetained)
	wantEntry(t, plan, dir, VerdictKeep, ReasonHasTrees)
	if _, err := f.sweeper().Apply(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(gen); err != nil {
		t.Fatal(err)
	}
}

func TestRetiredExplicitPrefixWithoutBead(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "pkg-")
	index := indexRetired([]runRecord{{retired: true, pkgPrefix: prefix, retiredRoot: "tevel-old"}})
	if _, ok := index.match(candidate{Path: prefix + "a"}, t.TempDir()); !ok {
		t.Fatal("explicit package prefix not protected without bead")
	}
}

func TestReapScratchRejectsUncleanGenerationPath(t *testing.T) {
	f := newSweepFixture(t)
	goal := "tevel-abc"
	f.closeBead(goal, 90*24*time.Hour)
	dir := filepath.Join(f.repo, ".worktrees", goal, "g2")
	mkdir(t, dir)
	other := filepath.Join(f.root, "other")
	mkdir(t, filepath.Join(other, "child"))
	outside := filepath.Join(other, "target")
	mkdir(t, outside)
	age(t, outside, f.now.Add(-30*24*time.Hour))
	if err := os.Symlink(filepath.Join(other, "child"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	a := &applier{s: f.sweeper(), repo: f.repo, runner: f.runner}
	e := Entry{Kind: KindScratch, Path: dir + "/link/../target", BeadID: goal}
	a.reapScratch(&e)
	if e.Outcome != OutcomeKept {
		t.Fatalf("unclean path: %+v", e)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal(err)
	}
}

func TestApplyRestoresTreeRetiredAfterQuarantine(t *testing.T) {
	for _, source := range []string{"archive", "board", "bead"} {
		for _, alreadyQuarantined := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-quarantined-%t", source, alreadyQuarantined), func(t *testing.T) {
				testLateRetirement(t, source, alreadyQuarantined)
			})
		}
	}
}

func testLateRetirement(t *testing.T, source string, alreadyQuarantined bool) {
	t.Helper()
	f := newSweepFixture(t)
	goal := "tevel-late"
	tree := f.tree(t, "late", goal, "main", true)
	f.closeBead(goal, 30*day)
	q := filepath.Join(f.root, quarantinePrefix+"tevel-sched-late")
	entryPath := tree
	if alreadyQuarantined {
		git(t, f.repo, "worktree", "move", tree, q)
		entryPath = q
	}
	injected := false
	runner := hookRunner{inner: f.runner, before: func(argv []string) (process.CommandResult, bool) {
		if !injected && gitSub(argv, "rev-parse", "HEAD") && argv[2] == q {
			injected = true
			recordLateRetirement(t, f, source, goal, tree)
		}
		return process.CommandResult{}, false
	}}
	e := wantOutcome(t, f.applyWith(t, runner, f.beads), entryPath, OutcomeKept)
	if !injected || !strings.Contains(e.Detail, "Retired root") || !registered(t, f.repo, entryPath) || absent(entryPath) {
		t.Fatalf("retirement not preserved: injected=%t entry=%+v", injected, e)
	}
	if refAt(t, f.repo, "refs/heads/sched/late") != f.base {
		t.Fatal("branch not preserved")
	}
}

func recordLateRetirement(t *testing.T, f *sweepFixture, source, goal, tree string) {
	t.Helper()
	switch source {
	case "archive":
		payload := fmt.Sprintf(`{"run_id":"run-late","bead_id":%q,"worktree":%q,"retired":true,"generation":1}`, goal, tree)
		writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "run-late-20260101T000000Z", "summary.json"), payload)
	case "board":
		_, err := f.st.Record(config.SchedulerRunID, events.MoleculeRetired, map[string]any{"root": "tevel-old", "bead": goal, "generation": 1, "worktree": tree}, events.ActorScheduler)
		if err != nil {
			t.Fatal(err)
		}
	case "bead":
		root := beads.RetiredRootEntry{Root: "tevel-old", Generation: 1, Reason: beads.BuildTransitionReasonPolicyDrift, PolicyBase: strings.Repeat("a", 40), RetiredAt: f.now.Format(time.RFC3339), Worktree: tree}
		meta, err := json.Marshal(map[string]any{beads.BuildTransitionMetadataKey: beads.BuildTransitionMetadata{SchemaVersion: 1, NextGeneration: 2, RetiredRoots: []beads.RetiredRootEntry{root}}})
		if err != nil {
			t.Fatal(err)
		}
		rec := f.beads.Records[goal]
		rec.Metadata = meta
		f.beads.Records[goal] = rec
	}
}
