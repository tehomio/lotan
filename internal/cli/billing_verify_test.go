package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// billingVerifyRepo is a verifyEnv repo with the payload installed and
// schedulerTOML as its local configuration layer.
func billingVerifyRepo(t *testing.T, schedulerTOML string) string {
	t.Helper()
	repo, _ := verifyEnv(t)
	makeSourceRepo(t, repo)
	installPayload(t, targetFor(t, repo, false))
	mirrorCoreToUserCore(t, repo)
	// [usage] mode is local-only: the body is the home-local layer.
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	writeHomeLocal(t, layout, schedulerTOML)
	return repo
}

func billingLastLine(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	return lines[len(lines)-1]
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status, verify and tick state the billing mode
func TestBillingVerifyPrintsTheModeLastAndKeepsTheExit(t *testing.T) {
	repo := billingVerifyRepo(t, "[usage]\nmode = \"api\"\n")
	code, out, errs := runCapture(t, "--repo", repo, "verify")
	if code != exitOK || errs != "" {
		t.Fatalf("clean api verify code=%d stderr=%q\n%s", code, errs, out)
	}
	if got := billingLastLine(out); got != "billing: api" {
		t.Fatalf("last line = %q, want billing: api\n%s", got, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// The tier table and its check summary sit between the telemetry line and
	// the billing line.
	if sum := lines[len(lines)-2]; !strings.HasPrefix(sum, "tiers: ") {
		t.Fatalf("the line before the billing line is %q, want the tiers summary", sum)
	}
	telIdx := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "telemetry:") })
	if telIdx < 0 || !strings.HasPrefix(lines[telIdx+1], "tiers: top tier ") {
		t.Fatalf("the tier table does not follow the telemetry line:\n%s", out)
	}

	victim := firstEntry(t, ".lotan/skills/")
	if err := os.Remove(targetFor(t, repo, false).Path(victim)); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runCapture(t, "--repo", repo, "verify")
	if code != exitDrift || billingLastLine(out) != "billing: api" {
		t.Fatalf("drifted api verify code=%d, last line %q", code, billingLastLine(out))
	}
}

func TestBillingVerifyDefaultsToSubscription(t *testing.T) {
	repo := billingVerifyRepo(t, "")
	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitOK || billingLastLine(out) != "billing: subscription" {
		t.Fatalf("code=%d, last line %q", code, billingLastLine(out))
	}
}

func TestBillingVerifyJSONHasNoBillingKey(t *testing.T) {
	repo := billingVerifyRepo(t, "[usage]\nmode = \"api\"\n")
	code, out, _ := runCapture(t, "--repo", repo, "--json", "verify")
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != exitOK {
		t.Fatalf("json code=%d err=%v\n%s", code, err, out)
	}
	if _, present := doc["billing_mode"]; present {
		t.Fatalf("verify --json carries billing_mode: %s", out)
	}
	if strings.Contains(out, "billing") {
		t.Fatalf("verify --json mentions billing: %s", out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status, verify and tick state the billing mode
func TestBillingVerifyPrintsNoLineWhenTheConfigurationDoesNotLoad(t *testing.T) {
	repo := billingVerifyRepo(t, "[usage\nmode = \"api\"\n")
	code, out, _ := runCapture(t, "--repo", repo, "verify")
	// The tier check needs the configuration, so an unreadable one is a tiers
	// refusal (exit 1) even though the asset report is clean.
	if code != exitDrift {
		t.Fatalf("exit = %d, want %d: the tier check cannot load the configuration\n%s", code, exitDrift, out)
	}
	if strings.Contains(out, "billing:") {
		t.Fatalf("a billing line was printed without a loadable configuration:\n%s", out)
	}
	if !strings.Contains(out, "telemetry: not configured (no-file)\ntiers: error: ") || !strings.HasPrefix(billingLastLine(out), "tiers: error: ") {
		t.Fatalf("the tiers error line does not follow the telemetry line:\n%s", out)
	}
}

// One verify invocation resolves the configuration once, so a layer setting
// the retired usage.enabled draws exactly one warning.
func TestBillingVerifyWarnsOnceForARetiredKey(t *testing.T) {
	repo := billingVerifyRepo(t, "[usage]\nenabled = true\nmode = \"api\"\n")
	var warnings bytes.Buffer
	prev := config.RetiredKeyWarnings
	config.RetiredKeyWarnings = &warnings
	t.Cleanup(func() { config.RetiredKeyWarnings = prev })

	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitOK || billingLastLine(out) != "billing: api" {
		t.Fatalf("code=%d, last line %q", code, billingLastLine(out))
	}
	if got := strings.Count(warnings.String(), "usage.enabled is retired"); got != 1 {
		t.Fatalf("%d usage.enabled warnings, want exactly 1:\n%s", got, warnings.String())
	}
}
