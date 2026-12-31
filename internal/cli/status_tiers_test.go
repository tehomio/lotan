package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// statusTiersPersonas is the persona set of the synthetic checkout: the first
// is in the top tier, the others in the lower one.
var statusTiersPersonas = []string{"architect", "mid-engineer", "verifier"}

// statusTiersLadder is the default layer of the synthetic checkout: two tiers
// on two providers, every persona of statusTiersPersonas assigned a tier, and
// one persona's effort overridden.
const statusTiersLadder = `default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "claude-fable-5-2"
effort = "max"
[tiers.frontier.openai-codex]
model = "gpt-6-astra"
effort = "xhigh"

[tiers.balanced.anthropic]
model = "claude-sonnet-5-5"
effort = "high"
[tiers.balanced.openai-codex]
model = "gpt-6.1-sol"
effort = "high"

[personas.architect]
tier = "frontier"
[personas.mid-engineer]
tier = "balanced"
[personas.verifier]
tier = "balanced"
effort = "medium"
`

// statusTiersRepo builds a temp repo with a minimal scheduler.toml and, when
// withTiers is set, a synthetic adapter manifest naming statusTiersPersonas
// plus the default ladder layer statusTiersLadder. It returns the repo root and
// the manifest's persona names, sorted.
func statusTiersRepo(t *testing.T, withTiers bool) (string, []string) {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	root := writeTempRepo(t, "")
	if !withTiers {
		return root, nil
	}
	manifest := syntheticAdapterManifest(statusTiersPersonas...)
	writeStatusTiersFile(t, root, ".lotan/adapters/adapter.toml", manifest)
	writeStatusTiersFile(t, root, ".lotan/adapters/tiers.toml", statusTiersLadder)
	userCore := config.UserLayout(home).UserCoreRoot
	writeStatusTiersFile(t, userCore, ".lotan/adapters/adapter.toml", manifest)
	writeStatusTiersFile(t, userCore, ".lotan/adapters/tiers.toml", statusTiersLadder)
	return root, append([]string(nil), statusTiersPersonas...)
}

// wantTiersRows are the rows of the binding table the synthetic checkout prints
// in verify and status, without the catalog check marks.
var wantTiersRows = []string{
	"architect     frontier (top)  anthropic: claude-fable-5-2 / max; openai-codex: gpt-6-astra / xhigh",
	"mid-engineer  balanced        anthropic: claude-sonnet-5-5 / high; openai-codex: gpt-6.1-sol / high",
	"verifier      balanced        anthropic: claude-sonnet-5-5 / medium; openai-codex: gpt-6.1-sol / medium",
}

func writeStatusTiersFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// A user overlay manifest is a private file (0600); the rest stay 0644.
	mode := os.FileMode(0o644)
	if filepath.Base(path) == "overlay.toml" {
		mode = 0o600
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func statusTiersRun(t *testing.T, repo string, asJSON bool) (int, string, string) {
	t.Helper()
	isolateEnvironment(t)
	argv := []string{"--repo", repo, "--state-dir", filepath.Join(t.TempDir(), "state")}
	if asJSON {
		argv = append(argv, "--json")
	}
	return runCapture(t, append(argv, "status")...)
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#The tier binding table in JSON and on load failure
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#verify and status print the tier binding table
func TestStatusPrintsTheBindingTable(t *testing.T) {
	repo, personas := statusTiersRepo(t, true)
	if len(personas) == 0 {
		t.Fatal("the adapter manifest names no persona")
	}

	code, text, errs := statusTiersRun(t, repo, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status code=%d stderr=%q stdout=%q", code, errs, text)
	}
	if !strings.Contains(text, "tiers: top tier frontier") {
		t.Errorf("status text lacks the top-tier line:\n%s", text)
	}
	for _, row := range wantTiersRows {
		if !strings.Contains(text, "  "+row) {
			t.Errorf("status text lacks the row %q:\n%s", row, text)
		}
	}

	code, out, errs := statusTiersRun(t, repo, true)
	if code != exitOK || errs != "" {
		t.Fatalf("status --json code=%d stderr=%q stdout=%q", code, errs, out)
	}
	var doc struct {
		Tiers *tiersPayload `json:"tiers"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("status --json is not JSON: %v\n%s", err, out)
	}
	if doc.Tiers == nil || doc.Tiers.TopTier != "frontier" {
		t.Fatalf("tiers = %+v, want top_tier frontier", doc.Tiers)
	}
	var got []string
	for _, row := range doc.Tiers.Personas {
		got = append(got, row.Persona)
		if row.Tier == "" {
			t.Errorf("persona %s has an empty tier in status --json", row.Persona)
		}
		if row.Top != (row.Persona == "architect") {
			t.Errorf("persona %s top = %v", row.Persona, row.Top)
		}
		if len(row.Bindings) != 2 {
			t.Errorf("persona %s has %d bindings, want one per provider", row.Persona, len(row.Bindings))
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(personas, ",") {
		t.Errorf("tiers personas = %v, want one entry per manifest persona %v", got, personas)
	}
}

// A ladder that fails to load fails status through the configuration load,
// naming the offending file; status adds no tier error path of its own.
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#The tier binding table in JSON and on load failure
func TestStatusRefusesAnInvalidLadder(t *testing.T) {
	repo, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, repo, ".agents/tiers.toml", "[personas.architect]\ntier = \"undefined-tier\"\n")

	code, out, errs := statusTiersRun(t, repo, false)
	if code == exitOK {
		t.Fatalf("status exited 0 on an undefined tier; stdout=%q", out)
	}
	if !strings.Contains(errs, ".agents/tiers.toml") || !strings.Contains(errs, "undefined-tier") {
		t.Errorf("stderr = %q, want the configuration error naming .agents/tiers.toml and the tier", errs)
	}
	if strings.Contains(out, "tiers:") {
		t.Errorf("status printed a tier table despite the error:\n%s", out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#The tier binding table in JSON and on load failure
func TestStatusWithoutPersonasPrintsNoTierTable(t *testing.T) {
	repo, _ := statusTiersRepo(t, false)

	code, text, errs := statusTiersRun(t, repo, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status code=%d stderr=%q stdout=%q", code, errs, text)
	}
	if strings.Contains(text, "tiers:") {
		t.Errorf("status text holds a tiers section for a checkout with no persona:\n%s", text)
	}

	code, out, errs := statusTiersRun(t, repo, true)
	if code != exitOK || errs != "" {
		t.Fatalf("status --json code=%d stderr=%q stdout=%q", code, errs, out)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["tiers"]; ok {
		t.Errorf("status --json carries a tiers key for a checkout with no persona:\n%s", out)
	}
}

// Status never runs pi: it succeeds with a PATH that holds no executable.
func TestStatusNeverNeedsPi(t *testing.T) {
	repo, _ := statusTiersRepo(t, true)
	t.Setenv("PATH", t.TempDir())

	code, text, errs := statusTiersRun(t, repo, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status with an empty PATH: code=%d stderr=%q stdout=%q", code, errs, text)
	}
	if !strings.Contains(text, "tiers: top tier frontier") {
		t.Errorf("status text lacks the binding table:\n%s", text)
	}
}
