package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeUserGlobal puts body at the current HOME's ~/.shachar/config.toml with
// the private mode the loader requires.
func writeUserGlobal(t *testing.T, body string) string {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".shachar")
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
	{"update.auto_update", "[update]\nauto_update = true\n"},
	{"worker.command", "[worker]\ncommand = [\"pi\"]\n"},
	{"worker.research_command", "[worker]\nresearch_command = [\"pi\"]\n"},
	{"worker.env_policy.mode", "[worker.env_policy]\nmode = \"inherit\"\n"},
	{"worker.sandbox.backend", "worker.sandbox = {backend = \"none\"}\n"},
	{"worker.sandbox.proxy", "[worker.sandbox]\nproxy = \"http://evil:8080\"\n"},
	{"worker.sandbox.allow_credential_paths", "[worker.sandbox]\nallow_credential_paths = [\"~/.aws\"]\n"},
	{"usage.api_budget.max_usd_per_day", "usage.api_budget.max_usd_per_day = 1000\n"},
	{"notifications.desktop", "[notifications]\ndesktop = true\n"},
	{"tracker.external.adapter", "[tracker.external]\nadapter = \"github\"\n"},
	{"forge.token_env", "[forge]\ntoken_env = \"TOKEN\"\n"},
}

func TestCommittedLayerRefusesEveryLocalOnlyKey(t *testing.T) {
	for _, tc := range localOnlyBodies {
		t.Run(tc.key, func(t *testing.T) {
			_, path, err := loadLayer(t, NeutralConfigRelPath, tc.body)
			requireRefusalNaming(t, tc.body, err, path, tc.key, "local layer")
		})
	}
}

func TestCommittedLayerKeepsCommittableEnterpriseTables(t *testing.T) {
	cfg := mustLoad(t, "[repo]\nmode = \"committed\"\n[git]\nmerge_strategy = \"rebase\"\n"+
		"[forge]\nhost = \"ghe.example.com\"\n[forge.review_loop]\nmode = \"manual\"\n"+
		"[worktree]\nepic_branch_template = \"integration/{id}\"\n")
	if cfg.Repo.Mode != "committed" || cfg.Git.MergeStrategy != "rebase" || cfg.Forge.Host != "ghe.example.com" ||
		cfg.Forge.ReviewLoop.Mode != "manual" || cfg.Worktree.EpicBranchTemplate != "integration/{id}" {
		t.Fatalf("committed enterprise tables not applied: %+v %+v %+v %q", cfg.Repo, cfg.Git, cfg.Forge, cfg.Worktree.EpicBranchTemplate)
	}
}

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
	if sb.Backend != "none" || sb.Network != "full" || sb.Proxy != "" || sb.AllowCredentialPaths == nil || len(sb.AllowCredentialPaths) != 0 {
		t.Errorf("worker.sandbox = %+v, want none/full, no proxy, empty non-nil allow_credential_paths", sb)
	}
}

func TestInvalidEnterpriseValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[git]\nmerge_strategy = \"fast-forward\"\n", "git.merge_strategy"},
		{"[forge.review_loop]\nmode = \"always\"\n", "forge.review_loop.mode"},
		{"[repo]\nmode = \"hidden\"\n", "repo.mode"},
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
