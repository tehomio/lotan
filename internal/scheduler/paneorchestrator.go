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
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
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
	// harness is the listed harness whose profile the command comes from
	// (never "": the first listed harness unless one was selected).
	harness    string
	command    []string
	persona    string
	personaKey string
	commandKey string
	pane       string
	source     string
	floor      bool
}

// paneRoleFor is the role of a pane running workflow on the first listed
// harness.
func (s *Scheduler) paneRoleFor(workflow string) paneRole {
	return s.paneRoleOn(workflow, "")
}

// paneRoleOn is the role of a pane running workflow on the listed harness
// harnessName ("" for the first): its command is that harness's
// [worker.profiles.<name>] argv (config.Worker.CommandsFor, so the first
// harness falls back to the top-level [worker] keys), and a later harness's
// refusals name its profile key.
func (s *Scheduler) paneRoleOn(workflow, harnessName string) paneRole {
	first := s.Config.Worker.HarnessList()[0]
	if harnessName == "" {
		harnessName = first
	}
	cmds := s.Config.Worker.CommandsFor(harnessName)
	keyPrefix := "[worker] "
	if harnessName != first {
		keyPrefix = "[worker.profiles." + harnessName + "] "
	}
	if workflow == events.WorkflowResearch {
		return paneRole{
			harness: harnessName, command: cmds.ResearchCommand, persona: s.Config.Worker.ResearchPersona,
			personaKey: researchPersonaKey, commandKey: keyPrefix + "research_command", pane: "Research",
			source: personaSourceResearch,
		}
	}
	if workflow == events.WorkflowAcceptance {
		cmd := cmds.AcceptanceCommand
		cmdKey := keyPrefix + "acceptance_command"
		if len(cmd) == 0 {
			cmd = cmds.Command
			cmdKey = keyPrefix + "command"
		}
		return paneRole{
			harness: harnessName, command: cmd, persona: s.Config.Worker.OrchestratorPersona,
			personaKey: orchestratorKey, commandKey: cmdKey, pane: "Acceptance",
			source: personaSourceOrchestrator,
		}
	}
	return paneRole{
		harness: harnessName, command: cmds.Command, persona: s.Config.Worker.OrchestratorPersona,
		personaKey: orchestratorKey, commandKey: keyPrefix + "command", pane: "Build",
		source: personaSourceOrchestrator, floor: true,
	}
}

// orchestratorBinding reads the active harness binding once for a pane of
// role whose command uses {model} (usesModel) or {effort} alone, as the
// paneBinding every later resolution step reads.
//
// A Pi harness reads its activated settings (<RenderedRoot>/.pi/settings.json:
// the source checkout's own, or a consumer's rendered settings), and an
// unreadable file is a KindConfig refusal — except in a consumer repository,
// where an absent file falls back to the ladder, never to the checkout's
// committed .pi/settings.json. Every other harness has no settings file: its binding is the tier
// ladder (tiers.LoadLayered over the asset roots), whose models are the
// harness's own ids. An unloadable ladder is a KindConfig refusal.
//
// The harness is role.harness. allowed is the harnesses the pane may be
// launched on (routable never picks a provider none of them serves). When
// [worker] harnesses lists agy, the binding also carries the tier ladder
// (agy) its agy-gemini and agy-claude providers resolve through
// (agy-tiers.toml); a ladder that cannot load leaves those providers
// unroutable rather than refusing the pane.
func (s *Scheduler) orchestratorBinding(role paneRole, usesModel bool, allowed []string) (paneBinding, error) {
	b, err := s.harnessBinding(role, usesModel)
	if err != nil {
		return b, err
	}
	b.harnesses = allowed
	if s.Config.Worker.HasHarness(config.WorkerHarnessAgy) {
		b.agy = b.ladder
		if b.agy == nil {
			if ladder, err := tiers.LoadLayered(s.assetRoots().TierLoadOptions()); err == nil {
				b.agy = ladder
			}
		}
	}
	return b, nil
}

// harnessBinding is orchestratorBinding's settings-or-ladder read.
func (s *Scheduler) harnessBinding(role paneRole, usesModel bool) (paneBinding, error) {
	b := paneBinding{used: "{model}", path: s.harnessSettingsPath(), persona: role.persona, role: role}
	if !usesModel {
		b.used = "{effort}"
	}
	pi := harnessIsPi(role.harness)
	if pi {
		raw, err := os.ReadFile(b.path)
		if err == nil {
			b.raw = raw
			return b, nil
		}
		// A consumer not yet rendered falls back to the ladder; its committed
		// .pi/settings.json is never read.
		if s.assetRoots().Scope != assetroots.ScopeConsumer || !errors.Is(err, fs.ErrNotExist) {
			return paneBinding{}, b.orchestratorRefusal("the binding could not be read: %v", err)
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
	if family := harness.AgyFamily(provider); family != "" {
		err = agyOrchestratorFloor(b.agy, family, b.persona)
	} else if b.ladder != nil {
		err = adapters.OrchestratorFloorFor(b.ladder, provider, b.persona)
	} else {
		err = adapters.OrchestratorFloor(b.raw, provider, b.persona)
	}
	if err != nil {
		return b.orchestratorRefusal("%v", err)
	}
	return nil
}

// agyMechanicalPersonas mirrors adapters' mechanical tier: the personas an
// orchestrator must not share a model with.
var agyMechanicalPersonas = [...]string{"workflow-mechanic", "release-mechanic"}

// agyOrchestratorFloor is the orchestrator floor for an agy pane on family
// ("gemini" or "claude"): persona's agy-tiers.toml binding
// (tiers.Ladder.AgyBinding) must exist, as must each mechanical persona's,
// and none may share persona's model. It is a scheduler-local stand-in with
// adapters.OrchestratorFloorFor's rule, to be replaced by
// adapters.OrchestratorFloorForAgy once lotan-6e8w6.19 lands.
func agyOrchestratorFloor(l *tiers.Ladder, family, persona string) error {
	scope := fmt.Sprintf("agy family %q", family)
	model := func(p string) (string, bool) {
		if l == nil {
			return "", false
		}
		b, ok := l.AgyBinding(p, family)
		return b.Model, ok && b.Model != ""
	}
	own, ok := model(persona)
	if !ok {
		return fmt.Errorf("orchestrator floor: persona %q has no model for %s", persona, scope)
	}
	for _, mech := range agyMechanicalPersonas {
		m, ok := model(mech)
		if !ok {
			return fmt.Errorf("orchestrator floor: mechanical persona %q has no model for %s, so persona %q cannot be checked", mech, scope, persona)
		}
		if m == own {
			return fmt.Errorf("orchestrator floor: persona %q shares model %q with mechanical persona %q for %s", persona, own, mech, scope)
		}
	}
	return nil
}
