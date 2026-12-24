// Phase 13 WIRED INTO THE TICK: that the phase runs at all, that its clock
// survives in the journal, that a rebase is recorded against the run it
// moved and the pane told, and that the outcomes the refresh package can
// produce reach the report the way they should.
//
// Driving internal/refresh directly is covered in that package's own suite;
// this file covers the "wired into the tick" block only.
package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refresh"
)

// -- the scripted git ------------------------------------------------------

// wiredGit is a scripted `git` that answers by SUBCOMMAND rather than by
// argv prefix. A prefix-matching
// fake (process.RecordingRunner) cannot tell "rev-list" from "status"
// apart, since every call begins with the same "git -C <path>".
//
// It speaks the refresh package's targeted-sync conversation coarsely: with
// behind > 0 one watched file (wiredPath) differs from the base ref, and a
// sync runs to completion. Rows that pin how the scheduler dispatches a
// particular outcome stub the refreshTarget seam instead (see legacyRefresh).
type wiredGit struct {
	behind     int
	dirty      bool
	fetchFails bool
	// failStderr is what a failing fetch prints on stderr.
	failStderr string
	// headAt overrides the branch symbolic-ref reports for a checkout path
	// (default sched/a1), so a test can put the primary on the base branch.
	headAt map[string]string
	// movedAt records the checkout paths whose branch a sync advanced, so
	// `rev-parse HEAD` answers differently after one.
	movedAt map[string]bool

	calls [][]string
}

// wiredPath is the one watched file the scripted base ref changes.
const wiredPath = ".lotan/skills/scheduler.md"

func newWiredGit() *wiredGit { return &wiredGit{} }

func (g *wiredGit) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	call := append([]string(nil), argv...)
	g.calls = append(g.calls, call)

	verb := ""
	switch {
	case len(argv) > 4 && argv[3] == "--literal-pathspecs":
		verb = argv[4]
	case len(argv) > 3:
		verb = argv[3]
	case len(argv) > 0:
		verb = argv[len(argv)-1]
	}

	code, out, errOut := 0, "", ""
	switch verb {
	case "fetch":
		if g.fetchFails {
			code, errOut = 128, g.failStderr
		}
	case "rev-list":
		if argvIndex(argv, "--count") >= 0 {
			out = strconv.Itoa(g.behind)
		}
	case "rev-parse":
		rev := argv[len(argv)-1]
		switch {
		case argvIndex(argv, "--absolute-git-dir") >= 0:
			out = filepath.Join(argv[2], ".gitdir")
		case rev == "HEAD":
			out = "0ld0ld"
			if g.movedAt[argv[2]] {
				out = "deadbeef"
			}
		case strings.HasPrefix(rev, "refs/heads/"):
			// No local base branch: the primary checkout, on a branch of its
			// own, has nothing to fast-forward and is passed over.
			code = 1
		case strings.HasSuffix(rev, "^{tree}"):
			out = "tree0"
		default:
			out = "base0"
		}
	case "merge-base":
		out = "base0"
	case "diff":
		if g.behind > 0 {
			out = wiredPath + "\x00"
			if argvIndex(argv, "--name-status") >= 0 {
				out = "M\x00" + wiredPath + "\x00"
			}
		}
	case "status":
		if g.dirty {
			out = " M " + wiredPath + "\x00"
		}
	case "symbolic-ref":
		out = "sched/a1"
		if b, ok := g.headAt[argv[2]]; ok {
			out = b
		}
	case "ls-tree":
		out = "100644 blob abc123\t" + wiredPath + "\x00"
	case "write-tree":
		out = "tree1"
	case "commit-tree":
		out = "deadbeef"
	case "update-ref":
		if g.movedAt == nil {
			g.movedAt = map[string]bool{}
		}
		g.movedAt[argv[2]] = true
	}
	return process.CommandResult{Argv: call, ReturnCode: code, Stdout: out, Stderr: errOut}, nil
}

