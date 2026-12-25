package hubcmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/releasecontrol"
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
		"unknown key":                         "[release_train]\nwatch = true\nbogus = 1\n",
		"unknown flow":                        "[flows.self_release]\nenabled = true\n",
		"vault flow without vault":            "[flows.vault]\nenabled = true\n",
		"alerts flow without sources":         "[flows.alerts]\nenabled = true\n",
		"alerts webhooks without flow":        "[alerts.webhooks.grafana]\nsecret_env = \"WH_SECRET\"\ntarget_repo = \"org/app\"\n",
		"alerts command transport":            "[flows.alerts]\nenabled = true\n[alerts.sources.cmd]\nprovider = \"custom\"\ntransport = \"command\"\ntarget_repo = \"org/app\"\n",
		"alerts http without target":          "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\n",
		"alerts webhook without target":       "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\nsecret_env = \"WH_SECRET\"\n",
		"alerts poll_interval xor seconds":    validWebhook + "[alerts]\npoll_interval = \"5m\"\npoll_interval_seconds = 300\n",
		"alerts cooldown sub-minute":          validWebhook + "[alerts]\nnoise_rewake_cooldown = \"90s\"\n",
		"alerts cooldown too high":            validWebhook + "[alerts]\nnoise_rewake_cooldown = \"169h\"\n",
		"alerts source cred env and file":     "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\ntarget_repo = \"org/app\"\ncredential_env = \"A\"\ncredential_file = \"/tmp/a\"\n",
		"alerts oidc client_id xor":           "[flows.alerts]\nenabled = true\n[alerts.sources.s]\nprovider = \"custom\"\ntransport = \"http\"\nendpoint = \"https://alerts.example.com/feed\"\ntarget_repo = \"org/app\"\n[alerts.sources.s.oidc]\ntoken_url = \"https://idp.example.com/token\"\nclient_id_env = \"ID\"\nclient_id_file = \"/tmp/id\"\nclient_secret_env = \"SEC\"\n",
		"alerts webhook secret xor both":      "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\nsecret_env = \"A\"\nsecret_file = \"/tmp/a\"\ntarget_repo = \"org/app\"\n",
		"alerts webhook secret xor neither":   "[flows.alerts]\nenabled = true\n[alerts.webhooks.grafana]\ntarget_repo = \"org/app\"\n",
		"adapter vault policy without vault":  "[deploy.adapters.k8s]\ncommand = [\"/usr/bin/deploy\"]\nvault_policy = \"p\"\n",
		"deploy unknown default_adapter":      "[deploy]\ndefault_adapter = \"missing\"\n",
		"repo unknown deploy adapter":         "[repos.\"org/app\".deploy]\nadapter = \"missing\"\n",
		"repo duplicate after lowercasing":    "[repos.\"Org/App\".closeout]\nenabled = true\n[repos.\"org/app\".closeout]\nenabled = false\n",
		"repo bad closeout terminal_gate":     "[repos.\"org/app\".closeout]\nterminal_gate = \"ship-it\"\n",
		"repo bad acceptance mode":            "[repos.\"org/app\".acceptance]\nmode = \"maybe\"\n",
		"repo acceptance rounds over cap":     "[repos.\"org/app\".acceptance]\nmax_remediation_rounds = 6\n",
		"plain http vault":                    "[vault]\ntoken_file = \"/tmp/t\"\naddress = \"http://vault.example.com:8200\"\n",
		"forge empty":                         "[forge]\n",
		"forge token file and env":            "[forge]\ntoken_file = \"/t\"\ntoken_env = \"GH_TOKEN\"\n",
		"forge bad timeout":                   "[forge]\ntoken_env = \"GH_TOKEN\"\ntimeout = \"-1s\"\n",
		"relative adapter argv0":              "[deploy.adapters.k8s]\ncommand = [\"deploy\", \"--env\", \"prod\"]\n",
		"release_train non-positive sync":     "[release_train]\nsync_interval = \"0s\"\n",
		"dependencies empty author":           "[dependencies]\nauthors = [\"\"]\n",
		"release_prs non-positive poll":       "[release_prs]\npoll_interval = \"0s\"\n",
		"release_prs poll above bound":        "[release_prs]\npoll_interval = \"2h\"\n",
		"release_prs cooldown above bound":    "[release_prs]\nsync_cooldown = \"1h\"\n",
		"release unknown mode":                "[repos.\"org/app\".release]\nmode = \"command\"\n",
		"release bad release_pr_merge":        "[repos.\"org/app\".release]\nrelease_pr_merge = \"maybe\"\n",
		"release bad merge_method":            "[repos.\"org/app\".release]\nmerge_method = \"fast-forward\"\n",
		"release timeout zero":                "[repos.\"org/app\".release]\ntimeout_minutes = 0\n",
		"release timeout too high":            "[repos.\"org/app\".release]\ntimeout_minutes = 241\n",
		"release workflow name leading space": "[repos.\"org/app\".release]\nworkflow_name = \" Release Please\"\n",
		"release workflow name trailing tab":  "[repos.\"org/app\".release]\nworkflow_name = \"Release Please\\t\"\n",
		"release component bad merge value":   "[repos.\"org/app\".release.components.release_pr_merge]\nzaphon = \"yes\"\n",
		"release component empty allow name":  "[repos.\"org/app\".release.components]\nallow = [\"\"]\n",
		"release component empty deny name":   "[repos.\"org/app\".release.components]\ndeny = [\" \"]\n",
		"defects webhooks without flow":       "[defects.webhooks.sentry]\nmapper = \"sentry\"\nsecret_env = \"S\"\ntarget_repo = \"org/app\"\n",
		"defects webhook secret xor both":     "[flows.defects]\nenabled = true\n[defects.webhooks.sentry]\nmapper = \"sentry\"\nsecret_env = \"S\"\nsecret_file = \"/tmp/s\"\ntarget_repo = \"org/app\"\n",
		"defects webhook secret xor neither":  "[flows.defects]\nenabled = true\n[defects.webhooks.sentry]\nmapper = \"sentry\"\ntarget_repo = \"org/app\"\n",
		"defects webhook unknown mapper":      "[flows.defects]\nenabled = true\n[defects.webhooks.sentry]\nmapper = \"datadog\"\nsecret_env = \"S\"\ntarget_repo = \"org/app\"\n",
		"defects webhook without target":      "[flows.defects]\nenabled = true\n[defects.webhooks.sentry]\nmapper = \"sentry\"\nsecret_env = \"S\"\n",
		"defects knob out of range":           "[flows.defects]\nenabled = true\n[defects]\nstorm_threshold = 2\n",
		"defects unknown key":                 "[flows.defects]\nenabled = true\n[defects]\ninbound_revert_poll = true\n",
		"adapter zero soak threshold":         "[deploy.adapters.prod]\ncommand = [\"/usr/bin/deploy\"]\nrollback_command = [\"/usr/bin/undo\"]\nsoak_error_threshold = 0\n",
		"devops poll_interval too short":      "[devops]\npoll_interval = \"1m\"\n",
		"devops cooldown not whole hours":     "[devops]\ncooldown = \"90m\"\n",
		"devops api calls out of bounds":      "[devops]\nmax_api_calls_per_tick = 5\n",
		"devops cpd window below 2x samples":  "[devops]\ncpd_min_samples = 20\ncpd_window_size = 30\n",
		"devops ingest secret xor both":       "[devops.ingest.\"org/app\"]\nsecret_env = \"A\"\nsecret_file = \"/tmp/a\"\n",
		"devops ingest secret xor neither":    "[devops.ingest.\"org/app\"]\nenabled = true\n",
		"devops ingest bad repo key":          "[devops.ingest.app]\nsecret_env = \"A\"\n",
		"repo devops unknown key":             "[repos.\"org/app\".devops]\ncommand = \"make ci\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSupervisorConfig(doc); err == nil {
				t.Fatal("ParseSupervisorConfig accepted an invalid document")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Rolling 24h supervisor budgets and audited remediation verbs
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Trusted server `--supervisor-config` `[supervisor.budgets]` caps
func TestParseSupervisorConfigBudgets(t *testing.T) {
	cfg, err := ParseSupervisorConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if want := (SupervisorBudgets{MaxFixBeadsPer24h: 3, MaxClearExhaustedPer24h: 1, MaxKillPanePer24h: 1, MaxLeaseAbortPer24h: 1}); cfg.Budgets != want {
		t.Fatalf("default budgets = %+v, want %+v", cfg.Budgets, want)
	}

	// A key the table omits keeps its default; 0 and the upper bounds are valid.
	cfg, err = ParseSupervisorConfig("[supervisor.budgets]\nmax_fix_beads_per_24h = 50\nmax_kill_pane_per_24h = 0\nmax_lease_abort_per_24h = 20\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := (SupervisorBudgets{MaxFixBeadsPer24h: 50, MaxClearExhaustedPer24h: 1, MaxKillPanePer24h: 0, MaxLeaseAbortPer24h: 20}); cfg.Budgets != want {
		t.Fatalf("budgets = %+v, want %+v", cfg.Budgets, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Trusted server `--supervisor-config` `[supervisor.budgets]` caps
func TestParseSupervisorConfigBudgetsRefusalsNameTheKeyWithoutEchoing(t *testing.T) {
	for _, tc := range []struct{ doc, key, value string }{
		{"[supervisor.budgets]\nmax_fix_beads_per_24h = -7\n", "supervisor.budgets.max_fix_beads_per_24h", "-7"},
		{"[supervisor.budgets]\nmax_fix_beads_per_24h = 51\n", "supervisor.budgets.max_fix_beads_per_24h", "51"},
		{"[supervisor.budgets]\nmax_clear_exhausted_per_24h = 21\n", "supervisor.budgets.max_clear_exhausted_per_24h", "21"},
		{"[supervisor.budgets]\nmax_kill_pane_per_24h = 21\n", "supervisor.budgets.max_kill_pane_per_24h", "21"},
		{"[supervisor.budgets]\nmax_lease_abort_per_24h = 21\n", "supervisor.budgets.max_lease_abort_per_24h", "21"},
		{"[supervisor.budgets]\nmax_lease_abort_per_24h = 4242\n", "supervisor.budgets.max_lease_abort_per_24h", "4242"},
		{"[supervisor.budgets]\nmax_branch_resets_per_24h = 1\n", "max_branch_resets_per_24h", ""},
		{"[supervisor.runtime]\ntriage_timeout_seconds = 1\n", "supervisor.runtime", ""},
	} {
		_, err := ParseSupervisorConfig(tc.doc)
		if err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("ParseSupervisorConfig(%q) error = %v, want it to name %q", tc.doc, err, tc.key)
			continue
		}
		if tc.value != "" && strings.Contains(err.Error(), tc.value) {
			t.Errorf("ParseSupervisorConfig(%q) error echoes the value %q: %v", tc.doc, tc.value, err)
		}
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Configurable pending dependency-update pull request view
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

func TestParseSupervisorConfigDevOpsTables(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("HOME", home)
	cfg, err := ParseSupervisorConfig(`
[flows.devops]
enabled = true

[devops]
poll_interval = "15m"
retention_days = 30
max_open_beads_per_repo = 5
cooldown = "12h"
drain_mode = "bead-only"
max_drain_priority = 2
max_api_calls_per_tick = 50
cpd_max_p_value = 0.01

[devops.ingest."Org/App"]
secret_file = "~/secrets/ingest"

[repos."org/app".devops]
enabled = true
ci_wall_p90_seconds = 600
`)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Supervisor.DevOps
	if !cfg.DevOpsFlow || !d.Enabled || d.PollIntervalMinutes != 15 || d.RetentionDays != 30 || d.MaxOpenBeadsPerRepo != 5 ||
		d.CooldownHours != 12 || d.DrainMode != "bead-only" || d.MaxDrainPriority == nil || *d.MaxDrainPriority != 2 || d.CPDMaxPValue != 0.01 {
		t.Fatalf("devops policy = %+v", d)
	}
	if !cfg.DevOpsGitHubPoll || cfg.DevOpsMaxAPICallsPerTick != 50 {
		t.Fatalf("github_poll = %v, max_api_calls_per_tick = %d", cfg.DevOpsGitHubPoll, cfg.DevOpsMaxAPICallsPerTick)
	}
	if ing := cfg.DevOpsIngest["org/app"]; !ing.Enabled || ing.SecretFile != filepath.Join(home, "secrets/ingest") {
		t.Fatalf("ingest = %+v", cfg.DevOpsIngest)
	}
	if cfg.Repos["org/app"].DevOps["ci_wall_p90_seconds"] != int64(600) {
		t.Fatalf("repo devops override = %v", cfg.Repos["org/app"].DevOps)
	}
	if err := cfg.ValidateWithRuntime(false); err == nil || !strings.Contains(err.Error(), "flows.devops") {
		t.Fatalf("ValidateWithRuntime(false) = %v, want a flows.devops forge error", err)
	}
	if err := cfg.ValidateWithRuntime(true); err != nil {
		t.Fatalf("ValidateWithRuntime(true) = %v", err)
	}
	// Scoring ingested reports alone needs no forge.
	cfg, err = ParseSupervisorConfig("[flows.devops]\nenabled = true\n[devops]\ngithub_poll = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateWithRuntime(false); err != nil {
		t.Fatalf("github_poll = false without forge: %v", err)
	}
}

func TestRepoAcceptanceOverridesDefaultToRequiredWithTwoRounds(t *testing.T) {
	cfg, err := ParseSupervisorConfig("[repos.\"org/app\".acceptance]\nmode = \"off\"\n" +
		"[repos.\"org/lib\".acceptance]\nmax_remediation_rounds = 4\n" +
		"[repos.\"org/lib\".guardrails]\nnever_unattended = [\"security-review\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		repo   string
		mode   string
		rounds int
	}{
		{"org/app", lifecycleconfig.AcceptanceModeOff, 2},
		{"org/lib", lifecycleconfig.AcceptanceModeRequired, 4},
		{"org/other", lifecycleconfig.AcceptanceModeRequired, 2},
	} {
		got, err := cfg.acceptanceResolver(hubstore.Repo{HubRepoID: tc.repo, RepoName: tc.repo})
		if err != nil || got.Mode.Value != tc.mode || got.MaxRemediationRounds.Value != tc.rounds {
			t.Errorf("%s: acceptance = %+v, %v; want mode %s, %d rounds", tc.repo, got, err, tc.mode, tc.rounds)
		}
	}
	if got := cfg.neverUnattended(hubstore.Repo{HubRepoID: "org/lib"}); !slices.Contains(got, "security-review") || !slices.Contains(got, "secrets") {
		t.Errorf("never_unattended = %v, want the repo's and the top-level tokens", got)
	}
}

func TestParseSupervisorConfigReadsDefectsFlowWebhooksAndAdapterRollout(t *testing.T) {
	cfg, err := ParseSupervisorConfig(`
[flows.defects]
enabled = true

[defects]
storm_threshold = 12
max_open_defects_per_repo = 7
drain_mode = "ask"

[defects.webhooks.sentry-prod]
mapper = "sentry"
secret_file = "/run/secrets/sentry/token"
target_repo = "org/app"

[defects.webhooks.otel]
enabled = false
mapper = "otel"
secret_env = "OTEL_SECRET"
target_repo = "org/app"
drain_mode = "bead-only"

[deploy.adapters.prod]
command = ["/usr/bin/deploy"]
verify_command = ["/usr/bin/smoke", "--prod"]
verify_timeout = "90s"
rollback_command = ["/usr/bin/undo"]
soak_window = "10m"
soak_error_threshold = 3
`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.DefectsFlow || !cfg.Supervisor.Defects.Enabled || cfg.Supervisor.Defects.StormThreshold != 12 ||
		cfg.Supervisor.Defects.MaxOpenDefectsPerRepo != 7 || cfg.Supervisor.Defects.DrainMode != "ask" {
		t.Fatalf("defects policy = %+v flow=%v, want enabled with the [defects] knobs", cfg.Supervisor.Defects, cfg.DefectsFlow)
	}
	wh := cfg.DefectWebhooks["sentry-prod"]
	if !wh.Enabled || wh.Mapper != "sentry" || wh.SecretFile != "/run/secrets/sentry/token" || wh.TargetRepo != "org/app" {
		t.Fatalf("webhook sentry-prod = %+v", wh)
	}
	if off := cfg.DefectWebhooks["otel"]; off.Enabled || off.DrainMode != "bead-only" {
		t.Fatalf("webhook otel = %+v, want disabled with its own drain mode", off)
	}
	ad := cfg.Adapters["prod"]
	if !slices.Equal(ad.VerifyCommand, []string{"/usr/bin/smoke", "--prod"}) || ad.VerifyTimeout != 90*time.Second ||
		!slices.Equal(ad.RollbackCommand, []string{"/usr/bin/undo"}) || ad.SoakWindow != 10*time.Minute || ad.SoakErrorThreshold != 3 {
		t.Fatalf("adapter prod = %+v, want the verify, rollback and soak settings", ad)
	}

	// An adapter that leaves soak_error_threshold unset takes the default 1.
	cfg, err = ParseSupervisorConfig("[deploy.adapters.prod]\ncommand = [\"/usr/bin/deploy\"]\nrollback_command = [\"/usr/bin/undo\"]\nsoak_window = \"1m\"\n")
	if err != nil || cfg.Adapters["prod"].WithDefaults().SoakErrorThreshold != 1 {
		t.Fatalf("unset soak_error_threshold = %+v, %v; want the default 1", cfg.Adapters["prod"], err)
	}
}

func TestParseSupervisorConfigReleasePRsCadence(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ReleasePRsInterval != 2*time.Minute || cfg.ReleasePRNudgeAfter != 60*time.Second || cfg.ReleasePRSyncCooldown != 2*time.Minute {
			t.Fatalf("cadence = %v/%v/%v, want 2m/60s/2m", cfg.ReleasePRsInterval, cfg.ReleasePRNudgeAfter, cfg.ReleasePRSyncCooldown)
		}
	})
	t.Run("explicit and partial", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[release_prs]\npoll_interval = \"45s\"\nnudge_after = \"2m\"\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ReleasePRsInterval != 45*time.Second || cfg.ReleasePRNudgeAfter != 2*time.Minute || cfg.ReleasePRSyncCooldown != 2*time.Minute {
			t.Fatalf("cadence = %v/%v/%v, want 45s/2m/2m", cfg.ReleasePRsInterval, cfg.ReleasePRNudgeAfter, cfg.ReleasePRSyncCooldown)
		}
	})
}

func TestParseSupervisorConfigReleasePolicy(t *testing.T) {
	t.Run("defaults fail closed", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[repos.\"Org/App\".release]\nmode = \"release-please\"\n")
		if err != nil {
			t.Fatal(err)
		}
		want := hubsupervisor.ReleaseRepoPolicy{
			Mode: "release-please", WorkflowName: "release-please", ReleasePRMerge: "human",
			MergeMethod: "squash", TimeoutMinutes: 45,
		}
		got := cfg.ReleasePolicy(hubstore.Repo{HubRepoID: "org/app"})
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ReleasePolicy = %+v, want %+v", got, want)
		}
	})

	t.Run("explicit values, matched by id or name", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig(`
[repos."org/app".release]
mode = "release-please"
workflow_name = "Release Please"
release_pr_merge = "auto"
allow_no_checks = true
merge_method = "rebase"
timeout_minutes = 240
[repos."org/app".release.components]
allow = ["a", "b"]
deny = ["b"]
release_pr_merge = { a = "human", c = "auto" }
`)
		if err != nil {
			t.Fatal(err)
		}
		want := hubsupervisor.ReleaseRepoPolicy{
			Mode: "release-please", WorkflowName: "Release Please", ReleasePRMerge: "auto", AllowNoChecks: true,
			MergeMethod: "rebase", TimeoutMinutes: 240,
			ComponentsAllow: []string{"a", "b"}, ComponentsDeny: []string{"b"},
			ComponentMerge: map[string]string{"a": "human", "c": "auto"},
		}
		for _, repo := range []hubstore.Repo{{HubRepoID: "org/app"}, {HubRepoID: "hub-1", RepoName: "Org/App"}} {
			if got := cfg.ReleasePolicy(repo); !reflect.DeepEqual(got, want) {
				t.Fatalf("ReleasePolicy(%+v) = %+v, want %+v", repo, got, want)
			}
		}
	})

	t.Run("unconfigured repositories have no policy", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("[repos.\"org/app\".release]\nmode = \"workflow\"\n[repos.\"org/other\".closeout]\nenabled = true\n")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"org/other", "org/unknown"} {
			if got := cfg.ReleasePolicy(hubstore.Repo{HubRepoID: id}); got.Mode != "" {
				t.Fatalf("ReleasePolicy(%s).Mode = %q, want none", id, got.Mode)
			}
		}
	})
}

