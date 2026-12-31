package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestConfigPrintsEachUsageValueUnderItsOwnKey(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Usage = config.Usage{
		Mode: config.UsageModeAPI, AuthFile: "/a/b", AuthKey: "k", AuthKeys: []string{"k", "o"}, ProviderWeights: map[string]int{"k": 2, "o": 1},
		DiscoverAccounts: true, PollSeconds: 11, StaleAfterSeconds: 33,
		HandoffGraceSeconds: 44,
	}
	want := configUsageDocument{
		Mode: config.UsageModeAPI, AuthFile: "/a/b", AuthKey: "k", AuthKeys: []string{"k", "o"}, ProviderWeights: map[string]int{"k": 2, "o": 1},
		DiscoverAccounts: true, PollSeconds: 11, StaleAfterSeconds: 33,
		HandoffGraceSeconds: 44,
	}
	got := newConfigDocument(cfg).Usage
	if !reflect.DeepEqual(got, want) {
		t.Errorf("usage = %#v, want %#v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, retired := range []string{`"endpoint"`, `"halted_poll_seconds"`, `"timeout_seconds"`} {
		if strings.Contains(string(raw), retired) {
			t.Errorf("usage JSON still carries %s: %s", retired, raw)
		}
	}
}

// config.RetiredKeyWarnings is the seam other tests swap for the buffer they
// pass to run() as stderr; this proves it is reachable from run().
func TestConfigRoutesRetiredUsageKeyWarningsThroughTheSeam(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	target := writeTempRepo(t, "[usage]\ntimeout_seconds = 5\n")
	var out, errb bytes.Buffer
	prev := config.RetiredKeyWarnings
	config.RetiredKeyWarnings = &errb
	t.Cleanup(func() { config.RetiredKeyWarnings = prev })
	code := run([]string{"--repo", target, "--json", "config"}, &out, &errb)
	if code != exitOK {
		t.Fatalf("exit = %d, stderr %q", code, errb.String())
	}
	var lines []string
	for _, l := range strings.Split(errb.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("want one warning line, got %q", errb.String())
	}
	for _, want := range []string{"usage.timeout_seconds", ".agents/lotan.toml"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("warning %q lacks %q", lines[0], want)
		}
	}
	if strings.Contains(lines[0], "= 5") {
		t.Errorf("warning echoes the value: %q", lines[0])
	}
	if strings.Contains(out.String(), `"timeout_seconds"`) {
		t.Errorf("config output still carries timeout_seconds: %s", out.String())
	}
}

// TestConfigPrintsTheOrchestratorPersonaAndNotTheRetiredKey pins `shachar
// --json config` for [worker] orchestrator_persona: the default when no layer
// sets it, the layer's value when one does, and no fallback_persona key in the
// document either way (a layer that still sets it only warns).
func TestConfigPrintsTheOrchestratorPersonaAndNotTheRetiredKey(t *testing.T) {
	for _, tc := range []struct{ name, toml, want string }{
		{"default", "poll_interval_seconds = 30\n", "build-orchestrator"},
		{"layer value", "[worker]\norchestrator_persona = \"senior-engineer\"\nresearch_persona = \"plan-architect\"\n", "senior-engineer"},
		{"retired key present", "[worker]\nfallback_persona = \"junior-engineer\"\n", "build-orchestrator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnvironment(t)
			t.Setenv("HOME", fitHome(t))
			target := writeTempRepo(t, tc.toml)
			var out, errb bytes.Buffer
			prev := config.RetiredKeyWarnings
			config.RetiredKeyWarnings = &errb
			t.Cleanup(func() { config.RetiredKeyWarnings = prev })
			if code := run([]string{"--repo", target, "--json", "config"}, &out, &errb); code != exitOK {
				t.Fatalf("exit = %d, stderr %q", code, errb.String())
			}
			var doc struct {
				Worker map[string]any `json:"worker"`
			}
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("decode `config` output: %v\n%s", err, out.String())
			}
			if got := doc.Worker["orchestrator_persona"]; got != tc.want {
				t.Errorf("worker.orchestrator_persona = %#v, want %q", got, tc.want)
			}
			wantResearch := "architect"
			if tc.name == "layer value" {
				wantResearch = "plan-architect"
			}
			if got := doc.Worker["research_persona"]; got != wantResearch {
				t.Errorf("worker.research_persona = %#v, want %q", got, wantResearch)
			}
			if _, ok := doc.Worker["fallback_persona"]; ok {
				t.Errorf("worker still prints fallback_persona: %v", doc.Worker)
			}
		})
	}
}

