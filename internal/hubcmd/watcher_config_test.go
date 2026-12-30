package hubcmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

func TestParseSupervisorConfigWatcherFullDocument(t *testing.T) {
	const doc = `
[flows.alerts]
enabled = true

[notifiers.discord_ops]
enabled = true
plugin = "discord"
webhook_url_file = "/var/run/lotan-notifiers/discord-ops-url"
events = ["incident_opened", "incident_escalated", "incident_resolved", "approval_pending", "escalation_needs_decision", "postmortem_due", "digest"]
min_severity = "sev3"
repos = ["Tehomio/Tevel", "tehomio/lotan"]
repeat_interval = "4h"
timeout = "10s"

[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "45s"
change_lookback = "60m"
change_providers = ["k8s_cluster"]
incident_retention_days = 90
check_retention_days = 14
notification_retention_days = 30
silence_provider = "grafana_alertmanager"

[watcher.self_monitor]
enabled = true
runner_offline_after = "5m"
check_stale_multiplier = 3

[watcher.postmortem]
enabled = true
on_severities = ["sev1", "sev2"]
recurrence_threshold = 3
recurrence_window = "336h"
auto_file_bead = true
bead_labels = ["postmortem", "toil-reduction"]

[watcher.topology]
storm_window = "5m"
[watcher.topology.services.prowlarr]
depends_on = ["postgres", "vault", "cluster"]
[watcher.topology.services.sonarr]
depends_on = ["postgres", "prowlarr", "qbittorrent", "cluster"]
[watcher.topology.services.radarr]
depends_on = ["postgres", "prowlarr", "qbittorrent", "cluster"]

[watcher.quiet_hours]
enabled = true
timezone = "America/Los_Angeles"
start = "23:00"
end = "07:00"
bypass_severities = ["sev1"]
morning_digest = true

[watcher.providers.grafana_alertmanager]
plugin = "alertmanager"
runner_tags = ["in-cluster"]
endpoint = "http://grafana.observability.svc.cluster.local:3000/api/alertmanager/grafana/api/v2/silences"
secret_ref = "grafana_sa_token"
tag_prefix = "[tevel-maint:"

[watcher.providers.k8s_cluster]
plugin = "k8s"
runner_tags = ["in-cluster"]

[watcher.providers.custom_http]
plugin = "external-http"
endpoint = "https://probe.example/v1"
secret_file = "/var/run/lotan-providers/custom-http-token"

[watcher.checks.prowlarr_health]
enabled = true
repo = "Tehomio/Tevel"
service = "prowlarr"
plugin = "http"
runner_tags = ["in-cluster", "media"]
interval = "5m"
failure_threshold = 2
severity = "sev3"
runbook_ref = "docs/runbooks/media-arr-health.md"
remediation = "arr_manual_import"
[watcher.checks.prowlarr_health.params]
url = "http://prowlarr.media.svc.cluster.local:9696/api/v1/health"
secret_ref = "prowlarr_api_key"
expect_status = 200

[watcher.remediations.arr_manual_import]
enabled = true
repo = "Tehomio/Tevel"
plugin = "http"
action = "arr_manual_import"
runner_tags = ["in-cluster", "media"]
cooldown = "1h"
backoff_multiplier = 2
max_attempts_per_window = 2
attempt_window = "12h"
circuit_breaker_duration = "24h"
timeout = "45s"
runbook_ref = "docs/runbooks/media-arr-health.md"
[watcher.remediations.arr_manual_import.fixed_params]
base_url = "http://sonarr.media.svc.cluster.local:8989"
secret_ref = "sonarr_api_key"
[watcher.remediations.arr_manual_import.allowed_params.download_id]
type = "string"
required = true
pattern = "^[A-Fa-f0-9]{16,64}$"
`
	cfg, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatalf("ParseSupervisorConfig failed: %v", err)
	}
	if !cfg.AlertsFlow || !cfg.Watcher.Enabled {
		t.Fatalf("AlertsFlow=%v Watcher.Enabled=%v, want both true", cfg.AlertsFlow, cfg.Watcher.Enabled)
	}
	if cfg.Watcher.SilenceProvider != "grafana_alertmanager" {
		t.Errorf("SilenceProvider = %q", cfg.Watcher.SilenceProvider)
	}
	if !slices.Equal(cfg.Watcher.ChangeProviders, []string{"k8s_cluster"}) {
		t.Errorf("ChangeProviders = %v", cfg.Watcher.ChangeProviders)
	}
	if cfg.Watcher.QuietHours.Timezone != "America/Los_Angeles" || cfg.Watcher.QuietHours.Start != "23:00" || cfg.Watcher.QuietHours.End != "07:00" {
		t.Errorf("QuietHours = %+v", cfg.Watcher.QuietHours)
	}
	if cfg.Watcher.Postmortem.RecurrenceWindow != 336*time.Hour || cfg.Watcher.Postmortem.RecurrenceThreshold != 3 {
		t.Errorf("Postmortem = %+v", cfg.Watcher.Postmortem)
	}
	if !slices.Equal(cfg.Watcher.Topology.Services["sonarr"].DependsOn, []string{"postgres", "prowlarr", "qbittorrent", "cluster"}) {
		t.Errorf("sonarr topology = %+v", cfg.Watcher.Topology.Services["sonarr"])
	}

	if got := cfg.Watcher.Providers["custom_http"].SecretFile; got != "/var/run/lotan-providers/custom-http-token" {
		t.Errorf("custom_http.SecretFile = %q", got)
	}

	rem := cfg.Watcher.Remediations["arr_manual_import"]
	if rem.Repo != "tehomio/tevel" {
		t.Errorf("remediation repo = %q, want lowercased", rem.Repo)
	}
	if !rem.RequireApproval {
		t.Error("remediation require_approval must default to true when omitted")
	}
	if rem.AllowedParams["download_id"].Pattern != "^[A-Fa-f0-9]{16,64}$" {
		t.Errorf("allowed_params = %+v", rem.AllowedParams)
	}

	chk := cfg.Watcher.Checks["prowlarr_health"]
	if chk.Repo != "tehomio/tevel" {
		t.Errorf("check repo = %q, want lowercased", chk.Repo)
	}
	if chk.Interval != 5*time.Minute || chk.Timeout != 45*time.Second || chk.FailureThreshold != 2 || chk.Severity != watcher.SeveritySev3 {
		t.Errorf("check = %+v", chk)
	}

	n := cfg.Notifiers["discord_ops"]
	if !n.Enabled || n.Plugin != "discord" || n.WebhookURLFile != "/var/run/lotan-notifiers/discord-ops-url" {
		t.Errorf("notifier = %+v", n)
	}
	if !slices.Equal(n.Repos, []string{"tehomio/tevel", "tehomio/lotan"}) {
		t.Errorf("notifier repos = %v, want lowercased", n.Repos)
	}
}

