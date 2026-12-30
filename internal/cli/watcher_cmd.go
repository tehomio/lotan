// The `watcher` subcommand: standalone no-server execution (`lotan watcher run`),
// hub-connected gRPC runner daemon (`lotan watcher runner`), and operator verbs
// (`status`, `incidents`, `show`, `checks`, `runners`, `trigger`, `approve`,
// `reject`) over either lotan-server or a local SQLite v15 store (`--local`).
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/builtin"
	"github.com/tehomio/lotan/internal/watcher/extplugin"
)

const (
	watcherSubcommand = "watcher"

	watcherSchemaRunner    = "lotan.watcher.runner/v1"
	watcherSchemaStatus    = "lotan.watcher.status/v1"
	watcherSchemaIncidents = "lotan.watcher.incidents/v1"
	watcherSchemaShow      = "lotan.watcher.show/v1"
	watcherSchemaChecks    = "lotan.watcher.checks/v1"
	watcherSchemaRunners   = "lotan.watcher.runners/v1"
	watcherSchemaTrigger   = "lotan.watcher.trigger/v1"
	watcherSchemaApprove   = "lotan.watcher.approve/v1"
	watcherSchemaReject    = "lotan.watcher.reject/v1"

	watcherDefaultDB      = "watcher.sqlite"
	watcherDefaultLimit   = 100
	watcherMaxLimit       = 500
	watcherHTTPTimeout    = 20 * time.Second
	watcherDefaultTimeout = 45 * time.Second
)

func watcherUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `usage: %s watcher <subcommand> [flags]

subcommands:
  run       --config <path> [--db <path>] [--once] [--json]
  runner    --hub <url> --token-file <path> --config <path> [--repo <owner/repo>] [--tags a,b] [--max-concurrent N] [--json]
  status    [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--json]
  incidents [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--status S] [--active] [--roots] [--service S] [--limit N] [--json]
  show      <incident-id> [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--json]
  checks    [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--check NAME] [--limit N] [--json]
  runners   [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--json]
  trigger   <check-name> [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db> --config <path>] [--json]
  approve   <id> [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--config <path>] [--note TEXT] [--actor NAME] [--json]
  reject    <id> [--hub <url>] [--token-file <path>] [--hub-repo <id>] [--local <db>] [--note TEXT] [--actor NAME] [--json]
`, config.Program)
}

func runWatcherSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		return refuseUsage(stderr, "watcher needs a subcommand (run|runner|status|incidents|show|checks|runners|trigger|approve|reject)", watcherUsage)
	}
	if argv[0] == "-h" || argv[0] == "--help" {
		watcherUsage(stdout)
		return exitOK
	}
	verb, rest := argv[0], argv[1:]
	switch verb {
	case "run":
		return runWatcherRun(rest, opts, stdout, stderr)
	case "runner":
		return runWatcherRunner(rest, opts, stdout, stderr)
	case "status":
		return runWatcherStatus(rest, opts, stdout, stderr)
	case "incidents":
		return runWatcherIncidents(rest, opts, stdout, stderr)
	case "show":
		return runWatcherShow(rest, opts, stdout, stderr)
	case "checks":
		return runWatcherChecks(rest, opts, stdout, stderr)
	case "runners":
		return runWatcherRunners(rest, opts, stdout, stderr)
	case "trigger":
		return runWatcherTrigger(rest, opts, stdout, stderr)
	case "approve":
		return runWatcherDecide(rest, opts, true, stdout, stderr)
	case "reject":
		return runWatcherDecide(rest, opts, false, stdout, stderr)
	default:
		return refuseUsage(stderr, fmt.Sprintf("unknown watcher subcommand %q", verb), watcherUsage)
	}
}

// ---- watcher TOML config (standalone & runner) ----

type watcherFileConfig struct {
	Flows      *watcherFlowsTable              `toml:"flows"`
	Runner     *watcherRunnerTable             `toml:"runner"`
	Watcher    *watcherFileWatcherTable        `toml:"watcher"`
	Notifiers  map[string]watcherFileNotifier  `toml:"notifiers"`
	Secrets    map[string]watcher.SecretSource `toml:"secrets"`
	MCPServers map[string]watcherFileMCPServer `toml:"mcp_servers"`
}

type watcherFileMCPServer struct {
	Command  string   `toml:"command"`
	Args     []string `toml:"args"`
	EnvAllow []string `toml:"env_allow"`
	Timeout  string   `toml:"timeout"`
}

type watcherFlowsTable struct {
	Alerts *struct {
		Enabled *bool `toml:"enabled"`
	} `toml:"alerts"`
}

type watcherRunnerTable struct {
	Repo          string   `toml:"repo"`
	RepoKey       string   `toml:"repo_key"`
	Host          string   `toml:"host"`
	Tags          []string `toml:"tags"`
	MaxConcurrent int32    `toml:"max_concurrent"`
}

type watcherFileWatcherTable struct {
	Enabled                   *bool    `toml:"enabled"`
	DBPath                    string   `toml:"db_path"`
	Repo                      string   `toml:"repo"`
	DefaultCheckInterval      string   `toml:"default_check_interval"`
	JobTimeout                string   `toml:"job_timeout"`
	ChangeLookback            string   `toml:"change_lookback"`
	ChangeProviders           []string `toml:"change_providers"`
	IncidentRetentionDays     *int     `toml:"incident_retention_days"`
	CheckRetentionDays        *int     `toml:"check_retention_days"`
	NotificationRetentionDays *int     `toml:"notification_retention_days"`
	SilenceProvider           string   `toml:"silence_provider"`
	SelfMonitor               *struct {
		Enabled              *bool  `toml:"enabled"`
		RunnerOfflineAfter   string `toml:"runner_offline_after"`
		CheckStaleMultiplier *int   `toml:"check_stale_multiplier"`
	} `toml:"self_monitor"`
	Postmortem *struct {
		Enabled             *bool    `toml:"enabled"`
		OnSeverities        []string `toml:"on_severities"`
		RecurrenceThreshold *int     `toml:"recurrence_threshold"`
		RecurrenceWindow    string   `toml:"recurrence_window"`
		AutoFileBead        *bool    `toml:"auto_file_bead"`
		BeadLabels          []string `toml:"bead_labels"`
	} `toml:"postmortem"`
	Topology *struct {
		StormWindow string `toml:"storm_window"`
		Services    map[string]struct {
			DependsOn []string `toml:"depends_on"`
		} `toml:"services"`
	} `toml:"topology"`
	QuietHours *struct {
		Enabled          *bool    `toml:"enabled"`
		Timezone         string   `toml:"timezone"`
		Start            string   `toml:"start"`
		End              string   `toml:"end"`
		BypassSeverities []string `toml:"bypass_severities"`
		MorningDigest    *bool    `toml:"morning_digest"`
	} `toml:"quiet_hours"`
	Providers    map[string]watcherFileProvider    `toml:"providers"`
	Checks       map[string]watcherFileCheck       `toml:"checks"`
	Remediations map[string]watcherFileRemediation `toml:"remediations"`
}

type watcherFileProvider struct {
	Plugin       string         `toml:"plugin"`
	RunnerTags   []string       `toml:"runner_tags"`
	Endpoint     string         `toml:"endpoint"`
	SecretRef    string         `toml:"secret_ref"`
	SecretFile   string         `toml:"secret_file"`
	SecretEnv    string         `toml:"secret_env"`
	TagPrefix    string         `toml:"tag_prefix"`
	Timeout      string         `toml:"timeout"`
	BinaryPath   string         `toml:"binary_path"`
	Args         []string       `toml:"args"`
	EnvAllow     []string       `toml:"env_allow"`
	Server       string         `toml:"server"`
	DefaultTool  string         `toml:"default_tool"`
	AllowedTools []string       `toml:"allowed_tools"`
	Kubeconfig   string         `toml:"kubeconfig"`
	Params       map[string]any `toml:"params"`
}

type watcherFileCheck struct {
	Enabled          *bool          `toml:"enabled"`
	Repo             string         `toml:"repo"`
	Service          string         `toml:"service"`
	Plugin           string         `toml:"plugin"`
	Provider         string         `toml:"provider"`
	RunnerTags       []string       `toml:"runner_tags"`
	Interval         string         `toml:"interval"`
	Timeout          string         `toml:"timeout"`
	FailureThreshold *int           `toml:"failure_threshold"`
	Severity         string         `toml:"severity"`
	RunbookRef       string         `toml:"runbook_ref"`
	Remediation      string         `toml:"remediation"`
	Params           map[string]any `toml:"params"`
}

