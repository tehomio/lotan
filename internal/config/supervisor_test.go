package config

import (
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

func TestSupervisorLaunchDefaults(t *testing.T) {
	s := mustLoad(t, "").Supervisor
	if s.Command == nil || len(s.Command) != 0 || s.PaneName != "lotan-supervisor" ||
		s.Cwd != "" || s.Multiplexer != "" || s.Session != "" || s.ID != "" {
		t.Fatalf("defaults = %+v", s)
	}
}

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

func TestSupervisorRuntimeDefaults(t *testing.T) {
	r := mustLoad(t, "").Supervisor.Runtime
	if r.Harness != "agy" || strings.Join(r.Command, " ") != "agy acp --dangerously-skip-permissions" ||
		r.Model != "gemini-4-neon-high" || r.InteractivePromptModel != "gemini-4-hydrogen-low" || r.TrimHighTokens != 70000 ||
		r.TrimTargetTokens != 48000 || r.IdleRecycleMinutes != 45 || r.StatusIntervalSec != 600 ||
		r.TmpCleanupEnabled || r.VaultRenewEnabled {
		t.Fatalf("runtime defaults = %+v", r)
	}
}

func TestSupervisorRuntimeRefusesOutOfBoundsNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.runtime]\ntrim_high_tokens = 19999\n", "supervisor.runtime.trim_high_tokens"},
		{"[supervisor.runtime]\ntrim_target_tokens = 70000\n", "supervisor.runtime.trim_target_tokens"},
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

func TestLoadSupervisorRuntimeAndPaths(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := LoadSupervisorRuntime(home)
	if err != nil || got.TrimHighTokens != 70000 {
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
