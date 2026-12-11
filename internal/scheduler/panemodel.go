// The model and reasoning effort a Build pane starts on: the orchestrator
// persona ([worker] orchestrator_persona, see paneorchestrator.go) resolved
// to the model the active harness binding gives it on the provider the pane
// is routed to (paneprovider.go decides which), substituted for {model} in
// [worker] command, and that same persona's thinking level, substituted for
// {effort}; both are journalled on run.spawned, with the provider and the
// reviewer family (from Antigravity Gemini headroom or the direct-mode seam).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/tiers"
)

// The run.spawned keys a Build pane's persona resolution adds.
const (
	spawnedPersonaKey       = "persona"
	spawnedModelKey         = "model"
	spawnedPersonaSourceKey = "persona_source"
	spawnedEffortKey        = "effort"

	modelPlaceholder  = "model"
	effortPlaceholder = "effort"
)

// paneModel is the persona a Build pane starts on (always the orchestrator
// persona), the model bound to it, and its reasoning effort ("" unless the
// command uses {effort}), plus the route buildPaneModel decided: the
// provider the pane starts on and CrossFamily, whether its reviewers can
// come from the other family (crossFamily). An empty Persona means no pane
// model (Research, or a command using neither {model} nor {effort}); the
// route is set for every pane.
type paneModel struct {
	Persona, Model, Effort string
	paneRoute
	// build marks a Build pane: only a Build run journals the provider key;
	// every scheduler-dispatched pane journals cross_family.
	build bool
}

// journalRouteInto writes the route into a run.spawned/run.revived payload:
// provider and cross_family for a Build run, cross_family only (never
// provider) for a Research run.
func (pm paneModel) journalRouteInto(data map[string]any) {
	if pm.build {
		pm.paneRoute.journalInto(data)
		return
	}
	data[events.RunSpawnedCrossFamilyKey] = pm.CrossFamily
}

// journalInto adds the pane model's keys to a run.spawned payload: the zero
// value adds nothing; otherwise persona, model and persona_source
// (personaSourceOrchestrator), and effort only when non-empty, i.e. only
// when the command uses {effort}. It never writes fallback_reason.
func (pm paneModel) journalInto(data map[string]any) {
	if pm.Persona == "" {
		return
	}
	data[spawnedPersonaKey] = pm.Persona
	data[spawnedModelKey] = pm.Model
	data[spawnedPersonaSourceKey] = personaSourceOrchestrator
	if pm.Effort != "" {
		data[spawnedEffortKey] = pm.Effort
	}
}

// journalAttachmentInto records the launch on both fresh spawns and revives.
func (pm paneModel) journalAttachmentInto(data map[string]any, fresh bool) {
	if fresh {
		pm.journalInto(data)
	}
	pm.journalRouteInto(data)
}

// assetRoots is where this repository's assets live: Roots when the
// scheduler was given them, else the committed checkout.
func (s *Scheduler) assetRoots() assetroots.Roots {
	if s.Roots != nil {
		return *s.Roots
	}
	return assetroots.Committed(s.Config.RepoRoot, config.Layout{})
}

// harnessSettingsPath is the activated persona-profile settings file that
// profile activation writes in the primary checkout — or, in stealth mode,
// under the rendered root — never the backup-account mirror. Its defaultModel
// is never consulted.
func (s *Scheduler) harnessSettingsPath() string {
	return filepath.Join(s.assetRoots().RenderedRoot, ".pi", "settings.json")
}

// piHarness reports whether [worker] harness reads Pi's activated settings.
func (s *Scheduler) piHarness() bool {
	h, err := harness.For(s.Config.Worker.Harness)
	return err != nil || h.Kind() == harness.KindPi
}

// usesPlaceholder reports whether any element of command uses {name}, scanning
// each element with argvTemplate's grammar (scanArgvTemplate). An element that
// fails to scan contributes only the placeholders seen before the error;
// argvTemplate reports the error later.
func usesPlaceholder(command []string, name string) bool {
	errFound := errors.New("placeholder found")
	noLiteral := func(string) (int, error) { return 0, nil }
	for _, part := range command {
		err := scanArgvTemplate(part, noLiteral, func(got string) error {
			if got == name {
				return errFound
			}
			return nil
		})
		if errors.Is(err, errFound) {
			return true
		}
	}
	return false
}