type watcherFileRemediation struct {
	Enabled                *bool               `toml:"enabled"`
	Repo                   string              `toml:"repo"`
	Plugin                 string              `toml:"plugin"`
	Provider               string              `toml:"provider"`
	Action                 string              `toml:"action"`
	RunnerTags             []string            `toml:"runner_tags"`
	RequireApproval        *bool               `toml:"require_approval"`
	Cooldown               string              `toml:"cooldown"`
	BackoffMultiplier      *int                `toml:"backoff_multiplier"`
	MaxAttemptsPerWindow   *int                `toml:"max_attempts_per_window"`
	AttemptWindow          string              `toml:"attempt_window"`
	CircuitBreakerDuration string              `toml:"circuit_breaker_duration"`
	Timeout                string              `toml:"timeout"`
	RunbookRef             string              `toml:"runbook_ref"`
	FixedParams            map[string]any      `toml:"fixed_params"`
	AllowedParams          watcher.ParamSchema `toml:"allowed_params"`
}

type watcherFileNotifier struct {
	Enabled        *bool    `toml:"enabled"`
	Plugin         string   `toml:"plugin"`
	WebhookURLFile string   `toml:"webhook_url_file"`
	WebhookURLEnv  string   `toml:"webhook_url_env"`
	Endpoint       string   `toml:"endpoint"`
	SecretFile     string   `toml:"secret_file"`
	SecretEnv      string   `toml:"secret_env"`
	HMACSecretFile string   `toml:"hmac_secret_file"`
	HMACSecretEnv  string   `toml:"hmac_secret_env"`
	HMACHeader     string   `toml:"hmac_header"`
	Events         []string `toml:"events"`
	MinSeverity    string   `toml:"min_severity"`
	Repos          []string `toml:"repos"`
	RepeatInterval string   `toml:"repeat_interval"`
	Timeout        string   `toml:"timeout"`
}

type loadedWatcherConfig struct {
	standalone watcher.StandaloneConfig
	runner     watcherRunnerTable
	dbPath     string
	registry   *watcher.Registry
	secrets    *watcher.DefaultSecretResolver
}

