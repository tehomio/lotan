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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/tiers"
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
// paneBinding every later resolution step reads.
//
// A Pi harness reads its activated settings (<RenderedRoot>/.pi/settings.json;
// the checkout's in committed mode), and an unreadable file is a KindConfig
// refusal — except in stealth mode, where an absent file falls back to the
// checkout's own settings, then to the ladder. Every other harness has no settings file: its binding is the tier
// ladder (tiers.LoadLayered over the asset roots), whose models are the
// harness's own ids. An unloadable ladder is a KindConfig refusal.
func (s *Scheduler) orchestratorBinding(usesModel bool) (paneBinding, error) {
	b := paneBinding{used: "{model}", path: s.harnessSettingsPath(), persona: s.Config.Worker.OrchestratorPersona}
	if !usesModel {
		b.used = "{effort}"
	}
	pi := s.piHarness()
	if pi {
		raw, err := os.ReadFile(b.path)
		if err == nil {
			b.raw = raw
			return b, nil
		}
		roots := s.assetRoots()
		if !roots.Stealth || !errors.Is(err, fs.ErrNotExist) {
			return paneBinding{}, b.orchestratorRefusal("the binding could not be read: %v", err)
		}
		// A user-scope install (mode auto, no .shachar/) keeps its activated
		// settings in the checkout.
		legacy := filepath.Join(roots.RepoRoot, ".pi", "settings.json")
		if raw, lerr := os.ReadFile(legacy); lerr == nil {
			b.raw, b.path = raw, legacy
			return b, nil
		}
	}
	roots := s.assetRoots()
	b.path = filepath.Join(roots.CoreRoot, filepath.FromSlash(tiers.DefaultPath))
	ladder, err := tiers.LoadLayered(roots.TierLoadOptions())
	if err != nil {
		return paneBinding{}, b.orchestratorRefusal("the tier ladder could not be loaded: %v", err)
	}
	b.ladder, b.bare = ladder, !pi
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
	var (
		model string
		ok    bool
		err   error
	)
	if b.ladder != nil {
		model, ok, err = b.model(b.ladder.DefaultProvider(), b.persona)
	} else {
		model, ok, err = adapters.PersonaModel(b.raw, b.persona)
	}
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
	sp := orchestratorSettingsProvider(provider)
	var err error
	if b.ladder != nil {
		err = adapters.OrchestratorFloorFor(b.ladder, sp, b.persona)
	} else {
		err = adapters.OrchestratorFloor(b.raw, sp, b.persona)
	}
	if err != nil {
		return b.orchestratorRefusal("%v", err)
	}
	return nil
}
