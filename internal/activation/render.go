// Rendering of the activated settings document. The package doc lives in doc.go.

package activation

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	anthropicProvider = "anthropic"

	// accountSlotFirst and accountSlotLast bound the pi-multi-account backup
	// logins anthropic-account-N that every persona is mirrored onto, so a
	// parent session that failed over to one still routes its subagents.
	accountSlotFirst = 2
	accountSlotLast  = 10

	roleAuthor = "author"
	roleReview = "review"

	orchestrator = "build-orchestrator"
)

// Ladder is the view of the tier ladder Render reads. *tiers.Ladder
// satisfies it.
type Ladder interface {
	PersonaNames() []string
	Persona(name string) (tiers.Persona, bool)
	Providers() []string
}

// overlayRoleLadder is implemented by a ladder that can identify overlay
// personas and supply their manifest roles alongside their tier bindings.
// Ladders without this capability supply core personas only.
type overlayRoleLadder interface {
	OverlayRole(name string) (string, bool)
}

var (
	_ Ladder            = (*tiers.Ladder)(nil)
	_ overlayRoleLadder = (*tiers.Ladder)(nil)
)

// Inputs is everything Render reads. The byte slices are file contents.
type Inputs struct {
	// Ladder supplies the persona set and every persona's bindings.
	Ladder Ladder
	// AdapterTOML is the adapter manifest (tiers.AdapterPath); only its
	// top-level [roles] table is read.
	AdapterTOML []byte
	// Profile is the persona profile; only defaultProvider and defaultModel
	// are read. A nil Profile (stealth mode, which carries no
	// .pi/persona-profiles/) synthesizes them from the ladder: its default
	// provider and build-orchestrator's model on it (see synthesizeProfile).
	Profile []byte
	// Settings is the existing .pi/settings.json, nil when absent.
	Settings []byte
}

// persona is one persona's resolved inputs.
type persona struct {
	name, role     string
	bindings       map[string]tiers.Binding
	profileBinding tiers.Binding
}

// Render builds .pi/settings.json from in, and holds every rendered provider
// table to the orchestrator floor when build-orchestrator is in the persona
// set. It touches no filesystem.
func Render(in Inputs) ([]byte, error) {
	names := in.Ladder.PersonaNames()
	roles, err := personaRoles(in.AdapterTOML, in.Ladder, names)
	if err != nil {
		return nil, err
	}
	var provider, model string
	if in.Profile == nil {
		provider, model, err = synthesizeProfile(in.Ladder, names)
	} else {
		provider, model, err = decodeProfile(in.Profile)
	}
	if err != nil {
		return nil, err
	}
	providers := uniqueSorted(in.Ladder.Providers())
	if !slices.Contains(providers, provider) {
		return nil, fmt.Errorf("activation: profile defaultProvider %q is bound by no tier of the ladder", provider)
	}
	personas, err := resolve(in.Ladder, names, providers, roles, provider)
	if err != nil {
		return nil, err
	}
	doc, err := existingSettings(in.Settings)
	if err != nil {
		return nil, err
	}

	settings, err := documents(doc, personas, providers, provider, model)
	if err != nil {
		return nil, err
	}
	if err := checkFloor(in.Ladder, names, providers, settings, SettingsPath); err != nil {
		return nil, err
	}
	return settings, nil
}

// RenderUser builds the user-scope Pi settings document ($PI_CODING_AGENT_DIR/
// settings.json) from in.Ladder, in.AdapterTOML and the existing in.Settings
// (nil when absent). It sets only subagents.agentOverrides,
// subagents.agentOverridesByProvider and subagents.reviewerBindings, keeping
// every other key of the document, and of its subagents object, with its value
// and position; defaultProvider, defaultModel and subagents.modelScope are
// never written, so the operator's own defaults and personal user agents are
// not overridden or blocked. in.Profile is ignored: the default provider is
// the ladder's (see synthesizeProfile). The persona tier floors and the
// orchestrator floor are enforced as Render does. It touches no filesystem.
func RenderUser(in Inputs) ([]byte, error) {
	names := in.Ladder.PersonaNames()
	roles, err := personaRoles(in.AdapterTOML, in.Ladder, names)
	if err != nil {
		return nil, err
	}
	provider, _, err := synthesizeProfile(in.Ladder, names)
	if err != nil {
		return nil, err
	}
	providers := uniqueSorted(in.Ladder.Providers())
	if !slices.Contains(providers, provider) {
		return nil, fmt.Errorf("activation: default provider %q is bound by no tier of the ladder", provider)
	}
	personas, err := resolve(in.Ladder, names, providers, roles, provider)
	if err != nil {
		return nil, err
	}
	doc, err := existingSettingsLabeled(in.Settings, userSettingsLabel)
	if err != nil {
		return nil, err
	}
	var subagents *object
	if v, _ := doc.get("subagents"); v != nil {
		subagents = v.(*object).clone()
	} else {
		subagents = &object{}
	}
	subagents.set("agentOverrides", agentOverrides(personas, provider))
	subagents.set("agentOverridesByProvider", byProvider(personas, providers))
	subagents.set("reviewerBindings", reviewerBindings(personas, providers))
	doc.set("subagents", subagents)

	settings, err := dumps(doc)
	if err != nil {
		return nil, err
	}
	if err := checkFloor(in.Ladder, names, providers, settings, userSettingsLabel); err != nil {
		return nil, err
	}
	return settings, nil
}

