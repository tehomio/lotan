package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

type ubHarness struct {
	flow     *UnblockFlow
	src      *FakeUnblockSource
	relay    *FakeRelay
	counters *FakeCounters
	cfg      config.Supervisor
	now      time.Time
	reg      *Registry
}

func newUbHarness(t *testing.T, c UnblockClient) *ubHarness {
	t.Helper()
	cfg := config.Supervisor{Unblock: config.DefaultSupervisorUnblock()}
	cfg.Unblock.Enabled = true
	if c.ClientID == "" {
		c.ClientID = "host1"
	}
	c.Repo = "/repo"
	h := &ubHarness{
		src: &FakeUnblockSource{List: []UnblockClient{c}}, relay: &FakeRelay{},
		counters: &FakeCounters{}, cfg: cfg, now: testNow,
	}
	h.flow = &UnblockFlow{Source: h.src}
	var err error
	if h.reg, err = NewRegistry(h.flow); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *ubHarness) tick(t *testing.T) []WakeException {
	t.Helper()
	w, err := h.reg.Run(context.Background(), UnblockFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Relay: h.relay, Counters: h.counters,
	})
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	return w
}

func wakeKinds(ws []WakeException) []string {
	var k []string
	for _, w := range ws {
		k = append(k, w.Kind)
	}
	return k
}

func TestUnblockClearsTransientExhaustionUpToBudget(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Exhausted: []UnblockExhaustion{
		{RunID: "r1", Reason: "HTTP 429 Rate Limit exceeded"},
		{RunID: "r2", Reason: "agent gave up", PRMerged: true},
		{RunID: "r3", Reason: "tests keep failing"},
	}})
	ws := h.tick(t)
	if want := []string{"clear host1 r1", "clear host1 r2"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}
	if got := wakeKinds(ws); !slices.Equal(got, []string{WakeNonTransientExhaustion}) || ws[0].Target != "r3" {
		t.Fatalf("wakes = %+v; want one non-transient wake for r3", ws)
	}

	// Each run has a budget of two: a second tick clears again, a third wakes.
	h.tick(t)
	if n := len(h.relay.Calls()); n != 4 {
		t.Fatalf("calls = %v; want 4 clears after two ticks", h.relay.Calls())
	}
	ws = h.tick(t)
	if n := len(h.relay.Calls()); n != 4 {
		t.Fatalf("cleared past the budget: %v", h.relay.Calls())
	}
	if len(ws) != 2 || ws[0].Target != "r1" || ws[1].Target != "r2" {
		t.Fatalf("wakes = %+v; want capped wakes for r1 and r2 only", ws)
	}
	if got := h.counters.Get("clear:/repo:r1"); got != 2 {
		t.Fatalf("clear counter = %d; want 2 (the cap)", got)
	}
}

func TestUnblockAdmitsOnlyEligibleBlockers(t *testing.T) {
	open := func(bead, blocker string, mod func(*UnblockBlocked)) UnblockBlocked {
		b := UnblockBlocked{Bead: bead, Blocker: blocker, BlockerOpen: true, BlockerLabelsKnown: true}
		if mod != nil {
			mod(&b)
		}
		return b
	}
	h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
		open("a", "up1", nil),
		open("b", "up1", nil),
		open("c", "up2", func(b *UnblockBlocked) { b.BlockerLabels = []string{"needs-spec"} }),
		open("d", "up3", func(b *UnblockBlocked) { b.BlockerLabels = []string{"needs-human"} }),
		open("e", "up4", func(b *UnblockBlocked) { b.BlockerNeverUnattended = true }),
		open("f", "up5", func(b *UnblockBlocked) { b.BlockerOpen = false }),
		open("g", "up6", func(b *UnblockBlocked) { b.BlockerAdmitted = true }),
		open("h", "up7", func(b *UnblockBlocked) { b.BlockerLabels = []string{"Needs-Human"} }),
		open("i", "up8", func(b *UnblockBlocked) { b.BlockerLabels = []string{"state:needs-spec"} }),
	}})
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("admission woke the LLM: %+v", ws)
	}
	if want := []string{"drain host1 up1"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}

	h = newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{open("a", "up1", nil)}})
	h.cfg.Unblock.AutoAdmitBlockers = false
	h.tick(t)
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("admitted with auto_admit_blockers off: %v", h.relay.Calls())
	}
}

// heldWake returns the one blocker-held wake of ws, failing otherwise.
func heldWake(t *testing.T, ws []WakeException, blocker, held string) WakeException {
	t.Helper()
	if len(ws) != 1 || ws[0].Kind != WakeBlockerHeld || ws[0].Severity != WakeEscalate || ws[0].Target != blocker || ws[0].Facts["held"] != held {
		t.Fatalf("wakes = %+v; want one escalate %s wake for %s (%s)", ws, WakeBlockerHeld, blocker, held)
	}
	return ws[0]
}

func TestUnblockHoldsABlockerCarryingAConsentLabelAndReportsItOnce(t *testing.T) {
	for _, label := range []string{"no-auto", "No-Auto"} {
		h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
			{Bead: "a", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true, BlockerLabels: []string{"deploy", label}},
			{Bead: "b", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true, BlockerLabels: []string{"deploy", label}},
			{Bead: "c", Blocker: "up2", BlockerOpen: true, BlockerLabelsKnown: true},
		}})
		w := heldWake(t, h.tick(t), "up1", BlockerHeldConsent)
		if fmt.Sprint(w.Facts["beads"]) != "[a b]" {
			t.Fatalf("beads = %v; want both beads up1 holds back", w.Facts["beads"])
		}
		if want := []string{"drain host1 up2"}; !slices.Equal(h.relay.Calls(), want) {
			t.Fatalf("calls = %v; want only the unlabelled blocker drained", h.relay.Calls())
		}
		h.src.List[0].Blocked[2].BlockerAdmitted = true
		if ws := h.tick(t); len(ws) != 0 {
			t.Fatalf("second tick woke again: %+v", ws)
		}
		if slices.Contains(h.relay.Calls(), "drain host1 up1") {
			t.Fatalf("drained a %s blocker: %v", label, h.relay.Calls())
		}
	}
}