func loadWatcherConfig(path string) (*loadedWatcherConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var raw watcherFileConfig
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		keys := make([]string, 0, len(undec))
		for _, k := range undec {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		return nil, fmt.Errorf("unknown config key(s): %s", strings.Join(keys, ", "))
	}

	secretSources := make(map[string]watcher.SecretSource, len(raw.Secrets))
	for ref, src := range raw.Secrets {
		if err := src.Validate(); err != nil {
			return nil, fmt.Errorf("secrets.%s: %w", ref, err)
		}
		secretSources[ref] = src
	}

	mcpServers := make(map[string]extplugin.MCPServerConfig, len(raw.MCPServers))
	for name, srv := range raw.MCPServers {
		var timeout time.Duration
		if srv.Timeout != "" {
			d, err := parsePositiveDuration("mcp_servers."+name+".timeout", srv.Timeout)
			if err != nil {
				return nil, err
			}
			timeout = d
		}
		mcpServers[name] = extplugin.MCPServerConfig{
			Command:  srv.Command,
			Args:     srv.Args,
			EnvAllow: srv.EnvAllow,
			Timeout:  timeout,
		}
	}
	mcpCaller, err := extplugin.NewStdioMCPCaller(mcpServers)
	if err != nil {
		return nil, err
	}
	mcpAllowedTools := make(map[string]map[string]struct{})

	sc := watcher.StandaloneConfig{
		HubRepoID:            watcher.DefaultStandaloneRepoID,
		DefaultCheckInterval: 5 * time.Minute,
		JobTimeout:           watcherDefaultTimeout,
		Providers:            make(map[string]watcher.StandaloneProviderConfig),
		Checks:               make(map[string]watcher.StandaloneCheckConfig),
		Remediations:         make(map[string]watcher.StandaloneRemediationConfig),
		Notifiers:            make(map[string]watcher.StandaloneNotifierConfig),
	}

	reg := watcher.NewRegistry()
	httpClient := netutil.NewHTTPClient(watcherDefaultTimeout, false)
	for _, p := range []watcher.Plugin{
		builtin.NewHTTPPlugin(httpClient),
		builtin.NewPromQLPlugin(httpClient),
		builtin.NewLokiPlugin(httpClient),
		builtin.NewAlertmanagerPlugin(httpClient),
		builtin.NewK8sPlugin(builtin.K8sConfig{}),
		builtin.NewDiscordNotifier(httpClient),
		builtin.NewSlackNotifier(httpClient),
		builtin.NewWebhookNotifier(httpClient),
	} {
		if err := reg.Register(p); err != nil {
			return nil, fmt.Errorf("register built-in plugin %s: %w", p.Name(), err)
		}
	}

	var dbPath string
	if raw.Watcher != nil {
		w := raw.Watcher
		dbPath = strings.TrimSpace(w.DBPath)
		if strings.TrimSpace(w.Repo) != "" {
			sc.HubRepoID = strings.TrimSpace(w.Repo)
		}
		if w.DefaultCheckInterval != "" {
			d, err := parsePositiveDuration("watcher.default_check_interval", w.DefaultCheckInterval)
			if err != nil {
				return nil, err
			}
			sc.DefaultCheckInterval = d
		}
		if w.JobTimeout != "" {
			d, err := parsePositiveDuration("watcher.job_timeout", w.JobTimeout)
			if err != nil {
				return nil, err
			}
			sc.JobTimeout = d
		}
		sc.SilenceProvider = strings.TrimSpace(w.SilenceProvider)

		if w.Topology != nil {
			if w.Topology.StormWindow != "" {
				d, err := parsePositiveDuration("watcher.topology.storm_window", w.Topology.StormWindow)
				if err != nil {
					return nil, err
				}
				sc.Topology.StormWindow = d
			}
			sc.Topology.Services = make(map[string][]string, len(w.Topology.Services))
			for svc, entry := range w.Topology.Services {
				sc.Topology.Services[svc] = slices.Clone(entry.DependsOn)
			}
			if err := validateAcyclicTopology(sc.Topology.Services); err != nil {
				return nil, err
			}
		}

		if w.QuietHours != nil {
			qh := w.QuietHours
			if qh.Enabled != nil {
				sc.QuietHours.Enabled = *qh.Enabled
			}
			sc.QuietHours.Timezone = strings.TrimSpace(qh.Timezone)
			if sc.QuietHours.Timezone == "" {
				sc.QuietHours.Timezone = "UTC"
			}
			if _, err := time.LoadLocation(sc.QuietHours.Timezone); err != nil {
				return nil, fmt.Errorf("watcher.quiet_hours.timezone %q: %w", sc.QuietHours.Timezone, err)
			}
			sc.QuietHours.Start = strings.TrimSpace(qh.Start)
			sc.QuietHours.End = strings.TrimSpace(qh.End)
			if sc.QuietHours.Enabled {
				if err := validateHHMM("watcher.quiet_hours.start", sc.QuietHours.Start); err != nil {
					return nil, err
				}
				if err := validateHHMM("watcher.quiet_hours.end", sc.QuietHours.End); err != nil {
					return nil, err
				}
			}
			for _, s := range qh.BypassSeverities {
				sev, err := parseWatcherSeverity("watcher.quiet_hours.bypass_severities", s)
				if err != nil {
					return nil, err
				}
				sc.QuietHours.BypassSeverities = append(sc.QuietHours.BypassSeverities, sev)
			}
			if qh.MorningDigest != nil {
				sc.QuietHours.MorningDigest = *qh.MorningDigest
			}
		}

		for name, p := range w.Providers {
			if p.SecretFile != "" && p.SecretEnv != "" {
				return nil, fmt.Errorf("watcher.providers.%s: cannot set both secret_file and secret_env", name)
			}
			var timeout time.Duration
			if p.Timeout != "" {
				d, err := parsePositiveDuration("watcher.providers."+name+".timeout", p.Timeout)
				if err != nil {
					return nil, err
				}
				timeout = d
			}
			secretRef := strings.TrimSpace(p.SecretRef)
			if secretRef == "" && (p.SecretFile != "" || p.SecretEnv != "") {
				secretRef = "provider:" + name
				secretSources[secretRef] = watcher.SecretSource{File: p.SecretFile, Env: p.SecretEnv}
			}
			sc.Providers[name] = watcher.StandaloneProviderConfig{
				Plugin:    strings.TrimSpace(p.Plugin),
				Endpoint:  strings.TrimSpace(p.Endpoint),
				SecretRef: secretRef,
				TagPrefix: p.TagPrefix,
				Timeout:   timeout,
				Params:    p.Params,
			}

			switch strings.TrimSpace(p.Plugin) {
			case "external-http":
				ep, err := extplugin.NewHTTPPlugin(extplugin.HTTPConfig{
					Name:       name,
					Endpoint:   p.Endpoint,
					SecretFile: p.SecretFile,
					SecretEnv:  p.SecretEnv,
					SecretRef:  p.SecretRef,
					Timeout:    timeout,
				})
				if err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
				if err := reg.Register(ep); err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
			case "external-exec":
				binPath := strings.TrimSpace(p.BinaryPath)
				if binPath == "" {
					if v, ok := p.Params["binary_path"].(string); ok {
						binPath = strings.TrimSpace(v)
					}
				}
				args := p.Args
				if len(args) == 0 {
					args = anyToStrings(p.Params["args"])
				}
				envAllow := p.EnvAllow
				if len(envAllow) == 0 {
					envAllow = anyToStrings(p.Params["env_allow"])
				}
				ep, err := extplugin.NewExecPlugin(extplugin.ExecConfig{
					Name:       name,
					BinaryPath: binPath,
					Args:       args,
					EnvAllow:   envAllow,
					Timeout:    timeout,
				})
				if err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
				if err := reg.Register(ep); err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
			case "external-mcp":
				server := strings.TrimSpace(p.Server)
				if server == "" {
					if v, ok := p.Params["server"].(string); ok {
						server = strings.TrimSpace(v)
					}
				}
				if server == "" {
					return nil, fmt.Errorf("watcher.providers.%s: server is required for external-mcp", name)
				}
				if !mcpCaller.HasServer(server) {
					return nil, fmt.Errorf("watcher.providers.%s: unknown mcp server %q (define [mcp_servers.%s])", name, server, server)
				}
				defaultTool := strings.TrimSpace(p.DefaultTool)
				if defaultTool == "" {
					if v, ok := p.Params["default_tool"].(string); ok {
						defaultTool = strings.TrimSpace(v)
					}
				}
				allowedTools := p.AllowedTools
				if len(allowedTools) == 0 {
					allowedTools = anyToStrings(p.Params["allowed_tools"])
				}
				ep, err := extplugin.NewMCPPlugin(extplugin.MCPConfig{
					Name:         name,
					Server:       server,
					DefaultTool:  defaultTool,
					AllowedTools: allowedTools,
					Caller:       mcpCaller,
				})
				if err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
				if err := reg.Register(ep); err != nil {
					return nil, fmt.Errorf("watcher.providers.%s: %w", name, err)
				}
				allowSet := make(map[string]struct{}, len(allowedTools)+1)
				for _, t := range allowedTools {
					if t = strings.TrimSpace(t); t != "" {
						allowSet[t] = struct{}{}
					}
				}
				if len(allowSet) == 0 && defaultTool != "" {
					allowSet[defaultTool] = struct{}{}
				}
				mcpAllowedTools[name] = allowSet
			}
		}

		for name, chk := range w.Checks {
			enabled := true
			if chk.Enabled != nil {
				enabled = *chk.Enabled
			}
			var interval, timeout time.Duration
			if chk.Interval != "" {
				d, err := parsePositiveDuration("watcher.checks."+name+".interval", chk.Interval)
				if err != nil {
					return nil, err
				}
				interval = d
			}
			if chk.Timeout != "" {
				d, err := parsePositiveDuration("watcher.checks."+name+".timeout", chk.Timeout)
				if err != nil {
					return nil, err
				}
				timeout = d
			}
			ft := 1
			if chk.FailureThreshold != nil {
				if *chk.FailureThreshold < 1 {
					return nil, fmt.Errorf("watcher.checks.%s.failure_threshold must be >= 1", name)
				}
				ft = *chk.FailureThreshold
			}
			sev := watcher.SeveritySev3
			if chk.Severity != "" {
				parsed, err := parseWatcherSeverity("watcher.checks."+name+".severity", chk.Severity)
				if err != nil {
					return nil, err
				}
				sev = parsed
			}
			sc.Checks[name] = watcher.StandaloneCheckConfig{
				Enabled:          enabled,
				Repo:             strings.TrimSpace(chk.Repo),
				Service:          strings.TrimSpace(chk.Service),
				Plugin:           strings.TrimSpace(chk.Plugin),
				Provider:         strings.TrimSpace(chk.Provider),
				Interval:         interval,
				Timeout:          timeout,
				FailureThreshold: ft,
				Severity:         sev,
				RunbookRef:       strings.TrimSpace(chk.RunbookRef),
				Remediation:      strings.TrimSpace(chk.Remediation),
				Params:           chk.Params,
			}
		}

		for name, rem := range w.Remediations {
			enabled := true
			if rem.Enabled != nil {
				enabled = *rem.Enabled
			}
			// Default require_approval = true per spec.
			reqApproval := true
			if rem.RequireApproval != nil {
				reqApproval = *rem.RequireApproval
			}
			if err := rem.AllowedParams.ValidateSchema(); err != nil {
				return nil, fmt.Errorf("watcher.remediations.%s.allowed_params: %w", name, err)
			}
			var cooldown, window, cbDur, timeout time.Duration
			if rem.Cooldown != "" {
				d, err := parsePositiveDuration("watcher.remediations."+name+".cooldown", rem.Cooldown)
				if err != nil {
					return nil, err
				}
				cooldown = d
			}
			if rem.AttemptWindow != "" {
				d, err := parsePositiveDuration("watcher.remediations."+name+".attempt_window", rem.AttemptWindow)
				if err != nil {
					return nil, err
				}
				window = d
			}
			if rem.CircuitBreakerDuration != "" {
				d, err := parsePositiveDuration("watcher.remediations."+name+".circuit_breaker_duration", rem.CircuitBreakerDuration)
				if err != nil {
					return nil, err
				}
				cbDur = d
			}
			if rem.Timeout != "" {
				d, err := parsePositiveDuration("watcher.remediations."+name+".timeout", rem.Timeout)
				if err != nil {
					return nil, err
				}
				timeout = d
			}
			backoffMult := 2
			if rem.BackoffMultiplier != nil {
				backoffMult = *rem.BackoffMultiplier
			}
			maxAttempts := 2
			if rem.MaxAttemptsPerWindow != nil {
				maxAttempts = *rem.MaxAttemptsPerWindow
			}
			sc.Remediations[name] = watcher.StandaloneRemediationConfig{
				Enabled:                enabled,
				Repo:                   strings.TrimSpace(rem.Repo),
				Plugin:                 strings.TrimSpace(rem.Plugin),
				Provider:               strings.TrimSpace(rem.Provider),
				Action:                 strings.TrimSpace(rem.Action),
				RequireApproval:        reqApproval,
				Cooldown:               cooldown,
				BackoffMultiplier:      backoffMult,
				MaxAttemptsPerWindow:   maxAttempts,
				AttemptWindow:          window,
				CircuitBreakerDuration: cbDur,
				Timeout:                timeout,
				RunbookRef:             strings.TrimSpace(rem.RunbookRef),
				FixedParams:            rem.FixedParams,
				AllowedParams:          rem.AllowedParams,
			}
		}

		for name, chk := range sc.Checks {
			if chk.Provider != "" {
				if _, ok := sc.Providers[chk.Provider]; !ok {
					return nil, fmt.Errorf("watcher.checks.%s: undefined provider %q", name, chk.Provider)
				}
			}
			if chk.Remediation != "" {
				if _, ok := sc.Remediations[chk.Remediation]; !ok {
					return nil, fmt.Errorf("watcher.checks.%s: undefined remediation %q", name, chk.Remediation)
				}
			}
			pluginName := chk.Plugin
			if chk.Provider != "" {
				if pluginName == "" {
					pluginName = sc.Providers[chk.Provider].Plugin
				}
				if _, exists := reg.Probe(chk.Provider); exists {
					pluginName = chk.Provider
				}
			}
			if pluginName == "" {
				return nil, fmt.Errorf("watcher.checks.%s: plugin or provider is required", name)
			}
			if _, ok := reg.Probe(pluginName); !ok {
				return nil, fmt.Errorf("watcher.checks.%s: probe plugin %q is not registered", name, pluginName)
			}
			if allowSet, isMCP := mcpAllowedTools[chk.Provider]; isMCP {
				if rawTool, ok := chk.Params["tool"].(string); ok && strings.TrimSpace(rawTool) != "" {
					tool := strings.TrimSpace(rawTool)
					if _, allowed := allowSet[tool]; !allowed {
						return nil, fmt.Errorf("watcher.checks.%s: tool %q is not in provider %q allowed_tools", name, tool, chk.Provider)
					}
				}
			}
		}

		for name, rem := range sc.Remediations {
			if rem.Provider != "" {
				if _, ok := sc.Providers[rem.Provider]; !ok {
					return nil, fmt.Errorf("watcher.remediations.%s: undefined provider %q", name, rem.Provider)
				}
			}
			pluginName := rem.Plugin
			if rem.Provider != "" {
				if pluginName == "" {
					pluginName = sc.Providers[rem.Provider].Plugin
				}
				if _, exists := reg.Remediation(rem.Provider); exists {
					pluginName = rem.Provider
				}
			}
			if pluginName == "" {
				return nil, fmt.Errorf("watcher.remediations.%s: plugin or provider is required", name)
			}
			if _, ok := reg.Remediation(pluginName); !ok {
				return nil, fmt.Errorf("watcher.remediations.%s: remediation plugin %q is not registered", name, pluginName)
			}
			if allowSet, isMCP := mcpAllowedTools[rem.Provider]; isMCP {
				if rawTool, ok := rem.FixedParams["tool"].(string); ok && strings.TrimSpace(rawTool) != "" {
					tool := strings.TrimSpace(rawTool)
					if _, allowed := allowSet[tool]; !allowed {
						return nil, fmt.Errorf("watcher.remediations.%s: tool %q is not in provider %q allowed_tools", name, tool, rem.Provider)
					}
				}
			}
		}
	}

	for name, n := range raw.Notifiers {
		if n.WebhookURLFile != "" && n.WebhookURLEnv != "" {
			return nil, fmt.Errorf("notifiers.%s: cannot set both webhook_url_file and webhook_url_env", name)
		}
		if n.SecretFile != "" && n.SecretEnv != "" {
			return nil, fmt.Errorf("notifiers.%s: cannot set both secret_file and secret_env", name)
		}
		if n.HMACSecretFile != "" && n.HMACSecretEnv != "" {
			return nil, fmt.Errorf("notifiers.%s: cannot set both hmac_secret_file and hmac_secret_env", name)
		}
		enabled := true
		if n.Enabled != nil {
			enabled = *n.Enabled
		}
		var repeat, timeout time.Duration
		if n.RepeatInterval != "" {
			d, err := parsePositiveDuration("notifiers."+name+".repeat_interval", n.RepeatInterval)
			if err != nil {
				return nil, err
			}
			repeat = d
		}
		if n.Timeout != "" {
			d, err := parsePositiveDuration("notifiers."+name+".timeout", n.Timeout)
			if err != nil {
				return nil, err
			}
			timeout = d
		}
		minSev := watcher.SeveritySev3
		if n.MinSeverity != "" {
			parsed, err := parseWatcherSeverity("notifiers."+name+".min_severity", n.MinSeverity)
			if err != nil {
				return nil, err
			}
			minSev = parsed
		}
		sc.Notifiers[name] = watcher.StandaloneNotifierConfig{
			Enabled:        enabled,
			Plugin:         strings.TrimSpace(n.Plugin),
			WebhookURLFile: strings.TrimSpace(n.WebhookURLFile),
			WebhookURLEnv:  strings.TrimSpace(n.WebhookURLEnv),
			Endpoint:       strings.TrimSpace(n.Endpoint),
			SecretFile:     strings.TrimSpace(n.SecretFile),
			SecretEnv:      strings.TrimSpace(n.SecretEnv),
			HMACSecretFile: strings.TrimSpace(n.HMACSecretFile),
			HMACSecretEnv:  strings.TrimSpace(n.HMACSecretEnv),
			HMACHeader:     strings.TrimSpace(n.HMACHeader),
			Events:         n.Events,
			MinSeverity:    minSev,
			RepeatInterval: repeat,
			Timeout:        timeout,
		}
	}

	resolver, err := watcher.NewSecretResolver(secretSources)
	if err != nil {
		return nil, err
	}

	var runnerCfg watcherRunnerTable
	if raw.Runner != nil {
		runnerCfg = *raw.Runner
	}

	return &loadedWatcherConfig{
		standalone: sc,
		runner:     runnerCfg,
		dbPath:     dbPath,
		registry:   reg,
		secrets:    resolver,
	}, nil
}