// legacyRefresh replaces the refreshTarget seam for the rows that pin how the
// scheduler dispatches one particular outcome — including the legacy Rebased
// and Conflicted ones the refresh package no longer produces. It returns the
// targets the phase offered, in order, and restores the seam on cleanup.
func legacyRefresh(t *testing.T, outcome func(refresh.Target) refresh.Outcome) *[]refresh.Target {
	t.Helper()
	var seen []refresh.Target
	previous := refreshTarget
	refreshTarget = func(_ config.Config, target refresh.Target, _ process.Runner) refresh.Outcome {
		seen = append(seen, target)
		o := outcome(target)
		o.Target = target
		return o
	}
	t.Cleanup(func() { refreshTarget = previous })
	return &seen
}

// legacyRebased is a Rebased outcome of commits watched-path commits.
func legacyRebased(commits int) func(refresh.Target) refresh.Outcome {
	return func(refresh.Target) refresh.Outcome {
		return refresh.Outcome{
			Action:  refresh.Rebased,
			Detail:  fmt.Sprintf("rebased onto origin/main (%d commits of agent files)", commits),
			Commits: commits,
			Head:    "deadbeef",
		}
	}
}

// legacyConflicted is a Conflicted outcome carrying a failed rebase's line.
func legacyConflicted(stderr string) func(refresh.Target) refresh.Outcome {
	return func(refresh.Target) refresh.Outcome {
		failed := process.CommandResult{Argv: []string{"git", "rebase", "origin/main"}, ReturnCode: 1, Stderr: stderr}
		return refresh.Outcome{Action: refresh.Conflicted, Detail: failed.Describe(), JournalDetail: failed.JournalText(), Commits: 2}
	}
}

// ran reports whether any recorded call's subcommand (the elements right
// after "git -C <path>") matches verb.
func (g *wiredGit) ran(verb ...string) bool {
	for _, call := range g.calls {
		if len(call) < 3+len(verb) {
			continue
		}
		match := true
		for i, v := range verb {
			if call[3+i] != v {
				match = false
			}
		}
		if match {
			return true
		}
	}
	return false
}

func (g *wiredGit) fetches() int {
	n := 0
	for _, call := range g.calls {
		if argvIndex(call, "fetch") >= 0 {
			n++
		}
	}
	return n
}

// -- fixture ---------------------------------------------------------------

// newRefreshWorld is the world fixture with a scripted git in place of the
// recording runner. worktreesOnly makes it a
// fleet that considers its RUNS and not the checkout it
// runs from, because the primary checkout has its own rules and would put a
// second outcome in every report these assert against.
func newRefreshWorld(t *testing.T, git *wiredGit, worktreesOnly bool) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		if worktreesOnly {
			c.Refresh.IncludeRepoRoot = false
		}
	}))
	w.S.Runner = git
	return w
}

// refreshCheckout is a path that looks like a git checkout to the refresh
// package: a worktree's `.git` is a FILE pointing at the real git dir,
// which is exactly the case a naive is-a-directory check would miss.
func refreshCheckout(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("make checkout %s: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: elsewhere\n"), 0o600); err != nil {
		t.Fatalf("write .git: %v", err)
	}
	return path
}

// aRunWithAWorktree records the events that make a run one this phase will
// look at. The run carries no domain: the one fleet owns every run.
func aRunWithAWorktree(t *testing.T, w *world, path, paneID string) {
	t.Helper()
	w.record("tevel-a1", events.RunClaimed,
		map[string]any{"bead": "tevel-a1", "title": "t"}, events.ActorScheduler)
	w.record("tevel-a1", events.RunWorktreeReady,
		map[string]any{"path": path, "branch": "sched/a1"}, events.ActorScheduler)
	if paneID != "" {
		w.record("tevel-a1", events.RunSpawned,
			map[string]any{"pane_id": paneID, "tab_id": 5}, events.ActorScheduler)
		return
	}
	// Past its claim with no pane to tell: a run still claimed with no pane
	// would be handed back as stranded (handBackUnspawnedClaims).
	w.record("tevel-a1", events.RunAdopted, map[string]any{"pane_id": ""}, events.ActorScheduler)
}

// schedulerJournal is every event on the shared `_scheduler` journal.
func schedulerJournal(t *testing.T, w *world) []events.Event {
	t.Helper()
	records, err := journal.Read(w.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read the scheduler journal: %v", err)
	}
	return records
}

// -- the rows --------------------------------------------------------------

