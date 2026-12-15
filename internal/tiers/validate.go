package tiers

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// nameRule is the shape of a tier or persona name.
const nameRule = "^[a-z0-9][a-z0-9-]*$"

var nameRe = regexp.MustCompile(nameRule)

// effortOrder is the closed, ordered set of efforts a ladder may bind. The
// membership map and the message text are both derived from it.
var effortOrder = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

var (
	efforts          = effortSet(effortOrder)
	effortVocabulary = strings.Join(effortOrder, "|")
)

func effortSet(order []string) map[string]bool {
	set := make(map[string]bool, len(order))
	for _, e := range order {
		set[e] = true
	}
	return set
}

// layerErr formats a refusal naming file.
func layerErr(file, format string, a ...any) error {
	return fmt.Errorf("tiers: %s: %s", file, fmt.Sprintf(format, a...))
}

func dotted(path []string) string { return strings.Join(path, ".") }

// with returns path extended by k without aliasing path's backing array.
func with(path []string, k string) []string {
	return append(append(make([]string, 0, len(path)+1), path...), k)
}

// checkLayer schema-checks one decoded layer on its own, before merging: only
// the documented keys, each of the documented type, with well-formed names and
// personas drawn from the persona set. A committed layer may not declare a
// [providers.<name>] table.
func checkLayer(file string, raw map[string]any, set map[string]struct{}, committed bool) error {
	for _, k := range sortedKeys(raw) {
		switch k {
		case "default_provider":
			if _, ok := raw[k].(string); !ok {
				return layerErr(file, "%s must be a string", k)
			}
		case "tiers":
			if err := checkTiers(file, raw[k]); err != nil {
				return err
			}
		case "personas":
			if err := checkPersonas(file, raw[k], set); err != nil {
				return err
			}
		case "providers":
			if err := checkProviders(file, raw[k], committed); err != nil {
				return err
			}
		default:
			return layerErr(file, "unknown key %q", k)
		}
	}
	return nil
}

func asTable(file string, v any, path []string) (map[string]any, error) {
	t, ok := v.(map[string]any)
	if !ok {
		return nil, layerErr(file, "%s must be a table", dotted(path))
	}
	return t, nil
}

