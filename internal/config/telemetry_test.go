package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/tehomio/lotan/internal/telemetry"
)

// telemetryValues are distinctive so a refusal that echoes one is caught.
const (
	telemetryEndpoint = "https://otlp.sentinel-endpoint.test/otlp"
	telemetryVault    = "https://vault.sentinel-vault.test:8200"
	telemetrySecret   = "kv/sentinel-secret"
	telemetryField    = "sentinel_field"
)

// completeTelemetryTable is a complete [telemetry] source, as a table.
var completeTelemetryTable = "[telemetry]\n" +
	"otlp_endpoint = \"" + telemetryEndpoint + "\"\n" +
	"vault_address = \"" + telemetryVault + "\"\n" +
	"vault_secret = \"" + telemetrySecret + "\"\n" +
	"vault_field = \"" + telemetryField + "\"\n"

func wantCompleteTelemetry(t *testing.T, got Telemetry) {
	t.Helper()
	want := DefaultTelemetry()
	want.OTLPEndpoint = telemetryEndpoint
	want.VaultAddress = telemetryVault
	want.VaultSecret = telemetrySecret
	want.VaultField = telemetryField
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Telemetry = %+v, want %+v", got, want)
	}
	if !got.Configured() || got.CredentialSource() != "vault" {
		t.Fatalf("Configured() = %v, CredentialSource() = %q for %+v", got.Configured(), got.CredentialSource(), got)
	}
}

// untrackedLocalLayer builds a git work tree that ignores and tracks nothing
// under the local directory, with body as its local layer.
func untrackedLocalLayer(t *testing.T, body string) string {
	t.Helper()
	root := newGitRepo(t)
	write(t, root, ".gitignore", "/.scheduler/\n")
	write(t, root, LocalConfigRelPath, body)
	return root
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source table
func TestTelemetryDefaultsAreNoSource(t *testing.T) {
	want := Telemetry{
		Enabled: true, OTLPProtocol: "http/protobuf",
		TracesEnabled: true, MetricsEnabled: true, LogsEnabled: true,
		CredentialHeader: "Authorization", CredentialPrefix: "Bearer ", LocalLogMaxBytes: 104857600,
	}
	got := DefaultTelemetry()
	if !reflect.DeepEqual(got, want) || got.Configured() || got.CredentialSource() != "" {
		t.Fatalf("DefaultTelemetry() = %+v (configured %v, source %q)", got, got.Configured(), got.CredentialSource())
	}
	if got := DefaultConfig("/repo").Telemetry; !reflect.DeepEqual(got, DefaultTelemetry()) {
		t.Fatalf("DefaultConfig().Telemetry = %+v", got)
	}
}

// absent: a configuration without the table loads and reports no source.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source table
func TestTelemetryAbsentTableIsNoSource(t *testing.T) {
	cfg := mustLoad(t, "")
	if !reflect.DeepEqual(cfg.Telemetry, DefaultTelemetry()) || cfg.Telemetry.Configured() {
		t.Fatalf("Telemetry = %+v, want the no-source default", cfg.Telemetry)
	}
	// A table whose keys are all empty is the same "no source".
	cfg, err := Load(untrackedLocalLayer(t, "[telemetry]\notlp_endpoint = \"\"\nvault_address = \"\"\n"+
		"vault_secret = \"\"\nvault_field = \"\"\notlp_protocol = \"\"\n"), "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(cfg.Telemetry, DefaultTelemetry()) || cfg.Telemetry.Configured() {
		t.Fatalf("all-empty Telemetry = %+v, want the no-source default", cfg.Telemetry)
	}
}

// committed-refused: every key, in every TOML spelling, refused before decode.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source is local-only
func TestTelemetryCommittedLayerRefusedInEveryForm(t *testing.T) {
	isolateEnv(t)
	for _, key := range localOnlyTelemetryKeys {
		for _, body := range []string{
			"[telemetry]\n" + key + " = \"x\"\n",
			"telemetry." + key + " = \"x\"\n",
			"telemetry = {" + key + " = \"x\"}\n",
			"[telemetry]\n" + key + " = 1\n",
		} {
			_, path, err := loadLayer(t, NeutralConfigRelPath, body)
			requireRefusalNaming(t, body, err, path, "telemetry."+key, LocalLayerName, NeutralConfigRelPath)
		}
	}
	// A complete table names a real key, and an unknown key below the table is
	// refused by the same rule.
	_, path, err := loadLayer(t, NeutralConfigRelPath, completeTelemetryTable)
	requireRefusalNaming(t, completeTelemetryTable, err, path, "telemetry.otlp_endpoint", LocalLayerName)
	body := "[telemetry]\nunknown_key = \"x\"\n"
	_, path, err = loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "telemetry.unknown_key", LocalLayerName, NeutralConfigRelPath)
	if strings.Contains(err.Error(), telemetryEndpoint) {
		t.Fatalf("refusal echoes a value: %v", err)
	}
}

func TestTelemetryCommittedEmptyTableLoads(t *testing.T) {
	cfg := mustLoad(t, "[telemetry]\n")
	if cfg.Telemetry.Configured() {
		t.Fatalf("empty committed table configured %+v", cfg.Telemetry)
	}
}

// committed-refused, second half: the home-local layer accepts it. It sits
// outside every repository tree and is trusted by ownership, type, path and
// mode, so there is no tracked-layer question left to confirm.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#A local telemetry source needs a confirmed untracked layer
func TestTelemetryConfirmedUntrackedLocalLayerLoads(t *testing.T) {
	buf := captureLocalLayerWarnings(t)
	for _, body := range []string{
		completeTelemetryTable,
		"telemetry.otlp_endpoint = \"" + telemetryEndpoint + "\"\n" +
			"telemetry.vault_address = \"" + telemetryVault + "\"\n" +
			"telemetry.vault_secret = \"" + telemetrySecret + "\"\n" +
			"telemetry.vault_field = \"" + telemetryField + "\"\n" +
			"telemetry.otlp_protocol = \"http/protobuf\"\n",
		"telemetry = {otlp_endpoint = \"" + telemetryEndpoint + "\", vault_address = \"" + telemetryVault +
			"\", vault_secret = \"" + telemetrySecret + "\", vault_field = \"" + telemetryField + "\"}\n",
	} {
		cfg, err := Load(untrackedLocalLayer(t, body), "")
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		wantCompleteTelemetry(t, cfg.Telemetry)
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning: %q", buf.String())
	}
}

