// The model and reasoning effort a Build or scheduler-dispatched Research
// pane starts on: the pane persona ([worker] orchestrator_persona or
// [worker] research_persona, see paneorchestrator.go) resolved to the model
// the active harness binding gives it on the provider the pane is routed to
// (paneprovider.go decides which), substituted for {model} in [worker]
// command or research_command, and that same persona's thinking level,
// substituted for {effort}; both are journalled on run.spawned, with the
// provider and the reviewer family (crossFamily over the throttle orders).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/telemetry"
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

// paneModel is the persona a pane starts on (the orchestrator persona for
// Build, the research persona for Research), the model bound to it, and its
// reasoning effort ("" unless the command uses {effort}), plus the route
// buildPaneModel decided: the provider the pane starts on and CrossFamily,
// whether its reviewers can come from another family (crossFamily). An
// empty Persona means no pane model (a command using neither {model} nor
// {effort}); the route is set for every pane.
type paneModel struct {
	Persona, Model, Effort string
	// Harness is the listed harness the pane launches on: the one
	// harness.Select chose for the route's provider from [worker] harnesses.
	Harness string
	paneRoute
	// source is the run.spawned persona_source of a resolved persona.
	source string
	// drift names the discovered, un-halted providers the pane persona is
	// not routable on in the active binding (nil when none); spawn and
	// revive journal it as a _scheduler diagnostic (noteProviderDrift).
	drift *providerDrift
}

// journalRouteInto writes the route (provider and cross_family) into a
// run.spawned/run.revived payload, Build and Research alike.
func (pm paneModel) journalRouteInto(data map[string]any) {
	pm.paneRoute.journalInto(data)
}

