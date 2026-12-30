package config

import (
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker research persona key
func TestResearchPersonaDefaultAndLayer(t *testing.T) {
	isolateEnv(t)
	if got := mustLoad(t, unrelatedCommitted).Worker.ResearchPersona; got != "architect" {
		t.Fatalf("default ResearchPersona = %q, want architect", got)
	}
	body := "[worker]\nresearch_persona = \"principal-architect\"\n"
	if got := mustLoad(t, body).Worker.ResearchPersona; got != "principal-architect" {
		t.Fatalf("layer ResearchPersona = %q, want principal-architect", got)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker research persona key
func TestResearchPersonaInvalidRefusedNamingKeyAndLayer(t *testing.T) {
	for name, value := range map[string]string{
		"empty":    "",
		"model-id": "google-ai-ultra/gemini-4-neon",
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			body := "[worker]\nresearch_persona = \"" + value + "\"\n"
			root, _ := writeLayers(t, unrelatedCommitted, body, "")
			_, err := Load(root, "")
			requireRefusalNaming(t, body, err, "worker.research_persona", homeLayerPath(t, root))
		})
	}
}

// The legacy usage.auth_key path names usage.auth_key and the layer that set
// it, not usage.auth_keys.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Fleet providers are bound by the tier ladder
// @spec-drift-reviewed: lotan-3ou1
func TestRetiredAntigravityGeminiAuthKeyIsRefusedWithMigration(t *testing.T) {
	isolateEnv(t)
	body := "[usage]\nauth_key = \"antigravity-gemini\"\n"
	root, _ := writeLayers(t, "", body, "")
	_, err := Load(root, "")
	requireRefusalNaming(t, body, err, "usage.auth_key", homeLayerPath(t, root), `"antigravity-gemini"`, `"google-ai-ultra"`)
	if err != nil && strings.Contains(err.Error(), "usage.auth_keys") {
		t.Errorf("error %q names usage.auth_keys, want usage.auth_key", err)
	}
}
