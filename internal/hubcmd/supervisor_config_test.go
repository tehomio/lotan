package hubcmd

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/releasetrain"
)

// TestParseSupervisorConfigRefusesInvalidDocuments covers the rules hubcmd
// owns, plus one representative delegation per validator it calls
// (hubvault.New, hubforge.New, DeployAdapterConfig.Validate); their own
// permutations are tested in their packages.
func TestParseSupervisorConfigRefusesInvalidDocuments(t *testing.T) {
	const validWebhook = "[flows.alerts]\nenabled = true\n" +
		"[alerts.webhooks.grafana]\nsecret_env = \"WH_SECRET\"\ntarget_repo = \"org/app\"\n"

	for name, doc := range map[string]string{
		"unknown key":                        "[release_train]\nwatch = true\nbogus = 1\n",
		"unknown flow":                       "[flows.self_release]\nenabled = true\n",
		"vault flow without vault":           "[flows.vault]\nenabled = true\n",
		"alerts flow without sources":        "[flows.alerts]\nenabled = true\n",
		"alerts webhooks without flow":       "[alerts.webhooks.grafana]\nsecret_env = \"WH_SECRET\"\ntarget_repo = \"org/app\"\n",
		"alerts command transport":           "[flows.alerts]\nenabled = true\n[alerts.sources.cmd]\nprovider = \"custom\"\ntransport = \"command\"\ntarget_repo = \"org/app\"\n",
		"alerts http without target":         "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\n",
		"alerts webhook without target":      "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\nsecret_env = \"WH_SECRET\"\n",
		"alerts poll_interval xor seconds":   validWebhook + "[alerts]\npoll_interval = \"5m\"\npoll_interval_seconds = 300\n",
		"alerts cooldown sub-minute":         validWebhook + "[alerts]\nnoise_rewake_cooldown = \"90s\"\n",
		"alerts cooldown too high":           validWebhook + "[alerts]\nnoise_rewake_cooldown = \"169h\"\n",
		"alerts source cred env and file":    "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\ntarget_repo = \"org/app\"\ncredential_env = \"A\"\ncredential_file = \"/tmp/a\"\n",
		"alerts oidc client_id xor":          "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\ntarget_repo = \"org/app\"\n[alerts.sources.s.oidc]\ntoken_url = \"https://idp.example.com/token\"\nclient_id_env = \"ID\"\nclient_id_file = \"/tmp/id\"\nclient_secret_env = \"SEC\"\n",
		"alerts webhook secret xor both":     "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\nsecret_env = \"A\"\nsecret_file = \"/tmp/a\"\ntarget_repo = \"org/app\"\n",
		"alerts webhook secret xor neither":  "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\ntarget_repo = \"org/app\"\n",
		"adapter vault policy without vault": "[deploy.adapters.k8s]\ncommand = [\"/usr/bin/deploy\"]\nvault_policy = \"p\"\n",
		"deploy unknown default_adapter":     "[deploy]\ndefault_adapter = \"missing\"\n",
		"repo unknown deploy adapter":        "[repos.\"org/app\".deploy]\nadapter = \"missing\"\n",
		"repo duplicate after lowercasing":   "[repos.\"Org/App\".closeout]\nenabled = true\n[repos.\"org/app\".closeout]\nenabled = false\n",
		"repo bad closeout terminal_gate":    "[repos.\"org/app\".closeout]\nterminal_gate = \"ship-it\"\n",
		"plain http vault":                   "[vault]\ntoken_file = \"/tmp/t\"\naddress = \"http://vault.example.com:8200\"\n",
		"forge empty":                        "[forge]\n",
		"forge token file and env":           "[forge]\ntoken_file = \"/t\"\ntoken_env = \"GH_TOKEN\"\n",
		"forge bad timeout":                  "[forge]\ntoken_env = \"GH_TOKEN\"\ntimeout = \"-1s\"\n",
		"relative adapter argv0":             "[deploy.adapters.k8s]\ncommand = [\"deploy\", \"--env\", \"prod\"]\n",
		"release_train non-positive sync":    "[release_train]\nsync_interval = \"0s\"\n",
		"dependencies empty author":          "[dependencies]\nauthors = [\"\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSupervisorConfig(doc); err == nil {
				t.Fatal("ParseSupervisorConfig accepted an invalid document")
			}
		})
	}
}

