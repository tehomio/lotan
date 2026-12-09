// The Build pane's model resolution (panemodel.go) and the places it lands:
// the {model} substitution in [worker] command, the run.spawned payload, a
// revive, and the provider / cross_family route. The orchestrator persona's
// selection, refusals and floor are pinned in paneorchestrator_test.go.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
)

const (
	paneModelBead    = "tevel-a1"
	paneModelStartup = "startup/never-used"
	// paneModelSettings binds the orchestrator persona (build-orchestrator),
	// the mechanical tier, mid-engineer and senior-engineer; "unbound-one" is
	// a known persona with no model. No persona carries a thinking level. The
	// session-wide defaultModel must never be consulted.
	paneModelSettings = `{
  "defaultModel": "` + paneModelStartup + `",
  "subagents": {"agentOverrides": {
    "build-orchestrator": {"model": "` + orchestratorTestModel + `"},
    "mid-engineer": {"model": "anthropic/mid-model"},
    "senior-engineer": {"model": "anthropic/senior-model"},
    "unbound-one": {"model": ""},
    ` + orchestratorMechanicals + `
  }}
}`
	// paneModelNoOrchestrator binds senior-engineer and the mechanical tier
	// only: the orchestrator persona has no model.
	paneModelNoOrchestrator = `{
  "defaultModel": "` + paneModelStartup + `",
  "subagents": {"agentOverrides": {
    "senior-engineer": {"model": "anthropic/senior-model"},
    ` + orchestratorMechanicals + `
  }}
}`
)

var paneModelCommand = []string{"pi", "--model", "{model}", "/build {bead}"}

// paneModelWorld is the anchored world with {model} in [worker] command, a
// pinned wrapper, and settings written as the active harness binding.
func paneModelWorld(t *testing.T, settings string) *world {
	t.Helper()
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Command = paneModelCommand
		c.Worker.Wrapper = []string{"wrap"}
	}))
	if settings != "" {
		writePaneModelSettings(t, w.S, settings)
	}
	return w
}

func writePaneModelSettings(t *testing.T, s *Scheduler, content string) {
	t.Helper()
	path := s.harnessSettingsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write settings: %v", err)
	}
}

// tickOne offers one ready bead with labels and ticks once.
func (w *world) tickOne(labels ...string) TickReport {
	w.t.Helper()
	all := []any{}
	for _, l := range labels {
		all = append(all, l)
	}
	w.ready(drainBead(paneModelBead, "Do a thing", beads.WithLabels(all)))
	return w.tick()
}

func (w *world) lastSpawnArgv() []string {
	w.t.Helper()
	if len(w.Zellij.Spawns) == 0 {
		w.t.Fatal("no pane was spawned")
	}
	return w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
}

func (w *world) spawnedData() map[string]any {
	w.t.Helper()
	var data map[string]any
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunSpawned {
			data = ev.Data
		}
	}
	if data == nil {
		w.t.Fatalf("no %s event in the journal", events.RunSpawned)
	}
	return data
}

// TestPaneModelCommandWithoutPlaceholder: a command with no {model} keeps
// today's argv byte for byte, never reads labels, never refuses for a
// missing binding, and journals no persona keys.
func TestPaneModelCommandWithoutPlaceholder(t *testing.T) {
	for name, labels := range map[string][]string{
		"unlabelled": nil, "labelled": {"persona:senior-engineer"},
	} {
		t.Run(name, func(t *testing.T) {
			// No settings file at all: it must not be needed.
			w := paneModelWorld(t, "")
			w.S.Config.Worker.Command = []string{"pi", "/build {bead}"}
			w.tickOne(labels...)

			data := w.spawnedData()
			want := []string{
				"wrap", "--repo", w.S.Config.RepoRoot, "--state-dir", w.S.Config.StateDir,
				"worker", "--run", paneModelBead, "--spawn", data["spawn"].(string), "--linger",
				"--spawn-budget", "3600",
				"--", "pi", "/build " + paneModelBead,
			}
			if got := w.lastSpawnArgv(); !reflect.DeepEqual(got, want) {
				t.Errorf("argv = %q, want %q", got, want)
			}
			for _, k := range []string{"persona", "model", "persona_source", "fallback_reason", "effort"} {
				if _, has := data[k]; has {
					t.Errorf("run.spawned has %s = %v, want no new keys", k, data[k])
				}
			}
		})
	}
}

