// Method-level rows for revive.go, spawn.go, spawnpane.go and focus.go —
// selection exclusion, every guardrail gating a spawn, the argv the worker
// pane actually runs, and how a focused epic's scope is resolved and
// retired. Every row drives
// one method in isolation, over the package's existing fakes.
package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/zellij"
)

// -- test helpers ---------------------------------------------------------

// spawnFailingZellij overrides NewPane to fail with an errs-family error —
// the only way to provoke a zellij pane-creation failure, since zellij.Fake
// itself never returns one from NewPane (see its own doc comment: an
// unknown tab id returns a phantom id rather than an error, matching the
// real CLI's contract).
type spawnFailingZellij struct {
	*zellij.Fake
	err error
}

func (f *spawnFailingZellij) NewPane(int64, string, []string, string, bool) (string, error) {
	return "", f.err
}

// optionalProvenanceKeys are the run.spawned and run.revived keys present
// only when the build version or payload files exist; the exact key-set rows
// tolerate them without requiring them.
var optionalProvenanceKeys = map[string]bool{
	events.RunSpawnedShacharVersionKey: true,
	events.RunSpawnedAssetHashesKey:    true,
}

func mustFakeBeads(t *testing.T, s *Scheduler) *beads.Fake {
	t.Helper()
	fb, ok := s.Beads.(*beads.Fake)
	if !ok {
		t.Fatalf("s.Beads is %T, want *beads.Fake", s.Beads)
	}
	return fb
}

func mustFakeZellij(t *testing.T, s *Scheduler) *zellij.Fake {
	t.Helper()
	return fakeOf(t, s)
}

func readJournal(t *testing.T, s *Scheduler, runID string) []events.Event {
	t.Helper()
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		t.Fatalf("read journal for %s: %v", runID, err)
	}
	return records
}

func findEvent(records []events.Event, kind string) *events.Event {
	for i := range records {
		if records[i].Event == kind {
			return &records[i]
		}
	}
	return nil
}

// -- spawn: selection exclusion is fleet-wide ------------------------------

// TestSpawnPhaseSpawnExcludesEveryActiveRunFleetWide proves the exclude set
// spawn hands to selection is built from the WHOLE board (every fleet's
// active runs), not just the fleet being spawned into — the one place the full
// board is load-bearing rather than merely safe. A bead already running under a DIFFERENT domain
// (infra) must be excluded, with the exact "already has a run" reason,
// when this tick spawns for a different fleet (rust) entirely.
func TestSpawnPhaseSpawnExcludesEveryActiveRunFleetWide(t *testing.T) {
	s, _, st := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-x1"))
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false

	if _, err := st.Record("tevel-x1", events.RunClaimed,
		map[string]any{"bead": "tevel-x1", "domain": "infra"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed claim: %v", err)
	}
	if _, err := st.Record("tevel-x1", events.RunSpawned,
		map[string]any{"pane_id": "terminal_1"}, events.ActorScheduler); err != nil {
		t.Fatalf("seed spawn: %v", err)
	}
	full, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = []beads.Record{drainBead("tevel-x1", "already running under infra")}

	tabID := multiplexer.TabID("2")
	report := &TickReport{}
	if err := s.spawn(full, singleTabPlacer(s, tabID), 1, Fleet{}, nil, nil, nil, nil, report); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	if len(fb.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none — tevel-x1 is active under another fleet and must be excluded, not double-claimed", fb.Claimed)
	}
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0", report.ReadyCandidates)
	}
	want := map[string]string{"bead": "tevel-x1", "reason": "already has a run"}
	if len(report.Rejections) != 1 || !reflect.DeepEqual(report.Rejections[0], want) {
		t.Errorf("Rejections = %v, want [%v]", report.Rejections, want)
	}
}

// -- guardrailBlock ---------------------------------------------------------

func TestSpawnPhaseGuardrailBlockLabelTokens(t *testing.T) {
	cases := []struct {
		name            string
		neverUnattended []string
		labels          []string
		want            string
	}{
		{
			name:            "a bare label matches directly",
			neverUnattended: []string{"deploy"},
			labels:          []string{"deploy"},
			want:            "guardrail: [\"deploy\"] may not run unattended — work it by hand",
		},
		{
			name:            "a dimension:value label matches on the VALUE, not the dimension or the whole label",
			neverUnattended: []string{"destructive"},
			labels:          []string{"risk:destructive"},
			want:            "guardrail: [\"destructive\"] may not run unattended — work it by hand",
		},
		{
			name:            "the dimension half alone does not match its value's forbidden entry",
			neverUnattended: []string{"destructive"},
			labels:          []string{"risk:benign"},
			want:            "",
		},
		{
			name:            "no overlap at all is not blocked",
			neverUnattended: []string{"deploy"},
			labels:          []string{"backend"},
			want:            "",
		},
		{
			name:            "multiple hits render sorted",
			neverUnattended: []string{"deploy", "migration"},
			labels:          []string{"migration", "deploy"},
			want:            "guardrail: [\"deploy\" \"migration\"] may not run unattended — work it by hand",
		},
		{
			name:            "a C0-padded label blocks even though it no longer equals the guarded token",
			neverUnattended: []string{"security"},
			labels:          []string{"backend", "security\x1c"},
			want:            "guardrail: label(s) [\"security\\x1c\"] carry a control character and may not run unattended — work it by hand",
		},
		{
			name:            "a control-bearing label blocks even when no guarded token is configured",
			neverUnattended: nil,
			labels:          []string{"risk:\u0085x", "note\u2028x"},
			want:            "guardrail: label(s) [\"note\\u2028x\" \"risk:\\u0085x\"] carry a control character and may not run unattended — work it by hand",
		},
		{
			name:            "edge whitespace controls are trimmed, not treated as control-bearing",
			neverUnattended: []string{"deploy"},
			labels:          []string{"\tbackend\n"},
			want:            "",
		},
		{
			name:            "matching is case-insensitive via strings.ToLower",
			neverUnattended: []string{"Deploy"},
			labels:          []string{"deploy"},
			want:            "guardrail: [\"deploy\"] may not run unattended — work it by hand",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newTestScheduler(t)
			s.Config.Guardrails.NeverUnattended = tc.neverUnattended
			got := s.guardrailBlock(selection.Candidate{BeadID: "tevel-a1", Labels: tc.labels})
			if got != tc.want {
				t.Errorf("guardrailBlock() = %q, want %q", got, tc.want)
			}
		})
	}
}

// -- memorySnapshot ----------------------------------------------------------

func TestSpawnPhaseMemorySnapshotReadsTheProbeOnceWhenItMatters(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	calls := 0
	want := &pressure.Snapshot{}
	s.MemoryProbe = func() *pressure.Snapshot { calls++; return want }
	s.Config.Guardrails.MaxMemoryPressure = 50

	got := s.memorySnapshot([]selection.Candidate{{BeadID: "tevel-a1"}, {BeadID: "tevel-a2"}})

	if got != want {
		t.Errorf("memorySnapshot() = %v, want the probe's own value", got)
	}
	if calls != 1 {
		t.Errorf("MemoryProbe called %d times, want exactly 1", calls)
	}
}

// -- holdEveryCandidate ------------------------------------------------------

// -- spawn: pressure hold shape end to end ---------------------------------

// -- spawn: the two top-of-function guardrails --------------------------

