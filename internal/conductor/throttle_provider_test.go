package conductor

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/throttle"
)

const codexKey = "openai-codex"

// fakeFleetThrottle returns a canned fleet Decision over the real ledger.
type fakeFleetThrottle struct {
	dec    throttle.Decision
	ledger *throttle.Ledger
}

func (f *fakeFleetThrottle) Advance(int) (throttle.Decision, error) { return f.dec, nil }
func (f *fakeFleetThrottle) State() (throttle.State, error)         { return throttle.State{}, nil }
func (f *fakeFleetThrottle) Ledger() *throttle.Ledger               { return f.ledger }

// providerRun seeds one active run on provider ("" journals no provider key).
func (tw *throttleWorld) providerRun(n int, provider string) {
	tw.t.Helper()
	tw.providerRunAs(n, provider, "")
}

// providerRunAs is providerRun with an explicit claim workflow ("" is a Build run).
func (tw *throttleWorld) providerRunAs(n int, provider, workflow string) {
	tw.t.Helper()
	data := map[string]any{"pane_id": fmt.Sprintf("terminal_%d", n)}
	if provider != "" {
		data[events.RunSpawnedProviderKey] = provider
	}
	claimed := map[string]any{"bead": fmt.Sprintf("bead-%d", n), "domain": testFleet}
	if workflow != "" {
		claimed[events.RunClaimedWorkflowKey] = workflow
	}
	if _, err := tw.seed.Record(fmt.Sprintf("run-%d", n), events.RunClaimed, claimed, events.ActorScheduler); err != nil {
		tw.t.Fatal(err)
	}
	if _, err := tw.seed.Record(fmt.Sprintf("run-%d", n), events.RunSpawned, data, events.ActorScheduler); err != nil {
		tw.t.Fatal(err)
	}
}

func TestThrottleProviderForceCapRetiresOnlyTheCrossingProvider(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	zero := 0
	four := 4
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.Level90, Pct: 91, Cap: 4,
		Providers: []throttle.ProviderDecision{
			{Provider: "anthropic", Discovered: true, Level: throttle.LevelFull, Pct: 10, Share: 4, Cap: 4, ForceCap: &four},
			{Provider: codexKey, Discovered: true, Level: throttle.Level90, Pct: 91, Share: 2, Cap: 0, ForceCap: &zero, Hardening: true},
		}}}
	tw.seams.HandoffGraceSeconds = 120
	tw.providerRun(1, codexKey)
	tw.providerRun(2, codexKey)
	tw.providerRun(3, "anthropic")
	tw.providerRun(4, "") // reads as anthropic
	tw.providerRun(5, "anthropic")
	tw.rotate()
	o := tw.contexts[0].Throttle
	if got, want := targetRuns(o), []string{"run-1", "run-2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	for _, tg := range o.RequestHandoff {
		if tg.Provider != codexKey {
			t.Fatalf("target %s provider = %q", tg.RunID, tg.Provider)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestThrottleAgyClaudeHaltRetiresOnlyAgyClaudePanes(t *testing.T) {
	tw := newThrottleWorld(t, 4)
	zero, four := 0, 4
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.LevelHalted, Pct: 96, Cap: 4,
		Providers: []throttle.ProviderDecision{
			{Provider: events.ProviderAgyGemini, Discovered: true, Level: throttle.LevelFull, Pct: 30, Share: 4, Cap: 4, ForceCap: &four},
			{Provider: events.ProviderAgyClaude, Discovered: true, Level: throttle.LevelHalted, Halted: true, Pct: 96, ForceCap: &zero, Hardening: true},
		}}}
	tw.seams.HandoffGraceSeconds = 120
	tw.providerRun(1, events.ProviderAgyClaude)
	tw.providerRun(2, events.ProviderAgyGemini)
	tw.providerRun(3, events.ProviderAgyClaude)
	tw.rotate()
	o := tw.contexts[0].Throttle
	if got, want := targetRuns(o), []string{"run-1", "run-3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	for _, tg := range o.RequestHandoff {
		if tg.Provider != events.ProviderAgyClaude {
			t.Fatalf("target %s provider = %q", tg.RunID, tg.Provider)
		}
	}
}

// The returned ceiling is the sum of the provider caps (6 wide, 4+0 -> 4), seen
// as the lone fleet's budget with nothing live.
func TestThrottleProviderCeilingIsTheSumOfCaps(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.Level90, Pct: 91, Cap: 4,
		Providers: []throttle.ProviderDecision{
			{Provider: "anthropic", Discovered: true, Level: throttle.LevelFull, Share: 4, Cap: 4},
			{Provider: codexKey, Discovered: true, Level: throttle.Level90, Pct: 91, Share: 2},
		}}}
	tw.rotate()
	if tw.budgets[0] == nil || *tw.budgets[0] != 4 {
		t.Fatalf("budget = %s, want 4", fmtBudget(tw.budgets[0]))
	}
}

