package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"reflect"
	"slices"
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

// @spec-ref: openspec/specs/lotan/cli/spec.md#Supervisor `unblock` flow emits `epic-wedged` escalation wakes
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
		{"no signal", UnblockParked{Bead: "b", Labels: []string{"needs-human"}}, WakeParkedNeedsHuman},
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
	if !slices.Contains(h.flow.LevelKinds(), WakeParkResolved) {
		t.Fatalf("LevelKinds() = %v, want %q included", h.flow.LevelKinds(), WakeParkResolved)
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
}

func TestUnblockEmitsParkedNeedsHumanWhenNoOpenPrerequisites(t *testing.T) {
	p := UnblockParked{
		RunID:  "run-13",
		Bead:   "lotan-p129y.13",
		Reason: "needs human decision",
		Labels: []string{"needs-human"},
	}
	h := newUbHarness(t, UnblockClient{
		ClientID: "host1",
		Parked:   []UnblockParked{p, p}, // duplicate in one tick produces only one wake
	})
	if !slices.Contains(h.flow.LevelKinds(), WakeParkedNeedsHuman) {
		t.Fatalf("LevelKinds() = %v, want %q included", h.flow.LevelKinds(), WakeParkedNeedsHuman)
	}
	ws := h.tick(t)
	if len(ws) != 1 {
		t.Fatalf("wakes = %+v, want 1 wake", ws)
	}
	w := ws[0]
	if w.Flow != UnblockFlowName || w.Kind != WakeParkedNeedsHuman || w.Severity != WakeEscalate || w.Target != p.Bead {
		t.Fatalf("wake = %+v, want unblock/parked-needs-human escalate for %s", w, p.Bead)
	}
	if wantKey := "unblock|parked-needs-human|host1|lotan-p129y.13"; w.DedupKey != wantKey {
		t.Errorf("dedup_key = %q, want %q", w.DedupKey, wantKey)
	}
	if !slices.Contains([]string{w.Facts["reason"].(string)}, "needs human decision") {
		t.Errorf("facts.reason = %v, want %q", w.Facts["reason"], "needs human decision")
	}
	if w.Facts["bead"] != p.Bead || w.Facts["run"] != p.RunID || w.Facts["client"] != "host1" ||
		!reflect.DeepEqual(w.Facts["labels"], []any{"needs-human"}) {
		t.Errorf("facts = %+v", w.Facts)
	}
	if !ParkAwaitsOwner(p) {
		t.Error("ParkAwaitsOwner(p) = false, want true")
	}

	// Parked beads with open blockers, open/unknown PRs, or resolved prerequisites
	// must NOT emit WakeParkedNeedsHuman.
	for _, tc := range []struct {
		name   string
		parked UnblockParked
	}{
		{"open blocker", UnblockParked{Bead: "b-open", Labels: []string{"needs-human"}, OpenBlockers: []string{"b-dep"}}},
		{"open pr", UnblockParked{Bead: "b-pr", Labels: []string{"needs-human"}, PRs: []UnblockPRRef{{Number: 7, State: PRRefOpen}}}},
		{"unknown pr", UnblockParked{Bead: "b-unk", Labels: []string{"needs-human"}, PRs: []UnblockPRRef{{Number: 7}}}},
		{"resolved prerequisite", UnblockParked{Bead: "b-res", Labels: []string{"needs-human"}, ClosedBlockers: []string{"b-dep"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ParkAwaitsOwner(tc.parked) {
				t.Fatalf("ParkAwaitsOwner(%s) = true, want false", tc.name)
			}
			h := newUbHarness(t, UnblockClient{ClientID: "host1", Parked: []UnblockParked{tc.parked}})
			for _, w := range h.tick(t) {
				if w.Kind == WakeParkedNeedsHuman {
					t.Fatalf("unexpected WakeParkedNeedsHuman wake: %+v", w)
				}
			}
		})
	}
}