// documents sets the provider defaults and the subagents block on doc and
// renders it.
func documents(doc *object, personas []persona, providers []string, provider, model string) ([]byte, error) {
	var subagents *object
	if v, _ := doc.get("subagents"); v != nil {
		subagents = v.(*object).clone()
	} else {
		subagents = &object{}
	}
	doc.set("defaultProvider", provider)
	doc.set("defaultModel", model)
	subagents.set("agentOverrides", agentOverrides(personas, provider))
	subagents.set("agentOverridesByProvider", byProvider(personas, providers))
	subagents.set("modelScope", modelScope(personas, providers))
	subagents.set("reviewerBindings", reviewerBindings(personas, providers))
	doc.set("subagents", subagents)

	return dumps(doc)
}

// checkFloor holds the ladder to the persona tier floors, and every rendered
// provider table to the orchestrator floor when build-orchestrator is in the
// persona set names. label names the settings file in floor errors.
func checkFloor(ladder Ladder, names, providers []string, settings []byte, label string) error {
	if l, ok := ladder.(*tiers.Ladder); ok {
		if err := adapters.ValidatePersonaFloors(l); err != nil {
			return fmt.Errorf("activation: %w", err)
		}
	}
	if !slices.Contains(names, orchestrator) {
		return nil
	}
	for _, pv := range tableProviders(providers) {
		if err := adapters.OrchestratorFloor(settings, pv, orchestrator); err != nil {
			return fmt.Errorf("activation: %s: %w", label, err)
		}
	}
	return nil
}

func uniqueSorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return slices.Compact(out)
}

func tableProviders(providers []string) []string {
	out := make([]string, 0, len(providers))
	for _, pv := range providers {
		out = append(out, pv)
		if pv == anthropicProvider {
			for slot := accountSlotFirst; slot <= accountSlotLast; slot++ {
				out = append(out, accountProvider(slot))
			}
		}
	}
	return out
}

// personaRoles keeps core roles in the adapter manifest and takes overlay
// roles only from the same loaded ladder that supplies their tier bindings.
func personaRoles(adapterTOML []byte, ladder Ladder, names []string) (map[string]string, error) {
	overlayLadder, ok := ladder.(overlayRoleLadder)
	if !ok {
		return decodeRoles(adapterTOML, names, false)
	}
	coreNames := make([]string, 0, len(names))
	overlayRoles := make(map[string]string)
	for _, name := range names {
		role, overlay := overlayLadder.OverlayRole(name)
		if !overlay {
			coreNames = append(coreNames, name)
			continue
		}
		if role != roleAuthor && role != roleReview {
			return nil, fmt.Errorf("activation: role for overlay persona %q must be %q or %q, got %q", name, roleAuthor, roleReview, role)
		}
		overlayRoles[name] = role
	}
	roles, err := decodeRoles(adapterTOML, coreNames, len(coreNames) == 0 && len(overlayRoles) != 0)
	if err != nil {
		return nil, err
	}
	for name, role := range overlayRoles {
		roles[name] = role
	}
	return roles, nil
}

