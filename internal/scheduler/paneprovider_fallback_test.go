// Tests of the google-ai-ultra -> agy fallback routing: Build panes routed to
// google-ai-ultra run a Claude orchestrator while keeping their accounting
// provider, Research panes are pinned to anthropic, recycled panes get the
// fallback handoff notice, and rate-limited google-ai-ultra exits feed the
// latch once per spawn.
package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/budget"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/usage"
)

const (
	fallbackGeminiModel = "google-ai-ultra/gemini-orch"
	fallbackArchModel   = "anthropic/arch-model"
	// fallbackSettings binds the orchestrator and the research persona on
	// anthropic and google-ai-ultra, with reviewers on both.
	fallbackSettings = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "high"},
      "architect": {"model": "` + fallbackArchModel + `", "thinking": "high"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "google-ai-ultra": {
        "build-orchestrator": {"model": "` + fallbackGeminiModel + `", "thinking": "low"},
        "architect": {"model": "google-ai-ultra/gemini-arch", "thinking": "low"},
        "workflow-mechanic": {"model": "google-ai-ultra/gemini-mech", "thinking": "low"},
        "release-mechanic": {"model": "google-ai-ultra/gemini-mech", "thinking": "low"}
      }
    },
    "reviewerBindings": {
      "review-sdet": {
        "anthropic": {"model": "anthropic/review-model", "thinking": "high"},
        "google-ai-ultra": {"model": "google-ai-ultra/review-gemini", "thinking": "high"}
      }
    }
  }
}`
)

// fallbackOrders has google-ai-ultra with more headroom than anthropic, the
// agy fallback set to fallback, and anthropic halted when anthropicHalted.
func fallbackOrders(fallback, anthropicHalted bool) *ThrottleOrders {
	return &ThrottleOrders{Level: "none", AgyFallback: fallback, Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Level: "none", Pct: 70, Discovered: true, Halted: anthropicHalted, Share: 1, Cap: 2},
		{Provider: events.ProviderGoogleAIUltra, Level: "none", Pct: 10, Discovered: true, Share: 1, Cap: 2},
	}}
}

func TestAgyFallbackBuildPaneOnGoogleRunsClaude(t *testing.T) {
	s := paneProviderScheduler(t, fallbackSettings, fallbackOrders(true, false))
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderGoogleAIUltra || pm.Model != orchestratorTestModel || pm.Effort != "high" {
		t.Errorf("route = %s %s %s, want google-ai-ultra with the anthropic model and effort", pm.Provider, pm.Model, pm.Effort)
	}
	if !pm.CrossFamily {
		t.Errorf("CrossFamily = false, want true: anthropic is available to review")
	}
	data := map[string]any{}
	pm.journalRouteInto(data)
	if data[events.RunSpawnedProviderKey] != events.ProviderGoogleAIUltra || data[events.RunSpawnedAgyFallbackKey] != true {
		t.Errorf("route journal = %v, want provider google-ai-ultra and agy_fallback true", data)
	}
}

func TestAgyFallbackOffKeepsNativeGoogleRoute(t *testing.T) {
	s := paneProviderScheduler(t, fallbackSettings, fallbackOrders(false, false))
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderGoogleAIUltra || pm.Model != fallbackGeminiModel || pm.Effort != "low" {
		t.Errorf("route = %s %s %s, want native google-ai-ultra", pm.Provider, pm.Model, pm.Effort)
	}
	data := map[string]any{}
	pm.journalRouteInto(data)
	if _, has := data[events.RunSpawnedAgyFallbackKey]; has {
		t.Errorf("route journal = %v, want no agy_fallback key", data)
	}
}

func TestAgyFallbackResearchPaneIsPinnedToAnthropic(t *testing.T) {
	s := paneProviderScheduler(t, fallbackSettings, fallbackOrders(true, false))
	s.Config.Worker.ResearchCommand = []string{"pi", "--model", "{model}", "{bead}"}
	pm, err := s.buildPaneModel(events.WorkflowResearch, "r1")
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderAnthropic || pm.Model != fallbackArchModel || pm.AgyFallback {
		t.Errorf("research route = %s %s fallback=%v, want anthropic %s", pm.Provider, pm.Model, pm.AgyFallback, fallbackArchModel)
	}

	s.paneOrders = fallbackOrders(true, true)
	_, err = s.buildPaneModel(events.WorkflowResearch, "r1")
	var deferral *paneDeferral
	if !errors.As(err, &deferral) || !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("anthropic halted: err = %v, want a pane deferral, never google-ai-ultra", err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Immediate recycling of running native google-ai-ultra Build panes on latch activation
func TestAgyFallbackHandoffTargetGetsFallbackNotice(t *testing.T) {
	w, led, pane := throttledWorld(t)
	o := providerOrders()
	o.RequestHandoff = []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead,
		Provider: events.ProviderGoogleAIUltra, Reason: HandoffReasonAgyFallback}}

	w.tickAs(throttleCtx(o), nil)

	want := AgyFallbackHandoffNotice(headlessBead, 120)
	var got []string
	for _, wr := range w.Zellij.Written {
		if wr[0] == pane {
			got = append(got, wr[1])
		}
	}
	if !reflect.DeepEqual(got, []string{want}) {
		t.Fatalf("typed = %q, want [%q]", got, want)
	}
	if !reflect.DeepEqual(led.requestProv, []string{events.ProviderGoogleAIUltra}) {
		t.Errorf("ledger provider = %v, want google-ai-ultra", led.requestProv)
	}
}

func TestAgyFallbackRateLimitedExitFeedsLatchOncePerSpawn(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	latch := filepath.Join(home, fspath.AppDirName, "agy-fallback.json")

	s, _, st := newTestScheduler(t)
	s.AgyFallbackPath = latch
	mustRecord(t, st, "g1", events.RunClaimed, map[string]any{"bead": "g1"}, events.ActorScheduler)
	exitOn := func(spawn string) {
		mustRecord(t, st, "g1", events.RunSpawned, map[string]any{
			"pane_id": "terminal_7", "tab_id": int64(1), "spawn": spawn,
			events.RunSpawnedProviderKey: events.ProviderGoogleAIUltra,
		}, events.ActorScheduler)
		mustRecord(t, st, "g1", events.WorkerFailed, map[string]any{
			"spawn": spawn, "exit_code": int64(1), "reason": budget.RateLimitedReason,
		}, events.ActorWorker)
	}
	tick := func() usage.AgyFallbackState {
		t.Helper()
		board, err := st.LoadBoard()
		if err != nil {
			t.Fatal(err)
		}
		var report TickReport
		s.recordAgyFallback429s(board, &report)
		if len(report.Errors) != 0 {
			t.Fatalf("errors = %v", report.Errors)
		}
		state, err := usage.ReadAgyFallback(latch)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}

	exitOn("s1")
	if got := tick(); got.Active || len(got.Recent429Ms) != 1 {
		t.Fatalf("after one rate-limited exit: %+v, want one recent 429, inactive", got)
	}
	if got := tick(); got.Active || len(got.Recent429Ms) != 1 {
		t.Fatalf("same spawn rescanned: %+v, want it counted once", got)
	}
	exitOn("s2")
	if got := tick(); !got.Active || got.Reason != usage.AgyFallbackReasonConsecutive {
		t.Fatalf("second spawn rate limited: %+v, want a consecutive-429 latch", got)
	}
}

// Regression test for lotan-q81xw.6: while agy fallback is active and anthropic
// is throttled (80%, cap 2), two running google-ai-ultra fallback panes (which
// run Claude orchestrators) fill anthropic's cap, so choosePaneProvider must
// not route a third pane to google-ai-ultra or anthropic when a healthy third
// provider has room.
func TestAgyFallbackCountsFallbackPanesTowardAnthropicCap(t *testing.T) {
	orders := &ThrottleOrders{
		Level:       "80%",
		AgyFallback: true,
		Providers: []ProviderOrders{
			{Provider: events.ProviderAnthropic, Level: "80%", Pct: 80, Discovered: true, Share: 3, Cap: 2},
			{Provider: events.ProviderGoogleAIUltra, Level: "none", Pct: 12, Discovered: true, Share: 3, Cap: 2},
			{Provider: paneProviderCodex, Level: "none", Pct: 20, Discovered: true, Share: 3, Cap: 3},
		},
	}
	s := paneProviderScheduler(t, fallbackSettings, orders)
	for _, id := range []string{"fb-1", "fb-2"} {
		mustRecord(t, s.Store, id, events.RunClaimed, map[string]any{"bead": id}, events.ActorScheduler)
		mustRecord(t, s.Store, id, events.RunSpawned, map[string]any{
			"pane_id": "terminal_" + id, "tab_id": int64(1), "spawn": "s1",
			events.RunSpawnedProviderKey:    events.ProviderGoogleAIUltra,
			events.RunSpawnedAgyFallbackKey: true,
		}, events.ActorScheduler)
	}
	board, err := s.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	live := liveByProvider(board.SlotHolders(), "")
	if live[events.ProviderAnthropic] != 2 {
		t.Fatalf("liveByProvider = %v, want anthropic=2 for two agy-fallback panes", live)
	}
	got := choosePaneProvider(orders, live, func(string) bool { return true }, []string{
		events.ProviderAnthropic, events.ProviderGoogleAIUltra, paneProviderCodex,
	})
	if got.Provider != paneProviderCodex {
		t.Fatalf("choosePaneProvider = %+v, want %q once anthropic cap 2 is filled by fallback panes", got, paneProviderCodex)
	}
}
