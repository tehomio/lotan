// The persona a pane starts on: for a Build pane the persona
// [worker] orchestrator_persona names, for a scheduler-dispatched Research
// pane the one [worker] research_persona names (paneRole), read from the
// active harness binding once per spawn or revive. A Build pane also gets the
// orchestrator floor (adapters.OrchestratorFloor) applied for the provider it
// is routed to; a Research pane never does. The bead's persona: label is
// never read here. A binding that cannot give the persona a model, or that
// fails the floor, refuses the spawn as a configuration error naming the
// command key, the persona key, the persona and the settings path; nothing
// falls back to another persona.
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
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	// personaSourceOrchestrator is the run.spawned persona_source of every
	// Build pane that resolved a persona.
	personaSourceOrchestrator = "orchestrator"
	// personaSourceResearch is the run.spawned persona_source of every
	// Research pane that resolved a persona.
	personaSourceResearch = "research"
	// orchestratorKey is the configuration key every Build refusal names.
	orchestratorKey = "[worker] orchestrator_persona"
	// researchPersonaKey is the configuration key every Research refusal names.
	researchPersonaKey = "[worker] research_persona"
)

// paneRole is what differs between a Build pane and a scheduler-dispatched
// Research pane when resolving its persona: the command template, the
// persona and the keys and pane kind a refusal names, the run.spawned
// persona_source, and whether the orchestrator floor applies (Build only).
type paneRole struct {
	command    []string
	persona    string
	personaKey string
	commandKey string
	pane       string
	source     string
	floor      bool
}

// paneRoleFor is the role of a pane running workflow.
func (s *Scheduler) paneRoleFor(workflow string) paneRole {
	if workflow == events.WorkflowResearch {
		return paneRole{
			command: s.Config.Worker.ResearchCommand, persona: s.Config.Worker.ResearchPersona,
			personaKey: researchPersonaKey, commandKey: "[worker] research_command", pane: "Research",
			source: personaSourceResearch,
		}
	}
	if workflow == events.WorkflowAcceptance {
		cmd := s.Config.Worker.AcceptanceCommand
		cmdKey := "[worker] acceptance_command"
		if len(cmd) == 0 {
			cmd = s.Config.Worker.Command
			cmdKey = "[worker] command"
		}
		return paneRole{
			command: cmd, persona: s.Config.Worker.OrchestratorPersona,
			personaKey: orchestratorKey, commandKey: cmdKey, pane: "Acceptance",
			source: personaSourceOrchestrator,
		}
	}
	return paneRole{
		command: s.Config.Worker.Command, persona: s.Config.Worker.OrchestratorPersona,
		personaKey: orchestratorKey, commandKey: "[worker] command", pane: "Build",
		source: personaSourceOrchestrator, floor: true,
	}
}

// orchestratorBinding reads the active harness binding once for a pane of
// role whose command uses {model} (usesModel) or {effort} alone, as the
// paneBinding every later resolution step reads.
//
// A Pi harness reads its activated settings (<RenderedRoot>/.pi/settings.json;
// the checkout's in committed mode), and an unreadable file is a KindConfig
// refusal — except in stealth mode, where an absent file falls back to the
// checkout's own settings, then to the ladder. Every other harness has no settings file: its binding is the tier
// ladder (tiers.LoadLayered over the asset roots), whose models are the
// harness's own ids. An unloadable ladder is a KindConfig refusal.
func (s *Scheduler) orchestratorBinding(role paneRole, usesModel bool) (paneBinding, error) {
	b := paneBinding{used: "{model}", path: s.harnessSettingsPath(), persona: role.persona, role: role}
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
		// settings in the checkout. Explicit stealth never reads the checkout's.
		if !roots.SkipRepoLayer {
			legacy := filepath.Join(roots.RepoRoot, ".pi", "settings.json")
			if raw, lerr := os.ReadFile(legacy); lerr == nil {
				b.raw, b.path = raw, legacy
				return b, nil
			}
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

// orchestratorRefusal is the KindConfig refusal for the pane persona: the
// command key and the placeholder it uses, the persona key, the persona, the
// pane kind and the settings path, then the reason format describes.
func (b paneBinding) orchestratorRefusal(format string, args ...any) error {
	return errs.Configf("%s uses %s, but %s %q cannot start a %s pane from the active harness binding %s: %s",
		b.role.commandKey, b.used, b.role.personaKey, b.persona, b.role.pane, b.path, fmt.Sprintf(format, args...))
}

// orchestratorPersona resolves the pane persona to its base model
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
	return paneModel{Persona: b.persona, Model: model, source: b.role.source}, nil
}

// orchestratorFloor applies adapters.OrchestratorFloor to the orchestrator
// persona for provider; any error it returns is a KindConfig refusal
// carrying that error. A role without the floor (Research) passes.
func (b paneBinding) orchestratorFloor(provider string) error {
	if !b.role.floor {
		return nil
	}
	var err error
	if b.ladder != nil {
		err = adapters.OrchestratorFloorFor(b.ladder, provider, b.persona)
	} else {
		err = adapters.OrchestratorFloor(b.raw, provider, b.persona)
	}
	if err != nil {
		return b.orchestratorRefusal("%v", err)
	}
	return nil
}