// telemetryFullTOML sets every [telemetry] key worth printing, with distinctive
// values for everything that must never be printed.
const telemetryFullTOML = `
[telemetry]
enabled = false
otlp_endpoint = "https://otlp.example.test/otlp"
otlp_protocol = "grpc"
traces_endpoint = "https://traces.example.test:4317"
metrics_endpoint = "https://metrics.example.test:4317"
logs_endpoint = "http://localhost:4317"
traces_enabled = false
metrics_enabled = true
logs_enabled = false
credential_env = "SHACHAR_TEST_INGEST_ENV"
credential_header = "X-Ingest-Auth"
credential_prefix = "PREFIX-SECRET-MARKER "
local_log_max_bytes = 4096

[telemetry.headers]
"X-Zeta" = "HEADER-VALUE-ZETA"
"X-Alpha" = "HEADER-VALUE-ALPHA"

[telemetry.attributes]
"team.zone" = "ATTRIBUTE-VALUE-ZONE"
"app.name" = "ATTRIBUTE-VALUE-NAME"
`

// configJSONWithTelemetryLayer runs `--json config` with layerTOML as the
// environment-named layer and returns the raw stdout.
func configJSONWithTelemetryLayer(t *testing.T, layerTOML string) []byte {
	t.Helper()
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	layer := filepath.Join(t.TempDir(), "telemetry.toml")
	if err := os.WriteFile(layer, []byte(layerTOML), 0o600); err != nil {
		t.Fatalf("write %s: %v", layer, err)
	}
	t.Setenv(configPathEnvForGolden, layer)
	target := writeFleetRepo(t, "")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", target, "--json", "config"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("`config` exited %d\nstderr:\n%s", code, stderr.String())
	}
	return stdout.Bytes()
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#config reports the telemetry table without values
func TestConfigTelemetryPrintsRoutingDisabledStateAndCredentialSourceKind(t *testing.T) {
	out := configJSONWithTelemetryLayer(t, telemetryFullTOML)
	var doc struct {
		Telemetry configTelemetryDocument `json:"telemetry"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	want := configTelemetryDocument{
		OTLPEndpoint: "https://otlp.example.test/otlp", OTLPProtocol: "grpc",
		Enabled:         false,
		TracesEndpoint:  "https://traces.example.test:4317",
		MetricsEndpoint: "https://metrics.example.test:4317",
		LogsEndpoint:    "http://localhost:4317",
		TracesEnabled:   false, MetricsEnabled: true, LogsEnabled: false,
		CredentialSource: "env", CredentialEnv: "SHACHAR_TEST_INGEST_ENV", CredentialHeader: "X-Ingest-Auth",
		HeaderNames:      []string{"X-Alpha", "X-Zeta"},
		AttributeKeys:    []string{"app.name", "team.zone"},
		LocalLogMaxBytes: 4096,
	}
	if !reflect.DeepEqual(doc.Telemetry, want) {
		t.Errorf("telemetry = %#v\nwant %#v", doc.Telemetry, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#config never prints header or attribute values
func TestConfigTelemetryPrintsNoSecretValue(t *testing.T) {
	out := string(configJSONWithTelemetryLayer(t, telemetryFullTOML))
	for _, secret := range []string{"PREFIX-SECRET-MARKER", "HEADER-VALUE-ZETA", "HEADER-VALUE-ALPHA", "ATTRIBUTE-VALUE-ZONE", "ATTRIBUTE-VALUE-NAME"} {
		if strings.Contains(out, secret) {
			t.Errorf("config output carries %q:\n%s", secret, out)
		}
	}
	for _, key := range []string{"credential_prefix", `"headers"`, `"attributes"`} {
		if strings.Contains(out, key) {
			t.Errorf("config output carries the key %s:\n%s", key, out)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#config reports the telemetry table without values
func TestConfigTelemetryDefaultsAreEnabledWithNoCredentialSource(t *testing.T) {
	out := configJSONWithTelemetryLayer(t, "")
	var doc struct {
		Telemetry map[string]any `json:"telemetry"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	tel := doc.Telemetry
	if tel["enabled"] != true || tel["credential_source"] != "" {
		t.Errorf("enabled/credential_source = %v/%v, want true/empty", tel["enabled"], tel["credential_source"])
	}
	for _, k := range []string{"header_names", "attribute_keys"} {
		if v, ok := tel[k].([]any); !ok || len(v) != 0 {
			t.Errorf("%s = %#v, want an empty array", k, tel[k])
		}
	}
}

func TestConfigTelemetryMergesAttributeKeysAcrossLayerClasses(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Telemetry.LocalAttributes = map[string]string{"b": "v1", "shared": "v2"}
	cfg.Telemetry.CommittedAttributes = map[string]string{"a": "v3", "shared": "v4"}
	got := newConfigDocument(cfg).Telemetry.AttributeKeys
	if want := []string{"a", "b", "shared"}; !reflect.DeepEqual(got, want) {
		t.Errorf("attribute_keys = %v, want %v", got, want)
	}
}

// TestConfigPrintsTheWorktreeSweepKeysFromTheCommittedLayer pins `--json
// config` for the [worktree] sweep keys set by a committed layer.
func TestConfigPrintsTheWorktreeSweepKeysFromTheCommittedLayer(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	target := writeTempRepo(t, "[worktree]\nsweep_enabled = false\nsweep_grace_days = 3\nsweep_ref_retention_days = 0\n")
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", target, "--json", "config"}, &out, &errb); code != exitOK {
		t.Fatalf("`config` exited %d, stderr %q", code, errb.String())
	}
	var doc struct {
		Worktree map[string]any `json:"worktree"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	want := map[string]any{"sweep_enabled": false, "sweep_grace_days": float64(3), "sweep_ref_retention_days": float64(0)}
	for k, v := range want {
		if got, ok := doc.Worktree[k]; !ok || got != v {
			t.Errorf("worktree.%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
}

func TestConfigRedactsSandboxProxyUserinfo(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Worker.Sandbox.Proxy = "https://alice:s3cret@proxy.corp:8443"
	cfg.Worker.Sandbox.AllowCredentialPaths = []string{"~/.aws"}
	raw, err := json.Marshal(newConfigDocument(cfg).Worker.Sandbox)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"alice", "s3cret"} {
		if strings.Contains(string(raw), leaked) {
			t.Errorf("sandbox JSON leaks %q: %s", leaked, raw)
		}
	}
	for _, want := range []string{`"proxy":"https://redacted@proxy.corp:8443"`, `"allow_credential_paths":["~/.aws"]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("sandbox JSON missing %s: %s", want, raw)
		}
	}
}

