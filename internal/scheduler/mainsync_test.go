package scheduler

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/zellij"
)

// mainSyncGit answers the primary checkout's git as reconcileMainSync asks
// it: whether the base SHA is an ancestor of HEAD (merged), where the git
// dir is (in-progress markers are real files there), and what HEAD is.
// Everything else — the fetch — succeeds.
type mainSyncGit struct {
	merged bool
	gitDir string
}

func (g *mainSyncGit) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	result := process.CommandResult{Argv: argv}
	switch {
	case slices.Contains(argv, "--is-ancestor"):
		if !g.merged {
			result.ReturnCode = 1
		}
	case slices.Contains(argv, "--absolute-git-dir"):
		result.Stdout = g.gitDir
	case len(argv) > 0 && argv[len(argv)-1] == "HEAD":
		result.Stdout = "newhead0\n"
	}
	return result, nil
}

// mainSyncWorld is a world whose only Phase 13 target is the primary
// checkout, and whose refresh answers NeedsMainSync for the SHA pair *pair.
func mainSyncWorld(t *testing.T, adjust func(*config.Config)) (*world, *mainSyncGit, *[2]string) {
	t.Helper()
	pair := &[2]string{"head1", "base1"}
	legacyRefresh(t, func(refresh.Target) refresh.Outcome {
		return refresh.Outcome{
			Action: refresh.NeedsMainSync, Detail: "merge conflicts with origin/main", Commits: 2,
			HeadSHA: pair[0], BaseSHA: pair[1],
		}
	})
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		if adjust != nil {
			adjust(c)
		}
	}))
	git := &mainSyncGit{gitDir: t.TempDir()}
	w.S.Runner = git
	return w, git, pair
}

// mainSyncSpawns are the NewPane calls that started a main-sync agent.
func mainSyncSpawns(w *world) []zellij.Spawn {
	return slices.DeleteFunc(slices.Clone(w.Zellij.Spawns), func(s zellij.Spawn) bool {
		return !strings.Contains(strings.Join(s.Argv, " "), "main-sync agent")
	})
}

// assertNoMainSyncRun fails when the main-sync pane, whose title matches the
// default bead-id pattern, was adopted as a run.
func assertNoMainSyncRun(t *testing.T, w *world) {
	t.Helper()
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if run, ok := board.Runs[MainSyncPaneName]; ok {
		t.Fatalf("board has a %q run %+v; the main-sync pane must never be adopted", MainSyncPaneName, run)
	}
	if n := len(w.Zellij.Spawns) - len(mainSyncSpawns(w)); n != 0 {
		t.Fatalf("spawns = %v, want only main-sync panes", w.Zellij.Spawns)
	}
}

