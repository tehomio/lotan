package cli

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/catalog"
)

const tiersTestCatalog = `provider  model     context  max-out  thinking  images
anthropic m-think   1M       128K     yes       yes
anthropic m-plain   200K     64K      no        yes
openai    o-think   1M       128K     yes       yes
`

func parseTiersCatalog(t *testing.T, text string) catalog.Catalog {
	t.Helper()
	cat, err := catalog.Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func tiersBinding(provider, model, effort string) tiersBindingPayload {
	return tiersBindingPayload{Provider: provider, Model: model, Effort: effort}
}

func tiersPersona(name, tier string, bindings ...tiersBindingPayload) tiersPersonaPayload {
	return tiersPersonaPayload{Persona: name, Tier: tier, Bindings: bindings}
}

func checksOf(p *tiersPayload) []string {
	var out []string
	for _, row := range p.Personas {
		for _, b := range row.Bindings {
			out = append(out, row.Persona+"/"+b.Provider+"="+b.Check)
		}
	}
	return out
}

func TestCheckTiersCatalogVerified(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("anthropic", "m-think", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if got.refused {
		t.Error("refused = true, want false")
	}
	want := []string{"tiers: 1 verified, 0 unverified, 0 clamped, 0 refused"}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
	if p.Personas[0].Bindings[0].Check != "verified" {
		t.Errorf("check = %q, want verified", p.Personas[0].Bindings[0].Check)
	}
	if p.Checks == nil || *p.Checks != (tiersCheckCounts{Verified: 1}) {
		t.Errorf("checks = %+v", p.Checks)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify refuses tier model ids absent from the harness catalog
func TestCheckTiersCatalogRefusedAbsentModel(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("anthropic", "m-gone", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if !got.refused {
		t.Error("refused = false, want true")
	}
	want := []string{
		"refused: persona a tier top provider anthropic: model m-gone is not in the harness catalog",
		"tiers: 0 verified, 0 unverified, 0 clamped, 1 refused",
	}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
	if p.Personas[0].Bindings[0].Check != "refused" || p.Checks.Refused != 1 {
		t.Errorf("check = %q, checks = %+v", p.Personas[0].Bindings[0].Check, p.Checks)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports effort clamped by pi
func TestCheckTiersCatalogClampedOnlyWhenEffortIsNotOff(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("anthropic", "m-plain", "high")),
		tiersPersona("b", "top", tiersBinding("anthropic", "m-plain", "off")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if got.refused {
		t.Error("a clamp must not refuse")
	}
	want := []string{
		"clamped: persona a tier top provider anthropic: effort high is clamped by pi (model m-plain does not support thinking)",
		"tiers: 1 verified, 0 unverified, 1 clamped, 0 refused",
	}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
	if !reflect.DeepEqual(checksOf(p), []string{"a/anthropic=clamped", "b/anthropic=verified"}) {
		t.Errorf("checks = %q", checksOf(p))
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports providers it cannot check as unverified
func TestCheckTiersCatalogProviderWithoutRowsIsUnverified(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("other", "x", "high")),
		tiersPersona("b", "top", tiersBinding("other", "y", "high")),
	}}
	got := checkTiersCatalog(p, []string{"other"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if got.refused {
		t.Error("an unverified provider must never refuse")
	}
	want := []string{
		"unverified: provider other is in use but not logged in to pi",
		"tiers: 0 verified, 2 unverified, 0 clamped, 0 refused",
	}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports providers it cannot check as unverified
func TestCheckTiersCatalogProbeFailureLeavesEveryBindingUnverified(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("anthropic", "m-think", "high"), tiersBinding("openai", "o-think", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic", "openai"}, catalog.Catalog{}, errors.New("exec: \"pi\": not found\x1b[2J"))
	if got.refused {
		t.Error("a failing pi must never refuse")
	}
	want := []string{
		"unverified: provider anthropic is in use but pi --list-models failed: exec: \"pi\": not found[2J",
		"unverified: provider openai is in use but pi --list-models failed: exec: \"pi\": not found[2J",
		"tiers: 0 verified, 2 unverified, 0 clamped, 0 refused",
	}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify consults the harness catalog only for providers in use
func TestCheckTiersCatalogNotInUseIsNeverChecked(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("openai", "absent-model", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if got.refused {
		t.Error("a binding outside the providers in use must never refuse")
	}
	if !reflect.DeepEqual(checksOf(p), []string{"a/openai=not-in-use"}) {
		t.Errorf("checks = %q", checksOf(p))
	}
	want := []string{"tiers: 0 verified, 0 unverified, 0 clamped, 0 refused"}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines = %q, want %q", got.lines, want)
	}
}

func TestCheckTiersCatalogOrdersLinesAndCounts(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a", "top", tiersBinding("anthropic", "m-plain", "high"), tiersBinding("openai", "o-gone", "high")),
		tiersPersona("b", "low", tiersBinding("anthropic", "m-gone", "high"), tiersBinding("openai", "o-think", "high")),
		tiersPersona("c", "low", tiersBinding("anthropic", "m-think", "high"), tiersBinding("zzz", "q", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic", "openai", "zzz"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if !got.refused {
		t.Error("refused = false, want true")
	}
	want := []string{
		"refused: persona a tier top provider openai: model o-gone is not in the harness catalog",
		"refused: persona b tier low provider anthropic: model m-gone is not in the harness catalog",
		"clamped: persona a tier top provider anthropic: effort high is clamped by pi (model m-plain does not support thinking)",
		"unverified: provider zzz is in use but not logged in to pi",
		"tiers: 2 verified, 1 unverified, 1 clamped, 2 refused",
	}
	if !reflect.DeepEqual(got.lines, want) {
		t.Errorf("lines =\n%q\nwant\n%q", got.lines, want)
	}
	if want := (tiersCheckCounts{Verified: 2, Unverified: 1, Clamped: 1, Refused: 2}); p.Checks == nil || *p.Checks != want {
		t.Errorf("checks = %+v, want %+v", p.Checks, want)
	}
}

func TestCheckTiersCatalogScrubsValues(t *testing.T) {
	p := &tiersPayload{Personas: []tiersPersonaPayload{
		tiersPersona("a\x1b[31m", "t\x1b[32m", tiersBinding("anthropic", "m\x1b[33m", "high")),
	}}
	got := checkTiersCatalog(p, []string{"anthropic"}, parseTiersCatalog(t, tiersTestCatalog), nil)
	if len(got.lines) == 0 {
		t.Fatal("no lines")
	}
	for _, l := range got.lines {
		if strings.Contains(l, "\x1b") {
			t.Errorf("line carries a raw escape: %q", l)
		}
	}
}

func TestCheckTiersCatalogLeavesAnErroredOrAbsentPayloadToTheCaller(t *testing.T) {
	cat := parseTiersCatalog(t, tiersTestCatalog)
	if got := checkTiersCatalog(nil, []string{"anthropic"}, cat, nil); got.refused || got.lines != nil {
		t.Errorf("nil payload = %+v", got)
	}
	p := &tiersPayload{Error: "boom", Personas: []tiersPersonaPayload{}}
	if got := checkTiersCatalog(p, []string{"anthropic"}, cat, nil); got.refused || got.lines != nil || p.Checks != nil {
		t.Errorf("errored payload = %+v, checks %+v", got, p.Checks)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify consults the harness catalog only for providers in use
func TestTiersInUse(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ladder, keys []string
		want         []string
	}{
		{"intersection sorted", []string{"anthropic", "openai", "zzz"}, []string{"zzz", "anthropic", "other"}, []string{"anthropic", "zzz"}},
		{"disjoint", []string{"a"}, []string{"b"}, []string{}},
		{"duplicate keys collapse", []string{"a", "b"}, []string{"b", "b", "a"}, []string{"a", "b"}},
		{"empty", nil, nil, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tiersInUse(tc.ladder, tc.keys); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("tiersInUse(%q, %q) = %q, want %q", tc.ladder, tc.keys, got, tc.want)
			}
		})
	}
}

// A repository configuration that fails to load is reported by verify as a
// tiers refusal, so it exits exitDrift (1), not the configuration-error status
// (exitError, 2) other subcommands use. The documented exit table says so.
// @spec-ref: openspec/specs/lotan/cli/spec.md#The tier binding table in JSON and on load failure
func TestVerifyReportsARepositoryConfigurationLoadFailureAsExitOne(t *testing.T) {
	// A clean asset report: only the configuration is broken.
	repo := billingVerifyRepo(t, "[usage\nmode = \"api\"\n")

	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code == exitError {
		t.Fatalf("exit = %d, the configuration-error status; verify reports a config load failure as %d", code, exitDrift)
	}
	if code != exitDrift {
		t.Fatalf("exit = %d, want %d\n%s", code, exitDrift, out)
	}
	if !strings.Contains(out, "tiers: error: ") {
		t.Fatalf("no tiers: error: line:\n%s", out)
	}

	code, p := runVerifyJSON(t, repo, false)
	if code != exitDrift || p.OK {
		t.Fatalf("json: exit = %d ok = %v, want %d false", code, p.OK, exitDrift)
	}
	if p.Tiers == nil || p.Tiers.Error == "" {
		t.Fatalf("json: tiers.error is empty: %+v", p.Tiers)
	}
}

// Until the ladder loader itself refuses an untiered persona, it can return a
// row with an empty Tier. The binding table treats that row as untiered, never
// as a blank or skipped row: verify prints a tiers: error: line naming the
// persona and exits 1 without running pi, and status fails with that
// configuration error and prints no table.
func TestAnUntieredPersonaIsAConfigurationError(t *testing.T) {
	repo, _ := tiersVerifyRepo(t)
	untiered := statusTiersPersonas[len(statusTiersPersonas)-1]
	ladder := strings.Replace(statusTiersLadder, "[personas."+untiered+"]\ntier = \"balanced\"\neffort = \"medium\"\n", "", 1)
	if strings.Contains(ladder, "[personas."+untiered+"]") {
		t.Fatal("fixture: the ladder still tiers " + untiered)
	}
	writeStatusTiersFile(t, repo, ".lotan/adapters/tiers.toml", ladder)
	marker := stubPi(t, tiersStubHeader)

	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitDrift {
		t.Errorf("verify code = %d, want %d\n%s", code, exitDrift, out)
	}
	var errLine string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "tiers: error: ") {
			errLine = line
		}
	}
	if !strings.Contains(errLine, untiered) {
		t.Errorf("verify has no tiers: error: line naming %q:\n%s", untiered, out)
	}
	if fileExists(marker) {
		t.Error("pi ran for an untiered persona")
	}
	_, p := runVerifyJSON(t, repo, false)
	if p.OK || p.Tiers == nil || !strings.Contains(p.Tiers.Error, untiered) || len(p.Tiers.Personas) != 0 {
		t.Errorf("verify json tiers = %+v ok = %v", p.Tiers, p.OK)
	}

	code, text, errs := statusTiersRun(t, repo, false)
	if code != exitError || !strings.Contains(errs, untiered) {
		t.Errorf("status code = %d stderr = %q, want %d naming %q", code, errs, exitError, untiered)
	}
	if strings.Contains(text, "tiers:") {
		t.Errorf("status printed a tier table despite the error:\n%s", text)
	}
}