// A tracked legacy local layer is refused outright, telemetry or not: normal
// loading refuses beside it, and a migration may not read it.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#A local telemetry source needs a confirmed untracked layer
func TestTelemetryTrackedLegacyLayerRefused(t *testing.T) {
	root := newGitRepo(t)
	writeLegacy(t, root, completeTelemetryTable)
	gitInTrackedRepo(t, root, "add", "-f", LocalConfigRelPath)
	for name, err := range map[string]error{
		"load":     requireLoadRefused(t, root),
		"validate": requireRefused(t, root),
	} {
		if strings.Contains(err.Error(), telemetryEndpoint) {
			t.Fatalf("%s refusal echoes a value: %v", name, err)
		}
	}
}

func TestTelemetryEnvironmentAndExplicitLayersAccepted(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	envPath := filepath.Join(t.TempDir(), "env.toml")
	write(t, filepath.Dir(envPath), filepath.Base(envPath), completeTelemetryTable)
	t.Setenv(ConfigPathEnv, envPath)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("env layer: %v", err)
	}
	wantCompleteTelemetry(t, cfg.Telemetry)
	t.Setenv(ConfigPathEnv, "")

	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), completeTelemetryTable)
	cfg, err = Load(newRepo(t), explicit)
	if err != nil {
		t.Fatalf("explicit layer: %v", err)
	}
	wantCompleteTelemetry(t, cfg.Telemetry)
}