func TestValidateWithRuntimeRequiresAServerForgeForReleasePlease(t *testing.T) {
	for name, c := range map[string]struct {
		doc      string
		hasForge bool
		wantErr  string
	}{
		"release-please without forge": {"[repos.\"org/app\".release]\nmode = \"release-please\"\n", false, "repos.org/app.release"},
		"release-please with forge":    {"[repos.\"org/app\".release]\nmode = \"release-please\"\n", true, ""},
		"workflow without forge":       {"[repos.\"org/app\".release]\nmode = \"workflow\"\n", false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseSupervisorConfig(c.doc)
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.ValidateWithRuntime(c.hasForge)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("ValidateWithRuntime = %v, want nil", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr) || !strings.Contains(err.Error(), "forge")):
				t.Fatalf("ValidateWithRuntime = %v, want a forge error naming %q", err, c.wantErr)
			}
		})
	}
}

func TestParseSupervisorConfigReleasePipeline(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ReleasePipeline.Enabled {
			t.Fatal("ReleasePipeline.Enabled = true, want false")
		}
		if pol := cfg.ReleasePipelinePolicy(hubstore.Repo{HubRepoID: "org/app"}); pol.Enabled {
			t.Fatalf("ReleasePipelinePolicy = %+v, want disabled", pol)
		}

		enabledCfg, err := ParseSupervisorConfig("[release_pipeline]\nenabled = true\n")
		if err != nil {
			t.Fatal(err)
		}
		pol := enabledCfg.ReleasePipelinePolicy(hubstore.Repo{HubRepoID: "org/app"})
		if !pol.Enabled || !pol.RequireAttestationForReleasePR || pol.MaxRCCycles != 2 {
			t.Fatalf("ReleasePipelinePolicy = %+v, want Enabled=true RequireAttestationForReleasePR=true MaxRCCycles=2", pol)
		}
	})

	t.Run("valid top-level and per-repo policy", func(t *testing.T) {
		doc := `
[deploy.adapters.stage-dev]
command = ["/usr/bin/true"]

[deploy.adapters.prod-soak]
command = ["/usr/bin/true"]

[release_pipeline]
enabled = true
poll_interval = "90s"
require_attestation_for_release_pr = true
deterministic_cap = "18m"
agentic_cap = "12m"
max_rc_cycles = 1

[repos."Org/App".release_pipeline]
archetype = "versioned-artifact"
rc_qualify_workflow = "rc_qualify.yml"
staging_adapter = "stage-dev"
prod_soak_adapter = "prod-soak"
freeze_on_soak_failure = false
auto_file_fix_bead = false

[repos."org/off".release_pipeline]
enabled = false
`
		cfg, err := ParseSupervisorConfig(doc)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.ReleasePipeline.Enabled || cfg.ReleasePipeline.PollInterval != 90*time.Second ||
			cfg.ReleasePipeline.DeterministicCap != 18*time.Minute ||
			cfg.ReleasePipeline.AgenticCap != 12*time.Minute ||
			cfg.ReleasePipeline.MaxRCCycles != 1 {
			t.Fatalf("ReleasePipeline = %+v", cfg.ReleasePipeline)
		}
		want := hubsupervisor.ReleasePipelineRepoPolicy{
			Enabled:                        true,
			RequireAttestationForReleasePR: true,
			MaxRCCycles:                    1,
			StagingAdapter:                 "stage-dev",
			ProdSoakAdapter:                "prod-soak",
			FreezeOnSoakFailure:            false,
			AutoFileFixBead:                false,
		}
		for _, repo := range []hubstore.Repo{{HubRepoID: "org/app"}, {HubRepoID: "hub-1", RepoName: "Org/App"}} {
			if got := cfg.ReleasePipelinePolicy(repo); got != want {
				t.Fatalf("ReleasePipelinePolicy(%+v) = %+v, want %+v", repo, got, want)
			}
		}
		if got := cfg.ReleasePipelinePolicy(hubstore.Repo{HubRepoID: "org/off"}); got.Enabled {
			t.Fatalf("disabled repo policy = %+v, want disabled", got)
		}
		other := cfg.ReleasePipelinePolicy(hubstore.Repo{HubRepoID: "org/other"})
		if !other.Enabled || !other.RequireAttestationForReleasePR || other.MaxRCCycles != 1 || !other.FreezeOnSoakFailure || !other.AutoFileFixBead {
			t.Fatalf("inherited repo policy = %+v", other)
		}
	})

	t.Run("refuses cap ceilings, invalid values and unknown adapters", func(t *testing.T) {
		cases := map[string]struct {
			doc     string
			wantErr string
		}{
			"poll_interval below 30s": {
				"[release_pipeline]\npoll_interval = \"10s\"\n",
				"poll_interval",
			},
			"poll_interval above 1h": {
				"[release_pipeline]\npoll_interval = \"2h\"\n",
				"poll_interval",
			},
			"deterministic_cap above 20m": {
				"[release_pipeline]\ndeterministic_cap = \"21m\"\n",
				"deterministic_cap",
			},
			"agentic_cap above 15m": {
				"[release_pipeline]\nagentic_cap = \"25m\"\n",
				"agentic_cap",
			},
			"max_rc_cycles above 2": {
				"[release_pipeline]\nmax_rc_cycles = 3\n",
				"max_rc_cycles",
			},
			"max_rc_cycles zero": {
				"[release_pipeline]\nmax_rc_cycles = 0\n",
				"max_rc_cycles",
			},
			"per-repo max_rc_cycles above 2": {
				"[repos.\"org/app\".release_pipeline]\nmax_rc_cycles = 3\n",
				"max_rc_cycles",
			},
			"invalid archetype": {
				"[repos.\"org/app\".release_pipeline]\narchetype = \"invalid\"\n",
				"archetype",
			},
			"unsafe rc_qualify_workflow": {
				"[repos.\"org/app\".release_pipeline]\nrc_qualify_workflow = \"../evil.yml\"\n",
				"rc_qualify_workflow",
			},
			"unknown staging_adapter": {
				"[repos.\"org/app\".release_pipeline]\nstaging_adapter = \"missing\"\n",
				"staging_adapter",
			},
			"unknown prod_soak_adapter": {
				"[repos.\"org/app\".release_pipeline]\nprod_soak_adapter = \"missing\"\n",
				"prod_soak_adapter",
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := ParseSupervisorConfig(tc.doc)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseSupervisorConfig = %v, want error containing %q", err, tc.wantErr)
				}
			})
		}
	})
}

