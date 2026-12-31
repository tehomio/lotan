package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// loadUsage loads body from the LOCAL layer — the only layer that may carry
// every [usage] key (endpoint and auth_* are refused in the committed one;
// see TestUsageCredentialKeysRefusedInCommittedLayer).
func loadUsage(t *testing.T, body string) (Config, error) {
	t.Helper()
	return loadUsageLayer(t, LocalConfigRelPath, body)
}

func loadUsageLayer(t *testing.T, rel, body string) (Config, error) {
	t.Helper()
	repo := newRepo(t)
	if body != "" {
		write(t, repo, rel, body)
	}
	cfg, err := Load(repo, "")
	if err == nil {
		cfg.RepoRoot = repo
	}
	return cfg, err
}

func TestUsageEveryKeyIsAccepted(t *testing.T) {
	cfg, err := loadUsage(t, `
[usage]
mode = "api"
auth_file = "/etc/auth.json"
auth_key = "  other "
discover_accounts = false
poll_seconds = 30
stale_after_seconds = 0
handoff_grace_seconds = -5
agy_fallback = "force"
`)
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{
		Mode: UsageModeAPI, AuthFile: "/etc/auth.json", AuthKey: "other", AuthKeys: []string{"other"}, ProviderWeights: map[string]int{"other": 1},
		DiscoverAccounts: false,
		PollSeconds:      30,
		// A negative grace loads as 0 (see validateUsageDurations).
		StaleAfterSeconds: 0, HandoffGraceSeconds: 0,
		AgyFallback: UsageAgyFallbackForce,
		APIBudget:   DefaultAPIBudget(),
	}
	if !reflect.DeepEqual(cfg.Usage, want) {
		t.Fatalf("usage = %+v, want %+v", cfg.Usage, want)
	}
}

func TestUsageRefusalsNameTheirKey(t *testing.T) {
	cases := []struct{ name, body, key string }{
		{"unknown key", "bogus = 1", "bogus"},
		{"wrong type", `poll_seconds = "x"`, "poll_seconds"},
		{"poll zero", "poll_seconds = 0", "usage.poll_seconds must be greater than zero"},
		{"poll negative", "poll_seconds = -1", "usage.poll_seconds"},
		{"stale inf", "stale_after_seconds = inf", "usage.stale_after_seconds"},
		{"grace nan", "handoff_grace_seconds = nan", "usage.handoff_grace_seconds"},
		{"auth key blank", `auth_key = "   "`, "usage.auth_key must not be empty"},
		{"auth file empty", `auth_file = ""`, "usage.auth_file must not be empty"},
		{"auth file bad home", `auth_file = "~no-such-user-zzq/x"`, "usage.auth_file names a home directory"},
		{"poll below floor", "poll_seconds = 29.9", "usage.poll_seconds must be at least 30 seconds"},
		{"poll sub-second", "poll_seconds = 0.001", "usage.poll_seconds must be at least 30 seconds"},
		{"agy fallback empty", `agy_fallback = ""`, "usage.agy_fallback (set in "},
		{"api mode still validated", "mode = \"api\"\npoll_seconds = 0", "usage.poll_seconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadUsage(t, "[usage]\n"+tc.body+"\n")
			if err == nil {
				t.Fatalf("accepted %q", tc.body)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error %q does not contain %q", err, tc.key)
			}
		})
	}
}

func TestUsageAuthFileExpansion(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	cfg, err := loadUsage(t, "[usage]\nauth_file = \"~/.pi/a.json\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.AuthFile != home+"/.pi/a.json" {
		t.Fatalf("~ not expanded: %q", cfg.Usage.AuthFile)
	}
	cfg, err = loadUsage(t, "[usage]\nauth_file = \"rel/auth.json\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.AuthFile != cfg.RepoRoot+"/rel/auth.json" {
		t.Fatalf("relative path not joined to repo root: %q (root %q)", cfg.Usage.AuthFile, cfg.RepoRoot)
	}
}

