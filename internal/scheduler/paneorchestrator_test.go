// The Build pane's orchestrator resolution (paneorchestrator.go): every Build
// pane whose [worker] command uses {model} or {effort} starts on the persona
// [worker] orchestrator_persona names, whatever the bead's persona: label
// says; a binding that cannot give it a model or an effort, or that puts it
// on a mechanical persona's model (adapters.OrchestratorFloor), refuses the
// spawn as a configuration error and hands the claim back.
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
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
)

const (
	// orchestratorTestPersona is config.DefaultWorker's orchestrator_persona.
	orchestratorTestPersona = "build-orchestrator"
	orchestratorTestModel   = "anthropic/orch-model"
	orchestratorMechModel   = "anthropic/mech-model"
	// orchestratorMechanicals binds the mechanical tier the orchestrator
	// floor compares against, as JSON object members for agentOverrides.
	orchestratorMechanicals = `"workflow-mechanic": {"model": "` + orchestratorMechModel + `", "thinking": "low"},
    "release-mechanic": {"model": "` + orchestratorMechModel + `", "thinking": "low"}`
	// orchestratorFloorBroken binds the orchestrator to the mechanical tier's
	// model: every spawn must be refused by the floor.
	orchestratorFloorBroken = `{
  "subagents": {"agentOverrides": {
    "build-orchestrator": {"model": "` + orchestratorMechModel + `", "thinking": "medium"},
    "senior-engineer": {"model": "anthropic/senior-model", "thinking": "high"},
    ` + orchestratorMechanicals + `
  }}
}`
)

// orchestratorLabelCases are bead label sets the pane persona must ignore:
// a resolvable label, none, two, a malformed one, an unknown persona and an
// unbound one.
var orchestratorLabelCases = map[string][]string{
	"labelled junior": {"persona:junior-engineer"},
	"labelled senior": {"persona:senior-engineer"},
	"unlabelled":      nil,
	"two labels":      {"persona:senior-engineer", "persona:mid-engineer"},
	"bad stem":        {"persona:Bad_Stem"},
	"unknown persona": {"persona:ghost"},
	"unbound persona": {"persona:unbound-one"},
}

// assertOrchestratorRefused checks a tick that refused the spawn as a
// configuration error: absorbed, no pane, the claim handed back, no
// run.spawned, and report errors naming every want.
func assertOrchestratorRefused(t *testing.T, w *world, report TickReport, err error, want ...string) {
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
	for _, s := range want {
		if !strings.Contains(joined, s) {
			t.Errorf("report errors %q do not name %q", joined, s)
		}
	}
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunSpawned {
			t.Errorf("journal has %s on a refused spawn: %v", events.RunSpawned, ev.Data)
		}
	}
}

// TestOrchestratorModelWhateverTheLabel: {model} is the orchestrator
// persona's model and run.spawned records it with persona_source
// orchestrator and no fallback_reason, for every label shape.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build pane model comes from the orchestrator persona
func TestOrchestratorModelWhateverTheLabel(t *testing.T) {
	for name, labels := range orchestratorLabelCases {
		t.Run(name, func(t *testing.T) {
			w := paneModelWorld(t, paneModelSettings)
			w.tickOne(labels...)

			want := []string{"pi", "--model", orchestratorTestModel, "/build " + paneModelBead}
			if got := argvTail(w.lastSpawnArgv(), 4); !reflect.DeepEqual(got, want) {
				t.Errorf("agent argv = %q, want %q", got, want)
			}
			data := w.spawnedData()
			assertSpawnedKeys(t, data, map[string]any{
				"persona": orchestratorTestPersona, "model": orchestratorTestModel, "persona_source": "orchestrator",
			})
			for _, k := range []string{"fallback_reason", "effort"} {
				if _, has := data[k]; has {
					t.Errorf("run.spawned has %s = %v", k, data[k])
				}
			}
		})
	}
}

// TestOrchestratorEffortWhateverTheLabel: {effort} is the orchestrator
// persona's thinking level; a labelled persona with a model but no thinking
// does not refuse the spawn.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build pane effort comes from the same persona's binding
func TestOrchestratorEffortWhateverTheLabel(t *testing.T) {
	for name, labels := range map[string][]string{
		"labelled senior":              {"persona:senior-engineer"},
		"labelled persona no thinking": {"persona:nothink-one"},
		"unlabelled":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
			w.tickOne(labels...)

			want := []string{"pi", "--model", orchestratorTestModel, "--thinking", "medium", "/build " + paneModelBead}
			if got := argvTail(w.lastSpawnArgv(), 6); !reflect.DeepEqual(got, want) {
				t.Errorf("agent argv = %q, want %q", got, want)
			}
			assertSpawnedKeys(t, w.spawnedData(), map[string]any{
				"persona": orchestratorTestPersona, "model": orchestratorTestModel,
				"persona_source": "orchestrator", "effort": "medium",
			})
		})
	}
}

