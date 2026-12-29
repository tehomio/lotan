package conductor

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/usage"
)

// fallbackWorld is a throttle world in subscription mode with google-ai-ultra
// configured, agy available, and the latch file under a private temp HOME.
func fallbackWorld(t *testing.T, maxPanes int, authKeys ...string) *throttleWorld {
	t.Helper()
	tw := newThrottleWorld(t, maxPanes)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	tw.config.Usage.Mode = config.UsageModeSubscription
	tw.config.Usage.AuthKeys = authKeys
	tw.config.Usage.AgyFallback = config.UsageAgyFallbackAuto
	tw.seams.AgyFallbackPath = filepath.Join(home, fspath.AppDirName, "agy-fallback.json")
	tw.seams.AgyAvailable = func() bool { return true }
	tw.seams.Now = func() time.Time { return harnessNow }
	tw.seams.HandoffGraceSeconds = 120
	return tw
}

func (tw *throttleWorld) latch(s usage.AgyFallbackState) {
	tw.t.Helper()
	if err := usage.WriteAgyFallback(tw.seams.AgyFallbackPath, s); err != nil {
		tw.t.Fatal(err)
	}
}

func (tw *throttleWorld) manualLatch() {
	tw.t.Helper()
	if _, err := usage.SetAgyFallbackManual(tw.seams.AgyFallbackPath, harnessNow, ""); err != nil {
		tw.t.Fatal(err)
	}
}

// fallbackRun seeds run-<n> spawned on provider, as a fallback pane when agyFallback.
func (tw *throttleWorld) fallbackRun(n int, provider, workflow string, agyFallback bool) {
	tw.t.Helper()
	claimed := map[string]any{"bead": fmt.Sprintf("bead-%d", n), "domain": testFleet}
	if workflow != "" {
		claimed[events.RunClaimedWorkflowKey] = workflow
	}
	spawned := map[string]any{"pane_id": fmt.Sprintf("terminal_%d", n), events.RunSpawnedProviderKey: provider}
	if agyFallback {
		spawned[events.RunSpawnedAgyFallbackKey] = true
	}
	id := fmt.Sprintf("run-%d", n)
	recordRun(tw.t, tw.seed, id, events.RunClaimed, claimed)
	recordRun(tw.t, tw.seed, id, events.RunSpawned, spawned)
}

func (tw *throttleWorld) schedulerEvents(name string) []map[string]any {
	tw.t.Helper()
	recs, err := journal.Read(tw.store.JournalPath(config.SchedulerRunID))
	if err != nil && !os.IsNotExist(err) {
		tw.t.Fatal(err)
	}
	var out []map[string]any
	for _, r := range recs {
		if r.Event == name {
			out = append(out, r.Data)
		}
	}
	return out
}