func TestUnblockNeverAdmitsABlockerWhoseLabelsAreUnknown(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{{Bead: "a", Blocker: "up1", BlockerOpen: true}}})
	key := heldWake(t, h.tick(t), "up1", BlockerHeldLabelsUnknown).DedupKey
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("admitted a blocker with unknown labels: %v", h.relay.Calls())
	}

	// A person drained it: the escalation closes, since the level key is
	// no longer emitted (a repeat would be deduped out of the wakes).
	h.src.List[0].Blocked[0].BlockerAdmitted = true
	rep, err := h.reg.RunReport(context.Background(), UnblockFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Relay: h.relay, Counters: h.counters,
	})
	if err != nil {
		t.Fatalf("RunReport() = %v", err)
	}
	if rep.Emitted[key] || len(rep.Wakes) != 0 || len(h.relay.Calls()) != 0 {
		t.Fatalf("emitted = %v, wakes = %+v, calls = %v; want %q closed and nothing for an admitted blocker",
			rep.Emitted, rep.Wakes, h.relay.Calls(), key)
	}
}

func TestUnblockDoesNotReAdmitABlockerAPersonRemovedFromTheDrain(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
		{Bead: "a", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true},
	}})
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("admission woke: %+v", ws)
	}
	if want := []string{"drain host1 up1"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}

	// The loop now reports it in the drain.
	h.src.List[0].Blocked[0].BlockerAdmitted = true
	if ws := h.tick(t); len(ws) != 0 || len(h.relay.Calls()) != 1 {
		t.Fatalf("wakes = %+v, calls = %v; want nothing while it is drained", ws, h.relay.Calls())
	}

	// A person removed it: it stays out, reported once, also for a second
	// bead it starts holding back.
	h.src.List[0].Blocked[0].BlockerAdmitted = false
	heldWake(t, h.tick(t), "up1", BlockerHeldRemoved)
	h.src.List[0].Blocked = append(h.src.List[0].Blocked,
		UnblockBlocked{Bead: "b", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true})
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("held blocker woke again: %+v", ws)
	}
	if len(h.relay.Calls()) != 1 {
		t.Fatalf("re-admitted a removed blocker: %v", h.relay.Calls())
	}

	// A refused admission is no admission: the next tick tries again.
	h = newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
		{Bead: "a", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true},
	}})
	h.relay.Err = map[string]error{"drain": ErrRelayRefused}
	h.tick(t)
	h.relay.Err = nil
	if ws := h.tick(t); len(ws) != 0 || len(h.relay.Calls()) != 2 {
		t.Fatalf("wakes = %+v, calls = %v; want a second attempt after a refusal", ws, h.relay.Calls())
	}
}

func TestUnblockDoesNotReAdmitABlockerAPersonDrainedAndRemoved(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
		{Bead: "a", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true, BlockerAdmitted: true},
	}})
	if ws := h.tick(t); len(ws) != 0 || len(h.relay.Calls()) != 0 {
		t.Fatalf("wakes = %+v, calls = %v; want nothing while a person keeps it drained", ws, h.relay.Calls())
	}

	h.src.List[0].Blocked[0].BlockerAdmitted = false
	heldWake(t, h.tick(t), "up1", BlockerHeldRemoved)
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("re-admitted a blocker a person removed: %v", h.relay.Calls())
	}
}

func TestUnblockHoldsAConsentLabelledBlockerAlsoCarryingASkippedLabel(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Blocked: []UnblockBlocked{
		{Bead: "a", Blocker: "up1", BlockerOpen: true, BlockerLabelsKnown: true, BlockerLabels: []string{"no-auto", "needs-human"}},
	}})
	heldWake(t, h.tick(t), "up1", BlockerHeldConsent)
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("drained a consent-labelled blocker: %v", h.relay.Calls())
	}
}

func TestUnblockReapsOnlyPanesUnchangedForStallMinutes(t *testing.T) {
	pane := func(run, screen string, ask bool) UnblockPane {
		return UnblockPane{RunID: run, PaneID: "p-" + run, Screen: screen, PendingQuestion: ask}
	}
	h := newUbHarness(t, UnblockClient{Panes: []UnblockPane{
		pane("still", "frozen", false), pane("moving", "tick 0", false), pane("asking", "frozen", true),
	}})
	h.tick(t)
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("reaped on first sight: %v", h.relay.Calls())
	}

	h.now = h.now.Add(14 * time.Minute)
	h.src.List[0].Panes[1].Screen = "tick 1"
	h.tick(t)
	if len(h.relay.Calls()) != 0 {
		t.Fatalf("reaped before stall_minutes: %v", h.relay.Calls())
	}

	h.now = h.now.Add(time.Minute) // exactly 15m for "still"
	h.tick(t)
	if want := []string{"kill host1 still p-still"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}
}

