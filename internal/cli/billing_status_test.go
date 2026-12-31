package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// billingStatusRun runs the status subcommand against a temp repo whose local
// layer is schedulerTOML, with the environment isolated from the operator's.
func billingStatusRun(t *testing.T, schedulerTOML string, asJSON bool) string {
	t.Helper()
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	repo := writeTempRepoLocal(t, "", schedulerTOML)
	argv := []string{"--repo", repo, "--state-dir", filepath.Join(t.TempDir(), "state")}
	if asJSON {
		argv = append(argv, "--json")
	}
	code, out, errs := runCapture(t, append(argv, "status")...)
	if code != exitOK || errs != "" {
		t.Fatalf("status code=%d stderr=%q stdout=%q", code, errs, out)
	}
	return out
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status, verify and tick state the billing mode
func TestBillingStatusReportsTheConfiguredMode(t *testing.T) {
	for _, row := range []struct{ name, toml, want string }{
		{"api", "[usage]\nmode = \"api\"\n", "api"},
		{"key omitted", "", "subscription"},
	} {
		t.Run(row.name, func(t *testing.T) {
			text := billingStatusRun(t, row.toml, false)
			if first, _, _ := strings.Cut(text, "\n"); first != "billing: "+row.want {
				t.Fatalf("first status line = %q, want %q\n%s", first, "billing: "+row.want, text)
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal([]byte(billingStatusRun(t, row.toml, true)), &doc); err != nil {
				t.Fatal(err)
			}
			if got := string(doc["billing_mode"]); got != `"`+row.want+`"` {
				t.Fatalf("billing_mode = %s, want %q", got, row.want)
			}
		})
	}
}
