package config

import (
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage billing mode key
func TestUsageModeDefaults(t *testing.T) {
	if got := DefaultUsage().Mode; got != UsageModeSubscription {
		t.Fatalf("DefaultUsage().Mode = %q, want %q", got, UsageModeSubscription)
	}
	if (Usage{}).APIMode() {
		t.Fatal("zero Usage reads as API mode")
	}
	if !(Usage{Mode: UsageModeAPI}).APIMode() {
		t.Fatal("Mode api does not read as API mode")
	}
}

// loadUsageGlobalLayers loads a user-global and a home-local layer: [usage]
// mode is local-only, so its lowest layer is the user-global one.
func loadUsageGlobalLayers(t *testing.T, global, local string) (Config, error) {
	t.Helper()
	root, _ := writeLayers(t, "", local, "")
	if global != "" {
		writeUserGlobal(t, global)
	}
	return Load(root, "")
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage billing mode key
func TestUsageModeResolvesByLayerOrder(t *testing.T) {
	cases := []struct {
		name, global, local string
		api                 bool
	}{
		{"omitted everywhere", "", "", false},
		{"omitted in a present section", "[usage]\npoll_seconds = 60\n", "[usage]\npoll_seconds = 90\n", false},
		{"global subscription, local api", "[usage]\nmode = \"subscription\"\n", "[usage]\nmode = \"api\"\n", true},
		{"global api, local subscription", "[usage]\nmode = \"api\"\n", "[usage]\nmode = \"subscription\"\n", false},
		{"global api alone", "[usage]\nmode = \"api\"\n", "", true},
		{"global api, local omits mode", "[usage]\nmode = \"api\"\n", "[usage]\npoll_seconds = 90\n", true},
		{"local api alone", "", "usage.mode = \"api\"\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadUsageGlobalLayers(t, tc.global, tc.local)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Usage.APIMode(); got != tc.api {
				t.Fatalf("APIMode() = %v (mode %q), want %v", got, cfg.Usage.Mode, tc.api)
			}
			want := UsageModeSubscription
			if tc.api {
				want = UsageModeAPI
			}
			if cfg.Usage.Mode != want {
				t.Fatalf("Mode = %q, want %q", cfg.Usage.Mode, want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage billing mode key
func TestUsageModeRefusals(t *testing.T) {
	cases := []struct {
		name, committed, local, layer string
	}{
		{"invalid local", "", "[usage]\nmode = \"API\"\n", ".lotan"},
		{"invalid committed", "[usage]\nmode = \"payg\"\n", "", NeutralConfigRelPath},
		{"explicit empty", "", "[usage]\nmode = \"\"\n", ".lotan"},
		{"explicit empty committed under no local mode", "[usage]\nmode = \"\"\n", "[usage]\npoll_seconds = 60\n", NeutralConfigRelPath},
		{"non-string", "", "[usage]\nmode = true\n", ".lotan"},
		{"non-string array", "[usage]\nmode = [\"api\"]\n", "", NeutralConfigRelPath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadUsageLayers(t, tc.committed, tc.local)
			if err == nil {
				t.Fatal("loaded")
			}
			for _, want := range []string{"usage.mode", tc.layer} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

// A valid local mode overrides an invalid user-global one: only the resolved
// value is judged, as for every other ordinary key.
func TestUsageModeLocalOverridesGlobalValue(t *testing.T) {
	cfg, err := loadUsageGlobalLayers(t, "[usage]\nmode = \"bogus\"\n", "[usage]\nmode = \"api\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Usage.APIMode() {
		t.Fatalf("mode = %q", cfg.Usage.Mode)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage billing mode key
func TestUsageModeAPIStillValidatesTheSection(t *testing.T) {
	_, err := loadUsage(t, "[usage]\nmode = \"api\"\npoll_seconds = 0\n")
	if err == nil || !strings.Contains(err.Error(), "usage.poll_seconds") {
		t.Fatalf("err = %v, want a usage.poll_seconds refusal", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage enabled key is retired
func TestUsageEnabledIsRetiredWithItsOwnWarning(t *testing.T) {
	cases := []struct {
		name, committed, local string
		lines                  int
		api                    bool
	}{
		{"committed true", "[usage]\nenabled = true\n", "", 1, false},
		{"committed false", "[usage]\nenabled = false\n", "", 1, false},
		{"local true", "", "[usage]\nenabled = true\n", 1, false},
		{"local false", "", "[usage]\nenabled = false\n", 1, false},
		{"local dotted string", "", "usage.enabled = \"SECRETVAL\"\n", 1, false},
		{"both layers", "[usage]\nenabled = true\n", "[usage]\nenabled = false\n", 2, false},
		{"false does not override api", "[usage]\nenabled = true\n", "[usage]\nmode = \"api\"\n", 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureRetiredKeyWarnings(t)
			cfg, err := loadUsageLayers(t, tc.committed, tc.local)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if cfg.Usage.APIMode() != tc.api {
				t.Fatalf("mode = %q, want api=%v", cfg.Usage.Mode, tc.api)
			}
			requireRetiredEnabledWarnings(t, buf.String(), tc.lines)
		})
	}
}

// requireRetiredEnabledWarnings fails unless out holds want non-empty lines,
// each a value-free usage.enabled retirement warning, and, for two, the
// committed layer's line first.
func requireRetiredEnabledWarnings(t *testing.T, out string, want int) {
	t.Helper()
	lines := nonEmptyLines(out)
	if len(lines) != want {
		t.Fatalf("want %d warning lines, got %q", want, out)
	}
	for _, line := range lines {
		requireRetiredEnabledWarning(t, line)
	}
	if want == 2 {
		if !strings.Contains(lines[0], NeutralConfigRelPath) || strings.Contains(lines[1], NeutralConfigRelPath) {
			t.Errorf("one line per layer, committed first: %q", lines)
		}
	}
}

// requireRetiredEnabledWarning fails unless line names usage.enabled, points
// at [usage] mode, says retired, and echoes no value.
func requireRetiredEnabledWarning(t *testing.T, line string) {
	t.Helper()
	for _, want := range []string{"usage.enabled", "[usage] mode", "retired"} {
		if !strings.Contains(line, want) {
			t.Errorf("warning %q lacks %q", line, want)
		}
	}
	// The path carries the subtest's name; judge only the text after it.
	text := line[strings.Index(line, ": usage.enabled"):]
	for _, bad := range []string{"true", "false", "SECRETVAL"} {
		if strings.Contains(text, bad) {
			t.Errorf("warning %q echoes the value", line)
		}
	}
}