func TestThrottleProviderHardenedIsJournaledForThatProviderOnly(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	four := 4
	zero := 0
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.Level80, Pct: 82, Cap: 4, Hardening: true,
		Providers: []throttle.ProviderDecision{
			{Provider: "anthropic", Discovered: true, Level: throttle.Level80, Pct: 82, Share: 4, Cap: 4, ForceCap: &four, Hardening: true},
			{Provider: codexKey, Discovered: true, Level: throttle.LevelFull, Share: 2, Cap: 2, ForceCap: &zero, Hardening: false},
		}}}
	tw.seams.HandoffGraceSeconds = 120
	tw.providerRun(1, "")
	tw.providerRun(2, "anthropic")
	tw.rotate()
	if n := len(tw.contexts[0].Throttle.RequestHandoff); n != 0 {
		t.Fatalf("%d handoffs requested", n)
	}
	recs, err := journal.Read(tw.config.UsageJournalPath())
	if err != nil {
		t.Fatal(err)
	}
	var hardened []map[string]any
	for _, r := range recs {
		if r.Event == throttle.EvHardened {
			hardened = append(hardened, r.Data)
		}
	}
	if len(hardened) != 1 || hardened[0]["provider"] != "anthropic" {
		t.Fatalf("hardened records = %v, want one for anthropic", hardened)
	}
}

func TestThrottleProviderOrdersMirrorTheDecision(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.Level75, Pct: 76, Cap: 4, Halted: false,
		Providers: []throttle.ProviderDecision{
			{Provider: "anthropic", Discovered: true, Level: throttle.Level75, Pct: 76, Share: 4, Cap: 3},
			{Provider: codexKey, Discovered: true, Level: throttle.LevelFull, Pct: 5, Share: 2, Cap: 1},
		}}}
	tw.rotate()
	o := tw.contexts[0].Throttle
	if len(o.Providers) != 2 || o.Providers[0].Provider != "anthropic" || o.Providers[0].Level != throttle.Level75.String() ||
		o.Providers[0].Pct != 76 || o.Providers[0].Cap != 3 || !o.Providers[0].Discovered ||
		o.Providers[1].Provider != codexKey || o.Providers[1].Share != 2 || o.Providers[1].Cap != 1 {
		t.Fatalf("providers = %+v", o.Providers)
	}
	if o.Level != "75%" || o.Pct != 76 {
		t.Fatalf("level/pct = %q/%v", o.Level, o.Pct)
	}
}

func TestThrottleEmptyProvidersLeavesOrdersProvidersNil(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	tw.useThrottle(nil)
	tw.runs(2, testFleet)
	tw.rotate()
	if o := tw.contexts[0].Throttle; o == nil || o.Providers != nil {
		t.Fatalf("orders = %+v", o)
	}
}

func TestThrottleAdmissionHoldNamesOnlyABindingUsageCap(t *testing.T) {
	for _, tc := range []struct {
		name          string
		live          int
		memoryCeiling string
		wantBudget    int
		wantReason    string
	}{
		{"binding", 4, "", 0, "throttle cap 4 of 6: anthropic 80%, openai-codex 75%"},
		{"room below usage cap", 3, "", 1, ""},
		{"already full without throttle", 5, "5G", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tw := newThrottleWorld(t, 6)
			if tc.memoryCeiling != "" {
				tw.deriveCeiling(tc.memoryCeiling, "1G")
			}
			tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
				Level: throttle.Level80, Cap: 4,
				Providers: []throttle.ProviderDecision{
					{Provider: "anthropic", Discovered: true, Level: throttle.Level80, Cap: 1},
					{Provider: codexKey, Discovered: true, Level: throttle.Level75, Cap: 3},
				},
			}}
			tw.runs(tc.live, testFleet)
			tw.rotate()
			if budget := tw.budgets[0]; budget == nil || *budget != tc.wantBudget {
				t.Fatalf("budget = %s, want %d", fmtBudget(budget), tc.wantBudget)
			}
			if got := tw.contexts[0].Throttle.AdmissionHold; got != tc.wantReason {
				t.Fatalf("hold = %q, want %q", got, tc.wantReason)
			}
		})
	}
}

func TestThrottleRedistributedSlotReachesDispatch(t *testing.T) {
	tw := newThrottleWorld(t, 6)
	obs := func(pct float64) func() throttle.PooledObservation {
		return func() throttle.PooledObservation {
			return throttle.PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: pct, AnyPct: pct,
				FreshReset: harnessNow.Add(5 * time.Hour), AnyReset: harnessNow.Add(5 * time.Hour), At: harnessNow}
		}
	}
	tw.seams.Throttle = throttle.NewFleetController(tw.ledger, []throttle.FleetProvider{
		{Key: "anthropic", Weight: 1, Observe: obs(83)},
		{Key: codexKey, Weight: 2, Observe: obs(27), Discovered: func() bool { return true }},
	}, func() time.Time { return harnessNow }, tw.rec.notify)
	tw.providerRun(1, "anthropic")
	for i := 2; i <= 5; i++ {
		tw.providerRun(i, codexKey)
	}
	tw.rotate()
	if budget := tw.budgets[0]; budget != nil {
		t.Fatalf("budget = %s: the 5 live panes must not block the sixth slot", fmtBudget(budget))
	}
	o := tw.contexts[0].Throttle
	if len(o.Providers) != 2 || o.Providers[0].Provider != "anthropic" || o.Providers[0].Cap != 1 ||
		o.Providers[1].Provider != codexKey || o.Providers[1].Cap != 5 {
		t.Fatalf("routing orders = %+v, want anthropic/codex caps 1/5", o.Providers)
	}
}

