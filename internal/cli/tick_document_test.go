package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// topLevelJSONKeys returns raw's top-level object keys in document order.
func topLevelJSONKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("not a JSON object (%v, %v): %s", tok, err, raw)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func requireKeyAfter(t *testing.T, keys []string, key, after string) {
	t.Helper()
	i := slices.Index(keys, after)
	if i < 0 || i+1 >= len(keys) || keys[i+1] != key {
		t.Errorf("tick --json keys %v: want %q directly after %q", keys, key, after)
	}
}

// tickJSON runs `lotan --json tick` over the world's registered fleet, through
// run() with the real conductor and scheduler, and returns the document the
// CLI's emitter printed for the tick.
func (w *apiModeWorld) tickJSON(t *testing.T) []byte {
	t.Helper()
	w.mu.Lock()
	w.emitted.Reset()
	w.mu.Unlock()
	var stdout, stderr bytes.Buffer
	argv := []string{"--repo", w.repo, "--state-dir", w.state, "--config", w.cfgPath,
		"--session", "probe-not-real", "--json", "tick"}
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("tick --json exit %d\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.emitted.Bytes())
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report carries the supervisor skill fingerprint
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status, verify and tick state the billing mode
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#The tick report carries the fleet's pauses
func TestTickJSONCarriesTheSkillFingerprintBillingModeAndPauses(t *testing.T) {
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)

	w := apiModeNewWorld(t, "mode = \"api\"\n", true)
	skills := filepath.Join(os.Getenv("HOME"), ".lotan", "user-assets", ".lotan", "skills")
	if err := os.MkdirAll(skills, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, "lotan-supervisor.md"), []byte("# supervisor skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Not paused: pauses is present and empty, the fingerprint is a SHA-256 hex
	// digest, and billing_mode is the resolved [usage] mode.
	raw := w.tickJSON(t)
	keys := topLevelJSONKeys(t, raw)
	requireKeyAfter(t, keys, "billing_mode", "owns")
	requireKeyAfter(t, keys, "prompts_supervisor_skill", "prompts_supervisor")
	requireKeyAfter(t, keys, "pauses", "focuses")
	var doc struct {
		BillingMode            string           `json:"billing_mode"`
		PromptsSupervisorSkill string           `json:"prompts_supervisor_skill"`
		Pauses                 []map[string]any `json:"pauses"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode tick --json: %v\n%s", err, raw)
	}
	if doc.BillingMode != "api" {
		t.Errorf("billing_mode = %q, want api", doc.BillingMode)
	}
	if !hex64.MatchString(doc.PromptsSupervisorSkill) {
		t.Errorf("prompts_supervisor_skill = %q, want a 64-character lowercase hex digest", doc.PromptsSupervisorSkill)
	}
	if doc.Pauses == nil || len(doc.Pauses) != 0 {
		t.Errorf("an unpaused tick --json carries pauses %v, want []", doc.Pauses)
	}
	if !strings.Contains(string(raw), `"pauses": []`) {
		t.Errorf("an unpaused tick --json lacks \"pauses\": []:\n%s", raw)
	}

	// Paused: one global entry from the journal, focuses still present.
	w.runArgs(t, "pause", "--note", "vault upgrade")
	raw = w.tickJSON(t)
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode paused tick --json: %v\n%s", err, raw)
	}
	if len(doc.Pauses) != 1 || doc.Pauses[0]["scope"] != "global" || doc.Pauses[0]["note"] != "vault upgrade" {
		t.Errorf("paused tick --json pauses = %v, want one global pause noted %q", doc.Pauses, "vault upgrade")
	}
	requireKeyAfter(t, topLevelJSONKeys(t, raw), "pauses", "focuses")

	// No supervisor skill files: the fingerprint is the empty string.
	bare := apiModeNewWorld(t, "", true)
	raw = bare.tickJSON(t)
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode tick --json: %v\n%s", err, raw)
	}
	if doc.PromptsSupervisorSkill != "" {
		t.Errorf("prompts_supervisor_skill = %q without skill files, want empty", doc.PromptsSupervisorSkill)
	}
	if doc.BillingMode != "subscription" {
		t.Errorf("billing_mode = %q with [usage] mode omitted, want subscription", doc.BillingMode)
	}
}