// TestSpawnPhaseSpawnRefusesWhenWorkerCommandUnset proves spawn() fails
// BEFORE claiming anything when [worker] command is unset: an unbound worker command would otherwise claim a
// bead and immediately hand it back, every tick. Proven by what
// did NOT happen (selection never ran at all, nothing was claimed), not
// merely by the presence of an error line.
func TestSpawnPhaseSpawnRefusesWhenWorkerCommandUnset(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-a1"))
	// s.Config.Worker.Command is left at DefaultConfig's own zero value
	// (unset) — that absence is this test's whole fixture.
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false

	_, wantCfgErr := s.Config.RequireWorkerCommand()
	if wantCfgErr == nil {
		t.Fatal("fixture is not set up: RequireWorkerCommand did not fail with an unset command")
	}

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = []beads.Record{drainBead("tevel-a1", "Do a thing")}

	full := model.Board{}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}
	if err := s.spawn(full, singleTabPlacer(s, tabID), 3, Fleet{}, nil, nil, nil, nil, report); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	if len(report.Errors) != 1 || report.Errors[0] != wantCfgErr.Error() {
		t.Errorf("Errors = %v, want [%q]", report.Errors, wantCfgErr.Error())
	}
	// The fail-FIRST claim: selection must never have run at all, not
	// merely have produced zero candidates.
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0 — selection must never run", report.ReadyCandidates)
	}
	if len(fb.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", fb.Claimed)
	}
	if len(mustFakeZellij(t, s).Spawns) != 0 {
		t.Error("a pane was spawned despite [worker] command being unset")
	}
}

// TestSpawnPhaseSpawnRefusesWhenWorktreeDisabledButRequireWorktreeOn is the
// second top-of-function guardrail: panes run with permission prompts
// bypassed, so pointing one at the primary checkout (worktrees disabled)
// while guardrails.require_worktree demands isolation must refuse outright
// rather than launching into the tree a human is using.
func TestSpawnPhaseSpawnRefusesWhenWorktreeDisabledButRequireWorktreeOn(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-a1"))
	s.Config.Worker.Command = []string{"pi"} // clears the FIRST guardrail so this one is what's under test
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = true

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = []beads.Record{drainBead("tevel-a1", "Do a thing")}

	full := model.Board{}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}
	if err := s.spawn(full, singleTabPlacer(s, tabID), 3, Fleet{}, nil, nil, nil, nil, report); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	want := "guardrail: worktrees are disabled but guardrails.require_worktree is on — " +
		"refusing to launch an unattended agent in the primary checkout"
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("Errors = %v, want [%q]", report.Errors, want)
	}
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0 — selection must never run", report.ReadyCandidates)
	}
	if len(fb.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", fb.Claimed)
	}
}

// -- spawn: the admission loop's own wiring, end to end -------------------

// TestSpawnPhaseSpawnAdmitsAndStartsCandidatesWithinBudget exercises the
// wiring spawn() ITSELF owns between selection, guardrailBlock and start —
// not start() called directly (covered above) and not guardrailBlock or
// holdEveryCandidate in isolation (also covered above), but the loop that
// ties them together: a guardrail-blocked candidate must cost the budget
// nothing, an admissible one must consume it, and once free is spent the
// NEXT candidate must never be reached at all (not merely rejected) —
// exactly the shape holdEveryCandidate's own tests already pin for the
// pressure-hold path, mirrored here for the ordinary admission path.
func TestSpawnPhaseSpawnAdmitsAndStartsCandidatesWithinBudget(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-a1"), selection.BeadScope("tevel-a2"), selection.BeadScope("tevel-a3"))
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false
	s.Config.Guardrails.NeverUnattended = []string{"migration"}
	s.Config.Guardrails.MaxSpawnsPerTick = 5

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = []beads.Record{
		drainBead("tevel-a1", "guardrail-blocked: costs no budget", beads.WithLabels([]any{"migration"})),
		drainBead("tevel-a2", "admitted within budget"),
		drainBead("tevel-a3", "never reached: budget already spent"),
	}

	full := model.Board{}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}
	// free=1: exactly enough budget for ONE admissible candidate.
	if err := s.spawn(full, singleTabPlacer(s, tabID), 1, Fleet{}, nil, nil, nil, nil, report); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	if report.ReadyCandidates != 3 {
		t.Fatalf("ReadyCandidates = %d, want 3 — all three must survive selection for this to test the admission loop", report.ReadyCandidates)
	}
	if !reflect.DeepEqual(fb.Claimed, []string{"tevel-a2"}) {
		t.Errorf("Claimed = %v, want exactly [tevel-a2] — a1 is guardrail-blocked (costs no budget) and a3 is never reached once free is spent", fb.Claimed)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != SpawnedKind || report.Actions[0].RunID != "tevel-a2" {
		t.Fatalf("Actions = %+v, want exactly one %q action for tevel-a2", report.Actions, SpawnedKind)
	}

	wantRejection := map[string]string{
		"bead": "tevel-a1", "reason": "guardrail: [\"migration\"] may not run unattended — work it by hand",
	}
	found := false
	for _, r := range report.Rejections {
		if reflect.DeepEqual(r, wantRejection) {
			found = true
		}
		if r["bead"] == "tevel-a3" {
			t.Errorf("tevel-a3 appears in Rejections (%v) — it must never be REACHED once free is exhausted, not merely rejected", r)
		}
	}
	if !found {
		t.Errorf("Rejections = %v, missing the guardrail rejection for tevel-a1", report.Rejections)
	}
}

// TestSpawnPhaseSpawnAdmitsOnlyMaxSpawnsPerTickAtTheDefault is the OTHER
// half of the admission loop's stop condition: every row above sets
// MaxSpawnsPerTick=5 and bounds on `free` instead, which leaves the bound
// that actually governs production — the shipped default, 1
// (config.DefaultGuardrails) — with no coverage at all. free is set high
// here so it cannot be what stops the loop; only `started >=
// MaxSpawnsPerTick` can.
func TestSpawnPhaseSpawnAdmitsOnlyMaxSpawnsPerTickAtTheDefault(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-a1"), selection.BeadScope("tevel-a2"))
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false
	// MaxSpawnsPerTick is deliberately left UNTOUCHED at DefaultConfig's
	// own value.
	if s.Config.Guardrails.MaxSpawnsPerTick != 1 {
		t.Fatalf("fixture assumption broken: MaxSpawnsPerTick = %d, want the shipped default 1", s.Config.Guardrails.MaxSpawnsPerTick)
	}

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = []beads.Record{
		drainBead("tevel-a1", "admitted"),
		drainBead("tevel-a2", "never reached: MaxSpawnsPerTick already spent"),
	}

	full := model.Board{}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}
	// free=5: plenty of free slots, so free can never be what stops this
	// loop — only the started>=MaxSpawnsPerTick bound can.
	if err := s.spawn(full, singleTabPlacer(s, tabID), 5, Fleet{}, nil, nil, nil, nil, report); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	if !reflect.DeepEqual(fb.Claimed, []string{"tevel-a1"}) {
		t.Errorf("Claimed = %v, want exactly [tevel-a1] — tevel-a2 must never be reached once started hits MaxSpawnsPerTick", fb.Claimed)
	}
	for _, r := range report.Rejections {
		if r["bead"] == "tevel-a2" {
			t.Errorf("tevel-a2 appears in Rejections (%v) — it must never be REACHED, not merely rejected", r)
		}
	}
}

// -- revive: the merged/blocked/exhausted skip trio -------------------------