func TestRefreshWiredTheTickFetchesOncePerIntervalAndJournalsTheClock(t *testing.T) {
	git := newWiredGit()
	w := newRefreshWorld(t, git, false)

	w.tick()
	if got := git.fetches(); got != 1 {
		t.Fatalf("fetches = %d, want 1", got)
	}

	w.tick()
	if got := git.fetches(); got != 1 {
		t.Errorf("fetches = %d, want 1 — it fetched again inside the interval", got)
	}

	var stamped []events.Event
	for _, record := range schedulerJournal(t, w) {
		if record.Event == events.WorktreesFetched {
			stamped = append(stamped, record)
		}
	}
	if len(stamped) != 1 {
		t.Fatalf("worktrees.fetched entries = %d, want 1", len(stamped))
	}
	if got := stamped[0].NormalizedData()["base"]; got != "origin/main" {
		t.Errorf("stamped base = %v, want origin/main", got)
	}
}

func TestRefreshWiredARebaseIsRecordedAgainstTheRunItMoved(t *testing.T) {
	git := newWiredGit()
	legacyRefresh(t, legacyRebased(2))
	w := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

	report := w.tick()

	if got := countActions(report, RebasedKind); got != 1 {
		t.Fatalf("rebased actions = %d, want 1; actions = %v", got, report.Actions)
	}
	var moved []events.Event
	for _, record := range w.journal("tevel-a1") {
		if record.Event == events.RunRebased {
			moved = append(moved, record)
		}
	}
	if len(moved) != 1 {
		t.Fatalf("run.rebased entries = %d, want 1", len(moved))
	}
	data := moved[0].NormalizedData()
	if got, ok := dataInt(data, "commits"); !ok || got != 2 {
		t.Errorf("recorded commits = %d (readable=%v), want 2", got, ok)
	}
	if got := data["base"]; got != "origin/main" {
		t.Errorf("recorded base = %v, want origin/main", got)
	}
}

// TestRefreshWiredThePaneWhoseCheckoutMovedIsToldSo: a rebase is a change
// to the files a live agent is reading; it is the one thing here that
// happens UNDERNEATH somebody, so it is never silent.
func TestRefreshWiredThePaneWhoseCheckoutMovedIsToldSo(t *testing.T) {
	git := newWiredGit()
	legacyRefresh(t, legacyRebased(1))
	w := newRefreshWorld(t, git, true)
	pane := w.Zellij.AddPane(worldHomeTabID, "tevel-a1")
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), pane)

	w.tick()

	var told []string
	for _, written := range w.Zellij.Written {
		if written[0] == pane {
			told = append(told, written[1])
		}
	}
	if len(told) != 1 {
		t.Fatalf("lines written to %s = %d, want 1: %v", pane, len(told), told)
	}
	if !strings.Contains(told[0], "rebased onto origin/main") {
		t.Errorf("notice %q does not name the base it was rebased onto", told[0])
	}
	if !strings.Contains(told[0], "nothing uncommitted was touched") {
		t.Errorf("notice %q does not carry the reassurance", told[0])
	}
}

func TestRefreshWiredAWorktreeThatCouldNotBeMovedIsReportedNotJournalled(t *testing.T) {
	git := newWiredGit()
	git.behind, git.dirty = 2, true
	w := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

	report := w.tick()

	var skipped []Action
	for _, action := range report.Actions {
		if action.Kind == RefreshSkippedKind {
			skipped = append(skipped, action)
		}
	}
	if len(skipped) != 1 {
		t.Fatalf("refresh-skipped actions = %d, want 1; actions = %v", len(skipped), report.Actions)
	}
	if !strings.Contains(skipped[0].Detail, "dirty: "+wiredPath) {
		t.Errorf("skip detail = %q, want it to name the dirty watched path", skipped[0].Detail)
	}
	if skipped[0].RunID != "tevel-a1" {
		t.Errorf("skip run id = %q, want tevel-a1", skipped[0].RunID)
	}
	if git.ran("update-ref") {
		t.Errorf("a skipped checkout's branch was moved; calls = %v", git.calls)
	}
}