// journalInto adds the pane model's keys to a run.spawned payload: the zero
// value adds nothing; otherwise persona, model and persona_source
// (personaSourceOrchestrator or personaSourceResearch), and effort only when
// non-empty, i.e. only when the command uses {effort}. It never writes
// fallback_reason.
func (pm paneModel) journalInto(data map[string]any) {
	if pm.Persona == "" {
		return
	}
	data[spawnedPersonaKey] = pm.Persona
	data[spawnedModelKey] = pm.Model
	data[spawnedPersonaSourceKey] = pm.source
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

// journalHarnessInto records the selected harness as worker_harness on a
// run.spawned/run.revived payload when the fleet lists more than one
// harness, so a single-harness fleet's journal keeps its shape (its harness
// is [worker] harness, see effectiveHarness).
func (pm paneModel) journalHarnessInto(data map[string]any, w config.Worker) {
	if pm.Harness != "" && len(w.HarnessList()) > 1 {
		data[events.WorkerHarnessKey] = pm.Harness
	}
}

// assetRoots is where this repository's assets live: Roots when the
// scheduler was given them, else assetroots.Resolve over no home layout (an
// unresolvable layout), which keeps every root in the checkout.
func (s *Scheduler) assetRoots() assetroots.Roots {
	if s.Roots != nil {
		return *s.Roots
	}
	return assetroots.Resolve(s.Config, config.Layout{})
}

// harnessSettingsPath is the activated persona-profile settings file under
// the rendered root: the source checkout's own, or a consumer repository's
// rendered settings (never its committed .pi/settings.json) — never the
// backup-account mirror. Its defaultModel
// is never consulted.
func (s *Scheduler) harnessSettingsPath() string {
	return filepath.Join(s.assetRoots().RenderedRoot, ".pi", "settings.json")
}

// harnessIsPi reports whether the harness name reads Pi's activated
// settings (an unknown name reads as Pi, as harness.For's default does).
func harnessIsPi(name string) bool {
	h, err := harness.For(name)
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
// The pane's role (paneRoleFor) picks the command ([worker] command for
// Build, research_command for Research) and the persona
// ([worker] orchestrator_persona or research_persona). A command that uses
// neither {model} nor {effort} resolves to Provider anthropic with
// CrossFamily computed and no model or effort (the scheduler cannot route
// the command).
//
// Otherwise the active harness binding is read once (orchestratorBinding)
// and the role's persona (orchestratorPersona) must have a base model. When
// the command uses {model} the provider is then chosen by choosePaneProvider
// over the providers that can route that persona (see chooseProvider); a
// command using {effort} alone keeps anthropic, since the model it runs is
// not the scheduler's to pick. In API billing mode ([usage] mode = "api") a
// {model} command skips that choice: the provider is apiPaneProvider over
// [usage] auth_keys (the first key the persona routes on, else the first
// key), and CrossFamily fails closed to false. On every provider the model
// and effort are that provider's merged entry (paneBinding.forProvider over
// adapters.PersonaModelFor/PersonaEffortFor), which is the base entry,
// byte-identical to a fleet without provider tables, when the binding has
// no table for the provider. For a Build pane the orchestrator floor is then
// applied for the chosen provider (orchestratorFloor) over those same merged
// entries, so the binding it approves is the binding the pane starts on; a
// Research pane gets no floor. A missing model, a missing effort and a floor
// violation are each a KindConfig refusal naming the role's command and
// persona keys, the persona and the settings path; no other persona and no
// default effort is substituted.
//
// While the agy fallback is effective (ThrottleOrders.AgyFallback) a
// Research pane is pinned to anthropic (apiPaneChooseRoute), and a Build
// pane routed to google-ai-ultra records google-ai-ultra with AgyFallback on
// the journal (counting toward anthropic's throttle cap because its main
// session runs Claude), takes its model, effort and floor from the anthropic
// entries, and takes CrossFamily from anthropic's availability.
func (s *Scheduler) buildPaneModel(workflow, runID string) (paneModel, error) {
	return s.buildPaneModelOn(workflow, runID, "")
}

// buildPaneModelOn is buildPaneModel, pinned to the listed harness pinned
// when it is not "" (main-sync runs on the first listed harness).
//
// The route is decided over the first listed (or the pinned) harness's
// command and binding, counting only providers some allowed harness can
// serve (config.ProviderHarnessCompatible). harness.Select then picks the
// pane's harness for the launch provider — or, when the command uses no
// {model} and so the scheduler chose no provider, the first allowed one —
// and a harness other than the one the route was decided on re-reads its own
// profile command and binding before the model, effort and floor are
// resolved. A harness Select cannot find is a KindConfig refusal.
func (s *Scheduler) buildPaneModelOn(workflow, runID, pinned string) (paneModel, error) {
	allowed := s.Config.Worker.HarnessList()
	var required []string
	if pinned != "" {
		allowed, required = []string{pinned}, []string{pinned}
	}
	role := s.paneRoleOn(workflow, pinned)
	usesModel := usesPlaceholder(role.command, modelPlaceholder)
	usesEffort := usesPlaceholder(role.command, effortPlaceholder)
	if !usesModel && !usesEffort {
		sel, err := s.selectPaneHarness("", required)
		if err != nil {
			return paneModel{}, err
		}
		provider := s.noModelProvider(sel, nil)
		return paneModel{Harness: sel, paneRoute: paneRoute{Provider: provider, CrossFamily: s.crossFamily(provider, nil)}}, nil
	}
	b, err := s.orchestratorBinding(role, usesModel, allowed)
	if err != nil {
		return paneModel{}, err
	}
	pm, err := b.orchestratorPersona()
	if err != nil {
		return pm, err
	}
	reviewable := b.reviewRoutable(pm.Persona, usesEffort)
	route, drift, err := s.apiPaneChooseRoute(runID, workflow, b, pm.Persona, usesModel, usesEffort, reviewable)
	if err != nil {
		return paneModel{}, err
	}
	route = b.ladderRoute(s, route, reviewable)
	if s.agyFallbackOn() && workflow != events.WorkflowResearch && route.Provider == events.ProviderGoogleAIUltra {
		// A google-ai-ultra Build pane during the agy fallback keeps its
		// accounting provider but runs a Claude orchestrator, reviewed
		// cross-family by Claude only while anthropic is available.
		route.AgyFallback = true
		route.CrossFamily = anthropicAvailable(s.heldOrders(s.paneOrders))
		if runID != "" {
			harnessName := s.effectiveHarness("")
			telemetry.RecordHarnessFailover(context.Background(), s.fleetMeter(), telemetry.HarnessFailoverEvent{
				FromHarness: config.WorkerHarnessAgy,
				ToHarness:   harnessName,
				Provider:    route.Provider,
				Reason:      "agy_fallback",
			})
			s.auditFleet(audit.Event{
				Category: audit.CategoryHarness,
				Action:   "harness.failover",
				Outcome:  audit.OutcomeOK,
				RunID:    runID,
				Harness:  harnessName,
				Provider: route.Provider,
				Reason:   "agy_fallback",
			})
		}
	}
	provider := route.launchProvider()
	selProvider := ""
	if usesModel {
		selProvider = provider
	}
	sel, err := s.selectPaneHarness(selProvider, required)
	if err != nil {
		return paneModel{}, err
	}
	if sel != role.harness {
		// The selected harness's own profile command decides which
		// placeholders the pane fills, and its binding decides which
		// cross-family reviewers are routable.
		role = s.paneRoleOn(workflow, sel)
		usesModel = usesPlaceholder(role.command, modelPlaceholder)
		usesEffort = usesPlaceholder(role.command, effortPlaceholder)
		if !usesModel && !usesEffort {
			return paneModel{Harness: sel, paneRoute: route, drift: drift}, nil
		}
		if b, err = s.orchestratorBinding(role, usesModel, allowed); err != nil {
			return paneModel{}, err
		}
		if !route.AgyFallback && !s.Config.Usage.APIMode() {
			route.CrossFamily = s.crossFamily(route.Provider, b.reviewRoutable(pm.Persona, usesEffort))
		}
	}
	// The floor below checks the provider-merged entries, so the model and
	// effort the pane starts on come from the same merged entry, anthropic
	// included: the floor never approves a binding other than the launched one.
	if pm, err = b.forProvider(pm, provider, usesEffort); err != nil {
		return pm, err
	}
	if err := b.orchestratorFloor(provider); err != nil {
		return paneModel{}, err
	}
	pm.Harness = sel
	pm.paneRoute = route
	pm.drift = drift
	return pm, nil
}

// selectPaneHarness is harness.Select over [worker] harnesses for provider
// ("" for any) and required, as the harness name; a failure is a KindConfig
// refusal.
func (s *Scheduler) selectPaneHarness(provider string, required []string) (string, error) {
	sel, err := harness.Select(s.Config.Worker, provider, required)
	if err != nil {
		return "", errs.Configf("[worker] harnesses: %v", err)
	}
	return sel.Harness, nil
}

// agyFallbackOn reports whether this tick's orders carry the effective
// google-ai-ultra -> agy fallback; API billing mode never does.
func (s *Scheduler) agyFallbackOn() bool {
	return s.paneOrders != nil && s.paneOrders.AgyFallback && !s.Config.Usage.APIMode()
}

// crossFamily is crossFamily over this tick's orders for a pane on
// provider, counting only providers routable accepts (nil: every one);
// API billing mode fails closed to false.
func (s *Scheduler) crossFamily(provider string, routable func(string) bool) bool {
	if s.Config.Usage.APIMode() {
		return false
	}
	return crossFamily(s.heldOrders(s.paneOrders), provider, routable)
}

// apiPaneChooseRoute is the route of a pane that reads the binding raw: a
// command without {model} stays anthropic; in API billing mode a {model}
// command takes apiPaneProvider over [usage] auth_keys with CrossFamily
// false; otherwise the provider is chooseProvider's, with CrossFamily from
// s.crossFamily() over reviewable. The drift it returns names the
// providers chooseProvider skipped as unroutable (nil when none); a Deferred
// choice is a *paneDeferral error carrying that drift.
//
// While the agy fallback is effective (agyFallbackOn) a Research pane is
// pinned to anthropic, read straight from the orders rather than through
// chooseProvider (whose last resort is the first routable auth key, which
// could be google-ai-ultra): anthropic discovered and not halted starts it
// there, anything else defers it (a *paneDeferral with no drift).
func (s *Scheduler) apiPaneChooseRoute(
	runID, workflow string, b paneBinding, persona string, usesModel, usesEffort bool, reviewable func(string) bool,
) (paneRoute, *providerDrift, error) {
	switch {
	case !usesModel:
		provider := s.noModelProvider(b.role.harness, b.agy)
		return paneRoute{Provider: provider, CrossFamily: s.crossFamily(provider, reviewable)}, nil, nil
	case s.Config.Usage.APIMode():
		return paneRoute{Provider: apiPaneProvider(s.openAuthKeys(), b.routable(persona, usesEffort)), CrossFamily: false}, nil, nil
	case workflow == events.WorkflowResearch && s.agyFallbackOn():
		if !anthropicAvailable(s.heldOrders(s.paneOrders)) {
			return paneRoute{}, nil, &paneDeferral{reason: "pane deferred: the agy fallback pins Research panes to anthropic, " +
				"which is halted or undiscovered; it starts once anthropic recovers"}
		}
		return paneRoute{Provider: events.ProviderAnthropic, CrossFamily: s.crossFamily(events.ProviderAnthropic, reviewable)}, nil, nil
	}
	choice, err := s.chooseProvider(runID, b, persona, usesEffort)
	if err != nil {
		return paneRoute{}, nil, err
	}
	var drift *providerDrift
	if len(choice.Unroutable) > 0 {
		drift = &providerDrift{Providers: choice.Unroutable, Persona: persona, Settings: b.path}
	}
	if choice.Deferred {
		return paneRoute{}, drift, &paneDeferral{drift: *drift}
	}
	return paneRoute{Provider: choice.Provider, CrossFamily: s.crossFamily(choice.Provider, reviewable)}, drift, nil
}

// noModelProvider is the provider a pane whose command uses no {model}
// runs on, chosen by no throttle decision: on the agy harness the first agy
// provider among the open [usage] auth_keys, else the agy ladder's default
// family (agy, or the loaded tier ladder when nil; agy-gemini when neither
// names one); on every other harness anthropic.
func (s *Scheduler) noModelProvider(harnessName string, agy *tiers.Ladder) string {
	if harnessName != config.WorkerHarnessAgy {
		return events.ProviderAnthropic
	}
	for _, k := range s.openAuthKeys() {
		if harness.AgyFamily(k) != "" {
			return k
		}
	}
	if agy == nil {
		if ladder, err := tiers.LoadLayered(s.assetRoots().TierLoadOptions()); err == nil {
			agy = ladder
		}
	}
	if family := agy.AgyDefaultFamily(); family != "" {
		return "agy-" + family
	}
	return events.ProviderAgyGemini
}

// routable is the routable(p) test shared by both billing modes: the
// persona's merged entry for p names a model (for Pi settings, a
// route-shaped one prefixed "p/"), and, when needEffort and p is not
// anthropic, a thinking level too — so no provider is chosen that would then
// refuse the pane.
func (b paneBinding) routable(persona string, needEffort bool) func(string) bool {
	return func(p string) bool {
		if !b.servable(p) {
			return false
		}
		model, ok, err := b.model(p, persona)
		agy := harness.AgyFamily(p) != ""
		if err != nil || !ok || (b.ladder == nil && !agy && !strings.HasPrefix(model, p+"/")) {
			return false
		}
		if needEffort && p != events.ProviderAnthropic {
			_, ok, err := b.effort(p, persona)
			return err == nil && ok
		}
		return true
	}
}

// reviewRoutable is the routable(p) test crossFamily applies to the other
// providers: routable(persona, needEffort) and, for Pi settings, a
// subagents.reviewerBindings entry routing some reviewer on p (a "p/" model),
// so cross_family is true only when cross-family review can be routed. A
// tier ladder has no reviewerBindings and takes routable alone.
func (b paneBinding) reviewRoutable(persona string, needEffort bool) func(string) bool {
	routable := b.routable(persona, needEffort)
	if b.ladder != nil {
		return routable
	}
	reviewers := reviewerProviders(b.raw)
	// Pi's reviewerBindings never name an agy provider: an agy reviewer
	// routes through agy-tiers.toml, so routable alone decides it.
	return func(p string) bool { return (reviewers[p] || harness.AgyFamily(p) != "") && routable(p) }
}

// reviewerProviders is the set of providers some reviewer persona in
// raw's subagents.reviewerBindings routes on with a "<provider>/" model.
// Settings that do not parse, or have no reviewerBindings, yield none.
func reviewerProviders(raw []byte) map[string]bool {
	var doc struct {
		Subagents struct {
			ReviewerBindings map[string]map[string]struct {
				Model string `json:"model"`
			} `json:"reviewerBindings"`
		} `json:"subagents"`
	}
	out := map[string]bool{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return out
	}
	for _, byProvider := range doc.Subagents.ReviewerBindings {
		for provider, entry := range byProvider {
			if strings.HasPrefix(entry.Model, provider+"/") {
				out[provider] = true
			}
		}
	}
	return out
}

// providerDrift is a pane's activation drift: Providers, discovered and
// un-halted in this tick's orders, on which persona has no route in the
// active binding at Settings.
type providerDrift struct {
	Providers []string
	Persona   string
	Settings  string
}

// message is the _scheduler diagnostic for d, naming the providers, the
// settings path and the remediation.
func (d providerDrift) message() string {
	return fmt.Sprintf(
		"provider drift: %s discovered and un-halted in [usage] auth_keys but persona %q has no route for it in %s; "+
			"run `%s activate <profile>` (or `%s init --yes`) to re-render it",
		strings.Join(d.Providers, ", "), d.Persona, d.Settings, config.Program, config.Program)
}

// paneDeferral is the non-fatal refusal of a pane whose routable providers
// are all at their throttle cap while an unroutable sibling (drift) still
// has spare cap, or (reason set, drift empty) of a Research pane the agy
// fallback pins to an unavailable anthropic. It matches errs.ErrScheduler,
// so revive reports it and moves on; a fresh spawn releases its claim
// without parking the bead.
type paneDeferral struct {
	drift  providerDrift
	reason string
}

func (e *paneDeferral) Error() string {
	if e.reason != "" {
		return e.reason
	}
	return fmt.Sprintf(
		"pane deferred: every routable provider is at its throttle cap while %s has spare cap but is unroutable in %s; "+
			"run `%s activate <profile>` (or `%s init --yes`) to re-render it",
		strings.Join(e.drift.Providers, ", "), e.drift.Settings, config.Program, config.Program)
}

// Is makes a paneDeferral a scheduler-family error.
func (e *paneDeferral) Is(target error) bool { return target == errs.ErrScheduler }

// noteProviderDrift journals d's diagnostic on the scheduler's own run for
// the pane of runID, once per tick per distinct drift; nil d (or one naming
// no provider) does nothing. A failed note write becomes a report.Errors
// line, never a spawn failure.
func (s *Scheduler) noteProviderDrift(runID string, d *providerDrift, report *TickReport) {
	if d == nil || len(d.Providers) == 0 {
		return
	}
	msg := d.message()
	if s.driftNoted[msg] {
		return
	}
	if s.driftNoted == nil {
		s.driftNoted = map[string]bool{}
	}
	s.driftNoted[msg] = true
	_, err := s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
		"message":   msg,
		"run":       runID,
		"providers": d.Providers,
		"settings":  d.Settings,
	}, events.ActorScheduler)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not journal the provider drift note: %v", runID, err))
	}
}