// refusals: each bad value fails naming the key and never echoing the value.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryInvalidValuesRefused(t *testing.T) {
	isolateEnv(t)
	table := func(endpoint, protocol, vault, secret, field string) string {
		var b strings.Builder
		b.WriteString("[telemetry]\n")
		for _, kv := range [][2]string{
			{"otlp_endpoint", endpoint}, {"otlp_protocol", protocol}, {"vault_address", vault},
			{"vault_secret", secret}, {"vault_field", field},
		} {
			if kv[1] != "" {
				b.WriteString(kv[0] + " = \"" + kv[1] + "\"\n")
			}
		}
		return b.String()
	}
	for _, tc := range []struct {
		name, body, key, value string
	}{
		{"grpc protocol", table(telemetryEndpoint, "grpc-sentinel", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_protocol", "grpc-sentinel"},
		{"http endpoint", table("http://otlp.sentinel-endpoint.test/otlp", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "sentinel-endpoint"},
		{"hostless endpoint", table("https:///otlp-sentinel", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "otlp-sentinel"},
		{"relative endpoint", table("otlp.sentinel-endpoint.test", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "sentinel-endpoint"},
		{"endpoint with user info", table("https://user:pw-sentinel@otlp.test/", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "pw-sentinel"},
		{"http vault", table(telemetryEndpoint, "", "http://vault.sentinel-vault.test:8200", telemetrySecret, telemetryField),
			"telemetry.vault_address", "sentinel-vault"},
		{"hostless vault", table(telemetryEndpoint, "", "https://", telemetrySecret, telemetryField),
			"telemetry.vault_address", "\"https://\""},
		{"secret with a space", table(telemetryEndpoint, "", telemetryVault, "kv/sentinel secret", telemetryField),
			"telemetry.vault_secret", "sentinel secret"},
		{"secret beginning with -", table(telemetryEndpoint, "", telemetryVault, "-sentinel-flag", telemetryField),
			"telemetry.vault_secret", "-sentinel-flag"},
		{"field beginning with -", table(telemetryEndpoint, "", telemetryVault, telemetrySecret, "-sentinel-field"),
			"telemetry.vault_field", "-sentinel-field"},
		{"field with a slash", table(telemetryEndpoint, "", telemetryVault, telemetrySecret, "a/sentinel"),
			"telemetry.vault_field", "a/sentinel"},
		{"partial: no secret", table(telemetryEndpoint, "", telemetryVault, "", telemetryField),
			"telemetry.vault_secret", telemetryEndpoint},
		{"partial: field only", table("", "", "", "", telemetryField),
			"telemetry.vault_address", telemetryField},
		{"vault with user info", table(telemetryEndpoint, "", "https://user:pw-sentinel@vault.test", telemetrySecret, telemetryField),
			"telemetry.vault_address", "pw-sentinel"},
		{"opaque endpoint", table("https:opaque-sentinel", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "opaque-sentinel"},
		{"endpoint with a control character", table("https://otlp.test\\u007fsentinel/", "", telemetryVault, telemetrySecret, telemetryField),
			"telemetry.otlp_endpoint", "sentinel"},
		{"secret beginning with .", table(telemetryEndpoint, "", telemetryVault, ".sentinel-dot", telemetryField),
			"telemetry.vault_secret", ".sentinel-dot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			explicit := filepath.Join(t.TempDir(), "explicit.toml")
			write(t, filepath.Dir(explicit), filepath.Base(explicit), tc.body)
			_, err := Load(newRepo(t), explicit)
			requireRefusalNaming(t, tc.body, err, tc.key)
			if strings.Contains(err.Error(), tc.value) {
				t.Fatalf("refusal %q echoes the value %q", err, tc.value)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryUnknownKeyRefused(t *testing.T) {
	isolateEnv(t)
	body := completeTelemetryTable + "token = \"sentinel-token\"\n"
	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), body)
	_, err := Load(newRepo(t), explicit)
	requireRefusalNaming(t, body, err, `unknown key "telemetry.token"`)
	if strings.Contains(err.Error(), "sentinel-token") {
		t.Fatalf("refusal echoes the value: %v", err)
	}
}

// A partial vault source names every missing key, not only the first. (An
// endpoint alone is no longer partial: it is a destination without a
// credential source.)
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source table
func TestTelemetryPartialSourceNamesEveryMissingKey(t *testing.T) {
	isolateEnv(t)
	body := "[telemetry]\notlp_endpoint = \"" + telemetryEndpoint + "\"\nvault_field = \"" + telemetryField + "\"\n"
	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), body)
	_, err := Load(newRepo(t), explicit)
	requireRefusalNaming(t, body, err,
		"telemetry.vault_address, telemetry.vault_secret must be set")
}

// Layers merge key by key, so a source may be assembled from several layers;
// completeness is judged on the merged result.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source table
func TestTelemetrySourceAssembledAcrossLayers(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	envPath := filepath.Join(t.TempDir(), "env.toml")
	write(t, filepath.Dir(envPath), filepath.Base(envPath), "[telemetry]\n"+
		"otlp_endpoint = \""+telemetryEndpoint+"\"\nvault_address = \""+telemetryVault+"\"\n")
	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), "[telemetry]\n"+
		"vault_secret = \""+telemetrySecret+"\"\nvault_field = \""+telemetryField+"\"\n")
	t.Setenv(ConfigPathEnv, envPath)
	cfg, err := Load(repo, explicit)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantCompleteTelemetry(t, cfg.Telemetry)

	// The env layer alone is partial, and refused as such.
	alone := newRepo(t) // newRepo clears the env layer; restore it.
	t.Setenv(ConfigPathEnv, envPath)
	_, err = Load(alone, "")
	requireRefusalNaming(t, "env layer alone", err, "telemetry.vault_secret", "the merged [telemetry]")
}

// otlp_protocol on its own names no source; any value but the two protocols
// is still refused.
func TestTelemetryProtocolAloneIsNoSource(t *testing.T) {
	isolateEnv(t)
	for _, tc := range []struct{ body, refusal string }{
		{"[telemetry]\notlp_protocol = \"http/protobuf\"\n", ""},
		{"[telemetry]\notlp_protocol = \"http/json\"\n", "telemetry.otlp_protocol"},
	} {
		explicit := filepath.Join(t.TempDir(), "explicit.toml")
		write(t, filepath.Dir(explicit), filepath.Base(explicit), tc.body)
		cfg, err := Load(newRepo(t), explicit)
		if tc.refusal != "" {
			requireRefusalNaming(t, tc.body, err, tc.refusal)
			continue
		}
		if err != nil {
			t.Fatalf("Load(%q): %v", tc.body, err)
		}
		if !reflect.DeepEqual(cfg.Telemetry, DefaultTelemetry()) || cfg.Telemetry.Configured() {
			t.Fatalf("Telemetry = %+v, want the no-source default", cfg.Telemetry)
		}
	}
	body := "[telemetry]\notlp_protocol = \"grpc\"\n"
	cfg, err := Load(newRepo(t), writeExplicit(t, body))
	if err != nil {
		t.Fatalf("Load(%q): %v", body, err)
	}
	want := DefaultTelemetry()
	want.OTLPProtocol = TelemetryProtocolGRPC
	if !reflect.DeepEqual(cfg.Telemetry, want) || cfg.Telemetry.Configured() {
		t.Fatalf("Telemetry = %+v, want grpc and no destination", cfg.Telemetry)
	}
}

// Configured is true exactly when any endpoint is set: a credential source
// alone is no destination, and otlp_protocol plays no part.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source table
func TestTelemetryConfiguredWhenAnyEndpointIsSet(t *testing.T) {
	vaultOnly := Telemetry{VaultAddress: telemetryVault, VaultSecret: telemetrySecret, VaultField: telemetryField,
		OTLPProtocol: TelemetryProtocolGRPC}
	if vaultOnly.Configured() {
		t.Fatalf("Configured() = true without an endpoint: %+v", vaultOnly)
	}
	for name, set := range map[string]func(*Telemetry){
		"otlp_endpoint":    func(t *Telemetry) { t.OTLPEndpoint = telemetryEndpoint },
		"traces_endpoint":  func(t *Telemetry) { t.TracesEndpoint = telemetryEndpoint },
		"metrics_endpoint": func(t *Telemetry) { t.MetricsEndpoint = telemetryEndpoint },
		"logs_endpoint":    func(t *Telemetry) { t.LogsEndpoint = telemetryEndpoint },
	} {
		one := Telemetry{}
		set(&one)
		if !one.Configured() {
			t.Errorf("Configured() = false with only %s set", name)
		}
	}
}

// Every key below [telemetry], however deep and in whatever spelling, makes
// the table defined: refused in the committed layer, accepted in the trusted
// home-local one. A scalar telemetry is left to the decoder, and still fails.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryNestedKeysRefused(t *testing.T) {
	isolateEnv(t)
	bodies := []string{
		"[telemetry.sub]\nk = 1\n",
		"telemetry.sub.k = 1\n",
		"[[telemetry.arr]]\nk = 1\n",
		"telemetry = {sub = {k = 1}}\n",
	}
	for _, body := range bodies {
		_, path, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, path, "telemetry.", LocalLayerName, NeutralConfigRelPath)

		// The home-local layer is outside every repository tree and trusted by
		// validation: it may define the table, and the decoder judges the shape.
		root := newRepo(t)
		write(t, root, LocalConfigRelPath, body)
		if _, err := Load(root, ""); err != nil {
			requireRefusalNaming(t, body, err, "telemetry")
			if strings.Contains(err.Error(), "may only be set in the local layer") {
				t.Errorf("the home-local layer was refused as if it were committed: %v", err)
			}
		}
	}
	_, _, err := loadLayer(t, NeutralConfigRelPath, "telemetry = 1\n")
	requireRefusalNaming(t, "telemetry = 1", err, "telemetry")
}

// telemetryRefusedEscapes is every code point isHTTPSURLWithHost refuses that
// a test spells out, as TOML \uXXXX escapes (the Go source stays ASCII): all
// twelve unicode.Bidi_Control code points, then format (Cf) characters that
// are not bidi controls, a C1 control and the line/paragraph separators
// (tevel-k1swsz.31).
var telemetryRefusedEscapes = []string{
	`\u061c`, `\u200e`, `\u200f`, `\u202a`, `\u202b`, `\u202c`, `\u202d`, `\u202e`,
	`\u2066`, `\u2067`, `\u2068`, `\u2069`,
	`\u200b`, `\u200d`, `\u2060`, `\ufeff`, `\u00ad`, `\u0085`, `\u2028`, `\u2029`,
}

// TestTelemetryRefusedEscapesCoverBidiControl pins that the first twelve
// telemetryRefusedEscapes are exactly unicode.Bidi_Control, so the refusal
// test loops every bidi control rather than a sample.
func TestTelemetryRefusedEscapesCoverBidiControl(t *testing.T) {
	var want []string
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if unicode.Is(unicode.Bidi_Control, r) {
			want = append(want, fmt.Sprintf(`\u%04x`, r))
		}
	}
	if got := telemetryRefusedEscapes[:len(want)]; !reflect.DeepEqual(got, want) {
		t.Fatalf("bidi escapes = %q, want %q", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryDisplayUnsafeRefused(t *testing.T) {
	isolateEnv(t)
	table := func(endpoint, vault string) string {
		return "[telemetry]\notlp_endpoint = \"" + endpoint + "\"\nvault_address = \"" + vault + "\"\n" +
			"vault_secret = \"" + telemetrySecret + "\"\nvault_field = \"" + telemetryField + "\"\n"
	}
	for _, esc := range telemetryRefusedEscapes {
		for _, tc := range []struct{ name, body, key string }{
			{"endpoint host", table("https://otlp.sent"+esc+"inel.test/otlp", telemetryVault), "telemetry.otlp_endpoint"},
			{"endpoint path", table("https://otlp.sentinel.test/ot"+esc+"lp", telemetryVault), "telemetry.otlp_endpoint"},
			{"vault address", table(telemetryEndpoint, "https://vault.sent"+esc+"inel.test"), "telemetry.vault_address"},
		} {
			t.Run(tc.name+" "+esc, func(t *testing.T) {
				explicit := filepath.Join(t.TempDir(), "explicit.toml")
				write(t, filepath.Dir(explicit), filepath.Base(explicit), tc.body)
				_, err := Load(newRepo(t), explicit)
				requireRefusalNaming(t, tc.body, err, tc.key)
				if !strings.Contains(err.Error(), "no bidi control, format, control or line/paragraph separator character") {
					t.Fatalf("refusal %q does not name the rule", err)
				}
				if strings.Contains(err.Error(), "sent") && strings.Contains(err.Error(), "inel.test") {
					t.Fatalf("refusal %q echoes the value", err)
				}
			})
		}
	}
	for _, tc := range []struct{ name, body, key string }{
		{"endpoint host", table("https://otlp.sent%E2%80%AEinel.test/otlp", telemetryVault), "telemetry.otlp_endpoint"},
		{"vault address", table(telemetryEndpoint, "https://vault.sent%E2%80%AEinel.test"), "telemetry.vault_address"},
		{"endpoint host zero-width space", table("https://otlp.sent%E2%80%8Binel.test/otlp", telemetryVault), "telemetry.otlp_endpoint"},
		{"vault address BOM", table(telemetryEndpoint, "https://vault.sent%EF%BB%BFinel.test"), "telemetry.vault_address"},
		{"endpoint host line separator", table("https://otlp.sent%E2%80%A8inel.test/otlp", telemetryVault), "telemetry.otlp_endpoint"},
	} {
		t.Run("percent-encoded "+tc.name, func(t *testing.T) {
			explicit := filepath.Join(t.TempDir(), "explicit.toml")
			write(t, filepath.Dir(explicit), filepath.Base(explicit), tc.body)
			_, err := Load(newRepo(t), explicit)
			requireRefusalNaming(t, tc.body, err, tc.key)
			if !strings.Contains(err.Error(), "no bidi control, format, control or line/paragraph separator character") {
				t.Fatalf("refusal %q does not name the rule", err)
			}
			if strings.Contains(err.Error(), "%E2") || strings.Contains(err.Error(), "inel.test") {
				t.Fatalf("refusal %q echoes the value", err)
			}
		})
	}
	t.Run("clean table loads", func(t *testing.T) {
		explicit := filepath.Join(t.TempDir(), "explicit.toml")
		write(t, filepath.Dir(explicit), filepath.Base(explicit), completeTelemetryTable)
		if _, err := Load(newRepo(t), explicit); err != nil {
			t.Fatal(err)
		}
	})
}

// writeExplicit writes body to a fresh explicit layer and returns its path.
func writeExplicit(t *testing.T, body string) string {
	t.Helper()
	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), body)
	return explicit
}

// loadTelemetry loads body as an explicit layer of a fresh repository.
func loadTelemetry(t *testing.T, body string) (Telemetry, error) {
	t.Helper()
	isolateEnv(t)
	cfg, err := Load(newRepo(t), writeExplicit(t, body))
	return cfg.Telemetry, err
}

// Every new key decodes; an endpoint alone takes every other default.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryNewKeysDecode(t *testing.T) {
	got, err := loadTelemetry(t, "[telemetry]\notlp_endpoint = \""+telemetryEndpoint+"\"\n")
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultTelemetry()
	want.OTLPEndpoint = telemetryEndpoint
	if !reflect.DeepEqual(got, want) || !got.Configured() || got.CredentialSource() != "" {
		t.Fatalf("endpoint alone = %+v (source %q), want %+v", got, got.CredentialSource(), want)
	}

	body := `[telemetry]
enabled = false
otlp_protocol = "grpc"
traces_endpoint = "https://traces.example.test"
metrics_endpoint = "http://127.0.0.1:4317"
logs_endpoint = "http://[::1]:4317"
traces_enabled = false
metrics_enabled = false
logs_enabled = false
credential_env = "DD_API_KEY"
credential_header = "DD-API-KEY"
credential_prefix = ""
local_log_max_bytes = 0
[telemetry.headers]
X-Team = "platform"
authorization = "static"
`
	got, err = loadTelemetry(t, body)
	if err != nil {
		t.Fatal(err)
	}
	want = Telemetry{
		OTLPProtocol:   TelemetryProtocolGRPC,
		TracesEndpoint: "https://traces.example.test", MetricsEndpoint: "http://127.0.0.1:4317",
		LogsEndpoint:  "http://[::1]:4317",
		CredentialEnv: "DD_API_KEY", CredentialHeader: "DD-API-KEY",
		Headers: map[string]string{"X-Team": "platform", "authorization": "static"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Telemetry = %+v, want %+v", got, want)
	}
	if !got.Configured() || got.CredentialSource() != "env" || got.LocalAttributes != nil || got.CommittedAttributes != nil {
		t.Fatalf("Configured %v, source %q, attributes %v/%v", got.Configured(), got.CredentialSource(),
			got.LocalAttributes, got.CommittedAttributes)
	}

	got, err = loadTelemetry(t, "[telemetry]\nlogs_endpoint = \"https://l.example.test\"\n"+
		"credential_file = \"/run/secrets/otlp\"\nlocal_log_max_bytes = 5\n")
	if err != nil {
		t.Fatal(err)
	}
	if got.CredentialSource() != "file" || got.CredentialFile != "/run/secrets/otlp" || got.LocalLogMaxBytes != 5 {
		t.Fatalf("file source = %+v", got)
	}
}

// Each refusal names the key and never echoes the value (every value below
// carries "sentinel" or is otherwise distinctive).
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryRoutingRefusals(t *testing.T) {
	const ep = "otlp_endpoint = \"https://otlp.example.test\"\n"
	for _, tc := range []struct {
		name, body string
		keys       []string
		value      string
	}{
		{"credential_env without endpoint", "credential_env = \"SENTINEL_VAR\"\n",
			[]string{"telemetry.credential_env", "needs an endpoint"}, "SENTINEL_VAR"},
		{"credential_file without endpoint", "credential_file = \"/sentinel/file\"\n",
			[]string{"telemetry.credential_file", "needs an endpoint"}, "/sentinel/file"},
		{"vault source without endpoint", "vault_address = \"https://vault.sentinel.test\"\n" +
			"vault_secret = \"kv/sentinel\"\nvault_field = \"sentinel\"\n",
			[]string{"telemetry.vault_address", "needs an endpoint"}, "sentinel"},
		{"credential_header without endpoint", "credential_header = \"X-Sentinel\"\n",
			[]string{"telemetry.credential_header", "needs an endpoint"}, "X-Sentinel"},
		{"credential_prefix without endpoint", "credential_prefix = \"Sentinel \"\n",
			[]string{"telemetry.credential_prefix", "needs an endpoint"}, "Sentinel"},
		{"static header without endpoint", "[telemetry.headers]\nX-A = \"sentinel-value\"\n",
			[]string{"telemetry.headers", "needs an endpoint"}, "sentinel-value"},
		{"two credential sources", "credential_env = \"SENTINEL_VAR\"\ncredential_file = \"/sentinel/file\"\n",
			[]string{"telemetry.credential_env", "telemetry.credential_file", "at most one"}, "sentinel"},
		{"vault and env", ep + "credential_env = \"SENTINEL_VAR\"\nvault_address = \"https://vault.sentinel.test\"\n" +
			"vault_secret = \"kv/sentinel\"\nvault_field = \"sentinel\"\n",
			[]string{"telemetry.vault_address", "telemetry.credential_env", "at most one"}, "sentinel"},
		{"partial vault triple", ep + "vault_address = \"https://vault.sentinel.test\"\nvault_field = \"sentinel\"\n",
			[]string{"telemetry.vault_secret must be set"}, "sentinel"},
		{"header equals default credential header", ep + "credential_env = \"SENTINEL_VAR\"\n" +
			"[telemetry.headers]\nauthorization = \"sentinel-value\"\n",
			[]string{"telemetry.headers.authorization", "telemetry.credential_header"}, "sentinel"},
		{"header equals custom credential header", ep + "credential_file = \"/sentinel/file\"\n" +
			"credential_header = \"X-Key\"\n[telemetry.headers]\nx-KEY = \"sentinel-value\"\n",
			[]string{"telemetry.headers.x-KEY", "telemetry.credential_header"}, "sentinel"},
		{"cleartext otlp_endpoint", "otlp_endpoint = \"http://sentinel.example.test\"\n",
			[]string{"telemetry.otlp_endpoint"}, "sentinel"},
		{"cleartext traces_endpoint", "traces_endpoint = \"http://sentinel.example.test\"\n",
			[]string{"telemetry.traces_endpoint"}, "sentinel"},
		{"cleartext metrics_endpoint", "metrics_endpoint = \"http://10.0.0.1/sentinel\"\n",
			[]string{"telemetry.metrics_endpoint"}, "sentinel"},
		{"cleartext logs_endpoint", "logs_endpoint = \"http://localhost.sentinel\"\n",
			[]string{"telemetry.logs_endpoint"}, "sentinel"},
		{"unknown protocol", ep + "otlp_protocol = \"sentinel/json\"\n",
			[]string{"telemetry.otlp_protocol"}, "sentinel"},
		{"negative local_log_max_bytes", "local_log_max_bytes = -424242424242\n",
			[]string{"telemetry.local_log_max_bytes"}, "424242424242"},
		{"credential_env not a variable name", ep + "credential_env = \"SENTINEL-VAR\"\n",
			[]string{"telemetry.credential_env"}, "SENTINEL"},
		{"relative credential_file", ep + "credential_file = \"sentinel/file\"\n",
			[]string{"telemetry.credential_file"}, "sentinel"},
		{"bad credential_header", ep + "credential_header = \"X Sentinel\"\n",
			[]string{"telemetry.credential_header"}, "Sentinel"},
		{"credential_prefix with a line break", ep + "credential_prefix = \"Sentinel\\n\"\n",
			[]string{"telemetry.credential_prefix"}, "Sentinel"},
		{"header name not a token", ep + "[telemetry.headers]\n\"X Sentinel\" = \"v\"\n",
			[]string{"telemetry.headers key"}, "\"v\""},
		{"header value with a newline", ep + "[telemetry.headers]\nX-A = \"sentinel\\nvalue\"\n",
			[]string{"telemetry.headers.X-A"}, "sentinel"},
		{"header value with a format character", ep + "[telemetry.headers]\nX-A = \"sentinel\\u200bvalue\"\n",
			[]string{"telemetry.headers.X-A"}, "sentinel"},
		{"header value with a line separator", ep + "[telemetry.headers]\nX-A = \"sentinel\\u2028value\"\n",
			[]string{"telemetry.headers.X-A"}, "sentinel"},
		{"header value with surrounding space", ep + "[telemetry.headers]\nX-A = \" sentinel\"\n",
			[]string{"telemetry.headers.X-A"}, "sentinel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "[telemetry]\n" + tc.body
			_, err := loadTelemetry(t, body)
			requireRefusalNaming(t, body, err, tc.keys...)
			if strings.Contains(err.Error(), tc.value) {
				t.Fatalf("refusal %q echoes the value %q", err, tc.value)
			}
		})
	}
}

// A static header named like credential_header is fine with no credential
// source, and loopback endpoints need no credential.
func TestTelemetryHeaderAndLoopbackAccepted(t *testing.T) {
	for _, body := range []string{
		"otlp_endpoint = \"http://127.0.0.1:4318\"\n",
		"traces_endpoint = \"http://localhost:4318/v1/traces\"\n",
		"otlp_endpoint = \"https://gw.example.test\"\n[telemetry.headers]\nAuthorization = \"Basic abc\"\n",
		"otlp_endpoint = \"https://gw.example.test\"\ncredential_env = \"TOKEN\"\ncredential_header = \"X-Key\"\n" +
			"[telemetry.headers]\nAuthorization = \"Basic abc\"\n",
	} {
		got, err := loadTelemetry(t, "[telemetry]\n"+body)
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		if !got.Configured() {
			t.Fatalf("Load(%q): not configured", body)
		}
	}
}

// Under otlp_protocol grpc the headers travel as gRPC metadata, so a header
// grpc-go would reject (a key outside 0-9, a-z, '-', '_', '.' after ASCII
// lowercasing, or a non-binary value outside printable ASCII) is refused,
// naming the key and not the value; the same table loads under http/protobuf.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryGRPCRefusesHeadersMetadataCannotCarry(t *testing.T) {
	const ep = "otlp_endpoint = \"https://gw.example.test:4317\"\n"
	for _, tc := range []struct {
		name, body string
		keys       []string
		value      string
	}{
		{"static header name with '+'", ep + "[telemetry.headers]\n\"X+Sentinel\" = \"v\"\n",
			[]string{"telemetry.headers key", "gRPC metadata key"}, "\"v\""},
		{"static header name with '!'", ep + "[telemetry.headers]\n\"X!A\" = \"v\"\n",
			[]string{"telemetry.headers key", "gRPC metadata key"}, "\"v\""},
		{"static header value non-ASCII", ep + "[telemetry.headers]\nX-A = \"sentinel\u00e9value\"\n",
			[]string{"telemetry.headers.X-A", "printable ASCII"}, "sentinel"},
		{"credential_header with '+'", ep + "credential_env = \"TOKEN\"\ncredential_header = \"X+Sentinel\"\n",
			[]string{"telemetry.credential_header", "gRPC metadata key"}, "Sentinel"},
		{"credential_prefix non-ASCII", ep + "credential_env = \"TOKEN\"\ncredential_prefix = \"Sentinel\u00e9 \"\n",
			[]string{"telemetry.credential_prefix", "printable ASCII"}, "Sentinel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "[telemetry]\notlp_protocol = \"grpc\"\n" + tc.body
			_, err := loadTelemetry(t, body)
			requireRefusalNaming(t, body, err, tc.keys...)
			if strings.Contains(err.Error(), tc.value) {
				t.Fatalf("refusal %q echoes the value %q", err, tc.value)
			}
			httpBody := "[telemetry]\notlp_protocol = \"http/protobuf\"\n" + tc.body
			if _, err := loadTelemetry(t, httpBody); err != nil {
				t.Fatalf("Load(%q) under http/protobuf: %v", httpBody, err)
			}
		})
	}
}

