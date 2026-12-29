package redact_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/redact"
)

// TestJSONScrubsValuesAndStaysValid: a Bearer-bearing string no longer eats
// the closing quote and sibling fields, sensitive keys are blanked, numbers
// keep their precision, and non-JSON input is refused.
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Telemetry redaction (R11)
func TestJSONScrubsValuesAndStaysValid(t *testing.T) {
	out, ok := redact.JSON([]byte(`{"text":"Authorization: Bearer abc.def","token":"x","n":12345678901234567890,"list":["ghp_ABCDEFGHIJKL"]}`))
	if !ok || !json.Valid(out) {
		t.Fatalf("JSON = %q %v, want valid JSON", out, ok)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["text"] != "Authorization: Bearer [REDACTED]" || got["token"] != "[REDACTED]" ||
		!strings.Contains(string(out), "12345678901234567890") || strings.Contains(string(out), "ghp_") {
		t.Fatalf("JSON = %s", out)
	}
	if _, ok := redact.JSON([]byte(`{"a":1} trailing`)); ok {
		t.Fatal("JSON accepted trailing data")
	}
}