func TestThrottleOrdersAgyCrossFamilyPropagation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withThrottle bool
		apiMode      bool
		seamVal      bool
		want         bool
	}{
		{name: "throttle on and agy allows", withThrottle: true, seamVal: true, want: true},
		{name: "throttle on and agy halts", withThrottle: true, seamVal: false, want: false},
		{name: "api mode fails closed", withThrottle: true, apiMode: true, seamVal: true, want: false},
		{name: "throttle nil with agy seam carries CrossFamily", withThrottle: false, seamVal: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tw := newThrottleWorld(t, 6)
			if tc.withThrottle {
				tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{Level: throttle.LevelFull, Cap: 6}}
			}
			if tc.apiMode {
				tw.config.Usage.Mode = config.UsageModeAPI
			}
			tw.seams.AgyCrossFamily = func() bool { return tc.seamVal }
			tw.rotate()
			o := tw.contexts[0].Throttle
			if o == nil || o.AgyCrossFamily != tc.want {
				t.Fatalf("Throttle = %+v, want AgyCrossFamily=%t", o, tc.want)
			}
		})
	}
}

// A halted anthropic never pauses google-ai-ultra: the two providers are
// independent quota pools, so google-ai-ultra keeps its own cap and the fleet
// is not halted while it has headroom.
func TestThrottleHaltedAnthropicDoesNotPauseGoogleAIUltra(t *testing.T) {
	tw := newThrottleWorld(t, 2)
	obs := func(pct float64) func() throttle.PooledObservation {
		return func() throttle.PooledObservation {
			return throttle.PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: pct, AnyPct: pct,
				FreshReset: harnessNow.Add(5 * time.Hour), AnyReset: harnessNow.Add(5 * time.Hour), At: harnessNow}
		}
	}
	tw.seams.Throttle = throttle.NewFleetController(tw.ledger, []throttle.FleetProvider{
		{Key: events.ProviderAnthropic, Weight: 1, Observe: obs(97)},
		{Key: events.ProviderGoogleAIUltra, Weight: 1, Observe: obs(10), Discovered: func() bool { return true }},
	}, func() time.Time { return harnessNow }, tw.rec.notify)
	tw.rotate()
	o := tw.contexts[0].Throttle
	anthropic, ultra := o.Providers[0], o.Providers[1]
	if anthropic.Provider != events.ProviderAnthropic || !anthropic.Halted {
		t.Fatalf("anthropic orders = %+v, want halted", anthropic)
	}
	if ultra.Provider != events.ProviderGoogleAIUltra || ultra.Halted || ultra.Cap == 0 {
		t.Fatalf("google-ai-ultra orders = %+v, want unhalted with a non-zero cap", ultra)
	}
	if o.Halted {
		t.Fatal("fleet halted while google-ai-ultra has headroom")
	}
}

// A run carrying the google-ai-ultra provider (a Research run) is retired when
// that provider crosses 95%, and an anthropic Build run is left alone.
func TestThrottleRetiresResearchRunCarryingGoogleAIUltraAt95(t *testing.T) {
	tw := newThrottleWorld(t, 4)
	zero, two := 0, 2
	tw.seams.Throttle = &fakeFleetThrottle{ledger: tw.ledger, dec: throttle.Decision{
		Level: throttle.Level90, Pct: 95, Cap: 2,
		Providers: []throttle.ProviderDecision{
			{Provider: events.ProviderAnthropic, Discovered: true, Level: throttle.LevelFull, Pct: 10, Share: 2, Cap: 2, ForceCap: &two},
			{Provider: events.ProviderGoogleAIUltra, Discovered: true, Level: throttle.Level90, Pct: 95, Share: 2, Cap: 0, ForceCap: &zero, Hardening: true},
		}}}
	tw.seams.HandoffGraceSeconds = 120
	tw.providerRunAs(1, events.ProviderGoogleAIUltra, events.WorkflowResearch)
	tw.providerRun(2, events.ProviderAnthropic)
	tw.rotate()
	o := tw.contexts[0].Throttle
	if got, want := targetRuns(o), []string{"run-1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %v, want %v", got, want)
	}
	if p := o.RequestHandoff[0].Provider; p != events.ProviderGoogleAIUltra {
		t.Fatalf("target provider = %q, want %q", p, events.ProviderGoogleAIUltra)
	}
}