// TestOrchestratorConfiguredPersona: the pane persona is whatever [worker]
// orchestrator_persona names, not a built-in name.
func TestOrchestratorConfiguredPersona(t *testing.T) {
	w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
	w.S.Config.Worker.OrchestratorPersona = "senior-engineer"
	w.tickOne("persona:junior-engineer")

	want := []string{"pi", "--model", "anthropic/senior-model", "--thinking", "high", "/build " + paneModelBead}
	if got := argvTail(w.lastSpawnArgv(), 6); !reflect.DeepEqual(got, want) {
		t.Errorf("agent argv = %q, want %q", got, want)
	}
	assertSpawnedKeys(t, w.spawnedData(), map[string]any{"persona": "senior-engineer", "persona_source": "orchestrator"})
}

// TestOrchestratorRefusesWithoutModel: a binding that gives the orchestrator
// persona no model refuses the spawn naming the key, the persona and the
// settings path, even when the bead's label names a bound persona; no other
// persona is substituted.
func TestOrchestratorRefusesWithoutModel(t *testing.T) {
	for name, settings := range map[string]string{
		"orchestrator unbound": paneModelNoOrchestrator,
		"missing settings":     "",
		"malformed settings":   "{not json",
	} {
		t.Run(name, func(t *testing.T) {
			w := paneModelWorld(t, settings)
			w.ready(drainBead(paneModelBead, "Do a thing",
				beads.WithLabels([]any{"persona:senior-engineer"})))
			report, err := w.tickErr(nil, nil)
			assertOrchestratorRefused(t, w, report, err,
				"[worker] orchestrator_persona", orchestratorTestPersona, w.S.harnessSettingsPath())
			joined := strings.Join(report.Errors, "\n")
			for _, never := range []string{"mid-engineer", paneModelStartup, "anthropic/senior-model"} {
				if strings.Contains(joined, never) {
					t.Errorf("report errors %q mention %q", joined, never)
				}
			}
		})
	}
}

// TestOrchestratorRefusesWithoutEffort: with {effort}, an orchestrator
// persona with a model and no thinking refuses the spawn naming the key, the
// persona and the settings path; no default effort applies.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#A persona without an effort refuses an effort-using spawn
func TestOrchestratorRefusesWithoutEffort(t *testing.T) {
	settings := strings.Replace(paneEffortSettings,
		`"build-orchestrator": {"model": "`+orchestratorTestModel+`", "thinking": "medium"}`,
		`"build-orchestrator": {"model": "`+orchestratorTestModel+`"}`, 1)
	if settings == paneEffortSettings {
		t.Fatal("fixture: the orchestrator's thinking was not removed")
	}
	w := paneEffortWorld(t, settings, paneEffortCommand)
	w.ready(drainBead(paneModelBead, "Do a thing",
		beads.WithLabels([]any{"persona:senior-engineer"})))
	report, err := w.tickErr(nil, nil)
	assertOrchestratorRefused(t, w, report, err,
		"[worker] orchestrator_persona", orchestratorTestPersona, w.S.harnessSettingsPath())
	assertEffortRefused(t, w, report, err, orchestratorTestPersona)
}

// TestOrchestratorFloorRefusesSpawn: an orchestrator bound to a mechanical
// persona's model refuses the spawn through adapters.OrchestratorFloor,
// naming both personas and the shared model, for a {model} command and an
// {effort}-only one alike.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Orchestrator floor refuses a Build pane spawn
func TestOrchestratorFloorRefusesSpawn(t *testing.T) {
	for name, command := range map[string][]string{
		"model command":       paneEffortCommand,
		"effort-only command": paneEffortOnlyCommand,
	} {
		t.Run(name, func(t *testing.T) {
			w := paneEffortWorld(t, orchestratorFloorBroken, command)
			w.ready(drainBead(paneModelBead, "Do a thing",
				beads.WithLabels([]any{"persona:senior-engineer"})))
			report, err := w.tickErr(nil, nil)
			assertOrchestratorRefused(t, w, report, err,
				orchestratorTestPersona, "workflow-mechanic", orchestratorMechModel, w.S.harnessSettingsPath())
		})
	}
}