func TestValidateWithRuntimeRequiresAServerForgeForReleasePipeline(t *testing.T) {
	for name, c := range map[string]struct {
		doc      string
		hasForge bool
		wantErr  string
	}{
		"top-level enabled without forge": {"[release_pipeline]\nenabled = true\n", false, "release_pipeline"},
		"top-level enabled with forge":    {"[release_pipeline]\nenabled = true\n", true, ""},
		"top-level disabled without forge": {
			"[release_pipeline]\nenabled = false\n[repos.\"org/app\".release_pipeline]\narchetype = \"versioned-artifact\"\n",
			false,
			"",
		},
		"per-repo enabled without forge": {"[repos.\"org/app\".release_pipeline]\nenabled = true\n", false, "repos.org/app.release_pipeline"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseSupervisorConfig(c.doc)
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.ValidateWithRuntime(c.hasForge)
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("ValidateWithRuntime = %v, want nil", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr) || !strings.Contains(err.Error(), "forge")):
				t.Fatalf("ValidateWithRuntime = %v, want a forge error naming %q", err, c.wantErr)
			}
		})
	}
}

const releaseControlPrelude = `
[release_pipeline]
enabled = true
`

func TestParseSupervisorConfigReleaseControl(t *testing.T) {
	t.Run("defaults to off", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig(releaseControlPrelude)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.releaseControlActive() || cfg.ReleaseControlPolicy(hubstore.Repo{HubRepoID: "org/app"}).Enabled {
			t.Fatal("release control is on without a [repos.<id>.release_control] table")
		}
		if cfg.releaseOperatorTargets() != nil {
			t.Fatal("operator targets resolve without release control")
		}
	})

	t.Run("full policy", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig(releaseControlPrelude + `
[repos."Tehomio/Lotan".release_control]
enabled = true
max_attempts = 2
soak_minutes = 30
soak_minutes_high_risk = 90
gate_paths = [".github/workflows/**", ".config/mise/**"]
rollout_repo = "tehomio/tevel"
rollout_file = "infra/layers/50-platform/lotan-server/helmrelease.yaml"
rollout_marker = "flux-system:lotan-server:tag"
rollout_branch = "main"
fleet = true

[repos."Tehomio/Lotan".release_control.operator_targets."tf/vault-prod"]
workflow = "release_tf_vault_prod.yml"
repo = "tehomio/tevel"
ref = "release"

[repos."Tehomio/Lotan".release_control.operator_targets."moloch/prod"]

[repos."Tehomio/Lotan".release_control.probes."api-health"]
url = "https://lotan.example.com/healthz"

[repos."Tehomio/Lotan".release_control.probes."smoke-wf"]
workflow = "soak_probe.yml"
ref = "release"
`)
		if err != nil {
			t.Fatal(err)
		}
		pol := cfg.ReleaseControlPolicy(hubstore.Repo{HubRepoID: "x", RepoName: "tehomio/lotan"})
		want := hubsupervisor.ReleaseControlRepoPolicy{
			Enabled: true, MaxAttempts: 2, SoakMinutes: 30, SoakMinutesHighRisk: 90,
			GatePaths:   []string{".github/workflows/**", ".config/mise/**"},
			RolloutRepo: "tehomio/tevel", RolloutFile: "infra/layers/50-platform/lotan-server/helmrelease.yaml",
			RolloutMarker: "flux-system:lotan-server:tag", RolloutBranch: "main", Fleet: true,
			OperatorTargets: map[string]hubsupervisor.ReleaseOperatorTarget{
				"tf/vault-prod": {Repo: "tehomio/tevel", Workflow: "release_tf_vault_prod.yml", Ref: "release"},
				"moloch/prod":   {Repo: "tehomio/lotan"},
			},
			Probes: map[string]hubsupervisor.ReleaseProbe{
				"api-health": {URL: "https://lotan.example.com/healthz"},
				"smoke-wf":   {Workflow: "soak_probe.yml", Repo: "tehomio/lotan", Ref: "release"},
			},
		}
		if !reflect.DeepEqual(pol, want) {
			t.Fatalf("ReleaseControlPolicy = %+v, want %+v", pol, want)
		}
		// Only a target with a workflow can be claimed by a job; the claim
		// route sees the full ref of the token.
		resolve := cfg.releaseOperatorTargets()
		got, ok := resolve("tf/vault-prod")
		if !ok || got.Repository != "tehomio/tevel" || got.Workflow != "release_tf_vault_prod.yml" || got.Ref != "refs/heads/release" {
			t.Fatalf("operator target = %+v, %v", got, ok)
		}
		if _, ok := resolve("moloch/prod"); ok {
			t.Fatal("a target with no workflow is claimable")
		}
	})

	t.Run("a repository may disable it without the pipeline", func(t *testing.T) {
		if _, err := ParseSupervisorConfig("[repos.\"org/app\".release_control]\nenabled = false\nmax_attempts = 3\n"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refusals name the key", func(t *testing.T) {
		repo := "[repos.\"org/app\".release_control]\nenabled = true\n"
		for name, tc := range map[string]struct{ doc, wantErr string }{
			"too many attempts":        {releaseControlPrelude + repo + "max_attempts = 4\n", "max_attempts"},
			"zero attempts":            {releaseControlPrelude + repo + "max_attempts = 0\n", "max_attempts"},
			"short soak":               {releaseControlPrelude + repo + "soak_minutes = 14\n", "soak_minutes"},
			"long high risk soak":      {releaseControlPrelude + repo + "soak_minutes_high_risk = 1441\n", "soak_minutes_high_risk"},
			"high risk shorter":        {releaseControlPrelude + repo + "soak_minutes = 180\n", "soak_minutes_high_risk"},
			"unknown key":              {releaseControlPrelude + repo + "bogus = 1\n", "bogus"},
			"unknown operator key":     {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.operator_targets.\"tf/x\"]\nbogus = 1\n", "bogus"},
			"bad glob":                 {releaseControlPrelude + repo + "gate_paths = [\"[\"]\n", "gate_paths"},
			"rollout file escapes":     {releaseControlPrelude + repo + "rollout_repo = \"o/r\"\nrollout_file = \"../x.yaml\"\nrollout_marker = \"m\"\n", "rollout_file"},
			"partial rollout":          {releaseControlPrelude + repo + "rollout_file = \"x.yaml\"\n", "rollout_repo"},
			"bad rollout repo":         {releaseControlPrelude + repo + "rollout_repo = \"not a repo\"\n", "rollout_repo"},
			"workflow with a path":     {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.operator_targets.\"tf/x\"]\nworkflow = \"../x.yml\"\n", "workflow"},
			"bad target name":          {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.operator_targets.\"../x\"]\nworkflow = \"x.yml\"\n", "operator target"},
			"target ref is a full ref": {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.operator_targets.\"tf/x\"]\nworkflow = \"x.yml\"\nref = \"refs/heads/release\"\n", "ref"},
			"no pipeline":              {repo, "release_pipeline"},
			"pipeline off for repo":    {releaseControlPrelude + "[repos.\"org/app\".release_pipeline]\nenabled = false\n" + repo, "release_pipeline"},
			"fleet on another type":    {releaseControlPrelude + "[repos.\"org/app\".release_pipeline]\narchetype = \"staged-monorepo\"\n" + repo + "fleet = true\n", "fleet"},
			"target needs a repo key":  {releaseControlPrelude + "[repos.\"app\".release_control]\nenabled = true\n[repos.\"app\".release_control.operator_targets.\"tf/x\"]\nworkflow = \"x.yml\"\n", "repo"},
			"target means two things": {
				releaseControlPrelude + repo + "[repos.\"org/app\".release_control.operator_targets.\"tf/x\"]\nworkflow = \"a.yml\"\n" +
					"[repos.\"org/other\".release_control]\nenabled = true\n[repos.\"org/other\".release_control.operator_targets.\"tf/x\"]\nworkflow = \"b.yml\"\n",
				"differ",
			},
			"probe neither url nor wf": {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\n", "url or workflow"},
			"probe both url and wf":    {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\nurl = \"https://example.com/healthz\"\nworkflow = \"p.yml\"\n", "url or workflow"},
			"probe bad url scheme":     {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\nurl = \"file:///etc/passwd\"\n", "url"},
			"probe url with repo":      {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\nurl = \"https://example.com/healthz\"\nrepo = \"org/app\"\n", "workflow"},
			"probe wf path traversal":  {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\nworkflow = \"../p.yml\"\n", "workflow"},
			"probe wf full ref":        {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"p1\"]\nworkflow = \"p.yml\"\nref = \"refs/heads/main\"\n", "ref"},
			"probe bad name":           {releaseControlPrelude + repo + "[repos.\"org/app\".release_control.probes.\"../p\"]\nurl = \"https://example.com/healthz\"\n", "probe"},
			"require probes empty":     {releaseControlPrelude + repo + "require_probes = true\n", "probes"},
			"continuous gitops needs probes": {
				releaseControlPrelude + "[repos.\"org/tevel\".release_pipeline]\narchetype = \"continuous-gitops\"\n[repos.\"org/tevel\".release_control]\nenabled = true\n",
				"probes",
			},
		} {
			t.Run(name, func(t *testing.T) {
				_, err := ParseSupervisorConfig(tc.doc)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseSupervisorConfig = %v, want an error naming %q", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("a pipeline enabled for the repository alone is enough", func(t *testing.T) {
		if _, err := ParseSupervisorConfig("[repos.\"org/app\".release_pipeline]\nenabled = true\n[repos.\"org/app\".release_control]\nenabled = true\n"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("staged-monorepo and continuous-gitops require probes by default and allow explicit opt-out", func(t *testing.T) {
		cfg, err := ParseSupervisorConfig(releaseControlPrelude + `
[repos."tehomio/zaphon".release_pipeline]
archetype = "staged-monorepo"
[repos."tehomio/zaphon".release_control]
enabled = true
[repos."tehomio/zaphon".release_control.probes."asherah"]
url = "https://asherah.example.com/healthz"

[repos."tehomio/tevel".release_pipeline]
archetype = "continuous-gitops"
[repos."tehomio/tevel".release_control]
enabled = true
require_probes = false
`)
		if err != nil {
			t.Fatal(err)
		}
		if zp := cfg.ReleaseControlPolicy(hubstore.Repo{HubRepoID: "tehomio/zaphon"}); zp.RequireProbes != nil || !zp.ProbesRequired(releasecontrol.ArchetypeStagedMonorepo) || len(zp.Probes) != 1 {
			t.Fatalf("zaphon policy = %+v, want default ProbesRequired=true and 1 probe", zp)
		}
		if tp := cfg.ReleaseControlPolicy(hubstore.Repo{HubRepoID: "tehomio/tevel"}); tp.RequireProbes == nil || *tp.RequireProbes || tp.ProbesRequired(releasecontrol.ArchetypeContinuousGitOps) {
			t.Fatalf("tevel policy = %+v, want explicit RequireProbes=false opt-out", tp)
		}
	})
}

func TestValidateWithRuntimeRequiresAServerForgeForReleaseControl(t *testing.T) {
	cfg, err := ParseSupervisorConfig(releaseControlPrelude + "[repos.\"org/app\".release_control]\nenabled = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateWithRuntime(true); err != nil {
		t.Fatalf("ValidateWithRuntime(with forge) = %v", err)
	}
	err = cfg.ValidateWithRuntime(false)
	if err == nil || !strings.Contains(err.Error(), "repos.org/app.release_control") || !strings.Contains(err.Error(), "forge") {
		t.Fatalf("ValidateWithRuntime(no forge) = %v, want a forge error naming the release_control table", err)
	}
}

func TestParseSupervisorConfigOpsAutonomyValid(t *testing.T) {
	t.Run("kubernetes vault, mcp alerts with routing, wake health, and github_workflow adapter", func(t *testing.T) {
		doc := `
[vault]
address = "https://vault.example.com:8200"
auth_method = "kubernetes"
k8s_mount = "k8s-prod"
k8s_role = "lotan-server"
k8s_jwt_file = "/var/run/secrets/kubernetes.io/serviceaccount/token"
max_reauth_failures = 5

[forge]
token_env = "GH_TOKEN"

[flows.alerts]
enabled = true

[alerts]
wake_skip_escalation_threshold = 4
watermark_stale_after = "45m"

[alerts.sources.zaphon]
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts-*"]
channel_repos = { "alerts-homelab" = "tehomio/tevel" }

[alerts.sources.disabled_mcp]
enabled = false
provider = "custom"
transport = "mcp"
server = "offline"

[deploy.adapters.tf-homelab]
kind = "github_workflow"
workflow_repo = "tehomio/tevel"
workflow_file = "deploy_tf_homelab.yml"
workflow_ref = "main"
workflow_target = "tf/homelab"
never_blanket = true
lock_key = "tf-homelab"
lock_ttl = "25m"

[deploy.adapters.local-app]
command = ["/usr/local/bin/deploy-app"]
never_blanket = true
lock_key = "app-prod"
`
		cfg, err := ParseSupervisorConfig(doc)
		if err != nil {
			t.Fatalf("ParseSupervisorConfig: %v", err)
		}
		if cfg.Vault == nil || !cfg.VaultFlow {
			t.Fatalf("Vault = %v, VaultFlow = %v; want non-nil and true", cfg.Vault, cfg.VaultFlow)
		}
		if cfg.WakeSkipEscalationThreshold != 4 {
			t.Fatalf("WakeSkipEscalationThreshold = %d, want 4", cfg.WakeSkipEscalationThreshold)
		}
		if cfg.WatermarkStaleAfter != 45*time.Minute {
			t.Fatalf("WatermarkStaleAfter = %s, want 45m", cfg.WatermarkStaleAfter)
		}
		ac := cfg.Adapters["tf-homelab"]
		if ac.Kind != hubdeploy.AdapterKindGitHubWorkflow || ac.WorkflowRepo != "tehomio/tevel" ||
			ac.WorkflowFile != "deploy_tf_homelab.yml" || ac.WorkflowRef != "main" ||
			ac.WorkflowTarget != "tf/homelab" || !ac.NeverBlanket ||
			ac.LockKey != "tf-homelab" || ac.LockTTL != 25*time.Minute {
			t.Fatalf("tf-homelab adapter = %+v", ac)
		}
		if !cfg.hasWorkflowAdapter() {
			t.Fatal("hasWorkflowAdapter() = false, want true")
		}
		if err := cfg.ValidateWithRuntime(true); err != nil {
			t.Fatalf("ValidateWithRuntime(with forge) = %v", err)
		}
		if err := cfg.ValidateWithRuntime(false); err == nil || !strings.Contains(err.Error(), "deploy.adapters.tf-homelab") {
			t.Fatalf("ValidateWithRuntime(no forge) = %v, want error naming deploy.adapters.tf-homelab", err)
		}
	})

	t.Run("approle vault expands home paths without reading files", func(t *testing.T) {
		doc := `
[vault]
address = "https://vault.example.com:8200"
auth_method = "approle"
approle_mount = "approle-prod"
role_id_file = "~/vault/role-id"
secret_id_file = "~/vault/secret-id"
max_reauth_failures = 1
`
		cfg, err := ParseSupervisorConfig(doc)
		if err != nil {
			t.Fatalf("ParseSupervisorConfig(approle): %v", err)
		}
		if cfg.Vault == nil || !cfg.VaultFlow {
			t.Fatalf("Vault = %v, VaultFlow = %v; want non-nil and true", cfg.Vault, cfg.VaultFlow)
		}
	})
}

func TestServeOpsConfigInvalidExits2NamingKeyWithoutSecret(t *testing.T) {
	const sentinelSecret = "s.SUPER_SECRET_SENTINEL_9911"
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "secret-token")
	if err := os.WriteFile(secretFile, []byte(sentinelSecret), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		doc     string
		wantKey string
	}{
		{
			name:    "vault kubernetes missing k8s_role",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kubernetes\"\n",
			wantKey: "vault.k8s_role",
		},
		{
			name:    "vault approle mixed with token_file",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"approle\"\ntoken_file = " + quoteTOML(secretFile) + "\nrole_id_file = \"/etc/vault/role\"\nsecret_id_file = \"/etc/vault/secret\"\n",
			wantKey: "vault.token_file",
		},
		{
			name:    "vault approle missing secret_id_file",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"approle\"\nrole_id_file = \"/etc/vault/role\"\n",
			wantKey: "vault.secret_id_file",
		},
		{
			name:    "vault unknown auth_method",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kerberos\"\n",
			wantKey: "vault.auth_method",
		},
		{
			name:    "vault max_reauth_failures zero",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kubernetes\"\nk8s_role = \"lotan\"\nmax_reauth_failures = 0\n",
			wantKey: "vault.max_reauth_failures",
		},
		{
			name:    "vault max_reauth_failures above 20",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kubernetes\"\nk8s_role = \"lotan\"\nmax_reauth_failures = 21\n",
			wantKey: "vault.max_reauth_failures",
		},
		{
			name:    "vault unknown key",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kubernetes\"\nk8s_role = \"lotan\"\nraw_secret = \"" + sentinelSecret + "\"\n",
			wantKey: "vault.raw_secret",
		},
		{
			name:    "enabled mcp alert source missing repo routing",
			doc:     "[flows.alerts]\nenabled = true\n[alerts.sources.zaphon]\nprovider = \"discord\"\ntransport = \"mcp\"\nserver = \"zaphon\"\nchannel_patterns = [\"alerts-*\"]\n",
			wantKey: "alerts.sources.zaphon",
		},
		{
			name:    "alerts wake_skip_escalation_threshold zero",
			doc:     "[alerts]\nwake_skip_escalation_threshold = 0\n",
			wantKey: "alerts.wake_skip_escalation_threshold",
		},
		{
			name:    "alerts wake_skip_escalation_threshold above 20",
			doc:     "[alerts]\nwake_skip_escalation_threshold = 21\n",
			wantKey: "alerts.wake_skip_escalation_threshold",
		},
		{
			name:    "alerts watermark_stale_after zero",
			doc:     "[alerts]\nwatermark_stale_after = \"0s\"\n",
			wantKey: "alerts.watermark_stale_after",
		},
		{
			name:    "github_workflow adapter refuses vault_policy",
			doc:     "[vault]\naddress = \"https://vault.example.com:8200\"\nauth_method = \"kubernetes\"\nk8s_role = \"lotan\"\n[deploy.adapters.tf-homelab]\nkind = \"github_workflow\"\nworkflow_repo = \"tehomio/tevel\"\nworkflow_file = \"deploy.yml\"\nworkflow_target = \"tf/homelab\"\nvault_policy = \"tf-homelab\"\n",
			wantKey: "deploy.adapters.tf-homelab",
		},
		{
			name:    "github_workflow adapter refuses command",
			doc:     "[deploy.adapters.tf-homelab]\nkind = \"github_workflow\"\nworkflow_repo = \"tehomio/tevel\"\nworkflow_file = \"deploy.yml\"\nworkflow_target = \"tf/homelab\"\ncommand = [\"/bin/true\"]\n",
			wantKey: "deploy.adapters.tf-homelab",
		},
		{
			name:    "deploy adapter invalid lock_key",
			doc:     "[deploy.adapters.tf-homelab]\ncommand = [\"/bin/true\"]\nlock_key = \"BAD KEY!\"\n",
			wantKey: "deploy.adapters.tf-homelab",
		},
		{
			name:    "deploy adapter negative lock_ttl",
			doc:     "[deploy.adapters.tf-homelab]\ncommand = [\"/bin/true\"]\nlock_key = \"tf-homelab\"\nlock_ttl = \"-5m\"\n",
			wantKey: "deploy.adapters.tf-homelab.lock_ttl",
		},
		{
			name:    "github_workflow adapter without server forge",
			doc:     "[deploy.adapters.tf-homelab]\nkind = \"github_workflow\"\nworkflow_repo = \"tehomio/tevel\"\nworkflow_file = \"deploy.yml\"\nworkflow_target = \"tf/homelab\"\n",
			wantKey: "deploy.adapters.tf-homelab",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "supervisor.toml")
			if err := os.WriteFile(cfgPath, []byte(tc.doc), 0o600); err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			code := run(context.Background(), []string{
				"serve",
				"--listen", "127.0.0.1:0",
				"--db-dsn", filepath.Join(t.TempDir(), "hub.sqlite"),
				"--supervisor-config", cfgPath,
			}, io.Discard, &stderr, nil)
			if code != 2 {
				t.Fatalf("serve exit = %d, want 2; stderr:\n%s", code, stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, tc.wantKey) {
				t.Fatalf("stderr does not name %q:\n%s", tc.wantKey, out)
			}
			if strings.Contains(out, sentinelSecret) {
				t.Fatalf("stderr echoed secret sentinel:\n%s", out)
			}
		})
	}
}

func quoteTOML(s string) string {
	return `"` + strings.ReplaceAll(s, `\`, `\\`) + `"`
}