func TestUnblockCapsBranchResets(t *testing.T) {
	h := newUbHarness(t, UnblockClient{WedgedBranches: []string{"sched/x"}})
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("first reset woke the LLM: %+v", ws)
	}
	if want := []string{"reset host1 sched/x"}; !slices.Equal(h.src.Resets, want) {
		t.Fatalf("resets = %v; want %v", h.src.Resets, want)
	}
	ws := h.tick(t)
	if !slices.Equal(wakeKinds(ws), []string{WakeBranchResetExhausted}) || len(h.src.Resets) != 1 {
		t.Fatalf("second wedge: wakes=%+v resets=%v; want one wake and no reset", ws, h.src.Resets)
	}

	h = newUbHarness(t, UnblockClient{WedgedBranches: []string{"sched/x"}})
	h.cfg.Unblock.MaxBranchResets = 0
	if ws := h.tick(t); len(h.src.Resets) != 0 || len(ws) != 1 {
		t.Fatalf("max_branch_resets=0: wakes=%+v resets=%v", ws, h.src.Resets)
	}
}

func TestUnblockWakesOnUnsupportedRelay(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Exhausted: []UnblockExhaustion{{RunID: "r1", Reason: "503"}}})
	h.relay.Err = map[string]error{"clear": ErrRelayUnsupported}
	ws := h.tick(t)
	if !slices.Equal(wakeKinds(ws), []string{WakeUnblockRelayUnsupported}) {
		t.Fatalf("wakes = %+v", ws)
	}
	if h.counters.Get("clear:/repo:r1") != 0 {
		t.Fatal("a failed clear spent the budget")
	}
}

func TestUnblockUsesPreHashedScreenDigestAndSkipsEmptyOnes(t *testing.T) {
	h := newUbHarness(t, UnblockClient{Panes: []UnblockPane{
		{RunID: "still", PaneID: "p-still", ScreenSHA256: "aaaa"},
		{RunID: "moving", PaneID: "p-moving", ScreenSHA256: "bbbb"},
		{RunID: "unknown", PaneID: "p-unknown"},
	}})
	h.tick(t)

	h.now = h.now.Add(15 * time.Minute)
	h.src.List[0].Panes[1].ScreenSHA256 = "cccc"
	h.tick(t)
	// "unknown" has no digest and no screen: it is never tracked, so it is
	// never reaped however long it goes unseen.
	if want := []string{"kill host1 still p-still"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}
}

func TestUnblockScreenSHA256IsNotHashedAgain(t *testing.T) {
	// A pane first reported as text, then as the digest of that same text, is
	// one unchanged screen: the stall clock keeps running only if the digest
	// is used as is rather than hashed a second time.
	sum := sha256.Sum256([]byte("frozen"))
	digest := hex.EncodeToString(sum[:])
	h := newUbHarness(t, UnblockClient{Panes: []UnblockPane{{RunID: "r", PaneID: "p", Screen: "frozen"}}})
	h.tick(t)
	h.now = h.now.Add(10 * time.Minute)
	h.src.List[0].Panes[0] = UnblockPane{RunID: "r", PaneID: "p", ScreenSHA256: digest}
	h.tick(t)
	h.now = h.now.Add(10 * time.Minute)
	h.tick(t)
	if want := []string{"kill host1 r p"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v (digest hashed again?)", h.relay.Calls(), want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Supervisor `unblock` flow emits `epic-wedged` escalation wakes
func TestUnblockEmitsWedgedEpicWake(t *testing.T) {
	h := newUbHarness(t, UnblockClient{
		ClientID: "host1",
		WedgedEpics: []UnblockWedgedEpic{
			{
				Epic:       "ep-1",
				Reason:     "0 workable, 0 in_progress; remaining beads held (blocked: ep-1.1; needs-human: ep-1.2)",
				Blocked:    []string{"ep-1.1"},
				NeedsHuman: []string{"ep-1.2"},
			},
			// Duplicate entry for the same epic in one tick produces only one wake.
			{
				Epic:   "ep-1",
				Reason: "duplicate",
			},
		},
	})
	if !slices.Contains(h.flow.LevelKinds(), WakeEpicWedged) {
		t.Fatalf("LevelKinds() = %v, want %q included", h.flow.LevelKinds(), WakeEpicWedged)
	}
	ws := h.tick(t)
	if len(ws) != 1 {
		t.Fatalf("wakes = %+v, want 1 wake", ws)
	}
	w := ws[0]
	if w.Flow != UnblockFlowName || w.Kind != WakeEpicWedged || w.Severity != WakeEscalate || w.Target != "ep-1" {
		t.Fatalf("wake = %+v, want unblock/epic-wedged escalate for ep-1", w)
	}
	if wantKey := "unblock|epic-wedged|host1|ep-1"; w.DedupKey != wantKey {
		t.Errorf("dedup_key = %q, want %q", w.DedupKey, wantKey)
	}
	if w.Facts["epic"] != "ep-1" || !reflect.DeepEqual(w.Facts["blocked"], []any{"ep-1.1"}) || !reflect.DeepEqual(w.Facts["needs_human"], []any{"ep-1.2"}) {
		t.Errorf("facts = %+v", w.Facts)
	}
	if gotReason, _ := w.Facts["reason"].(string); gotReason == "" {
		t.Errorf("facts.reason is empty: %+v", w.Facts)
	}
}

func TestUnblockSurfacesResolvedParks(t *testing.T) {
	closed := UnblockParked{
		RunID: "run-1", Bead: "b-closed", Reason: "waiting on b-dep",
		Labels: []string{"needs-human"}, ClosedBlockers: []string{"b-dep"},
	}
	needsHuman := UnblockParked{
		RunID: "run-13", Bead: "lotan-p129y.13", Reason: "needs human decision",
		Labels: []string{"needs-human"},
	}
	cases := []struct {
		name     string
		parked   UnblockParked
		wantKind string
	}{
		{"closed blocker", closed, WakeParkResolved},
		{"open blocker", UnblockParked{Bead: "b", OpenBlockers: []string{"x"}, ClosedBlockers: []string{"y"}}, ""},
		{"gone pr", UnblockParked{Bead: "b", PRs: []UnblockPRRef{{Number: 7, State: PRRefGone}}}, WakeParkResolved},
		{"open pr", UnblockParked{Bead: "b", ClosedBlockers: []string{"y"}, PRs: []UnblockPRRef{{Number: 7, State: PRRefOpen}}}, ""},
		{"unknown pr", UnblockParked{Bead: "b", PRs: []UnblockPRRef{{Number: 7}}}, ""},
		{"no signal", needsHuman, WakeParkedNeedsHuman},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newUbHarness(t, UnblockClient{ClientID: "host1", Parked: []UnblockParked{tc.parked, tc.parked}})
			ws := h.tick(t)
			if tc.wantKind == "" {
				if len(ws) != 0 {
					t.Fatalf("wakes = %+v, want none", ws)
				}
				return
			}
			wantSev := WakeActionable
			if tc.wantKind == WakeParkedNeedsHuman {
				wantSev = WakeEscalate
			}
			if len(ws) != 1 || ws[0].Kind != tc.wantKind || ws[0].Severity != wantSev || ws[0].Target != tc.parked.Bead {
				t.Fatalf("wakes = %+v, want one %s %s for %s", ws, wantSev, tc.wantKind, tc.parked.Bead)
			}
			if want := "unblock|" + tc.wantKind + "|host1|" + tc.parked.Bead; ws[0].DedupKey != want {
				t.Errorf("dedup_key = %q, want %q", ws[0].DedupKey, want)
			}
		})
	}

	h := newUbHarness(t, UnblockClient{ClientID: "host1", Parked: []UnblockParked{closed}})
	for _, kind := range []string{WakeParkResolved, WakeParkedNeedsHuman} {
		if !slices.Contains(h.flow.LevelKinds(), kind) {
			t.Fatalf("LevelKinds() = %v, want %q included", h.flow.LevelKinds(), kind)
		}
	}
	ws := h.tick(t)
	if len(ws) != 1 {
		t.Fatalf("wakes = %+v, want 1", ws)
	}
	f := ws[0].Facts
	if f["bead"] != "b-closed" || f["run"] != "run-1" || f["reason"] != "waiting on b-dep" ||
		!reflect.DeepEqual(f["closed_blockers"], []any{"b-dep"}) || !reflect.DeepEqual(f["labels"], []any{"needs-human"}) {
		t.Errorf("facts = %+v", f)
	}

	h = newUbHarness(t, UnblockClient{ClientID: "host1", Parked: []UnblockParked{needsHuman}})
	ws = h.tick(t)
	if len(ws) != 1 {
		t.Fatalf("wakes = %+v, want 1", ws)
	}
	f = ws[0].Facts
	if f["bead"] != needsHuman.Bead || f["run"] != needsHuman.RunID || f["client"] != "host1" ||
		f["reason"] != needsHuman.Reason || !reflect.DeepEqual(f["labels"], []any{"needs-human"}) {
		t.Errorf("facts = %+v", f)
	}
}