func schedulerEvents(t *testing.T, w *world, kind string) []events.Event {
	t.Helper()
	var found []events.Event
	for _, record := range schedulerJournal(t, w) {
		if record.Event == kind {
			found = append(found, record)
		}
	}
	return found
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestMainSyncSpawnsOnePaneAndAutoClosesItOnceMerged(t *testing.T) {
	w, git, _ := mainSyncWorld(t, nil)

	first := w.tick()
	assertNoMainSyncRun(t, w)

	spawns := mainSyncSpawns(w)
	if len(spawns) != 1 || countActions(first, MainSyncStartedKind) != 1 {
		t.Fatalf("main-sync spawns = %v, started actions = %v; want one", spawns, first.Actions)
	}
	if spawns[0].CloseOnExit || spawns[0].Cwd != w.S.Config.RepoRoot {
		t.Errorf("spawn = %+v, want closeOnExit false in the repo root", spawns[0])
	}
	if spawns[0].Argv[0] != "pi" || !strings.Contains(spawns[0].Argv[len(spawns[0].Argv)-1], "git merge --no-edit origin/main") {
		t.Errorf("argv = %q, want the worker agent with the merge-only prompt", spawns[0].Argv)
	}
	started := schedulerEvents(t, w, events.MainSyncStarted)
	if len(started) != 1 || started[0].NormalizedData()["pane_id"] != spawns[0].PaneID {
		t.Fatalf("main_sync.started = %v, want one naming pane %s", started, spawns[0].PaneID)
	}

	// Not merged yet, and Phase 13 asks again: still one pane.
	w.advanceBoth(301 * time.Second)
	w.tick()
	assertNoMainSyncRun(t, w)
	if n := len(mainSyncSpawns(w)); n != 1 {
		t.Fatalf("main-sync spawns = %d, want the single-active guard to hold at 1", n)
	}
	if _, ok := w.Zellij.Pane(spawns[0].PaneID); !ok {
		t.Fatalf("the unmerged main-sync pane was closed")
	}

	git.merged = true
	done := w.tick()

	if _, ok := w.Zellij.Pane(spawns[0].PaneID); ok {
		t.Errorf("main-sync pane %s still open after the merge", spawns[0].PaneID)
	}
	completed := schedulerEvents(t, w, events.MainSyncCompleted)
	if len(completed) != 1 || completed[0].NormalizedData()["new_head_sha"] != "newhead0" {
		t.Errorf("main_sync.completed = %v, want one with new_head_sha newhead0", completed)
	}
	if countActions(done, MainSyncCompletedKind) != 1 {
		t.Errorf("actions = %v, want one main-sync-completed", done.Actions)
	}
	w.tick()
	assertNoMainSyncRun(t, w)
}

func TestMainSyncAMergeStillInProgressIsNotCompletion(t *testing.T) {
	w, git, _ := mainSyncWorld(t, nil)
	w.tick()
	git.merged = true
	if err := os.WriteFile(filepath.Join(git.gitDir, "MERGE_HEAD"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	w.tick()

	if n := len(schedulerEvents(t, w, events.MainSyncCompleted)); n != 0 {
		t.Errorf("main_sync.completed = %d, want none while MERGE_HEAD exists", n)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestMainSyncATimeoutKeepsThePaneOpenAndBacksOff(t *testing.T) {
	w, _, _ := mainSyncWorld(t, nil)
	w.tick()
	pane := mainSyncSpawns(w)[0].PaneID

	w.advance(601 * time.Second)
	report := w.tick()

	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Errorf("timed-out main-sync pane %s was closed; want it kept for inspection", pane)
	}
	failed := schedulerEvents(t, w, events.MainSyncFailed)
	if len(failed) != 1 || failed[0].NormalizedData()["outcome"] != "timeout" {
		t.Fatalf("main_sync.failed = %v, want one with outcome timeout", failed)
	}
	if !hasError(report, "timed out") {
		t.Errorf("errors = %v, want the timeout reported", report.Errors)
	}
	// The kept-open pane is no longer journalled active: it still must not
	// be adopted, as a run or a revivable worker.
	w.tick()
	w.tick()
	assertNoMainSyncRun(t, w)
}

// TestMainSyncANewAttemptStartsInTheTickThatEndedTheLastOne: Phase 13 reads
// the board AFTER reconcileMainSync journals the end, so a due refresh on a
// moved SHA pair spawns at once rather than an interval later.
func TestMainSyncANewAttemptStartsInTheTickThatEndedTheLastOne(t *testing.T) {
	w, _, pair := mainSyncWorld(t, nil)
	w.tick()
	w.Zellij.RemovePane(mainSyncSpawns(w)[0].PaneID)
	pair[1] = "base2"
	w.advanceBoth(301 * time.Second)

	report := w.tick()

	if !hasError(report, "exited without completing merge") {
		t.Fatalf("errors = %v, want the exit reported", report.Errors)
	}
	if n := len(mainSyncSpawns(w)); n != 2 {
		t.Fatalf("main-sync spawns = %d, want the retry in the same tick", n)
	}
	assertNoMainSyncRun(t, w)
}

// TestMainSyncAFailedPairIsBackedOffUntilEitherSHAMoves: a pane that went
// away without merging fails its (HEAD, base) pair; the same pair is not
// tried again, and a new HEAD or a new base is.
func TestMainSyncAFailedPairIsBackedOffUntilEitherSHAMoves(t *testing.T) {
	w, _, pair := mainSyncWorld(t, nil)
	fail := func() {
		t.Helper()
		spawns := mainSyncSpawns(w)
		w.Zellij.RemovePane(spawns[len(spawns)-1].PaneID)
		report := w.tick()
		if !hasError(report, "exited without completing merge") {
			t.Fatalf("errors = %v, want the exit reported", report.Errors)
		}
	}
	w.tick()
	fail()
	if got := schedulerEvents(t, w, events.MainSyncFailed); len(got) != 1 || got[0].NormalizedData()["outcome"] != "failed" {
		t.Fatalf("main_sync.failed = %v, want one with outcome failed", got)
	}

	w.advanceBoth(301 * time.Second)
	w.tick()
	if n := len(mainSyncSpawns(w)); n != 1 {
		t.Fatalf("main-sync spawns = %d, want the failed pair backed off", n)
	}

	pair[1] = "base2"
	w.advanceBoth(301 * time.Second)
	w.tick()
	if n := len(mainSyncSpawns(w)); n != 2 {
		t.Fatalf("main-sync spawns = %d, want a retry once the base moved", n)
	}

	fail()
	pair[0] = "head2"
	w.advanceBoth(301 * time.Second)
	w.tick()
	if n := len(mainSyncSpawns(w)); n != 3 {
		t.Fatalf("main-sync spawns = %d, want a retry once HEAD moved", n)
	}
}

// TestMainSyncARestartedSchedulerResumesTheJournalledPane: the pane a
// previous scheduler spawned is known from the `_scheduler` journal alone,
// so no duplicate is started and it is still closed on success.
func TestMainSyncARestartedSchedulerResumesTheJournalledPane(t *testing.T) {
	w, git, _ := mainSyncWorld(t, nil)
	pane := w.Zellij.AddPane(worldHomeTabID, MainSyncPaneName)
	w.record(config.SchedulerRunID, events.MainSyncStarted, map[string]any{
		"pane_id": pane, "head_sha": "head1", "base_sha": "base1", "base_ref": "origin/main", "reason": "x",
	}, events.ActorScheduler)

	w.tick()
	if len(w.Zellij.Spawns) != 0 {
		t.Fatalf("spawns = %v, want none while the journalled pane is active", w.Zellij.Spawns)
	}

	git.merged = true
	w.tick()
	if _, ok := w.Zellij.Pane(pane); ok {
		t.Errorf("journalled main-sync pane %s not closed after the merge", pane)
	}
	if n := len(schedulerEvents(t, w, events.MainSyncCompleted)); n != 1 {
		t.Errorf("main_sync.completed = %d, want 1", n)
	}
}

func TestMainSyncDisabledByTimeoutOnlyAdvises(t *testing.T) {
	w, _, _ := mainSyncWorld(t, func(c *config.Config) { c.Refresh.MainSyncTimeoutSeconds = 0 })

	report := w.tick()

	if len(w.Zellij.Spawns) != 0 || len(schedulerEvents(t, w, events.MainSyncStarted)) != 0 {
		t.Errorf("spawns = %v, want no main-sync pane when disabled", w.Zellij.Spawns)
	}
	if !hasError(report, "main-sync pane is disabled") {
		t.Errorf("errors = %v, want the advisory", report.Errors)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestMainSyncCircuitBreakerCapsConsecutiveFailuresAcrossAdvancingBase(t *testing.T) {
	w, git, pair := mainSyncWorld(t, nil)
	failLatest := func() {
		t.Helper()
		spawns := mainSyncSpawns(w)
		w.Zellij.RemovePane(spawns[len(spawns)-1].PaneID)
		w.tick()
	}

	// Three consecutive failures on head1 as BaseSHA advances: base1, base2, base3.
	w.tick()
	failLatest()
	pair[1] = "base2"
	w.advanceBoth(301 * time.Second)
	w.tick()
	failLatest()
	pair[1] = "base3"
	w.advanceBoth(301 * time.Second)
	w.tick()
	failLatest()
	if n := len(mainSyncSpawns(w)); n != 3 {
		t.Fatalf("main-sync spawns = %d, want 3 before circuit breaker trips", n)
	}

	// Advancing BaseSHA again on the same stuck HEAD must NOT spawn a 4th pane,
	// even after the sliding rate window expires.
	pair[1] = "base4"
	w.advanceBoth(2 * time.Hour)
	report := w.tick()
	if n := len(mainSyncSpawns(w)); n != 3 {
		t.Fatalf("main-sync spawns = %d, want circuit breaker to hold at 3", n)
	}
	if !hasError(report, "circuit breaker open") {
		t.Errorf("errors = %v, want circuit breaker alert", report.Errors)
	}

	// Once HEAD moves (human intervened) outside the rate window, a fresh attempt
	// is allowed and completing it resets the consecutive-failure counter.
	pair[0] = "head2"
	pair[1] = "base5"
	w.advanceBoth(301 * time.Second)
	w.tick()
	if n := len(mainSyncSpawns(w)); n != 4 {
		t.Fatalf("main-sync spawns = %d, want 4 after HEAD moved outside rate window", n)
	}
	git.merged = true
	w.tick()
	git.merged = false
	pair[0] = "head3"
	pair[1] = "base6"
	w.advanceBoth(301 * time.Second)
	report = w.tick()
	if n := len(mainSyncSpawns(w)); n != 5 {
		t.Fatalf("main-sync spawns = %d, want 5 after completion and new SHA pair", n)
	}
	if hasError(report, "circuit breaker open") {
		t.Errorf("errors = %v, want no circuit breaker alert after completion", report.Errors)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files
func TestMainSyncCircuitBreakerRateLimitsSpawnsWithinWindow(t *testing.T) {
	w, _, pair := mainSyncWorld(t, nil)
	failLatest := func() {
		t.Helper()
		spawns := mainSyncSpawns(w)
		w.Zellij.RemovePane(spawns[len(spawns)-1].PaneID)
		w.tick()
	}

	// Three spawns within the 1-hour sliding window, each on a distinct HEAD.
	for i, head := range []string{"head1", "head2", "head3"} {
		pair[0] = head
		pair[1] = "base" + head
		if i > 0 {
			w.advanceBoth(301 * time.Second)
		}
		w.tick()
		failLatest()
	}
	if n := len(mainSyncSpawns(w)); n != 3 {
		t.Fatalf("main-sync spawns = %d, want 3", n)
	}

	// A 4th spawn on a new HEAD within the same hour is blocked by the rate limit.
	pair[0] = "head4"
	pair[1] = "base4"
	w.advanceBoth(301 * time.Second)
	report := w.tick()
	if n := len(mainSyncSpawns(w)); n != 3 {
		t.Fatalf("main-sync spawns = %d, want rate limit to hold at 3 within window", n)
	}
	if !hasError(report, "circuit breaker open") {
		t.Errorf("errors = %v, want rate-limit circuit breaker alert", report.Errors)
	}

	// Once the 1-hour window clears, a new HEAD may attempt main-sync again.
	w.advanceBoth(time.Hour)
	w.tick()
	if n := len(mainSyncSpawns(w)); n != 4 {
		t.Fatalf("main-sync spawns = %d, want 4 after rate window elapsed", n)
	}
}
