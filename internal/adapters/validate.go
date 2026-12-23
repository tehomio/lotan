package adapters

import (
	"fmt"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// diff returns the sorted keys of want missing from m and the sorted keys of m not in want.
func diff(m table, want []string) (missing, extra []string) {
	w := map[string]bool{}
	for _, k := range want {
		w[k] = true
		if _, ok := m[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range m {
		if !w[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

func validateTargets(cfg table) (map[string]string, error) {
	targets, ok := cfg["targets"].(table)
	if !ok || targets[targetPi] == nil || len(targets) > 2 || (len(targets) == 2 && targets["agy"] == nil) {
		return nil, fmt.Errorf("adapters: adapter.toml must declare the Pi target and optional agy target")
	}
	pi, ok := targets[targetPi].(table)
	if missing, extra := diff(pi, kinds); !ok || len(missing)+len(extra) > 0 {
		return nil, fmt.Errorf("adapters: adapter.toml Pi target must declare exactly these kinds: %v", kinds)
	}
	patterns := map[string]string{}
	for _, k := range kinds {
		p, ok := pi[k].(string)
		if !ok || p == "" {
			return nil, fmt.Errorf("adapters: adapter output pattern for %q must be a non-empty string", k)
		}
		if err := checkPattern(k, p); err != nil {
			return nil, err
		}
		patterns[k] = p
	}
	if raw, present := targets["agy"]; present {
		agy, ok := raw.(table)
		if !ok || len(agy) != 1 {
			return nil, fmt.Errorf("adapters: agy target must declare only personas")
		}
		p, ok := agy["personas"].(string)
		if !ok || p == "" {
			return nil, fmt.Errorf("adapters: agy personas pattern must be a non-empty string")
		}
		if err := checkPattern("agy personas", p); err != nil {
			return nil, err
		}
		patterns["agy"] = p
	}
	return patterns, nil
}

func checkPattern(kind, p string) error {
	if strings.Count(p, "{name}") != 1 || strings.ContainsAny(strings.Replace(p, "{name}", "", 1), "{}") {
		return fmt.Errorf("adapters: adapter output pattern for %q must contain exactly one plain {name}: %q", kind, p)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("adapters: adapter output pattern for %q must remain repository-relative: %q", kind, p)
	}
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return fmt.Errorf("adapters: adapter output pattern for %q must remain repository-relative: %q", kind, p)
		}
	}
	return nil
}

func validatePersonas(cfg table, md toml.MetaData, personas []string) (map[string]string, map[string]binding, error) {
	descs, err := validateDescriptions(cfg, personas)
	if err != nil {
		return nil, nil, err
	}
	if err := validateRoles(cfg, personas); err != nil {
		return nil, nil, err
	}
	if _, err := validateReviewShell(cfg, personas); err != nil {
		return nil, nil, err
	}
	bindings := map[string]binding{}
	raw, err := subTable(cfg, "persona", "adapter.toml persona bindings must be a table")
	if err != nil {
		return nil, nil, err
	}
	if missing, extra := diff(raw, []string{targetPi}); len(missing)+len(extra) > 0 {
		return nil, nil, fmt.Errorf("adapters: persona binding targets differ from configured targets: missing %v, extra %v", missing, extra)
	}
	pi, ok := raw[targetPi].(table)
	if !ok {
		return nil, nil, fmt.Errorf("adapters: adapter.toml persona bindings for target %q must be a table", targetPi)
	}
	if missing, extra := diff(pi, personas); len(missing)+len(extra) > 0 {
		return nil, nil, fmt.Errorf("adapters: persona bindings for target %q differ from sources: missing %v, extra %v", targetPi, missing, extra)
	}
	for _, name := range personas {
		b, ok := pi[name].(table)
		if !ok {
			return nil, nil, fmt.Errorf("adapters: adapter.toml persona binding for %q on target %q must be a table", name, targetPi)
		}
		if err := checkBinding(name, b); err != nil {
			return nil, nil, err
		}
		bindings[name] = binding{keys: orderedKeys(md, name), vals: b}
	}
	return descs, bindings, nil
}

// validateOrchestratorFloor applies the orchestrator floor (see
// OrchestratorFloor) to the default-provider bindings, only to build-orchestrator and only
// when it is bound. A mechanical persona with no binding is a
// refusal, as in OrchestratorFloor.
func validateOrchestratorFloor(bindings map[string]binding) error {
	if _, bound := bindings[orchestratorPersona]; !bound {
		return nil
	}
	return floor(orchestratorPersona, fmt.Sprintf("target %q", targetPi), func(p string) (string, bool) {
		b, ok := bindings[p]
		return b.route, ok
	})
}

func subTable(cfg table, key, msg string) (table, error) {
	v, present := cfg[key]
	if !present {
		return table{}, nil
	}
	t, ok := v.(table)
	if !ok {
		return nil, fmt.Errorf("adapters: %s", msg)
	}
	return t, nil
}

func validateDescriptions(cfg table, personas []string) (map[string]string, error) {
	raw, err := subTable(cfg, "descriptions", "adapter.toml descriptions must be a table")
	if err != nil {
		return nil, err
	}
	descs := map[string]string{}
	for _, p := range personas {
		s, ok := raw[p].(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("adapters: missing description for persona %q", p)
		}
		descs[p] = s
	}
	if _, extra := diff(raw, personas); len(extra) > 0 {
		return nil, fmt.Errorf("adapters: descriptions for unknown personas: %v", extra)
	}
	return descs, nil
}

// roleValues are the values a [roles] entry may take.
var roleValues = map[string]bool{"author": true, "review": true}

// validateRoles checks the optional top-level [roles] table: when present it maps every persona to author or review. Activation reads it; Render never emits it.
func validateRoles(cfg table, personas []string) error {
	v, present := cfg["roles"]
	if !present {
		return nil
	}
	raw, ok := v.(table)
	if !ok {
		return fmt.Errorf("adapters: adapter.toml roles must be a table")
	}
	for _, p := range personas {
		r, ok := raw[p]
		if !ok {
			return fmt.Errorf("adapters: missing role for persona %q", p)
		}
		s, ok := r.(string)
		if !ok || !roleValues[s] {
			return fmt.Errorf("adapters: role for persona %q must be author or review, got %v", p, r)
		}
	}
	if _, extra := diff(raw, personas); len(extra) > 0 {
		return fmt.Errorf("adapters: roles for unknown personas: %v", extra)
	}
	return nil
}

// validateReviewShell checks the optional top-level review_shell allowlist:
// when present it must be an array of distinct, known review personas.
func validateReviewShell(cfg table, personas []string) (map[string]bool, error) {
	out := map[string]bool{}
	v, present := cfg["review_shell"]
	if !present {
		return out, nil
	}
	items, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("adapters: adapter.toml review_shell must be an array of persona names")
	}
	known := make(map[string]bool, len(personas))
	for _, p := range personas {
		known[p] = true
	}
	roles, _ := cfg["roles"].(table)
	for _, item := range items {
		name, ok := item.(string)
		if !ok || name == "" {
			return nil, fmt.Errorf("adapters: adapter.toml review_shell entries must be non-empty strings")
		}
		if !known[name] {
			return nil, fmt.Errorf("adapters: review_shell references unknown persona %q", name)
		}
		if out[name] {
			return nil, fmt.Errorf("adapters: review_shell lists duplicate persona %q", name)
		}
		role, _ := roles[name].(string)
		if role != "review" {
			return nil, fmt.Errorf("adapters: review_shell persona %q must have role \"review\", got %q", name, role)
		}
		out[name] = true
	}
	return out, nil
}

func isManifestBindingKey(k string) bool { return k == "model" || k == "effort" }

func checkBinding(name string, b table) error {
	var bad []string
	for k, v := range b {
		if isManifestBindingKey(k) {
			continue
		}
		if s, ok := v.(string); !ok || s == "" {
			bad = append(bad, k)
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("adapters: persona metadata for %q on target %q must be non-empty strings: %v", name, targetPi, bad)
	}
	return checkMetadataKeys(name, b)
}

// checkMetadataKeys refuses any metadata key outside metadataKeyPattern: keys
// are interpolated unescaped into adapter frontmatter.
func checkMetadataKeys(name string, b table) error {
	var badKeys []string
	for k := range b {
		if !metadataKeyRE.MatchString(k) {
			badKeys = append(badKeys, k)
		}
	}
	if len(badKeys) > 0 {
		sort.Strings(badKeys)
		return fmt.Errorf("adapters: persona metadata keys for %q on target %q must match %s: %q", name, targetPi, metadataKeyPattern, badKeys)
	}
	return nil
}