// chooseProvider is choosePaneProvider over this tick's orders (a provider
// hold marks its provider halted, see providerhold.go), the live
// Build and Research panes per provider from one Store.LoadBoard (excluding
// runID itself), routable, and [usage] auth_keys for the fallback. It is the
// subscription-mode choice; API billing mode never calls it (see
// buildPaneModel). With the throttle off (nil orders, or no providers) it is
// the first routable auth key and the board is not read; a LoadBoard error
// is returned as-is.
func (s *Scheduler) chooseProvider(runID string, b paneBinding, persona string, needEffort bool) (paneChoice, error) {
	orders := s.heldOrders(s.paneOrders)
	routable := b.routable(persona, needEffort)
	if s.agyFallbackOn() {
		routable = fallbackRoutable(routable)
	}
	if orders == nil || len(orders.Providers) == 0 {
		return paneChoice{Provider: firstRoutableKey(s.openAuthKeys(), routable)}, nil
	}
	board, err := s.Store.LoadBoard()
	if err != nil {
		return paneChoice{}, err
	}
	return choosePaneProvider(b.servableOrders(orders), liveByProvider(board.SlotHolders(), runID), routable, s.openAuthKeys()), nil
}

// servableOrders is orders with every provider no harness the pane may launch
// on can serve marked undiscovered, so choosePaneProvider neither counts it
// as activation drift (Unroutable) nor defers the pane for its spare cap: no
// re-render can make a provider routable on a harness that cannot serve it,
// so the pane takes the ordinary throttle-cap choice over the servable
// providers instead. Cap and Halted are kept (providerAtCap reads anthropic's
// during the agy fallback). orders is returned as-is when all are servable.
func (b paneBinding) servableOrders(orders *ThrottleOrders) *ThrottleOrders {
	var out *ThrottleOrders
	for i, p := range orders.Providers {
		if !p.Discovered || b.servable(p.Provider) {
			continue
		}
		if out == nil {
			copied := *orders
			copied.Providers = slices.Clone(orders.Providers)
			out = &copied
		}
		out.Providers[i].Discovered = false
	}
	if out == nil {
		return orders
	}
	return out
}