// TestSpawnPhaseReviveSkipTrio distinguishes all four of revive's early
// exits by their OBSERVABLE side effects, not merely "nothing was spawned":
// a merged run is skipped SILENTLY (no report line at all, since reap owns
// it from here), where blocked and exhausted runs each get a
// "revive-skipped" line with their own verbatim reason text, and an
// exhausted run with no recorded reason falls back to UnnamedReason
// rather than an empty string.
func TestSpawnPhaseReviveSkipTrio(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	board := model.Board{Runs: map[string]model.RunState{}}
	board.Runs["merged1"] = model.RunState{
		RunID: "merged1", BeadID: "merged1", Lifecycle: model.LifecycleRunning, Lost: true,
		PR: &model.PullRequest{State: model.PrMerged},
	}
	board.Runs["blocked1"] = model.RunState{
		RunID: "blocked1", BeadID: "blocked1", Lifecycle: model.LifecycleRunning, Lost: true,
		Blocked: true, BlockedBy: []string{"tevel-dep"},
	}
	board.Runs["exhausted1"] = model.RunState{
		RunID: "exhausted1", BeadID: "exhausted1", Lifecycle: model.LifecycleRunning, Lost: true,
		Exhausted: true, ExhaustedReason: "ran out of budget",
	}
	board.Runs["exhausted2"] = model.RunState{
		RunID: "exhausted2", BeadID: "exhausted2", Lifecycle: model.LifecycleRunning, Lost: true,
		Exhausted: true, ExhaustedReason: "",
	}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}

	if err := s.revive(board, singleTabPlacer(s, tabID), report); err != nil {
		t.Fatalf("revive: %v", err)
	}

	zfake := mustFakeZellij(t, s)
	if len(zfake.Spawns) != 0 {
		t.Fatalf("Spawns = %v, want none: every lost run here is unrevivable", zfake.Spawns)
	}
	want := []Action{
		{Kind: "revive-skipped", RunID: "blocked1", Detail: "blocked by tevel-dep"},
		{Kind: "revive-skipped", RunID: "exhausted1", Detail: "exhausted: ran out of budget"},
		{Kind: "revive-skipped", RunID: "exhausted2", Detail: "exhausted: " + UnnamedReason},
	}
	if !reflect.DeepEqual(report.Actions, want) {
		t.Errorf("Actions = %+v, want %+v (merged1 must report NOTHING)", report.Actions, want)
	}
	// THE ASSERTION THAT ACTUALLY PROVES "silently" for merged1: deleting
	// the merged check entirely (rather than reporting something for it)
	// leaves report.Actions untouched — merged1 would fall through into
	// worktreeFor/reviveOnePane instead, fail there (no worktree, no
	// worker command configured) and land in report.Errors, which the
	// Actions-only assertion above cannot see. Measured: that exact
	// mutant passed this test before this line existed.
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none — a merged run must be skipped SILENTLY, not merely without an Action", report.Errors)
	}
}

// -- revive: the successful respawn path, journalled verbatim --------------

func TestSpawnPhaseReviveRespawnsALostRun(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	runner := &process.RecordingRunner{}
	s.Runner = runner
	s.SourceFingerprint = "src123"
	s.Prompts.Worker = "prompt456"

	board := model.Board{Runs: map[string]model.RunState{}}
	board.Runs["tevel-a1"] = model.RunState{
		RunID: "tevel-a1", BeadID: "tevel-a1", Title: "Do a thing",
		Lifecycle: model.LifecycleRunning, Lost: true, Worktree: "/existing/wt",
	}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}

	if err := s.revive(board, singleTabPlacer(s, tabID), report); err != nil {
		t.Fatalf("revive: %v", err)
	}

	if len(report.Actions) != 1 || report.Actions[0].Kind != "revived" {
		t.Fatalf("Actions = %+v, want exactly one 'revived' action", report.Actions)
	}

	zfake := mustFakeZellij(t, s)
	if len(zfake.Spawns) != 1 {
		t.Fatalf("Spawns = %v, want exactly one", zfake.Spawns)
	}
	spawn := zfake.Spawns[0]
	if !spawn.CloseOnExit {
		t.Error("CloseOnExit = false, want true")
	}
	if spawn.Cwd != "/existing/wt" {
		t.Errorf("Cwd = %q, want the run's own recorded worktree, unchanged", spawn.Cwd)
	}

	records := readJournal(t, s, "tevel-a1")
	revived := findEvent(records, events.RunRevived)
	if revived == nil {
		t.Fatalf("journal = %+v, want a run.revived event", records)
	}
	wantKeys := map[string]bool{"pane_id": true, "tab_id": true, "source_fingerprint": true, "prompt_fingerprint": true, "spawn": true, "spawn_env": true, "trace_id": true,
		"spawn_budget_seconds": true, "spawn_budget_persona": true, "provider": true, "cross_family": true}
	if tid, _ := revived.Data["trace_id"].(string); !mintHex32.MatchString(tid) {
		t.Errorf("run.revived trace_id = %v, want 32 lowercase hex", revived.Data["trace_id"])
	}
	for key := range wantKeys {
		if _, ok := revived.Data[key]; !ok {
			t.Errorf("run.revived payload missing key %q: %v", key, revived.Data)
		}
	}
	for key := range revived.Data {
		if !wantKeys[key] && !optionalProvenanceKeys[key] {
			t.Errorf("run.revived payload has an unexpected key %q: %v", key, revived.Data)
		}
	}
	if revived.Data["spawn_env"] != true {
		t.Errorf("run.revived spawn_env = %v, want true", revived.Data["spawn_env"])
	}
	if revived.Data["source_fingerprint"] != "src123" {
		t.Errorf("source_fingerprint = %v, want src123", revived.Data["source_fingerprint"])
	}
	if revived.Data["prompt_fingerprint"] != "prompt456" {
		t.Errorf("prompt_fingerprint = %v, want prompt456", revived.Data["prompt_fingerprint"])
	}
	if spawnTok, _ := revived.Data["spawn"].(string); spawnTok == "" {
		t.Error("spawn token is empty")
	}
	// No orders and no direct Agy signal: anthropic and fail-closed cross_family.
	if revived.Data["provider"] != events.ProviderAnthropic || revived.Data["cross_family"] != false {
		t.Errorf("run.revived provider/cross_family = %v/%v, want anthropic/false", revived.Data["provider"], revived.Data["cross_family"])
	}
	if len(runner.Calls) != 0 {
		t.Errorf("revive runner calls = %q, want none (no settings swap)", runner.Calls)
	}
}

// TestSpawnPhaseReviveCatchesAnErrsFamilyPaneFailure is the TRUE branch of
// revive's own errors.Is(err, errs.ErrScheduler) gate (revive.go): a
// zellij pane-creation failure — errs-family — is caught into report.Errors as "revive failed", and
// revive() itself returns nil rather than propagating.
func TestSpawnPhaseReviveCatchesAnErrsFamilyPaneFailure(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Mux = adaptFake(&spawnFailingZellij{Fake: zellij.NewFake(), err: errs.Zellijf("zellij is wedged")})

	board := model.Board{Runs: map[string]model.RunState{}}
	board.Runs["tevel-a1"] = model.RunState{
		RunID: "tevel-a1", BeadID: "tevel-a1", Title: "x",
		Lifecycle: model.LifecycleRunning, Lost: true, Worktree: "/existing/wt",
	}
	tabID := multiplexer.TabID("2")
	report := &TickReport{}

	if err := s.revive(board, singleTabPlacer(s, tabID), report); err != nil {
		t.Fatalf("revive: %v, want the errs-family pane failure caught, not propagated", err)
	}
	if len(report.Actions) != 0 {
		t.Errorf("Actions = %+v, want none — a caught failure is not a 'revived' action", report.Actions)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "tevel-a1: revive failed:") {
		t.Errorf("Errors = %v, want one line naming tevel-a1 and 'revive failed:'", report.Errors)
	}
}