// TestRefreshWiredThePrimaryCheckoutIsPassedOverSilently guards the one
// applyRefresh arm the other wired rows cannot reach: they all run with
// include_repo_root off (worktreesOnly), precisely so the primary does not
// put a second outcome in every report they assert against — which leaves
// the arm that makes it silent untested from there.
//
// A run's skip is reported; the primary's is not. The reasons the primary
// checkout is passed over — on a branch of its own, carrying its own
// commits, dirty — are a human's standing choices about their own
// repository, true for days at a time, where a run's are about a pane doing
// work right now.
func TestRefreshWiredThePrimaryCheckoutIsPassedOverSilently(t *testing.T) {
	git := newWiredGit()
	git.behind, git.dirty = 2, true
	w := newRefreshWorld(t, git, false) // include_repo_root ON

	report := w.tick()

	// symbolic-ref is asked of the PRIMARY target (on the base ref's own
	// branch, or another?), and the scripted answer — sched/a1 with no local
	// main to fast-forward — is what makes it a Skipped outcome rather than a
	// move. Without this the row would pass for a tick that never considered
	// the primary at all.
	if !git.ran("symbolic-ref") {
		t.Fatalf("fixture is not set up: the primary checkout was never examined; calls = %v", git.calls)
	}
	if n := countActions(report, RefreshSkippedKind); n != 0 {
		t.Errorf("refresh-skipped actions = %d, want none for the primary checkout: %v", n, report.Actions)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

// TestRefreshWiredALegacyConflictIsJournalledButNoLongerRetiresTheRun: the
// scheduler still journals a Conflicted outcome as run.rebase_conflicted, but
// a targeted sync never rebases, so the run is offered again next interval.
func TestRefreshWiredALegacyConflictIsJournalledButNoLongerRetiresTheRun(t *testing.T) {
	git := newWiredGit()
	seen := legacyRefresh(t, legacyConflicted("CONFLICT"))
	w := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

	first := w.tick()
	if !hasError(first, "conflicted") {
		t.Fatalf("errors = %v, want one naming the conflict", first.Errors)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunRebaseConflicted); n != 1 {
		t.Errorf("run.rebase_conflicted entries = %d, want 1", n)
	}

	w.advance(time.Hour)
	w.tick()

	if len(*seen) != 2 {
		t.Errorf("targets offered = %d, want the run offered again", len(*seen))
	}
}

// TestRefreshWiredAFailedRefreshIsReportedAndNotRetired guards the
// applyRefresh arm FAILED: transient (an agent holding index.lock, a branch
// that moved mid-sync), so it is REPORTED and NOT journalled, and the run is
// offered again next interval.
func TestRefreshWiredAFailedRefreshIsReportedAndNotRetired(t *testing.T) {
	git := newWiredGit()
	seen := legacyRefresh(t, func(refresh.Target) refresh.Outcome {
		return refresh.Outcome{Action: refresh.Failed, Detail: "the branch moved while syncing"}
	})
	w := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

	report := w.tick()

	if !hasError(report, "could not refresh") {
		t.Errorf("errors = %v, want one naming the failed refresh", report.Errors)
	}
	if hasError(report, "conflicted") {
		t.Errorf("errors = %v, want no conflict", report.Errors)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunRebaseConflicted); n != 0 {
		t.Errorf("run.rebase_conflicted entries = %d, want none — the run stays eligible", n)
	}

	w.advance(time.Hour)
	w.tick()
	if len(*seen) != 2 {
		t.Errorf("targets offered = %d, want the run offered again", len(*seen))
	}
}

// TestRefreshWiredAnUnreadableFetchClockDeclinesRatherThanFetchingEveryTick
// is the direction `compact` takes an unreadable clock: acting late costs
// one stale interval, acting early costs a fetch every 30 seconds forever.
func TestRefreshWiredAnUnreadableFetchClockDeclinesRatherThanFetchingEveryTick(t *testing.T) {
	git := newWiredGit()
	w := newRefreshWorld(t, git, true)
	w.record(config.SchedulerRunID, events.WorktreesFetched,
		map[string]any{}, events.ActorScheduler)
	// Rewrite the stamp the fold reads into something no parser accepts.
	corruptTimestamp(t, w.Store.JournalPath(config.SchedulerRunID), "whenever")

	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if got := board.FetchedAtFor(""); got != "whenever" {
		t.Fatalf("fixture is not set up: fetched_at = %q, want the unreadable stamp", got)
	}

	report := w.tick()

	if got := git.fetches(); got != 0 {
		t.Errorf("fetches = %d, want none", got)
	}
	if !hasError(report, "unreadable fetch clock") {
		t.Errorf("errors = %v, want one naming the unreadable clock", report.Errors)
	}
	// The clock is REPLACED with a readable one, which is what keeps the
	// phase from being dead for the life of the fleet.
	board, err = w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if got := board.FetchedAtFor(""); got == "whenever" || got == "" {
		t.Errorf("fetched_at = %q, want a readable replacement stamp", got)
	}
}

// corruptTimestamp rewrites the "ts" of every line in a journal file, which
// is how an unreadable clock is produced without teaching the store to
// write one.
func corruptTimestamp(t *testing.T, path, ts string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var out strings.Builder
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode journal line: %v", err)
		}
		record["ts"] = ts
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("encode journal line: %v", err)
		}
		out.Write(encoded)
		out.WriteString("\n")
	}
	if err := os.WriteFile(path, []byte(out.String()), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
}