// Under grpc a header grpc-go accepts loads: an uppercase name (folded), a
// binary (-bin) header with a non-ASCII value, a non-ASCII credential_prefix
// before a -bin credential_header, and a credential_header grpc-go would
// reject while no credential source sends it.
func TestTelemetryGRPCAcceptsHeadersMetadataCarries(t *testing.T) {
	const ep = "otlp_protocol = \"grpc\"\notlp_endpoint = \"https://gw.example.test:4317\"\n"
	for _, body := range []string{
		ep + "[telemetry.headers]\n\"X-Team_1.A\" = \"platform team\"\n",
		ep + "[telemetry.headers]\n\"X-Trace-BIN\" = \"\u00e9\"\n",
		ep + "credential_env = \"TOKEN\"\ncredential_header = \"X-Key-bin\"\ncredential_prefix = \"\u00e9\"\n",
		ep + "credential_header = \"X+Key\"\n",
	} {
		if _, err := loadTelemetry(t, "[telemetry]\n"+body); err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
	}
}

// enabled (and [telemetry.attributes]) are committable; every local-only key
// stays refused in the committed layer in every spelling (pinned by
// TestTelemetryCommittedLayerRefusedInEveryForm over localOnlyTelemetryKeys).
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source is local-only
func TestTelemetryCommittedKillSwitchLoads(t *testing.T) {
	for _, body := range []string{
		"[telemetry]\nenabled = false\n",
		"telemetry.enabled = false\n",
		"telemetry = {enabled = false}\n",
	} {
		cfg := mustLoad(t, body)
		if cfg.Telemetry.Enabled {
			t.Fatalf("committed %q: Enabled = true", body)
		}
	}
	// Combined with a local-only key, that key is still refused.
	body := "[telemetry]\nenabled = false\ncredential_env = \"SENTINEL_VAR\"\n"
	_, path, err := loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "telemetry.credential_env", LocalLayerName)
	// A case variant is not the committable key.
	body = "[telemetry]\nENABLED = false\n"
	_, path, err = loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "telemetry.ENABLED", LocalLayerName)
}