// -- worktreeFor: the branch that is its entire reason for existing -------

// -- start: claim / worktree / pane, and the two failure->abandon paths ----

func TestSpawnPhaseStartClaimsWorktreeAndSpawnsAPane(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.SourceFingerprint = "src123"
	s.Prompts.Worker = "prompt456"

	fb := mustFakeBeads(t, s)
	candidate := selection.Candidate{BeadID: "tevel-a1", Title: "Do a thing"}
	report := &TickReport{}

	ok, err := s.start(candidate, singleTabPlacer(s, "2"), "rust", report)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !ok {
		t.Fatal("start returned false, want true")
	}
	if len(fb.Claimed) != 1 || fb.Claimed[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", fb.Claimed)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != SpawnedKind {
		t.Fatalf("Actions = %+v, want one %q action", report.Actions, SpawnedKind)
	}
	paneID := mustFakeZellij(t, s).Spawns[0].PaneID
	if report.Actions[0].Detail != fmt.Sprintf("pane %s on branch the main checkout", paneID) {
		t.Errorf("detail = %q", report.Actions[0].Detail)
	}

	records := readJournal(t, s, "tevel-a1")
	claimed := findEvent(records, events.RunClaimed)
	if claimed == nil {
		t.Fatal("journal missing run.claimed")
	}
	if claimed.Data["bead"] != "tevel-a1" || claimed.Data["title"] != "Do a thing" || claimed.Data["domain"] != "rust" {
		t.Errorf("run.claimed data = %v, want bead/title/domain from the candidate and owns", claimed.Data)
	}
	if findEvent(records, events.RunWorktreeReady) != nil {
		t.Error("journal has run.worktree_ready despite worktrees being disabled")
	}
	spawned := findEvent(records, events.RunSpawned)
	if spawned == nil {
		t.Fatal("journal missing run.spawned")
	}
	wantKeys := map[string]bool{
		"pane_id": true, "tab_id": true, "cwd": true,
		"source_fingerprint": true, "prompt_fingerprint": true, "spawn": true,
		"spawn_env":            true,
		"spawn_budget_seconds": true, "spawn_budget_persona": true,
		"provider": true, "cross_family": true,
	}
	for key := range spawned.Data {
		if !wantKeys[key] && !optionalProvenanceKeys[key] {
			t.Errorf("run.spawned payload has an unexpected key %q: %v", key, spawned.Data)
		}
	}
	for key := range wantKeys {
		if _, ok := spawned.Data[key]; !ok {
			t.Errorf("run.spawned payload missing key %q: %v", key, spawned.Data)
		}
	}
	if spawned.Data["spawn_env"] != true {
		t.Errorf("run.spawned spawn_env = %v, want true", spawned.Data["spawn_env"])
	}
	// THE VALUES, not merely the keys — a swapped or hardcoded field
	// would still satisfy the key-presence checks above.
	if spawned.Data["pane_id"] != paneID {
		t.Errorf("run.spawned pane_id = %v, want %q", spawned.Data["pane_id"], paneID)
	}
	if spawned.Data["cwd"] != s.Config.RepoRoot {
		t.Errorf("run.spawned cwd = %v, want %q (worktrees disabled)", spawned.Data["cwd"], s.Config.RepoRoot)
	}
	if spawned.Data["source_fingerprint"] != "src123" {
		t.Errorf("run.spawned source_fingerprint = %v, want src123", spawned.Data["source_fingerprint"])
	}
	if spawned.Data["prompt_fingerprint"] != "prompt456" {
		t.Errorf("run.spawned prompt_fingerprint = %v, want prompt456", spawned.Data["prompt_fingerprint"])
	}
	if spawnTok, _ := spawned.Data["spawn"].(string); spawnTok == "" {
		t.Error("run.spawned spawn token is empty")
	}
	if spawned.Data["provider"] != events.ProviderAnthropic || spawned.Data["cross_family"] != false {
		t.Errorf("run.spawned provider/cross_family = %v/%v, want anthropic/false", spawned.Data["provider"], spawned.Data["cross_family"])
	}

	if tid, _ := claimed.Data["trace_id"].(string); !mintHex32.MatchString(tid) {
		t.Errorf("run.claimed trace_id = %v, want 32 lowercase hex", claimed.Data["trace_id"])
	}
}

func TestSpawnPhaseStartReportsClaimFailureWithoutAbandoning(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	fb := mustFakeBeads(t, s)
	fb.ClaimError = errs.Beadsf("bd is down")
	report := &TickReport{}

	ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if ok {
		t.Fatal("start returned true, want false")
	}
	if len(fb.Released) != 0 {
		t.Errorf("Released = %v, want none — a bead never claimed must not be released", fb.Released)
	}
	want := "tevel-a1: claim failed: " + fb.ClaimError.Error()
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("Errors = %v, want [%q]", report.Errors, want)
	}
}

func TestSpawnPhaseStartAbandonsOnWorktreeFailure(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = true
	// {bogus} is not one of the two placeholders worktree templates carry
	// (slug, bead) — internal/worktrees.formatTemplate refuses it as an
	// errs.Configf error, which IS errs-family and so is CAUGHT by the
	// gate below, same as spawnPane's own gate. This exercises the gate's
	// TRUE branch; the two tests immediately following exercise its FALSE
	// branch (a plain, non-errs-family failure out of makeWorktree, which
	// must propagate instead — see the gate's own comment for why it
	// exists at all: the scheduler-error catch around makeWorktree must not
	// swallow every failure worktree creation can return, just as it does
	// not for spawnPane's WorkerArgv).
	s.Config.Worktree.NameTemplate = "{bogus}"

	fb := mustFakeBeads(t, s)
	report := &TickReport{}

	ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)
	if err != nil {
		t.Fatalf("start: %v, want the worktree failure caught and abandoned, not propagated", err)
	}
	if ok {
		t.Fatal("start returned true, want false")
	}
	if len(fb.Released) != 1 || fb.Released[0] != "tevel-a1" {
		t.Errorf("Released = %v, want [tevel-a1] — a worktree failure must hand the bead back", fb.Released)
	}
	if fb.Statuses["tevel-a1"] != beads.StatusOpen {
		t.Errorf("Statuses[tevel-a1] = %q, want %q", fb.Statuses["tevel-a1"], beads.StatusOpen)
	}
	if len(mustFakeZellij(t, s).Spawns) != 0 {
		t.Error("a pane was spawned despite the worktree failing")
	}
}

// nonCommandFailedRunner returns a PLAIN, non-*process.CommandFailed error
// for a "git worktree add" call and a bare success for everything else —
// the ONLY way to reach internal/worktrees.Ensure's own
// `!errors.As(addErr, &cf)` branch at all: every failure the real Runner
// (execRunner, process.Default) can produce — a non-zero exit, a missing
// binary, a timeout — is turned into a *process.CommandFailed by
// finalize() before Run ever returns, so that branch is UNREACHABLE
// against the real Runner in any environment, root or not. A plain error
// there models an OS error from BELOW the subprocess boundary entirely (a
// full disk, a vanished mount) — the shape this package's Runner
// contract cannot produce, but which the gate this pins exists to survive
// anyway rather than assume can never happen.
type nonCommandFailedRunner struct {
	err error
}