func TestPaneModelResearchUntouched(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = paneModelCommand
	s.Config.Worker.ResearchCommand = []string{"pi", "{bead}"}

	pm, err := s.buildPaneModel(events.WorkflowResearch, "r1")
	// A Research pane resolves no model, effort or persona; its route is
	// anthropic with fail-closed cross_family when no Antigravity signal is
	// supplied, and it is not a Build pane so it journals cross_family only.
	want := paneModel{paneRoute: paneRoute{Provider: events.ProviderAnthropic, CrossFamily: false}}
	if err != nil || pm != want {
		t.Errorf("buildPaneModel(research) = %+v, %v; want %+v, nil", pm, err, want)
	}

	plain, err := s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	withModel, err := s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "anthropic/x", "")
	if err != nil || !reflect.DeepEqual(plain, withModel) {
		t.Errorf("research argv changed by a model: %q vs %q (%v)", withModel, plain, err)
	}

	s.Config.Worker.ResearchCommand = []string{"pi", "--model={model}"}
	_, err = s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "anthropic/x", "")
	if err == nil || errors.Is(err, errs.ErrScheduler) {
		t.Errorf("{model} in research_command: err = %v, want the plain unknown-placeholder error", err)
	}
}

func TestPaneModelUsesPlaceholder(t *testing.T) {
	cases := []struct {
		command []string
		want    bool
	}{
		{[]string{"a", "{model}"}, true},
		{[]string{"a", "--model={model}"}, true},
		{[]string{"a", "{{model}}"}, false},
		{[]string{"a", "{bead}"}, false},
		{[]string{"a", "{unbalanced"}, false},
		{[]string{"a", "}"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := usesPlaceholder(tc.command, "model"); got != tc.want {
			t.Errorf("usesPlaceholder(%q) = %v, want %v", tc.command, got, tc.want)
		}
	}
}

func TestPaneModelEmptyModelGuard(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = paneModelCommand
	_, err := s.WorkerArgv("a1", "t", "/wt", "tok", false, "", "", "")
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("err = %v, want a KindConfig refusal for {model} with no pane model", err)
	}
}

func TestPaneModelJournalInto(t *testing.T) {
	data := map[string]any{}
	paneModel{}.journalInto(data)
	if len(data) != 0 {
		t.Errorf("zero paneModel journalled %v", data)
	}
	paneModel{Persona: "p", Model: "m"}.journalInto(data)
	if _, has := data["fallback_reason"]; has || data["persona_source"] != "orchestrator" {
		t.Errorf("journal = %v, want persona_source orchestrator and no fallback_reason", data)
	}
	if _, has := data["effort"]; has {
		t.Errorf("empty Effort journalled effort: %v", data)
	}
	data = map[string]any{}
	paneModel{Persona: "p", Model: "m", Effort: "high"}.journalInto(data)
	if data["effort"] != "high" {
		t.Errorf("effort journal = %v, want effort=high", data)
	}
}

// TestPaneModelRevive: a revive re-resolves the orchestrator persona's model
// from the current binding, and a command with {model} does not fail the
// tick.
func TestPaneModelRevive(t *testing.T) {
	w := paneModelWorld(t, paneModelSettings)
	w.tickOne("persona:senior-engineer")
	w.Beads.ReadyBeads = nil

	// The bead's record carries a label; the revive does not read it.
	w.Beads.Records[paneModelBead] = beads.Bead(paneModelBead, "Do a thing",
		beads.WithLabels([]any{"persona:senior-engineer"}))
	writePaneModelSettings(t, w.S, strings.ReplaceAll(paneModelSettings, orchestratorTestModel, "anthropic/orch-v2"))

	w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
	report, err := w.tickErr(nil, nil)
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := argvTail(w.lastSpawnArgv(), 3)[1]; got != "anthropic/orch-v2" {
		t.Errorf("revived model = %q, want the current binding", got)
	}
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunRevived {
			if _, has := ev.Data["persona"]; has {
				t.Errorf("run.revived payload gained persona: %v", ev.Data)
			}
		}
	}
}

// -- provider route and Antigravity cross_family quota ---------------------
//
// The seam chain these tests pin, piece by piece here and end to end in
// spawnpane_provider_test.go and revive_provider_test.go:
// buildPaneModel (provider, model, effort, CrossFamily) -> spawnPane/workerArgv
// -> run.spawned / run.revived (provider, cross_family).

