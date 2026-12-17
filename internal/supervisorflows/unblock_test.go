package supervisorflows

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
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
		b := UnblockBlocked{Bead: bead, Blocker: blocker, BlockerOpen: true}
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

func TestUnblockOverHubRelayNeedsNoSSH(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := newUbHarness(t, UnblockClient{
		Exhausted: []UnblockExhaustion{{RunID: "r1", Reason: "no such host"}},
		Blocked:   []UnblockBlocked{{Bead: "a", Blocker: "up1", BlockerOpen: true}},
		Panes:     []UnblockPane{{RunID: "r2", PaneID: "p2", Screen: "x"}},
	})
	h.cfg.Unblock.StallMinutes = 5
	relay := HubRelay{BaseURL: srv.URL, Token: func() string { return "tok" }}
	run := func() {
		if _, err := h.reg.Run(context.Background(), UnblockFlowName, Env{
			Config: h.cfg, Now: h.now, Relay: relay, Counters: h.counters,
		}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	h.now = h.now.Add(5 * time.Minute)
	run()

	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{
		"POST /api/v1/clients/host1/clear-exhausted Bearer tok",
		"POST /api/v1/clients/host1/drain-add Bearer tok",
		"POST /api/v1/clients/host1/kill-pane Bearer tok",
	} {
		if !slices.Contains(paths, want) {
			t.Fatalf("hub saw %v; missing %q", paths, want)
		}
	}
}

func TestUnblockFailsWithoutRelay(t *testing.T) {
	h := newUbHarness(t, UnblockClient{})
	_, err := h.flow.Tick(context.Background(), Env{Config: h.cfg, Now: h.now, Counters: h.counters})
	if err == nil {
		t.Fatal("tick without a relay succeeded")
	}
}