// buildPaneModel resolves the pane model and route for a pane of run runID
// running workflow. It never reads the bead or its labels.
//
// Research resolves to Provider anthropic with CrossFamily computed, no model
// and no effort. A Build [worker] command that uses neither {model} nor
// {effort} does the same (the scheduler cannot route the command).
//
// Otherwise the active harness binding is read once (orchestratorBinding)
// and the persona is the orchestrator persona (orchestratorPersona), which
// must have a base model. When the command uses {model} the provider is then
// chosen by choosePaneProvider over the providers that can route that
// persona (see chooseProvider); a command using {effort} alone keeps
// anthropic, since the model it runs is not the scheduler's to pick. In API
// billing mode ([usage] mode = "api") a {model} command skips that choice:
// the provider is apiPaneProvider over [usage] auth_keys (the first key when
// the persona routes on it, else anthropic), and CrossFamily fails closed to
// false. On every provider, anthropic included, the model and effort are that
// provider's merged entry (paneBinding.forProvider over
// adapters.PersonaModelFor/PersonaEffortFor), which is the base entry,
// byte-identical to a fleet without provider tables, when the binding has
// no table for the provider. An antigravity-gemini pane resolves anthropic's
// entries (orchestratorSettingsProvider) while its route keeps its own
// provider. The orchestrator floor is then applied for the
// chosen provider (orchestratorFloor) over those same merged entries, so the
// binding it approves is the binding the pane starts on. A missing
// model, a missing effort and a floor violation are each a KindConfig
// refusal naming [worker] orchestrator_persona, the persona and the
// settings path; no other persona and no default effort is substituted.
func (s *Scheduler) crossFamily(provider string) bool {
	if s.Config.Usage.APIMode() {
		return false
	}
	if s.hasContext || s.paneOrders != nil {
		return crossFamily(s.paneOrders, provider)
	}
	return provider != events.ProviderAntigravityGemini && s.AgyCrossFamily != nil && s.AgyCrossFamily()
}

func (s *Scheduler) buildPaneModel(workflow, runID string) (paneModel, error) {
	anthropic := paneRoute{Provider: events.ProviderAnthropic, CrossFamily: s.crossFamily(events.ProviderAnthropic)}
	if workflow == events.WorkflowResearch {
		return paneModel{paneRoute: anthropic}, nil
	}
	usesModel := usesPlaceholder(s.Config.Worker.Command, modelPlaceholder)
	usesEffort := usesPlaceholder(s.Config.Worker.Command, effortPlaceholder)
	if !usesModel && !usesEffort {
		return paneModel{paneRoute: anthropic, build: true}, nil
	}
	b, err := s.orchestratorBinding(usesModel)
	if err != nil {
		return paneModel{}, err
	}
	pm, err := b.orchestratorPersona()
	if err != nil {
		return pm, err
	}
	route, err := s.apiPaneChooseRoute(runID, b, pm.Persona, usesModel, usesEffort)
	if err != nil {
		return paneModel{}, err
	}
	route = b.ladderRoute(s, route)
	provider := route.Provider
	// The floor below checks the provider-merged entries, so the model and
	// effort the pane starts on come from the same merged entry, anthropic
	// included: the floor never approves a binding other than the launched one.
	if pm, err = b.forProvider(pm, provider, usesEffort); err != nil {
		return pm, err
	}
	if err := b.orchestratorFloor(provider); err != nil {
		return paneModel{}, err
	}
	pm.paneRoute = route
	pm.build = true
	return pm, nil
}

// apiPaneChooseRoute is the route of a pane that reads the binding raw: a
// command without {model} stays anthropic (crossFamily from Antigravity quota
// or direct-mode seam); in API billing mode a {model} command takes
// apiPaneProvider over [usage] auth_keys with CrossFamily false; otherwise
// the provider is chooseProvider's, with CrossFamily from s.crossFamily().
func (s *Scheduler) apiPaneChooseRoute(runID string, b paneBinding, persona string, usesModel, usesEffort bool) (paneRoute, error) {
	switch {
	case !usesModel:
		return paneRoute{Provider: events.ProviderAnthropic, CrossFamily: s.crossFamily(events.ProviderAnthropic)}, nil
	case s.Config.Usage.APIMode():
		return paneRoute{Provider: apiPaneProvider(s.Config.Usage.AuthKeys, b.routable(persona, usesEffort)), CrossFamily: false}, nil
	}
	provider, err := s.chooseProvider(runID, b, persona, usesEffort)
	if err != nil {
		return paneRoute{}, err
	}
	return paneRoute{Provider: provider, CrossFamily: s.crossFamily(provider)}, nil
}

// routable is the routable(p) test shared by both billing modes: with
// sp = orchestratorSettingsProvider(p), the persona's merged entry for sp
// names a model (for Pi settings, a route-shaped one prefixed "sp/"), and,
// when needEffort and sp is not anthropic, a thinking level too — so no
// provider is chosen that would then refuse the pane.
func (b paneBinding) routable(persona string, needEffort bool) func(string) bool {
	return func(p string) bool {
		sp := orchestratorSettingsProvider(p)
		model, ok, err := b.model(sp, persona)
		if err != nil || !ok || (b.ladder == nil && !strings.HasPrefix(model, sp+"/")) {
			return false
		}
		if needEffort && sp != events.ProviderAnthropic {
			_, ok, err := b.effort(sp, persona)
			return err == nil && ok
		}
		return true
	}
}