const (
	paneProviderCodex      = "openai-codex"
	paneProviderCodexModel = "openai-codex/gpt-6.2-sol"
	// paneProviderSettings is a post-rollout binding: base anthropic routes,
	// plus an anthropic and an openai-codex provider table. The orchestrator
	// persona's codex entry is the only "xhigh" thinking level; the labelled
	// personas' entries differ from it, so a pane on them would show.
	paneProviderSettings = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "high"},
      "mid-engineer": {"model": "anthropic/mid-model", "thinking": "high"},
      "senior-engineer": {"model": "anthropic/senior-model", "thinking": "high"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "anthropic": {"build-orchestrator": {"model": "` + orchestratorTestModel + `"}},
      "openai-codex": {
        "build-orchestrator": {"model": "` + paneProviderCodexModel + `", "thinking": "xhigh"},
        "mid-engineer": {"model": "openai-codex/mid-codex", "thinking": "medium"},
        "senior-engineer": {"model": "openai-codex/senior-codex", "thinking": "low"}
      }
    }
  }
}`
	// paneProviderNoCodex is today's binding shape: anthropic account tables
	// only, no openai-codex table.
	paneProviderNoCodex = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "high"},
      "mid-engineer": {"model": "anthropic/mid-model", "thinking": "high"},
      "senior-engineer": {"model": "anthropic/senior-model", "thinking": "high"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "anthropic-account-2": {"senior-engineer": {"model": "anthropic/senior-model"}}
    }
  }
}`
)

// paneProviderOrders is a two-provider order set: anthropic at anthropicPct,
// codex at codexPct (halted when codexHalted), both discovered, Cap 2.
func paneProviderOrders(anthropicPct, codexPct float64, codexHalted bool) *ThrottleOrders {
	codexCap := 2
	if codexHalted {
		codexCap = 0
	}
	return &ThrottleOrders{Level: "none", Providers: []ProviderOrders{
		{Provider: events.ProviderAnthropic, Level: "none", Pct: anthropicPct, Discovered: true, Share: 1, Cap: 2},
		{Provider: paneProviderCodex, Level: "none", Pct: codexPct, Discovered: true, Halted: codexHalted, Share: 1, Cap: codexCap},
	}}
}

// paneProviderScheduler is a bare scheduler whose [worker] command uses
// {model} and {effort}, with settings as the active binding and orders as
// this tick's pane orders.
func paneProviderScheduler(t *testing.T, settings string, orders *ThrottleOrders) *Scheduler {
	t.Helper()
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = paneEffortCommand
	writePaneModelSettings(t, s, settings)
	s.paneOrders = orders
	return s
}

func TestPaneProviderCodexRouteWhenCodexHasHeadroom(t *testing.T) {
	orders := paneProviderOrders(70, 10, false)
	orders.AgyCrossFamily = true
	s := paneProviderScheduler(t, paneProviderSettings, orders)
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != paneProviderCodex || pm.Model != paneProviderCodexModel || pm.Effort != "xhigh" {
		t.Errorf("route = %s %s %s, want %s %s xhigh", pm.Provider, pm.Model, pm.Effort, paneProviderCodex, paneProviderCodexModel)
	}
	if !pm.CrossFamily || pm.Persona != orchestratorTestPersona {
		t.Errorf("pm = %+v, want CrossFamily and the orchestrator persona", pm)
	}
	data := map[string]any{}
	pm.journalRouteInto(data)
	if data[events.RunSpawnedProviderKey] != paneProviderCodex || data[events.RunSpawnedCrossFamilyKey] != true {
		t.Errorf("route journal = %v, want openai-codex / true", data)
	}
}

// TestPaneProviderNoCodexTableStaysAnthropic: without an openai-codex table,
// Build panes stay on anthropic, while cross_family still follows Antigravity
// Gemini quota rather than agentOverridesByProvider tables.
func TestPaneProviderNoCodexTableStaysAnthropic(t *testing.T) {
	orders := paneProviderOrders(90, 0, false)
	orders.AgyCrossFamily = true
	s := paneProviderScheduler(t, paneProviderNoCodex, orders)
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderAnthropic || pm.Model != orchestratorTestModel || pm.Effort != "high" {
		t.Errorf("route = %s %s %s, want anthropic anthropic/orch-model high", pm.Provider, pm.Model, pm.Effort)
	}
	data := map[string]any{}
	pm.journalRouteInto(data)
	if data[events.RunSpawnedCrossFamilyKey] != true {
		t.Errorf("cross_family = %v, want true from AgyCrossFamily regardless of codex table", data[events.RunSpawnedCrossFamilyKey])
	}
}

