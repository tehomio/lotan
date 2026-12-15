package lifecycleconfig

import (
	"fmt"
	"maps"
	"slices"
)

// Review policy defaults when no layer sets a field.
const (
	defaultStance = "pragmatic"
	defaultRounds = 1
	maxRounds     = 5
	// defaultHookTimeoutSeconds bounds a command hook that sets no timeout.
	defaultHookTimeoutSeconds = 300
)

var (
	stanceTokens = []string{"pragmatic", "enterprise", "regulated"}
	// stanceRank orders review stances from loosest (0) to strictest (2).
	stanceRank = map[string]int{"pragmatic": 0, "enterprise": 1, "regulated": 2}
	hookKinds  = []string{"command", "skill", "persona", "ask"}
	// HookStages names the hook points in the order a run reaches them.
	HookStages = []string{"pre_intake", "pre_review", "pre_pr", "pre_merge"}
)

// Review is the resolved [review] policy. Each field names the layer that set it.
type Review struct {
	Stance        Point[string]   `json:"stance"`
	Rounds        Point[int]      `json:"rounds"`
	ExtraPersonas Point[[]string] `json:"extra_personas"`
}

// Hook is one declared hook. It is only ever data here: nothing in this package
// runs a command, loads a skill, spawns a persona or asks a question.
type Hook struct {
	Kind                string   `json:"kind"`
	Source              Source   `json:"source"`
	Command             string   `json:"command,omitempty"`
	TimeoutSeconds      int      `json:"timeout_seconds,omitempty"`
	Skill               string   `json:"skill,omitempty"`
	Persona             string   `json:"persona,omitempty"`
	Prompt              string   `json:"prompt,omitempty"`
	Options             []string `json:"options,omitempty"`
	Required            bool     `json:"required"`
	ExemptFromForkLimit bool     `json:"exempt_from_fork_limit"`
}

// Hooks holds the effective hooks per stage, in layer order (core, global,
// repo, home-local) then declaration order. Stages are never nil.
type Hooks struct {
	PreIntake []Hook `json:"pre_intake"`
	PreReview []Hook `json:"pre_review"`
	PrePR     []Hook `json:"pre_pr"`
	PreMerge  []Hook `json:"pre_merge"`
}

// Stage returns the hooks of a stage named in HookStages, or nil.
func (h Hooks) Stage(name string) []Hook {
	switch name {
	case "pre_intake":
		return h.PreIntake
	case "pre_review":
		return h.PreReview
	case "pre_pr":
		return h.PrePR
	case "pre_merge":
		return h.PreMerge
	}
	return nil
}

// mergeReview takes stance and rounds from the highest-precedence layer that
// sets them and unions extra_personas across layers.
func mergeReview(layers []layer) Review {
	review := Review{
		Stance:        Point[string]{defaultStance, Core},
		Rounds:        Point[int]{defaultRounds, Core},
		ExtraPersonas: Point[[]string]{[]string{}, Core},
	}
	var global table
	for _, l := range layers {
		t := l.table.child("review")
		if l.source == Global {
			global = t
		}
		// A repository may tighten the user's review policy, never loosen it.
		if v, ok := t["stance"]; ok && (l.source != Repo || !looserStance(text(v), global)) {
			review.Stance = Point[string]{text(v), l.source}
		}
		if v, ok := t["rounds"].(int64); ok && (l.source != Repo || global["rounds"] == nil || int(v) >= integer(global["rounds"])) {
			review.Rounds = Point[int]{int(v), l.source}
		}
		if _, ok := t["extra_personas"]; ok {
			review.ExtraPersonas.Source = l.source
		}
	}
	var personas []any
	for _, l := range layers {
		personas = append(personas, l.table.child("review")["extra_personas"])
	}
	review.ExtraPersonas.Value = additive(personas...)
	return review
}

// looserStance reports whether stance is looser than the global layer's stance.
func looserStance(stance string, global table) bool {
	return global["stance"] != nil && stanceRank[stance] < stanceRank[text(global["stance"])]
}

// mergeHooks appends each layer's hooks per stage.
func mergeHooks(layers []layer) Hooks {
	stage := func(name string) []Hook {
		out := []Hook{}
		for _, l := range layers {
			for _, item := range array(l.table.child("hooks")[name]) {
				out = append(out, decodeHook(item.(map[string]any), l.source)) // validated
			}
		}
		return out
	}
	return Hooks{stage("pre_intake"), stage("pre_review"), stage("pre_pr"), stage("pre_merge")}
}

func decodeHook(t map[string]any, from Source) Hook {
	kind := text(t["kind"])
	hook := Hook{
		Kind: kind, Source: from,
		Command: text(t["command"]), Skill: text(t["skill"]),
		Persona: text(t["persona"]), Prompt: text(t["prompt"]),
		Required:            true,
		ExemptFromForkLimit: kind == "ask",
	}
	if t["options"] != nil {
		hook.Options = texts(t["options"])
	}
	if v, ok := t["required"].(bool); ok {
		hook.Required = v
	}
	if v, ok := t["exempt_from_fork_limit"].(bool); ok {
		hook.ExemptFromForkLimit = v
	}
	if kind == "command" {
		hook.TimeoutSeconds = defaultHookTimeoutSeconds
		if v, ok := t["timeout_seconds"].(int64); ok {
			hook.TimeoutSeconds = int(v)
		}
	}
	return hook
}

// kindFields lists the fields each hook kind requires and allows beyond the
// common kind, required and exempt_from_fork_limit.
var kindFields = map[string]struct{ required, optional []string }{
	"command": {[]string{"command"}, []string{"timeout_seconds"}},
	"skill":   {[]string{"skill"}, nil},
	"persona": {[]string{"persona"}, []string{"prompt"}},
	"ask":     {[]string{"prompt"}, []string{"options"}},
}

var hookFields = map[string]rule{
	"kind":    oneOf(hookKinds...),
	"command": nonEmptyString, "timeout_seconds": intRange(1, 86400),
	"skill": nonEmptyString, "persona": ownerName,
	"prompt": nonEmptyString, "options": stringsRule,
	"required": boolValue, "exempt_from_fork_limit": boolValue,
}

// hookRule validates one hook table: a known kind, only that kind's fields,
// and every field the kind requires.
func hookRule(value any, where string) error {
	t, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: expected object", where)
	}
	if err := required(t, where, "kind"); err != nil {
		return err
	}
	if err := oneOf(hookKinds...)(t["kind"], where+".kind"); err != nil {
		return err
	}
	spec := kindFields[text(t["kind"])]
	if err := required(t, where, spec.required...); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(t)) {
		check, known := hookFields[key]
		switch {
		case !known:
			return fmt.Errorf("%s: unknown key %q", where, key)
		case key != "kind" && key != "required" && key != "exempt_from_fork_limit" &&
			!slices.Contains(spec.required, key) && !slices.Contains(spec.optional, key):
			return fmt.Errorf("%s: %q does not apply to kind %q", where, key, text(t["kind"]))
		}
		if err := check(t[key], where+"."+key); err != nil {
			return err
		}
	}
	return nil
}

func boolValue(value any, where string) error {
	if _, ok := value.(bool); !ok {
		return fmt.Errorf("%s: expected boolean", where)
	}
	return nil
}

var (
	reviewRule = object(map[string]rule{
		"stance": oneOf(stanceTokens...), "rounds": intRange(1, maxRounds),
		"extra_personas": list(ownerName),
	})
	hooksRule = object(map[string]rule{
		"pre_intake": list(hookRule), "pre_review": list(hookRule),
		"pre_pr": list(hookRule), "pre_merge": list(hookRule),
	})
)