// The credential keys stay settable from the local layer, and the committed layer
// may still carry the non-credential [usage] keys.
func TestUsageCredentialKeysAcceptedOutsideCommittedLayer(t *testing.T) {
	cfg, err := loadUsageLayer(t, LocalConfigRelPath,
		"[usage]\nauth_file = \"/etc/a.json\"\nauth_key = \"k\"\n")
	if err != nil {
		t.Fatalf("local layer refused: %v", err)
	}
	if cfg.Usage.AuthFile != "/etc/a.json" || cfg.Usage.AuthKey != "k" {
		t.Fatalf("local values not applied: %+v", cfg.Usage)
	}
	cfg, err = loadUsageLayer(t, NeutralConfigRelPath, "[usage]\npoll_seconds = 120\n")
	if err != nil {
		t.Fatalf("committed non-credential keys refused: %v", err)
	}
	if cfg.Usage.PollSeconds != 120 {
		t.Fatalf("committed values not applied: %+v", cfg.Usage)
	}
}

// An explicitly named file and the env-named layer are not the committed
// layer: both may set the credential keys.
func TestUsageCredentialKeysAcceptedFromExplicitAndEnvLayers(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	body := "[usage]\nauth_file = \"/etc/x.json\"\nauth_key = \"k\"\n"
	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	if err := os.WriteFile(explicit, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(repo, explicit); err != nil || cfg.Usage.AuthFile != "/etc/x.json" {
		t.Fatalf("explicit layer: auth_file=%q err=%v", cfg.Usage.AuthFile, err)
	}
	t.Setenv(ConfigPathEnv, explicit)
	if cfg, err := Load(repo, ""); err != nil || cfg.Usage.AuthKey != "k" {
		t.Fatalf("env layer: auth_key=%q err=%v", cfg.Usage.AuthKey, err)
	}
}

// captureRetiredKeyWarnings swaps RetiredKeyWarnings for a buffer and restores
// it when the test ends.
func captureRetiredKeyWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := RetiredKeyWarnings
	RetiredKeyWarnings = buf
	t.Cleanup(func() { RetiredKeyWarnings = prev })
	return buf
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired usage probe keys are warned about and ignored
func TestUsageRetiredKeysWarnAndAreIgnored(t *testing.T) {
	cases := []struct{ key, line string }{
		{"endpoint", `endpoint = "https://SECRETVAL.example/x"`},
		{"timeout_seconds", "timeout_seconds = 12345.5"},
		{"halted_poll_seconds", "halted_poll_seconds = 67890"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			buf := captureRetiredKeyWarnings(t)
			cfg, err := loadUsage(t, "[usage]\n"+tc.line+"\n")
			if err != nil {
				t.Fatal(err)
			}
			def := DefaultUsage()
			got := cfg.Usage
			if got.PollSeconds != def.PollSeconds || got.Mode != def.Mode ||
				got.StaleAfterSeconds != def.StaleAfterSeconds || got.HandoffGraceSeconds != def.HandoffGraceSeconds ||
				got.DiscoverAccounts != def.DiscoverAccounts || got.AuthKey != "anthropic" {
				t.Fatalf("retired key changed the section: %+v vs %+v", got, def)
			}
			lines := nonEmptyLines(buf.String())
			if len(lines) != 1 {
				t.Fatalf("want one warning line, got %q", buf.String())
			}
			configPath := homeLayerPath(t, cfg.RepoRoot)
			for _, want := range []string{configPath, "usage." + tc.key, ".lotan", "config.toml"} {
				if !strings.Contains(lines[0], want) {
					t.Errorf("warning %q lacks %q", lines[0], want)
				}
			}
			withoutPath := strings.ReplaceAll(lines[0], configPath, "")
			for _, bad := range []string{"SECRETVAL", "12345", "67890"} {
				if strings.Contains(withoutPath, bad) {
					t.Errorf("warning echoes the value: %q", lines[0])
				}
			}
		})
	}
	t.Run("all three", func(t *testing.T) {
		buf := captureRetiredKeyWarnings(t)
		_, err := loadUsage(t, "[usage]\nendpoint = \"x\"\ntimeout_seconds = 1\nhalted_poll_seconds = 2\n")
		if err != nil {
			t.Fatal(err)
		}
		lines := nonEmptyLines(buf.String())
		if len(lines) != 3 {
			t.Fatalf("want three lines, got %q", buf.String())
		}
		for i, key := range RetiredUsageKeys {
			if !strings.Contains(lines[i], "usage."+key) {
				t.Errorf("line %d %q does not name usage.%s", i, lines[i], key)
			}
		}
	})
	t.Run("dotted key", func(t *testing.T) {
		buf := captureRetiredKeyWarnings(t)
		if _, err := loadUsage(t, "usage.endpoint = \"x\"\n"); err != nil {
			t.Fatal(err)
		}
		if lines := nonEmptyLines(buf.String()); len(lines) != 1 {
			t.Fatalf("want one line, got %q", buf.String())
		}
	})
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired usage probe keys are warned about and ignored
func TestUsageRetiredKeysInvalidValuesStillLoad(t *testing.T) {
	for name, body := range map[string]string{
		"all three": "[usage]\nendpoint = \"ftp://x\"\ntimeout_seconds = 0\nhalted_poll_seconds = -1\n",
		"endpoint":  "[usage]\nendpoint = \"ftp://x\"\n",
		"timeout":   "[usage]\ntimeout_seconds = 0\n",
		"halted":    "[usage]\nhalted_poll_seconds = -1\n",
	} {
		t.Run(name, func(t *testing.T) {
			captureRetiredKeyWarnings(t)
			if _, err := loadUsage(t, body); err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired usage probe keys are warned about and ignored
func TestUsagePollSecondsKeepsFloor(t *testing.T) {
	for body, want := range map[string]string{
		"poll_seconds = 29.9": "usage.poll_seconds must be at least 30 seconds",
		"poll_seconds = 0":    "usage.poll_seconds must be greater than zero",
	} {
		_, err := loadUsage(t, "[usage]\n"+body+"\n")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", body, err, want)
		}
	}
	cfg, err := loadUsage(t, "[usage]\npoll_seconds = 30\n")
	if err != nil || cfg.Usage.PollSeconds != 30 {
		t.Fatalf("poll 30: %v %v", cfg.Usage.PollSeconds, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Retired usage probe keys are warned about and ignored
func TestUsageRetiredKeysInCommittedLayerWarn(t *testing.T) {
	buf := captureRetiredKeyWarnings(t)
	cfg, err := loadUsageLayer(t, NeutralConfigRelPath, "[usage]\nendpoint = \"https://SECRETVAL.example/x\"\n")
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	lines := nonEmptyLines(buf.String())
	if len(lines) != 1 {
		t.Fatalf("want one line, got %q", buf.String())
	}
	layout, err := ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", cfg.RepoRoot, err)
	}
	configPath := filepath.Join(layout.RepoRoot, NeutralConfigRelPath)
	for _, want := range []string{configPath, "usage.endpoint", NeutralConfigRelPath} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("warning %q lacks %q", lines[0], want)
		}
	}
	withoutPath := strings.ReplaceAll(lines[0], configPath, "")
	if strings.Contains(withoutPath, "SECRETVAL") {
		t.Errorf("warning echoes the value: %q", lines[0])
	}
}

func TestUsageRetiredKeyCaseVariantIsStillUnknown(t *testing.T) {
	buf := captureRetiredKeyWarnings(t)
	_, err := loadUsage(t, "[usage]\nENDPOINT = \"x\"\n")
	if err == nil || !strings.Contains(err.Error(), `"usage.ENDPOINT"`) {
		t.Fatalf("err = %v, want unknown key usage.ENDPOINT", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected warnings: %q", buf.String())
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage agy_fallback key
func TestUsageAgyFallbackDefaultsToAuto(t *testing.T) {
	cfg, err := loadUsage(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.AgyFallback != UsageAgyFallbackAuto {
		t.Fatalf("agy_fallback = %q, want %q", cfg.Usage.AgyFallback, UsageAgyFallbackAuto)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage agy_fallback key
func TestUsageAgyFallbackLocalOverridesCommitted(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[usage]\nagy_fallback = \"off\"\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.AgyFallback != UsageAgyFallbackOff {
		t.Fatalf("committed agy_fallback = %q, want off", cfg.Usage.AgyFallback)
	}
	write(t, repo, LocalConfigRelPath, "[usage]\nagy_fallback = \"force\"\n")
	cfg, err = Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.AgyFallback != UsageAgyFallbackForce {
		t.Fatalf("local agy_fallback = %q, want force", cfg.Usage.AgyFallback)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage agy_fallback key
func TestUsageAgyFallbackRefusalNamesLayer(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[usage]\nagy_fallback = \"sometimes\"\n")
	_, err := Load(repo, "")
	if err == nil {
		t.Fatal("accepted an invalid committed agy_fallback")
	}
	if want := NeutralConfigRelPath; !strings.Contains(err.Error(), "usage.agy_fallback") || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q must name usage.agy_fallback and %q", err, want)
	}
}