func TestParseSupervisorConfigBackwardsCompatibleVaultOnlyDefaults(t *testing.T) {
	cfg, err := ParseSupervisorConfig("[vault]\naddress = \"https://vault.example.com\"\ntoken_file = \"/tmp/t\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.VaultFlow {
		t.Fatal("VaultFlow = false, want true by default when [vault] is present")
	}
	if cfg.AlertsFlow || cfg.UnblockFlow || cfg.CloseoutFlow || cfg.RenovateFlow || cfg.DeployFlow {
		t.Fatalf("non-vault flows must default false: alerts=%v unblock=%v closeout=%v renovate=%v deploy=%v",
			cfg.AlertsFlow, cfg.UnblockFlow, cfg.CloseoutFlow, cfg.RenovateFlow, cfg.DeployFlow)
	}
	if err := cfg.ValidateWithRuntime(false); err != nil {
		t.Fatalf("ValidateWithRuntime(false) failed for vault-only config: %v", err)
	}
}

func TestParseSupervisorConfigExpandsTildeWithoutDiskIOAndParsesAllFlows(t *testing.T) {
	home := filepath.Join(t.TempDir(), "nonexistent-home")
	t.Setenv("HOME", home)
	doc := `
[guardrails]
never_unattended = ["destructive", "secrets", "billing"]

[vault]
address = "https://vault.example.com"
token_file = "~/secrets/vault-token"

[forge]
token_file = "~/secrets/forge-token"

[flows.vault]
enabled = true
[flows.alerts]
enabled = true
[flows.unblock]
enabled = true
[flows.closeout]
enabled = true
[flows.renovate]
enabled = true
[flows.deploy]
enabled = true

[alerts]
poll_interval = "5m"
lookback_hours = 12
drain_mode = "ask"
max_drain_priority = 2
noise_rewake_occurrences = 3
noise_rewake_cooldown = "2h"

[alerts.sources.feed1]
provider = "custom"
transport = "http"
endpoint = "https://alerts.example.com/feed"
credential_file = "~/secrets/feed-token"
target_repo = "org/app"

[alerts.sources.feed2]
provider = "custom"
transport = "http"
endpoint = "https://alerts.example.com/oidc-feed"
target_repo = "org/app"
[alerts.sources.feed2.oidc]
issuer = "https://idp.example.com"
client_id_file = "~/secrets/oidc-id"
client_secret_file = "~/secrets/oidc-secret"
scopes = ["alerts:read"]

[alerts.webhooks.grafana]
secret_file = "~/secrets/grafana-secret"
target_repo = "org/app"

[unblock]
poll_interval_seconds = 120
max_branch_resets = 2

[closeout]
max_rebase_rounds = 4

[renovate]
poll_interval_minutes = 10
merge_method = "rebase"

[deploy]
require_approval = true
default_adapter = "k8s"
[deploy.adapters.k8s]
command = ["/usr/bin/true"]

[repos."Org/App".guardrails]
never_unattended = ["pci"]
[repos."Org/App".closeout]
enabled = true
terminal_gate = "ready-pr"
[repos."Org/App".renovate]
auto_merge_majors = true
[repos."Org/App".deploy]
require_approval = false
adapter = "k8s"
`
	cfg, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.VaultFlow || !cfg.AlertsFlow || !cfg.UnblockFlow || !cfg.CloseoutFlow || !cfg.RenovateFlow || !cfg.DeployFlow {
		t.Fatal("expected all 6 flows enabled")
	}
	if cfg.Supervisor.Alerts.PollIntervalSeconds != 300 {
		t.Errorf("PollIntervalSeconds = %d, want 300", cfg.Supervisor.Alerts.PollIntervalSeconds)
	}
	if cfg.Supervisor.Alerts.NoiseRewakeCooldownMinutes != 120 {
		t.Errorf("NoiseRewakeCooldownMinutes = %d, want 120", cfg.Supervisor.Alerts.NoiseRewakeCooldownMinutes)
	}
	if got := cfg.Supervisor.Alerts.Sources["feed1"].CredentialFile; got != filepath.Join(home, "secrets/feed-token") {
		t.Errorf("feed1.CredentialFile = %q", got)
	}
	oidc := cfg.Supervisor.Alerts.Sources["feed2"].OIDC
	if oidc == nil || oidc.ClientIDFile != filepath.Join(home, "secrets/oidc-id") || oidc.ClientSecretFile != filepath.Join(home, "secrets/oidc-secret") {
		t.Errorf("feed2.OIDC file expansion = %+v", oidc)
	}
	if got := cfg.Webhooks["grafana"].SecretFile; got != filepath.Join(home, "secrets/grafana-secret") {
		t.Errorf("webhook SecretFile = %q", got)
	}
	if got := cfg.Webhooks["grafana"].Channel; got != "grafana" {
		t.Errorf("webhook Channel = %q, want grafana", got)
	}
	ov, ok := cfg.Repos["org/app"]
	if !ok {
		t.Fatalf("Repos missing lowercased org/app: %+v", cfg.Repos)
	}
	if ov.Closeout.TerminalGate != "ready-pr" || ov.Deploy.Adapter != "k8s" {
		t.Errorf("unexpected repo override: %+v", ov)
	}
	if err := cfg.ValidateWithRuntime(true); err != nil {
		t.Fatalf("ValidateWithRuntime(true) = %v", err)
	}
	if err := cfg.ValidateWithRuntime(false); err == nil || !strings.Contains(err.Error(), "forge") {
		t.Fatalf("ValidateWithRuntime(false) = %v, want forge error", err)
	}
}

