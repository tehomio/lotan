package config

import (
	"errors"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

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

func TestResearchPersonaInvalidRefusedNamingKeyAndLayer(t *testing.T) {
	for name, value := range map[string]string{
		"empty":      "",
		"uppercase":  "Architect",
		"model-id":   "google-ai-ultra/gemini-4-neon",
		"underscore": "plan_architect",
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

// {model} and {effort} are Research command placeholders: the harness
// executable check accepts them in arguments.
func TestResearchCommandAcceptsModelAndEffortPlaceholders(t *testing.T) {
	isolateEnv(t)
	body := "[worker]\nresearch_command = [\"pi\", \"--model\", \"{model}\", \"--thinking\", \"{effort}\", \"/research {bead}\"]\n"
	root, _ := writeLayers(t, "", body, "")
	cfg, err := Load(root, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := cfg.RequireResearchCommand(); err != nil {
		t.Fatalf("RequireResearchCommand: %v", err)
	}
}

func TestRetiredAntigravityGeminiAuthKeyIsRefusedWithMigration(t *testing.T) {
	for name, body := range map[string]string{
		"auth_keys": "[usage]\nauth_keys = [\"anthropic\", \"antigravity-gemini\"]\n",
		"auth_key":  "[usage]\nauth_key = \"antigravity-gemini\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			root, _ := writeLayers(t, "", body, "")
			_, err := Load(root, "")
			requireRefusalNaming(t, body, err, `"antigravity-gemini"`, `"google-ai-ultra"`)
			if !errors.Is(err, errs.ErrConfig) {
				t.Fatalf("not a config error: %v", err)
			}
		})
	}
}
