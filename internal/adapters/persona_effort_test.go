package adapters

import (
	"testing"
)

const effortFixture = `{
  "defaultThinkingLevel": "xhigh",
  "subagents": {
    "agentOverrides": {
      "mid": {"model": "anthropic/x", "thinking": "high"},
      "off": {"thinking": "off"},
      "max": {"thinking": "max"},
      "nothinking": {"model": "anthropic/x"},
      "empty": {"thinking": ""},
      "numeric": {"thinking": 3},
      "object": {"thinking": {"level": "high"}},
      "unknown": {"thinking": "ultra"},
      "upper": {"thinking": "High"},
      "spaced": {"thinking": "high "},
      "injected": {"thinking": "high; rm"},
      "notobject": "high"
    },
    "agentOverridesByProvider": {
      "anthropic": {"byprov": {"thinking": "low"}}
    }
  }
}`

func TestPersonaEffortResolves(t *testing.T) {
	for persona, want := range map[string]string{"mid": "high", "off": "off", "max": "max"} {
		got, ok, err := PersonaEffort([]byte(effortFixture), persona)
		if err != nil || !ok || got != want {
			t.Errorf("PersonaEffort(%q) = %q, %v, %v; want %q", persona, got, ok, err, want)
		}
	}
}

func TestPersonaEffortUnresolved(t *testing.T) {
	for _, persona := range []string{
		"absent", "nothinking", "empty", "numeric", "object", "unknown",
		"upper", "spaced", "injected", "notobject", "byprov",
	} {
		got, ok, err := PersonaEffort([]byte(effortFixture), persona)
		if err != nil || ok || got != "" {
			t.Errorf("PersonaEffort(%q) = %q, %v, %v; want unresolved, nil error", persona, got, ok, err)
		}
	}
	for _, doc := range []string{`{"subagents": []}`, `{"subagents": {"agentOverrides": 1}}`, `[]`, `null`} {
		if got, ok, err := PersonaEffort([]byte(doc), "mid"); err != nil || ok || got != "" {
			t.Errorf("PersonaEffort(%s) = %q, %v, %v; want unresolved", doc, got, ok, err)
		}
	}
}

func TestPersonaEffortMalformedJSON(t *testing.T) {
	for _, doc := range []string{``, `{`, `not json`} {
		if got, ok, err := PersonaEffort([]byte(doc), "mid"); err == nil || ok || got != "" {
			t.Errorf("PersonaEffort(%q) = %q, %v, %v; want an error", doc, got, ok, err)
		}
	}
}