func parsePositiveDuration(key, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration (got %q)", key, raw)
	}
	return d, nil
}

func validateHHMM(key, raw string) error {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return fmt.Errorf("%s must be HH:MM (got %q)", key, raw)
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil || h < 0 || h > 23 {
		return fmt.Errorf("%s hour must be 00..23 (got %q)", key, raw)
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil || m < 0 || m > 59 {
		return fmt.Errorf("%s minute must be 00..59 (got %q)", key, raw)
	}
	return nil
}

func parseWatcherSeverity(key, raw string) (watcher.Severity, error) {
	switch watcher.Severity(strings.ToLower(strings.TrimSpace(raw))) {
	case watcher.SeverityInfo:
		return watcher.SeverityInfo, nil
	case watcher.SeveritySev3:
		return watcher.SeveritySev3, nil
	case watcher.SeveritySev2:
		return watcher.SeveritySev2, nil
	case watcher.SeveritySev1:
		return watcher.SeveritySev1, nil
	default:
		return "", fmt.Errorf("%s must be info|sev3|sev2|sev1 (got %q)", key, raw)
	}
}

func validateAcyclicTopology(graph map[string][]string) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(graph))
	var dfs func(node string) error
	dfs = func(node string) error {
		state[node] = visiting
		for _, dep := range graph[node] {
			if state[dep] == visiting {
				return fmt.Errorf("watcher.topology has a dependency cycle involving %q and %q", node, dep)
			}
			if state[dep] == unvisited {
				if err := dfs(dep); err != nil {
					return err
				}
			}
		}
		state[node] = visited
		return nil
	}
	for node := range graph {
		if state[node] == unvisited {
			if err := dfs(node); err != nil {
				return err
			}
		}
	}
	return nil
}

func anyToStrings(v any) []string {
	switch xs := v.(type) {
	case []string:
		return xs
	case []any:
		out := make([]string, 0, len(xs))
		for _, x := range xs {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// ---- subcommand: run (standalone SQLite) ----

func runWatcherRun(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher run", pflag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to watcher TOML config (required)")
	dbPath := fs.String("db", "", "path to local SQLite database (default watcher.sqlite)")
	once := fs.Bool("once", false, "run one patrol cycle and exit")
	jsonFlag := fs.Bool("json", false, "emit lotan.watcher.run/v1 JSON")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher run takes no positional arguments", watcherUsage)
	}
	if strings.TrimSpace(*cfgPath) == "" {
		return refuseUsage(stderr, "watcher run requires --config <path>", watcherUsage)
	}

	loaded, err := loadWatcherConfig(*cfgPath)
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher run: %v\n", config.Program, err)
		return exitUsage
	}

	db := strings.TrimSpace(*dbPath)
	if db == "" {
		db = loaded.dbPath
	}
	if db == "" {
		db = watcherDefaultDB
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: db})
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher run: open sqlite %q: %v\n", config.Program, db, err)
		return exitHubRefused
	}
	defer func() { _ = st.Close() }()

	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store:   st,
		Reg:     loaded.registry,
		Secrets: loaded.secrets,
		Config:  loaded.standalone,
	})
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher run: %v\n", config.Program, err)
		return exitUsage
	}

	asJSON := opts.json || *jsonFlag
	emitReport := func(rep watcher.StandaloneRunReport) {
		text := fmt.Sprintf("watcher run (%s): checks=%d opened=%d updated=%d resolved=%d pending_approvals=%d",
			rep.HubRepoID, rep.ChecksRun, rep.IncidentsOpened, rep.IncidentsUpdated, rep.Resolved, rep.PendingApprovals)
		emitTo(stdout, stderr, rep, term.ScrubTerminalText(text), asJSON)
	}

	if *once {
		rep, err := eng.RunOnce(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher run: %v\n", config.Program, err)
			return exitHubRefused
		}
		emitReport(rep)
		return exitOK
	}

	if err := eng.RunLoop(ctx, loaded.standalone.DefaultCheckInterval, emitReport); err != nil {
		scrubbedPrintf(stderr, "%s: watcher run: %v\n", config.Program, err)
		return exitHubRefused
	}
	return exitOK
}

// ---- subcommand: runner (gRPC WatchJob daemon) ----