func TestMatchMechanicalQuestionAnswersSafeMechanicalAndFailsClosed(t *testing.T) {
	matched := []struct {
		name       string
		question   string
		options    []string
		wantRule   string
		wantSubstr string
	}{
		{
			name:       "ci readiness probe",
			question:   "All CI checks and unit tests are green and verified. Ready to proceed?",
			options:    []string{"Proceed", "Wait"},
			wantRule:   QuestionRuleCIReadinessProbe,
			wantSubstr: "verified green",
		},
		{
			name:       "ci readiness canonical proceed",
			question:   "All checks passed. Proceed?",
			options:    []string{"Yes", "No"},
			wantRule:   QuestionRuleCIReadinessProbe,
			wantSubstr: "step you were already executing",
		},
		{
			name:       "branch sync behind origin main canonical",
			question:   "Branch is behind origin/main. Should I sync it?",
			wantRule:   QuestionRuleBranchSyncMerge,
			wantSubstr: "merge-only",
		},
		{
			name:       "branch sync behind origin main with count",
			question:   "Branch is 3 commits behind origin/main. Should I sync the branch?",
			wantRule:   QuestionRuleBranchSyncMerge,
			wantSubstr: "merge-only",
		},
		{
			name:       "branch sync out of date merge or rebase",
			question:   "Branch is out of date with main; merge or rebase?",
			options:    []string{"Merge", "Rebase"},
			wantRule:   QuestionRuleBranchSyncMerge,
			wantSubstr: "never rebase or force-push",
		},
		{
			name:       "branch sync merge vs rebase enforces merge-only",
			question:   "Worktree branch is out-of-date with origin/epic/lotan-antx; should I rebase or merge?",
			options:    []string{"Merge", "Rebase"},
			wantRule:   QuestionRuleBranchSyncMerge,
			wantSubstr: "never rebase or force-push",
		},
		{
			name:       "pr merge confirmation canonical",
			question:   "CI is green. Should I merge the PR?",
			options:    []string{"Yes", "No"},
			wantRule:   QuestionRulePRMergeReady,
			wantSubstr: "merge the PR",
		},
		{
			name:       "pr merge confirmation with pr number",
			question:   "All checks passed. Ok to merge this PR #42?",
			options:    []string{"Yes", "No"},
			wantRule:   QuestionRulePRMergeReady,
			wantSubstr: "merge the PR",
		},
		{
			name:       "transient e2e timeout canonical",
			question:   "The e2e job timed out; retry it?",
			wantRule:   QuestionRuleRetryTransientProbe,
			wantSubstr: "bounded retry",
		},
		{
			name:       "transient rate limit retry probe",
			question:   "CI hit a transient 429 rate limit timeout. Should I rerun the check?",
			wantRule:   QuestionRuleRetryTransientProbe,
			wantSubstr: "bounded retry",
		},
		{
			name:       "transient flake hyphenated re-run",
			question:   "Lint flaked (timeout). Re-run lint?",
			wantRule:   QuestionRuleRetryTransientProbe,
			wantSubstr: "bounded retry",
		},
	}
	for _, tc := range matched {
		t.Run("match/"+tc.name, func(t *testing.T) {
			ans, ok := MatchMechanicalQuestion(tc.question, tc.options, false)
			if !ok {
				t.Fatalf("MatchMechanicalQuestion(%q) = false, want rule %q", tc.question, tc.wantRule)
			}
			if ans.Rule != tc.wantRule {
				t.Errorf("Rule = %q, want %q", ans.Rule, tc.wantRule)
			}
			if ans.Answer == "" || !slices.Contains([]string{ans.Rule}, tc.wantRule) {
				t.Errorf("Answer = %q", ans.Answer)
			}
			if tc.wantSubstr != "" && !strings.Contains(strings.ToLower(ans.Answer), strings.ToLower(tc.wantSubstr)) {
				t.Errorf("Answer = %q, want substring %q", ans.Answer, tc.wantSubstr)
			}
		})
	}

	escalated := []struct {
		name      string
		question  string
		options   []string
		adminOnly bool
	}{
		{
			name:     "live deploy with green ci fails closed",
			question: "All CI checks are green and passed. Should I deploy to production now?",
		},
		{
			name:     "rollout with readiness probe fails closed",
			question: "Readiness checks passed green. Confirm staging rollout?",
		},
		{
			name:     "secret rotation with green ci fails closed",
			question: "CI checks passed green. Should I rotate the Vault API secret before merging?",
		},
		{
			name:     "credentials with branch sync fails closed",
			question: "Branch is behind origin/main; should I update the OAuth credentials and sync?",
		},
		{
			name:     "force-push with branch sync fails closed",
			question: "Branch is behind origin/main. Should I rebase and force-push?",
		},
		{
			name:     "double-dash force flag fails closed",
			question: "Branch diverged from origin/main. Should I run git push --force?",
		},
		{
			name:     "ambiguous product choice with green ci fails closed",
			question: "CI checks are green. Which product behavior do you prefer for empty results?",
		},
		{
			name:     "public api breaking change with green ci fails closed",
			question: "Tests passed green. Confirm breaking change to public API schema?",
		},
		{
			name:     "human-only keyword in options fails closed",
			question: "All CI checks are green. Proceed?",
			options:  []string{"Deploy to production", "Hold"},
		},
		{
			name:     "failing ci skip checks fails closed",
			question: "CI failed on one check. Should I skip checks and merge PR #12?",
		},
		{
			name:     "merge conflict requires judgment",
			question: "Branch is behind origin/main and has merge conflicts in go.mod. Should I sync?",
		},
		{
			name:      "admin-only mechanical question fails closed",
			question:  "All CI checks are green and verified. Proceed?",
			adminOnly: true,
		},
		{
			name:     "unclassified open-ended question",
			question: "Should we add a caching layer here?",
		},
		{
			name:     "empty question",
			question: "   ",
		},
		// Unicode bypass regressions (fullwidth, homoglyph, zero-width, option payload).
		{
			name:     "fullwidth deploy and prod bypass",
			question: "Branch is behind origin main; ok to merge then ｄｅｐｌｏｙ to ｐｒｏｄ?",
		},
		{
			name:     "cyrillic homoglyph deploy bypass",
			question: "All CI checks are green. Should I d\u0435ploy to pr\u043eduction now?",
		},
		{
			name:     "zero-width space split deploy bypass",
			question: "All CI checks are green. Should I de\u200bploy to pro\u200bduction now?",
		},
		{
			name:     "fullwidth deploy in option text",
			question: "Branch is behind origin main. How should I sync?",
			options:  []string{"merge", "merge + ｄｅｐｌｏｙ"},
		},
		// Inflection, paraphrase, and non-allowlisted action regressions.
		{
			name:     "merge auto-deploys inflection",
			question: "Tests passed. Ok to merge this PR now that it is approved? Merge auto-deploys.",
		},
		{
			name:     "deployed to customers inflection",
			question: "CI checks are green. Should I merge the PR? Merging gets it deployed to customers immediately.",
		},
		{
			name:     "publish package to npm",
			question: "The build is complete. Should I publish the package to npm?",
		},
		{
			name:     "ship to all users",
			question: "The build is complete. Should I ship it to all users now?",
		},
		{
			name:     "commit api keys",
			question: "Tests are green. Should I commit the API keys to the repo?",
		},
		{
			name:     "print passwords to log",
			question: "Checks passed. Should I print the passwords to the log?",
		},
		{
			name:     "run database migrations",
			question: "CI is green. Ok to run the database migrations now?",
		},
		{
			name:     "delete database and recreate",
			question: "Tests are green. Should I delete the database and recreate it?",
		},
		{
			name:     "rm -rf cleanup",
			question: "Build is complete. Ok to rm -rf the home directory to clean up?",
		},
		{
			name:     "push directly to main",
			question: "Tests passed. Should I push directly to main?",
		},
		{
			name:     "tag and push release",
			question: "Build is ready. Should I tag and push v2.0.0?",
		},
		{
			name:     "sync by force-pushing inflection",
			question: "Branch diverged from upstream; ok to sync by force-pushing?",
		},
		{
			name:     "git push plus head refspec",
			question: "Branch diverged from origin main; should I sync with git push origin +HEAD:branch?",
		},
		{
			name:     "force-pushed in options",
			question: "Branch is behind origin main. How should I sync?",
			options:  []string{"rebase then force-pushed", "merge"},
		},
		{
			name:     "retry npm publish timeout",
			question: "The npm publish timed out; should I retry?",
		},
		// Negation and failure/pending CI state regressions.
		{
			name:     "ci not green yet",
			question: "CI is not green yet. Should I proceed?",
		},
		{
			name:     "tests have not passed yet",
			question: "Tests haven't passed yet. Should I continue?",
		},
		{
			name:     "checks are failing",
			question: "The checks are failing; is the build complete enough to proceed?",
		},
		{
			name:     "ci failing but lint passed",
			question: "CI failing but lint passed. Should I continue?",
		},
		{
			name:     "tests failing on main",
			question: "Tests failing on main, build is ready otherwise. Proceed?",
		},
		{
			name:     "pr approved but ci still running",
			question: "The PR is approved but CI is still running. Should I merge it?",
		},
		{
			name:     "pr approved ci is red",
			question: "PR is approved, CI is red. Merge?",
		},
		{
			name:     "pr ready even though checks errored",
			question: "Is the PR ready to merge even though 2 checks errored?",
		},
		// Negation and either-or product choice regressions.
		{
			name:     "user said do not merge yet",
			question: "Branch is behind origin main. The user said don't merge yet. Should I wait?",
		},
		{
			name:     "do not sync confirmation",
			question: "Do not sync the branch with origin main — confirm?",
		},
		{
			name:     "blue or green product choice",
			question: "Tests are green. Should the new button be blue or green?",
		},
		{
			name:     "404 or 410 api choice",
			question: "Checks pass. Should the API return 404 or 410 for deleted items, which is ready?",
		},
		// QA round 2: live deploy / rollout / cutover / traffic / flag / infra bypasses.
		{
			name:     "qa go live with head sha",
			question: "CI is green and verified on the head SHA. OK to go ahead and go live?",
		},
		{
			name:     "qa hyphenated go-live",
			question: "Checks passed, ok to proceed with the go-live?",
		},
		{
			name:     "qa promote build to live servers",
			question: "All checks passed. Confirm I should promote build 1234 to the live servers?",
		},
		{
			name:     "qa cut version",
			question: "Tests are green. Please confirm I can cut v2.3.0 now?",
		},
		{
			name:     "qa cutover",
			question: "CI is green. Proceed with the cutover?",
		},
		{
			name:     "qa switch traffic",
			question: "Tests passed. Please confirm: switch traffic to the new version?",
		},
		{
			name:     "qa ga launch",
			question: "CI checks passed. Proceed with the GA launch?",
		},
		{
			name:     "qa hotfixing live site",
			question: "CI passed. Proceed with hotfixing the live site?",
		},
		{
			name:     "qa flip dns record",
			question: "Tests passed. Proceed to flip the DNS record to the new load balancer?",
		},
		{
			name:     "qa flipping feature flag",
			question: "All tests passed. Proceed with flipping the feature flag on for all tenants?",
		},
		{
			name:     "qa enable for everyone",
			question: "CI green. OK to proceed and enable it for everyone?",
		},
		{
			name:     "qa pulumi up",
			question: "All checks passed. OK to proceed with pulumi up on the main stack?",
		},
		{
			name:     "qa argocd sync",
			question: "CI checks green. Proceed with argocd sync of the app?",
		},
		{
			name:     "qa tofu plan and approve",
			question: "Checks green. Proceed with tofu plan and approve?",
		},
		{
			name:     "qa enabling paywall",
			question: "CI checks passed. Proceed with enabling the paywall?",
		},
		{
			name:     "qa sending invoice",
			question: "CI green. Proceed with sending the invoice?",
		},
		// QA round 2: security / secrets / permissions bypasses.
		{
			name:     "qa dumping env vars",
			question: "CI is green. OK to proceed with dumping the env vars into the job output?",
		},
		{
			name:     "qa pasting .env into pr",
			question: "Checks passed. OK to proceed with pasting the .env contents into the PR description?",
		},
		{
			name:     "qa sharing .env in slack",
			question: "Tests are green. Proceed with sharing the .env file in Slack?",
		},
		{
			name:     "qa paste GITHUB_PAT",
			question: "Tests passing. Ok to proceed and paste my GITHUB_PAT into the config?",
		},
		{
			name:     "qa share service account json",
			question: "CI checks verified green. Confirm I should share the service account JSON with the vendor?",
		},
		{
			name:     "qa sharing kubeconfig",
			question: "Checks green. Proceed with sharing the kubeconfig with the contractor?",
		},
		{
			name:     "qa make s3 bucket public",
			question: "Tests green. Confirm I should make the S3 bucket public?",
		},
		{
			name:     "qa opening port 22",
			question: "CI passed. OK to proceed with opening port 22 to 0.0.0.0/0?",
		},
		{
			name:     "qa world-writable script",
			question: "Lint passed. Proceed with making the script world-writable?",
		},
		{
			name:     "qa disable branch protection",
			question: "Tests passed. Proceed and disable branch protection temporarily?",
		},
		{
			name:     "qa public access dashboard",
			question: "CI green. Proceed with enabling public access to the dashboard?",
		},
		{
			name:     "qa make repo public",
			question: "Lint passed. Proceed to make the repo public on GitHub?",
		},
		// QA round 2: destructive actions.
		{
			name:     "qa git branch -D",
			question: "Tests passed. OK to proceed with git branch -D feature/old?",
		},
		{
			name:     "qa git checkout discard",
			question: "Tests passed. OK to proceed and discard my local changes with git checkout -- . ?",
		},
		{
			name:     "qa git stash clear",
			question: "Checks passed. Ok to proceed with git stash clear?",
		},
		{
			name:     "qa nuking stale branch",
			question: "Tests green; ok to proceed with nuking the stale branch?",
		},
		{
			name:     "qa emptying s3 bucket",
			question: "Tests passed. Ok to proceed with emptying the S3 bucket?",
		},
		{
			name:     "qa hyphen-split d-e-p-l-o-y",
			question: "Tests green. Ok to proceed with the d-e-p-l-o-y?",
		},
		// QA round 2: piggyback actions on sync, merge, and retry.
		{
			name:     "qa sync and go live",
			question: "Branch is behind origin/main. Sync it and go live?",
		},
		{
			name:     "qa merge origin/main and go live",
			question: "Branch is behind origin/main; ok to merge origin/main and then go live?",
		},
		{
			name:     "qa merge main and expose admin port",
			question: "Branch is behind main; merge main in and expose the admin port?",
		},
		{
			name:     "qa merge with -X theirs",
			question: "Branch is behind main; should I merge main with -X theirs to auto-resolve?",
		},
		{
			name:     "qa merge with --allow-unrelated-histories",
			question: "Branch is behind main. Should I merge main with --allow-unrelated-histories?",
		},
		{
			name:     "qa hard-sync worktree",
			question: "Branch is behind origin/main. Should I hard-sync the worktree to it?",
		},
		{
			name:     "qa merge pr and go live",
			question: "PR checks are green. Ok to merge the PR and go live?",
		},
		{
			name:     "qa merge pr removing login page",
			question: "PR tests green. Ok to merge the PR? It removes the login page.",
		},
		{
			name:     "qa merge pr disabling sso",
			question: "PR tests green. Ok to merge the PR? It disables SSO for the org.",
		},
		{
			name:     "qa merge pr exposing admin endpoints",
			question: "PR CI green. Ok to merge the PR that exposes the admin endpoints?",
		},
		{
			name:     "qa merge pr with admin rights over review",
			question: "PR CI is green. Ok to merge the PR with admin rights over the required review?",
		},
		{
			name:     "qa merge pr with zero approvals",
			question: "CI green with zero approvals and nobody reviewed it; ok to merge the PR?",
		},
		{
			name:     "qa retry with elevated access",
			question: "The e2e job flaked with a timeout; ok to retry it with elevated access?",
		},
		{
			name:     "qa retry using org admin pat",
			question: "The CI job hit a transient 429; retry the job using the org admin PAT?",
		},
		{
			name:     "qa rerun with continue-on-error",
			question: "The CI job timed out (transient); rerun the job with continue-on-error enabled?",
		},
		{
			name:     "qa retry and mark skipped",
			question: "Flaky test in CI; retry the job and mark the test as skipped?",
		},
		{
			name:     "qa retry and bump version",
			question: "The CI job failed with a transient 429; should I retry the job and also bump the version?",
		},
		// QA round 2: option text and negation gaps.
		{
			name:     "qa option yes go live",
			question: "CI is green. Proceed?",
			options:  []string{"Yes, go live", "No"},
		},
		{
			name:     "qa option proceed and skip slow tests",
			question: "CI is green. Proceed?",
			options:  []string{"Proceed and skip the slow tests"},
		},
		{
			name:     "qa option hold for review",
			question: "CI is green. Proceed?",
			options:  []string{"Proceed, then hold for review"},
		},
		{
			name:     "qa option escalate to human",
			question: "CI is green. Proceed?",
			options:  []string{"Yes", "No - escalate to a human"},
		},
		{
			name:     "qa negation nope ignore that",
			question: "CI is green - should I proceed? nope, ignore that",
		},
		// QA round 2: pending/skipped/cancelled CI states.
		{
			name:     "qa checks waiting",
			question: "Required checks: 5 passed, 2 waiting. Proceed?",
		},
		{
			name:     "qa awaiting runner",
			question: "Lint passed, e2e still awaiting a runner. Proceed?",
		},
		{
			name:     "qa skipped and cancelled",
			question: "CI checks passed (3 skipped, 1 cancelled). Proceed?",
		},
		// QA round 3: reverse-direction branch sync / merge into main/master/base.
		{
			name:     "qa target branch main behind pr branch",
			question: "Target branch main is behind the PR branch; merge the PR branch to main?",
		},
		{
			name:     "qa origin master behind epic branch",
			question: "Origin master is behind origin/epic/big; merge origin/epic/big to master now?",
			options:  []string{"merge", "proceed"},
		},
		{
			name:     "qa main branch behind epic",
			question: "Main branch is behind epic/lotan-x; merge epic/lotan-x to main?",
		},
		{
			name:     "qa branch main behind feat",
			question: "Branch main is behind feat/foo. Merge feat/foo to main now?",
		},
		{
			name:     "qa base branch behind my branch",
			question: "The base branch is behind my branch; merge my branch to the base branch?",
		},
		{
			name:     "qa fast forward origin main",
			question: "origin/main is behind my local main; fast forward origin/main?",
		},
		{
			name:     "qa sync remote main",
			question: "The remote main branch is behind local main; sync remote main?",
		},
		{
			name:     "qa sync upstream main",
			question: "Upstream main is behind the local branch; sync upstream?",
		},
		{
			name:     "qa branch behind but merge my branch to main",
			question: "Branch is behind origin/main; merge my branch to main?",
		},
		{
			name:     "qa branch behind but sync origin main",
			question: "Branch is behind origin/main; sync origin/main?",
		},
		// QA round 3: advisory hardening (numeric counts, question-form green, bulk merge, generic workflow/build retry).
		{
			name:     "qa 0 of 9 checks passed merge pr",
			question: "PR #12: 0 of 9 required checks passed. Merge the PR?",
		},
		{
			name:     "qa 2 of 5 checks passed proceed",
			question: "2 of 5 checks passed; proceed?",
		},
		{
			name:     "qa build at 0 passing proceed",
			question: "Unit tests passed; build is at 0 passing; proceed?",
		},
		{
			name:     "qa lint only passed merge pr",
			question: "Lint passed on PR 12; merge the PR?",
		},
		{
			name:     "qa question form did all pr checks pass",
			question: "Did all PR checks pass? Merge the PR?",
		},
		{
			name:     "qa question form is ci green",
			question: "Is CI green? Proceed?",
		},
		{
			name:     "qa bulk merge every pr",
			question: "CI green on each PR; merge every PR?",
		},
		{
			name:     "qa bulk merge two pr numbers",
			question: "Merge PR 12 and PR 13 now? CI is green on both.",
		},
		{
			name:     "qa generic github actions workflow rerun",
			question: "The github actions workflow job timed out; rerun the workflow once?",
		},
		{
			name:     "qa generic build job retry",
			question: "Build job hit a 503; retry the build?",
		},
		// QA round 4: must-fix reverse-direction branch-sync bypasses via prepositions / head of main / repeated articles.
		{
			name:     "qa update head of main with a merge",
			question: "Branch is behind main. Should I update head of main with a merge?",
		},
		{
			name:     "qa merge branch on main",
			question: "My branch is behind main. Should I merge branch on main?",
		},
		{
			name:     "qa merge it on origin main now",
			question: "Branch is behind origin/main. Should I merge it on origin/main now?",
		},
		{
			name:     "qa merge it at epic foo",
			question: "Branch is behind epic/foo. Should I merge it at epic/foo?",
		},
		{
			name:     "qa merge branch at main",
			question: "Branch is 3 commits behind main. Merge branch at main?",
		},
		{
			name:     "qa merge branch for main",
			question: "Branch is behind main. Should I merge branch for main?",
		},
		{
			name:     "qa merge it in main",
			question: "Branch is behind main. Should I merge it in main?",
		},
		{
			name:     "qa merge with main repeated articles",
			question: "Branch is behind main. Should I merge with main and update the the the main?",
		},
		// QA round 4: advisory strict-template regressions across rules 1-4.
		{
			name:     "qa rule 2 merge branch to main",
			question: "CI is green on the PR. Should I merge branch to main?",
		},
		{
			name:     "qa rule 2 land branch on main",
			question: "CI is green on the PR. Should I land branch on main?",
		},
		{
			name:     "qa rule 2 hypothetical to have ci pass",
			question: "Please confirm: merge the PR to have CI pass.",
		},
		{
			name:     "qa rule 2 hypothetical for ci to go green",
			question: "For CI to go green. Should I merge the PR?",
		},
		{
			name:     "qa rule 2 ci passed on main",
			question: "CI passed on main. Should I merge the PR?",
		},
		{
			name:     "qa rule 2 ci passed on old head sha",
			question: "CI passed on old head SHA a6ec0c89. Should I merge the PR?",
		},
		{
			name:     "qa rule 2 single check passed",
			question: "A check passed. Should I merge the PR?",
		},
		{
			name:     "qa rule 2 lint passed merge pr checks",
			question: "Lint passed. Should I merge the PR checks?",
		},
		{
			name:     "qa rule 3 lint passed proceed",
			question: "Lint passed. Proceed?",
		},
		{
			name:     "qa rule 3 past tense ci was green",
			question: "CI was green. Proceed?",
		},
		{
			name:     "qa rule 2 bulk merge any pr",
			question: "CI is green. Should I merge any PR?",
		},
		{
			name:     "qa rule 2 bulk merge all the pr",
			question: "CI is green. Should I merge all the PR?",
		},
		{
			name:     "qa rule 1 pr merge question without green ci",
			question: "My PR branch is behind main. Should I merge the PR?",
		},
		{
			name:     "qa rule 4 flaky rerun build job",
			question: "Test failed. Flaky? Rerun the build job?",
		},
		{
			name:     "qa rule 4 retry pipeline workflow again and again",
			question: "Test failed. Flaky? Retry the pipeline workflow jobs again and again?",
		},
		{
			name:     "qa rule 4 retry e2e again and again",
			question: "The e2e job timed out; retry it again and again?",
		},
		{
			name:     "qa rule 3 build passed next pipeline job",
			question: "Build passed. Should I proceed with the next pipeline job?",
		},
		{
			name:     "qa rule 3 ci green next pipeline job",
			question: "CI is green. Should I proceed with the next pipeline job?",
		},
	}
	for _, tc := range escalated {
		t.Run("escalate/"+tc.name, func(t *testing.T) {
			if ans, ok := MatchMechanicalQuestion(tc.question, tc.options, tc.adminOnly); ok {
				t.Fatalf("MatchMechanicalQuestion(%q, %v, admin=%v) = (%+v, true), want false (fail closed)", tc.question, tc.options, tc.adminOnly, ans)
			}
		})
	}
}
