// Arm selectors match observed run and fingerprint fields.

package baseline

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/runrecord"
)

// Selector is a conjunction of run terms and, when present, persona terms
// that one observed persona row must satisfy together. Its zero value is all.
type Selector struct {
	run, persona []selectorTerm
}

type selectorTerm struct{ key, value string }

const selectorKeys = "fingerprint, shachar_version, harness, persona, provider, model, effort, tier, origin, controlled, derived"

// ParseSelector parses all or comma-separated key=value terms.
func ParseSelector(s string) (Selector, error) {
	if strings.TrimSpace(s) == "all" {
		return Selector{}, nil
	}
	var out Selector
	for _, raw := range strings.Split(s, ",") {
		key, value, _ := strings.Cut(raw, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if value == "" {
			return Selector{}, fmt.Errorf("baseline: missing value in selector term %q (valid keys: %s)", raw, selectorKeys)
		}
		term := selectorTerm{key, value}
		switch key {
		case "persona", "provider", "model", "effort", "tier":
			out.persona = append(out.persona, term)
			continue
		case "fingerprint", "shachar_version", "harness":
		case "origin":
			if value != runrecord.OriginScheduler && value != runrecord.OriginManual {
				return Selector{}, fmt.Errorf("baseline: origin must be scheduler or manual, got %q", value)
			}
		case "controlled", "derived":
			if value != "true" && value != "false" {
				return Selector{}, fmt.Errorf("baseline: %s must be true or false, got %q", key, value)
			}
		default:
			return Selector{}, fmt.Errorf("baseline: unknown selector key %q (valid keys: %s)", key, selectorKeys)
		}
		out.run = append(out.run, term)
	}
	return out, nil
}

func (s Selector) matches(r runrecord.Record) bool {
	for _, term := range s.run {
		if !term.matchesRun(&r) {
			return false
		}
	}
	if len(s.persona) == 0 {
		return true
	}
	for _, row := range r.Fingerprint.Personas {
		if s.matchesPersona(row) {
			return true
		}
	}
	return false
}

func (term selectorTerm) matchesRun(r *runrecord.Record) bool {
	var value string
	switch term.key {
	case "fingerprint":
		return strings.HasPrefix(r.Fingerprint.Composite, term.value) || strings.HasPrefix(r.Fingerprint.Composite12, term.value)
	case "shachar_version":
		if r.Fingerprint.ShacharVersion != nil {
			value = *r.Fingerprint.ShacharVersion
		}
	case "harness":
		if r.Fingerprint.Harness != nil {
			value = r.Fingerprint.Harness.Name
		}
	case "origin":
		value = r.Origin
	case "controlled":
		value = strconv.FormatBool(r.Controlled)
	case "derived":
		value = strconv.FormatBool(r.Derived)
	}
	return value == term.value
}

func (s Selector) matchesPersona(row runrecord.PersonaRow) bool {
	for _, term := range s.persona {
		var value string
		switch term.key {
		case "persona":
			value = row.Persona
		case "provider":
			value = row.Provider
		case "model":
			value = row.Model
		case "effort":
			value = row.Effort
		case "tier":
			value = row.Tier
		}
		if value != term.value {
			return false
		}
	}
	return true
}