func TestRefreshWiredAFetchThatFailsIsReportedAndStillCostsOnePerInterval(t *testing.T) {
	git := newWiredGit()
	git.fetchFails = true
	w := newRefreshWorld(t, git, false)

	report := w.tick()

	if !hasError(report, "could not fetch") {
		t.Errorf("errors = %v, want one naming the failed fetch", report.Errors)
	}
	if git.ran("rev-list") {
		t.Errorf("nothing may be compared against refs we could not update; calls = %v", git.calls)
	}

	w.tick()

	if got := git.fetches(); got != 1 {
		t.Errorf("fetches = %d, want 1 — the clock is stamped even on failure", got)
	}
}

// TestRefreshWiredThePhaseIsOffWhenTheConfigSaysSo: `enabled = false` is
// the switch that stops the phase reaching the network at all, as against
// interval_seconds, which only spaces it out. Nothing else in the tick
// runs `git fetch`, so a single call proves the gate was consulted — and
// the clock is not stamped either, so turning the phase back on does not
// then owe an interval before the first fetch.
func TestRefreshWiredThePhaseIsOffWhenTheConfigSaysSo(t *testing.T) {
	git := newWiredGit()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Refresh.Enabled = false
		c.Refresh.IncludeRepoRoot = false
	}))
	w.S.Runner = git
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

	report := w.tick()

	if got := git.fetches(); got != 0 {
		t.Errorf("fetches = %d, want 0 — the phase is switched off", got)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none — off is not a fault", report.Errors)
	}
	for _, record := range schedulerJournal(t, w) {
		if record.Event == events.WorktreesFetched {
			t.Errorf("the fetch clock was stamped by a phase that never ran: %+v", record)
		}
	}
	// The same fixture with the phase ON fetches, which is what makes the
	// row about the gate rather than about a fixture that never had a
	// target.
	control := newRefreshWorld(t, git, true)
	aRunWithAWorktree(t, control, refreshCheckout(t, "wt/tevel-a1"), "")
	control.tick()
	if got := git.fetches(); got != 1 {
		t.Fatalf("control world fetched %d times, want 1 — the gate row proves nothing", got)
	}
}

// TestRefreshWiredAPaneThatWentAwayCostsTheRebaseNothing: notifyRebased is
// the last step of a move that already happened, so a pane that has since
// vanished must not undo it. The scheduler-family error zellij's own
// wrapper raises for a pane it cannot write to is REPORTED and swallowed,
// and the run.rebased entry stays on the journal.
func TestRefreshWiredAPaneThatWentAwayCostsTheRebaseNothing(t *testing.T) {
	git := newWiredGit()
	legacyRefresh(t, legacyRebased(1))
	w := newRefreshWorld(t, git, true)
	pane := w.Zellij.AddPane(worldHomeTabID, "tevel-a1")
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), pane)
	w.S.Mux = adaptFake(&erroringZellij{Fake: w.Zellij, writeErr: errs.Zellijf("no pane %s", pane)})

	report := w.tick()

	if !hasError(report, "could not tell the pane it was rebased") {
		t.Errorf("errors = %v, want one naming the pane that could not be told", report.Errors)
	}
	if countEvents(w.journal("tevel-a1"), events.RunRebased) != 1 {
		t.Errorf("run.rebased entries = %d, want the move still recorded",
			countEvents(w.journal("tevel-a1"), events.RunRebased))
	}
	if countActions(report, RebasedKind) != 1 {
		t.Errorf("rebased actions = %d, want 1: %v", countActions(report, RebasedKind), report.Actions)
	}
}

