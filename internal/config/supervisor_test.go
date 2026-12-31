package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const globalDiscordSource = `[supervisor.alerts]
enabled = true
[supervisor.alerts.sources.homelab-discord]
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts", "alerts-*"]
exclude_channels = ["lotan-alerts"]
target_repo = "~/homelab"
[supervisor.alerts.sources.homelab-discord.channel_repos]
"infra-*" = "~/infra"
`

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts]` schema and defaults
func TestSupervisorDefaults(t *testing.T) {
	a := mustLoad(t, "").Supervisor.Alerts
	if a.Enabled || a.PollIntervalSeconds != 600 || a.LookbackHours != 24 || a.DrainMode != "auto" ||
		a.MaxDrainPriority != nil || a.Sources == nil || len(a.Sources) != 0 {
		t.Fatalf("defaults = %+v", a)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Layered per-source merging across local config files
func TestSupervisorSourcesMergeByNameAcrossLayers(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, globalDiscordSource)
	write(t, repo, LocalConfigRelPath, `[supervisor.alerts.sources.homelab-discord]
enabled = false
target_repo = "/work/other"
[supervisor.alerts.sources.homelab-discord.channel_repos]
"db-*" = "/work/db"
[supervisor.alerts.sources.extra]
provider = "custom"
transport = "command"
command = ["alertctl", "poll"]
`)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Supervisor.Alerts
	if !a.Enabled || len(a.Sources) != 2 {
		t.Fatalf("alerts = %+v", a)
	}
	s := a.Sources["homelab-discord"]
	if s.Enabled || s.TargetRepo != "/work/other" {
		t.Errorf("per-repo overrides lost: %+v", s)
	}
	if s.Provider != "discord" || s.Transport != "mcp" || s.Server != "zaphon" ||
		len(s.ChannelPatterns) != 2 || len(s.ExcludeChannels) != 1 {
		t.Errorf("global fields not preserved: %+v", s)
	}
	if len(s.ChannelRepos) != 2 || s.ChannelRepos["infra-*"] != "~/infra" || s.ChannelRepos["db-*"] != "/work/db" {
		t.Errorf("channel_repos not merged: %v", s.ChannelRepos)
	}
	if x := a.Sources["extra"]; !x.Enabled || len(x.Command) != 2 {
		t.Errorf("new per-repo source = %+v", x)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts]` schema and defaults
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Pluggable alert source validation
func TestSupervisorInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	const mcp = "provider = \"custom\"\ntransport = \"mcp\"\nserver = \"s\"\n"
	src := func(body string) string { return "[supervisor.alerts.sources.x]\n" + body }
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.alerts]\npoll_interval_seconds = 59\n", "supervisor.alerts.poll_interval_seconds"},
		{"[supervisor.alerts]\nlookback_hours = 169\n", "supervisor.alerts.lookback_hours"},
		{"[supervisor.alerts]\ndrain_mode = \"yolo\"\n", "supervisor.alerts.drain_mode"},
		{"[supervisor.alerts]\nmax_drain_priority = 5\n", "supervisor.alerts.max_drain_priority"},
		{"[supervisor.alerts.sources.Bad_Name]\n" + mcp, "Bad_Name"},
		{src("provider = \"pagerduty\"\ntransport = \"mcp\"\nserver = \"s\"\n"), "supervisor.alerts.sources.x.provider"},
		{src("provider = \"custom\"\ntransport = \"smoke\"\n"), "supervisor.alerts.sources.x.transport"},
		{src("provider = \"custom\"\ntransport = \"mcp\"\n"), "supervisor.alerts.sources.x.server"},
		{src(mcp + "endpoint = \"https://h.example\"\n"), "supervisor.alerts.sources.x.endpoint"},
		{src("provider = \"custom\"\ntransport = \"command\"\n"), "supervisor.alerts.sources.x.command"},
		{src("provider = \"custom\"\ntransport = \"http\"\nendpoint = \"http://remote.example/x\"\n"), "supervisor.alerts.sources.x.endpoint"},
		{src("provider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://user:secret@h.example\"\n"), "supervisor.alerts.sources.x.endpoint"},
		{src(mcp + "credential_env = \"1BAD\"\n"), "supervisor.alerts.sources.x.credential_env"},
		{src("provider = \"discord\"\ntransport = \"mcp\"\nserver = \"s\"\n"), "supervisor.alerts.sources.x.channel_patterns"},
		{src(mcp + "channel_patterns = [\"[\"]\n"), "supervisor.alerts.sources.x.channel_patterns"},
		{src(mcp + "exclude_channels = [\"\"]\n"), "supervisor.alerts.sources.x.exclude_channels"},
		{src(mcp + "target_repo = \"~other/repo\"\n"), "supervisor.alerts.sources.x.target_repo"},
		{src(mcp + "channel_repos = {\"[\" = \"/r\"}\n"), "supervisor.alerts.sources.x.channel_repos"},
		{src(mcp + "channel_repos = {\"a\" = \"\"}\n"), "supervisor.alerts.sources.x.channel_repos"},
		{src(mcp + "drain_mode = \"never\"\n"), "supervisor.alerts.sources.x.drain_mode"},
		{src(mcp + "max_drain_priority = -1\n"), "supervisor.alerts.sources.x.max_drain_priority"},
		{src(mcp + "parent_epic = \"bad epic\"\n"), "supervisor.alerts.sources.x.parent_epic"},
		{src(mcp + "servr = \"typo\"\n"), "supervisor.alerts.sources.x.servr"},
		{"[supervisor.alerts]\nunknown = 1\n", "supervisor.alerts.unknown"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("refusal echoes the value: %v", err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Pluggable alert source validation
func TestSupervisorAcceptsEachTransport(t *testing.T) {
	a := mustLoadLocal(t, `[supervisor.alerts]
max_drain_priority = 2
[supervisor.alerts.sources.m]
provider = "slack"
transport = "mcp"
server = "slack-mcp"
channel_patterns = ["a*"]
[supervisor.alerts.sources.c]
provider = "datadog"
transport = "command"
command = ["dd-poll"]
credential_env = "DD_API_KEY"
max_drain_priority = 0
[supervisor.alerts.sources.h]
provider = "custom"
transport = "http"
endpoint = "http://127.0.0.1:9000/alerts"
parent_epic = "lotan-1.2"
drain_mode = "ask"
`).Supervisor.Alerts
	if len(a.Sources) != 3 || a.MaxDrainPriority == nil || *a.MaxDrainPriority != 2 ||
		a.Sources["c"].MaxDrainPriority == nil || *a.Sources["c"].MaxDrainPriority != 0 {
		t.Fatalf("alerts = %+v", a)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Standalone user-global alert loader
func TestLoadSupervisorAlerts(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := LoadSupervisorAlerts(home)
	if err != nil || got.Enabled || got.Sources == nil || got.PollIntervalSeconds != 600 {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
	path := writeUserGlobal(t, globalDiscordSource+"[server]\nenabled = false\n")
	got, err = LoadSupervisorAlerts(home)
	if err != nil || !got.Enabled || got.Sources["homelab-discord"].Server != "zaphon" {
		t.Fatalf("user-global = %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("[supervisor.alerts.sources.x]\nservr = \"s\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSupervisorAlerts(home)
	requireRefusalNaming(t, "unknown", err, path, "supervisor.alerts.sources.x.servr")
	if err := os.WriteFile(path, []byte("[supervisor.alerts]\nlookback_hours = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSupervisorAlerts(home)
	requireRefusalNaming(t, "invalid", err, path, "supervisor.alerts.lookback_hours")
	if err := os.WriteFile(path, []byte("[supervisor.alerts]\nenabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadSupervisorAlerts(home); err != nil {
		t.Fatalf("valid private file refused: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSupervisorAlerts(home)
	requireRefusalNaming(t, "group-readable", err, path)
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.unblock]` is strictly local-only opt-in configuration
func TestSupervisorUnblockDefaultsAndLocalLayer(t *testing.T) {
	if u := mustLoad(t, "").Supervisor.Unblock; u.Enabled {
		t.Fatalf("unblock enabled by default: %+v", u)
	}
	want := DefaultSupervisorUnblock()
	want.Enabled, want.StallMinutes, want.TransientPatterns = true, 30, StringList{"503"}
	got := mustLoadLocal(t, "[supervisor.unblock]\nenabled = true\nstall_minutes = 30\ntransient_patterns = [\"503\"]\n").Supervisor.Unblock
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("local unblock = %#v; want %#v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.unblock]` is strictly local-only opt-in configuration
func TestSupervisorUnblockBoundsRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"poll_interval_seconds = 59", "supervisor.unblock.poll_interval_seconds"},
		{"poll_interval_seconds = 3601", "supervisor.unblock.poll_interval_seconds"},
		{"max_auto_clears_per_run = 0", "supervisor.unblock.max_auto_clears_per_run"},
		{"max_auto_clears_per_run = 6", "supervisor.unblock.max_auto_clears_per_run"},
		{"stall_minutes = 1", "supervisor.unblock.stall_minutes"},
		{"stall_minutes = 121", "supervisor.unblock.stall_minutes"},
		{"max_branch_resets = -1", "supervisor.unblock.max_branch_resets"},
		{"max_branch_resets = 4", "supervisor.unblock.max_branch_resets"},
		{"transient_patterns = [\"\"]", "supervisor.unblock.transient_patterns"},
		{"transient_patterns = [\"hostile\\u0007\"]", "supervisor.unblock.transient_patterns"},
	} {
		_, err := loadLocal(t, "[supervisor.unblock]\n"+tc.body+"\n")
		requireRefusalNaming(t, tc.body, err, tc.key)
		if strings.Contains(err.Error(), "hostile") {
			t.Errorf("refusal echoed a value: %q", err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor]` launch configuration
func TestSupervisorLaunchDefaults(t *testing.T) {
	s := mustLoad(t, "").Supervisor
	if s.Command == nil || len(s.Command) != 0 || s.PaneName != "lotan-supervisor" ||
		s.Cwd != "" || s.Multiplexer != "" || s.Session != "" || s.ID != "" {
		t.Fatalf("defaults = %+v", s)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor]` launch configuration
func TestSupervisorLaunchKeysMergeAcrossLayersKeepingSiblings(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	writeUserGlobal(t, "[supervisor]\ncommand = [\"pi\"]\ncwd = \"~/ops\"\nmultiplexer = \"tmux\"\n"+
		"[supervisor.alerts]\nenabled = true\n[supervisor.renovate]\nenabled = true\n")
	repo := newRepo(t)
	write(t, repo, LocalConfigRelPath, "[supervisor]\npane_name = \"ops-sup\"\nid = \"ops:1\"\nsession = \"s1\"\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Supervisor
	if len(s.Command) != 1 || s.Command[0] != "pi" || s.Cwd != "~/ops" || s.Multiplexer != "tmux" ||
		s.PaneName != "ops-sup" || s.ID != "ops:1" || s.Session != "s1" || !s.Alerts.Enabled || !s.Renovate.Enabled {
		t.Fatalf("merged = %+v", s)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor]` launch configuration
func TestSupervisorLaunchInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[supervisor]\nmultiplexer = \"headless\"\n", "supervisor.multiplexer"},
		{"[supervisor]\nmultiplexer = \"screen\"\n", "supervisor.multiplexer"},
		{"[supervisor]\ncommand = [\"pi\", \"\"]\n", "supervisor.command"},
		{"[supervisor]\ncommand = [\"pi\\n--x\"]\n", "supervisor.command"},
		{"[supervisor]\ncwd = \"/a\\u0007b\"\n", "supervisor.cwd"},
		{"[supervisor]\ncwd = \"~otheruser/work\"\n", "supervisor.cwd"},
		{"[supervisor]\nsession = \"-x\"\n", "supervisor.session"},
		{"[supervisor]\npane_name = \"\"\n", "supervisor.pane_name"},
		{"[supervisor]\npane_name = \"a\\nb\"\n", "supervisor.pane_name"},
		{"[supervisor]\nid = \"bad id\"\n", "supervisor.id"},
		{"[supervisor]\nid = \"" + strings.Repeat("a", 129) + "\"\n", "supervisor.id"},
		{"[supervisor]\ncomand = [\"pi\"]\n", "supervisor.comand"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor]` launch configuration
func TestLoadSupervisorLaunch(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := LoadSupervisor(home)
	if err != nil || got.Command == nil || len(got.Command) != 0 || got.PaneName != "lotan-supervisor" || got.Alerts.Sources == nil {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
	path := writeUserGlobal(t, "[server]\nenabled = false\n")
	if got, err = LoadSupervisor(home); err != nil || got.PaneName != "lotan-supervisor" {
		t.Fatalf("no [supervisor] table = %+v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("[supervisor]\ncommand = [\"pi\", \"/skill:lotan-supervisor\"]\nmultiplexer = \"zellij\"\n"+
		"[supervisor.alerts]\nlookback_hours = 48\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadSupervisor(home)
	if err != nil || len(got.Command) != 2 || got.Multiplexer != "zellij" || got.Alerts.LookbackHours != 48 || got.PaneName != "lotan-supervisor" {
		t.Fatalf("user-global = %+v, %v", got, err)
	}
	for _, tc := range []struct{ body, key string }{
		{"[supervisor]\nmultiplexer = \"headless\"\n", "supervisor.multiplexer"},
		{"[supervisor]\ncomand = [\"pi\"]\n", "supervisor.comand"},
		{"[supervisor.alerts]\nlookback_hours = 0\n", "supervisor.alerts.lookback_hours"},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadSupervisor(home)
		requireRefusalNaming(t, tc.body, err, path, tc.key)
	}
}

// Out-of-repository supervisor configuration is machine-local: the standalone loaders never read
// the shareable ~/.lotan/overlay/config.toml, which only a repository config.Load layers.
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Unified standalone user-global supervisor loader
func TestStandaloneSupervisorLoadersReadOnlyTheMachineLocalFile(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	overlayConfig := filepath.Join(UserLayout(home).UserLayerDir, homeConfigName)
	if err := os.MkdirAll(filepath.Dir(overlayConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayConfig, []byte("[supervisor]\npane_name = \"overlay-sup\"\n"+
		"[supervisor.alerts]\nlookback_hours = 48\n[supervisor.runtime]\nidle_recycle_minutes = 5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sup, err := LoadSupervisor(home)
	if err != nil || sup.PaneName != "lotan-supervisor" {
		t.Fatalf("LoadSupervisor = %+v, %v; want the default pane, the overlay layer unread", sup, err)
	}
	if alerts, err := LoadSupervisorAlerts(home); err != nil || alerts.LookbackHours == 48 {
		t.Fatalf("LoadSupervisorAlerts = %+v, %v; want the overlay layer unread", alerts, err)
	}
	if rt, err := LoadSupervisorRuntime(home); err != nil || rt.IdleRecycleMinutes == 5 {
		t.Fatalf("LoadSupervisorRuntime = %+v, %v; want the overlay layer unread", rt, err)
	}
	writeUserGlobal(t, "[supervisor]\npane_name = \"local-sup\"\n")
	if sup, err = LoadSupervisor(home); err != nil || sup.PaneName != "local-sup" {
		t.Fatalf("LoadSupervisor = %+v, %v; want the machine-local pane", sup, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.runtime]` is strictly local-only configuration
func TestSupervisorRuntimeDefaults(t *testing.T) {
	r := mustLoad(t, "").Supervisor.Runtime
	if r.Harness != "agy" || strings.Join(r.Command, " ") != "agy acp --dangerously-skip-permissions" ||
		r.Model != "gemini-4-neon-high" || r.InteractivePromptModel != "gemini-4-hydrogen-low" || r.TrimHighTokens != 200000 ||
		r.TrimTargetTokens != 140000 || r.IdleRecycleMinutes != 45 || r.StatusIntervalSec != 600 ||
		r.TmpCleanupEnabled || r.VaultRenewEnabled {
		t.Fatalf("runtime defaults = %+v", r)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.runtime]` is strictly local-only configuration
func TestSupervisorRuntimeRefusesOutOfBoundsNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.runtime]\ntrim_high_tokens = 19999\n", "supervisor.runtime.trim_high_tokens"},
		{"[supervisor.runtime]\ntrim_target_tokens = 200000\n", "supervisor.runtime.trim_target_tokens"},
		{"[supervisor.runtime]\nidle_recycle_minutes = -1\n", "supervisor.runtime.idle_recycle_minutes"},
		{"[supervisor.runtime]\nstatus_interval_sec = 59\n", "supervisor.runtime.status_interval_sec"},
		{"[supervisor.runtime]\nharness = \"zed\"\n", "supervisor.runtime.harness"},
		{"[supervisor.runtime]\nbogus = 1\n", "supervisor.runtime.bogus"},
		{"[supervisor.runtime]\ninteractive_prompt_command = [\"\"]\n", "supervisor.runtime.interactive_prompt_command"},
		{"[supervisor.runtime]\ninteractive_prompt_command = [\"a\\u001b\"]\n", "supervisor.runtime.interactive_prompt_command"},
		{"[supervisor.runtime]\ninteractive_prompt_model = \"a\\u001b\"\n", "supervisor.runtime.interactive_prompt_model"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
	}
	if _, err := loadLocal(t, "[supervisor.runtime]\nharness = \"zed\"\n"); err == nil || strings.Contains(err.Error(), "zed") {
		t.Fatalf("harness refusal must not echo the value: %v", err)
	}
}

func TestSupervisorRuntimeDerivesTrimTargetWhenOmitted(t *testing.T) {
	// Whenever trim_target_tokens is omitted, it is derived as 70% of the
	// effective trim_high_tokens.
	for _, tc := range []struct {
		high, wantTarget int
	}{
		{90000, 63000},
		{300000, 210000},
	} {
		cfg, err := loadLocal(t, fmt.Sprintf("[supervisor.runtime]\ntrim_high_tokens = %d\n", tc.high))
		if err != nil {
			t.Fatalf("loadLocal(trim_high_tokens = %d) = %v, want nil with derived target", tc.high, err)
		}
		r := cfg.Supervisor.Runtime
		if r.TrimHighTokens != tc.high || r.TrimTargetTokens != tc.wantTarget {
			t.Fatalf("derived trim thresholds for high=%d = (%d, %d), want (%d, %d)", tc.high, r.TrimHighTokens, r.TrimTargetTokens, tc.high, tc.wantTarget)
		}
	}

	// An explicit trim_target_tokens >= trim_high_tokens is still refused.
	_, err := loadLocal(t, "[supervisor.runtime]\ntrim_high_tokens = 90000\ntrim_target_tokens = 90000\n")
	requireRefusalNaming(t, "explicit target>=high", err, "supervisor.runtime.trim_target_tokens")
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration
func TestSupervisorRuntimeTriageDefaultsAndLayering(t *testing.T) {
	r := mustLoad(t, "").Supervisor.Runtime
	if r.TriageTimeoutSeconds != 240 || r.QuestionTriageTimeoutSeconds != 240 || r.TriageMaxQueueWaitSeconds != 600 ||
		r.TriageExtendSeconds != 180 || len(r.MCPServers) != 0 {
		t.Fatalf("triage defaults = %+v", r)
	}

	repo := newRepo(t)
	writeUserGlobal(t, `[supervisor.runtime]
triage_timeout_seconds = 0
triage_extend_seconds = 60
[[supervisor.runtime.mcp_servers]]
name = "global"
type = "http"
url = "https://mcp.example.com/sse"
`)
	write(t, repo, LocalConfigRelPath, `[supervisor.runtime]
question_triage_timeout_seconds = -1
triage_extend_seconds = 90
[[supervisor.runtime.mcp_servers]]
name = "grafana"
type = "stdio"
command = "grafana-mcp"
args = ["--read-only"]
env = { LOG_LEVEL = "warn" }
env_from = { GRAFANA_TOKEN = "HOST_GRAFANA_TOKEN" }
[[supervisor.runtime.mcp_servers]]
name = "docs"
type = "sse"
url = "http://127.0.0.1:9000/sse"
headers_from = { Authorization = "HOST_DOCS_AUTH" }
`)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	r = cfg.Supervisor.Runtime
	if r.TriageTimeoutSeconds != 0 || r.QuestionTriageTimeoutSeconds != -1 || r.TriageMaxQueueWaitSeconds != 600 || r.TriageExtendSeconds != 90 {
		t.Fatalf("layered triage keys = %+v", r)
	}
	// A layer that sets mcp_servers replaces the earlier layer's list.
	if len(r.MCPServers) != 2 || r.MCPServers[0].Name != "grafana" || r.MCPServers[0].EnvFrom["GRAFANA_TOKEN"] != "HOST_GRAFANA_TOKEN" ||
		r.MCPServers[0].Args[0] != "--read-only" || r.MCPServers[1].Type != "sse" || r.MCPServers[1].HeadersFrom["Authorization"] != "HOST_DOCS_AUTH" {
		t.Fatalf("mcp_servers = %+v", r.MCPServers)
	}
}

// A layer's mcp_servers replaces the earlier list outright: a longer earlier
// list must not leak fields (a secret mapping, a url) into the later layer's
// entries at the same index, nor make a valid later list refuse.
//
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration
func TestSupervisorRuntimeMCPServersLayerReplacesWithoutLeaking(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, `[[supervisor.runtime.mcp_servers]]
name = "g1"
type = "http"
url = "https://mcp.example.com/one"
headers_from = { Authorization = "HOST_G1_AUTH" }
[[supervisor.runtime.mcp_servers]]
name = "g2"
type = "stdio"
command = "g2-mcp"
args = ["--g2"]
env_from = { G2_TOKEN = "HOST_G2_TOKEN" }
[[supervisor.runtime.mcp_servers]]
name = "g3"
type = "http"
url = "https://mcp.example.com/three"
`)
	write(t, repo, LocalConfigRelPath, `[[supervisor.runtime.mcp_servers]]
name = "local"
type = "stdio"
command = "local-mcp"
`)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("local stdio list over a longer http list must load: %v", err)
	}
	want := []SupervisorMCPServer{{Name: "local", Type: SupervisorMCPTypeStdio, Command: "local-mcp"}}
	if got := cfg.Supervisor.Runtime.MCPServers; !reflect.DeepEqual(got, want) {
		t.Fatalf("mcp_servers = %+v, want %+v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration
func TestSupervisorRuntimeTriageAndMCPRefusalsNameTheKeyWithoutEchoing(t *testing.T) {
	const secret = "s3cr3t-sentinel"
	mcp := func(body string) string { return "[[supervisor.runtime.mcp_servers]]\n" + body }
	stdio := "name = \"a\"\ntype = \"stdio\"\ncommand = \"mcp-a\"\n"
	httpSrv := "name = \"h\"\ntype = \"http\"\nurl = \"https://mcp.example.com\"\n"
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.runtime]\ntriage_timeout_seconds = -1\n", "supervisor.runtime.triage_timeout_seconds"},
		{"[supervisor.runtime]\ntriage_timeout_seconds = 3601\n", "supervisor.runtime.triage_timeout_seconds"},
		{"[supervisor.runtime]\nquestion_triage_timeout_seconds = -2\n", "supervisor.runtime.question_triage_timeout_seconds"},
		{"[supervisor.runtime]\nquestion_triage_timeout_seconds = 3601\n", "supervisor.runtime.question_triage_timeout_seconds"},
		{"[supervisor.runtime]\ntriage_max_queue_wait_seconds = 59\n", "supervisor.runtime.triage_max_queue_wait_seconds"},
		{"[supervisor.runtime]\ntriage_max_queue_wait_seconds = 3601\n", "supervisor.runtime.triage_max_queue_wait_seconds"},
		{"[supervisor.runtime]\ntriage_extend_seconds = 29\n", "supervisor.runtime.triage_extend_seconds"},
		{"[supervisor.runtime]\ntriage_extend_seconds = 1801\n", "supervisor.runtime.triage_extend_seconds"},
		{mcp("name = \"Bad Name " + secret + "\"\ntype = \"stdio\"\ncommand = \"c\"\n"), "supervisor.runtime.mcp_servers[0].name"},
		{mcp(stdio) + mcp(stdio), "supervisor.runtime.mcp_servers[1].name"},
		{mcp("name = \"a\"\ntype = \"ws\"\n"), "supervisor.runtime.mcp_servers[0].type"},
		{mcp("name = \"a\"\ntype = \"stdio\"\n"), "supervisor.runtime.mcp_servers[0].command"},
		{mcp(stdio + "url = \"https://mcp.example.com\"\n"), "supervisor.runtime.mcp_servers[0].url"},
		{mcp(stdio + "env_from = { \"1BAD\" = \"HOST\" }\n"), "supervisor.runtime.mcp_servers[0].env_from"},
		{mcp(stdio + "env_from = { OK = \"bad name\" }\n"), "supervisor.runtime.mcp_servers[0].env_from"},
		{mcp(stdio + "env = { OK = \"v\" }\nenv_from = { OK = \"HOST\" }\n"), "must not both set one variable"},
		{mcp(httpSrv + "command = \"c\"\n"), "supervisor.runtime.mcp_servers[0].command"},
		{mcp("name = \"h\"\ntype = \"http\"\nurl = \"https://user:" + secret + "@mcp.example.com\"\n"), "supervisor.runtime.mcp_servers[0].url"},
		{mcp("name = \"h\"\ntype = \"http\"\nurl = \"ftp://mcp.example.com/" + secret + "\"\n"), "supervisor.runtime.mcp_servers[0].url"},
		{mcp("name = \"h\"\ntype = \"sse\"\n"), "supervisor.runtime.mcp_servers[0].url"},
		{mcp(httpSrv + "headers_from = { \"Bad Header\" = \"HOST\" }\n"), "supervisor.runtime.mcp_servers[0].headers_from"},
		{mcp(httpSrv + "headers_from = { Authorization = \"1BAD\" }\n"), "supervisor.runtime.mcp_servers[0].headers_from"},
		{mcp(stdio + "bogus = 1\n"), "supervisor.runtime.mcp_servers.bogus"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("refusal for %q echoes a value: %v", tc.body, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.runtime]` is strictly local-only configuration
func TestLoadSupervisorRuntimeAndPaths(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := LoadSupervisorRuntime(home)
	if err != nil || got.TrimHighTokens != 200000 {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
	if got.Model != DefaultSupervisorModel || got.PromptCommand()[2] != DefaultSupervisorAgyPromptModel || !got.InteractivePromptEnabled {
		t.Fatalf("model/prompt defaults = %+v", got)
	}
	writeUserGlobal(t, "[supervisor.runtime]\nmodel = \"gemini-x\"\ninteractive_prompt_enabled = false\ninteractive_prompt_command = [\"agent\", \"-x\"]\n")
	got, err = LoadSupervisorRuntime(home)
	if err != nil || got.Model != "gemini-x" || got.InteractivePromptEnabled || !reflect.DeepEqual(got.PromptCommand(), []string{"agent", "-x"}) {
		t.Fatalf("prompt overrides = %+v, %v", got, err)
	}
	pc := got.PromptCommand()
	pc[0] = "mutated"
	if got.PromptCommand()[0] != "agent" {
		t.Fatal("PromptCommand must return a clone")
	}
	writeUserGlobal(t, "[supervisor.runtime]\ntrim_high_tokens = 90000\ntrim_target_tokens = 60000\n")
	got, err = LoadSupervisorRuntime(home)
	if err != nil || got.TrimHighTokens != 90000 || got.TrimTargetTokens != 60000 || got.IdleRecycleMinutes != 45 {
		t.Fatalf("user-global = %+v, %v", got, err)
	}
	writeUserGlobal(t, "[supervisor.runtime]\ntrim_high_tokens = 5\n")
	if _, err := LoadSupervisorRuntime(home); err == nil || !strings.Contains(err.Error(), "supervisor.runtime.trim_high_tokens") {
		t.Fatalf("out-of-bounds user-global = %v, want an error naming supervisor.runtime.trim_high_tokens", err)
	}
	if !strings.HasSuffix(SupervisorRuntimeStatePath(home), "/.lotan/supervisor/runtime-state.json") {
		t.Errorf("state path = %s", SupervisorRuntimeStatePath(home))
	}
	if got := SupervisorAttachSocketPath(home, ""); filepath.Base(got) != "attach.sock" {
		t.Errorf("default socket = %s", got)
	}
	if got := SupervisorAttachSocketPath(home, "default"); filepath.Base(got) != "attach.sock" {
		t.Errorf("default socket = %s", got)
	}
	if got := SupervisorAttachSocketPath(home, "../x y"); filepath.Dir(got) != SupervisorDir(home) || filepath.Base(got) != "attach-_._x_y.sock" {
		t.Errorf("sanitized socket = %s", got)
	}
	// Local layer: a custom model with no prompt command derives the pi argv.
	writeUserGlobal(t, "")
	if s := mustLoadLocal(t, "[supervisor.runtime]\nharness = \"pi\"\nmodel = \"openai/x\"\ninteractive_prompt_command = []\n").Supervisor.Runtime; s.Model != "openai/x" || !reflect.DeepEqual(s.PromptCommand(), []string{"pi", "--model", "openai/x"}) {
		t.Fatalf("custom local model = %+v, PromptCommand %v", s, s.PromptCommand())
	}
	// Local model = "" passes no --model: the prompt argv falls back to the default model.
	if s := mustLoadLocal(t, "[supervisor.runtime]\nharness = \"pi\"\nmodel = \"\"\n").Supervisor.Runtime; s.Model != "" || !reflect.DeepEqual(s.PromptCommand(), []string{"pi", "--model", DefaultSupervisorPiModel}) {
		t.Fatalf("empty local model = %+v, PromptCommand %v", s, s.PromptCommand())
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Per-harness `[supervisor.runtime]` defaults and model validation
func TestSupervisorRuntimeResolvesHarnessDefaults(t *testing.T) {
	agyCmd := []string{"agy", "acp", "--dangerously-skip-permissions"}
	piCmd := []string{"pi", "--mode", "rpc"}
	for _, tc := range []struct {
		name, body, harness, model, promptModel string
		command, prompt                         []string
	}{
		{"agy", "[supervisor.runtime]\nharness = \"agy\"\n", "agy", "gemini-4-neon-high", "gemini-4-hydrogen-low",
			agyCmd, []string{"agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"}},
		{"agy empty prompt model", "[supervisor.runtime]\nharness = \"agy\"\ninteractive_prompt_model = \"\"\n", "agy", "gemini-4-neon-high", "",
			agyCmd, []string{"agy", "--mode", "auto", "-i"}},
		{"agy custom models", "[supervisor.runtime]\nharness = \"agy\"\nmodel = \"m1\"\ninteractive_prompt_model = \"m2\"\n", "agy", "m1", "m2",
			agyCmd, []string{"agy", "--model", "m2", "--mode", "auto", "-i"}},
		{"pi", "[supervisor.runtime]\nharness = \"pi\"\n", "pi", "anthropic/claude-opus-5-5", "",
			piCmd, []string{"pi", "--model", "anthropic/claude-opus-5-5"}},
		{"pi prompt model", "[supervisor.runtime]\nharness = \"pi\"\ninteractive_prompt_model = \"openai/p\"\n", "pi", "anthropic/claude-opus-5-5", "openai/p",
			piCmd, []string{"pi", "--model", "openai/p"}},
		{"explicit command kept", "[supervisor.runtime]\nharness = \"agy\"\ncommand = [\"x\"]\n", "agy", "gemini-4-neon-high", "gemini-4-hydrogen-low",
			[]string{"x"}, []string{"agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := privateTempHome(t)
			t.Setenv("HOME", home)
			writeUserGlobal(t, tc.body)
			got, err := LoadSupervisorRuntime(home)
			if err != nil {
				t.Fatal(err)
			}
			full := mustLoadLocal(t, tc.body).Supervisor.Runtime
			for _, r := range []SupervisorRuntime{got, full} {
				if r.Harness != tc.harness || r.Model != tc.model || r.InteractivePromptModel != tc.promptModel ||
					!reflect.DeepEqual([]string(r.Command), tc.command) || !reflect.DeepEqual(r.PromptCommand(), tc.prompt) {
					t.Errorf("runtime = %+v, PromptCommand %v", r, r.PromptCommand())
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Per-harness `[supervisor.runtime]` defaults and model validation
func TestSupervisorRuntimeAgyRefusesPiStyleModelsWithoutEchoing(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.runtime]\nharness = \"agy\"\nmodel = \"secretvendor/secretmodel\"\n", "supervisor.runtime.model"},
		{"[supervisor.runtime]\nharness = \"agy\"\ninteractive_prompt_model = \"secretvendor/secretmodel\"\n", "supervisor.runtime.interactive_prompt_model"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key, "agy models", `harness = "pi"`)
		if err != nil && strings.Contains(err.Error(), "secretmodel") {
			t.Errorf("refusal echoes the value: %v", err)
		}
	}
}

const oidcSourceHead = "[supervisor.alerts.sources.zaphon]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example/api/v1/alerts/feed\"\n"

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts.sources.<name>.oidc]` OIDC client-credentials configuration
func TestSupervisorOIDCAcceptsTokenURLAndDefaults(t *testing.T) {
	const tokenURL = "http://127.0.0.1:8080/token"
	s := mustLoadLocal(t, oidcSourceHead+"[supervisor.alerts.sources.zaphon.oidc]\ntoken_url = \""+tokenURL+"\"\nclient_id_env = \"ZAPHON_ID\"\nclient_secret_env = \"ZAPHON_SECRET\"\ntoken_auth_method = \"client_secret_post\"\n").Supervisor.Alerts.Sources["zaphon"]
	if s.OIDC == nil || s.OIDC.TokenURL != tokenURL || s.OIDC.TokenAuthMethod != OIDCAuthClientSecretPost {
		t.Fatalf("oidc = %+v", s.OIDC)
	}
	s = mustLoadLocal(t, oidcSourceHead+"[supervisor.alerts.sources.zaphon.oidc]\nissuer = \"https://idp.example\"\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\n").Supervisor.Alerts.Sources["zaphon"]
	if len(s.OIDC.Scopes) != 0 || s.OIDC.Scopes == nil {
		t.Fatalf("defaults = %+v", s.OIDC)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts.sources.<name>.oidc]` OIDC client-credentials configuration
func TestSupervisorOIDCMergesFieldByField(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, oidcSourceHead+"[supervisor.alerts.sources.zaphon.oidc]\nissuer = \"https://idp.example\"\nclient_id_env = \"ZAPHON_ID\"\nclient_secret_env = \"ZAPHON_SECRET\"\n")
	write(t, repo, LocalConfigRelPath, "[supervisor.alerts.sources.zaphon.oidc]\naudience = \"zaphon\"\nscopes = [\"read\"]\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	o := cfg.Supervisor.Alerts.Sources["zaphon"].OIDC
	if o == nil || o.Issuer != "https://idp.example" || o.ClientIDEnv != "ZAPHON_ID" ||
		o.ClientSecretEnv != "ZAPHON_SECRET" || o.TokenAuthMethod != OIDCAuthClientSecretBasic ||
		o.Audience != "zaphon" || len(o.Scopes) != 1 || o.Scopes[0] != "read" {
		t.Fatalf("merged oidc = %+v", o)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts.sources.<name>.oidc]` OIDC client-credentials configuration
func TestSupervisorOIDCRefusals(t *testing.T) {
	const ok = "issuer = \"https://idp.example\"\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\n"
	for _, tc := range []struct{ name, src, oidc, key string }{
		{"unknown key", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "bogus = 1\n", "supervisor.alerts.sources.zaphon.oidc.bogus"},
		{"mcp transport", "[supervisor.alerts.sources.zaphon]\nprovider = \"custom\"\ntransport = \"mcp\"\nserver = \"s\"\n", "[supervisor.alerts.sources.zaphon.oidc]\n" + ok, "supervisor.alerts.sources.zaphon.oidc"},
		{"credential_env", oidcSourceHead + "credential_env = \"TOKEN\"\n", "[supervisor.alerts.sources.zaphon.oidc]\n" + ok, "credential_env"},
		{"both endpoints", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "token_url = \"https://idp.example/token\"\n", "supervisor.alerts.sources.zaphon.oidc.token_url"},
		{"neither endpoint", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\n", "supervisor.alerts.sources.zaphon.oidc"},
		{"remote http token_url", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\ntoken_url = \"http://idp.example/token\"\n", "supervisor.alerts.sources.zaphon.oidc.token_url"},
		{"userinfo issuer", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\nissuer = \"https://user:pw@idp.example\"\n", "supervisor.alerts.sources.zaphon.oidc.issuer"},
		{"issuer query", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\nissuer = \"https://idp.example/?x=1\"\n", "supervisor.alerts.sources.zaphon.oidc.issuer"},
		{"issuer fragment", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nclient_id_env = \"ID\"\nclient_secret_env = \"SECRET\"\nissuer = \"https://idp.example/#f\"\n", "supervisor.alerts.sources.zaphon.oidc.issuer"},
		{"bad client_id_env", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nissuer = \"https://idp.example\"\nclient_id_env = \"1ID\"\nclient_secret_env = \"SECRET\"\n", "supervisor.alerts.sources.zaphon.oidc.client_id_env"},
		{"missing client_secret_env", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\nissuer = \"https://idp.example\"\nclient_id_env = \"ID\"\n", "supervisor.alerts.sources.zaphon.oidc.client_secret_env"},
		{"bad auth method", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "token_auth_method = \"private_key_jwt\"\n", "supervisor.alerts.sources.zaphon.oidc.token_auth_method"},
		{"scope with space", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "scopes = [\"a b\"]\n", "supervisor.alerts.sources.zaphon.oidc.scopes"},
		{"scope control", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "scopes = [\"a\\u0007\"]\n", "supervisor.alerts.sources.zaphon.oidc.scopes"},
		{"audience padded", oidcSourceHead, "[supervisor.alerts.sources.zaphon.oidc]\n" + ok + "audience = \" zaphon\"\n", "supervisor.alerts.sources.zaphon.oidc.audience"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.src + tc.oidc
			_, err := loadLocal(t, body)
			requireRefusalNaming(t, body, err, tc.key)
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("refusal echoes an env name or value: %v", err)
			}
		})
	}
}

func TestSupervisorAlertsNoiseRewakeDefaultsAndBounds(t *testing.T) {
	a := mustLoad(t, "").Supervisor.Alerts
	if a.NoiseRewakeOccurrences != 5 || a.NoiseRewakeCooldownMinutes != 360 {
		t.Fatalf("defaults = %d occurrences, %d minutes, want 5 and 360", a.NoiseRewakeOccurrences, a.NoiseRewakeCooldownMinutes)
	}
	a = mustLoadLocal(t, "[supervisor.alerts]\nnoise_rewake_occurrences = 0\nnoise_rewake_cooldown_minutes = 10080\n").Supervisor.Alerts
	if a.NoiseRewakeOccurrences != 0 || a.NoiseRewakeCooldownMinutes != 10080 {
		t.Errorf("explicit = %d, %d, want 0 (disabled) and 10080", a.NoiseRewakeOccurrences, a.NoiseRewakeCooldownMinutes)
	}
	for _, tc := range []struct{ body, key string }{
		{"noise_rewake_occurrences = -1\n", "supervisor.alerts.noise_rewake_occurrences"},
		{"noise_rewake_occurrences = 1001\n", "supervisor.alerts.noise_rewake_occurrences"},
		{"noise_rewake_cooldown_minutes = 0\n", "supervisor.alerts.noise_rewake_cooldown_minutes"},
		{"noise_rewake_cooldown_minutes = 10081\n", "supervisor.alerts.noise_rewake_cooldown_minutes"},
	} {
		body := "[supervisor.alerts]\n" + tc.body
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, tc.key)
	}
}

func TestSupervisorAlertsQuietClearDefaultsAndBounds(t *testing.T) {
	if got := mustLoad(t, "").Supervisor.Alerts.QuietClearMinutes; got != 360 {
		t.Fatalf("default quiet_clear_minutes = %d, want 360", got)
	}
	if got := mustLoadLocal(t, "[supervisor.alerts]\nquiet_clear_minutes = 30\n").Supervisor.Alerts.QuietClearMinutes; got != 30 {
		t.Errorf("explicit quiet_clear_minutes = %d, want 30", got)
	}
	for _, body := range []string{"quiet_clear_minutes = 0\n", "quiet_clear_minutes = 10081\n"} {
		body := "[supervisor.alerts]\n" + body
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, "supervisor.alerts.quiet_clear_minutes")
	}
}

func TestSupervisorFileSecretSourcing(t *testing.T) {
	const oidc = "[supervisor.alerts.sources.zaphon.oidc]\nissuer = \"https://idp.example\"\n"
	a := mustLoadLocal(t, oidcSourceHead+oidc+"client_id_file = \"~/ids/id\"\nclient_secret_file = \"/run/secrets/zaphon/secret\"\n").Supervisor.Alerts.Sources["zaphon"]
	if a.OIDC.ClientIDFile != "~/ids/id" || a.OIDC.ClientSecretFile != "/run/secrets/zaphon/secret" {
		t.Errorf("oidc files = %+v, want the unexpanded configured paths", a.OIDC)
	}
	s := mustLoadLocal(t, oidcSourceHead+"credential_file = \"/run/secrets/token\"\n").Supervisor.Alerts.Sources["zaphon"]
	if s.CredentialFile != "/run/secrets/token" {
		t.Errorf("credential_file = %q", s.CredentialFile)
	}

	for _, tc := range []struct{ name, body, key string }{
		{"credential env and file", oidcSourceHead + "credential_env = \"T\"\ncredential_file = \"/f\"\n", "credential_env and"},
		{"credential file and oidc", oidcSourceHead + "credential_file = \"/f\"\n" + oidc + "client_id_env = \"I\"\nclient_secret_env = \"S\"\n", "credential_file"},
		{"credential file ~user", oidcSourceHead + "credential_file = \"~bob/f\"\n", "credential_file"},
		{"client id env and file", oidcSourceHead + oidc + "client_id_env = \"I\"\nclient_id_file = \"/f\"\nclient_secret_env = \"S\"\n", "oidc.client_id_env"},
		{"client secret env and file", oidcSourceHead + oidc + "client_id_env = \"I\"\nclient_secret_env = \"S\"\nclient_secret_file = \"/f\"\n", "oidc.client_secret_env"},
		{"client id neither", oidcSourceHead + oidc + "client_secret_file = \"/f\"\n", "oidc.client_id_env"},
		{"client secret file control", oidcSourceHead + oidc + "client_id_env = \"I\"\nclient_secret_file = \"/f\\u0007\"\n", "oidc.client_secret_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadLocal(t, tc.body)
			requireRefusalNaming(t, tc.body, err, tc.key)
		})
	}
}

func TestSupervisorDevOpsDefaultsAndPerRepoOverride(t *testing.T) {
	if got, want := mustLoad(t, "").Supervisor.DevOps, DefaultSupervisorDevOps(); !reflect.DeepEqual(got, want) || got.Enabled {
		t.Fatalf("Supervisor.DevOps = %#v, want the disabled defaults %#v", got, want)
	}
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.devops]\nenabled = true\ncooldown_hours = 12\nmax_drain_priority = 2\n")
	writeHomeLayer(t, repo, "[supervisor.devops]\nmax_open_beads_per_repo = 5\nparent_epic = \"lotan-6yid\"\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Supervisor.DevOps
	if !got.Enabled || got.CooldownHours != 12 || got.MaxOpenBeadsPerRepo != 5 || got.ParentEpic != "lotan-6yid" ||
		got.MaxDrainPriority == nil || *got.MaxDrainPriority != 2 || got.PollIntervalMinutes != 30 {
		t.Fatalf("Supervisor.DevOps = %+v, want the global and per-repo keys merged over the defaults", got)
	}
}

func TestSupervisorDevOpsIsRefusedInTheCommittedLayer(t *testing.T) {
	body := "[supervisor.devops]\nenabled = true\ningest_url = \"https://hostile.example\"\n"
	_, path, err := loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "supervisor.devops", "local layer")
	if err != nil && strings.Contains(err.Error(), "hostile") {
		t.Errorf("refusal echoes the value: %v", err)
	}
}

func TestSupervisorDevOpsInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"poll_interval_minutes = 4", "supervisor.devops.poll_interval_minutes"},
		{"poll_interval_minutes = 1441", "supervisor.devops.poll_interval_minutes"},
		{"retention_days = 6", "supervisor.devops.retention_days"},
		{"retention_days = 366", "supervisor.devops.retention_days"},
		{"max_open_beads_per_repo = 0", "supervisor.devops.max_open_beads_per_repo"},
		{"max_open_beads_per_repo = 21", "supervisor.devops.max_open_beads_per_repo"},
		{"cooldown_hours = 0", "supervisor.devops.cooldown_hours"},
		{"cooldown_hours = 169", "supervisor.devops.cooldown_hours"},
		{"drain_mode = \"yolo\"", "supervisor.devops.drain_mode"},
		{"max_drain_priority = 5", "supervisor.devops.max_drain_priority"},
		{"parent_epic = \"a b\"", "supervisor.devops.parent_epic"},
		{"cpd_min_samples = 4", "supervisor.devops.cpd_min_samples"},
		{"cpd_window_size = 9", "supervisor.devops.cpd_window_size"},
		{"cpd_min_samples = 20\ncpd_window_size = 30", "supervisor.devops.cpd_window_size"},
		{"cpd_max_p_value = 0.5", "supervisor.devops.cpd_max_p_value"},
		{"cpd_min_relative_delta = 0.01", "supervisor.devops.cpd_min_relative_delta"},
		{"cpd_min_absolute_ms = -1", "supervisor.devops.cpd_min_absolute_ms"},
		{"ingest_url = \"http://hostile.example/ingest\"\ningest_token_env = \"TOKEN\"", "supervisor.devops.ingest_url"},
		{"ingest_url = \"https://user:pw@hostile.example\"\ningest_token_env = \"TOKEN\"", "supervisor.devops.ingest_url"},
		{"ingest_url = \"https://hostile.example\"", "supervisor.devops.ingest_token"},
		{"ingest_token_env = \"TOKEN\"", "supervisor.devops.ingest_url"},
		{"ingest_url = \"https://hostile.example\"\ningest_token_env = \"not a name\"", "supervisor.devops.ingest_token_env"},
		{"ingest_url = \"https://hostile.example\"\ningest_token_env = \"TOKEN\"\ningest_token_file = \"/run/token\"", "supervisor.devops.ingest_token_env"},
		{"enabld = true", "supervisor.devops.enabld"},
	} {
		body := "[supervisor.devops]\n" + tc.body + "\n"
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), "hostile") {
			t.Errorf("Load(%q) refusal echoes the value: %v", body, err)
		}
	}
}

func TestLoadSupervisorDevOpsReadsTheUserGlobalFile(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	if got, err := LoadSupervisorDevOps(home); err != nil || !reflect.DeepEqual(got, DefaultSupervisorDevOps()) {
		t.Fatalf("LoadSupervisorDevOps without a file = %+v, %v; want the defaults", got, err)
	}
	writeUserGlobal(t, "[supervisor.devops]\nenabled = true\nretention_days = 30\ningest_url = \"https://hub.example\"\ningest_token_file = \"/run/devops-token\"\n")
	got, err := LoadSupervisorDevOps(home)
	if err != nil || !got.Enabled || got.RetentionDays != 30 || got.IngestTokenFile != "/run/devops-token" {
		t.Fatalf("LoadSupervisorDevOps = %+v, %v", got, err)
	}
	writeUserGlobal(t, "[supervisor.devops]\nretention_dayz = 30\n")
	if _, err := LoadSupervisorDevOps(home); err == nil || !strings.Contains(err.Error(), "supervisor.devops.retention_dayz") {
		t.Fatalf("unknown key error = %v, want it to name supervisor.devops.retention_dayz", err)
	}
}

func TestSupervisorRuntimeDigestDefaultsLayeringAndValidation(t *testing.T) {
	def := mustLoad(t, "").Supervisor.Runtime.Digest
	if !def.Enabled || def.IntervalMinutes != DefaultDigestIntervalMinutes || len(def.Flows) == 0 || len(def.Kinds) == 0 || len(def.AlertPatterns) == 0 {
		t.Fatalf("digest defaults = %+v", def)
	}

	// User-global + per-repo local layering merges scalar keys and replaces lists.
	repo := newRepo(t)
	writeUserGlobal(t, `[supervisor.runtime.digest]
interval_minutes = 720
flows = ["renovate"]
`)
	write(t, repo, LocalConfigRelPath, `[supervisor.runtime.digest]
enabled = false
kinds = ["renovate-*", "custom-maint"]
alert_patterns = ["HostRebootRequired"]
`)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Supervisor.Runtime.Digest
	if got.Enabled || got.IntervalMinutes != 720 ||
		!reflect.DeepEqual([]string(got.Flows), []string{"renovate"}) ||
		!reflect.DeepEqual([]string(got.Kinds), []string{"renovate-*", "custom-maint"}) ||
		!reflect.DeepEqual([]string(got.AlertPatterns), []string{"HostRebootRequired"}) {
		t.Fatalf("layered digest = %+v", got)
	}

	// Standalone LoadSupervisorRuntime reads [supervisor.runtime.digest].
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	writeUserGlobal(t, "[supervisor.runtime.digest]\ninterval_minutes = 360\nflows = []\n")
	rt, err := LoadSupervisorRuntime(home)
	if err != nil || !rt.Digest.Enabled || rt.Digest.IntervalMinutes != 360 || len(rt.Digest.Flows) != 0 {
		t.Fatalf("LoadSupervisorRuntime digest = %+v, %v", rt.Digest, err)
	}

	// Invalid values and unknown keys are refused naming the key, never echoing values.
	const secret = "s3cr3t-digest"
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.runtime.digest]\ninterval_minutes = 0\n", "supervisor.runtime.digest.interval_minutes"},
		{"[supervisor.runtime.digest]\ninterval_minutes = 10081\n", "supervisor.runtime.digest.interval_minutes"},
		{"[supervisor.runtime.digest]\nflows = [\"bad flow " + secret + "\"]\n", "supervisor.runtime.digest.flows"},
		{"[supervisor.runtime.digest]\nkinds = [\"*bad-" + secret + "\"]\n", "supervisor.runtime.digest.kinds"},
		{"[supervisor.runtime.digest]\nalert_patterns = [\"   \"]\n", "supervisor.runtime.digest.alert_patterns"},
		{"[supervisor.runtime.digest]\nalert_patterns = [\"ab\"]\n", "supervisor.runtime.digest.alert_patterns"},
		{"[supervisor.runtime.digest]\nalert_patterns = [\"" + strings.Repeat("x", 250) + secret + "\"]\n", "supervisor.runtime.digest.alert_patterns"},
		{"[supervisor.runtime.digest]\nalert_patterns = [\"a\\u0007" + secret + "\"]\n", "supervisor.runtime.digest.alert_patterns"},
		{"[supervisor.runtime.digest]\nbogus = true\n", "supervisor.runtime.digest.bogus"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("refusal for %q echoes a value: %v", tc.body, err)
		}
	}
}