func TestParseSupervisorConfigLowercasesWorkerPolicyRepoKeys(t *testing.T) {
	cfg, err := ParseSupervisorConfig("[vault]\naddress = \"https://vault.example.com\"\ntoken_file = \"/tmp/t\"\n" +
		"[vault.worker_policies]\n\"Repo-A\" = \"p-repo\"\n\"Repo-B/Build\" = \"p-wf\"\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repo, wf, want string }{
		{"repo-a", "any", "p-repo"}, {"repo-b", "Build", "p-wf"}, {"repo-b", "other", ""},
	} {
		if got := cfg.WorkerPolicy(c.repo, c.wf); got != c.want {
			t.Errorf("WorkerPolicy(%q, %q) = %q, want %q", c.repo, c.wf, got, c.want)
		}
	}
}

func TestHighestReleaseTagPicksTheNewestPlainSemverTag(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	ls := func(tags ...string) string {
		var out string
		for _, tg := range tags {
			out += sha + "\trefs/tags/" + tg + "\n"
		}
		return out
	}
	for name, c := range map[string]struct{ in, want string }{
		"none":                    {"", ""},
		"numeric not lexical":     {ls("v1.9.0", "v1.10.0", "v1.2.0"), "v1.10.0"},
		"only prereleases":        {ls("v1.2.0-rc.1"), ""},
		"non-semver ignored":      {ls("latest", "release-2024", "v2", "v1.0.0"), "v1.0.0"},
		"prefixed tags compete":   {ls("v1.0.0", "shachar/v1.1.0"), "shachar/v1.1.0"},
		"equal version, shortest": {ls("shachar/v1.0.0", "v1.0.0"), "v1.0.0"},
		"malformed lines skipped": {"garbage\n\n" + ls("v0.3.1"), "v0.3.1"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := highestReleaseTag(c.in); got != c.want {
				t.Fatalf("highestReleaseTag = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseSupervisorConfigBuildsTheServerForgeInEachCredentialMode(t *testing.T) {
	for name, c := range map[string]struct{ doc, host string }{
		"github app": {doc: "[forge]\napp_id = 123456\ninstallation_id = 78901234\nprivate_key_file = \"/etc/lotan/forge/private-key.pem\"\n" +
			"repositories = [\"lotan\", \"tehomio/tevel\"]\nhost = \"github.com\"\ntimeout = \"15s\"\n", host: "github.com"},
		"token file": {doc: "[forge]\ntoken_file = \"/etc/lotan/forge/token\"\nhost = \"ghe.example.com\"\n", host: "ghe.example.com"},
		"token env":  {doc: "[forge]\ntoken_env = \"GH_TOKEN\"\napi_url = \"http://127.0.0.1:9/api/v3\"\n", host: "github.com"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseSupervisorConfig(c.doc)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Forge == nil {
				t.Fatal("the config has no forge client")
			}
			if got := cfg.Forge.Host(); got != c.host {
				t.Fatalf("client host = %q, want %q", got, c.host)
			}
		})
	}
	t.Run("no table, no forge", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[release_train]\nwatch = false\n")
		if err != nil || cfg.Forge != nil {
			t.Fatalf("Forge = %v, %v; want none", cfg.Forge, err)
		}
	})
}

func TestParseSupervisorConfigReleaseTrainSyncAndDependencies(t *testing.T) {
	defAuthors := releasetrain.DefaultDepMatcher().Authors

	t.Run("defaults match DefaultSupervisorConfig", func(t *testing.T) {
		def := DefaultSupervisorConfig()
		cfg, err := ParseSupervisorConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !def.SyncHeldPRs || !cfg.SyncHeldPRs {
			t.Fatalf("SyncHeldPRs = default %v, parsed %v; want both true", def.SyncHeldPRs, cfg.SyncHeldPRs)
		}
		if def.SyncInterval != DefaultBranchSyncInterval || cfg.SyncInterval != DefaultBranchSyncInterval {
			t.Fatalf("SyncInterval = default %v, parsed %v; want %v", def.SyncInterval, cfg.SyncInterval, DefaultBranchSyncInterval)
		}
		if !slices.Equal(def.Dependencies.Authors, defAuthors) || !slices.Equal(cfg.Dependencies.Authors, defAuthors) {
			t.Fatalf("Dependencies.Authors = default %v, parsed %v; want %v", def.Dependencies.Authors, cfg.Dependencies.Authors, defAuthors)
		}
		if len(def.Dependencies.Labels) != 0 || len(cfg.Dependencies.Labels) != 0 {
			t.Fatalf("Dependencies.Labels = default %v, parsed %v; want empty", def.Dependencies.Labels, cfg.Dependencies.Labels)
		}
	})

	t.Run("explicit sync settings", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[release_train]\nsync_held_prs = false\nsync_interval = \"2m\"\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.SyncHeldPRs {
			t.Fatal("SyncHeldPRs = true, want false")
		}
		if cfg.SyncInterval != 2*time.Minute {
			t.Fatalf("SyncInterval = %v, want 2m", cfg.SyncInterval)
		}
	})

	t.Run("labels only keeps default authors", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[dependencies]\nlabels = [\"dependencies\"]\n")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(cfg.Dependencies.Authors, defAuthors) {
			t.Fatalf("Authors = %v, want defaults %v", cfg.Dependencies.Authors, defAuthors)
		}
		if !slices.Equal(cfg.Dependencies.Labels, []string{"dependencies"}) {
			t.Fatalf("Labels = %v, want [dependencies]", cfg.Dependencies.Labels)
		}
	})

	t.Run("empty authors disables default author matching", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[dependencies]\nauthors = []\nlabels = [\"deps\"]\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Dependencies.Authors) != 0 {
			t.Fatalf("Authors = %v, want empty", cfg.Dependencies.Authors)
		}
		if cfg.Dependencies.Matches("renovate[bot]", nil) {
			t.Fatal("Matches(renovate[bot]) = true with authors = []")
		}
		if !cfg.Dependencies.Matches("someone", []string{"Deps"}) {
			t.Fatal("Matches(label Deps) = false, want true")
		}
	})
}