func TestConfigPrintsEmptyArtifactDirsAsArray(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	target := writeTempRepo(t, "[worktree]\nartifact_dirs = []\n")
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", target, "--json", "config"}, &out, &errb); code != exitOK {
		t.Fatalf("`config` exited %d, stderr %q", code, errb.String())
	}
	var doc struct {
		Worktree map[string]any `json:"worktree"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	if dirs, ok := doc.Worktree["artifact_dirs"].([]any); !ok || len(dirs) != 0 {
		t.Errorf("worktree.artifact_dirs = %#v, want empty JSON array []", doc.Worktree["artifact_dirs"])
	}
}

func TestConfigRendersSandboxIsolatedNetworkAndAllowHostPorts(t *testing.T) {
	out := configJSONWithTelemetryLayer(t, "[worker.sandbox]\nnetwork = \"isolated\"\nallow_host_ports = [4318, 5432]\n")
	var doc struct {
		Worker struct {
			Sandbox configSandboxDocument `json:"sandbox"`
		} `json:"worker"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if doc.Worker.Sandbox.Network != "isolated" {
		t.Errorf("worker.sandbox.network = %q, want %q", doc.Worker.Sandbox.Network, "isolated")
	}
	if want := []int{4318, 5432}; !reflect.DeepEqual(doc.Worker.Sandbox.AllowHostPorts, want) {
		t.Errorf("worker.sandbox.allow_host_ports = %v, want %v", doc.Worker.Sandbox.AllowHostPorts, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#`lotan config --json` projects `refresh.main_sync_timeout_seconds`
func TestConfigProjectsTheEffectiveMainSyncTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, toml string
		want       float64
	}{
		{"omitted prints the 600s default", "poll_interval_seconds = 30\n", 600},
		{"layer override", "[refresh]\nmain_sync_timeout_seconds = 42.5\n", 42.5},
		{"zero disables the bound", "[refresh]\nmain_sync_timeout_seconds = 0\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnvironment(t)
			t.Setenv("HOME", fitHome(t))
			target := writeTempRepo(t, tc.toml)
			var out, errb bytes.Buffer
			if code := run([]string{"--repo", target, "--json", "config"}, &out, &errb); code != exitOK {
				t.Fatalf("`config` exited %d, stderr %q", code, errb.String())
			}
			var doc struct {
				Refresh struct {
					MainSyncTimeoutSeconds *float64 `json:"main_sync_timeout_seconds"`
				} `json:"refresh"`
			}
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("decode %q: %v", out.String(), err)
			}
			if got := doc.Refresh.MainSyncTimeoutSeconds; got == nil || *got != tc.want {
				t.Errorf("config --json refresh.main_sync_timeout_seconds = %v, want %v", got, tc.want)
			}
		})
	}
}