func TestParseSupervisorConfigWatcherAlertsFlowSatisfaction(t *testing.T) {
	// [flows.alerts] enabled = true succeeds with [watcher] enabled = true and
	// zero [alerts.sources.*] / [alerts.webhooks.*].
	cfg, err := ParseSupervisorConfig("[flows.alerts]\nenabled = true\n[watcher]\nenabled = true\n")
	if err != nil {
		t.Fatalf("watcher-only [flows.alerts] rejected: %v", err)
	}
	if !cfg.AlertsFlow || !cfg.Watcher.Enabled {
		t.Fatalf("AlertsFlow=%v Watcher.Enabled=%v, want true", cfg.AlertsFlow, cfg.Watcher.Enabled)
	}

	// [watcher] enabled = false does not satisfy [flows.alerts] enabled = true.
	if _, err := ParseSupervisorConfig("[flows.alerts]\nenabled = true\n[watcher]\nenabled = false\n"); err == nil {
		t.Fatal("expected error when [flows.alerts] is enabled with [watcher] disabled and no alert sources/webhooks")
	}
}

func TestParseSupervisorConfigWatcherRemediationDefaultsAndOptOut(t *testing.T) {
	const doc = `
[watcher]
enabled = true

[watcher.remediations.default_gated]
repo = "org/app"
plugin = "http"
action = "arr_command"

[watcher.remediations.opt_in_unattended]
repo = "org/app"
plugin = "http"
action = "arr_command"
require_approval = false
`
	cfg, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatalf("ParseSupervisorConfig: %v", err)
	}
	if !cfg.Watcher.Remediations["default_gated"].RequireApproval {
		t.Error("default_gated.RequireApproval = false, want true")
	}
	if cfg.Watcher.Remediations["opt_in_unattended"].RequireApproval {
		t.Error("opt_in_unattended.RequireApproval = true, want false")
	}
}