// TestPaneProviderEffortlessProviderIsNotChosen: a codex entry whose thinking
// level is unusable is not routable for an {effort} command, so the pane
// goes to anthropic instead of being refused.
func TestPaneProviderEffortlessProviderIsNotChosen(t *testing.T) {
	settings := strings.Replace(paneProviderSettings, `"thinking": "xhigh"`, `"thinking": "bogus"`, 1)
	s := paneProviderScheduler(t, settings, paneProviderOrders(70, 10, false))
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v, want the pane served on anthropic", err)
	}
	if pm.Provider != events.ProviderAnthropic || pm.Model != orchestratorTestModel || pm.Effort != "high" {
		t.Errorf("route = %s %s %s, want anthropic", pm.Provider, pm.Model, pm.Effort)
	}
}

// TestPaneProviderResearchPaneCountsTowardNoCap: a live Research run (which
// journals no provider) does not count as an anthropic pane, so with
// anthropic's Cap of 1 otherwise "full" the Build pane still goes to
// anthropic on its lower Pct.
func TestPaneProviderResearchPaneCountsTowardNoCap(t *testing.T) {
	orders := paneProviderOrders(10, 70, false)
	orders.Providers[0].Cap = 1
	s := paneProviderScheduler(t, paneProviderSettings, orders)
	mustRecord(t, s.Store, "r1", events.RunClaimed, map[string]any{"bead": "r1", events.RunClaimedWorkflowKey: events.WorkflowResearch}, events.ActorScheduler)
	mustRecord(t, s.Store, "r1", events.RunSpawned, map[string]any{"pane_id": "terminal_9", "tab_id": int64(9)}, events.ActorScheduler)
	board, err := s.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if holders := board.SlotHolders(); len(holders) != 1 || !holders[0].IsResearch() {
		t.Fatalf("slot holders = %+v, want the one live research run", holders)
	}
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderAnthropic {
		t.Errorf("provider = %s, want anthropic: a research pane counts toward no provider cap", pm.Provider)
	}
}

// TestPaneProviderResearchJournalsCrossFamilyOnly: a Research pane is
// anthropic with no model or effort, CrossFamily from Antigravity quota (or
// Scheduler.AgyCrossFamily when context == nil), and its route journal carries
// cross_family and never provider.
func TestPaneProviderResearchJournalsCrossFamilyOnly(t *testing.T) {
	agyOn := &ThrottleOrders{AgyCrossFamily: true}
	agyOffButCodexHealthy := paneProviderOrders(70, 10, false)
	for name, tc := range map[string]struct {
		orders     *ThrottleOrders
		hasContext bool
		directSeam func() bool
		want       bool
	}{
		"agy allows":                         {orders: agyOn, hasContext: true, want: true},
		"agy halted despite healthy codex":   {orders: agyOffButCodexHealthy, hasContext: true, want: false},
		"registered nil orders fails closed": {orders: nil, hasContext: true, directSeam: func() bool { return true }, want: false},
		"nil orders without seam":            {orders: nil, want: false},
		"direct mode seam":                   {orders: nil, directSeam: func() bool { return true }, want: true},
	} {
		s := paneProviderScheduler(t, paneProviderSettings, tc.orders)
		s.hasContext = tc.hasContext
		s.AgyCrossFamily = tc.directSeam
		pm, err := s.buildPaneModel(events.WorkflowResearch, "r1")
		if err != nil || pm.Provider != events.ProviderAnthropic || pm.Model != "" || pm.Effort != "" || pm.Persona != "" {
			t.Fatalf("%s: buildPaneModel(research) = %+v, %v; want anthropic, no model", name, pm, err)
		}
		if pm.CrossFamily != tc.want {
			t.Errorf("%s: CrossFamily = %v, want %v", name, pm.CrossFamily, tc.want)
		}
		data := map[string]any{}
		pm.journalInto(data)
		pm.journalRouteInto(data)
		want := map[string]any{events.RunSpawnedCrossFamilyKey: tc.want}
		if !reflect.DeepEqual(data, want) {
			t.Errorf("%s: research journal = %v, want %v (no provider key)", name, data, want)
		}
	}
}

// TestPaneProviderNilOrders: nil orders without direct seam stays anthropic,
// fails closed on CrossFamily, and makes zero runner calls.
func TestPaneProviderNilOrders(t *testing.T) {
	s := paneProviderScheduler(t, paneProviderSettings, nil)
	runner := &process.RecordingRunner{}
	s.Runner = runner
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderAnthropic || pm.CrossFamily || pm.Model != orchestratorTestModel {
		t.Errorf("pm = %+v, want anthropic, CrossFamily=false, today's model", pm)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("runner calls = %q, want none", runner.Calls)
	}
}
