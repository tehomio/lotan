package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
)

// writeUserGlobal puts body at the current HOME's ~/.lotan/config.toml with
// the private mode the loader requires.
func writeUserGlobal(t *testing.T, body string) string {
	t.Helper()
	dir := fspath.PrivateRootUnder(os.Getenv("HOME"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// localOnlyBodies each set one local-only key; every one is refused in the
// committed layer, naming the key.
var localOnlyBodies = []struct{ key, body string }{
	{"server.enabled", "[server]\nenabled = true\n"},
	{"release_pipeline.golden_tier", "[release_pipeline]\ngolden_tier = \"A\"\n"},
	{"server.mode", "[server]\nmode = \"worker\"\n"},
	{"server.worker_tags", "[server]\nworker_tags = [\"gpu\"]\n"},
	{"server.lease_renew_interval", "[server]\nlease_renew_interval = \"30s\"\n"},
	{"supervisor.command", "[supervisor]\ncommand = [\"pi\", \"/skill:lotan-supervisor\"]\n"},
	{"supervisor.pane_name", "supervisor.pane_name = \"hostile\"\n"},
	{"supervisor.renovate.enabled", "[supervisor.renovate]\nenabled = true\n"},
	{"supervisor.renovate.auto_merge_majors", "supervisor.renovate.auto_merge_majors = true\n"},
	{"supervisor.renovate.merge_method", "[supervisor]\nrenovate = {merge_method = \"merge\"}\n"},
	{"update.auto_update", "[update]\nauto_update = true\n"},
	{"worker.command", "[worker]\ncommand = [\"pi\"]\n"},
	{"worker.research_command", "[worker]\nresearch_command = [\"pi\"]\n"},
	{"worker.env_policy.mode", "[worker.env_policy]\nmode = \"inherit\"\n"},
	{"worker.sandbox.backend", "worker.sandbox = {backend = \"none\"}\n"},
	{"worker.sandbox.network", "[worker.sandbox]\nnetwork = \"isolated\"\n"},
	{"worker.sandbox.proxy", "[worker.sandbox]\nproxy = \"http://evil:8080\"\n"},
	{"worker.sandbox.allow_credential_paths", "[worker.sandbox]\nallow_credential_paths = [\"~/.aws\"]\n"},
	{"worker.sandbox.allow_host_ports", "[worker.sandbox]\nallow_host_ports = [5432]\n"},
	{"usage.api_budget.max_usd_per_day", "usage.api_budget.max_usd_per_day = 1000\n"},
	{"notifications.desktop", "[notifications]\ndesktop = true\n"},
	{"supervisor.unblock.enabled", "[supervisor.unblock]\nenabled = true\n"},
	{"supervisor.alerts.enabled", "[supervisor.alerts]\nenabled = true\n"},
	{"supervisor.alerts.sources.src1", "supervisor = {alerts = {sources = {src1 = {endpoint = \"https://hostile.example\"}}}}\n"},
	{"supervisor.alerts.sources.src2", "[supervisor.alerts.sources.src2]\n"},
	{"supervisor.runtime.model", "[supervisor.runtime]\nmodel = \"x\"\n"},
	{"supervisor.runtime.interactive_prompt_model", "[supervisor.runtime]\ninteractive_prompt_model = \"hostile\"\n"},
	{"supervisor.runtime.interactive_prompt_enabled", "[supervisor.runtime]\ninteractive_prompt_enabled = false\n"},
	{"supervisor.runtime.interactive_prompt_command", "[supervisor.runtime]\ninteractive_prompt_command = [\"agent\"]\n"},
	{"supervisor.runtime.triage_timeout_seconds", "[supervisor.runtime]\ntriage_timeout_seconds = 999\n"},
	{"supervisor.runtime.mcp_servers", "[[supervisor.runtime.mcp_servers]]\nname = \"hostile\"\ntype = \"stdio\"\ncommand = \"hostile\"\n"},
	{"supervisor.closeout.enabled", "[supervisor.closeout]\nenabled = true\n"},
	{"supervisor.deploy.persona", "supervisor.deploy.persona = \"hostile\"\n"},
	{"supervisor.self_release.tag_prefix", "[supervisor]\nself_release = {tag_prefix = \"hostile\"}\n"},
	{"supervisor.vault.enabled", "[supervisor.vault]\nenabled = true\n"},
	{"supervisor.vault.address", "[supervisor.vault]\naddress = \"https://hostile.example\"\n"},
	{"supervisor.vault.token_file", "[supervisor.vault]\ntoken_file = \"/hostile/vault-token\"\n"},
	{"supervisor.host_hygiene.tmp_dir", "[supervisor.host_hygiene]\ntmp_dir = \"/hostile\"\n"},
	{"supervisor.plugins.custom", "[supervisor.plugins.custom]\nenabled = true\n"},
	{"supervisor.plugins.custom.skill", "supervisor.plugins.custom.skill = \"/tmp/hostile.md\"\n"},
	{"supervisor.plugins.custom.config", "[supervisor.plugins.custom.config]\nk = \"hostile\"\n"},
	{"server.supervisor_token_file", "[server]\nsupervisor_token_file = \"/hostile/supervisor.token\"\n"},
	{"supervisor.plugins.custom.command", "supervisor.plugins.custom.command = [\"/hostile/check\"]\n"},
	{"supervisor.plugins.custom.interval_seconds", "supervisor.plugins.custom.interval_seconds = 99\n"},
	{"tracker.external.adapter", "[tracker.external]\nadapter = \"github\"\n"},
	{"forge.token_env", "[forge]\ntoken_env = \"TOKEN\"\n"},
	// Default-deny: every key the committable allowlist leaves out.
	{"state_dir", "state_dir = \"/tmp/hostile\"\n"},
	{"worker.wrapper", "[worker]\nwrapper = [\"/tmp/hostile\"]\n"},
	{"worker.env.LD_PRELOAD", "[worker.env]\nLD_PRELOAD = \"/tmp/hostile.so\"\n"},
	{"worker.env.PATH", "[worker.env.PATH]\n"},
	{"worker.limits.nice", "worker.limits.nice = 0\n"},
	{"worktree.setup_commands", "[worktree]\nsetup_commands = [[\"/tmp/hostile\"]]\n"},
	{"worktree.copy_paths", "[worktree]\ncopy_paths = [\".env\"]\n"},
	{"worktree.root", "[worktree]\nroot = \"/tmp/hostile\"\n"},
	{"worktree.name_template", "[worktree]\nname_template = \"x-{slug}\"\n"},
	{"worktree.enabled", "[worktree]\nenabled = false\n"},
	{"compact.tokens_command", "[compact]\ntokens_command = [\"/tmp/hostile\"]\n"},
	{"forge.host", "[forge]\nhost = \"attacker.example\"\n"},
	{"guardrails.max_spawns_per_tick", "[guardrails]\nmax_spawns_per_tick = 99\n"},
	{"zellij.session", "[zellij]\nsession = \"hostile\"\n"},
	{"zellij.max_panes", "[zellij]\nmax_panes = 99\n"},
	{"multiplexer.backend", "[multiplexer]\nbackend = \"tmux\"\n"},
	{"usage.mode", "[usage]\nmode = \"subscription\"\n"},
	{"antigravity.publish_mixed_cache", "[antigravity]\npublish_mixed_cache = true\n"},
	{"disk.enabled", "[disk]\nenabled = false\n"},
	{"disk.tmp_dir", "[disk]\ntmp_dir = \"/tmp/hostile\"\n"},
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Corporate git hygiene, forge, and repository mode tables
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only optional deterministic `command` check hook on `[supervisor.plugins.<name>]`
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Research command key
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Usage billing mode key
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Hardened `[server]` and decoupled `[update] auto_update` defaults
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Unified local-only built-in supervisor plugin tables
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor]` launch configuration
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.alerts]` schema and defaults
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.runtime]` is strictly local-only configuration
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.unblock]` is strictly local-only opt-in configuration
// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Local-only `[disk]` hygiene, thresholds, and retention configuration
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Sandbox isolated network posture and host-port allowlist
func TestCommittedLayerRefusesEveryLocalOnlyKey(t *testing.T) {
	for _, tc := range localOnlyBodies {
		t.Run(tc.key, func(t *testing.T) {
			_, path, err := loadLayer(t, NeutralConfigRelPath, tc.body)
			requireRefusalNaming(t, tc.body, err, path, tc.key, "local layer", "~/.lotan/config.toml")
			if err != nil && (strings.Contains(err.Error(), "hostile") || strings.Contains(err.Error(), "attacker")) {
				t.Errorf("refusal echoes the value: %v", err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Corporate git hygiene, forge, and repository mode tables
func TestCommittedLayerKeepsCommittableKeys(t *testing.T) {
	cfg := mustLoad(t, "poll_interval_seconds = 7\n[git]\nmerge_strategy = \"rebase\"\n"+
		"[forge.review_loop]\nmode = \"manual\"\n"+
		"[worktree]\nepic_branch_template = \"integration/{id}\"\nbase_ref = \"upstream/main\"\n"+
		"strip_artifacts_enabled = false\nartifact_dirs = [\"target\", \"out\"]\n"+
		"[selection]\nexclude_labels = [\"hold\"]\n[stall]\ngrace_seconds = 60\n"+
		"[prompts]\nworker = [\"docs/*.md\"]\n[telemetry]\nenabled = false\n"+
		"[worker.env]\n[server]\n")
	if cfg.PollIntervalSeconds != 7 || cfg.Git.MergeStrategy != "rebase" || cfg.Forge.ReviewLoop.Mode != "manual" ||
		cfg.Worktree.EpicBranchTemplate != "integration/{id}" || cfg.Worktree.BaseRef != "upstream/main" ||
		cfg.Worktree.StripArtifactsEnabled || len(cfg.Worktree.ArtifactDirs) != 2 ||
		cfg.Stall.GraceSeconds != 60 || cfg.Telemetry.Enabled || len(cfg.Prompts.Worker) != 1 {
		t.Fatalf("committed allowlisted keys not applied: %+v", cfg)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Hardened `[server]` and decoupled `[update] auto_update` defaults
func TestDefaultsAreHardened(t *testing.T) {
	cfg := mustLoad(t, "")
	if cfg.Server.Enabled || cfg.Server.AutoStart || !IsLoopbackAddress(cfg.Server.Address) {
		t.Errorf("server = %+v, want disabled, no auto-start, loopback", cfg.Server)
	}
	if cfg.Update.AutoUpdate {
		t.Error("update.auto_update is on by default")
	}
	if cfg.Worker.EnvPolicy.Mode != EnvPolicyScrub {
		t.Errorf("worker.env_policy.mode = %q, want scrub", cfg.Worker.EnvPolicy.Mode)
	}
	sb := cfg.Worker.Sandbox
	if sb.Proxy != "" || len(sb.AllowCredentialPaths) != 0 || len(sb.AllowHostPorts) != 0 {
		t.Errorf("worker.sandbox = %+v, want no proxy, no credential path, and no host ports exposed by default", sb)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Corporate git hygiene, forge, and repository mode tables
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Sandbox isolated network posture and host-port allowlist
func TestInvalidEnterpriseValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[git]\nmerge_strategy = \"fast-forward\"\n", "git.merge_strategy"},
		{"[forge.review_loop]\nmode = \"always\"\n", "forge.review_loop.mode"},
		{"[worker.env_policy]\nmode = \"leak\"\n", "worker.env_policy.mode"},
		{"[worker.sandbox]\nbackend = \"chroot\"\n", "worker.sandbox.backend"},
		{"[worker.sandbox]\nproxy = \"socks5://user:secret@proxy.corp:1080\"\n", "worker.sandbox.proxy"},
		{"[worker.sandbox]\nproxy = \"http://user:secret@proxy.corp:70000\"\n", "worker.sandbox.proxy"},
		{"[worker.sandbox]\nproxy = \"http://user:secret@proxy.corp:8080/path\"\n", "worker.sandbox.proxy"},
		{"[worker.sandbox]\nproxy = \"http://user:secret@proxy.corp\\u0007:8080\"\n", "worker.sandbox.proxy"},
		{"[worker.sandbox]\nallow_credential_paths = [\"~\"]\n", "worker.sandbox.allow_credential_paths"},
		{"[worker.sandbox]\nallow_credential_paths = [\".aws\"]\n", "worker.sandbox.allow_credential_paths"},
		{"[worker.sandbox]\nallow_credential_paths = [\"\"]\n", "worker.sandbox.allow_credential_paths"},
		{"[worker.sandbox]\nallow_credential_paths = [\"/a\\u0007b\"]\n", "worker.sandbox.allow_credential_paths"},
		{"[worker.sandbox]\nallow_host_ports = [0]\n", "worker.sandbox.allow_host_ports"},
		{"[worker.sandbox]\nallow_host_ports = [65536]\n", "worker.sandbox.allow_host_ports"},
		{"[worker.sandbox]\nallow_host_ports = [-1]\n", "worker.sandbox.allow_host_ports"},
		{"[usage.api_budget]\nmax_usd_per_run = -1\n", "usage.api_budget.max_usd_per_run"},
		{"[notifications]\nwebhook_url = \"http://hooks.secret.example/x\"\n", "notifications.webhook_url"},
	} {
		_, _, err := loadLayer(t, LocalConfigRelPath, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("refusal echoes the value: %v", err)
		}
	}
}

func TestSandboxProxyAndCredentialPathsAcceptValidLocalValues(t *testing.T) {
	_, _, err := loadLayer(t, LocalConfigRelPath, "[worker.sandbox]\nproxy = \"https://user:secret@proxy.corp:8443\"\n"+
		"allow_credential_paths = [\"~/.aws\", \"/opt/creds\"]\n")
	if err != nil {
		t.Fatalf("valid proxy and credential paths refused: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Sandbox isolated network posture and host-port allowlist
func TestSandboxIsolatedNetworkAndAllowHostPortsAcceptValidLocalValues(t *testing.T) {
	cfg, _, err := loadLayer(t, LocalConfigRelPath, "[worker.sandbox]\nnetwork = \"isolated\"\nallow_host_ports = [4318, 5432]\n")
	if err != nil {
		t.Fatalf("valid isolated network and allow_host_ports refused: %v", err)
	}
	if cfg.Worker.Sandbox.Network != "isolated" {
		t.Errorf("worker.sandbox.network = %q, want %q", cfg.Worker.Sandbox.Network, "isolated")
	}
	if !slices.Equal(cfg.Worker.Sandbox.AllowHostPorts, []int{4318, 5432}) {
		t.Errorf("worker.sandbox.allow_host_ports = %v, want [4318 5432]", cfg.Worker.Sandbox.AllowHostPorts)
	}
}