func TestParseSupervisorConfigWatcherTopologyDAG(t *testing.T) {
	// Valid diamond DAG with undeclared leaf dependencies.
	const diamond = `
[watcher.topology.services.app]
depends_on = ["api", "worker"]
[watcher.topology.services.api]
depends_on = ["postgres"]
[watcher.topology.services.worker]
depends_on = ["postgres", "redis"]
`
	if _, err := ParseSupervisorConfig(diamond); err != nil {
		t.Fatalf("valid diamond DAG rejected: %v", err)
	}

	for name, doc := range map[string]string{
		"self loop": `
[watcher.topology.services.app]
depends_on = ["app"]
`,
		"two node cycle": `
[watcher.topology.services.a]
depends_on = ["b"]
[watcher.topology.services.b]
depends_on = ["a"]
`,
		"three node transitive cycle": `
[watcher.topology.services.a]
depends_on = ["b"]
[watcher.topology.services.b]
depends_on = ["c"]
[watcher.topology.services.c]
depends_on = ["a"]
`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSupervisorConfig(doc)
			if err == nil {
				t.Fatalf("expected cycle error for %s", name)
			}
			if !strings.Contains(err.Error(), "cyclic") {
				t.Errorf("error = %q, want mention of cyclic", err.Error())
			}
		})
	}
}

