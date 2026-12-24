package lifecycleconfig

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// Decode to raw, case-sensitive keys. Struct decoding would accept spelling
// variants and can coerce TOML values before we validate their shape.
type table map[string]any

func (t table) child(key string) table {
	v, _ := t[key].(map[string]any)
	return v
}

func text(value any) string {
	v, _ := value.(string)
	return v
}

func array(value any) []any {
	switch v := value.(type) {
	case []any:
		return v
	case []map[string]any: // TOML arrays of tables
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = item
		}
		return items
	}
	return nil
}

func integer(value any) int {
	v, _ := value.(int64)
	return int(v)
}

func texts(value any) []string {
	items := array(value)
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = text(item)
	}
	return out
}

var (
	gateTokens    = []string{"commit", "draft-pr", "ready-pr", "merged-pr"}
	handoffTokens = []string{"planning-pr", "branch", "local-copy"}
	personaName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// These rules mirror the lifecycle schema for the two declaration layers.
// Overlay registration only validates fields used by the lifecycle reader.
type rule func(value any, where string) error

var (
	stringsRule     = list(nonEmptyString)
	releaseModeRule = oneOf(releaseModeTokens...)
	gateRule        = oneOf(gateTokens...)
	handoffRule     = oneOf(handoffTokens...)

	securityFields = map[string]rule{
		"tokens": stringsRule, "prefixes": stringsRule, "suffixes": stringsRule,
		"basenames": stringsRule, "live_apply_roots": stringsRule,
	}
	declaration = object(map[string]rule{
		"quality_gates": object(map[string]rule{
			"test": nonEmptyString, "lint": nonEmptyString, "format": nonEmptyString,
		}),
		"prepare": stringValue,
		"terminal_gate": object(map[string]rule{
			"default": gateRule, "allowed": list(gateRule),
			"ready_for_review": object(map[string]rule{
				"required_checks": requiredChecks, "reviewers": stringsRule,
				"teams": stringsRule, "labels": stringsRule, "predicate": nonEmptyString,
			}),
		}),
		"handoff": object(map[string]rule{
			"default": handoffRule, "allowed": list(handoffRule),
		}),
		"release": object(map[string]rule{
			"mode":             releaseModeRule,
			"allowed":          nonEmptyList(releaseModeRule),
			"release_pr_merge": oneOf(releasePRMergeTokens...),
			"workflow_name":    nonEmptyString,
			"workflows":        nonEmptyList(nonEmptyString),
			"command":          nonEmptyString,
			"timeout_minutes":  intRange(1, 240),
			"pipeline":         releasePipelineRule,
		}),
		"deploy_adapter":   oneOf(deployDir, legacyDeployDir),
		"security_trigger": object(securityFields),
		"review":           reviewRule,
		"hooks":            hooksRule,
		"architecture":     architectureRule,
		"acceptance":       acceptanceRule,
		"spec_tests":       specTestsRule,
		"ux":               uxRule,
		"devops":           devopsRule,
		"qa":               qaRule,
		"package_owners": list(object(map[string]rule{
			"persona":       ownerName,
			"engineer_tier": oneOf("junior", "mid", "senior"),
			"paths":         emptyArray,
		}, "persona", "engineer_tier", "paths")),
	})
)

func validateCore(core table) error {
	if err := declaration(core, coreFile); err != nil {
		return err
	}
	if err := required(core, coreFile, "handoff", "package_owners", "quality_gates", "security_trigger", "terminal_gate"); err != nil {
		return err
	}
	for _, key := range []string{"test", "lint", "format"} {
		if core.child("quality_gates")[key] == nil {
			return fmt.Errorf("%s: missing quality_gates.%s", coreFile, key)
		}
	}
	for _, key := range []string{"terminal_gate", "handoff"} {
		if core.child(key)["default"] == nil {
			return fmt.Errorf("%s: missing %s.default", coreFile, key)
		}
	}
	return nil
}

func required(t table, where string, keys ...string) error {
	for _, key := range keys {
		if _, ok := t[key]; !ok {
			return fmt.Errorf("%s: missing %s", where, key)
		}
	}
	return nil
}

func object(fields map[string]rule, keys ...string) rule {
	return func(value any, where string) error {
		var t table
		switch v := value.(type) {
		case table:
			t = v
		case map[string]any:
			t = v
		default:
			return fmt.Errorf("%s: expected object", where)
		}
		if err := required(t, where, keys...); err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(t)) {
			check, ok := fields[key]
			if !ok {
				return fmt.Errorf("%s: unknown key %q", where, key)
			}
			if err := check(t[key], where+"."+key); err != nil {
				return err
			}
		}
		return nil
	}
}

func list(check rule) rule {
	return func(value any, where string) error {
		items := array(value)
		if items == nil {
			return fmt.Errorf("%s: expected array", where)
		}
		for i, item := range items {
			if err := check(item, fmt.Sprintf("%s[%d]", where, i)); err != nil {
				return err
			}
		}
		return nil
	}
}

func nonEmptyList(check rule) rule {
	each := list(check)
	return func(value any, where string) error {
		if err := each(value, where); err != nil {
			return err
		}
		if len(array(value)) == 0 {
			return fmt.Errorf("%s: expected at least one item", where)
		}
		return nil
	}
}

// intRange accepts TOML integers within [low, high].
func intRange(low, high int64) rule {
	return func(value any, where string) error {
		n, ok := value.(int64)
		if !ok {
			return fmt.Errorf("%s: expected integer", where)
		}
		if n < low || n > high {
			return fmt.Errorf("%s: must be between %d and %d", where, low, high)
		}
		return nil
	}
}

func oneOf(tokens ...string) rule {
	return func(value any, where string) error {
		if !slices.Contains(tokens, text(value)) {
			return fmt.Errorf("%s: not an allowed value", where)
		}
		return nil
	}
}

func stringValue(value any, where string) error {
	if _, ok := value.(string); !ok {
		return fmt.Errorf("%s: expected string", where)
	}
	return nil
}

func nonEmptyString(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	if text(value) == "" {
		return fmt.Errorf("%s: invalid string", where)
	}
	return nil
}

func requiredChecks(value any, where string) error {
	if text(value) != "all" && stringsRule(value, where) != nil {
		return fmt.Errorf("%s: does not match any allowed shape", where)
	}
	return nil
}

func ownerName(value any, where string) error {
	if !personaName.MatchString(text(value)) {
		return fmt.Errorf("%s: invalid persona name", where)
	}
	return nil
}

func emptyArray(value any, where string) error {
	items := array(value)
	if items == nil {
		return fmt.Errorf("%s: expected array", where)
	}
	if len(items) != 0 {
		return fmt.Errorf("%s: too many items", where)
	}
	return nil
}