func runWatcherRunner(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher runner", pflag.ContinueOnError)
	hubAddr := fs.String("hub", "", "hub gRPC address (required)")
	tokenFile := fs.String("token-file", "", "path to RoleWorker bearer token file (required)")
	cfgPath := fs.String("config", "", "path to runner TOML config (required)")
	repoFlag := fs.String("repo", "", "repository name (owner/repo); overrides [runner].repo")
	tagsFlag := fs.String("tags", "", "comma-separated runner tags; overrides [runner].tags")
	maxConc := fs.Int32("max-concurrent", 0, "maximum concurrent WatchJobs (1..64)")
	jsonFlag := fs.Bool("json", false, "emit lotan.watcher.runner/v1 JSON status")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher runner takes no positional arguments", watcherUsage)
	}
	if strings.TrimSpace(*hubAddr) == "" {
		return refuseUsage(stderr, "watcher runner requires --hub <url>", watcherUsage)
	}
	if strings.TrimSpace(*tokenFile) == "" {
		return refuseUsage(stderr, "watcher runner requires --token-file <path>", watcherUsage)
	}
	if strings.TrimSpace(*cfgPath) == "" {
		return refuseUsage(stderr, "watcher runner requires --config <path>", watcherUsage)
	}

	loaded, err := loadWatcherConfig(*cfgPath)
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher runner: %v\n", config.Program, err)
		return exitUsage
	}

	// Verify token file is readable before starting the loop.
	if _, err := watcher.ResolveFile(context.Background(), *tokenFile); err != nil {
		scrubbedPrintf(stderr, "%s: watcher runner: token file: %v\n", config.Program, err)
		return exitUsage
	}

	repoName := strings.TrimSpace(*repoFlag)
	if repoName == "" {
		repoName = strings.TrimSpace(loaded.runner.Repo)
	}
	if repoName == "" && loaded.standalone.HubRepoID != watcher.DefaultStandaloneRepoID {
		repoName = loaded.standalone.HubRepoID
	}
	if repoName == "" {
		return refuseUsage(stderr, "watcher runner requires --repo or [runner].repo in config", watcherUsage)
	}

	tags := loaded.runner.Tags
	if strings.TrimSpace(*tagsFlag) != "" {
		tags = nil
		for _, t := range strings.Split(*tagsFlag, ",") {
			t = strings.TrimSpace(t)
			if t != "" {
				tags = append(tags, t)
			}
		}
	}
	mc := loaded.runner.MaxConcurrent
	if *maxConc > 0 {
		mc = *maxConc
	}

	asJSON := opts.json || *jsonFlag
	tf := *tokenFile
	client, err := watcher.NewRunnerClient(watcher.RunnerClientOptions{
		Address:       *hubAddr,
		RepoName:      repoName,
		RepoKey:       loaded.runner.RepoKey,
		Host:          loaded.runner.Host,
		Tags:          tags,
		MaxConcurrent: mc,
		Registry:      loaded.registry,
		Secrets:       loaded.secrets,
		Token: func() string {
			t, err := watcher.ResolveFile(context.Background(), tf)
			if err != nil {
				return ""
			}
			return t
		},
		Log: slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		OnConnected: func(clientID, sessionID string) {
			doc := struct {
				Schema    string   `json:"schema"`
				Status    string   `json:"status"`
				ClientID  string   `json:"client_id"`
				SessionID string   `json:"session_id"`
				RepoName  string   `json:"repo_name"`
				Plugins   []string `json:"plugins"`
				Tags      []string `json:"tags"`
			}{
				Schema:    watcherSchemaRunner,
				Status:    "connected",
				ClientID:  clientID,
				SessionID: sessionID,
				RepoName:  repoName,
				Plugins:   loaded.registry.PluginNames(),
				Tags:      tags,
			}
			text := fmt.Sprintf("watcher runner connected: client=%s repo=%s plugins=%d tags=%v",
				clientID, repoName, len(doc.Plugins), tags)
			emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), asJSON)
		},
	})
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher runner: %v\n", config.Program, err)
		return exitUsage
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := client.Run(ctx); err != nil {
		scrubbedPrintf(stderr, "%s: watcher runner: %v\n", config.Program, err)
		return exitHubRefused
	}
	return exitOK
}

// ---- shared operator target resolution (hub vs --local) ----

type watcherTarget struct {
	localDB   string
	hub       *hubAPIClient
	hubRepoID string
	asJSON    bool
	stdout    io.Writer
	stderr    io.Writer
}

func (t *watcherTarget) isLocal() bool { return t.localDB != "" }

func (t *watcherTarget) openLocalStore(ctx context.Context) (hubstore.Store, error) {
	return hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverSQLite, DSN: t.localDB})
}

func (t *watcherTarget) callHub(method, path string, body any) ([]byte, int) {
	ctx, cancel := context.WithTimeout(context.Background(), watcherHTTPTimeout)
	defer cancel()
	raw, err := t.hub.call(ctx, serverAction{method: method, path: path, body: body})
	var refused *hubActionError
	if errors.As(err, &refused) {
		if t.asJSON {
			printCompactJSON(t.stdout, refused.body)
		}
		scrubbedPrintf(t.stderr, "%s: watcher: %v\n", config.Program, err)
		return nil, exitHubRefused
	}
	if err != nil {
		scrubbedPrintf(t.stderr, "%s: watcher: %v\n", config.Program, err)
		return nil, exitHubRefused
	}
	return raw, exitOK
}

type watcherCommonFlags struct {
	hubAddr   string
	tokenFile string
	hubRepo   string
	localDB   string
	jsonFlag  bool
}

func bindWatcherCommonFlags(fs *pflag.FlagSet, f *watcherCommonFlags) {
	fs.StringVar(&f.hubAddr, "hub", "", "hub HTTP URL or host:port")
	fs.StringVar(&f.tokenFile, "token-file", "", "path to hub bearer token file")
	fs.StringVar(&f.hubRepo, "hub-repo", "", "hub repository ID")
	fs.StringVar(&f.localDB, "local", "", "path to local standalone SQLite database")
	fs.BoolVar(&f.jsonFlag, "json", false, "emit versioned lotan.watcher.*/v1 JSON")
}

func resolveWatcherTarget(f watcherCommonFlags, opts options, needRepo bool, stdout, stderr io.Writer) (*watcherTarget, int) {
	asJSON := opts.json || f.jsonFlag
	t := &watcherTarget{
		localDB: strings.TrimSpace(f.localDB),
		asJSON:  asJSON,
		stdout:  stdout,
		stderr:  stderr,
	}
	if t.localDB != "" {
		return t, exitOK
	}

	cfg, cfgErr := buildConfig(opts)
	var server config.Server
	if cfgErr == nil {
		server = serverFor(cfg)
	} else if home, err := os.UserHomeDir(); err == nil {
		if s, serr := config.LoadServer(home); serr == nil {
			server = s
		}
	}

	addr := strings.TrimSpace(f.hubAddr)
	if addr == "" {
		addr = server.Address
	}
	if addr == "" {
		scrubbedPrintf(stderr, "%s: watcher: no hub configured; pass --hub <url> or --local <db>\n", config.Program)
		return nil, exitUsage
	}
	base, err := normalizeWatcherHubURL(addr)
	if err != nil {
		scrubbedPrintf(stderr, "%s: watcher: %v\n", config.Program, err)
		return nil, exitUsage
	}

	var token string
	if strings.TrimSpace(f.tokenFile) != "" {
		token, err = watcher.ResolveFile(context.Background(), f.tokenFile)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher: token file: %v\n", config.Program, err)
			return nil, exitHubRefused
		}
	} else {
		token, err = readHubToken(hubAdminTokenFile(server, ""))
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher: hub token: %v\n", config.Program, err)
			return nil, exitHubRefused
		}
	}

	t.hub = &hubAPIClient{
		base:  base,
		token: func() string { return token },
		http:  netutil.NewHTTPClient(watcherHTTPTimeout, true),
	}

	t.hubRepoID = strings.TrimSpace(f.hubRepo)
	if needRepo && t.hubRepoID == "" {
		if cfgErr == nil {
			if id, idErr := hubRepoIDFor(cfg); idErr == nil {
				t.hubRepoID = id
			}
		}
		if t.hubRepoID == "" {
			scrubbedPrintf(stderr, "%s: watcher: --hub-repo is required\n", config.Program)
			return nil, exitUsage
		}
	}
	return t, exitOK
}

func normalizeWatcherHubURL(addr string) (string, error) {
	s := strings.TrimRight(strings.TrimSpace(addr), "/")
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if _, err := url.Parse(s); err != nil {
			return "", fmt.Errorf("invalid hub url %q: %w", addr, err)
		}
		return s, nil
	}
	return supervisorHubURL(s)
}

// ---- subcommand: status ----

func runWatcherStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher status", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher status takes no positional arguments", watcherUsage)
	}
	t, code := resolveWatcherTarget(cf, opts, true, stdout, stderr)
	if code != exitOK {
		return code
	}

	type statusDoc struct {
		Schema           string `json:"schema"`
		Target           string `json:"target"`
		HubRepoID        string `json:"hub_repo_id,omitempty"`
		ActiveIncidents  int    `json:"active_incidents"`
		ChecksTotal      int    `json:"checks_total"`
		ChecksFailing    int    `json:"checks_failing"`
		PendingApprovals int    `json:"pending_approvals"`
		RunnersConnected int    `json:"runners_connected"`
	}

	if t.isLocal() {
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher status: %v\n", config.Program, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()

		repoID := strings.TrimSpace(cf.hubRepo)
		active, err := st.ListIncidents(ctx, hubstore.IncidentFilter{HubRepoID: repoID, ActiveOnly: true, Limit: watcherMaxLimit})
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher status: %v\n", config.Program, err)
			return exitHubRefused
		}
		pending, err := st.ListIncidentActions(ctx, hubstore.IncidentActionFilter{HubRepoID: repoID, Status: "pending_approval", Limit: watcherMaxLimit})
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher status: %v\n", config.Program, err)
			return exitHubRefused
		}
		checks, err := st.LatestIncidentChecks(ctx, repoID)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher status: %v\n", config.Program, err)
			return exitHubRefused
		}
		failing := 0
		for _, c := range checks {
			if c.Status != "ok" && c.Status != "suppressed" {
				failing++
			}
		}
		doc := statusDoc{
			Schema:           watcherSchemaStatus,
			Target:           "local",
			HubRepoID:        repoID,
			ActiveIncidents:  len(active),
			ChecksTotal:      len(checks),
			ChecksFailing:    failing,
			PendingApprovals: len(pending),
		}
		text := fmt.Sprintf("watcher status (local): active_incidents=%d checks=%d (failing=%d) pending_approvals=%d",
			doc.ActiveIncidents, doc.ChecksTotal, doc.ChecksFailing, doc.PendingApprovals)
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), t.asJSON)
		return exitOK
	}

	incRaw, code := t.callHub(http.MethodGet, repoPath(t.hubRepoID, "incidents")+"?active=1", nil)
	if code != exitOK {
		return code
	}
	chkRaw, code := t.callHub(http.MethodGet, repoPath(t.hubRepoID, "watcher", "checks"), nil)
	if code != exitOK {
		return code
	}
	runRaw, code := t.callHub(http.MethodGet, "/api/v1/watcher/runners", nil)
	if code != exitOK {
		return code
	}
	var incReply struct {
		Incidents []struct {
			Status string `json:"status"`
		} `json:"incidents"`
	}
	var chkReply struct {
		Checks []struct {
			Status string `json:"status"`
		} `json:"checks"`
	}
	var runReply struct {
		Runners []json.RawMessage `json:"runners"`
	}
	if err := json.Unmarshal(incRaw, &incReply); err != nil {
		return hubUnreadable("watcher status", stderr)
	}
	if err := json.Unmarshal(chkRaw, &chkReply); err != nil {
		return hubUnreadable("watcher status", stderr)
	}
	if err := json.Unmarshal(runRaw, &runReply); err != nil {
		return hubUnreadable("watcher status", stderr)
	}
	failing := 0
	for _, c := range chkReply.Checks {
		if c.Status != "ok" && c.Status != "suppressed" {
			failing++
		}
	}
	pending := 0
	for _, in := range incReply.Incidents {
		if in.Status == "awaiting_approval" {
			pending++
		}
	}
	doc := statusDoc{
		Schema:           watcherSchemaStatus,
		Target:           "hub",
		HubRepoID:        t.hubRepoID,
		ActiveIncidents:  len(incReply.Incidents),
		ChecksTotal:      len(chkReply.Checks),
		ChecksFailing:    failing,
		PendingApprovals: pending,
		RunnersConnected: len(runReply.Runners),
	}
	text := fmt.Sprintf("watcher status (hub %s): active_incidents=%d checks=%d (failing=%d) pending_approvals=%d runners=%d",
		doc.HubRepoID, doc.ActiveIncidents, doc.ChecksTotal, doc.ChecksFailing, doc.PendingApprovals, doc.RunnersConnected)
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), t.asJSON)
	return exitOK
}

// ---- subcommand: incidents ----

func watcherFormatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func watcherRawJSON(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

type watcherIncidentDoc struct {
	IncidentID          string          `json:"incidentId"`
	HubRepoID           string          `json:"hubRepoId"`
	Fingerprint         string          `json:"fingerprint"`
	ParentIncidentID    string          `json:"parentIncidentId,omitempty"`
	Source              string          `json:"source"`
	SourceKind          string          `json:"sourceKind"`
	Service             string          `json:"service"`
	CheckName           string          `json:"checkName"`
	Severity            string          `json:"severity"`
	Status              string          `json:"status"`
	Title               string          `json:"title"`
	Summary             string          `json:"summary"`
	Diagnosis           string          `json:"diagnosis,omitempty"`
	RunbookRef          string          `json:"runbookRef,omitempty"`
	BeadID              string          `json:"beadId,omitempty"`
	PostmortemBeadID    string          `json:"postmortemBeadId,omitempty"`
	ApprovalID          string          `json:"approvalId,omitempty"`
	OccurrenceCount     int             `json:"occurrenceCount"`
	ResolvedCount       int             `json:"resolvedCount"`
	RemediationAttempts int             `json:"remediationAttempts"`
	CircuitOpenUntil    string          `json:"circuitOpenUntil,omitempty"`
	SuppressedBy        string          `json:"suppressedBy,omitempty"`
	FirstSeenAt         string          `json:"firstSeenAt"`
	LastSeenAt          string          `json:"lastSeenAt"`
	ResolvedAt          string          `json:"resolvedAt,omitempty"`
	UpdatedAt           string          `json:"updatedAt"`
	Evidence            json.RawMessage `json:"evidence,omitempty"`
}

func incidentDocFromStore(in hubstore.Incident, withEvidence bool) watcherIncidentDoc {
	d := watcherIncidentDoc{
		IncidentID:          in.IncidentID,
		HubRepoID:           in.HubRepoID,
		Fingerprint:         in.Fingerprint,
		ParentIncidentID:    in.ParentIncidentID,
		Source:              in.Source,
		SourceKind:          in.SourceKind,
		Service:             in.Service,
		CheckName:           in.CheckName,
		Severity:            in.Severity,
		Status:              in.Status,
		Title:               in.Title,
		Summary:             in.Summary,
		Diagnosis:           in.Diagnosis,
		RunbookRef:          in.RunbookRef,
		BeadID:              in.BeadID,
		PostmortemBeadID:    in.PostmortemBeadID,
		ApprovalID:          in.ApprovalID,
		OccurrenceCount:     in.OccurrenceCount,
		ResolvedCount:       in.ResolvedCount,
		RemediationAttempts: in.RemediationAttempts,
		SuppressedBy:        in.SuppressedBy,
		FirstSeenAt:         watcherFormatTime(in.FirstSeenAt),
		LastSeenAt:          watcherFormatTime(in.LastSeenAt),
		UpdatedAt:           watcherFormatTime(in.UpdatedAt),
	}
	if in.CircuitOpenUntil != nil {
		d.CircuitOpenUntil = watcherFormatTime(*in.CircuitOpenUntil)
	}
	if in.ResolvedAt != nil {
		d.ResolvedAt = watcherFormatTime(*in.ResolvedAt)
	}
	if withEvidence {
		d.Evidence = watcherRawJSON(in.EvidenceJSON)
	}
	return d
}

type watcherIncidentEventDoc struct {
	EventID    string          `json:"eventId"`
	Kind       string          `json:"kind"`
	Actor      string          `json:"actor"`
	Summary    string          `json:"summary"`
	Detail     json.RawMessage `json:"detail"`
	OccurredAt string          `json:"occurredAt"`
}

func incidentEventDocFromStore(e hubstore.IncidentEvent) watcherIncidentEventDoc {
	return watcherIncidentEventDoc{
		EventID:    e.EventID,
		Kind:       e.Kind,
		Actor:      e.Actor,
		Summary:    e.Summary,
		Detail:     watcherRawJSON(e.DetailJSON),
		OccurredAt: watcherFormatTime(e.OccurredAt),
	}
}

type watcherIncidentActionDoc struct {
	ActionID       string          `json:"actionId"`
	Playbook       string          `json:"playbook"`
	Plugin         string          `json:"plugin"`
	TargetRef      string          `json:"targetRef"`
	Tier           int             `json:"tier"`
	Status         string          `json:"status"`
	ApprovalID     string          `json:"approvalId,omitempty"`
	JobID          string          `json:"jobId,omitempty"`
	RunnerClientID string          `json:"runnerClientId,omitempty"`
	PreCheckOK     *bool           `json:"preCheckOk,omitempty"`
	PostVerifyOK   *bool           `json:"postVerifyOk,omitempty"`
	Actor          string          `json:"actor"`
	Error          string          `json:"error,omitempty"`
	Params         json.RawMessage `json:"params"`
	Result         json.RawMessage `json:"result"`
	StartedAt      string          `json:"startedAt"`
	DeadlineAt     string          `json:"deadlineAt,omitempty"`
	CompletedAt    string          `json:"completedAt,omitempty"`
}

func incidentActionDocFromStore(a hubstore.IncidentAction) watcherIncidentActionDoc {
	d := watcherIncidentActionDoc{
		ActionID:       a.ActionID,
		Playbook:       a.Playbook,
		Plugin:         a.Plugin,
		TargetRef:      a.TargetRef,
		Tier:           a.Tier,
		Status:         a.Status,
		ApprovalID:     a.ApprovalID,
		JobID:          a.JobID,
		RunnerClientID: a.RunnerClientID,
		PreCheckOK:     a.PreCheckOK,
		PostVerifyOK:   a.PostVerifyOK,
		Actor:          a.Actor,
		Error:          a.ErrorMessage,
		Params:         watcherRawJSON(a.ParamsJSON),
		Result:         watcherRawJSON(a.ResultJSON),
		StartedAt:      watcherFormatTime(a.StartedAt),
	}
	if a.DeadlineAt != nil {
		d.DeadlineAt = watcherFormatTime(*a.DeadlineAt)
	}
	if a.CompletedAt != nil {
		d.CompletedAt = watcherFormatTime(*a.CompletedAt)
	}
	return d
}

type watcherCheckDoc struct {
	CheckRunID          string          `json:"checkRunId"`
	CheckName           string          `json:"checkName"`
	Plugin              string          `json:"plugin"`
	RunnerClientID      string          `json:"runnerClientId,omitempty"`
	Status              string          `json:"status"`
	Severity            string          `json:"severity,omitempty"`
	ConsecutiveFailures int             `json:"consecutiveFailures"`
	SuppressedBy        string          `json:"suppressedBy,omitempty"`
	IncidentID          string          `json:"incidentId,omitempty"`
	DurationMS          int64           `json:"durationMs"`
	Summary             string          `json:"summary"`
	Evidence            json.RawMessage `json:"evidence"`
	CheckedAt           string          `json:"checkedAt"`
}

func checkDocFromStore(c hubstore.IncidentCheck) watcherCheckDoc {
	return watcherCheckDoc{
		CheckRunID:          c.CheckRunID,
		CheckName:           c.CheckName,
		Plugin:              c.Plugin,
		RunnerClientID:      c.RunnerClientID,
		Status:              c.Status,
		Severity:            c.Severity,
		ConsecutiveFailures: c.ConsecutiveFailures,
		SuppressedBy:        c.SuppressedBy,
		IncidentID:          c.IncidentID,
		DurationMS:          c.DurationMS,
		Summary:             c.Summary,
		Evidence:            watcherRawJSON(c.EvidenceJSON),
		CheckedAt:           watcherFormatTime(c.CheckedAt),
	}
}

func runWatcherIncidents(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher incidents", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	statusFilter := fs.String("status", "", "filter by incident status")
	activeOnly := fs.Bool("active", false, "only active incidents")
	rootsOnly := fs.Bool("roots", false, "only root incidents")
	serviceFilter := fs.String("service", "", "filter by service")
	limit := fs.Int("limit", watcherDefaultLimit, "maximum incidents to return")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher incidents takes no positional arguments", watcherUsage)
	}
	if *limit < 1 || *limit > watcherMaxLimit {
		return refuseUsage(stderr, fmt.Sprintf("--limit must be 1..%d", watcherMaxLimit), watcherUsage)
	}
	t, code := resolveWatcherTarget(cf, opts, true, stdout, stderr)
	if code != exitOK {
		return code
	}

	type incidentsDoc struct {
		Schema    string               `json:"schema"`
		Target    string               `json:"target"`
		HubRepoID string               `json:"hub_repo_id,omitempty"`
		Incidents []watcherIncidentDoc `json:"incidents"`
	}

	if t.isLocal() {
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher incidents: %v\n", config.Program, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()
		f := hubstore.IncidentFilter{
			HubRepoID:  strings.TrimSpace(cf.hubRepo),
			ActiveOnly: *activeOnly,
			RootsOnly:  *rootsOnly,
			Service:    *serviceFilter,
			Limit:      *limit,
		}
		if *statusFilter != "" {
			f.Statuses = []string{*statusFilter}
		}
		list, err := st.ListIncidents(ctx, f)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher incidents: %v\n", config.Program, err)
			return exitHubRefused
		}
		doc := incidentsDoc{
			Schema:    watcherSchemaIncidents,
			Target:    "local",
			HubRepoID: f.HubRepoID,
			Incidents: make([]watcherIncidentDoc, 0, len(list)),
		}
		for _, in := range list {
			doc.Incidents = append(doc.Incidents, incidentDocFromStore(in, false))
		}
		emitTo(stdout, stderr, doc, renderWatcherIncidents(doc.Incidents), t.asJSON)
		return exitOK
	}

	q := url.Values{}
	if *statusFilter != "" {
		q.Set("status", *statusFilter)
	}
	if *activeOnly {
		q.Set("active", "1")
	}
	if *rootsOnly {
		q.Set("roots", "1")
	}
	if *serviceFilter != "" {
		q.Set("service", *serviceFilter)
	}
	q.Set("limit", fmt.Sprint(*limit))
	raw, code := t.callHub(http.MethodGet, repoPath(t.hubRepoID, "incidents")+"?"+q.Encode(), nil)
	if code != exitOK {
		return code
	}
	var reply struct {
		HubRepoID string            `json:"hubRepoId"`
		Incidents []json.RawMessage `json:"incidents"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher incidents", stderr)
	}
	if reply.Incidents == nil {
		reply.Incidents = []json.RawMessage{}
	}
	out := struct {
		Schema    string            `json:"schema"`
		Target    string            `json:"target"`
		HubRepoID string            `json:"hub_repo_id"`
		Incidents []json.RawMessage `json:"incidents"`
	}{watcherSchemaIncidents, "hub", reply.HubRepoID, reply.Incidents}
	emitTo(stdout, stderr, out, fmt.Sprintf("%d incident(s)", len(reply.Incidents)), t.asJSON)
	return exitOK
}

func renderWatcherIncidents(list []watcherIncidentDoc) string {
	if len(list) == 0 {
		return "no incidents"
	}
	var b strings.Builder
	for i, in := range list {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s  [%s]  %-17s  %s  %s", in.IncidentID, in.Severity, in.Status, in.Service, in.Title)
	}
	return term.ScrubTerminalText(b.String())
}

// ---- subcommand: show ----

func runWatcherShow(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher show", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return refuseUsage(stderr, "watcher show requires <incident-id>", watcherUsage)
	}
	incID := strings.TrimSpace(fs.Arg(0))
	t, code := resolveWatcherTarget(cf, opts, true, stdout, stderr)
	if code != exitOK {
		return code
	}

	if t.isLocal() {
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher show: %v\n", config.Program, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()
		inc, err := st.GetIncident(ctx, incID)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher show: %v\n", config.Program, err)
			return exitHubRefused
		}
		events, err := st.ListIncidentEvents(ctx, inc.IncidentID, 200)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher show: %v\n", config.Program, err)
			return exitHubRefused
		}
		actions, err := st.ListIncidentActions(ctx, hubstore.IncidentActionFilter{IncidentID: inc.IncidentID, Limit: 100})
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher show: %v\n", config.Program, err)
			return exitHubRefused
		}
		children, err := st.ListChildIncidents(ctx, inc.IncidentID)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher show: %v\n", config.Program, err)
			return exitHubRefused
		}

		doc := struct {
			Schema   string                     `json:"schema"`
			Target   string                     `json:"target"`
			Incident watcherIncidentDoc         `json:"incident"`
			Events   []watcherIncidentEventDoc  `json:"events"`
			Actions  []watcherIncidentActionDoc `json:"actions"`
			Children []watcherIncidentDoc       `json:"children"`
		}{
			Schema:   watcherSchemaShow,
			Target:   "local",
			Incident: incidentDocFromStore(inc, true),
			Events:   make([]watcherIncidentEventDoc, 0, len(events)),
			Actions:  make([]watcherIncidentActionDoc, 0, len(actions)),
			Children: make([]watcherIncidentDoc, 0, len(children)),
		}
		for _, e := range events {
			doc.Events = append(doc.Events, incidentEventDocFromStore(e))
		}
		for _, a := range actions {
			doc.Actions = append(doc.Actions, incidentActionDocFromStore(a))
		}
		for _, c := range children {
			doc.Children = append(doc.Children, incidentDocFromStore(c, false))
		}
		text := fmt.Sprintf("%s [%s] %s: %s (%d events, %d actions)",
			inc.IncidentID, inc.Severity, inc.Status, inc.Title, len(events), len(actions))
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), t.asJSON)
		return exitOK
	}

	raw, code := t.callHub(http.MethodGet, repoPath(t.hubRepoID, "incidents", incID), nil)
	if code != exitOK {
		return code
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher show", stderr)
	}
	reply["schema"] = watcherSchemaShow
	reply["target"] = "hub"
	emitTo(stdout, stderr, reply, fmt.Sprintf("incident %s", incID), t.asJSON)
	return exitOK
}

// ---- subcommand: checks ----

func runWatcherChecks(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher checks", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	checkName := fs.String("check", "", "show history for a specific check name")
	limit := fs.Int("limit", 50, "maximum check runs to return when --check is set")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher checks takes no positional arguments", watcherUsage)
	}
	if *limit < 1 || *limit > watcherMaxLimit {
		return refuseUsage(stderr, fmt.Sprintf("--limit must be 1..%d", watcherMaxLimit), watcherUsage)
	}
	t, code := resolveWatcherTarget(cf, opts, true, stdout, stderr)
	if code != exitOK {
		return code
	}

	if t.isLocal() {
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher checks: %v\n", config.Program, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()
		repoID := strings.TrimSpace(cf.hubRepo)
		var runs []hubstore.IncidentCheck
		if *checkName != "" {
			runs, err = st.ListIncidentChecks(ctx, repoID, *checkName, *limit)
		} else {
			runs, err = st.LatestIncidentChecks(ctx, repoID)
		}
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher checks: %v\n", config.Program, err)
			return exitHubRefused
		}
		checks := make([]watcherCheckDoc, 0, len(runs))
		for _, r := range runs {
			checks = append(checks, checkDocFromStore(r))
		}
		doc := struct {
			Schema    string            `json:"schema"`
			Target    string            `json:"target"`
			HubRepoID string            `json:"hub_repo_id,omitempty"`
			Checks    []watcherCheckDoc `json:"checks"`
		}{watcherSchemaChecks, "local", repoID, checks}
		emitTo(stdout, stderr, doc, fmt.Sprintf("%d check(s)", len(checks)), t.asJSON)
		return exitOK
	}

	path := repoPath(t.hubRepoID, "watcher", "checks")
	if *checkName != "" {
		q := url.Values{}
		q.Set("check", *checkName)
		q.Set("limit", fmt.Sprint(*limit))
		path += "?" + q.Encode()
	}
	raw, code := t.callHub(http.MethodGet, path, nil)
	if code != exitOK {
		return code
	}
	var reply struct {
		HubRepoID string            `json:"hubRepoId"`
		Checks    []json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher checks", stderr)
	}
	if reply.Checks == nil {
		reply.Checks = []json.RawMessage{}
	}
	doc := struct {
		Schema    string            `json:"schema"`
		Target    string            `json:"target"`
		HubRepoID string            `json:"hub_repo_id"`
		Checks    []json.RawMessage `json:"checks"`
	}{watcherSchemaChecks, "hub", reply.HubRepoID, reply.Checks}
	emitTo(stdout, stderr, doc, fmt.Sprintf("%d check(s)", len(reply.Checks)), t.asJSON)
	return exitOK
}

// ---- subcommand: runners ----

func runWatcherRunners(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher runners", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "watcher runners takes no positional arguments", watcherUsage)
	}
	t, code := resolveWatcherTarget(cf, opts, false, stdout, stderr)
	if code != exitOK {
		return code
	}

	if t.isLocal() {
		doc := struct {
			Schema  string            `json:"schema"`
			Target  string            `json:"target"`
			Runners []json.RawMessage `json:"runners"`
		}{watcherSchemaRunners, "local", []json.RawMessage{}}
		emitTo(stdout, stderr, doc, "0 runner(s) (standalone local mode)", t.asJSON)
		return exitOK
	}

	raw, code := t.callHub(http.MethodGet, "/api/v1/watcher/runners", nil)
	if code != exitOK {
		return code
	}
	var reply struct {
		Runners []json.RawMessage `json:"runners"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher runners", stderr)
	}
	doc := struct {
		Schema  string            `json:"schema"`
		Target  string            `json:"target"`
		Runners []json.RawMessage `json:"runners"`
	}{watcherSchemaRunners, "hub", reply.Runners}
	emitTo(stdout, stderr, doc, fmt.Sprintf("%d runner(s)", len(reply.Runners)), t.asJSON)
	return exitOK
}