func (r nonCommandFailedRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	for _, arg := range argv {
		if arg == "add" {
			return process.CommandResult{}, r.err
		}
	}
	return process.CommandResult{ReturnCode: 0}, nil
}

// TestSpawnPhaseStartPropagatesANonCommandFailedWorktreeCreationError is
// the FALSE branch of the gate TestSpawnPhaseStartAbandonsOnWorktreeFailure
// pins the TRUE branch of: a plain (non-errs) failure out of makeWorktree
// must propagate out of start(), exactly like WorkerArgv's own plain error,
// rather than being folded into a reported abandon — but the run is still
// released, so the bead is not left claimed with no pane.
func TestSpawnPhaseStartPropagatesANonCommandFailedWorktreeCreationError(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = true
	s.Config.Worktree.Root = t.TempDir()
	plainErr := errors.New("disk exploded")
	s.Runner = nonCommandFailedRunner{err: plainErr}

	fb := mustFakeBeads(t, s)
	report := &TickReport{}

	_, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)

	if !errors.Is(err, plainErr) {
		t.Fatalf("start err = %v, want it to propagate %v unchanged", err, plainErr)
	}
	if errors.Is(err, errs.ErrScheduler) {
		t.Errorf("err = %v matches errs.ErrScheduler, want a plain error to propagate untouched", err)
	}
	if !slices.Equal(fb.Released, []string{"tevel-a1"}) {
		t.Errorf("Released = %v, want [tevel-a1] — a propagating failure still hands the bead back", fb.Released)
	}
	assertRunReleased(t, s, "tevel-a1", "worktree creation failed: disk exploded")
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none — a propagating failure is not swallowed into the report", report.Errors)
	}
	if len(fb.Claimed) != 1 || fb.Claimed[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1] — the claim happens before worktree creation and is unaffected", fb.Claimed)
	}
}

// TestSpawnPhaseMakeWorktreeReportsSetupFailures pins makeWorktree's other
// report-only path: a [worktree] setup_commands failure does not error the
// tick at all (worktrees.Ensure's own SetupFailures are non-fatal by
// design), it is reported via report.Errors with the run id and "worktree
// setup:" — the same shape TestSpawnPhaseStartClaimsWorktreeAndSpawnsAPane
// separately proves ABSENT when worktrees are disabled. A
// process.RecordingRunner scripts a successful "git worktree add" and a
// failing setup command entirely synthetically — no real filesystem
// worktree is ever created, which is fine here: this test is about
// makeWorktree's error-line formatting over Ensure's return value, not
// about worktree creation itself.
func TestSpawnPhaseMakeWorktreeReportsSetupFailures(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worktree.Enabled = true
	s.Config.Worktree.Root = t.TempDir()
	s.Config.Worktree.SetupCommands = [][]string{{"setup-check", "--verify"}}

	runner := &process.RecordingRunner{}
	runner.Register([]string{"git"}, "", 0)
	runner.Register([]string{"setup-check", "--verify"}, "boom", 1)
	s.Runner = runner

	report := &TickReport{}
	_, _, err := s.makeWorktree("tevel-a1", report)
	if err != nil {
		t.Fatalf("makeWorktree: %v", err)
	}

	if len(report.Errors) != 1 {
		t.Fatalf("Errors = %v, want exactly one setup-failure line", report.Errors)
	}
	if !strings.Contains(report.Errors[0], "tevel-a1: worktree setup:") {
		t.Errorf("Errors[0] = %q, want it to name the run and %q", report.Errors[0], "worktree setup:")
	}
}

func TestSpawnPhaseStartAbandonsOnPaneFailure(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Mux = adaptFake(&spawnFailingZellij{Fake: zellij.NewFake(), err: errs.Zellijf("zellij is wedged")})

	fb := mustFakeBeads(t, s)
	report := &TickReport{}

	ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)
	if err != nil {
		t.Fatalf("start: %v, want the pane failure caught and abandoned, not propagated", err)
	}
	if ok {
		t.Fatal("start returned true, want false")
	}
	if len(fb.Released) != 1 || fb.Released[0] != "tevel-a1" {
		t.Errorf("Released = %v, want [tevel-a1] — a pane failure must hand the bead back", fb.Released)
	}
}

// TestSpawnPhaseStartPropagatesAnArgvTemplateFailure is the discriminating
// row for the one deliberate exception: an unknown {name} in [worker]
// command is a config-template failure that is a plain error, not a
// scheduler-family one, so it must genuinely PROPAGATE out of start rather
// than being swallowed into a reported abandon the way every other
// spawnPane failure is. Proven by the returned error and the absent
// report.Errors entry — a silent catch here would pass a superficial
// "start failed" check while getting this specific behaviour backwards.
// The run is still released first (tevel-mmt3jw.67): propagating must not
// leave the bead claimed with no pane.
func TestSpawnPhaseStartPropagatesAnArgvTemplateFailure(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi", "{nope}"}
	s.Config.Worktree.Enabled = false
	fb := mustFakeBeads(t, s)
	report := &TickReport{}

	_, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)

	if err == nil {
		t.Fatal("start returned nil error, want the argv template failure to propagate")
	}
	if errors.Is(err, errs.ErrScheduler) {
		t.Errorf("err = %v matches errs.ErrScheduler, want a plain (non-errs) error", err)
	}
	if !slices.Equal(fb.Released, []string{"tevel-a1"}) {
		t.Errorf("Released = %v, want [tevel-a1] — a propagating failure still hands the bead back", fb.Released)
	}
	assertRunReleased(t, s, "tevel-a1", "pane spawn failed: ")
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none — a propagating failure is not swallowed into the report", report.Errors)
	}
	// The claim itself DID happen (it is unconditional, before the
	// worktree/pane step) — this is not a claim-failure test.
	if len(fb.Claimed) != 1 || fb.Claimed[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", fb.Claimed)
	}
}

// -- WorkerArgv --------------------------------------------------------------

func TestSpawnPhaseWorkerArgvAllSevenPlaceholders(t *testing.T) {
	s, _, st := newTestScheduler(t)
	s.Config.Worker.Command = []string{
		"pi",
		"--bead={bead}",
		"--title={title}",
		"--worktree={worktree}",
		"--run-dir={run_dir}",
		"--journal={journal}",
		"--repo={repo}",
		"--grants={grants}",
	}

	argv, err := s.WorkerArgv("tevel-a1", "Do a thing", "/wt/tevel-a1", "spawn-tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}

	agentStart := len(argv) - 8 // "pi" + 7 substituted flags
	agent := argv[agentStart:]
	want := []string{
		"pi",
		"--bead=tevel-a1",
		"--title=Do a thing",
		"--worktree=/wt/tevel-a1",
		"--run-dir=" + s.Config.RunDir("tevel-a1"),
		"--journal=" + st.JournalPath("tevel-a1"),
		"--repo=" + s.Config.RepoRoot,
		"--grants=" + config.GrantsSentence,
	}
	if !reflect.DeepEqual(agent, want) {
		t.Errorf("agent argv = %v, want %v", agent, want)
	}
}

func TestSpawnPhaseWorkerArgvUnbalancedBraceIsAlsoAPlainError(t *testing.T) {
	cases := []struct {
		name string
		part string
	}{
		{"unbalanced opening brace", "--flag={bead"},
		// The '}' arm of argvTemplate — a bare closing brace with no
		// matching '{' before it — is a separate branch from the '{'
		// arm above and needs its own row; neither implies the other.
		{"unbalanced closing brace", "--flag=}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newTestScheduler(t)
			s.Config.Worker.Command = []string{"pi", tc.part}

			_, err := s.WorkerArgv("tevel-a1", "t", "wt", "tok", false, "", "", "")
			if err == nil {
				t.Fatalf("WorkerArgv returned nil error for %q, want one for the unbalanced brace", tc.part)
			}
			if errors.Is(err, errs.ErrScheduler) {
				t.Errorf("err = %v matches errs.ErrScheduler, want a plain error", err)
			}
		})
	}
}