// TestOrchestratorFloorOnChosenProvider: the floor is applied for the
// provider the pane is routed to. An orchestrator whose openai-codex entry
// shares the mechanical tier's codex model is refused when codex is chosen,
// as KindConfig, and served when anthropic is.
func TestOrchestratorFloorOnChosenProvider(t *testing.T) {
	settings := `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "medium"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "openai-codex": {
        "build-orchestrator": {"model": "openai-codex/mini", "thinking": "medium"},
        "workflow-mechanic": {"model": "openai-codex/mini"},
        "release-mechanic": {"model": "openai-codex/mini"}
      }
    }
  }
}`
	codex := paneProviderScheduler(t, settings, paneProviderOrders(70, 10, false))
	_, err := codex.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("codex chosen: err = %v, want errs.ErrConfig from the floor", err)
	}
	for _, want := range []string{orchestratorTestPersona, "workflow-mechanic", "openai-codex/mini"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("floor refusal %q does not name %q", err, want)
		}
	}

	anthropic := paneProviderScheduler(t, settings, paneProviderOrders(10, 70, false))
	pm, err := anthropic.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil || pm.Provider != events.ProviderAnthropic || pm.Model != orchestratorTestModel {
		t.Errorf("anthropic chosen: pm = %+v, %v; want the orchestrator's anthropic model", pm, err)
	}
}

// TestOrchestratorRefusalKind: every refusal is KindConfig.
func TestOrchestratorRefusalKind(t *testing.T) {
	for name, tc := range map[string]struct {
		settings string
		command  []string
	}{
		"unbound":     {paneModelNoOrchestrator, paneModelCommand},
		"missing":     {"", paneModelCommand},
		"malformed":   {"{not json", paneModelCommand},
		"no thinking": {paneModelSettings, paneEffortCommand},
		"floor":       {orchestratorFloorBroken, paneModelCommand},
	} {
		s, _, _ := newTestScheduler(t)
		s.Config.Worker.Command = tc.command
		if tc.settings != "" {
			writePaneModelSettings(t, s, tc.settings)
		}
		_, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
		if !errors.Is(err, errs.ErrConfig) {
			t.Errorf("%s: err = %v, want errs.ErrConfig", name, err)
		}
	}
}

// TestOrchestratorReviveIgnoresLabels: a revive re-resolves the pane from
// [worker] orchestrator_persona and the binding at revive time without
// reading the bead: a changed label changes nothing, a changed binding is
// picked up, and a bead that cannot be shown does not stop the revive.
func TestOrchestratorReviveIgnoresLabels(t *testing.T) {
	for name, unreadable := range map[string]bool{"label changed": false, "bead unreadable": true} {
		t.Run(name, func(t *testing.T) {
			w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
			w.tickOne("persona:junior-engineer")
			w.Beads.ReadyBeads = nil

			w.Beads.Records[paneModelBead] = beads.Bead(paneModelBead, "Do a thing",
				beads.WithLabels([]any{"persona:mid-engineer"}))
			if unreadable {
				w.Beads.ShowErrors = map[string]error{paneModelBead: errs.Beadsf("tracker down")}
			}
			writePaneModelSettings(t, w.S, strings.Replace(paneEffortSettings,
				`"build-orchestrator": {"model": "`+orchestratorTestModel+`", "thinking": "medium"}`,
				`"build-orchestrator": {"model": "anthropic/orch-v2", "thinking": "high"}`, 1))

			w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
			report, err := w.tickErr(nil, nil)
			if err != nil {
				t.Fatalf("tick: %v", err)
			}
			if !hasAction(report, "revived") {
				t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
			}
			want := []string{"pi", "--model", "anthropic/orch-v2", "--thinking", "high", "/build " + paneModelBead}
			if got := argvTail(w.lastSpawnArgv(), 6); !reflect.DeepEqual(got, want) {
				t.Errorf("revived agent argv = %q, want %q", got, want)
			}
			for _, ev := range w.journal(paneModelBead) {
				if ev.Event != events.RunRevived {
					continue
				}
				for _, k := range []string{"persona", "model", "persona_source", "effort", "fallback_reason"} {
					if _, has := ev.Data[k]; has {
						t.Errorf("run.revived payload gained %s: %v", k, ev.Data)
					}
				}
			}
		})
	}
}

// TestOrchestratorReviveRefusedByFloor: a revive applies the floor too: a
// binding rebound onto the mechanical tier refuses the revive.
func TestOrchestratorReviveRefusedByFloor(t *testing.T) {
	w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
	w.tickOne()
	w.Beads.ReadyBeads = nil
	spawns := len(w.Zellij.Spawns)
	writePaneModelSettings(t, w.S, orchestratorFloorBroken)

	w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
	report, err := w.tickErr(nil, nil)
	if err != nil {
		t.Fatalf("tick: %v (a config refusal is absorbed)", err)
	}
	if hasAction(report, "revived") || len(w.Zellij.Spawns) != spawns {
		t.Errorf("revive went ahead: actions=%v spawns=%d", report.Actions, len(w.Zellij.Spawns))
	}
	joined := strings.Join(report.Errors, "\n")
	if !strings.Contains(joined, "workflow-mechanic") {
		t.Errorf("report errors %q do not name the floor violation", joined)
	}
}