func healthyProviders(keys ...string) []throttle.ProviderDecision {
	out := make([]throttle.ProviderDecision, len(keys))
	for i, k := range keys {
		out[i] = throttle.ProviderDecision{Provider: k, Discovered: true, Level: throttle.LevelFull, Share: 2, Cap: 2}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Anthropic 95% halt pauses google-ai-ultra fallback admission
func TestAgyFallbackAnthropicHaltPausesGoogleAIUltra(t *testing.T) {
	for _, tc := range []struct {
		name       string
		keys       []string
		wantHalted bool
	}{
		{"two providers halt the fleet", []string{events.ProviderAnthropic, events.ProviderGoogleAIUltra}, true},
		{"healthy codex stays open", []string{events.ProviderAnthropic, events.ProviderGoogleAIUltra, codexKey}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tw := fallbackWorld(t, 6, tc.keys...)
			tw.manualLatch()
			providers := healthyProviders(tc.keys...)
			providers[0] = throttle.ProviderDecision{Provider: events.ProviderAnthropic, Discovered: true,
				Level: throttle.LevelHalted, Pct: 96, Halted: true}
			tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
				Level: throttle.LevelFull, Cap: 2 * (len(tc.keys) - 1), Providers: providers}}
			tw.rotate()
			o := tw.contexts[0].Throttle
			if !o.AgyFallback {
				t.Fatal("orders.AgyFallback = false with an active latch")
			}
			ultra := o.Providers[1]
			if !ultra.Halted || ultra.Share != 0 || ultra.Cap != 0 {
				t.Fatalf("google-ai-ultra orders = %+v, want halted with share and cap 0", ultra)
			}
			if o.Halted != tc.wantHalted {
				t.Fatalf("fleet halted = %t, want %t", o.Halted, tc.wantHalted)
			}
			if len(tc.keys) == 3 && (o.Providers[2].Halted || o.Providers[2].Cap != 2) {
				t.Fatalf("codex orders = %+v, want open with cap 2", o.Providers[2])
			}
			wantBudget := 2 * (len(tc.keys) - 2)
			if tw.budgets[0] == nil || *tw.budgets[0] != wantBudget {
				t.Fatalf("budget = %s, want %d", fmtBudget(tw.budgets[0]), wantBudget)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Immediate recycling of running native google-ai-ultra Build panes on latch activation
func TestAgyFallbackRecyclesOnlyNativeGoogleBuildRuns(t *testing.T) {
	tw := fallbackWorld(t, 6, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	tw.manualLatch()
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.LevelFull, Cap: 4, Providers: healthyProviders(events.ProviderAnthropic, events.ProviderGoogleAIUltra)}}
	tw.fallbackRun(1, events.ProviderGoogleAIUltra, "", false)                      // native Build: recycled
	tw.fallbackRun(2, events.ProviderGoogleAIUltra, "", true)                       // already recycled
	tw.fallbackRun(3, events.ProviderGoogleAIUltra, events.WorkflowResearch, false) // Research
	tw.fallbackRun(4, events.ProviderGoogleAIUltra, "", false)
	tw.parkRunNotLost(4, "blocked") // parked
	tw.fallbackRun(5, events.ProviderAnthropic, "", false)
	tw.rotate()
	got := tw.contexts[0].Throttle.RequestHandoff
	want := []scheduler.HandoffTarget{{RunID: "run-1", BeadID: "bead-1",
		Provider: events.ProviderGoogleAIUltra, Reason: scheduler.HandoffReasonAgyFallback}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RequestHandoff = %+v, want %+v", got, want)
	}
}

func TestAgyFallbackExpiredAutoLatchClearsAtMonthReset(t *testing.T) {
	tw := fallbackWorld(t, 6, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	latchedAt := harnessNow.AddDate(0, -1, 0)
	tw.latch(usage.AgyFallbackState{Active: true, Source: usage.AgyFallbackSourceAuto,
		Reason: usage.AgyFallbackReasonQuota, LatchedAtMs: latchedAt.UnixMilli(),
		ExpiresAtMs: usage.NextMonthResetUTC(latchedAt).UnixMilli()})
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.LevelFull, Cap: 4, Providers: healthyProviders(events.ProviderAnthropic, events.ProviderGoogleAIUltra)}}
	tw.fallbackRun(1, events.ProviderGoogleAIUltra, "", false)
	tw.rotate()
	o := tw.contexts[0].Throttle
	if o.AgyFallback || len(o.RequestHandoff) != 0 {
		t.Fatalf("orders = %+v, want fallback off and nothing recycled", o)
	}
	s, err := usage.ReadAgyFallback(tw.seams.AgyFallbackPath)
	if err != nil || s.Active {
		t.Fatalf("latch after rotation = %+v, %v; want cleared", s, err)
	}
	cleared := tw.schedulerEvents(events.UsageAgyFallbackCleared)
	if len(cleared) != 1 || cleared[0]["reason"] != "month-reset" {
		t.Fatalf("cleared records = %v, want one month-reset", cleared)
	}
}

func TestAgyFallbackIneffectiveIgnoresTheLatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(tw *throttleWorld)
	}{
		{"agy_fallback off", func(tw *throttleWorld) { tw.config.Usage.AgyFallback = config.UsageAgyFallbackOff }},
		{"agy unavailable", func(tw *throttleWorld) { tw.seams.AgyAvailable = func() bool { return false } }},
		{"api mode", func(tw *throttleWorld) { tw.config.Usage.Mode = config.UsageModeAPI }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tw := fallbackWorld(t, 6, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
			tw.manualLatch()
			tc.setup(tw)
			tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
				Level: throttle.LevelFull, Cap: 4, Providers: healthyProviders(events.ProviderAnthropic, events.ProviderGoogleAIUltra)}}
			tw.fallbackRun(1, events.ProviderGoogleAIUltra, "", false)
			tw.rotate()
			if o := tw.contexts[0].Throttle; o.AgyFallback || len(o.RequestHandoff) != 0 {
				t.Fatalf("orders = %+v, want fallback off and nothing recycled", o)
			}
		})
	}
}

// The transition journaling is relative to the previous rotation of the same
// conductor: the first rotation sets the baseline silently, a later activation
// is journaled with the runs it recycled.
func TestAgyFallbackActivationIsJournaledOnTransition(t *testing.T) {
	tw := fallbackWorld(t, 6, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.LevelFull, Cap: 4, Providers: healthyProviders(events.ProviderAnthropic, events.ProviderGoogleAIUltra)}}
	tw.fallbackRun(1, events.ProviderGoogleAIUltra, "", false)
	c := New(tw.config, tw.store, tw.seams, false, false)
	c.throttleCeiling(fleets.Registration{Domain: testFleet}, 6)
	tw.manualLatch()
	c.throttleCeiling(fleets.Registration{Domain: testFleet}, 6)
	got := tw.schedulerEvents(events.UsageAgyFallbackActivated)
	if len(got) != 1 || got[0]["source"] != usage.AgyFallbackSourceManual ||
		!reflect.DeepEqual(got[0]["recycled_runs"], []any{"run-1"}) {
		t.Fatalf("activated records = %v, want one manual activation recycling run-1", got)
	}
}