// Only telemetry.enabled itself is committable: a key nested below it is
// refused by the committed-layer rule, naming the key and never its value, in
// every TOML spelling.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source is local-only
func TestTelemetryCommittedKeyBelowEnabledRefused(t *testing.T) {
	isolateEnv(t)
	for _, body := range []string{
		"[telemetry.enabled]\nx = \"sentinel-nested\"\n",
		"telemetry.enabled.x = \"sentinel-nested\"\n",
		"telemetry = {enabled = {x = \"sentinel-nested\"}}\n",
		"[telemetry]\nenabled.x = \"sentinel-nested\"\n",
	} {
		_, path, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, path, "telemetry.enabled.x", LocalLayerName, NeutralConfigRelPath)
		if strings.Contains(err.Error(), "sentinel-nested") {
			t.Fatalf("refusal echoes a value: %v", err)
		}
	}
}

// [telemetry.attributes] passes the committed-layer rule and, decoded by
// config-telemetry-schema, loads in every layer (telemetry_attributes_test.go
// pins its classes and bounds).
func TestTelemetryAttributesCommittable(t *testing.T) {
	for _, body := range []string{
		"[telemetry.attributes]\nteam = \"sentinel\"\n",
		"telemetry.attributes.team = \"sentinel\"\n",
	} {
		if _, _, err := loadLayer(t, NeutralConfigRelPath, body); err != nil {
			t.Fatalf("committed Load(%q): %v", body, err)
		}
		if _, err := loadTelemetry(t, body); err != nil {
			t.Fatalf("explicit Load(%q): %v", body, err)
		}
	}
}

