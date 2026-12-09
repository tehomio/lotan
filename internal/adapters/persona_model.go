package adapters

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// routeRe admits a provider-qualified model route (provider/model) or a bare
// model id. Neither form admits whitespace, a shell metacharacter or a second
// slash, so a resolved value is safe to substitute into a command template.
var routeRe = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._-]*|[A-Za-z0-9][A-Za-z0-9._-]*)$`)

func routeShaped(s string) bool { return routeRe.MatchString(s) }

// PersonaModel resolves persona to the model bound to it in the activated
// harness settings content settingsJSON, reading only
// subagents.agentOverrides.<persona>.model. It is pure: it reads only the
// bytes it is given and touches no filesystem.
//
// A missing persona, a missing, empty or non-string model, a value of the
// wrong JSON shape anywhere on that path, or a model that is not route-shaped
// (provider/model or a bare model id) returns ok=false and a nil error.
// Malformed JSON returns an error. The settings' defaultModel and
// subagents.agentOverridesByProvider are never consulted, so an unbound
// persona never silently inherits a session-wide model. PersonaModelFor is
// the provider-aware variant that does consult the provider table.
func PersonaModel(settingsJSON []byte, persona string) (model string, ok bool, err error) {
	var doc any
	if err := json.Unmarshal(settingsJSON, &doc); err != nil {
		return "", false, fmt.Errorf("adapters: harness settings are not valid JSON: %w", err)
	}
	v, found := lookup(doc, "subagents", "agentOverrides", persona, "model")
	if !found {
		return "", false, nil
	}
	s, isString := v.(string)
	if !isString || !routeShaped(s) {
		return "", false, nil
	}
	return s, true, nil
}

// PersonaModelFor resolves persona's model for the pi provider provider, as
// pi-subagents does once it has selected a provider: the persona entry at
// subagents.agentOverrides.<persona> is overlaid, key by key, with the entry
// at subagents.agentOverridesByProvider.<provider>.<persona>, and the model
// is read from the merged entry. A provider key wins over the base key, and a
// provider entry that carries a bad model does not fall back to the base
// model: it returns ok=false. An empty provider skips the table and behaves
// exactly like PersonaModel. The error and ok=false cases are those of
// PersonaModel.
func PersonaModelFor(settingsJSON []byte, provider, persona string) (model string, ok bool, err error) {
	doc, err := decodeSettings(settingsJSON)
	if err != nil {
		return "", false, err
	}
	v, found := mergedEntry(doc, provider, persona)["model"]
	if !found {
		return "", false, nil
	}
	s, isString := v.(string)
	if !isString || !routeShaped(s) {
		return "", false, nil
	}
	return s, true, nil
}

// decodeSettings parses harness settings content, wrapping a parse failure
// with the error text PersonaModel and PersonaEffort return.
func decodeSettings(settingsJSON []byte) (any, error) {
	var doc any
	if err := json.Unmarshal(settingsJSON, &doc); err != nil {
		return nil, fmt.Errorf("adapters: harness settings are not valid JSON: %w", err)
	}
	return doc, nil
}

// mergedEntry returns persona's entry as pi-subagents sees it for provider:
// a fresh map holding the keys of the object at
// subagents.agentOverrides.<persona>, overlaid key by key with the keys of the
// object at subagents.agentOverridesByProvider.<provider>.<persona>. The
// merge is shallow, and a provider key wins. A part that is missing or is not
// a JSON object contributes no keys. An empty provider consults no table.
func mergedEntry(doc any, provider, persona string) map[string]any {
	merged := map[string]any{}
	if base, found := lookup(doc, "subagents", "agentOverrides", persona); found {
		if obj, isObj := base.(map[string]any); isObj {
			for k, v := range obj {
				merged[k] = v
			}
		}
	}
	if provider == "" {
		return merged
	}
	if over, found := lookup(doc, "subagents", "agentOverridesByProvider", provider, persona); found {
		if obj, isObj := over.(map[string]any); isObj {
			for k, v := range obj {
				merged[k] = v
			}
		}
	}
	return merged
}

// lookup walks doc through nested JSON objects by key, reporting whether
// every step found an object holding the next key.
func lookup(doc any, keys ...string) (any, bool) {
	for _, k := range keys {
		obj, isObj := doc.(map[string]any)
		if !isObj {
			return nil, false
		}
		next, has := obj[k]
		if !has {
			return nil, false
		}
		doc = next
	}
	return doc, true
}

// thinkingLevels is the pi --thinking level set. A resolved effort is one of
// these literals, so it is argv-safe.
var thinkingLevels = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true,
}

// PersonaEffort resolves persona to the reasoning effort bound to it in the
// activated harness settings content settingsJSON, reading only
// subagents.agentOverrides.<persona>.thinking (the entry PersonaModel reads).
// It is pure: it reads only the bytes it is given.
//
// A missing persona, a missing, empty or non-string thinking value, a value of
// the wrong JSON shape anywhere on that path, or a value outside the pi
// --thinking level set (off|minimal|low|medium|high|xhigh|max) returns
// ok=false and a nil error. Malformed JSON returns an error. The value is
// returned verbatim: no normalisation and no default, and
// subagents.agentOverridesByProvider, defaultModel and defaultThinkingLevel
// are never consulted. PersonaEffortFor is the provider-aware variant that
// does consult the provider table.
func PersonaEffort(settingsJSON []byte, persona string) (effort string, ok bool, err error) {
	var doc any
	if err := json.Unmarshal(settingsJSON, &doc); err != nil {
		return "", false, fmt.Errorf("adapters: harness settings are not valid JSON: %w", err)
	}
	v, found := lookup(doc, "subagents", "agentOverrides", persona, "thinking")
	if !found {
		return "", false, nil
	}
	s, isString := v.(string)
	if !isString || !thinkingLevels[s] {
		return "", false, nil
	}
	return s, true, nil
}

// PersonaEffortFor resolves persona's reasoning effort for the pi provider
// provider: the thinking value of the entry mergedEntry builds for it, read
// from the merged entry with the same rules as PersonaEffort (the value is
// returned verbatim and must be a pi --thinking level). A provider entry that
// carries a bad thinking value does not fall back to the base value. An empty
// provider behaves exactly like PersonaEffort.
func PersonaEffortFor(settingsJSON []byte, provider, persona string) (effort string, ok bool, err error) {
	doc, err := decodeSettings(settingsJSON)
	if err != nil {
		return "", false, err
	}
	v, found := mergedEntry(doc, provider, persona)["thinking"]
	if !found {
		return "", false, nil
	}
	s, isString := v.(string)
	if !isString || !thinkingLevels[s] {
		return "", false, nil
	}
	return s, true, nil
}