func TestSpawnPhaseWorkerArgvDoubledBracesAreLiteral(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi", "{{{bead}}}"}

	argv, err := s.WorkerArgv("tevel-a1", "t", "wt", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	if got := argv[len(argv)-1]; got != "{tevel-a1}" {
		t.Errorf("last agent token = %q, want {tevel-a1}", got)
	}
}

func TestSpawnPhaseWorkerArgvLingerPairing(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}

	withLinger, err := s.WorkerArgv("b", "t", "wt", "tok", true, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv(linger=true): %v", err)
	}
	withoutLinger, err := s.WorkerArgv("b", "t", "wt", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv(linger=false): %v", err)
	}

	if !argvContains(withLinger, "--linger") {
		t.Errorf("linger=true argv = %v, want --linger present", withLinger)
	}
	if argvContains(withoutLinger, "--linger") {
		t.Errorf("linger=false argv = %v, want --linger absent", withoutLinger)
	}
}

// TestSpawnPhaseSpawnPaneLingerMatchesCloseOnExit proves the ONE decision
// spawnPane's doc comment describes: production spawnPane hardcodes
// closeOnExit=true, and this pins that the SAME call site's argv carries
// --linger, so the two halves cannot drift apart the way they once did
// (docs/scheduler.md's own history of this exact pairing bug).
func TestSpawnPhaseSpawnPaneLingerMatchesCloseOnExit(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false

	if _, _, err := s.spawnPane("tevel-a1", "Do a thing", "/wt", singleTabPlacer(s, "2"), nil, "tok", "", paneModel{}, 0, &TickReport{}); err != nil {
		t.Fatalf("spawnPane: %v", err)
	}

	spawn := mustFakeZellij(t, s).Spawns[0]
	if !spawn.CloseOnExit {
		t.Fatal("CloseOnExit = false, want true")
	}
	if !argvContains(spawn.Argv, "--linger") {
		t.Errorf("argv = %v, want --linger present alongside CloseOnExit=true", spawn.Argv)
	}
}

// TestSpawnPhaseSpawnPaneSuppliedRunStateIsUsedOverSynthesized pins
// spawnPane's supplied-run branch: a
// SUPPLIED RunState's flags (Blocked here) reach the rendered pane title
// through naming.RenderPaneTitle, where a synthesized one (the nil path,
// used by start()'s fresh-claim flow) carries none of them — it exists
// only to name the bead and the task text.
func TestSpawnPhaseSpawnPaneSuppliedRunStateIsUsedOverSynthesized(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}

	supplied := &model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1", Title: "Do a thing", Blocked: true}
	suppliedPaneID, _, err := s.spawnPane("tevel-a1", "Do a thing", "/wt", singleTabPlacer(s, "2"), supplied, "tok1", "", paneModel{}, 0, &TickReport{})
	if err != nil {
		t.Fatalf("spawnPane(supplied): %v", err)
	}
	synthesizedPaneID, _, err := s.spawnPane("tevel-a1", "Do a thing", "/wt", singleTabPlacer(s, "2"), nil, "tok2", "", paneModel{}, 0, &TickReport{})
	if err != nil {
		t.Fatalf("spawnPane(nil): %v", err)
	}

	zfake := mustFakeZellij(t, s)
	suppliedPane, ok := zfake.Pane(suppliedPaneID)
	if !ok {
		t.Fatalf("no pane recorded for %s", suppliedPaneID)
	}
	synthesizedPane, ok := zfake.Pane(synthesizedPaneID)
	if !ok {
		t.Fatalf("no pane recorded for %s", synthesizedPaneID)
	}

	marker := s.Config.Zellij.BlockedMarker
	if !strings.Contains(suppliedPane.Title, marker) {
		t.Errorf("supplied-RunState title = %q, want it to carry the blocked marker %q", suppliedPane.Title, marker)
	}
	if strings.Contains(synthesizedPane.Title, marker) {
		t.Errorf("synthesized-RunState title = %q, must NOT carry the blocked marker — nil carries none of the caller's flags", synthesizedPane.Title)
	}
}