// chooseProvider is choosePaneProvider over this tick's orders, the live
// Build panes per provider from one Store.LoadBoard (excluding runID itself
// and every Research pane, which counts toward no provider cap), and
// routable. It is the subscription-mode choice; API billing mode
// never calls it (see buildPaneModel).
// With the throttle off (nil orders, or no providers) it is anthropic and
// the board is not read; a LoadBoard error is returned as-is.
func (s *Scheduler) chooseProvider(runID string, b paneBinding, persona string, needEffort bool) (string, error) {
	orders := s.paneOrders
	if orders == nil || len(orders.Providers) == 0 {
		return events.ProviderAnthropic, nil
	}
	board, err := s.Store.LoadBoard()
	if err != nil {
		return "", err
	}
	// Research panes count toward no provider cap (they never journal a
	// provider, so liveByProvider would otherwise read them as anthropic).
	holders := slices.DeleteFunc(board.SlotHolders(), model.RunState.IsResearch)
	return choosePaneProvider(orders, liveByProvider(holders, runID), b.routable(persona, needEffort)), nil
}

// paneBinding is the active harness binding as orchestratorBinding read it
// for one Build pane: either Pi's settings bytes (raw) or, for a non-Pi
// harness and for a stealth Pi checkout with no activated settings, the tier
// ladder (ladder) — with its path, the orchestrator persona
// ([worker] orchestrator_persona) every resolution step reads, and which
// placeholder ({model}, or {effort} when {model} is unused) the refusals name.
type paneBinding struct {
	raw []byte
	// ladder, when set, is read instead of raw. bare is true when the
	// harness takes the provider-local model id (claude, codex, generic);
	// otherwise a model is the Pi route <provider>/<model>.
	ladder  *tiers.Ladder
	bare    bool
	used    string
	path    string
	persona string
}

// ladderModelRe admits a provider-local model id: a letter or digit, then
// letters, digits and . _ : / @ -, so a resolved value is argv-safe.
var ladderModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)

// model is the persona's model for provider (a pi provider), reading the
// settings' merged entry or the ladder's binding.
func (b paneBinding) model(provider, persona string) (string, bool, error) {
	if b.ladder == nil {
		return adapters.PersonaModelFor(b.raw, provider, persona)
	}
	bind, ok := b.ladderBinding(provider, persona)
	if !ok || !ladderModelRe.MatchString(bind.Model) {
		return "", false, nil
	}
	if b.bare {
		return bind.Model, true, nil
	}
	return provider + "/" + bind.Model, true, nil
}

// effort is the persona's thinking level for provider, from the settings' merged
// entry or the ladder's binding.
func (b paneBinding) effort(provider, persona string) (string, bool, error) {
	if b.ladder == nil {
		return adapters.PersonaEffortFor(b.raw, provider, persona)
	}
	bind, ok := b.ladderBinding(provider, persona)
	return bind.Effort, ok && bind.Effort != "", nil
}

func (b paneBinding) ladderBinding(provider, persona string) (tiers.Binding, bool) {
	p, ok := b.ladder.Persona(persona)
	if !ok {
		return tiers.Binding{}, false
	}
	bind, ok := p.Bindings[provider]
	return bind, ok
}

// ladderRoute keeps route unless the ladder binds the orchestrator persona on
// no such provider while it does on its default provider (an enterprise ladder
// with no anthropic binding), in which case the pane starts there.
func (b paneBinding) ladderRoute(s *Scheduler, route paneRoute) paneRoute {
	if b.ladder == nil {
		return route
	}
	sp := orchestratorSettingsProvider(route.Provider)
	if _, ok := b.ladderBinding(sp, b.persona); ok {
		return route
	}
	def := b.ladder.DefaultProvider()
	if _, ok := b.ladderBinding(def, b.persona); !ok || def == "" {
		return route
	}
	return paneRoute{Provider: def, CrossFamily: s.crossFamily(def)}
}

// malformed is the KindConfig refusal for settings bytes that do not parse.
func (b paneBinding) malformed(err error) (paneModel, error) {
	return paneModel{}, b.orchestratorRefusal("the binding is not valid JSON: %v", err)
}

// forProvider re-resolves pm's model (and, when withEffort, its effort) from
// the persona's merged entry for orchestratorSettingsProvider(provider)
// (paneBinding.model and effort), for every provider
// including anthropic: an antigravity-gemini pane resolves anthropic's. A missing
// model or effort is a KindConfig refusal naming the provider: no other
// persona is tried and no default effort applies. (chooseProvider only
// picks a throttled provider that routes the persona, but the throttle-off
// anthropic default and the effort an anthropic pane needs are not checked
// there, so these refusals are reachable.)
func (b paneBinding) forProvider(pm paneModel, provider string, withEffort bool) (paneModel, error) {
	provider = orchestratorSettingsProvider(provider)
	model, ok, err := b.model(provider, pm.Persona)
	if err != nil {
		return b.malformed(err)
	}
	if !ok {
		return paneModel{}, b.orchestratorRefusal("the persona has no %s model", provider)
	}
	pm.Model = model
	if !withEffort {
		return pm, nil
	}
	effort, ok, err := b.effort(provider, pm.Persona)
	if err != nil {
		return b.malformed(err)
	}
	if !ok {
		return paneModel{}, b.orchestratorRefusal("the persona has no %s thinking level", provider)
	}
	pm.Effort = effort
	return pm, nil
}
