package config

import (
	"os"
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

func TestSupervisorDefaults(t *testing.T) {
	a := mustLoad(t, "").Supervisor.Alerts
	if a.Enabled || a.PollIntervalSeconds != 600 || a.LookbackHours != 24 || a.DrainMode != "auto" ||
		a.MaxDrainPriority != nil || a.Sources == nil || len(a.Sources) != 0 {
		t.Fatalf("defaults = %+v", a)
	}
}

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

func TestSupervisorUnblockDefaultsAndLocalLayer(t *testing.T) {
	u := mustLoad(t, "").Supervisor.Unblock
	if u.Enabled || u.PollIntervalSeconds != 300 || u.MaxAutoClearsPerRun != 2 || u.StallMinutes != 15 ||
		u.MaxBranchResets != 1 || !u.AutoAdmitBlockers || len(u.TransientPatterns) != 10 {
		t.Fatalf("unblock defaults = %+v", u)
	}
	got := mustLoadLocal(t, "[supervisor.unblock]\nenabled = true\nstall_minutes = 30\ntransient_patterns = [\"503\"]\n").Supervisor.Unblock
	if !got.Enabled || got.StallMinutes != 30 || got.PollIntervalSeconds != 300 || len(got.TransientPatterns) != 1 {
		t.Fatalf("local unblock = %+v", got)
	}
}

func TestSupervisorUnblockCommittedLayerRefused(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[supervisor.unblock]\nenabled = true\n")
	_, err := Load(repo, "")
	requireRefusalNaming(t, "committed", err, "supervisor.unblock")
}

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
		{"transient_patterns = [\"a\\u0007b\"]", "supervisor.unblock.transient_patterns"},
	} {
		_, err := loadLocal(t, "[supervisor.unblock]\n"+tc.body+"\n")
		requireRefusalNaming(t, tc.body, err, tc.key)
		if strings.Contains(err.Error(), "\x07") {
			t.Errorf("refusal echoed a value: %q", err)
		}
	}
}