// decodeRoles maps every core persona in names to author or review from the
// top-level [roles] table of the adapter manifest.
func decodeRoles(adapterTOML []byte, names []string, overlayOnly bool) (map[string]string, error) {
	var raw map[string]any
	if _, err := toml.Decode(string(adapterTOML), &raw); err != nil {
		return nil, fmt.Errorf("activation: %s: %w", tiers.AdapterPath, err)
	}
	v, present := raw["roles"]
	if !present && overlayOnly {
		return make(map[string]string), nil
	}
	table, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("activation: %s must declare a [roles] table mapping every persona to %s or %s", tiers.AdapterPath, roleAuthor, roleReview)
	}
	roles := make(map[string]string, len(names))
	for _, name := range names {
		v, ok := table[name]
		if !ok {
			return nil, fmt.Errorf("activation: %s: missing role for persona %q", tiers.AdapterPath, name)
		}
		role, _ := v.(string)
		if role != roleAuthor && role != roleReview {
			return nil, fmt.Errorf("activation: %s: role for persona %q must be %q or %q, got %v", tiers.AdapterPath, name, roleAuthor, roleReview, v)
		}
		roles[name] = role
	}
	var extra []string
	for name := range table {
		if _, ok := roles[name]; !ok {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return nil, fmt.Errorf("activation: %s: roles for unknown personas %q", tiers.AdapterPath, extra)
	}
	return roles, nil
}

// decodeProfile reads the profile's defaultProvider and defaultModel, both
// required non-empty strings; every other key is ignored.
func decodeProfile(data []byte) (provider, model string, err error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", "", fmt.Errorf("activation: profile must be a JSON object: %w", err)
	}
	if raw == nil {
		return "", "", errors.New("activation: profile must be a JSON object")
	}
	field := func(key string) (string, error) {
		var s string
		if v, ok := raw[key]; ok && json.Unmarshal(v, &s) == nil && s != "" {
			return s, nil
		}
		return "", fmt.Errorf("activation: profile %s must be a non-empty string", key)
	}
	if provider, err = field("defaultProvider"); err != nil {
		return "", "", err
	}
	if model, err = field("defaultModel"); err != nil {
		return "", "", err
	}
	return provider, model, nil
}

// defaultProviderLadder is a ladder that names its default provider.
// *tiers.Ladder implements it.
type defaultProviderLadder interface {
	DefaultProvider() string
}

// synthesizeProfile stands in for a persona profile: the ladder's default
// provider (the first sorted provider when the ladder names none) and
// build-orchestrator's model on it, falling back to the first sorted persona
// with a binding on that provider.
func synthesizeProfile(ladder Ladder, names []string) (provider, model string, err error) {
	if dp, ok := ladder.(defaultProviderLadder); ok {
		provider = dp.DefaultProvider()
	}
	if provider == "" {
		if providers := uniqueSorted(ladder.Providers()); len(providers) > 0 {
			provider = providers[0]
		}
	}
	if provider == "" {
		return "", "", errors.New("activation: the tier ladder binds no provider to synthesize a default profile from")
	}
	candidates := append([]string{orchestrator}, uniqueSorted(names)...)
	for _, name := range candidates {
		if p, ok := ladder.Persona(name); ok {
			if b, ok := p.Bindings[provider]; ok && b.Model != "" {
				return provider, b.Model, nil
			}
		}
	}
	return "", "", fmt.Errorf("activation: no persona has a %q model to synthesize a default profile from", provider)
}

// resolve takes every persona's bindings for every provider in the ladder, in
// names order.
func resolve(ladder Ladder, names, providers []string, roles map[string]string, provider string) ([]persona, error) {
	out := make([]persona, 0, len(names))
	for _, name := range names {
		p, ok := ladder.Persona(name)
		if !ok {
			return nil, fmt.Errorf("activation: persona %q is not in the ladder", name)
		}
		bindings := make(map[string]tiers.Binding, len(providers))
		for _, pv := range providers {
			b, ok := p.Bindings[pv]
			if !ok {
				return nil, fmt.Errorf("activation: persona %q has no %q binding in the ladder", name, pv)
			}
			bindings[pv] = b
		}
		out = append(out, persona{
			name:           name,
			role:           roles[name],
			bindings:       bindings,
			profileBinding: bindings[provider],
		})
	}
	return out, nil
}

// existingSettings decodes the existing settings, an empty object when
// absent. It must be a JSON object whose subagents, when present and not
// null, is an object.
func existingSettings(data []byte) (*object, error) {
	return existingSettingsLabeled(data, SettingsPath)
}

// userSettingsLabel names the user-scope settings file in RenderUser errors.
const userSettingsLabel = "user settings.json"

// existingSettingsLabeled is existingSettings with label naming the file in
// its errors.
func existingSettingsLabeled(data []byte, label string) (*object, error) {
	if data == nil {
		return &object{}, nil
	}
	v, err := decodeOrdered(data)
	if err != nil {
		return nil, fmt.Errorf("activation: %s: %w", label, err)
	}
	doc, ok := v.(*object)
	if !ok {
		return nil, fmt.Errorf("activation: %s must contain a JSON object", label)
	}
	if sub, _ := doc.get("subagents"); sub != nil {
		if _, ok := sub.(*object); !ok {
			return nil, fmt.Errorf("activation: %s subagents must be an object", label)
		}
	}
	return doc, nil
}