// TestRefreshWiredAWriteFailureThatIsNotAPaneProblemIsNotSwallowed is the
// other side of that catch: `except SchedulerError` exactly, and no wider.
// Anything outside the scheduler's own error families is a fault in THIS
// process rather than a pane that went away, and swallowing it would turn
// a broken zellij client into a fleet that silently stops telling anybody
// anything.
func TestRefreshWiredAWriteFailureThatIsNotAPaneProblemIsNotSwallowed(t *testing.T) {
	git := newWiredGit()
	legacyRefresh(t, legacyRebased(1))
	w := newRefreshWorld(t, git, true)
	pane := w.Zellij.AddPane(worldHomeTabID, "tevel-a1")
	aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), pane)
	boom := errors.New("the zellij client is broken")
	w.S.Mux = adaptFake(&erroringZellij{Fake: w.Zellij, writeErr: boom})

	_, err := w.tickErr(nil, nil)

	if !errors.Is(err, boom) {
		t.Fatalf("error = %v, want the non-scheduler write failure to propagate", err)
	}
}

// dataInt reads an integral journal-data value that may have been decoded as
// json.Number, int, int64 or float64.
func dataInt(d map[string]any, k string) (int64, bool) {
	switch v := d[k].(type) {
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		if v == float64(int64(v)) {
			return int64(v), true
		}
	}
	return 0, false
}

// TestRefreshWiredJournalFieldsCarryGitsFailureUnquoted pins tevel-cbv5w at
// both journal sites the refresh phase writes a failed command's line to:
// worktrees.fetched's "error" and run.rebase_conflicted's "reason". The
// journal's encoder escapes control bytes itself, so each field holds the
// raw JournalText line — an ESC decodes back to an ESC, not to the four
// characters %q would have left — while the tick report keeps the quoted
// Describe line.
func TestRefreshWiredJournalFieldsCarryGitsFailureUnquoted(t *testing.T) {
	const stderr = "fatal: \x1b[2J"
	quoted := `"fatal: \x1b[2J"`

	t.Run("a failed fetch", func(t *testing.T) {
		git := newWiredGit()
		git.fetchFails, git.failStderr = true, stderr
		w := newRefreshWorld(t, git, false)

		report := w.tick()

		if !hasError(report, quoted) {
			t.Errorf("errors = %v, want the quoted tail %s", report.Errors, quoted)
		}
		var got []any
		for _, record := range schedulerJournal(t, w) {
			if record.Event == events.WorktreesFetched {
				got = append(got, record.NormalizedData()["error"])
			}
		}
		if len(got) != 1 {
			t.Fatalf("worktrees.fetched entries = %d, want 1", len(got))
		}
		if e, _ := got[0].(string); !strings.HasSuffix(e, " exited 128: "+stderr) || strings.Contains(e, `"`) {
			t.Errorf("journalled error = %q, want the raw JournalText line ending %q", e, stderr)
		}
	})

	t.Run("a conflicting rebase", func(t *testing.T) {
		git := newWiredGit()
		legacyRefresh(t, legacyConflicted(stderr))
		w := newRefreshWorld(t, git, true)
		aRunWithAWorktree(t, w, refreshCheckout(t, "wt/tevel-a1"), "")

		report := w.tick()

		if !hasError(report, quoted) {
			t.Errorf("errors = %v, want the quoted tail %s", report.Errors, quoted)
		}
		var reasons []any
		for _, record := range w.journal("tevel-a1") {
			if record.Event == events.RunRebaseConflicted {
				reasons = append(reasons, record.NormalizedData()["reason"])
			}
		}
		if len(reasons) != 1 {
			t.Fatalf("run.rebase_conflicted entries = %d, want 1", len(reasons))
		}
		reason, _ := reasons[0].(string)
		if !strings.HasSuffix(reason, " exited 1: "+stderr) || strings.Contains(reason, `"`) {
			t.Errorf("journalled reason = %q, want the raw JournalText line ending %q", reason, stderr)
		}
	})
}
