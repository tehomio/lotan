package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Sentinel values that must never reach stdout, stderr or JSON.
const (
	renderHeaderSentinel = "hdr-SENTINEL-value"
	renderAttrSentinel   = "attr-SENTINEL-value"
	renderCredentialVar  = "SHACHAR_TEST_RENDER_CREDENTIAL"
)

// todayFile is the user file today's table and token render to.
func todayFile(token string) string {
	return "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\n" + wantHeaderLine(token) + "\n"
}

// renderEnv is telEnv with the --config file holding table instead of today's
// vault table. It returns repo, the OTLP path, the config path and the fake
// vault's call log; the fake vault answers with telSentinel.
func renderEnv(t *testing.T, table string) (repo, otlp, cfg, vaultLog string) {
	t.Helper()
	repo, otlp, cfg = telEnv(t)
	if err := os.WriteFile(cfg, []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, otlp, cfg, fakeVault(t, "ok", telSentinel)
}

// forbidCredentialRead fails the test if any credential source is consulted.
func forbidCredentialRead(t *testing.T) {
	t.Helper()
	old := readTelemetryCredential
	readTelemetryCredential = func(config.Telemetry) (string, string) {
		t.Error("a credential source was consulted")
		return "", telemetryReasonVaultFailed
	}
	t.Cleanup(func() { readTelemetryCredential = old })
}

// assertNoSecrets fails when a credential, header value or attribute value
// occurs in s (raw or path-escaped).
func assertNoSecrets(t *testing.T, s string) {
	t.Helper()
	for _, v := range []string{telSentinel, renderHeaderSentinel, renderAttrSentinel} {
		if strings.Contains(s, v) || strings.Contains(s, url.PathEscape(v)) {
			t.Errorf("output carries %q: %q", v, s)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeUserFile(t *testing.T, path, content string) {
	t.Helper()
	if err := telemetry.WriteOTLPFile(path, []byte(content)); err != nil {
		t.Fatal(err)
	}
}

// initText runs init --yes in text mode and returns stdout+stderr.
func initText(t *testing.T, repo, cfg string) string {
	t.Helper()
	initSeams(t, false, initFailReader{t})
	argv := []string{"--repo", repo}
	if cfg != "" {
		argv = append(argv, "--config", cfg)
	}
	code, out, errs := runCapture(t, append(argv, "init", "--yes")...)
	if code != exitOK {
		t.Fatalf("init exit %d stderr %q", code, errs)
	}
	return out + errs
}

const renderDisabledTable = `[telemetry]
enabled = false
otlp_endpoint = "https://otlp.example.invalid/otlp"
local_log_max_bytes = 4096
[telemetry.headers]
X-Team = "` + renderHeaderSentinel + `"
[telemetry.attributes]
team = "` + renderAttrSentinel + `"
`

// TestInitTelemetryRenderDisabled: enabled = false contacts no credential
// source (whichever is configured) and rewrites a token-bearing file to the
// marker plus only the local-log cap and the attribute keys.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init disables telemetry from the enabled key
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init writes the disabled marker
func TestInitTelemetryRenderDisabled(t *testing.T) {
	credFile := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(credFile, []byte(telSentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, source, kind string }{
		{"vault", "vault_address = \"https://vault.example.invalid\"\nvault_secret = \"kv/otlp-gateway\"\nvault_field = \"ingest_token\"\n", "vault"},
		{"env", "credential_env = \"" + renderCredentialVar + "\"\n", "env"},
		{"file", "credential_file = \"" + credFile + "\"\n", "file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			table := strings.Replace(renderDisabledTable, "local_log_max_bytes = 4096\n", "local_log_max_bytes = 4096\n"+c.source, 1)
			repo, otlp, cfg, log := renderEnv(t, table)
			t.Setenv(renderCredentialVar, telSentinel)
			writeUserFile(t, otlp, todayFile("old-token"))
			forbidCredentialRead(t)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			want := initTelemetry{Disabled: true, Path: otlp, Source: "config", CredentialSource: c.kind}
			if d.Telemetry != want {
				t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
			}
			if !strings.Contains(out, `"disabled": true`) || !strings.Contains(out, `"credential_source": "`+c.kind+`"`) {
				t.Errorf("json lacks the additive fields: %s", out)
			}
			wantFile := "LOTAN_TELEMETRY_DISABLED=true\nLOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=team=" + url.PathEscape(renderAttrSentinel) + "\nLOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=4096\n"
			if got := readFile(t, otlp); got != wantFile {
				t.Fatalf("file = %q, want %q", got, wantFile)
			}
			if calls := vaultCalls(t, log); len(calls) != 0 {
				t.Fatalf("vault ran: %q", calls)
			}
			text := initText(t, repo, cfg)
			if !strings.Contains(text, "\ntelemetry: disabled\n") {
				t.Errorf("text lacks the disabled line: %q", text)
			}
			assertNoSecrets(t, out+errs+text)
			if strings.Contains(out+text, "old-token") {
				t.Error("the stored token reached output")
			}
		})
	}
}

// TestInitTelemetryRenderDisabledDefaultCap: the default cap is not rendered,
// and a disabled table with nothing else is the bare marker.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init writes the disabled marker
func TestInitTelemetryRenderDisabledDefaultCap(t *testing.T) {
	repo, otlp, cfg, _ := renderEnv(t, "[telemetry]\nenabled = false\n")
	forbidCredentialRead(t)
	if _, d, _, _ := telInit(t, repo, cfg, "--yes"); !d.Telemetry.Disabled || d.Telemetry.CredentialSource != "none" {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
	if got := readFile(t, otlp); got != "LOTAN_TELEMETRY_DISABLED=true\n" {
		t.Fatalf("file = %q", got)
	}
}

// TestInitTelemetryRenderDestination: an enabled table with a destination
// renders the per-signal endpoints, signals-off, the credential header with
// credential_prefix, the static headers and the attributes.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init writes the user telemetry configuration file
func TestInitTelemetryRenderDestination(t *testing.T) {
	credFile := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(credFile, []byte(telSentinel+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const routing = `[telemetry]
otlp_endpoint = "https://otlp.example.invalid/otlp"
traces_endpoint = "https://traces.example.invalid/v1/traces"
logs_endpoint = "http://127.0.0.1:4318/v1/logs"
metrics_enabled = false
logs_enabled = false
credential_header = "X-Api-Key"
credential_prefix = "Key "
local_log_max_bytes = 4096
`
	tail := "[telemetry.headers]\nX-Team = \"" + renderHeaderSentinel + "\"\n[telemetry.attributes]\nteam = \"" + renderAttrSentinel + "\"\n"
	wantFile := "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid/otlp\n" +
		"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\n" +
		"OTEL_EXPORTER_OTLP_HEADERS=X-Api-Key=Key%20" + url.PathEscape(telSentinel) + ",X-Team=" + url.PathEscape(renderHeaderSentinel) + "\n" +
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://traces.example.invalid/v1/traces\n" +
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://127.0.0.1:4318/v1/logs\n" +
		"LOTAN_TELEMETRY_SIGNALS_OFF=metrics,logs\n" +
		"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=team=" + url.PathEscape(renderAttrSentinel) + "\n"
	for _, c := range []struct{ name, source string }{
		{"vault", "vault_address = \"https://vault.example.invalid\"\nvault_secret = \"kv/otlp-gateway\"\nvault_field = \"ingest_token\"\n"},
		{"env", "credential_env = \"" + renderCredentialVar + "\"\n"},
		{"file", "credential_file = \"" + credFile + "\"\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo, otlp, cfg, log := renderEnv(t, routing+c.source+tail)
			t.Setenv(renderCredentialVar, telSentinel)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			want := initTelemetry{Configured: true, Path: otlp, Endpoint: "otlp.example.invalid", Source: c.name, CredentialSource: c.name}
			if d.Telemetry != want {
				t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
			}
			if got := readFile(t, otlp); got != wantFile {
				t.Fatalf("file = %q, want %q", got, wantFile)
			}
			if calls := vaultCalls(t, log); (c.name == "vault") != (len(calls) == 1) || (len(calls) == 1 && calls[0] != telCall) {
				t.Fatalf("vault calls = %q", calls)
			}
			text := initText(t, repo, cfg)
			if !strings.Contains(text, "\ntelemetry: configured (otlp.example.invalid, source "+c.name+")\n") {
				t.Errorf("text = %q", text)
			}
			assertNoSecrets(t, out+errs+text)
		})
	}
}

// TestInitTelemetryRenderEndpointOnly: an endpoint with no credential source
// renders no header and reports source config; a per-signal endpoint alone is
// the displayed host.
func TestInitTelemetryRenderEndpointOnly(t *testing.T) {
	repo, otlp, cfg, log := renderEnv(t, "[telemetry]\nmetrics_endpoint = \"https://metrics.example.invalid/v1/metrics\"\notlp_protocol = \"grpc\"\n")
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	want := initTelemetry{Configured: true, Path: otlp, Endpoint: "metrics.example.invalid", Source: "config", CredentialSource: "none"}
	if d.Telemetry != want {
		t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
	}
	wantFile := "OTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_METRICS_ENDPOINT=https://metrics.example.invalid/v1/metrics\n"
	if got := readFile(t, otlp); got != wantFile {
		t.Fatalf("file = %q, want %q", got, wantFile)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran without a vault source")
	}
}

// TestInitTelemetryRenderNoDestination: enabled with neither an endpoint nor
// attributes removes a marker file, leaves any other file untouched, and
// contacts no credential source.
func TestInitTelemetryRenderNoDestination(t *testing.T) {
	for _, c := range []struct {
		name, existing string
		removed        bool
	}{
		{"marker file is removed", "LOTAN_TELEMETRY_DISABLED=true\nLOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=0\n", true},
		{"configured file is untouched", todayFile("old-token"), false},
		{"attributes file is untouched", "LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=team=red\n", false},
		{"no file stays absent", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo, otlp, cfg, log := renderEnv(t, "[telemetry]\nenabled = true\n")
			if c.existing != "" {
				writeUserFile(t, otlp, c.existing)
			}
			before, _ := os.Stat(otlp)
			forbidCredentialRead(t)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			want := initTelemetry{Path: otlp, Source: "none", Reason: "no-telemetry-source", CredentialSource: "none"}
			if d.Telemetry != want {
				t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
			}
			_, err := os.Stat(otlp)
			if c.removed {
				if !os.IsNotExist(err) {
					t.Fatalf("file still present: %v", err)
				}
			} else {
				after, _ := os.Stat(otlp)
				if readFile(t, otlp) != c.existing || !after.ModTime().Equal(before.ModTime()) {
					t.Fatal("existing file changed")
				}
			}
			if len(vaultCalls(t, log)) != 0 {
				t.Fatal("vault ran")
			}
			if strings.Contains(out+errs, "old-token") {
				t.Error("the stored token reached output")
			}
		})
	}
}

// TestInitTelemetryRenderAttributesOnly: enabled with attributes and no
// endpoint replaces any existing file, marker or not, with one holding only
// the attribute keys, and contacts no credential source.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init configures user telemetry
func TestInitTelemetryRenderAttributesOnly(t *testing.T) {
	for _, c := range []struct{ name, existing string }{
		{"no file", ""},
		{"marker file", "LOTAN_TELEMETRY_DISABLED=true\n"},
		{"token file", todayFile("old-token")},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo, otlp, cfg, log := renderEnv(t, "[telemetry]\n[telemetry.attributes]\nteam = \""+renderAttrSentinel+"\"\n")
			committed := filepath.Join(repo, ".agents")
			if err := os.MkdirAll(committed, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(committed, "lotan.toml"), []byte("[telemetry.attributes]\nsite = \"lab\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if c.existing != "" {
				writeUserFile(t, otlp, c.existing)
			}
			forbidCredentialRead(t)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			want := initTelemetry{Path: otlp, Source: "config", Reason: "no-telemetry-source", CredentialSource: "none"}
			if d.Telemetry != want {
				t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
			}
			wantFile := "LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=team=" + url.PathEscape(renderAttrSentinel) + "\nLOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=site=lab\n"
			if got := readFile(t, otlp); got != wantFile {
				t.Fatalf("file = %q, want %q", got, wantFile)
			}
			if len(vaultCalls(t, log)) != 0 {
				t.Fatal("vault ran")
			}
			assertNoSecrets(t, out+errs+initText(t, repo, cfg))
		})
	}
}

// TestInitTelemetryRenderCredentialFailureKeepsFile: a credential failure
// leaves the existing file untouched and reports it from that file by reason.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init telemetry failures never fail init
func TestInitTelemetryRenderCredentialFailureKeepsFile(t *testing.T) {
	group := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(group, []byte(telSentinel+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, source, reason string }{
		{"env unset", "credential_env = \"" + renderCredentialVar + "\"\n", "credential-env-unset"},
		{"file group-readable", "credential_file = \"" + group + "\"\n", "credential-file-refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo, otlp, cfg, _ := renderEnv(t, "[telemetry]\notlp_endpoint = \"https://new.example.invalid/otlp\"\n"+c.source)
			t.Setenv(renderCredentialVar, "")
			for _, existing := range []string{todayFile("old-token"), "LOTAN_TELEMETRY_DISABLED=true\n"} {
				writeUserFile(t, otlp, existing)
				_, d, out, errs := telInit(t, repo, cfg, "--yes")
				want := initTelemetry{Configured: true, Path: otlp, Endpoint: "otlp.example.invalid", Source: "existing", Reason: c.reason, CredentialSource: strings.Fields(c.name)[0]}
				if strings.HasPrefix(existing, "LOTAN_TELEMETRY_DISABLED") {
					want = initTelemetry{Disabled: true, Path: otlp, Source: "existing", Reason: c.reason, CredentialSource: want.CredentialSource}
				}
				if d.Telemetry != want {
					t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
				}
				if readFile(t, otlp) != existing {
					t.Fatal("existing file changed")
				}
				assertNoSecrets(t, out+errs)
			}
		})
	}
}

// TestInitTelemetryRenderFailureKeepsFile: a render failure writes nothing.
// The refusals RenderOTLPFile shares with config validation cannot reach it
// through Load, so the tables are built directly.
func TestInitTelemetryRenderFailureKeepsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lotan", "otlp.env")
	writeUserFile(t, path, todayFile("old-token"))
	t.Setenv(renderCredentialVar, telSentinel)
	tooMany := map[string]string{}
	for i := range 17 {
		tooMany["k"+strings.Repeat("x", i)] = "v"
	}
	for _, c := range []struct {
		name string
		run  func() string
	}{
		{"bad credential header", func() string {
			return configureTelemetry(path, config.Telemetry{
				Enabled: true, OTLPEndpoint: "https://otlp.example.invalid/otlp", OTLPProtocol: "http/protobuf",
				TracesEnabled: true, MetricsEnabled: true, LogsEnabled: true,
				CredentialEnv: renderCredentialVar, CredentialHeader: "bad header", CredentialPrefix: "Bearer ",
			})
		}},
		{"disabled with too many attributes", func() string {
			return disableTelemetry(path, config.Telemetry{LocalAttributes: tooMany, LocalLogMaxBytes: telemetry.DefaultLocalLogMaxBytes})
		}},
		{"attributes only with too many attributes", func() string {
			return writeAttributesOnly(path, config.Telemetry{Enabled: true, CommittedAttributes: tooMany})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.run(); got != "render-failed" {
				t.Fatalf("reason = %q, want render-failed", got)
			}
			if readFile(t, path) != todayFile("old-token") {
				t.Fatal("existing file changed")
			}
		})
	}
}

// TestInitTelemetryRenderTodayTableByteIdentical: today's four-key vault table
// with otlp_protocol renders today's three lines byte for byte through the
// same vault argv (the expand phase).
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init writes the user telemetry configuration file
func TestInitTelemetryRenderTodayTableByteIdentical(t *testing.T) {
	repo, otlp, cfg, log := renderEnv(t, telSource+"otlp_protocol = \"http/protobuf\"\n")
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK || d.Telemetry != (initTelemetry{Configured: true, Path: otlp, Endpoint: "otlp.example.invalid", Source: "vault", CredentialSource: "vault"}) {
		t.Fatalf("exit %d telemetry %+v stderr %q", code, d.Telemetry, errs)
	}
	if got := readFile(t, otlp); got != todayFile(telSentinel) {
		t.Fatalf("file = %q, want %q", got, todayFile(telSentinel))
	}
	if calls := vaultCalls(t, log); len(calls) != 1 || calls[0] != telCall {
		t.Fatalf("calls = %q", calls)
	}
}

// e2eCollector is a loopback OTLP/HTTP endpoint counting accepted connections
// and keeping every /v1/logs body.
type e2eCollector struct {
	conns atomic.Int32
	mu    sync.Mutex
	logs  [][]byte
}

func newE2ECollector(t *testing.T) (*e2eCollector, string) {
	t.Helper()
	c := &e2eCollector{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost && r.URL.Path == "/v1/logs" {
			c.mu.Lock()
			c.logs = append(c.logs, body)
			c.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			c.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return c, srv.URL
}

func (c *e2eCollector) received(event string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.logs {
		if bytes.Contains(b, []byte(event)) {
			return true
		}
	}
	return false
}

const e2eEvent = "worker.phase"

// e2eInitInstallAppend runs init with the committed and local tables, then
// Install from the file init wrote, journalotel, and one journal append. The
// environment names envEndpoint, which the disabled marker must beat. It
// returns the local log directory.
func e2eInitInstallAppend(t *testing.T, committed, local, envEndpoint string) string {
	t.Helper()
	repo, otlp, cfg := telEnv(t)
	if err := os.WriteFile(cfg, []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lotan.toml"), []byte(committed), 0o644); err != nil {
		t.Fatal(err)
	}
	log := fakeVault(t, "ok", telSentinel)
	if code, _, _, errs := telInit(t, repo, cfg, "--yes"); code != exitOK {
		t.Fatalf("init exit %d stderr %q", code, errs)
	}
	if _, err := os.Stat(otlp); err != nil {
		t.Fatalf("init wrote no user file: %v", err)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran")
	}
	for _, name := range []string{
		"OTEL_SDK_DISABLED", "OTEL_SERVICE_NAME", "OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", envEndpoint)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	p, err := telemetry.Install(context.Background(), telemetry.Options{Mode: telemetry.ShortLived, Version: "1"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v; want enabled, nil", p.Enabled(), err)
	}
	t.Cleanup(func() { telemetry.SetCurrent(nil) })
	journalotel.Install(p)
	t.Cleanup(func() { journal.SetObserver(nil) })
	jp := journal.Path(filepath.Join(t.TempDir(), "tevel-x1"))
	clock := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	if _, err := journal.Append(jp, journal.Entry{Actor: "worker", Event: e2eEvent, Run: "tevel-x1", Data: map[string]any{"phase": "build"}}, clock); err != nil {
		t.Fatal(err)
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	return filepath.Join(state, "lotan", "telemetry")
}

// TestInitTelemetryEndToEnd: config -> init -> user file -> Install ->
// journal. A local false beats a committed true: the event lands in the local
// log and no connection is opened, although the environment names an
// endpoint. The positive control exports to a loopback listener with no local
// log.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#init disables telemetry from the enabled key
func TestInitTelemetryEndToEnd(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		c, endpoint := newE2ECollector(t)
		dir := e2eInitInstallAppend(t, "[telemetry]\nenabled = true\n", "[telemetry]\nenabled = false\n", endpoint)
		b, err := os.ReadFile(filepath.Join(dir, "logs.jsonl"))
		if err != nil {
			t.Fatalf("read logs.jsonl: %v", err)
		}
		if !strings.Contains(string(b), `"stringValue":"`+e2eEvent+`"`) {
			t.Fatalf("logs.jsonl = %s, want a record for %s", b, e2eEvent)
		}
		if n := c.conns.Load(); n != 0 {
			t.Fatalf("listener accepted %d connections, want 0", n)
		}
	})
	t.Run("enabled", func(t *testing.T) {
		c, endpoint := newE2ECollector(t)
		dir := e2eInitInstallAppend(t, "[telemetry]\nenabled = true\n", "[telemetry]\notlp_endpoint = \""+endpoint+"\"\n", "")
		if !c.received(e2eEvent) {
			t.Fatalf("listener got no log record for %s", e2eEvent)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("local log dir exists (%v), want none", err)
		}
	})
}
