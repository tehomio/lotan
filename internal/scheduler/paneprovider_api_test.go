// The API-billing-mode Build pane provider: apiPaneProvider's first-key rule,
// buildPaneModel's API branch (no throttle orders or usage state read,
// CrossFamily fails closed), no settings swap, and the spawn path end to end,
// with subscription mode as the control.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// apiPaneKeys is the codex-first key order the API-mode tests configure.
var apiPaneKeys = []string{paneProviderCodex, events.ProviderAnthropic}

// apiPaneScheduler is paneProviderScheduler in API billing mode with keys as
// [usage] auth_keys.
func apiPaneScheduler(t *testing.T, settings string, orders *ThrottleOrders, keys []string) *Scheduler {
	t.Helper()
	s := paneProviderScheduler(t, settings, orders)
	s.Config.Usage.Mode = config.UsageModeAPI
	s.Config.Usage.AuthKeys = keys
	return s
}

// apiPaneBuild is buildPaneModel for a Build pane, failing the test on error.
func apiPaneBuild(t *testing.T, s *Scheduler) paneModel {
	t.Helper()
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	return pm
}

func TestAPIPaneProviderUnit(t *testing.T) {
	only := func(allowed ...string) func(string) bool {
		return func(p string) bool { return slices.Contains(allowed, p) }
	}
	for name, tc := range map[string]struct {
		keys     []string
		routable func(string) bool
		want     string
	}{
		"first key routable":                   {keys: apiPaneKeys, routable: only(paneProviderCodex), want: paneProviderCodex},
		"first key not routable, later is":     {keys: apiPaneKeys, routable: only(events.ProviderAnthropic, "third"), want: events.ProviderAnthropic},
		"first key not routable, third is":     {keys: []string{"first", "second", "third"}, routable: only("third"), want: "third"},
		"first key not routable, none is":      {keys: apiPaneKeys, routable: only(), want: paneProviderCodex},
		"ultra first and routable":             {keys: []string{events.ProviderGoogleAIUltra, events.ProviderAnthropic}, routable: only(events.ProviderGoogleAIUltra, events.ProviderAnthropic), want: events.ProviderGoogleAIUltra},
		"first key anthropic and not routable": {keys: []string{events.ProviderAnthropic}, routable: only(), want: events.ProviderAnthropic},
		"empty list":                           {keys: []string{}, routable: only(paneProviderCodex), want: events.ProviderAnthropic},
		"nil list":                             {keys: nil, routable: only(paneProviderCodex), want: events.ProviderAnthropic},
	} {
		if got := apiPaneProvider(tc.keys, tc.routable); got != tc.want {
			t.Errorf("%s: apiPaneProvider = %q, want %q", name, got, tc.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#API-mode Build pane provider
func TestAPIPaneBuildChoosesFirstKeyWhenRoutable(t *testing.T) {
	s := apiPaneScheduler(t, paneProviderSettings, nil, apiPaneKeys)
	pm := apiPaneBuild(t, s)
	if pm.Provider != paneProviderCodex || pm.Model != paneProviderCodexModel || pm.Effort != "xhigh" {
		t.Errorf("route = %s %s %s, want %s %s xhigh", pm.Provider, pm.Model, pm.Effort, paneProviderCodex, paneProviderCodexModel)
	}
	if pm.CrossFamily || pm.Persona != orchestratorTestPersona {
		t.Errorf("pm = %+v, want CrossFamily=false, build and the orchestrator persona", pm)
	}
}

func TestAPIPaneBuildFallsBackToAnthropic(t *testing.T) {
	for name, tc := range map[string]struct {
		settings string
		keys     []string
	}{
		"no codex table":         {settings: paneProviderNoCodex, keys: apiPaneKeys},
		"empty auth keys":        {settings: paneProviderSettings, keys: nil},
		"anthropic is the first": {settings: paneProviderSettings, keys: []string{events.ProviderAnthropic, paneProviderCodex}},
	} {
		pm := apiPaneBuild(t, apiPaneScheduler(t, tc.settings, nil, tc.keys))
		if pm.Provider != events.ProviderAnthropic || pm.Model != orchestratorTestModel || pm.Effort != "high" {
			t.Errorf("%s: route = %s %s %s, want anthropic %s high", name, pm.Provider, pm.Model, pm.Effort, orchestratorTestModel)
		}
		if pm.CrossFamily {
			t.Errorf("%s: CrossFamily = true, want false in API mode", name)
		}
	}
}

// TestAPIPaneBuildIgnoresThrottleOrders: orders that would pick anthropic or
// allow cross_family do not change the API choice, and CrossFamily fails closed.
func TestAPIPaneBuildIgnoresThrottleOrders(t *testing.T) {
	for name, orders := range map[string]*ThrottleOrders{
		"anthropic has headroom":         paneProviderOrders(10, 90, false),
		"anthropic picked, codex halted": paneProviderOrders(10, 90, true),
		"codex has headroom":             paneProviderOrders(70, 10, false),
		"codex halted, anthropic busy":   paneProviderOrders(70, 10, true),
	} {
		s := apiPaneScheduler(t, paneProviderSettings, orders, apiPaneKeys)
		pm := apiPaneBuild(t, s)
		if pm.Provider != paneProviderCodex || pm.Model != paneProviderCodexModel || pm.CrossFamily {
			t.Errorf("%s: pm = %+v, want codex with CrossFamily=false whatever orders/seams say", name, pm)
		}
	}
}

// TestAPIPaneNonModelPanesFailClosedOnCrossFamily: Research and non-{model}
// Build panes fail closed in API mode even when another provider is up.
func TestAPIPaneNonModelPanesFailClosedOnCrossFamily(t *testing.T) {
	for name, tc := range map[string]struct {
		workflow string
		command  []string
	}{
		"research":                {workflow: events.WorkflowResearch, command: paneEffortCommand},
		"no placeholder":          {workflow: events.WorkflowBuild, command: []string{"pi", "run"}},
		"effort placeholder only": {workflow: events.WorkflowBuild, command: []string{"pi", "--thinking", "{effort}"}},
	} {
		build := func(mode string) paneModel {
			s := apiPaneScheduler(t, paneProviderSettings, paneProviderOrders(10, 10, false), apiPaneKeys)
			s.Config.Usage.Mode = mode
			s.Config.Worker.Command = tc.command
			pm, err := s.buildPaneModel(tc.workflow, paneModelBead)
			if err != nil {
				t.Fatalf("%s/%s: buildPaneModel: %v", name, mode, err)
			}
			return pm
		}
		api, subscription := build(config.UsageModeAPI), build(config.UsageModeSubscription)
		if api.Provider != events.ProviderAnthropic || api.CrossFamily {
			t.Errorf("%s: api route = %+v, want anthropic with CrossFamily=false", name, api.paneRoute)
		}
		if subscription.Provider != events.ProviderAnthropic || !subscription.CrossFamily {
			t.Errorf("%s: sub route = %+v, want anthropic with CrossFamily=true", name, subscription.paneRoute)
		}
	}
}

// TestAPIPaneSpawnJournalsCodexAndCrossFamilyFalse: one tick in API mode
// journals the first auth key as provider, cross_family=false, and runs no
// git settings swap calls.
func TestAPIPaneSpawnJournalsCodexAndCrossFamilyFalse(t *testing.T) {
	w := providerWorld(t, paneProviderSettings)
	w.S.Config.Usage.Mode = config.UsageModeAPI
	w.S.Config.Usage.AuthKeys = apiPaneKeys
	seedWorktree(t, w, "tevel-c1")
	w.ready(seniorBead("tevel-c1"))
	report := w.tickAs(throttleCtx(*paneProviderOrders(10, 10, false)), nil)
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if len(w.Runner.CallsMatching("git")) != 0 {
		t.Errorf("git calls = %q, want none in API mode", w.Runner.CallsMatching("git"))
	}
	ev := w.spawnedEvent("tevel-c1")
	assertRoute(t, ev.Data, paneProviderCodex, false)
	if ev.Data["model"] != paneProviderCodexModel {
		t.Errorf("run.spawned model = %v, want %s", ev.Data["model"], paneProviderCodexModel)
	}
}

// TestAPIPaneSubscriptionControl: with the mode explicitly subscription, nil
// orders fall back to the first routable auth key and headroom picks the
// provider otherwise.
func TestAPIPaneSubscriptionControl(t *testing.T) {
	for name, tc := range map[string]struct {
		orders *ThrottleOrders
		want   string
	}{
		"nil orders":         {orders: nil, want: paneProviderCodex},
		"anthropic headroom": {orders: paneProviderOrders(10, 70, false), want: events.ProviderAnthropic},
	} {
		s := apiPaneScheduler(t, paneProviderSettings, tc.orders, apiPaneKeys)
		s.Config.Usage.Mode = config.UsageModeSubscription
		if pm := apiPaneBuild(t, s); pm.Provider != tc.want {
			t.Errorf("%s: provider = %s, want %s", name, pm.Provider, tc.want)
		}
	}
}