// enabled resolves by ordinary layer order: a local false beats a committed
// true, and a local true beats a committed false.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source is local-only
func TestTelemetryEnabledLayerOrder(t *testing.T) {
	for _, tc := range []struct {
		committed, local string
		want             bool
	}{
		{"true", "false", false},
		{"false", "true", true},
	} {
		repo := newRepo(t)
		write(t, repo, NeutralConfigRelPath, "[telemetry]\nenabled = "+tc.committed+"\n")
		write(t, repo, LocalConfigRelPath, "[telemetry]\nenabled = "+tc.local+"\n")
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Telemetry.Enabled != tc.want {
			t.Fatalf("committed %s, local %s: Enabled = %v", tc.committed, tc.local, cfg.Telemetry.Enabled)
		}
	}
}

// [telemetry.headers] merges across layers key by key, like other tables.
func TestTelemetryHeadersMergeAcrossLayers(t *testing.T) {
	isolateEnv(t)
	repo := newRepo(t)
	envPath := filepath.Join(t.TempDir(), "env.toml")
	write(t, filepath.Dir(envPath), filepath.Base(envPath),
		"[telemetry]\notlp_endpoint = \"https://gw.example.test\"\n[telemetry.headers]\nX-A = \"1\"\nX-B = \"2\"\n")
	t.Setenv(ConfigPathEnv, envPath)
	cfg, err := Load(repo, writeExplicit(t, "[telemetry.headers]\nX-B = \"3\"\nX-C = \"4\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"X-A": "1", "X-B": "3", "X-C": "4"}
	if !reflect.DeepEqual(cfg.Telemetry.Headers, want) {
		t.Fatalf("Headers = %v, want %v", cfg.Telemetry.Headers, want)
	}
}

// ValidateTelemetry keeps today's meaning for a Telemetry built from today's
// keys only (the seed's input): the zero credential_header/prefix are judged
// as their defaults, and the result keeps the fields as given.
func TestTelemetryValidateTodaysKeysOnly(t *testing.T) {
	in := Telemetry{OTLPEndpoint: telemetryEndpoint, VaultAddress: telemetryVault,
		VaultSecret: telemetrySecret, VaultField: telemetryField}
	got, err := ValidateTelemetry(in)
	if err != nil {
		t.Fatal(err)
	}
	in.OTLPProtocol = TelemetryProtocolHTTPProtobuf
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("ValidateTelemetry = %+v, want %+v", got, in)
	}
	if got, err := ValidateTelemetry(Telemetry{}); err != nil || got.Configured() {
		t.Fatalf("ValidateTelemetry(empty) = %+v, %v", got, err)
	}
	if _, err := ValidateTelemetry(Telemetry{VaultField: telemetryField}); err == nil {
		t.Fatal("a partial vault triple was accepted")
	}
}

// TestTelemetryEndpointRuleAgreesWithSharedVectors runs every endpoint case of
// the shared user-config vectors through the configuration validator, as each
// of the four endpoint keys, and through this package's mirror of
// telemetry.otlpEndpointProtected: the validator must give config_allowed and
// the mirror allowed (the telemetry package's own verdict, which its tests
// pin), so the config rule and the runtime rule cannot drift.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry source keys are validated
func TestTelemetryEndpointRuleAgreesWithSharedVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "telemetry", "testdata", "user-config-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		EndpointCases []struct {
			Name          string `json:"name"`
			Endpoint      string `json:"endpoint"`
			Allowed       *bool  `json:"allowed"`
			ConfigAllowed *bool  `json:"config_allowed"`
		} `json:"endpoint_cases"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.EndpointCases) == 0 {
		t.Fatal("no endpoint_cases in the shared vectors")
	}
	for _, c := range vectors.EndpointCases {
		if c.Allowed == nil || c.ConfigAllowed == nil {
			t.Fatalf("endpoint case %q lacks allowed or config_allowed", c.Name)
		}
		if got := otlpEndpointProtected(c.Endpoint); got != *c.Allowed {
			t.Errorf("%s: otlpEndpointProtected(%q) = %v, want %v", c.Name, c.Endpoint, got, *c.Allowed)
		}
		for key, set := range map[string]func(*Telemetry){
			"otlp_endpoint":    func(t *Telemetry) { t.OTLPEndpoint = c.Endpoint },
			"traces_endpoint":  func(t *Telemetry) { t.TracesEndpoint = c.Endpoint },
			"metrics_endpoint": func(t *Telemetry) { t.MetricsEndpoint = c.Endpoint },
			"logs_endpoint":    func(t *Telemetry) { t.LogsEndpoint = c.Endpoint },
		} {
			section := DefaultTelemetry()
			set(&section)
			_, err := validateTelemetry(section)
			if (err == nil) != *c.ConfigAllowed {
				t.Errorf("%s as %s: validateTelemetry error = %v, want allowed %v", c.Name, key, err, *c.ConfigAllowed)
			}
			if err != nil && !strings.Contains(err.Error(), "telemetry."+key) {
				t.Errorf("%s as %s: refusal %q does not name the key", c.Name, key, err)
			}
		}
	}
}

// TestTelemetryHeadersAgreeWithRenderOTLPFile pins that every static header
// and credential header the validator accepts is one telemetry.RenderOTLPFile
// encodes, and that each header refusal RenderOTLPFile makes (a name that is
// no token, surrounding space, a credential collision) the validator makes
// first. The validator is stricter on purpose: it also refuses control,
// format and separator characters RenderOTLPFile would percent-encode.
func TestTelemetryHeadersAgreeWithRenderOTLPFile(t *testing.T) {
	for _, tc := range []struct {
		name, credHeader, header, value string
		accepted                        bool
	}{
		{"plain", "Authorization", "X-Team", "platform", true},
		{"empty value", "Authorization", "X-Empty", "", true},
		{"token punctuation", "Authorization", "X!#$%&'*+-.^_`|~1", "v", true},
		{"value with inner space and comma", "Authorization", "X-A", "a b,c=d", true},
		{"custom credential header", "DD-API-KEY", "Authorization", "Basic x", true},
		{"name with a space", "Authorization", "X A", "v", false},
		{"non-ASCII name", "Authorization", "X-\u00e9", "v", false},
		{"empty name", "Authorization", "", "v", false},
		{"leading space", "Authorization", "X-A", " v", false},
		{"no-break space", "Authorization", "X-A", "v\u00a0", false},
		{"collision", "Authorization", "AUTHORIZATION", "v", false},
		{"custom collision", "X-Key", "x-key", "v", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			section := DefaultTelemetry()
			section.OTLPEndpoint = "https://gw.example.test"
			section.CredentialEnv = "TOKEN"
			section.CredentialHeader = tc.credHeader
			section.Headers = map[string]string{tc.header: tc.value}
			_, err := validateTelemetry(section)
			_, renderErr := telemetry.RenderOTLPFile(telemetry.FileConfig{
				Endpoint: section.OTLPEndpoint, Protocol: section.OTLPProtocol,
				CredentialHeader: tc.credHeader, CredentialValue: section.CredentialPrefix + "token",
				Headers: section.Headers,
			})
			if (err == nil) != tc.accepted {
				t.Fatalf("validateTelemetry error = %v, want accepted %v", err, tc.accepted)
			}
			if (renderErr == nil) != tc.accepted {
				t.Fatalf("RenderOTLPFile error = %v, want accepted %v", renderErr, tc.accepted)
			}
		})
	}
	// Refused by the validator only: characters RenderOTLPFile would encode.
	for _, value := range []string{"a\nb", "a\u200bb", "a\u2028b", "a\u202eb", "a\x00b"} {
		section := DefaultTelemetry()
		section.OTLPEndpoint = "https://gw.example.test"
		section.Headers = map[string]string{"X-A": value}
		if _, err := validateTelemetry(section); err == nil {
			t.Errorf("header value %+q accepted", value)
		}
	}
}

// The retired [telemetry] namespace key is an unknown key in every layer: Load refuses it
// naming telemetry.namespace, whatever the value.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry has one namespace and no `[telemetry] namespace` key
func TestTelemetryNamespaceKeyIsRefused(t *testing.T) {
	for _, rel := range []string{NeutralConfigRelPath, LocalConfigRelPath} {
		repo := newRepo(t)
		write(t, repo, rel, "[telemetry]\nnamespace = \"lotan\"\n")
		_, err := Load(repo, "")
		requireConfigError(t, err)
		if !strings.Contains(err.Error(), "telemetry.namespace") {
			t.Errorf("%s: Load error = %v, want one naming telemetry.namespace", rel, err)
		}
	}
}