func checkTiers(file string, v any) error {
	path := []string{"tiers"}
	tiers, err := asTable(file, v, path)
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(tiers) {
		if !nameRe.MatchString(name) {
			return layerErr(file, "tier name %q must match %s", name, nameRule)
		}
		tp := with(path, name)
		tier, err := asTable(file, tiers[name], tp)
		if err != nil {
			return err
		}
		for _, pv := range sortedKeys(tier) {
			if err := checkBindingTable(file, tier[pv], pv, with(tp, pv)); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkBindingTable checks a <provider> table holding exactly model and effort
// strings.
func checkBindingTable(file string, v any, provider string, path []string) error {
	if provider == "" {
		return layerErr(file, "provider name under %s must be non-empty", dotted(path[:len(path)-1]))
	}
	t, err := asTable(file, v, path)
	if err != nil {
		return err
	}
	for _, k := range sortedKeys(t) {
		if k != "model" && k != "effort" {
			return layerErr(file, "unknown key %q", dotted(with(path, k)))
		}
		if _, ok := t[k].(string); !ok {
			return layerErr(file, "%s must be a string", dotted(with(path, k)))
		}
	}
	return nil
}

func checkPersonas(file string, v any, set map[string]struct{}) error {
	path := []string{"personas"}
	personas, err := asTable(file, v, path)
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(personas) {
		if err := checkPersona(file, name, personas[name], path, set); err != nil {
			return err
		}
	}
	return nil
}

// checkPersona checks one [personas.<name>] entry under path.
func checkPersona(file, name string, v any, path []string, set map[string]struct{}) error {
	if !nameRe.MatchString(name) {
		return layerErr(file, "persona name %q must match %s", name, nameRule)
	}
	pp := with(path, name)
	persona, err := asTable(file, v, pp)
	if err != nil {
		return err
	}
	if _, ok := set[name]; !ok {
		return layerErr(file, "persona %q is not in the persona set", name)
	}
	for _, k := range sortedKeys(persona) {
		switch k {
		case "tier", "effort":
			if _, ok := persona[k].(string); !ok {
				return layerErr(file, "%s must be a string", dotted(with(pp, k)))
			}
		case "providers":
			if err := checkHatch(file, persona[k], with(pp, k)); err != nil {
				return err
			}
		default:
			return layerErr(file, "unknown key %q", dotted(with(pp, k)))
		}
	}
	return nil
}

// checkHatch checks a persona's [personas.<name>.providers] table at path.
func checkHatch(file string, v any, path []string) error {
	hatch, err := asTable(file, v, path)
	if err != nil {
		return err
	}
	for _, pv := range sortedKeys(hatch) {
		if err := checkBindingTable(file, hatch[pv], pv, with(path, pv)); err != nil {
			return err
		}
	}
	return nil
}

// rawBinding is a merged model/effort pair before the presence checks.
type rawBinding struct {
	model, effort       string
	hasModel, hasEffort bool
}

// rawPersona is a merged [personas.<name>] entry before the presence checks.
type rawPersona struct {
	tier, effort       string
	hasTier, hasEffort bool
	hatch              map[string]rawBinding
}

// merged is the key-by-key merge of the layers with, for every dotted path a
// layer set, the file that last set it.
type merged struct {
	tree map[string]any
	prov map[string]string

	defaultProvider string
	tiers           map[string]map[string]rawBinding
	personas        map[string]rawPersona
	providerConfigs map[string]ProviderConfig
}

func newMerged() *merged {
	return &merged{tree: map[string]any{}, prov: map[string]string{}}
}

// provKeySep joins a path into a provenance key; no name can contain it.
const provKeySep = "\x00"

func provKey(path []string) string { return strings.Join(path, provKeySep) }

// merge folds one schema-checked layer over the tree: a table merges
// recursively, a scalar replaces.
func (m *merged) merge(file string, layer map[string]any) {
	m.mergeInto(file, m.tree, layer, nil)
}

func (m *merged) mergeInto(file string, dst, src map[string]any, path []string) {
	for k, v := range src {
		p := with(path, k)
		m.prov[provKey(p)] = file
		if st, ok := v.(map[string]any); ok {
			dt, ok := dst[k].(map[string]any)
			if !ok {
				dt = map[string]any{}
				dst[k] = dt
			}
			m.mergeInto(file, dt, st, p)
			continue
		}
		dst[k] = v
	}
}

// file returns the file that last set path or any key under it, DefaultPath
// when no layer did.
func (m *merged) file(path ...string) string {
	if f, ok := m.prov[provKey(path)]; ok {
		return f
	}
	return DefaultPath
}

func tableOf(v any) map[string]any {
	t, _ := v.(map[string]any)
	return t
}

func bindingOf(t map[string]any) rawBinding {
	var b rawBinding
	b.model, b.hasModel = t["model"].(string)
	b.effort, b.hasEffort = t["effort"].(string)
	return b
}

func bindingsOf(t map[string]any) map[string]rawBinding {
	out := make(map[string]rawBinding, len(t))
	for pv, v := range t {
		out[pv] = bindingOf(tableOf(v))
	}
	return out
}

// extract reads the schema-checked merged tree into typed form.
func (m *merged) extract() {
	m.defaultProvider, _ = m.tree["default_provider"].(string)
	m.tiers = map[string]map[string]rawBinding{}
	for name, v := range tableOf(m.tree["tiers"]) {
		m.tiers[name] = bindingsOf(tableOf(v))
	}
	m.personas = map[string]rawPersona{}
	for name, v := range tableOf(m.tree["personas"]) {
		t := tableOf(v)
		var p rawPersona
		p.tier, p.hasTier = t["tier"].(string)
		p.effort, p.hasEffort = t["effort"].(string)
		p.hatch = bindingsOf(tableOf(t["providers"]))
		m.personas[name] = p
	}
	m.providerConfigs = map[string]ProviderConfig{}
	for name, v := range tableOf(m.tree["providers"]) {
		m.providerConfigs[name] = providerConfigOf(tableOf(v))
	}
}

// providerSet returns every provider some merged tier binds, sorted.
func (m *merged) providerSet() []string {
	seen := map[string]bool{}
	for _, t := range m.tiers {
		for pv := range t {
			seen[pv] = true
		}
	}
	out := make([]string, 0, len(seen))
	for pv := range seen {
		out = append(out, pv)
	}
	sort.Strings(out)
	return out
}

func (b rawBinding) complete() bool { return b.hasModel && b.model != "" && b.hasEffort }

// check runs the merged checks a to e in order, each over sorted tiers,
// personas and providers, and returns the first failure.
func (m *merged) check() error {
	m.extract()
	tierNames, personaNames := sortedKeys(m.tiers), sortedKeys(m.personas)
	providers := m.providerSet()
	for _, step := range []func() error{
		func() error { return m.checkBindingsComplete(tierNames, personaNames) },
		func() error { return m.checkEfforts(tierNames, personaNames) },
		func() error { return m.checkPersonaTiers(personaNames) },
		func() error { return m.checkDefaultProvider(providers) },
		func() error { return m.checkCoverage(personaNames, providers) },
		m.checkProviderConfigs,
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// checkBindingsComplete is check a: every tier binding and escape hatch has a
// model and an effort.
func (m *merged) checkBindingsComplete(tierNames, personaNames []string) error {
	for _, t := range tierNames {
		for _, pv := range sortedKeys(m.tiers[t]) {
			if !m.tiers[t][pv].complete() {
				return layerErr(m.file("tiers", t, pv), "tier %q provider %q needs model and effort", t, pv)
			}
		}
	}
	for _, p := range personaNames {
		for _, pv := range sortedKeys(m.personas[p].hatch) {
			if !m.personas[p].hatch[pv].complete() {
				return layerErr(m.file("personas", p, "providers", pv), "persona %q provider %q needs model and effort", p, pv)
			}
		}
	}
	return nil
}

// checkEfforts is check b: every effort is in the vocabulary.
func (m *merged) checkEfforts(tierNames, personaNames []string) error {
	for _, t := range tierNames {
		for _, pv := range sortedKeys(m.tiers[t]) {
			if e := m.tiers[t][pv].effort; !efforts[e] {
				return layerErr(m.file("tiers", t, pv, "effort"), "effort %q outside %s (tier %q, provider %q)", e, effortVocabulary, t, pv)
			}
		}
	}
	for _, p := range personaNames {
		if pe := m.personas[p]; pe.hasEffort && !efforts[pe.effort] {
			return layerErr(m.file("personas", p, "effort"), "effort %q outside %s (persona %q)", pe.effort, effortVocabulary, p)
		}
	}
	for _, p := range personaNames {
		for _, pv := range sortedKeys(m.personas[p].hatch) {
			if e := m.personas[p].hatch[pv].effort; !efforts[e] {
				return layerErr(m.file("personas", p, "providers", pv, "effort"), "effort %q outside %s (persona %q, provider %q)", e, effortVocabulary, p, pv)
			}
		}
	}
	return nil
}

// checkPersonaTiers is check c: every persona entry names a defined tier.
func (m *merged) checkPersonaTiers(personaNames []string) error {
	for _, p := range personaNames {
		pe := m.personas[p]
		if !pe.hasTier {
			return layerErr(m.file("personas", p), "persona %q has no tier", p)
		}
		if _, ok := m.tiers[pe.tier]; !ok {
			return layerErr(m.file("personas", p), "persona %q names tier %q, which no layer defines", p, pe.tier)
		}
	}
	return nil
}

// checkDefaultProvider is check d: the default provider is bound by some tier.
func (m *merged) checkDefaultProvider(providers []string) error {
	if len(m.tiers) == 0 {
		return nil
	}
	i := sort.SearchStrings(providers, m.defaultProvider)
	if i == len(providers) || providers[i] != m.defaultProvider {
		return layerErr(m.file("default_provider"), "default_provider %q is bound by no tier", m.defaultProvider)
	}
	return nil
}

// checkCoverage is check e: every persona is bound on every provider of the
// ladder, by its tier or its escape hatch.
func (m *merged) checkCoverage(personaNames, providers []string) error {
	for _, p := range personaNames {
		pe := m.personas[p]
		for _, pv := range providers {
			_, byTier := m.tiers[pe.tier][pv]
			_, byHatch := pe.hatch[pv]
			if !byTier && !byHatch {
				return layerErr(m.file("personas", p), "persona %q (tier %q) has no binding for provider %q", p, pe.tier, pv)
			}
		}
	}
	return nil
}

// fill copies the checked merge into l.
func (m *merged) fill(l *Ladder) {
	l.tiers = make(map[string]map[string]Binding, len(m.tiers))
	for t, bs := range m.tiers {
		l.tiers[t] = make(map[string]Binding, len(bs))
		for pv, b := range bs {
			l.tiers[t][pv] = Binding{Model: b.model, Effort: b.effort}
		}
	}
	l.providers = m.providerSet()
	if len(m.tiers) > 0 {
		l.defaultProvider = m.defaultProvider
	}
	l.providerConfigs = m.providerConfigs
	l.personas = make(map[string]personaEntry, len(m.personas))
	for name, pe := range m.personas {
		e := personaEntry{tier: pe.tier, effort: pe.effort, hasEffort: pe.hasEffort, hatch: make(map[string]Binding, len(pe.hatch))}
		for pv, b := range pe.hatch {
			e.hatch[pv] = Binding{Model: b.model, Effort: b.effort}
		}
		l.personas[name] = e
	}
}