// paneBinding is the active harness binding as orchestratorBinding read it
// for one pane: either Pi's settings bytes (raw) or, for a non-Pi
// harness and for a consumer Pi checkout with no activated settings, the tier
// ladder (ladder) — with its path, the orchestrator persona
// (the role's persona) every resolution step reads, the role the refusals
// and the floor read, and which placeholder ({model}, or {effort} when
// {model} is unused) the refusals name.
type paneBinding struct {
	// harnesses is the harnesses the pane may launch on (nil: any); a
	// provider none of them serves is never routable.
	harnesses []string
	// agy, when set, is the tier ladder whose agy-tiers.toml companion binds
	// the agy-gemini and agy-claude providers (bare agy model ids).
	agy *tiers.Ladder
	raw []byte
	// ladder, when set, is read instead of raw. bare is true when the
	// harness takes the provider-local model id (claude, codex, generic);
	// otherwise a model is the Pi route <provider>/<model>.
	ladder  *tiers.Ladder
	bare    bool
	used    string
	path    string
	persona string
	role    paneRole
}

// ladderModelRe admits a provider-local model id: a letter or digit, then
// letters, digits and . _ : / @ -, so a resolved value is argv-safe.
var ladderModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)

// model is the persona's model for provider (a pi provider), reading the
// settings' merged entry or the ladder's binding.
func (b paneBinding) model(provider, persona string) (string, bool, error) {
	if family := harness.AgyFamily(provider); family != "" {
		bind, ok := b.agyBinding(family, persona)
		if !ok || !ladderModelRe.MatchString(bind.Model) {
			return "", false, nil
		}
		return bind.Model, true, nil
	}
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
	if family := harness.AgyFamily(provider); family != "" {
		bind, ok := b.agyBinding(family, persona)
		return bind.Effort, ok && bind.Effort != "", nil
	}
	if b.ladder == nil {
		return adapters.PersonaEffortFor(b.raw, provider, persona)
	}
	bind, ok := b.ladderBinding(provider, persona)
	return bind.Effort, ok && bind.Effort != "", nil
}

