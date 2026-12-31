package config

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

// captureRetiredWarnings routes the retired-key warnings into a buffer for the
// rest of the test.
func captureRetiredWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := retiredKeyWarnings
	retiredKeyWarnings = &buf
	t.Cleanup(func() { retiredKeyWarnings = old })
	return &buf
}

const retiredKeysBody = `[selection]
include_labels = ["auto", "x"]
domain = "rust"
domain_dimension = "area"
require_domain = true

[[fleets]]
domain = "rust"
tab = "Rust"

[[fleets]]
domain = "infra"

[fleet]
slice = "mine"
`

const legacyWarning = ": warning: [selection] mode = \"legacy\" is retired and ignored; drains mode applies\n"

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Selection mode key
func TestSelectionModeResolvesAndRefusesTypos(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantLegacy bool
	}{
		{"unset", "", false},
		{"legacy", "[selection]\nmode = \"legacy\"\n", true},
		{"spaced and cased legacy", "[selection]\nmode = \" LEGACY\"\n", true},
		{"drains", "[selection]\nmode = \"drains\"\n", false},
		{"spaced and cased", "[selection]\nmode = \"Drains \"\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			write(t, repo, NeutralConfigRelPath, tc.body)
			warnings := captureRetiredWarnings(t)
			cfg, err := Load(repo, "")
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.SelectionMode(); got != SelectionModeDrains {
				t.Errorf("SelectionMode() = %q, want %q", got, SelectionModeDrains)
			}
			if !cfg.DrainsMode() {
				t.Error("DrainsMode() = false, want true")
			}
			if fleet, ok := cfg.SingleFleet(); !ok || fleet != (SingleFleet{}) {
				t.Errorf("SingleFleet() = %+v, %v, want the unscoped fleet with ok true", fleet, ok)
			}
			want := ""
			if tc.wantLegacy {
				want = filepath.Join(repo, NeutralConfigRelPath) + legacyWarning
			}
			if warnings.String() != want {
				t.Errorf("warnings = %q, want %q", warnings, want)
			}
		})
	}
	for _, mode := range []string{"backlog", "", "  "} {
		got := mustRefuse(t, "[selection]\nmode = \""+mode+"\"\n", "[selection] mode")
		if !strings.Contains(got, `must be "legacy" or "drains"`) {
			t.Errorf("mode %q: refusal %q does not say what is allowed", mode, got)
		}
	}
	if _, err := loadNeutral(t, "[selection]\nmode = 5\n"); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("a non-string mode was not refused as a config error: %v", err)
	}
}