func route(provider, model string) string { return provider + "/" + model }

func accountProvider(slot int) string { return fmt.Sprintf("anthropic-account-%d", slot) }

// entry is a persona override: the route, plus thinking when effort is set.
func entry(provider string, b tiers.Binding) *object {
	o := &object{}
	o.set("model", route(provider, b.Model))
	if b.Effort != "" {
		o.set("thinking", b.Effort)
	}
	return o
}

func agentOverrides(personas []persona, provider string) *object {
	o := &object{}
	for _, p := range personas {
		o.set(p.name, entry(provider, p.profileBinding))
	}
	return o
}

func otherProvider(providers []string, self string) string {
	for _, pv := range providers {
		if pv != self {
			return pv
		}
	}
	return self
}

func providerTable(personas []persona, keyProvider, ownProvider, reviewProvider string) *object {
	table := &object{}
	for _, p := range personas {
		if p.role == roleReview && reviewProvider != ownProvider {
			table.set(p.name, entry(reviewProvider, p.bindings[reviewProvider]))
		} else {
			table.set(p.name, entry(keyProvider, p.bindings[ownProvider]))
		}
	}
	return table
}

// byProvider builds agentOverridesByProvider, keyed on the parent session's
// provider. When the ladder binds multiple providers, authors stay on their
// own account and reviewers route to the deterministic other provider; when
// only one provider is bound, every persona routes to that provider (and
// anthropic-account-N mirrors preserve the account slot for every persona).
func byProvider(personas []persona, providers []string) *object {
	out := &object{}
	for _, pv := range providers {
		review := otherProvider(providers, pv)
		out.set(pv, providerTable(personas, pv, pv, review))
		if pv == anthropicProvider {
			for slot := accountSlotFirst; slot <= accountSlotLast; slot++ {
				acct := accountProvider(slot)
				out.set(acct, providerTable(personas, acct, anthropicProvider, review))
			}
		}
	}
	return out
}

func reviewAgentName(provider, persona string) string {
	return "shachar-review-" + provider + "-" + persona
}

// reviewerBindings maps every review persona to its ladder-resolved binding
// on each bound provider, so the Lotan extension routes reviews without
// re-parsing the tier ladder.
func reviewerBindings(personas []persona, providers []string) *object {
	out := &object{}
	for _, p := range personas {
		if p.role != roleReview {
			continue
		}
		byProv := &object{}
		for _, pv := range providers {
			byProv.set(pv, entry(pv, p.bindings[pv]))
		}
		out.set(p.name, byProv)
	}
	return out
}

// modelScope allows each persona exactly its bound provider and anthropic
// account-slot routes, sorted.
func modelScope(personas []persona, providers []string) *object {
	agents := &object{}
	for _, p := range personas {
		routes := make([]string, 0, len(providers))
		for _, pv := range providers {
			b := p.bindings[pv]
			routes = append(routes, route(pv, b.Model))
			if pv == anthropicProvider {
				for slot := accountSlotFirst; slot <= accountSlotLast; slot++ {
					routes = append(routes, route(accountProvider(slot), b.Model))
				}
			}
		}
		sort.Strings(routes)
		routes = slices.Compact(routes)
		allow := make([]any, len(routes))
		for i, r := range routes {
			allow[i] = r
		}
		scope := &object{}
		scope.set("allow", allow)
		agents.set(p.name, scope)
	}
	// Native Pi runtime reviewer agents (shachar-review-<provider>-<persona>)
	// are registered per bound provider, so each is scoped to its own route
	// (plus anthropic account-slot mirrors).
	for _, p := range personas {
		if p.role != roleReview {
			continue
		}
		for _, pv := range providers {
			b := p.bindings[pv]
			routes := []string{route(pv, b.Model)}
			if pv == anthropicProvider {
				for slot := accountSlotFirst; slot <= accountSlotLast; slot++ {
					routes = append(routes, route(accountProvider(slot), b.Model))
				}
			}
			sort.Strings(routes)
			allow := make([]any, len(routes))
			for i, r := range routes {
				allow[i] = r
			}
			scope := &object{}
			scope.set("allow", allow)
			agents.set(reviewAgentName(pv, p.name), scope)
		}
	}
	out := &object{}
	out.set("enforce", true)
	out.set("strict", true)
	out.set("agents", agents)
	return out
}