// servable reports whether some harness the pane may launch on can serve
// provider.
func (b paneBinding) servable(provider string) bool {
	if b.harnesses == nil {
		return true
	}
	for _, h := range b.harnesses {
		if config.ProviderHarnessCompatible(provider, h) {
			return true
		}
	}
	return false
}

// agyBinding is persona's agy-tiers.toml binding for family; false when no
// agy ladder was loaded. A Research pane's own persona takes the
// [research.<family>] entry when one is configured, then its persona/tier
// binding.
func (b paneBinding) agyBinding(family, persona string) (tiers.Binding, bool) {
	if b.agy == nil {
		return tiers.Binding{}, false
	}
	if b.role.source == personaSourceResearch && persona == b.role.persona {
		if bind, ok := b.agy.AgyResearchBinding(family); ok {
			return bind, true
		}
	}
	return b.agy.AgyBinding(persona, family)
}

func (b paneBinding) ladderBinding(provider, persona string) (tiers.Binding, bool) {
	p, ok := b.ladder.Persona(persona)
	if !ok {
		return tiers.Binding{}, false
	}
	bind, ok := p.Bindings[provider]
	return bind, ok
}

// ladderRoute keeps route unless the ladder binds the pane persona on no
// such provider while it does on its default provider (an enterprise ladder
// with no anthropic binding), in which case the pane starts there.
func (b paneBinding) ladderRoute(s *Scheduler, route paneRoute, reviewable func(string) bool) paneRoute {
	if b.ladder == nil || harness.AgyFamily(route.Provider) != "" {
		return route
	}
	if _, ok := b.ladderBinding(route.Provider, b.persona); ok {
		return route
	}
	def := b.ladder.DefaultProvider()
	if _, ok := b.ladderBinding(def, b.persona); !ok || def == "" {
		return route
	}
	return paneRoute{Provider: def, CrossFamily: s.crossFamily(def, reviewable)}
}

// malformed is the KindConfig refusal for settings bytes that do not parse.
func (b paneBinding) malformed(err error) (paneModel, error) {
	return paneModel{}, b.orchestratorRefusal("the binding is not valid JSON: %v", err)
}

// forProvider re-resolves pm's model (and, when withEffort, its effort) from
// the persona's merged entry for provider (paneBinding.model and effort),
// for every provider including anthropic. A missing
// model or effort is a KindConfig refusal naming the provider: no other
// persona is tried and no default effort applies. (chooseProvider only
// picks a throttled provider that routes the persona, but the throttle-off
// anthropic default and the effort an anthropic pane needs are not checked
// there, so these refusals are reachable.)
func (b paneBinding) forProvider(pm paneModel, provider string, withEffort bool) (paneModel, error) {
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
