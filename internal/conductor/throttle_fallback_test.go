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

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Anthropic 95% halt pauses google-ai-ultra fallback admission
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

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Immediate recycling of running native google-ai-ultra Build panes on latch activation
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
