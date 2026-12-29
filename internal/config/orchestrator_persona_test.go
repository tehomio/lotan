package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

// unrelatedCommitted is a valid committed layer that says nothing about
// orchestrator_persona.
const unrelatedCommitted = "[stall]\ngrace_seconds = 7\n"

func personaBody(value string) string {
	return "[worker]\norchestrator_persona = \"" + value + "\"\n"
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker orchestrator persona key
func TestOrchestratorPersonaDefault(t *testing.T) {
	isolateEnv(t)
	if got := DefaultWorker().OrchestratorPersona; got != "build-orchestrator" {
		t.Fatalf("DefaultWorker().OrchestratorPersona = %q, want build-orchestrator", got)
	}
	cfg, err := Load(newRepo(t), "")
	if err != nil {
		t.Fatalf("Load with no layer: %v", err)
	}
	if got := cfg.Worker.OrchestratorPersona; got != "build-orchestrator" {
		t.Fatalf("no-layer OrchestratorPersona = %q, want build-orchestrator", got)
	}
	if got := mustLoad(t, unrelatedCommitted).Worker.OrchestratorPersona; got != "build-orchestrator" {
		t.Fatalf("unrelated-layer OrchestratorPersona = %q, want build-orchestrator", got)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker orchestrator persona key
func TestOrchestratorPersonaLayersMerge(t *testing.T) {
	for _, tc := range []struct {
		name, committed, local, explicit, want string
		grace                                  int
	}{
		{"committed only", personaBody("senior-engineer"), "", "", "senior-engineer", 900},
		{"local over committed", personaBody("senior-engineer"), personaBody("junior-engineer"), "", "junior-engineer", 900},
		{"unrelated local keeps committed", personaBody("senior-engineer"), unrelatedCommitted, "", "senior-engineer", 7},
		{"valid local fixes bad committed", personaBody("Bad/Value"), personaBody("build-orchestrator"), "", "build-orchestrator", 900},
		{"explicit over local", "", personaBody("b2"), personaBody("a1"), "a1", 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			root, explicit := writeLayers(t, tc.committed, tc.local, tc.explicit)
			cfg, err := Load(root, explicit)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Worker.OrchestratorPersona; got != tc.want {
				t.Errorf("OrchestratorPersona = %q, want %q", got, tc.want)
			}
			if got := int(cfg.Stall.GraceSeconds); got != tc.grace {
				t.Errorf("Stall.GraceSeconds = %d, want %d", got, tc.grace)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker orchestrator persona key
func TestOrchestratorPersonaInvalidRefusedNamingKeyAndLayer(t *testing.T) {
	for _, tc := range []struct {
		name, tomlValue, raw string
		control              bool
	}{
		{"empty", `""`, "", false},
		{"uppercase", `"Mid-Engineer"`, "Mid-Engineer", false},
		{"model-id", `"vendor/model-1"`, "vendor/model-1", false},
		{"lead-dash", `"-mid"`, "-mid", false},
		{"space", `"mid engineer"`, "mid engineer", false},
		{"underscore", `"mid_engineer"`, "mid_engineer", false},
		{"nul", `"mid\u0000x"`, "mid\x00x", true},
		{"newline", `"mid\nx"`, "mid\nx", true},
		{"del", `"mid\u007fx"`, "mid\x7fx", true},
		{"tab", `"mid\u0009x"`, "mid\tx", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			body := "[worker]\norchestrator_persona = " + tc.tomlValue + "\n"
			root, _ := writeLayers(t, unrelatedCommitted, body, "")
			_, err := Load(root, "")
			requireRefusalNaming(t, body, err, "[worker] orchestrator_persona", homeLayerPath(t, root))
			if err == nil {
				return
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("error is not ErrConfig: %v", err)
			}
			if tc.control && strings.Contains(err.Error(), tc.raw[3:4]) {
				t.Errorf("error %q carries the raw control byte %q", err, tc.raw[3:4])
			}
		})
	}
}

func TestOrchestratorPersonaInvalidNamesTheSettingLayer(t *testing.T) {
	isolateEnv(t)
	root, _ := writeLayers(t, personaBody("ok"), personaBody("BAD"), "")
	_, err := Load(root, "")
	committed := filepath.Join(root, NeutralConfigRelPath)
	local := homeLayerPath(t, root)
	requireRefusalNaming(t, "local BAD", err, local)
	if err != nil && strings.Contains(err.Error(), committed) {
		t.Errorf("error %q names the committed layer, which set a valid value", err)
	}

	root, _ = writeLayers(t, personaBody("BAD"), "", "")
	_, err = Load(root, "")
	requireRefusalNaming(t, "committed BAD", err, filepath.Join(root, NeutralConfigRelPath))

	root, explicit := writeLayers(t, "", "", personaBody("BAD"))
	_, err = Load(root, explicit)
	requireRefusalNaming(t, "explicit BAD", err, explicit)
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker orchestrator persona key
func TestOrchestratorPersonaInvalidType(t *testing.T) {
	body := "[worker]\norchestrator_persona = 3\n"
	_, err := loadNeutral(t, body)
	requireRefusalNaming(t, body, err, "worker.orchestrator_persona")
}

func TestOrchestratorPersonaInvalidCaseVariantIsUnknown(t *testing.T) {
	body := "[worker]\nORCHESTRATOR_PERSONA = \"build-orchestrator\"\n"
	_, err := loadNeutral(t, body)
	requireRefusalNaming(t, body, err, "unknown key", "worker.ORCHESTRATOR_PERSONA")
}

// TestRetiredFallbackPersonaWarnsOncePerFileAndIsIgnored pins the retirement
// of [worker] fallback_persona: any value loads, none of it reaches the
// effective setting, and each defining file costs exactly one warning that
// names the key and the file.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker fallback persona key is retired
func TestRetiredFallbackPersonaWarnsOncePerFileAndIsIgnored(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"valid persona", "[worker]\nfallback_persona = \"senior-engineer\"\n"},
		{"model id", "[worker]\nfallback_persona = \"vendor/model-1\"\n"},
		{"empty", "[worker]\nfallback_persona = \"\"\n"},
		{"wrong type", "[worker]\nfallback_persona = 3\n"},
		{"array", "[worker]\nfallback_persona = [\"a\", \"b\"]\n"},
		{"dotted key", "worker.fallback_persona = \"x\"\n"},
		{"table with nested keys", "[worker.fallback_persona]\nname = \"x\"\n"},
		{"deeper nested table", "[worker.fallback_persona]\nname = \"x\"\n[worker.fallback_persona.inner]\nkey = 1\n"},
		{"inline table", "[worker]\nfallback_persona = { name = \"x\", inner = { key = 1 } }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			buf := captureRetiredKeyWarnings(t)
			root, _ := writeLayers(t, unrelatedCommitted, tc.body, "")
			cfg, err := Load(root, "")
			if err != nil {
				t.Fatalf("Load refused a retired key: %v", err)
			}
			if got := cfg.Worker.OrchestratorPersona; got != "build-orchestrator" {
				t.Errorf("OrchestratorPersona = %q, want the default: the retired key must not feed it", got)
			}
			if got := cfg.Worker.FallbackPersona; got != "mid-engineer" {
				t.Errorf("FallbackPersona = %q, want the built-in default: TOML must not decode it", got)
			}
			lines := nonEmptyLines(buf.String())
			if len(lines) != 1 {
				t.Fatalf("want one warning line, got %q", buf.String())
			}
			for _, want := range []string{"fallback_persona", homeLayerPath(t, root)} {
				if !strings.Contains(lines[0], want) {
					t.Errorf("warning %q lacks %q", lines[0], want)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker fallback persona key is retired
func TestRetiredFallbackPersonaWarnsForEachDefiningFile(t *testing.T) {
	isolateEnv(t)
	buf := captureRetiredKeyWarnings(t)
	root, explicit := writeLayers(t, personaBodyFallback("a"), personaBodyFallback("b"), personaBodyFallback("c"))
	if _, err := Load(root, explicit); err != nil {
		t.Fatalf("Load: %v", err)
	}
	lines := nonEmptyLines(buf.String())
	if len(lines) != 3 {
		t.Fatalf("want three warning lines (one per file), got %q", buf.String())
	}
	for _, path := range []string{
		filepath.Join(root, NeutralConfigRelPath), homeLayerPath(t, root), explicit,
	} {
		n := 0
		for _, l := range lines {
			if strings.Contains(l, path) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d warnings name %s, want exactly 1 in %q", n, path, buf.String())
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker fallback persona key is retired
func TestRetiredFallbackPersonaIsNotUnknownAndDoesNotMaskSiblings(t *testing.T) {
	isolateEnv(t)
	captureRetiredKeyWarnings(t)
	body := "[worker]\nfallback_persona = \"x\"\nbogus = 1\n"
	_, err := loadNeutral(t, body)
	requireRefusalNaming(t, body, err, "unknown key", "worker.bogus")
	if err != nil && strings.Contains(err.Error(), "fallback_persona") {
		t.Errorf("error %q reports the retired key as unknown", err)
	}
}

func TestRetiredFallbackPersonaNoWarningWithoutTheKey(t *testing.T) {
	isolateEnv(t)
	buf := captureRetiredKeyWarnings(t)
	mustLoad(t, personaBody("build-orchestrator"))
	if buf.Len() != 0 {
		t.Fatalf("unexpected warnings: %q", buf.String())
	}
}

func personaBodyFallback(value string) string {
	return "[worker]\nfallback_persona = \"" + value + "\"\n"
}
