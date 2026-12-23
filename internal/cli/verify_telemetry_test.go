package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/telemetry"
)

// verifyTelemetryEnv installs into a fresh repo with the pi harness dir and the
// XDG config home redirected to temp dirs; it returns them and the OTLP path.
func verifyTelemetryEnv(t *testing.T) (repo, pi, otlp string) {
	t.Helper()
	repo, _ = verifyEnv(t)
	pi, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	xdg, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", pi)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	return repo, pi, filepath.Join(xdg, "lotan", "otlp.env")
}

// The subtests are ordered: each builds on the state the previous one left.
// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports telemetry status informationally
func TestVerifyReportsHarnessBundleMissingAndTelemetryStatus(t *testing.T) {
	repo, pi, otlp := verifyTelemetryEnv(t)

	t.Run("no file", func(t *testing.T) {
		// Clean install, no OTLP file: exit 0, informational telemetry only.
		code, out, errs := runCapture(t, "--repo", repo, "verify")
		if code != exitOK || errs != "" || !strings.Contains(out, "telemetry: not configured (no-file)\ntiers: ") || !strings.HasSuffix(strings.TrimSpace(out), "\nbilling: subscription") {
			t.Fatalf("text: %d %q %q", code, out, errs)
		}
		code, out, _ = runCapture(t, "--repo", repo, "--json", "verify")
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil || code != exitOK {
			t.Fatalf("json: %d %v", code, err)
		}
		var tel map[string]any
		if err := json.Unmarshal(raw["telemetry"], &tel); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"configured": false, "path": otlp, "endpoint": "", "reason": "no-file", "disabled": false, "credential_source": "none"}
		if !reflect.DeepEqual(tel, want) {
			t.Fatalf("telemetry = %v, want %v", tel, want)
		}
	})

	telJSON := func(t *testing.T) map[string]any {
		t.Helper()
		code, out, _ := runCapture(t, "--repo", repo, "--json", "verify")
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil || code != exitOK {
			t.Fatalf("json: %d %v", code, err)
		}
		var tel map[string]any
		if err := json.Unmarshal(raw["telemetry"], &tel); err != nil {
			t.Fatal(err)
		}
		return tel
	}

	t.Run("configured", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20x\n"
		if err := telemetry.WriteOTLPFile(otlp, []byte(content)); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if code != exitOK || !strings.Contains(out, "telemetry: configured (otlp.example.invalid, source file)\ntiers: ") || !strings.HasSuffix(strings.TrimSpace(out), "\nbilling: subscription") {
			t.Fatalf("configured: %d %q", code, out)
		}
		want := map[string]any{"configured": true, "path": otlp, "endpoint": "otlp.example.invalid", "reason": "", "disabled": false, "credential_source": "none"}
		if tel := telJSON(t); !reflect.DeepEqual(tel, want) {
			t.Fatalf("telemetry = %v, want %v", tel, want)
		}
	})

	t.Run("refused", func(t *testing.T) {
		if err := os.Chmod(otlp, 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runCapture(t, "--repo", repo, "verify")
		if code != exitOK || !strings.Contains(out, "telemetry: not configured (existing-file-refused)\ntiers: ") || !strings.HasSuffix(strings.TrimSpace(out), "\nbilling: subscription") {
			t.Fatalf("refused: %d %q", code, out)
		}
		want := map[string]any{"configured": false, "path": otlp, "endpoint": "", "reason": "existing-file-refused", "disabled": false, "credential_source": "none"}
		if tel := telJSON(t); !reflect.DeepEqual(tel, want) {
			t.Fatalf("telemetry = %v, want %v", tel, want)
		}
	})

	t.Run("bundle deleted", func(t *testing.T) {
		// Deleting the bundle is drift at the user scope, the only scope that
		// installs and judges it.
		if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes", "--user"); code != exitOK {
			t.Fatalf("init --user %d %q", code, errs)
		}
		if err := os.Remove(filepath.Join(pi, "extensions", "lotan", "index.js")); err != nil {
			t.Fatal(err)
		}
		code, out, _ := runCapture(t, "--repo", repo, "--json", "verify", "--user")
		var doc verifyPayload
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		state := ""
		for _, a := range doc.Assets {
			if a.Path == ".lotan/harness/pi/extensions/lotan/index.js" {
				state = a.State
			}
		}
		if code != exitDrift || state != "missing" {
			t.Fatalf("code %d state %q", code, state)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports telemetry status informationally
func TestVerifyTelemetryNoConfigPath(t *testing.T) {
	verifyEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "relative-home")
	got := runVerifyTelemetry(config.Config{}, errors.New("no configuration"))
	if got != (verifyTelemetry{Reason: "no-config-path"}) {
		t.Fatalf("runVerifyTelemetry = %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var tel map[string]any
	if err := json.Unmarshal(b, &tel); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"configured": false, "path": "", "endpoint": "", "reason": "no-config-path", "disabled": false, "credential_source": ""}
	if !reflect.DeepEqual(tel, want) {
		t.Fatalf("json = %v, want %v", tel, want)
	}
	if line := got.line(); line != "telemetry: not configured (no-config-path)" {
		t.Fatalf("line = %q", line)
	}
	// CLI level: install while the env still resolves, then verify with none.
	repo, _, _ := verifyTelemetryEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "relative-home")
	code, out, errs := runCapture(t, "--repo", repo, "verify")
	// With no home the configuration cannot load, which is a tiers refusal.
	if code != exitDrift || !strings.Contains(out, "telemetry: not configured (no-config-path)\ntiers: error: ") {
		t.Fatalf("verify: %d %q %q", code, out, errs)
	}
}

func TestVerifyTelemetryBidiHostScrubbed(t *testing.T) {
	repo, _, otlp := verifyTelemetryEnv(t)
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://ev\u202elive.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20x\n"
	if err := telemetry.WriteOTLPFile(otlp, []byte(content)); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{{"verify"}, {"--json", "verify"}} {
		code, out, _ := runCapture(t, append([]string{"--repo", repo}, argv...)...)
		if code != exitOK || strings.Contains(out, "\u202e") || strings.Contains(out, `\u202e`) || !strings.Contains(out, "evlive.example.invalid") {
			t.Fatalf("%v: %d %q", argv, code, out)
		}
	}
}

// verifyTelemetryJSON runs verify (text and --json) with argv's global options
// and returns its text output and the decoded telemetry object.
func verifyTelemetryJSON(t *testing.T, global ...string) (string, map[string]any) {
	t.Helper()
	return verifyTelemetryJSONExit(t, exitOK, global...)
}

// verifyTelemetryJSONExit is verifyTelemetryJSON for a run expected to exit wantCode.
func verifyTelemetryJSONExit(t *testing.T, wantCode int, global ...string) (string, map[string]any) {
	t.Helper()
	code, text, errs := runCapture(t, append(global, "verify")...)
	if code != wantCode {
		t.Fatalf("verify text: %d %q", code, errs)
	}
	code, out, errs := runCapture(t, append(global, "--json", "verify")...)
	if code != wantCode {
		t.Fatalf("verify json: %d %q", code, errs)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	var tel map[string]any
	if err := json.Unmarshal(raw["telemetry"], &tel); err != nil {
		t.Fatal(err)
	}
	return text + out, tel
}

// TestVerifyTelemetryDisabledMarker: a marker file is reported as disabled,
// distinct from configured and from not configured, and no file value other
// than an endpoint host is printed.
// @spec-ref: openspec/specs/lotan/cli/spec.md#verify reports telemetry status informationally
func TestVerifyTelemetryDisabledMarker(t *testing.T) {
	repo, _, otlp := verifyTelemetryEnv(t)
	content := "LOTAN_TELEMETRY_DISABLED=true\nLOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=team=attr-SENTINEL\nLOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=4242\n"
	if err := telemetry.WriteOTLPFile(otlp, []byte(content)); err != nil {
		t.Fatal(err)
	}
	all, tel := verifyTelemetryJSON(t, "--repo", repo)
	if !strings.Contains(all, "\ntelemetry: disabled\n") {
		t.Fatalf("text lacks the disabled line: %q", all)
	}
	want := map[string]any{"configured": false, "disabled": true, "path": otlp, "endpoint": "", "reason": "", "credential_source": "none"}
	if !reflect.DeepEqual(tel, want) {
		t.Fatalf("telemetry = %v, want %v", tel, want)
	}
	for _, v := range []string{"attr-SENTINEL", "4242"} {
		if strings.Contains(all, v) {
			t.Errorf("verify printed the file value %q", v)
		}
	}
}

// TestVerifyTelemetryFileShapes: per-signal-only and attributes-only files.
func TestVerifyTelemetryFileShapes(t *testing.T) {
	repo, _, otlp := verifyTelemetryEnv(t)
	for _, c := range []struct {
		name, content, line string
		want                map[string]any
	}{
		{
			"per-signal endpoint only",
			"OTEL_EXPORTER_OTLP_HEADERS=X-Key=hdr-SENTINEL\nOTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://logs.example.invalid/v1/logs\n",
			"telemetry: configured (logs.example.invalid, source file)",
			map[string]any{"configured": true, "disabled": false, "path": otlp, "endpoint": "logs.example.invalid", "reason": "", "credential_source": "none"},
		},
		{
			"attributes only",
			"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=team=attr-SENTINEL\n",
			"telemetry: not configured (no-telemetry-source)",
			map[string]any{"configured": false, "disabled": false, "path": otlp, "endpoint": "", "reason": "no-telemetry-source", "credential_source": "none"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := telemetry.WriteOTLPFile(otlp, []byte(c.content)); err != nil {
				t.Fatal(err)
			}
			all, tel := verifyTelemetryJSON(t, "--repo", repo)
			if !strings.Contains(all, "\n"+c.line+"\n") {
				t.Fatalf("text lacks %q: %q", c.line, all)
			}
			if !reflect.DeepEqual(tel, c.want) {
				t.Fatalf("telemetry = %v, want %v", tel, c.want)
			}
			if strings.Contains(all, "SENTINEL") {
				t.Errorf("verify printed a file value: %q", all)
			}
		})
	}
}

// TestVerifyTelemetryCredentialSource: verify reports the configuration's
// credential source kind, never the credential or where it lives beyond the
// kind; a configuration that does not load leaves the rest of the status.
func TestVerifyTelemetryCredentialSource(t *testing.T) {
	repo, _, otlp := verifyTelemetryEnv(t)
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20tok-SENTINEL\n"
	if err := telemetry.WriteOTLPFile(otlp, []byte(content)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEL_SENTINEL_VAR", "tok-SENTINEL")
	for _, c := range []struct{ name, table, kind string }{
		{"vault", telSource, "vault"},
		{"env", "[telemetry]\notlp_endpoint = \"https://otlp.example.invalid/otlp\"\ncredential_env = \"TEL_SENTINEL_VAR\"\n", "env"},
		{"file", "[telemetry]\notlp_endpoint = \"https://otlp.example.invalid/otlp\"\ncredential_file = \"/nonexistent/tok-file\"\n", "file"},
		{"none", "[telemetry]\nenabled = true\n", "none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "telemetry.toml")
			if err := os.WriteFile(cfg, []byte(c.table), 0o600); err != nil {
				t.Fatal(err)
			}
			all, tel := verifyTelemetryJSON(t, "--repo", repo, "--config", cfg)
			want := map[string]any{"configured": true, "disabled": false, "path": otlp, "endpoint": "otlp.example.invalid", "reason": "", "credential_source": c.kind}
			if !reflect.DeepEqual(tel, want) {
				t.Fatalf("telemetry = %v, want %v", tel, want)
			}
			if !strings.Contains(all, "\ntelemetry: configured (otlp.example.invalid, source file)\n") || strings.Contains(all, "SENTINEL") {
				t.Fatalf("output = %q", all)
			}
		})
	}
	t.Run("config does not load", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "telemetry.toml")
		if err := os.WriteFile(cfg, []byte("[telemetry]\nenabled = \"not a bool\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// The tier check needs the configuration, so exit 1: a tiers refusal.
		_, tel := verifyTelemetryJSONExit(t, exitDrift, "--repo", repo, "--config", cfg)
		want := map[string]any{"configured": true, "disabled": false, "path": otlp, "endpoint": "otlp.example.invalid", "reason": "", "credential_source": ""}
		if !reflect.DeepEqual(tel, want) {
			t.Fatalf("telemetry = %v, want %v", tel, want)
		}
	})
}
