// The Build pane's reasoning effort (panemodel.go): the orchestrator
// persona's thinking level substituted for {effort} in [worker] command, the
// run.spawned effort key, the Research exclusion, and a revive. The refusal
// when the orchestrator persona has none is in paneorchestrator_test.go.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
)

var (
	paneEffortCommand     = []string{"pi", "--model", "{model}", "--thinking", "{effort}", "/build {bead}"}
	paneEffortOnlyCommand = []string{"pi", "--thinking", "{effort}", "/build {bead}"}
)

const (
	// paneEffortSettings binds a model and a thinking level to the
	// orchestrator persona (build-orchestrator, medium), the mechanical tier,
	// mid-engineer, senior-engineer and junior-engineer; "nothink-one" has a
	// model and no thinking. The session-wide defaultModel and
	// defaultThinkingLevel must never be used.
	paneEffortSettings = `{
  "defaultModel": "` + paneModelStartup + `",
  "defaultThinkingLevel": "xhigh",
  "subagents": {"agentOverrides": {
    "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "medium"},
    "mid-engineer": {"model": "anthropic/mid-model", "thinking": "medium"},
    "senior-engineer": {"model": "anthropic/senior-model", "thinking": "high"},
    "junior-engineer": {"model": "anthropic/junior-model", "thinking": "low"},
    "nothink-one": {"model": "anthropic/nothink-model"},
    ` + orchestratorMechanicals + `
  }}
}`
)

// paneEffortWorld is paneModelWorld with command as [worker] command.
func paneEffortWorld(t *testing.T, settings string, command []string) *world {
	t.Helper()
	w := paneModelWorld(t, settings)
	w.S.Config.Worker.Command = command
	return w
}

// assertSpawnedKeys checks each want key on the bead's run.spawned payload.
func assertSpawnedKeys(t *testing.T, data map[string]any, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if data[k] != v {
			t.Errorf("run.spawned[%s] = %v, want %v", k, data[k], v)
		}
	}
}

// assertEffortRefused checks a tick that refused the spawn because persona
// has no thinking: the tick absorbed a config error naming persona and the
// binding path, no pane was made, the claim went back, and the journal holds
// no run.spawned and no effort key.
func assertEffortRefused(t *testing.T, w *world, report TickReport, err error, persona string) {
	t.Helper()
	if err != nil {
		t.Fatalf("tick error = %v, want nil (a config refusal is absorbed)", err)
	}
	if len(w.Zellij.Spawns) != 0 {
		t.Errorf("Spawns = %v, want no pane", w.Zellij.Spawns)
	}
	if !slices.Equal(w.Beads.Released, []string{paneModelBead}) {
		t.Errorf("Released = %v, want the claim handed back", w.Beads.Released)
	}
	assertRunReleased(t, w.S, paneModelBead, "pane spawn failed: ")
	joined := strings.Join(report.Errors, "\n")
	for _, want := range []string{persona, w.S.harnessSettingsPath()} {
		if !strings.Contains(joined, want) {
			t.Errorf("report errors %q do not name %q", joined, want)
		}
	}
	if strings.Contains(joined, "xhigh") {
		t.Errorf("report errors %q mention the session default thinking level", joined)
	}
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunSpawned {
			t.Errorf("journal has %s on a refused spawn: %v", events.RunSpawned, ev.Data)
		}
		if _, has := ev.Data["effort"]; has {
			t.Errorf("journal event %s carries effort: %v", ev.Event, ev.Data)
		}
	}
}

// TestPaneEffortWithoutModelPlaceholder: {effort} alone still selects the
// orchestrator persona, as the {model} rule does, and journals it in full.
func TestPaneEffortWithoutModelPlaceholder(t *testing.T) {
	w := paneEffortWorld(t, paneEffortSettings, paneEffortOnlyCommand)
	w.tickOne("persona:senior-engineer")

	want := []string{"pi", "--thinking", "medium", "/build " + paneModelBead}
	if got := argvTail(w.lastSpawnArgv(), 4); !reflect.DeepEqual(got, want) {
		t.Errorf("agent argv = %q, want %q", got, want)
	}
	assertSpawnedKeys(t, w.spawnedData(), map[string]any{
		"persona": orchestratorTestPersona, "model": orchestratorTestModel,
		"persona_source": "orchestrator", "effort": "medium",
	})
}