func TestNotifierConfigSymlinkSecretRotation(t *testing.T) {
	dir := t.TempDir()
	target1 := filepath.Join(dir, "v1")
	target2 := filepath.Join(dir, "v2")
	if err := os.WriteFile(target1, []byte("https://discord.example/hook-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target2, []byte("https://discord.example/hook-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "webhook-url")
	if err := os.Symlink(target1, link); err != nil {
		t.Fatal(err)
	}

	doc := "[notifiers.ops]\nplugin = \"discord\"\nwebhook_url_file = " + quoteTOML(link) + "\n"
	cfg, err := ParseSupervisorConfig(doc)
	if err != nil {
		t.Fatalf("ParseSupervisorConfig: %v", err)
	}
	n := cfg.Notifiers["ops"]

	got1, err := n.ResolveWebhookURL(context.Background())
	if err != nil {
		t.Fatalf("ResolveWebhookURL v1: %v", err)
	}
	if got1 != "https://discord.example/hook-v1" {
		t.Fatalf("v1 = %q, want hook-v1", got1)
	}

	// Atomically rotate symlink (Kubernetes ..data pattern).
	tmpLink := filepath.Join(dir, "webhook-url.tmp")
	if err := os.Symlink(target2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, link); err != nil {
		t.Fatal(err)
	}

	got2, err := n.ResolveWebhookURL(context.Background())
	if err != nil {
		t.Fatalf("ResolveWebhookURL v2: %v", err)
	}
	if got2 != "https://discord.example/hook-v2" {
		t.Fatalf("v2 = %q, want hook-v2", got2)
	}
}

func TestParseSupervisorConfigWatcherFailClosed(t *testing.T) {
	cases := map[string]struct {
		doc       string
		wantInErr string
	}{
		"unknown watcher key":                  {doc: "[watcher]\nenabled = true\nbogus = 1\n"},
		"unknown notifier key":                 {doc: "[notifiers.ops]\nplugin = \"discord\"\nwebhook_url_env = \"URL\"\nbogus = 1\n"},
		"unknown allowed_params key":           {doc: "[watcher.remediations.r]\nrepo = \"org/app\"\nplugin = \"http\"\naction = \"act\"\n[watcher.remediations.r.allowed_params.id]\ntype = \"string\"\nbogus = true\n"},
		"invalid default_check_interval":       {doc: "[watcher]\ndefault_check_interval = \"notaduration\"\n"},
		"non-positive job_timeout":             {doc: "[watcher]\njob_timeout = \"0s\"\n"},
		"invalid quiet_hours timezone":         {doc: "[watcher.quiet_hours]\nenabled = true\ntimezone = \"Mars/Olympus\"\nstart = \"23:00\"\nend = \"07:00\"\n"},
		"quiet_hours Local timezone rejected":  {doc: "[watcher.quiet_hours]\nenabled = true\ntimezone = \"Local\"\nstart = \"23:00\"\nend = \"07:00\"\n"},
		"quiet_hours bad clock":                {doc: "[watcher.quiet_hours]\nenabled = true\nstart = \"25:00\"\nend = \"07:00\"\n"},
		"quiet_hours equal start and end":      {doc: "[watcher.quiet_hours]\nenabled = true\nstart = \"07:00\"\nend = \"07:00\"\n"},
		"quiet_hours enabled without window":   {doc: "[watcher.quiet_hours]\nenabled = true\n"},
		"invalid allowed_params regex":         {doc: "[watcher.remediations.r]\nrepo = \"org/app\"\nplugin = \"http\"\naction = \"act\"\n[watcher.remediations.r.allowed_params.id]\ntype = \"string\"\npattern = \"[unclosed\"\n"},
		"unsupported allowed_params type":      {doc: "[watcher.remediations.r]\nrepo = \"org/app\"\nplugin = \"http\"\naction = \"act\"\n[watcher.remediations.r.allowed_params.id]\ntype = \"object\"\n"},
		"provider external-exec forbidden":     {doc: "[watcher.providers.p]\nplugin = \"external-exec\"\n", wantInErr: "runner-only"},
		"check external-exec forbidden":        {doc: "[watcher.checks.c]\nrepo = \"org/app\"\nplugin = \"external-exec\"\n", wantInErr: "runner-only"},
		"remediation external-mcp forbidden":   {doc: "[watcher.remediations.r]\nrepo = \"org/app\"\nplugin = \"external-mcp\"\naction = \"act\"\n", wantInErr: "runner-only"},
		"notifier external-exec forbidden":     {doc: "[notifiers.n]\nplugin = \"external-exec\"\n", wantInErr: "runner-only"},
		"provider conflicting file and env":    {doc: "[watcher.providers.p]\nplugin = \"external-http\"\nendpoint = \"https://p.example\"\nsecret_file = \"/tmp/s\"\nsecret_env = \"SEC\"\n"},
		"provider builtin secret_file refused": {doc: "[watcher.providers.p]\nplugin = \"alertmanager\"\nsecret_file = \"/tmp/s\"\n", wantInErr: "external-http"},
		"notifier conflicting webhook sources": {doc: "[notifiers.n]\nplugin = \"discord\"\nwebhook_url_file = \"/tmp/u\"\nwebhook_url_env = \"URL\"\n"},
		"notifier conflicting secret sources":  {doc: "[notifiers.n]\nplugin = \"external-http\"\nendpoint = \"https://n.example\"\nsecret_file = \"/tmp/s\"\nsecret_env = \"SEC\"\n"},
		"notifier conflicting hmac sources":    {doc: "[notifiers.n]\nplugin = \"webhook\"\nwebhook_url_env = \"URL\"\nhmac_secret_file = \"/tmp/h\"\nhmac_secret_env = \"HMAC\"\n"},
		"notifier missing webhook url":         {doc: "[notifiers.n]\nplugin = \"discord\"\n"},
		"notifier external-http missing url":   {doc: "[notifiers.n]\nplugin = \"external-http\"\n"},
		"notifier unknown event":               {doc: "[notifiers.n]\nplugin = \"discord\"\nwebhook_url_env = \"URL\"\nevents = [\"bogus_event\"]\n"},
		"unknown silence_provider":             {doc: "[watcher]\nsilence_provider = \"missing\"\n"},
		"unknown change_provider":              {doc: "[watcher]\nchange_providers = [\"missing\"]\n"},
		"check unknown provider":               {doc: "[watcher.checks.c]\nrepo = \"org/app\"\nplugin = \"promql\"\nprovider = \"missing\"\n"},
		"check unknown remediation":            {doc: "[watcher.checks.c]\nrepo = \"org/app\"\nplugin = \"http\"\nremediation = \"missing\"\n"},
		"remediation shell metachar action":    {doc: "[watcher.remediations.r]\nrepo = \"org/app\"\nplugin = \"http\"\naction = \"sync; rm -rf /\"\n"},
		"invalid severity":                     {doc: "[watcher.checks.c]\nrepo = \"org/app\"\nplugin = \"http\"\nseverity = \"critical\"\n"},
		"invalid runner tag":                   {doc: "[watcher.checks.c]\nrepo = \"org/app\"\nplugin = \"http\"\nrunner_tags = [\"BAD TAG\"]\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSupervisorConfig(tc.doc)
			if err == nil {
				t.Fatalf("ParseSupervisorConfig accepted invalid config (%s)", name)
			}
			if tc.wantInErr != "" && !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantInErr)
			}
		})
	}
}

func quoteTOML(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

func TestDeploySupervisorWatcherExampleValid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "supervisor.watcher.example.toml"))
	if err != nil {
		t.Fatalf("read deploy/supervisor.watcher.example.toml: %v", err)
	}
	cfg, err := ParseSupervisorConfig(string(raw))
	if err != nil {
		t.Fatalf("ParseSupervisorConfig(deploy/supervisor.watcher.example.toml): %v", err)
	}
	if !cfg.AlertsFlow {
		t.Fatal("expected AlertsFlow=true")
	}
	if !cfg.Watcher.Enabled {
		t.Fatal("expected Watcher.Enabled=true")
	}
	if len(cfg.Watcher.Checks) == 0 {
		t.Fatal("expected at least one watcher check in supervisor example")
	}
}