// orchestratorAnthropicOverride binds the orchestrator to the mechanical
// tier's model in the base table but to a frontier model, at a different
// thinking level, in the anthropic provider table. The floor checks the
// anthropic-merged entries and passes; the pane must start on exactly the
// entry the floor approved, never the base one.
const orchestratorAnthropicOverride = `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorMechModel + `", "thinking": "low"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "anthropic": {
        "build-orchestrator": {"model": "anthropic/frontier-model", "thinking": "high"}
      }
    }
  }
}`

// TestOrchestratorSpawnsTheFloorCheckedBinding: on anthropic the spawned
// {model} and {effort} are the anthropic-merged entry the floor checked, not
// the base entry, for a {model}, a {model}+{effort} and an {effort}-only
// command.
func TestOrchestratorSpawnsTheFloorCheckedBinding(t *testing.T) {
	for name, tc := range map[string]struct {
		command []string
		want    []string
		keys    map[string]any
	}{
		"model": {
			paneModelCommand,
			[]string{"pi", "--model", "anthropic/frontier-model", "/build " + paneModelBead},
			map[string]any{"model": "anthropic/frontier-model", "provider": events.ProviderAnthropic},
		},
		"model and effort": {
			paneEffortCommand,
			[]string{"pi", "--model", "anthropic/frontier-model", "--thinking", "high", "/build " + paneModelBead},
			map[string]any{"model": "anthropic/frontier-model", "effort": "high", "provider": events.ProviderAnthropic},
		},
		"effort only": {
			paneEffortOnlyCommand,
			[]string{"pi", "--thinking", "high", "/build " + paneModelBead},
			map[string]any{"model": "anthropic/frontier-model", "effort": "high", "provider": events.ProviderAnthropic},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := paneEffortWorld(t, orchestratorAnthropicOverride, tc.command)
			w.tickOne()

			if got := argvTail(w.lastSpawnArgv(), len(tc.want)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("agent argv = %q, want %q", got, tc.want)
			}
			assertSpawnedKeys(t, w.spawnedData(), tc.keys)
		})
	}
}

// TestOrchestratorThrottledAnthropicUsesMergedEntry: with the provider
// throttle on and anthropic chosen, the pane model is the anthropic-merged
// entry the floor checked.
func TestOrchestratorThrottledAnthropicUsesMergedEntry(t *testing.T) {
	s := paneProviderScheduler(t, orchestratorAnthropicOverride, paneProviderOrders(10, 70, false))
	s.Config.Worker.Command = paneEffortCommand
	pm, err := s.buildPaneModel(events.WorkflowBuild, paneModelBead)
	if err != nil {
		t.Fatalf("buildPaneModel: %v", err)
	}
	if pm.Provider != events.ProviderAnthropic || pm.Model != "anthropic/frontier-model" || pm.Effort != "high" {
		t.Errorf("pm = %+v, want anthropic/frontier-model at high on anthropic", pm)
	}
}

// TestOrchestratorAnthropicOverrideOntoMechanicalRefused: the converse: a
// valid base entry whose anthropic override puts the orchestrator on the
// mechanical tier's model is refused by the floor, not launched on the base
// model.
func TestOrchestratorAnthropicOverrideOntoMechanicalRefused(t *testing.T) {
	settings := `{
  "subagents": {
    "agentOverrides": {
      "build-orchestrator": {"model": "` + orchestratorTestModel + `", "thinking": "medium"},
      ` + orchestratorMechanicals + `
    },
    "agentOverridesByProvider": {
      "anthropic": {"build-orchestrator": {"model": "` + orchestratorMechModel + `"}}
    }
  }
}`
	w := paneModelWorld(t, settings)
	w.ready(drainBead(paneModelBead, "Do a thing"))
	report, err := w.tickErr(nil, nil)
	assertOrchestratorRefused(t, w, report, err, orchestratorKey, "workflow-mechanic", orchestratorMechModel)
}

// TestOrchestratorReviveSpawnsTheFloorCheckedBinding: a revive starts the
// pane on the anthropic-merged entry the floor checked, not the base entry.
func TestOrchestratorReviveSpawnsTheFloorCheckedBinding(t *testing.T) {
	w := paneEffortWorld(t, paneEffortSettings, paneEffortCommand)
	w.tickOne()
	w.Beads.ReadyBeads = nil
	writePaneModelSettings(t, w.S, orchestratorAnthropicOverride)

	w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
	report, err := w.tickErr(nil, nil)
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	want := []string{"pi", "--model", "anthropic/frontier-model", "--thinking", "high", "/build " + paneModelBead}
	if got := argvTail(w.lastSpawnArgv(), 6); !reflect.DeepEqual(got, want) {
		t.Errorf("revived agent argv = %q, want %q", got, want)
	}
}