func TestSpawnPhaseWorkerArgvReserveExtraPresenceAndAbsence(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.RepoRoot = "/repo"
	s.Config.StateDir = "/repo/.scheduler"

	s.ReserveExtra = 0
	withoutReserve, err := s.WorkerArgv("tevel-a1", "t", "wt", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	wantWithout := []string{
		"/exe",
		"--repo", "/repo", "--state-dir", "/repo/.scheduler",
		"worker", "--run", "tevel-a1", "--spawn", "tok",
		"--", "pi",
	}
	withoutReserve[0] = "/exe" // normalize the real os.Executable() path
	if !reflect.DeepEqual(withoutReserve, wantWithout) {
		t.Errorf("reserve_extra=0 argv = %v, want %v", withoutReserve, wantWithout)
	}

	s.ReserveExtra = 2
	withReserve, err := s.WorkerArgv("tevel-a1", "t", "wt", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	wantWith := []string{
		"/exe",
		"--repo", "/repo", "--state-dir", "/repo/.scheduler",
		"worker", "--run", "tevel-a1", "--spawn", "tok",
		"--reserve-extra", "2",
		"--", "pi",
	}
	withReserve[0] = "/exe"
	if !reflect.DeepEqual(withReserve, wantWith) {
		t.Errorf("reserve_extra=2 argv = %v, want %v", withReserve, wantWith)
	}
}

func TestSpawnPhaseWorkerArgvConfiguredWrapperPassesThroughVerbatim(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worker.Wrapper = []string{"custom-wrapper", "--flag"}

	argv, err := s.WorkerArgv("tevel-a1", "t", "wt", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	if argv[0] != "custom-wrapper" || argv[1] != "--flag" {
		t.Errorf("argv = %v, want it to start with the configured wrapper verbatim", argv)
	}
}

func argvContains(argv []string, token string) bool {
	for _, a := range argv {
		if a == token {
			return true
		}
	}
	return false
}

// -- focus: end conditions and the bd-failure conservative arm -------------

func TestSpawnPhaseFocusScopeClosedEpicEndsFocus(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	fb := mustFakeBeads(t, s)
	fb.Statuses["epic1"] = beads.StatusClosed

	board := model.Board{Focuses: []model.Focus{{Epic: "epic1", SetBy: "aaron", SetAt: "2026-01-01"}}}
	report := &TickReport{}

	scopes, err := s.focusScopes(board, report)
	if err != nil {
		t.Fatalf("focusScopes: %v", err)
	}
	if len(scopes) != 0 {
		t.Errorf("scopes = %+v, want none", scopes)
	}
	if len(report.Actions) != 1 || report.Actions[0].Kind != "focus-cleared" {
		t.Fatalf("Actions = %+v, want one focus-cleared action", report.Actions)
	}
	wantDetail := "the epic is closed; the fleet is back on the ordinary backlog"
	if report.Actions[0].Detail != wantDetail {
		t.Errorf("detail = %q, want %q", report.Actions[0].Detail, wantDetail)
	}

	records := readJournal(t, s, config.SchedulerRunID)
	cleared := findEvent(records, events.FocusCleared)
	if cleared == nil {
		t.Fatal("journal missing focus.cleared")
	}
	if cleared.Data["epic"] != "epic1" || cleared.Data["reason"] != "the epic is closed" {
		t.Errorf("focus.cleared data = %v", cleared.Data)
	}
}

// TestSpawnPhaseFocusScopeBdFailureConservativeArm proves the conservative
// fallback selects NOTHING (a scope whose only member is the epic itself,
// which selection.StructuralVeto refuses as a container) rather than
// falling back to the ordinary backlog — and that this arm is reached only
// for an errs-family failure, distinguished from the propagate path a
// later test in this file pins.
func TestSpawnPhaseFocusScopeBdFailureConservativeArm(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	fb := mustFakeBeads(t, s)
	fb.ReadError = errs.Beadsf("bd is down")

	board := model.Board{Focuses: []model.Focus{{Epic: "epic1"}}}
	report := &TickReport{}

	scopes, err := s.focusScopes(board, report)
	if err != nil {
		t.Fatalf("focusScopes: %v, want the bd failure caught, not propagated", err)
	}
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want the conservative epic-only scope", scopes)
	}
	scope := scopes[0]
	if len(report.Focuses) != 0 {
		t.Errorf("report.Focuses = %v, want none for an unreadable drain", report.Focuses)
	}
	if scope.Epic != "epic1" {
		t.Errorf("scope.Epic = %q, want epic1", scope.Epic)
	}
	if len(scope.Members) != 1 {
		t.Errorf("scope.Members = %v, want exactly {epic1}", scope.Members)
	}
	if _, ok := scope.Members["epic1"]; !ok {
		t.Error("scope.Members does not contain the epic itself")
	}
	if len(scope.Allowed) != 0 {
		t.Errorf("scope.Allowed = %v, want none", scope.Allowed)
	}
	want := fmt.Sprintf(
		"focus %s: cannot read the epic from bd (%v) — selecting nothing for it this tick rather than falling back to the backlog",
		"epic1", fb.ReadError)
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("Errors = %v, want [%q]", report.Errors, want)
	}
}

// TestSpawnPhaseFocusScopePropagatesANonSchedulerError is the propagate
// path TestSpawnPhaseFocusScopeBdFailureConservativeArm's own doc comment
// names — a bd failure that is NOT errs-family (unlike errs.Beadsf above)
// must escape focusScopes entirely rather than being folded into the
// conservative fallback, just as anything outside that family
// propagates uncaught.
func TestSpawnPhaseFocusScopePropagatesANonSchedulerError(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	fb := mustFakeBeads(t, s)
	fb.ReadError = errors.New("bd binary not found")

	board := model.Board{Focuses: []model.Focus{{Epic: "epic1"}}}
	report := &TickReport{}

	scopes, err := s.focusScopes(board, report)

	if !errors.Is(err, fb.ReadError) {
		t.Fatalf("focusScopes err = %v, want it to propagate %v unchanged", err, fb.ReadError)
	}
	if scopes != nil {
		t.Errorf("scopes = %+v, want nil on a propagating failure", scopes)
	}
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none — a propagating failure is not swallowed into the report", report.Errors)
	}
}

func TestSpawnPhaseFocusScopeSuccessBuildsScopeAndReportFocus(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	fb := mustFakeBeads(t, s)
	fb.Statuses["epic1"] = beads.StatusOpen
	fb.Records["epic1"] = beads.Bead("epic1", "Epic title")
	fb.ChildrenByParent["epic1"] = []beads.Record{beads.Bead("child1", "Child 1")}

	board := model.Board{Focuses: []model.Focus{{
		Epic: "epic1", SetBy: "aaron", SetAt: "2026-01-01T00:00:00Z", Note: "drain it",
		Allowed: []string{"child2"},
	}}}
	report := &TickReport{}

	scopes, err := s.focusScopes(board, report)
	if err != nil {
		t.Fatalf("focusScopes: %v", err)
	}
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want one real scope", scopes)
	}
	scope := scopes[0]
	if len(scope.Members) != 2 {
		t.Errorf("scope.Members = %v, want {epic1, child1}", scope.Members)
	}
	for _, want := range []string{"epic1", "child1"} {
		if _, ok := scope.Members[want]; !ok {
			t.Errorf("scope.Members missing %q: %v", want, scope.Members)
		}
	}
	if len(scope.Allowed) != 1 {
		t.Errorf("scope.Allowed = %v, want {child2}", scope.Allowed)
	}
	if _, ok := scope.Allowed["child2"]; !ok {
		t.Error("scope.Allowed does not contain child2")
	}

	if len(report.Focuses) != 1 {
		t.Fatal("report.Focuses has no single entry, want the drain payload")
	}
	focus := report.Focuses[0]
	if focus["epic"] != "epic1" || focus["title"] != "Epic title" ||
		focus["set_by"] != "aaron" || focus["note"] != "drain it" ||
		focus["unfinished"] != 1 || focus["ready"] != 0 || focus["active"] != 0 {
		t.Errorf("report.Focuses[0] = %v", focus)
	}
	awaiting, ok := focus["awaiting_consent"].([]map[string]string)
	if !ok || len(awaiting) != 0 {
		t.Errorf("focus[awaiting_consent] = %v, want an empty (not nil) slice", focus["awaiting_consent"])
	}
}

// assertRunReleased checks runID's journal ends in a run.released whose
// reason starts with reasonPrefix.
func assertRunReleased(t *testing.T, s *Scheduler, runID, reasonPrefix string) {
	t.Helper()
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		t.Fatalf("read %s journal: %v", runID, err)
	}
	if len(records) == 0 {
		t.Fatalf("%s journal is empty, want a run.released", runID)
	}
	last := records[len(records)-1]
	reason := fmt.Sprint(last.Data["reason"])
	if last.Event != events.RunReleased || !strings.HasPrefix(reason, reasonPrefix) {
		t.Errorf("last %s event = %s %q, want %s with reason prefix %q", runID, last.Event, reason, events.RunReleased, reasonPrefix)
	}
}

// TestSpawnPhaseStartReleasesWhenTheClaimCannotBeJournalled: a claim the
// journal never recorded has no run for a later tick to release or revive,
// so start hands the bead back itself before failing (tevel-mmt3jw.67).
func TestSpawnPhaseStartReleasesWhenTheClaimCannotBeJournalled(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	fb := mustFakeBeads(t, s)
	report := &TickReport{}
	blockRunJournal(t, s, "tevel-a1")

	_, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)

	if err == nil {
		t.Fatal("start returned nil error, want the journal failure to propagate")
	}
	if !slices.Equal(fb.Released, []string{"tevel-a1"}) {
		t.Errorf("Released = %v, want [tevel-a1]", fb.Released)
	}
	if fb.Statuses["tevel-a1"] != beads.StatusOpen {
		t.Errorf("Statuses[tevel-a1] = %q, want %q", fb.Statuses["tevel-a1"], beads.StatusOpen)
	}
	if len(mustFakeZellij(t, s).Spawns) != 0 {
		t.Error("a pane was spawned despite the claim never being journalled")
	}
}