func TestParseSupervisorConfigSecurity(t *testing.T) {
	dir := t.TempDir()
	secretTarget := filepath.Join(dir, "gitleaks.token")
	secretLink := filepath.Join(dir, "gitleaks.link")
	if err := os.WriteFile(secretTarget, []byte("whsec-test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretTarget, secretLink); err != nil {
		t.Fatal(err)
	}

	t.Run("webhook-only security flow allowed without forge", func(t *testing.T) {
		doc := `
[flows.security]
enabled = true

[security]
poll_github = false
min_severity = "high"
max_open_beads = 4
merge_method = "rebase"

[security.ingest.webhooks.gitleaks]
format = "gitleaks"
secret_file = "` + secretLink + `"
repos = ["tehomio/lotan"]

[security.rotation.adapters.eso-sync]
command = ["/usr/local/bin/eso-sync", "--all"]
verify_command = ["/usr/local/bin/eso-verify"]
timeout = "2m"

[security.rotation.rules.api-token]
backend = "adapter"
adapter = "eso-sync"
auto_rotate = false
rotation_cooldown = "30m"
rotate_interval = "720h"
secret_types = ["github-pat"]
paths = ["config/*.env"]

[security.audit]
enabled = true
interval_days = 14

[repos."tehomio/lotan".security]
enabled = true
min_severity = "critical"
audit_enabled = true
`
		cfg, err := ParseSupervisorConfig(doc)
		if err != nil {
			t.Fatalf("ParseSupervisorConfig: %v", err)
		}
		if !cfg.SecurityFlow || !cfg.Supervisor.Security.Enabled {
			t.Fatal("expected SecurityFlow and Supervisor.Security.Enabled to be true")
		}
		if cfg.Supervisor.Security.PollGitHub {
			t.Fatal("expected PollGitHub = false")
		}
		if err := cfg.ValidateWithRuntime(false); err != nil {
			t.Fatalf("ValidateWithRuntime(false) for webhook-only security flow = %v, want nil", err)
		}
		if len(cfg.SecurityWebhooks) != 1 || cfg.SecurityWebhooks["gitleaks"].Format != "gitleaks" {
			t.Fatalf("SecurityWebhooks = %+v", cfg.SecurityWebhooks)
		}
		if len(cfg.RotationAdapters) != 1 || len(cfg.RotationRules) != 1 {
			t.Fatalf("RotationAdapters=%d RotationRules=%d", len(cfg.RotationAdapters), len(cfg.RotationRules))
		}
		if !cfg.Supervisor.Security.AuditEnabled || cfg.Supervisor.Security.AuditIntervalDays != 14 {
			t.Fatalf("audit config = %+v", cfg.Supervisor.Security)
		}
		ov, ok := cfg.Repos["tehomio/lotan"]
		if !ok || ov.Security == nil || ov.Security.MinSeverity != "critical" {
			t.Fatalf("repo security override = %+v", ov)
		}
	})

	t.Run("poll_github enabled without forge fails ValidateWithRuntime", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[flows.security]\nenabled = true\n")
		if err != nil {
			t.Fatal(err)
		}
		if err := cfg.ValidateWithRuntime(false); err == nil {
			t.Fatal("expected ValidateWithRuntime(false) to fail when poll_github is true")
		}
		if err := cfg.ValidateWithRuntime(true); err != nil {
			t.Fatalf("ValidateWithRuntime(true) = %v, want nil", err)
		}
	})

	t.Run("fail closed on shell-wrapped adapter, missing secret file, vault backend without vault", func(t *testing.T) {
		cases := []struct {
			name    string
			doc     string
			wantErr string
		}{
			{
				name: "shell-wrapped rotation adapter",
				doc: `
[security.rotation.adapters.bad]
command = ["/bin/sh", "-c", "echo hi"]
`,
				wantErr: "is a shell",
			},
			{
				name: "missing webhook secret file",
				doc: `
[security.ingest.webhooks.gitleaks]
secret_file = "` + filepath.Join(dir, "does-not-exist") + `"
`,
				wantErr: "does-not-exist",
			},
			{
				name: "reserved poll source webhook name dependabot",
				doc: `
[security.ingest.webhooks.dependabot]
secret_file = "` + secretLink + `"
`,
				wantErr: "reserved",
			},
			{
				name: "reserved poll source webhook name github-secret-scanning",
				doc: `
[security.ingest.webhooks.github-secret-scanning]
secret_file = "` + secretLink + `"
`,
				wantErr: "reserved",
			},
			{
				name: "vault_kv_v2 rule without vault table",
				doc: `
[security.rotation.rules.db]
backend = "vault_kv_v2"
mount = "secret"
path = "app/db"
key = "password"
`,
				wantErr: "needs a [vault] table",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ParseSupervisorConfig(tc.doc)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseSupervisorConfig(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
				}
			})
		}
	})
}