// TestPaneEffortCommandWithoutPlaceholder: without {effort} the thinking
// level is never consulted — an orchestrator persona without one still
// spawns — and run.spawned has no effort key.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Effort is optional and follows revive
func TestPaneEffortCommandWithoutPlaceholder(t *testing.T) {
	t.Run("model only", func(t *testing.T) {
		w := paneEffortWorld(t, paneModelSettings, paneModelCommand)
		w.tickOne("persona:senior-engineer")

		want := []string{"pi", "--model", orchestratorTestModel, "/build " + paneModelBead}
		if got := argvTail(w.lastSpawnArgv(), 4); !reflect.DeepEqual(got, want) {
			t.Errorf("agent argv = %q, want %q", got, want)
		}
		data := w.spawnedData()
		assertSpawnedKeys(t, data, map[string]any{"persona": orchestratorTestPersona, "persona_source": "orchestrator"})
		if _, has := data["effort"]; has {
			t.Errorf("run.spawned has effort = %v without {effort}", data["effort"])
		}
	})
	t.Run("neither placeholder", func(t *testing.T) {
		w := paneEffortWorld(t, paneEffortSettings, []string{"pi", "/build {bead}"})
		w.tickOne("persona:nothink-one")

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

func TestPaneEffortResearchCommand(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = paneEffortCommand
	s.Config.Worker.ResearchCommand = []string{"pi", "{bead}"}

	pm, err := s.buildPaneModel(events.WorkflowResearch, "r1")
	// A research_command using neither {model} nor {effort} resolves no
	// model, effort or persona; its route is anthropic, and cross_family
	// fails closed with no throttle orders.
	want := paneModel{Harness: config.WorkerHarnessPi, paneRoute: paneRoute{Provider: events.ProviderAnthropic, CrossFamily: false}}
	if err != nil || pm != want {
		t.Errorf("buildPaneModel(research) = %+v, %v; want %+v, nil", pm, err, want)
	}

	plain, err := s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "", "")
	if err != nil {
		t.Fatalf("WorkerArgv: %v", err)
	}
	withEffort, err := s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "", "high")
	if err != nil || !reflect.DeepEqual(plain, withEffort) {
		t.Errorf("research argv changed by an effort: %q vs %q (%v)", withEffort, plain, err)
	}

	s.Config.Worker.ResearchCommand = []string{"pi", "--thinking={effort}"}
	argv, err := s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "", "high")
	if err != nil || argv[len(argv)-1] != "--thinking=high" {
		t.Errorf("{effort} in research_command: argv = %q, %v; want the effort substituted", argv, err)
	}
	_, err = s.WorkerArgv("r1", "t", "/wt", "tok", false, events.WorkflowResearch, "", "")
	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "research_command") {
		t.Errorf("{effort} with no effort: err = %v, want a KindConfig refusal naming research_command", err)
	}
}

func TestPaneEffortEmptyEffortGuard(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = paneEffortOnlyCommand
	_, err := s.WorkerArgv("a1", "t", "/wt", "tok", false, "", "anthropic/x", "")
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("err = %v, want a KindConfig refusal for {effort} with no pane effort", err)
	}
}

// TestPaneEffortRevive: a revive re-resolves the effort from the
// orchestrator persona's current binding whatever the bead's current label
// says, and run.revived gains no keys.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Effort is optional and follows revive
func TestPaneEffortRevive(t *testing.T) {
	cases := []struct {
		name, reviveLabel, settings string
		want                        []string
	}{
		{
			"label changed", "persona:mid-engineer", paneEffortSettings,
			[]string{"pi", "--model", orchestratorTestModel, "--thinking", "medium", "/build " + paneModelBead},
		},
		{
			"binding changed", "persona:junior-engineer",
			strings.Replace(paneEffortSettings, `"thinking": "medium"`, `"thinking": "high"`, 1),
			[]string{"pi", "--model", orchestratorTestModel, "--thinking", "high", "/build " + paneModelBead},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
			w.tickOne("persona:junior-engineer")
			if got := argvTail(w.lastSpawnArgv(), 3)[1]; got != "medium" {
				t.Fatalf("first spawn effort = %q, want medium", got)
			}
			w.Beads.ReadyBeads = nil

			w.Beads.Records[paneModelBead] = beads.Bead(paneModelBead, "Do a thing",
				beads.WithLabels([]any{tc.reviveLabel}))
			writePaneModelSettings(t, w.S, tc.settings)

			w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
			report, err := w.tickErr(nil, nil)
			if err != nil {
				t.Fatalf("tick: %v", err)
			}
			if !hasAction(report, "revived") {
				t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
			}
			if got := argvTail(w.lastSpawnArgv(), 6); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("revived agent argv = %q, want %q", got, tc.want)
			}
			revived := false
			for _, ev := range w.journal(paneModelBead) {
				if ev.Event != events.RunRevived {
					continue
				}
				revived = true
				for _, k := range []string{"effort", "persona"} {
					if _, has := ev.Data[k]; has {
						t.Errorf("run.revived payload gained %s: %v", k, ev.Data)
					}
				}
			}
			if !revived {
				t.Errorf("no %s event in the journal", events.RunRevived)
			}
		})
	}
}
