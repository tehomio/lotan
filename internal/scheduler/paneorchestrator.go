// The orchestrator persona a Build pane starts on: the persona
// [worker] orchestrator_persona names, read from the active harness binding
// once per spawn or revive, and the orchestrator floor
// (adapters.OrchestratorFloor) applied for the provider the pane is routed
// to. The bead's persona: label is never read here. A binding that cannot
// give the persona a model, or that fails the floor, refuses the spawn as a
// configuration error naming the key, the persona and the settings path;
// nothing falls back to another persona.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"os"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/errs"
)

const (
	// personaSourceOrchestrator is the run.spawned persona_source of every
	// Build pane that resolved a persona.
	personaSourceOrchestrator = "orchestrator"
	// orchestratorKey is the configuration key every refusal names.
	orchestratorKey = "[worker] orchestrator_persona"
)

// orchestratorBinding reads the active harness binding once for a Build
// pane whose command uses {model} (usesModel) or {effort} alone, as the
// paneBinding every later resolution step reads. An unreadable file is a
// KindConfig refusal.
func (s *Scheduler) orchestratorBinding(usesModel bool) (paneBinding, error) {
	b := paneBinding{used: "{model}", path: s.harnessSettingsPath(), persona: s.Config.Worker.OrchestratorPersona}
	if !usesModel {
		b.used = "{effort}"
	}
	raw, err := os.ReadFile(b.path)
	if err != nil {
		return paneBinding{}, b.orchestratorRefusal("the binding could not be read: %v", err)
	}
	b.raw = raw
	return b, nil
}

// orchestratorRefusal is the KindConfig refusal for the orchestrator persona:
// the placeholder the command uses, the key, the persona and the settings
// path, then the reason format describes.
func (b paneBinding) orchestratorRefusal(format string, args ...any) error {
	return errs.Configf("[worker] command uses %s, but %s %q cannot start a Build pane from the active harness binding %s: %s",
		b.used, orchestratorKey, b.persona, b.path, fmt.Sprintf(format, args...))
}

// orchestratorPersona resolves the orchestrator persona to its base model
// (adapters.PersonaModel); the provider-specific model and the effort are
// resolved once the provider is chosen. A persona with no model is a
// KindConfig refusal.
func (b paneBinding) orchestratorPersona() (paneModel, error) {
	model, ok, err := adapters.PersonaModel(b.raw, b.persona)
	if err != nil {
		return b.malformed(err)
	}
	if !ok {
		return paneModel{}, b.orchestratorRefusal("the persona has no model")
	}
	return paneModel{Persona: b.persona, Model: model}, nil
}

// orchestratorFloor applies adapters.OrchestratorFloor to the orchestrator
// persona for orchestratorSettingsProvider(provider); any error it returns is
// a KindConfig refusal carrying that error.
func (b paneBinding) orchestratorFloor(provider string) error {
	if err := adapters.OrchestratorFloor(b.raw, orchestratorSettingsProvider(provider), b.persona); err != nil {
		return b.orchestratorRefusal("%v", err)
	}
	return nil
}