// TestTheLegacyWarningNamesTheLayerThatSetTheMode: the last layer setting the
// mode is named, and a later layer's drains cancels the warning.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Selection mode key
func TestTheLegacyWarningNamesTheLayerThatSetTheMode(t *testing.T) {
	t.Run("the last legacy layer", func(t *testing.T) {
		warnings := captureRetiredWarnings(t)
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"legacy\"\n")
		writeHomeLayer(t, repo, "[selection]\nmode = \"legacy\"\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if !cfg.DrainsMode() {
			t.Error("DrainsMode() = false, want true")
		}
		if want := homeLayerPath(t, repo) + legacyWarning; warnings.String() != want {
			t.Errorf("warnings = %q, want %q", warnings, want)
		}
	})
	t.Run("a later drains layer", func(t *testing.T) {
		warnings := captureRetiredWarnings(t)
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"legacy\"\n")
		writeHomeLayer(t, repo, "[selection]\nmode = \"drains\"\n")
		if cfg, err := Load(repo, ""); err != nil || !cfg.DrainsMode() {
			t.Fatalf("Load = %v, %v", cfg.DrainsMode(), err)
		}
		if warnings.Len() != 0 {
			t.Errorf("warnings = %q, want none", warnings)
		}
	})
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Selection mode key
func TestLegacyModeWarnsOnceAndTheRetiredKeysAreClearedBesideIt(t *testing.T) {
	warnings := captureRetiredWarnings(t)
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"legacy\"\n"+strings.TrimPrefix(retiredKeysBody, "[selection]\n"))
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	path := filepath.Join(repo, NeutralConfigRelPath)
	if n := strings.Count(warnings.String(), "mode = \"legacy\" is retired"); n != 1 {
		t.Errorf("the legacy warning was written %d times: %s", n, warnings)
	}
	if !strings.HasPrefix(warnings.String(), path+legacyWarning) {
		t.Errorf("the legacy warning does not come first: %s", warnings)
	}
	if n := strings.Count(warnings.String(), "\n"); n != 7 {
		t.Errorf("warnings = %q, want the legacy line and one per retired key", warnings)
	}
	if len(cfg.Fleets) != 0 || cfg.Selection.RequireDomain || cfg.Selection.Domain != "" || len(cfg.Selection.IncludeLabels) != 0 {
		t.Errorf("retired values not cleared: fleets %+v selection %+v", cfg.Fleets, cfg.Selection)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired selection and fleet keys are warned about and ignored
func TestDrainsModeWarnsOncePerRetiredKeyAndClearsThem(t *testing.T) {
	warnings := captureRetiredWarnings(t)
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"drains\"\n"+strings.TrimPrefix(retiredKeysBody, "[selection]\n"))
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	path := filepath.Join(repo, NeutralConfigRelPath)
	var want strings.Builder
	// The contractual keys are listed here, not read from production, so a key
	// dropped from the production list fails this test.
	for _, key := range []string{
		"selection.include_labels",
		"selection.domain",
		"selection.domain_dimension",
		"selection.require_domain",
		"fleets",
		"fleet",
	} {
		want.WriteString(path + ": warning: " + key + " is retired by [selection] mode = \"drains\" and ignored\n")
	}
	if warnings.String() != want.String() {
		t.Errorf("warnings =\n%s\nwant\n%s", warnings, want.String())
	}
	for _, value := range []string{"rust", "infra", "area", "mine", "auto"} {
		if strings.Contains(warnings.String(), "= "+value) || strings.Contains(warnings.String(), "\""+value+"\"") {
			t.Errorf("a warning carries the value %q: %s", value, warnings)
		}
	}
	if len(cfg.Fleets) != 0 || cfg.Selection.RequireDomain || cfg.Selection.Domain != "" || len(cfg.Selection.IncludeLabels) != 0 {
		t.Errorf("retired values not cleared: fleets %+v selection %+v", cfg.Fleets, cfg.Selection)
	}
	if cfg.Selection.DomainDimension != "area" {
		t.Errorf("domain_dimension = %q, want it kept as data", cfg.Selection.DomainDimension)
	}
	if !reflect.DeepEqual(cfg.Fleet, DefaultFleetSlice()) {
		t.Errorf("[fleet] = %+v, want the defaults", cfg.Fleet)
	}
	if fleet, ok := cfg.SingleFleet(); !ok || fleet.Domain != "" {
		t.Errorf("SingleFleet() = %+v, %v", fleet, ok)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired selection and fleet keys are warned about and ignored
func TestDrainsModeClearsKeysAcrossLayersInEitherOrder(t *testing.T) {
	t.Run("mode in a later layer", func(t *testing.T) {
		warnings := captureRetiredWarnings(t)
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[selection]\ninclude_labels = [\"x\"]\n\n[[fleets]]\ndomain = \"rust\"\n")
		writeHomeLayer(t, repo, "[selection]\nmode = \"drains\"\nrequire_domain = true\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		committed := filepath.Join(repo, NeutralConfigRelPath)
		home := homeLayerPath(t, repo)
		want := committed + ": warning: selection.include_labels is retired by [selection] mode = \"drains\" and ignored\n" +
			home + ": warning: selection.require_domain is retired by [selection] mode = \"drains\" and ignored\n" +
			committed + ": warning: fleets is retired by [selection] mode = \"drains\" and ignored\n"
		if got := warnings.String(); !sameLines(got, want) {
			t.Errorf("warnings =\n%s\nwant (any order)\n%s", got, want)
		}
		if len(cfg.Fleets) != 0 || len(cfg.Selection.IncludeLabels) != 0 || cfg.Selection.RequireDomain {
			t.Errorf("not cleared: %+v %+v", cfg.Fleets, cfg.Selection)
		}
	})
	t.Run("key in a later layer", func(t *testing.T) {
		warnings := captureRetiredWarnings(t)
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"drains\"\n")
		writeHomeLayer(t, repo, "[selection]\ndomain = \"rust\"\n\n[fleet]\nslice = \"mine\"\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		home := homeLayerPath(t, repo)
		want := home + ": warning: selection.domain is retired by [selection] mode = \"drains\" and ignored\n" +
			home + ": warning: fleet is retired by [selection] mode = \"drains\" and ignored\n"
		if got := warnings.String(); !sameLines(got, want) {
			t.Errorf("warnings =\n%s\nwant (any order)\n%s", got, want)
		}
		if cfg.Selection.Domain != "" || !reflect.DeepEqual(cfg.Fleet, DefaultFleetSlice()) {
			t.Errorf("not cleared: %+v %+v", cfg.Selection, cfg.Fleet)
		}
	})
	t.Run("a key set in two layers warns once", func(t *testing.T) {
		warnings := captureRetiredWarnings(t)
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[selection]\nmode = \"drains\"\ndomain = \"a\"\n")
		writeHomeLayer(t, repo, "[selection]\ndomain = \"b\"\n")
		if _, err := Load(repo, ""); err != nil {
			t.Fatalf("Load: %v", err)
		}
		if n := strings.Count(warnings.String(), "selection.domain is retired"); n != 1 {
			t.Errorf("selection.domain warned %d times: %s", n, warnings)
		}
	})
}

// sameLines reports whether a and b hold the same lines in any order.
func sameLines(a, b string) bool {
	split := func(s string) map[string]int {
		m := map[string]int{}
		for _, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
			m[line]++
		}
		return m
	}
	return reflect.DeepEqual(split(a), split(b))
}