// Regression test for lotan-q81xw.6: with max_panes=8, anthropic and
// google-ai-ultra (1:1), agy fallback active, and anthropic at 80% (share 4,
// cap 2, force cap 3), fallback panes running a Claude orchestrator must count
// toward anthropic's cap and hardening force cap rather than letting 8 Claude
// panes keep running or admitting new panes past cap 2.
func TestAgyFallbackCountsFallbackPanesTowardAnthropicCapAndHardening(t *testing.T) {
	obs := func(pct float64) func() throttle.PooledObservation {
		return func() throttle.PooledObservation {
			return throttle.PooledObservation{
				Known: true, Detected: true, Fresh: true, FreshPct: pct, AnyPct: pct,
				FreshReset: harnessNow.Add(5 * time.Hour), AnyReset: harnessNow.Add(5 * time.Hour), At: harnessNow,
			}
		}
	}
	tw := fallbackWorld(t, 8, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	tw.config.Guardrails.MaxSpawnsPerTick = 8
	tw.manualLatch()
	tw.seams.Throttle = throttle.NewFleetController(tw.ledger, []throttle.FleetProvider{
		{Key: events.ProviderAnthropic, Weight: 1, Observe: obs(80)},
		{Key: events.ProviderGoogleAIUltra, Weight: 1, Observe: obs(12), Discovered: func() bool { return true }},
	}, func() time.Time { return harnessNow }, tw.rec.notify)

	// 8 live Claude panes: 3 native anthropic + 5 google-ai-ultra fallback.
	for i := 1; i <= 3; i++ {
		tw.fallbackRun(i, events.ProviderAnthropic, "", false)
	}
	for i := 4; i <= 8; i++ {
		tw.fallbackRun(i, events.ProviderGoogleAIUltra, "", true)
	}
	tw.rotate()

	if tw.budgets[0] == nil || *tw.budgets[0] != 0 {
		t.Fatalf("budget at 8 live Claude panes = %s, want 0", fmtBudget(tw.budgets[0]))
	}
	o := tw.contexts[0].Throttle
	if len(o.RequestHandoff) != 5 {
		t.Fatalf("RequestHandoff count = %d (%+v), want 5 (hardening 8 Claude panes to anthropic force cap 3)", len(o.RequestHandoff), o.RequestHandoff)
	}
	for _, h := range o.RequestHandoff {
		if h.Provider != events.ProviderAnthropic {
			t.Errorf("handoff target %+v has provider %q, want %q", h, h.Provider, events.ProviderAnthropic)
		}
	}

	// With 3 Claude panes remaining (1 native + 2 fallback), cap 2 still holds
	// admission closed and surfaces the throttle hold reason.
	tw2 := fallbackWorld(t, 8, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	tw2.config.Guardrails.MaxSpawnsPerTick = 8
	tw2.manualLatch()
	tw2.seams.Throttle = throttle.NewFleetController(tw2.ledger, []throttle.FleetProvider{
		{Key: events.ProviderAnthropic, Weight: 1, Observe: obs(80)},
		{Key: events.ProviderGoogleAIUltra, Weight: 1, Observe: obs(12), Discovered: func() bool { return true }},
	}, func() time.Time { return harnessNow }, tw2.rec.notify)
	tw2.fallbackRun(1, events.ProviderAnthropic, "", false)
	tw2.fallbackRun(2, events.ProviderGoogleAIUltra, "", true)
	tw2.fallbackRun(3, events.ProviderGoogleAIUltra, "", true)
	tw2.rotate()
	if tw2.budgets[0] == nil || *tw2.budgets[0] != 0 {
		t.Fatalf("budget at 3 live Claude panes = %s, want 0 (cap 2)", fmtBudget(tw2.budgets[0]))
	}
	if want := "throttle cap 2 of 8: anthropic 80%"; tw2.contexts[0].Throttle.AdmissionHold != want {
		t.Fatalf("AdmissionHold = %q, want %q", tw2.contexts[0].Throttle.AdmissionHold, want)
	}

	// With 1 fallback pane remaining, cap 2 admits at most 1 more pane (not 7).
	tw3 := fallbackWorld(t, 8, events.ProviderAnthropic, events.ProviderGoogleAIUltra)
	tw3.config.Guardrails.MaxSpawnsPerTick = 8
	tw3.manualLatch()
	tw3.seams.Throttle = throttle.NewFleetController(tw3.ledger, []throttle.FleetProvider{
		{Key: events.ProviderAnthropic, Weight: 1, Observe: obs(80)},
		{Key: events.ProviderGoogleAIUltra, Weight: 1, Observe: obs(12), Discovered: func() bool { return true }},
	}, func() time.Time { return harnessNow }, tw3.rec.notify)
	tw3.fallbackRun(1, events.ProviderGoogleAIUltra, "", true)
	tw3.rotate()
	if tw3.budgets[0] == nil || *tw3.budgets[0] != 1 {
		t.Fatalf("budget at 1 live fallback pane = %s, want 1 (cap 2)", fmtBudget(tw3.budgets[0]))
	}
}
