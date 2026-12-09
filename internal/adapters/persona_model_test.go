package adapters

import (
	"testing"
)

const settingsFixture = `{
  "defaultProvider": "anthropic",
  "defaultModel": "claude-default-x",
  "subagents": {
    "agentOverrides": {
      "mid-engineer": {"model": "anthropic/claude-mid-x"},
      "bare": {"model": "gpt-bare-1.5"},
      "empty": {"model": ""},
      "nomodel": {"effort": "high"},
      "numeric": {"model": 42},
      "object": {"model": {"id": "anthropic/x"}},
      "notobject": "anthropic/claude-mid-x",
      "spaced": {"model": "anthropic/claude mid"},
      "meta": {"model": "anthropic/claude;rm"},
      "subst": {"model": "anthropic/$(id)"},
      "twoslash": {"model": "anthropic/claude/mid"},
      "upperprovider": {"model": "Anthropic/claude-mid-x"},
      "leadingdash": {"model": "-anthropic/claude"},
      "newline": {"model": "anthropic/claude\nmid"}
    },
    "agentOverridesByProvider": {
      "anthropic": {"byprov": {"model": "anthropic/claude-byprov-x"}}
    }
  }
}`

func TestPersonaModelKnownPersona(t *testing.T) {
	for persona, want := range map[string]string{
		"mid-engineer": "anthropic/claude-mid-x",
		"bare":         "gpt-bare-1.5",
	} {
		got, ok, err := PersonaModel([]byte(settingsFixture), persona)
		if err != nil || !ok || got != want {
			t.Errorf("PersonaModel(%q) = %q, %v, %v; want %q, true, nil", persona, got, ok, err, want)
		}
	}
}

func TestPersonaModelUnresolvable(t *testing.T) {
	for _, persona := range []string{
		"unknown", "", "empty", "nomodel", "numeric", "object", "notobject",
		"byprov", "defaultModel",
	} {
		got, ok, err := PersonaModel([]byte(settingsFixture), persona)
		if err != nil || ok || got != "" {
			t.Errorf("PersonaModel(%q) = %q, %v, %v; want \"\", false, nil", persona, got, ok, err)
		}
	}
}

func TestPersonaModelValueShape(t *testing.T) {
	for _, persona := range []string{
		"spaced", "meta", "subst", "twoslash", "upperprovider", "leadingdash", "newline",
	} {
		got, ok, err := PersonaModel([]byte(settingsFixture), persona)
		if err != nil || ok || got != "" {
			t.Errorf("PersonaModel(%q) = %q, %v, %v; want \"\", false, nil", persona, got, ok, err)
		}
	}
}

func TestPersonaModelNeverReturnsDefaultModel(t *testing.T) {
	for _, doc := range []string{
		`{"defaultModel": "claude-default-x"}`,
		`{"defaultModel": "claude-default-x", "subagents": {}}`,
		`{"defaultModel": "claude-default-x", "subagents": {"agentOverrides": {}}}`,
		`{"defaultModel": "claude-default-x", "subagents": {"agentOverrides": {"mid-engineer": {}}}}`,
		`{"defaultModel": "claude-default-x", "subagents": {"agentOverridesByProvider": {"anthropic": {"mid-engineer": {"model": "anthropic/claude-x"}}}}}`,
		`{"subagents": "x"}`,
		`{"subagents": {"agentOverrides": []}}`,
		`[]`,
		`null`,
	} {
		got, ok, err := PersonaModel([]byte(doc), "mid-engineer")
		if err != nil || ok || got != "" {
			t.Errorf("PersonaModel(%s) = %q, %v, %v; want \"\", false, nil", doc, got, ok, err)
		}
	}
}

func TestPersonaModelMalformedJSON(t *testing.T) {
	for _, doc := range []string{``, `{`, `{"subagents": }`, `not json`, `{"a":1} trailing`} {
		got, ok, err := PersonaModel([]byte(doc), "mid-engineer")
		if err == nil || ok || got != "" {
			t.Errorf("PersonaModel(%q) = %q, %v, %v; want an error", doc, got, ok, err)
		}
	}
}