// TestSpawnPhaseStartJoinsAFailedBeadReleaseOntoTheJournalError: when the
// hand-back fails too, both failures reach the caller.
func TestSpawnPhaseStartJoinsAFailedBeadReleaseOntoTheJournalError(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	releaseErr := errs.Beadsf("bd is down")
	s.Beads = releaseFailingBeads{Fake: mustFakeBeads(t, s), err: releaseErr}
	blockRunJournal(t, s, "tevel-a1")

	_, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", &TickReport{})

	if err == nil || !errors.Is(err, releaseErr) || !strings.Contains(err.Error(), "tevel-a1: could not release bead: ") {
		t.Fatalf("start err = %v, want the journal failure joined with the release failure", err)
	}
}

// TestSpawnPhaseStartJoinsAFailedRunReleaseOntoAPropagatedError: a
// propagating spawn failure whose own release cannot be journalled returns
// both, the original first.
func TestSpawnPhaseStartJoinsAFailedRunReleaseOntoAPropagatedError(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Mux = adaptFake(&journalBlockingZellij{Fake: zellij.NewFake(), t: t, s: s, runID: "tevel-a1"})

	_, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", &TickReport{})

	if err == nil || !strings.Contains(err.Error(), "tevel-a1: could not release the run: ") {
		t.Fatalf("start err = %v, want the release failure joined on", err)
	}
	if errors.Is(err, errs.ErrScheduler) {
		t.Errorf("err = %v matches errs.ErrScheduler, want the plain pane failure kept", err)
	}
	if !strings.HasPrefix(err.Error(), "pane exploded") {
		t.Errorf("err = %q, want the original failure first", err)
	}
}

// releaseFailingBeads is a beads.Fake whose Release fails.
type releaseFailingBeads struct {
	*beads.Fake
	err error
}

func (b releaseFailingBeads) Release(string, string) error { return b.err }

// blockRunJournal makes every append to runID's journal fail, skipping as
// root (root writes a read-only file).
func blockRunJournal(t *testing.T, s *Scheduler, runID string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	path := s.Store.JournalPath(runID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o400); err != nil {
		t.Fatal(err)
	}
}

// journalBlockingZellij fails NewPane with a plain error after making
// runID's journal unwritable, so the run's own release cannot be recorded.
type journalBlockingZellij struct {
	*zellij.Fake
	t     *testing.T
	s     *Scheduler
	runID string
}

func (z *journalBlockingZellij) NewPane(int64, string, []string, string, bool) (string, error) {
	if os.Geteuid() == 0 {
		z.t.Skip("root writes a read-only file")
	}
	if err := os.Chmod(z.s.Store.JournalPath(z.runID), 0o400); err != nil {
		z.t.Fatal(err)
	}
	return "", errors.New("pane exploded")
}

// -- spawn-time provenance -------------------------------------------------

// assetHashesOf reads an event's asset_hashes object as path -> hash.
func assetHashesOf(t *testing.T, ev *events.Event) map[string]string {
	t.Helper()
	raw, ok := ev.Data[events.RunSpawnedAssetHashesKey].(map[string]any)
	if !ok {
		t.Fatalf("%s %s = %#v, want an object", ev.Event, events.RunSpawnedAssetHashesKey, ev.Data[events.RunSpawnedAssetHashesKey])
	}
	got := map[string]string{}
	for path, v := range raw {
		hash, _ := v.(string)
		got[path] = hash
	}
	return got
}

func TestSpawnPhaseSpawnedJournalsVersionAndAssetHashesWhenPresent(t *testing.T) {
	installBuildVersion(t, "v1.2.3")
	formulaA, _, persona := payloadAssets(t)
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	writeAsset(t, s.Config.RepoRoot, formulaA, "formula a")
	writeAsset(t, s.Config.RepoRoot, persona, "persona")

	ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "Do a thing"}, singleTabPlacer(s, "2"), "rust", &TickReport{})
	if err != nil || !ok {
		t.Fatalf("start = %v, %v, want true, nil", ok, err)
	}

	spawned := findEvent(readJournal(t, s, "tevel-a1"), events.RunSpawned)
	if spawned == nil {
		t.Fatal("journal missing run.spawned")
	}
	if got := spawned.Data[events.RunSpawnedShacharVersionKey]; got != "v1.2.3" {
		t.Errorf("run.spawned shachar_version = %v, want v1.2.3", got)
	}
	want := map[string]string{formulaA: sha256Hex("formula a"), persona: sha256Hex("persona")}
	if got := assetHashesOf(t, spawned); !reflect.DeepEqual(got, want) {
		t.Errorf("run.spawned asset_hashes = %v, want %v", got, want)
	}
}

func TestSpawnPhaseSpawnedAndRevivedOmitProvenanceKeysWhenThereIsNone(t *testing.T) {
	installBuildVersion(t, "")
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Runner = &process.RecordingRunner{}

	ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "Do a thing"}, singleTabPlacer(s, "2"), "rust", &TickReport{})
	if err != nil || !ok {
		t.Fatalf("start = %v, %v, want true, nil", ok, err)
	}
	board := model.Board{Runs: map[string]model.RunState{"tevel-a2": {
		RunID: "tevel-a2", BeadID: "tevel-a2", Title: "Lost", Lifecycle: model.LifecycleRunning,
		Lost: true, Worktree: t.TempDir(),
	}}}
	if err := s.revive(board, singleTabPlacer(s, "2"), &TickReport{}); err != nil {
		t.Fatalf("revive: %v", err)
	}

	for runID, kind := range map[string]string{"tevel-a1": events.RunSpawned, "tevel-a2": events.RunRevived} {
		ev := findEvent(readJournal(t, s, runID), kind)
		if ev == nil {
			t.Fatalf("%s journal missing %s", runID, kind)
		}
		for _, key := range []string{events.RunSpawnedShacharVersionKey, events.RunSpawnedAssetHashesKey} {
			if v, present := ev.Data[key]; present {
				t.Errorf("%s carries %s = %#v, want the key absent", kind, key, v)
			}
		}
	}
}

func TestSpawnPhaseRevivedHashesTheFilesOnDiskAtReviveTime(t *testing.T) {
	installBuildVersion(t, "v2.0.0")
	formulaA, _, _ := payloadAssets(t)
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Runner = &process.RecordingRunner{}
	worktree := t.TempDir()
	writeAsset(t, worktree, formulaA, "formula before")
	board := model.Board{Runs: map[string]model.RunState{"tevel-a1": {
		RunID: "tevel-a1", BeadID: "tevel-a1", Title: "Do a thing", Lifecycle: model.LifecycleRunning,
		Lost: true, Worktree: worktree,
	}}}

	if err := s.revive(board, singleTabPlacer(s, "2"), &TickReport{}); err != nil {
		t.Fatalf("first revive: %v", err)
	}
	writeAsset(t, worktree, formulaA, "formula after a payload update")
	if err := s.revive(board, singleTabPlacer(s, "2"), &TickReport{}); err != nil {
		t.Fatalf("second revive: %v", err)
	}

	revivals := eventsNamed(readJournal(t, s, "tevel-a1"), events.RunRevived)
	if len(revivals) != 2 {
		t.Fatalf("run.revived events = %d, want 2", len(revivals))
	}
	for i, want := range []string{"formula before", "formula after a payload update"} {
		if got := assetHashesOf(t, &revivals[i])[formulaA]; got != sha256Hex(want) {
			t.Errorf("revive %d asset_hashes[%s] = %q, want hash of %q", i, formulaA, got, want)
		}
		if got := revivals[i].Data[events.RunSpawnedShacharVersionKey]; got != "v2.0.0" {
			t.Errorf("revive %d shachar_version = %v, want v2.0.0", i, got)
		}
	}
}
