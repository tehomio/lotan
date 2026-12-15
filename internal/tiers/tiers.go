// Package tiers loads, validates and resolves the configurable agent tier
// ladder (contract go-tier-api of change shachar-configurable-agent-tiers).
//
// The ladder is TOML in up to four layers merged key by key, later over
// earlier: the product default DefaultPath, the user-global
// <private root>/tiers.toml, the optional committed repo override OverridePath
// and the home-local <private root>/repos/<key>/tiers.toml (LoadLayered; Load
// and Parse use the first and third only; the private root is ~/.lotan, or the
// legacy ~/.shachar). [providers.<name>] binds a provider to
// an enterprise backend (ProviderConfig); its endpoint and credential keys are
// refused in the committed layer. The persona set comes from the adapter
// manifest AdapterPath and the add-mode personas of the overlay layers. A
// persona must be assigned a tier and resolves, for every provider the ladder
// binds, to that tier's binding with the persona's effort and per-provider
// escape hatch applied.
//
// Load and Parse apply the structural validation of contract
// tier-structural-validation without calling the harness: unknown keys, a
// persona outside the persona set, an unknown tier, an effort outside the
// vocabulary, a default provider no tier binds and a missing binding are all
// refused, each error naming the file and the persona, tier or provider.
//
// Model ids are never checked here: whether a bound model exists is the
// harness catalog's question (contract harness-catalog-check), answered only by
// shachar verify and profile activation.
//
// The package must not import internal/adapters, internal/config or
// internal/scheduler; other
// packages read tier identity and bindings only through it.
package tiers

import "sort"

// AdapterPath is the adapter manifest, relative to the checkout root, whose
// persona.pi table names define the persona set. Like DefaultPath and
// AgyDefaultPath it names the .lotan/ core directory; LoadLayered reads it
// from the legacy .shachar/ instead while the core root holds only that
// directory, and refuses a core root holding both (fspath.CoreAssetPath).
const AdapterPath = ".lotan/adapters/adapter.toml"

// DefaultPath is the product default ladder layer, relative to the checkout
// root (see AdapterPath for the legacy .shachar/ lookup).
const DefaultPath = ".lotan/adapters/tiers.toml"

// OverridePath is the optional committed repo override layer, relative to the
// checkout root. It is merged over DefaultPath.
const OverridePath = ".agents/tiers.toml"

// Binding is what one provider runs for a persona or tier: the provider-local
// model id (the Pi route is <provider>/<model>) and the reasoning effort.
type Binding struct {
	Model, Effort string
}

// Persona is a persona's assigned tier and resolved bindings keyed by provider.
type Persona struct {
	Tier     string
	Bindings map[string]Binding
}

// Ladder is a loaded, validated tier ladder. Build one with Load or Parse. Its
// zero value is an empty ladder with no personas.
type Ladder struct {
	defaultProvider  string
	tiers            map[string]map[string]Binding
	providers        []string
	personas         map[string]personaEntry
	providerConfigs  map[string]ProviderConfig
	overlayRoles     map[string]string
	reviewers        map[string]bool
	agy              *agyState
	agyDefaultFamily string
	agyFamilies      []string
	agyTiers         map[string]map[string]Binding
	agyPersonas      map[string]map[string]Binding
	agyResearch      map[string]Binding
}

// personaEntry is a merged [personas.<name>] entry after validation.
type personaEntry struct {
	tier      string
	effort    string
	hasEffort bool
	hatch     map[string]Binding
}

// TierNames returns the names of the defined tiers, sorted.
func (l *Ladder) TierNames() []string { return sortedKeys(l.tiers) }

// Providers returns every provider some tier binds, sorted.
func (l *Ladder) Providers() []string { return append([]string(nil), l.providers...) }

// PersonaNames returns the sorted core and overlay persona names.
func (l *Ladder) PersonaNames() []string { return sortedKeys(l.personas) }

// OverlayRole returns the manifest role of an overlay persona. The second
// result is false for a core or unknown persona.
func (l *Ladder) OverlayRole(name string) (string, bool) {
	role, ok := l.overlayRoles[name]
	return role, ok
}

// ReviewPersonas returns the named review seats from the adapter manifest and overlay.
func (l *Ladder) ReviewPersonas() []string { return sortedKeys(l.reviewers) }

// DefaultProvider returns the provider whose binding renderers write into a
// rendered persona's frontmatter. It is the empty string when no tier is
// defined.
func (l *Ladder) DefaultProvider() string { return l.defaultProvider }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
