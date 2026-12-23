package cli

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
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

// tickDocumentJSON is what `tick --json` prints for report: the conductor hands
// the typed document to the CLI emitter.
func tickDocumentJSON(t *testing.T, report scheduler.TickReport) []byte {
	t.Helper()
	var out, errOut bytes.Buffer
	emitTo(&out, &errOut, report.Document(), "", true)
	if errOut.Len() != 0 {
		t.Fatalf("emit wrote to stderr: %q", errOut.String())
	}
	return out.Bytes()
}

func requireKeyAfter(t *testing.T, keys []string, key, after string) {
	t.Helper()
	i := slices.Index(keys, after)
	if i < 0 || i+1 >= len(keys) || keys[i+1] != key {
		t.Errorf("tick --json keys %v: want %q directly after %q", keys, key, after)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Tick report carries the supervisor skill fingerprint
// @spec-ref: openspec/specs/lotan/cli/spec.md#Status, verify and tick state the billing mode
// @spec-ref: openspec/specs/lotan/cli/spec.md#The tick report carries the fleet's pauses
func TestTickJSONCarriesTheSkillFingerprintBillingModeAndPauses(t *testing.T) {
	raw := tickDocumentJSON(t, scheduler.TickReport{
		Owns: "rust", BillingMode: "subscription",
		PromptsSupervisor: "aaa", PromptsSupervisorSkill: "bbb",
		Focuses: []map[string]any{{"epic": "e1"}},
		Pauses: []map[string]any{
			{"scope": "global", "domain": "", "set_by": "aaron", "set_at": "2026-10-28T05:00:00Z", "note": "vault upgrade"},
		},
	})
	keys := topLevelJSONKeys(t, raw)
	requireKeyAfter(t, keys, "billing_mode", "owns")
	requireKeyAfter(t, keys, "prompts_supervisor_skill", "prompts_supervisor")
	requireKeyAfter(t, keys, "pauses", "focuses")

	idle := string(tickDocumentJSON(t, scheduler.TickReport{}))
	for _, want := range []string{`"pauses": []`, `"prompts_supervisor_skill": ""`} {
		if !strings.Contains(idle, want) {
			t.Errorf("an idle tick --json lacks %s:\n%s", want, idle)
		}
	}
}
