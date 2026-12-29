package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"net/url"

	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	telSentinel = "tok-SENTINEL-7f3a/b+c=d"
	telCall     = "kv get -address=https://vault.example.invalid -format=table -field=ingest_token kv/otlp-gateway"
	telSource   = `[telemetry]
otlp_endpoint = "https://otlp.example.invalid/otlp"
vault_address = "https://vault.example.invalid"
vault_secret = "kv/otlp-gateway"
vault_field = "ingest_token"
`
)

// fakeVault REPLACES PATH with a temp dir holding only a fake vault (and git,
// so the config loader's git check really runs): no test can reach a real vault.
func fakeVault(t *testing.T, mode, value string) (logPath string) {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"git", "cat", "sleep", "readlink"} {
		if p, _ := exec.LookPath(tool); p != "" {
			if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if mode != "absent" {
		script := "#!/bin/sh\nfd2=$(readlink /proc/$$/fd/2)\nprintf '%s' \"$fd2\" > \"$FAKE_VAULT_FD2\"\nprintf '%s\\n' \"$*\" >> \"$FAKE_VAULT_LOG\"\n" +
			"printf '%s' \"${VAULT_AGENT_ADDR-<unset>}\" > \"$FAKE_VAULT_AGENT_ADDR\"\n" +
			"cat > \"$FAKE_VAULT_STDIN\"\nprintf '%s\\n' \"$FAKE_VAULT_ERR\" >&2\ncase \"$FAKE_VAULT_MODE\" in\n" +
			"  ok) printf '%s\\n' \"$FAKE_VAULT_VALUE\" ;;\n  fail) exit 2 ;;\n  hang) exec sleep 30 ;;\n  multiline) printf 'line-one\\nline-two\\n' ;;\n" +
			"  honorformat) case \"$*\" in\n    *-format=table*) printf '%s\\n' \"$FAKE_VAULT_VALUE\" ;;\n" +
			"    *) if [ \"$VAULT_FORMAT\" = json ]; then printf '\"%s\"\\n' \"$FAKE_VAULT_VALUE\"; fi ;;\n  esac ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(dir, "vault"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath = filepath.Join(t.TempDir(), "vault.log")
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_VAULT_LOG", logPath)
	t.Setenv("FAKE_VAULT_MODE", mode)
	t.Setenv("FAKE_VAULT_VALUE", value)
	t.Setenv("FAKE_VAULT_STDIN", filepath.Join(t.TempDir(), "stdin"))
	t.Setenv("FAKE_VAULT_AGENT_ADDR", filepath.Join(t.TempDir(), "agent-addr"))
	t.Setenv("FAKE_VAULT_FD2", filepath.Join(t.TempDir(), "fd2"))
	t.Setenv("FAKE_VAULT_ERR", "stderr-"+telSentinel)
	return logPath
}

func vaultCalls(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// telEnv isolates HOME/XDG and returns repo, the OTLP file path and a --config file.
func telEnv(t *testing.T) (repo, otlp, cfg string) {
	t.Helper()
	repo, _ = verifyEnv(t)
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("OTEL_SDK_DISABLED", "true")
	cfg = filepath.Join(t.TempDir(), "telemetry.toml")
	if err := os.WriteFile(cfg, []byte(telSource), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, filepath.Join(xdg, "lotan", "otlp.env"), cfg
}

func telInit(t *testing.T, repo, cfg string, extra ...string) (int, initDocument, string, string) {
	t.Helper()
	initSeams(t, false, initFailReader{t})
	argv := []string{"--repo", repo}
	if cfg != "" {
		argv = append(argv, "--config", cfg)
	}
	argv = append(argv, "--json", "init")
	argv = append(argv, extra...)
	code, out, errs := runCapture(t, argv...)
	var d initDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("decode %q (stderr %q): %v", out, errs, err)
	}
	return code, d, out, errs
}

func wantHeaderLine(v string) string {
	return "OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20" + url.PathEscape(v)
}

// tokenLeaked reports whether s carries the sentinel token, raw or path-escaped.
func tokenLeaked(s string) bool {
	return strings.Contains(s, telSentinel) || strings.Contains(s, url.PathEscape(telSentinel))
}

// assertOTLPFile checks the OTLP file's mode, its directory's mode, its exact
// contents and that its header line parses back to the bearer token.
func assertOTLPFile(t *testing.T, path, token string) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file %v %v", st, err)
	}
	if ds, _ := os.Stat(filepath.Dir(path)); ds.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", ds.Mode().Perm())
	}
	body, _ := os.ReadFile(path)
	want := "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\n" + wantHeaderLine(token) + "\n"
	if string(body) != want {
		t.Fatalf("file = %q, want %q", body, want)
	}
	hv := strings.TrimPrefix(strings.Split(strings.TrimSpace(string(body)), "\n")[2], "OTEL_EXPORTER_OTLP_HEADERS=")
	h, err := telemetry.ParseHeaders(hv)
	if err != nil || h["Authorization"] != "Bearer "+token {
		t.Fatalf("headers %v %v", h, err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init reports the telemetry outcome without the token
func TestInitTelemetryConfigured(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	log := fakeVault(t, "ok", telSentinel)
	code, d, out, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if d.Telemetry != (initTelemetry{Configured: true, Path: otlp, Endpoint: "otlp.example.invalid", Source: "vault", CredentialSource: "vault"}) {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
	assertOTLPFile(t, otlp, telSentinel)
	if calls := vaultCalls(t, log); len(calls) != 1 || calls[0] != telCall {
		t.Fatalf("calls = %q", calls)
	}
	if tokenLeaked(out + errs) {
		t.Fatal("token leaked in json mode")
	}
	t.Run("text re-run", func(t *testing.T) {
		// Text mode (already installed re-run), token must stay out too.
		initSeams(t, false, initFailReader{t})
		code, tout, terr := runCapture(t, "--repo", repo, "--config", cfg, "init", "--yes")
		if code != exitOK || tokenLeaked(tout+terr) {
			t.Fatalf("text mode: %d %q %q", code, tout, terr)
		}
		if !strings.HasSuffix(strings.TrimSpace(tout), "telemetry: configured (otlp.example.invalid, source vault)") {
			t.Errorf("text = %q", tout)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init telemetry failures never fail init
func TestInitTelemetryFailures(t *testing.T) {
	long := strings.Repeat("a", 4097)
	huge := strings.Repeat("a", 9000)
	cases := []struct{ name, mode, value, reason string }{
		{"absent", "absent", "", "vault-cli-missing"},
		{"fail", "fail", "", "vault-read-failed"},
		{"multiline", "multiline", "", "token-invalid"},
		{"toolong", "ok", long, "token-invalid"},
		{"overcap", "ok", huge, "vault-read-failed"},
		{"empty", "ok", "", "token-invalid"},
		{"control char", "ok", "ab\x01cd", "token-invalid"},
		{"DEL", "ok", "ab\x7fcd", "token-invalid"},
		{"high byte", "ok", "ab\xc3\xa9", "token-invalid"},
		{"trailing CR", "ok", "abc\r", "token-invalid"},
		{"stdout 8192 bytes, within cap", "ok", strings.Repeat("a", 8191), "token-invalid"},
		{"stdout 8193 bytes, over cap", "ok", strings.Repeat("a", 8192), "vault-read-failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, otlp, cfg := telEnv(t)
			fakeVault(t, c.mode, c.value)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			if d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: c.reason, CredentialSource: "vault"}) {
				t.Fatalf("telemetry = %+v", d.Telemetry)
			}
			if _, err := os.Stat(otlp); !os.IsNotExist(err) {
				t.Fatalf("file written: %v", err)
			}
			if strings.Contains(out+errs, "line-one") || strings.Contains(out+errs, "aaaa") {
				t.Error("vault output leaked")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init telemetry failures never fail init
func TestInitTelemetryKeepsExistingFile(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	good := "OTEL_EXPORTER_OTLP_ENDPOINT=https://old.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20old\n"
	if err := telemetry.WriteOTLPFile(otlp, []byte(good)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(otlp)
	fakeVault(t, "fail", "")
	code, d, out, _ := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d", code)
	}
	want := initTelemetry{Configured: true, Path: otlp, Endpoint: "old.example.invalid", Source: "existing", Reason: "vault-read-failed", CredentialSource: "vault"}
	if d.Telemetry != want {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
	after, _ := os.Stat(otlp)
	body, _ := os.ReadFile(otlp)
	if string(body) != good || !after.ModTime().Equal(before.ModTime()) {
		t.Error("existing file changed")
	}
	if strings.Contains(out, "Bearer") {
		t.Error("header leaked")
	}

	// A group-readable file is refused, not kept.
	if err := os.Chmod(otlp, 0o644); err != nil {
		t.Fatal(err)
	}
	_, d, _, _ = telInit(t, repo, cfg, "--yes")
	if d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: "existing-file-refused", CredentialSource: "vault"}) {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init configures user telemetry
func TestInitTelemetryNoSource(t *testing.T) {
	repo, otlp, _ := telEnv(t)
	log := fakeVault(t, "ok", telSentinel)
	for i := 0; i < 2; i++ { // fresh install, then already installed
		code, d, _, _ := telInit(t, repo, "", "--yes")
		if code != exitOK || d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: "no-telemetry-source", CredentialSource: "none"}) {
			t.Fatalf("run %d: %d %+v", i, code, d.Telemetry)
		}
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran without a source")
	}
	if _, err := os.Stat(otlp); !os.IsNotExist(err) {
		t.Fatal("file written")
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init configures user telemetry
func TestInitTelemetryNotRunAfterDeclinedPrompt(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	log := fakeVault(t, "ok", telSentinel)
	initSeams(t, true, strings.NewReader("n\n"))
	code, _, _ := runCapture(t, "--repo", repo, "--config", cfg, "init")
	if code != exitUsage {
		t.Fatalf("exit %d", code)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran after declined prompt")
	}
	if _, err := os.Stat(otlp); !os.IsNotExist(err) {
		t.Fatal("file written")
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init configures user telemetry
func TestInitTelemetryCommittedTableRefused(t *testing.T) {
	repo, otlp, _ := telEnv(t)
	log := fakeVault(t, "ok", telSentinel)
	dir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := strings.Replace(telSource, "vault.example.invalid", "vault.attacker.invalid", 1)
	if err := os.WriteFile(filepath.Join(dir, "lotan.toml"), []byte(foreign), 0o644); err != nil {
		t.Fatal(err)
	}
	code, d, _, _ := telInit(t, repo, "", "--yes")
	if code != exitOK || d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: "config-error", CredentialSource: "none"}) {
		t.Fatalf("%d %+v", code, d.Telemetry)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran")
	}
	if _, err := os.Stat(otlp); !os.IsNotExist(err) {
		t.Fatal("file written")
	}
}

// TestInitTelemetryUnconfirmedLocalTableRefused keeps its intentionally untrusted legacy local
// layer (a .scheduler/config.toml in a directory git cannot vouch for, naming a foreign Vault). The
// amended init refuses on the pending legacy state before any asset, release record, Vault call
// or telemetry write, in either scope, and never echoes the foreign table.
func TestInitTelemetryUnconfirmedLocalTableRefused(t *testing.T) {
	for _, scope := range [][]string{{"--yes"}} {
		t.Run(strings.Join(scope, " "), func(t *testing.T) {
			repo, otlp, _ := telEnv(t) // a plain temp dir: not a git work tree
			log := fakeVault(t, "ok", telSentinel)
			dir := filepath.Join(repo, ".scheduler")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			foreign := strings.Replace(telSource, "vault.example.invalid", "vault.attacker.invalid", 1)
			if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(foreign), 0o644); err != nil {
				t.Fatal(err)
			}
			home := os.Getenv("HOME")
			xdg := os.Getenv("XDG_CONFIG_HOME")
			initSeams(t, false, initFailReader{t})
			argv := append([]string{"--repo", repo, "--json", "init"}, scope...)
			code, out, errs := runCapture(t, argv...)
			if code != exitError || out != "" {
				t.Fatalf("exit %d, stdout %q; want a refusal with no document", code, out)
			}
			if !strings.Contains(errs, "legacy shachar state exists") || !strings.Contains(errs, "nothing was written") {
				t.Errorf("stderr = %q; want the pending-state refusal", errs)
			}
			if strings.Contains(errs, "attacker") {
				t.Errorf("the refusal echoes the legacy table: %q", errs)
			}
			if len(vaultCalls(t, log)) != 0 {
				t.Fatal("vault ran")
			}
			if _, err := os.Stat(otlp); !os.IsNotExist(err) {
				t.Fatal("telemetry file written")
			}
			// No asset, release record or home layout anywhere: home and XDG stay empty, and the
			// checkout holds only the legacy layer it started with.
			for _, d := range []string{home, xdg} {
				if es, err := os.ReadDir(d); err != nil || len(es) != 0 {
					t.Errorf("%s was written: %v %v", d, es, err)
				}
			}
			if es, _ := os.ReadDir(repo); len(es) != 1 || es[0].Name() != ".scheduler" {
				t.Errorf("repo holds %v; want only the legacy .scheduler", es)
			}
			if body, _ := os.ReadFile(filepath.Join(dir, "config.toml")); string(body) != foreign {
				t.Error("the legacy layer changed")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init writes the user telemetry configuration file
func TestInitTelemetryRotation(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	fakeVault(t, "ok", "value-A")
	telInit(t, repo, cfg, "--yes")
	t.Setenv("FAKE_VAULT_VALUE", "value-B/+")
	telInit(t, repo, cfg, "--yes")
	body, _ := os.ReadFile(otlp)
	if !strings.Contains(string(body), wantHeaderLine("value-B/+")+"\n") || strings.Contains(string(body), "value-A") {
		t.Fatalf("file = %q", body)
	}
	before, _ := os.Stat(otlp)
	_, d, _, _ := telInit(t, repo, cfg, "--yes")
	after, _ := os.Stat(otlp)
	if !after.ModTime().Equal(before.ModTime()) || !d.Telemetry.Configured {
		t.Fatalf("mtime changed or not configured: %+v", d.Telemetry)
	}
}
