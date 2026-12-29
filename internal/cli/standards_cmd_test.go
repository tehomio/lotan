package cli

import (
	"strings"
	"testing"
	"time"
)

// @spec-drift-reviewed: spec-standard-suite
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan standards` cross-suite integrity and staleness subcommand family
func TestStandardsCheckCleanOnBuiltinManifests(t *testing.T) {
	if code, out, errs := runCapture(t, "standards", "check"); code != exitOK || errs != "" || !strings.Contains(out, "0 errors") {
		t.Fatalf("text: code=%d out=%q err=%q", code, out, errs)
	}
	code, doc := bothJSON(t, 2, "standards", "check")
	if code != exitOK || doc["schema"] != standardsCheckSchema || doc["valid"] != true || len(doc["domains"].([]any)) != 4 {
		t.Fatalf("json: code=%d doc=%v", code, doc)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan standards` cross-suite integrity and staleness subcommand family
func TestStandardsStatusReportsStaleness(t *testing.T) {
	t.Cleanup(func(old func() time.Time) func() { return func() { standardsNow = old } }(standardsNow))
	standardsNow = func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }

	code, doc := bothJSON(t, 2, "standards", "status", "--stale-days", "30")
	if code != exitOK || doc["schema"] != standardsStatusSchema || doc["stale_days"] != float64(30) {
		t.Fatalf("json: code=%d doc=%v", code, doc)
	}
	sources := doc["sources"].([]any)
	if len(sources) == 0 || doc["stale"] == float64(0) {
		t.Fatalf("active sources are stale in 2099: stale=%v of %d", doc["stale"], len(sources))
	}
	var first map[string]any
	for _, s := range sources {
		if row := s.(map[string]any); row["status"] == "active" {
			first = row
			break
		}
	}
	counts := first["citing_rules"].(map[string]any)
	for _, k := range []string{"skill", "persona", "context", "spec"} {
		if _, ok := counts[k]; !ok || first["id"] == "" || first["reviewed_at"] == "" || first["status"] == "" || first["stale"] != true {
			t.Fatalf("source row incomplete: %v", first)
		}
	}
	// Staleness is advisory: it never changes the exit code.
	if code, out, _ := runCapture(t, "standards", "status"); code != exitOK || !strings.Contains(out, "STALE") || !strings.Contains(out, "spec=") {
		t.Fatalf("text: code=%d out=%q", code, out)
	}
	if code, out, _ := runCapture(t, "standards", "check"); code != exitOK || !strings.Contains(out, "stale-source") {
		t.Fatalf("check must warn, not fail, on stale sources: code=%d out=%q", code, out)
	}
}

func TestStandardsUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"standards"}, "standards: an action is required"},
		{[]string{"standards", "audit"}, `standards: unknown action "audit"`},
		{[]string{"standards", "check", "extra"}, "unrecognized arguments"},
		{[]string{"standards", "status", "--stale-days", "-1"}, "--stale-days must not be negative"},
	} {
		code, out, errs := runCapture(t, tc.argv...)
		if code != exitUsage || out != "" || !strings.Contains(errs, tc.want) {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit %d on stderr containing %q", tc.argv, code, out, errs, exitUsage, tc.want)
		}
	}
	if code, out, errs := runCapture(t, "standards", "--help"); code != exitOK || errs != "" || !strings.Contains(out, "standards status") {
		t.Errorf("--help = %d out=%q err=%q", code, out, errs)
	}
}