// ---- subcommand: trigger ----

func runWatcherTrigger(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := pflag.NewFlagSet("watcher trigger", pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	cfgPath := fs.String("config", "", "watcher TOML config (required with --local)")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return refuseUsage(stderr, "watcher trigger requires <check-name>", watcherUsage)
	}
	checkName := strings.TrimSpace(fs.Arg(0))
	t, code := resolveWatcherTarget(cf, opts, true, stdout, stderr)
	if code != exitOK {
		return code
	}

	if t.isLocal() {
		if strings.TrimSpace(*cfgPath) == "" {
			return refuseUsage(stderr, "watcher trigger --local requires --config <path>", watcherUsage)
		}
		loaded, err := loadWatcherConfig(*cfgPath)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher trigger: %v\n", config.Program, err)
			return exitUsage
		}
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher trigger: %v\n", config.Program, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()
		eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
			Store: st, Reg: loaded.registry, Secrets: loaded.secrets, Config: loaded.standalone,
		})
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher trigger: %v\n", config.Program, err)
			return exitUsage
		}
		rep, err := eng.RunCheckOnce(ctx, checkName)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher trigger: %v\n", config.Program, err)
			return exitHubRefused
		}
		doc := struct {
			Schema string                        `json:"schema"`
			Target string                        `json:"target"`
			Check  watcher.StandaloneCheckReport `json:"check"`
		}{watcherSchemaTrigger, "local", rep}
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(fmt.Sprintf("check %s: %s (%s)", rep.CheckName, rep.Status, rep.Summary)), t.asJSON)
		return exitOK
	}

	raw, code := t.callHub(http.MethodPost, repoPath(t.hubRepoID, "watcher", "run-check"), map[string]string{"check": checkName})
	if code != exitOK {
		return code
	}
	var reply struct {
		HubRepoID string `json:"hubRepoId"`
		Check     string `json:"check"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher trigger", stderr)
	}
	doc := struct {
		Schema    string `json:"schema"`
		Target    string `json:"target"`
		HubRepoID string `json:"hub_repo_id"`
		Check     string `json:"check"`
		Status    string `json:"status"`
	}{watcherSchemaTrigger, "hub", reply.HubRepoID, reply.Check, reply.Status}
	emitTo(stdout, stderr, doc, fmt.Sprintf("check %s: %s", reply.Check, reply.Status), t.asJSON)
	return exitOK
}

// ---- subcommands: approve / reject ----

func runWatcherDecide(argv []string, opts options, approve bool, stdout, stderr io.Writer) int {
	verb := "reject"
	schema := watcherSchemaReject
	decision := "reject"
	if approve {
		verb = "approve"
		schema = watcherSchemaApprove
		decision = "approve"
	}
	fs := pflag.NewFlagSet("watcher "+verb, pflag.ContinueOnError)
	var cf watcherCommonFlags
	bindWatcherCommonFlags(fs, &cf)
	cfgPath := fs.String("config", "", "optional watcher TOML config to execute approved local remediation immediately")
	note := fs.String("note", "", "operator decision note")
	actor := fs.String("actor", "", "operator actor name for local decisions")
	if code, ok := parseSubcommand(fs, argv, watcherUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return refuseUsage(stderr, fmt.Sprintf("watcher %s requires <id>", verb), watcherUsage)
	}
	id := strings.TrimSpace(fs.Arg(0))
	t, code := resolveWatcherTarget(cf, opts, false, stdout, stderr)
	if code != exitOK {
		return code
	}

	if t.isLocal() {
		ctx := context.Background()
		st, err := t.openLocalStore(ctx)
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher %s: %v\n", config.Program, verb, err)
			return exitHubRefused
		}
		defer func() { _ = st.Close() }()

		var eng *watcher.StandaloneEngine
		if approve && strings.TrimSpace(*cfgPath) != "" {
			loaded, cErr := loadWatcherConfig(*cfgPath)
			if cErr != nil {
				scrubbedPrintf(stderr, "%s: watcher %s: %v\n", config.Program, verb, cErr)
				return exitUsage
			}
			eng, err = watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
				Store: st, Reg: loaded.registry, Secrets: loaded.secrets, Config: loaded.standalone,
			})
			if err != nil {
				scrubbedPrintf(stderr, "%s: watcher %s: %v\n", config.Program, verb, err)
				return exitUsage
			}
		}

		res, err := watcher.DecideLocalAction(ctx, st, eng, id, approve, *actor, *note, time.Now().UTC())
		if err != nil {
			scrubbedPrintf(stderr, "%s: watcher %s: %v\n", config.Program, verb, err)
			return exitHubRefused
		}
		doc := struct {
			Schema         string `json:"schema"`
			Target         string `json:"target"`
			Decision       string `json:"decision"`
			ActionID       string `json:"action_id"`
			IncidentID     string `json:"incident_id"`
			Playbook       string `json:"playbook"`
			ActionStatus   string `json:"action_status"`
			IncidentStatus string `json:"incident_status"`
			Executed       bool   `json:"executed"`
		}{
			Schema:         schema,
			Target:         "local",
			Decision:       decision,
			ActionID:       res.Action.ActionID,
			IncidentID:     res.Incident.IncidentID,
			Playbook:       res.Action.Playbook,
			ActionStatus:   res.Action.Status,
			IncidentStatus: res.Incident.Status,
			Executed:       res.Executed,
		}
		text := fmt.Sprintf("watcher %s (local): action=%s status=%s incident=%s (%s)",
			verb, doc.ActionID, doc.ActionStatus, doc.IncidentID, doc.IncidentStatus)
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), t.asJSON)
		return exitOK
	}

	raw, code := t.callHub(http.MethodPost, "/api/v1/approvals/"+url.PathEscape(id)+"/decide", map[string]string{
		"decision": decision,
		"note":     *note,
	})
	if code != exitOK {
		return code
	}
	var reply map[string]any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable("watcher "+verb, stderr)
	}
	doc := struct {
		Schema     string         `json:"schema"`
		Target     string         `json:"target"`
		Decision   string         `json:"decision"`
		ApprovalID string         `json:"approval_id"`
		Result     map[string]any `json:"result"`
	}{schema, "hub", decision, id, reply}
	emitTo(stdout, stderr, doc, fmt.Sprintf("watcher %s (hub): approval=%s decided=%s", verb, id, decision), t.asJSON)
	return exitOK
}
