package adapters

import (
	"fmt"

	"github.com/tehomio/lotan/internal/tiers"
)

// orchestratorPersona is the persona adapter.toml validation holds to the
// orchestrator floor.
const orchestratorPersona = "build-orchestrator"

// mechanicalPersonas is the mechanical tier the orchestrator floor compares
// against: whatever model these personas are bound to is the tier an
// orchestrator must not share.
var mechanicalPersonas = [...]string{"workflow-mechanic", "release-mechanic"}

// OrchestratorFloor applies the orchestrator floor to persona for the pi
// provider provider over the activated harness settings content settingsJSON.
//
// The rule: persona's model must differ from the model of each mechanical
// persona (workflow-mechanic and release-mechanic). Every model is resolved
// for provider exactly as PersonaModelFor resolves it, from the persona's
// merged entry (subagents.agentOverrides.<persona> overlaid with
// subagents.agentOverridesByProvider.<provider>.<persona>), and the routes are
// compared by equality. The rule compares bindings only and names no model
// family or model, so it follows the tiers when they are rebound.
//
// It returns an error naming persona, the mechanical persona and the shared
// model when they are equal. When persona or a mechanical persona has no
// route-shaped model for provider, the floor cannot be shown to hold, so it
// returns an error naming that persona and the provider rather than passing.
// Malformed settings JSON returns the parse error. It returns nil only when
// every mechanical persona's model differs from persona's.
func OrchestratorFloor(settingsJSON []byte, provider, persona string) error {
	if _, err := decodeSettings(settingsJSON); err != nil {
		return err
	}
	return floor(persona, fmt.Sprintf("provider %q", provider), func(p string) (string, bool) {
		// The settings parsed above, so PersonaModelFor cannot fail here.
		m, ok, _ := PersonaModelFor(settingsJSON, provider, p)
		return m, ok
	})
}

// floor is the one comparison behind OrchestratorFloor and the adapter.toml
// check: model resolves a persona's bound route within scope (a provider or
// an adapter target), and persona must resolve, every mechanical persona must
// resolve, and none may share persona's route.
func floor(persona, scope string, model func(string) (string, bool)) error {
	own, ok := model(persona)
	if !ok {
		return fmt.Errorf("adapters: orchestrator floor: persona %q has no model for %s", persona, scope)
	}
	for _, mech := range mechanicalPersonas {
		m, ok := model(mech)
		if !ok {
			return fmt.Errorf("adapters: orchestrator floor: mechanical persona %q has no model for %s, so persona %q cannot be checked", mech, scope, persona)
		}
		if m == own {
			return fmt.Errorf("adapters: orchestrator floor: persona %q shares model %q with mechanical persona %q for %s", persona, own, mech, scope)
		}
	}
	return nil
}

// OrchestratorFloorFor is OrchestratorFloor over a tier ladder instead of
// activated Pi settings: persona's and each mechanical persona's binding for
// provider are compared as the ladder resolves them (tiers.Ladder.Persona), so
// a non-Pi harness, which has no settings file, is held to the same floor. A
// persona without a binding for provider cannot be shown to hold, and errors.
func OrchestratorFloorFor(l *tiers.Ladder, provider, persona string) error {
	return floor(persona, fmt.Sprintf("provider %q", provider), func(p string) (string, bool) {
		resolved, ok := l.Persona(p)
		if !ok {
			return "", false
		}
		b, ok := resolved.Bindings[provider]
		return b.Model, ok && b.Model != ""
	})
}

// OrchestratorFloorForAgy is OrchestratorFloorFor over an agy tier ladder's
// family ("gemini" or "claude"): persona's and each mechanical persona's
// agy-tiers.toml binding (tiers.Ladder.AgyBinding) must exist, and none may
// share persona's model on family.
func OrchestratorFloorForAgy(l *tiers.Ladder, family, persona string) error {
	return floor(persona, fmt.Sprintf("agy family %q", family), func(p string) (string, bool) {
		if l == nil {
			return "", false
		}
		b, ok := l.AgyBinding(p, family)
		return b.Model, ok && b.Model != ""
	})
}
