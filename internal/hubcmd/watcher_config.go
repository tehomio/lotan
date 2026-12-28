package hubcmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/watcher"
)

// Defaults and bounds for trusted [watcher] and [notifiers] configuration.
const (
	DefaultWatcherCheckInterval          = 5 * time.Minute
	DefaultWatcherJobTimeout             = 45 * time.Second
	DefaultWatcherChangeLookback         = 60 * time.Minute
	DefaultWatcherIncidentRetentionDays  = 90
	DefaultWatcherCheckRetentionDays     = 14
	DefaultWatcherNotifyRetentionDays    = 30
	DefaultWatcherRunnerOfflineAfter     = 5 * time.Minute
	DefaultWatcherCheckStaleMultiplier   = 3
	DefaultWatcherRecurrenceThreshold    = 3
	DefaultWatcherRecurrenceWindow       = 336 * time.Hour // 14d
	DefaultWatcherStormWindow            = 5 * time.Minute
	DefaultWatcherQuietHoursTimezone     = "UTC"
	DefaultWatcherFailureThreshold       = 1
	DefaultWatcherRemediationCooldown    = 30 * time.Minute
	DefaultWatcherRemediationBackoff     = 2
	DefaultWatcherRemediationMaxAttempts = 2
	DefaultWatcherRemediationWindow      = 6 * time.Hour
	DefaultWatcherCircuitBreakerDuration = 12 * time.Hour
	DefaultNotifierRepeatInterval        = 4 * time.Hour
	DefaultNotifierTimeout               = 10 * time.Second

	maxWatcherCheckInterval      = 24 * time.Hour
	maxWatcherJobTimeout         = time.Hour
	maxWatcherChangeLookback     = 168 * time.Hour
	maxWatcherRetentionDays      = 3650
	maxWatcherStaleMultiplier    = 100
	maxWatcherRecurrenceLimit    = 1000
	maxWatcherRecurrenceWindow   = 8760 * time.Hour
	maxWatcherStormWindow        = 24 * time.Hour
	maxWatcherFailureThreshold   = 100
	maxWatcherRemediationBackoff = 10
	maxWatcherRemediationTries   = 100
	maxWatcherRemediationWindow  = 720 * time.Hour
	maxNotifierRepeatInterval    = 168 * time.Hour
	maxNotifierTimeout           = 5 * time.Minute
)

var validNotifierEvents = []string{
	"incident_opened",
	"incident_resolved",
	"incident_escalated",
	"approval_pending",
	"escalation_needs_decision",
	"postmortem_due",
	"digest",
}

// WatcherConfig is the validated, trusted server-side [watcher] configuration.
type WatcherConfig struct {
	Enabled                   bool
	DefaultCheckInterval      time.Duration
	JobTimeout                time.Duration
	ChangeLookback            time.Duration
	ChangeProviders           []string
	IncidentRetentionDays     int
	CheckRetentionDays        int
	NotificationRetentionDays int
	SilenceProvider           string
	SelfMonitor               WatcherSelfMonitorConfig
	Postmortem                WatcherPostmortemConfig
	Topology                  WatcherTopologyConfig
	QuietHours                WatcherQuietHoursConfig
	Providers                 map[string]WatcherProviderConfig
	Checks                    map[string]WatcherCheckConfig
	Remediations              map[string]WatcherRemediationConfig
}

// WatcherSelfMonitorConfig is the validated [watcher.self_monitor] table.
type WatcherSelfMonitorConfig struct {
	Enabled              bool
	RunnerOfflineAfter   time.Duration
	CheckStaleMultiplier int
}

// WatcherPostmortemConfig is the validated [watcher.postmortem] table.
type WatcherPostmortemConfig struct {
	Enabled             bool
	OnSeverities        []watcher.Severity
	RecurrenceThreshold int
	RecurrenceWindow    time.Duration
	AutoFileBead        bool
	BeadLabels          []string
}

// WatcherTopologyConfig is the validated [watcher.topology] table.
type WatcherTopologyConfig struct {
	StormWindow time.Duration
	Services    map[string]WatcherTopologyServiceConfig
}

// WatcherTopologyServiceConfig is one [watcher.topology.services.<name>] entry.
type WatcherTopologyServiceConfig struct {
	DependsOn []string
}

// WatcherQuietHoursConfig is the validated [watcher.quiet_hours] table.
type WatcherQuietHoursConfig struct {
	Enabled          bool
	Timezone         string
	Start            string
	End              string
	BypassSeverities []watcher.Severity
	MorningDigest    bool
}

// WatcherProviderConfig is one validated [watcher.providers.<name>] entry.
type WatcherProviderConfig struct {
	Plugin     string
	RunnerTags []string
	Endpoint   string
	SecretRef  string
	SecretFile string
	SecretEnv  string
	TagPrefix  string
	Timeout    time.Duration
	Params     map[string]any
}

// WatcherCheckConfig is one validated [watcher.checks.<name>] entry.
type WatcherCheckConfig struct {
	Enabled          bool
	Repo             string
	Service          string
	Plugin           string
	Provider         string
	RunnerTags       []string
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold int
	Severity         watcher.Severity
	RunbookRef       string
	Remediation      string
	Params           map[string]any
}

// WatcherRemediationConfig is one validated [watcher.remediations.<name>] entry.
type WatcherRemediationConfig struct {
	Enabled                bool
	Repo                   string
	Plugin                 string
	Provider               string
	Action                 string
	RunnerTags             []string
	RequireApproval        bool
	Cooldown               time.Duration
	BackoffMultiplier      int
	MaxAttemptsPerWindow   int
	AttemptWindow          time.Duration
	CircuitBreakerDuration time.Duration
	Timeout                time.Duration
	RunbookRef             string
	FixedParams            map[string]any
	AllowedParams          watcher.ParamSchema
}

// NotifierConfig is one validated [notifiers.<name>] entry.
type NotifierConfig struct {
	Enabled        bool
	Plugin         string
	WebhookURLFile string
	WebhookURLEnv  string
	Endpoint       string
	SecretFile     string
	SecretEnv      string
	HMACSecretFile string
	HMACSecretEnv  string
	HMACHeader     string
	Events         []string
	MinSeverity    watcher.Severity
	Repos          []string
	RepeatInterval time.Duration
	Timeout        time.Duration
}

// ResolveWebhookURL reads the notifier's webhook URL on demand via
// watcher.ResolveSource so symlinked secret files rotate live.
func (n NotifierConfig) ResolveWebhookURL(ctx context.Context) (string, error) {
	return watcher.ResolveSource(ctx, watcher.SecretSource{
		File: n.WebhookURLFile,
		Env:  n.WebhookURLEnv,
	})
}

// ResolveSecret reads the notifier's Bearer secret (external-http) on demand
// via watcher.ResolveSource so symlinked secret files rotate live.
func (n NotifierConfig) ResolveSecret(ctx context.Context) (string, error) {
	if n.SecretFile == "" && n.SecretEnv == "" {
		return "", nil
	}
	return watcher.ResolveSource(ctx, watcher.SecretSource{
		File: n.SecretFile,
		Env:  n.SecretEnv,
	})
}

// ResolveHMACSecret reads the notifier's optional HMAC signing secret on demand
// via watcher.ResolveSource so symlinked secret files rotate live.
func (n NotifierConfig) ResolveHMACSecret(ctx context.Context) (string, error) {
	if n.HMACSecretFile == "" && n.HMACSecretEnv == "" {
		return "", nil
	}
	return watcher.ResolveSource(ctx, watcher.SecretSource{
		File: n.HMACSecretFile,
		Env:  n.HMACSecretEnv,
	})
}

// DefaultWatcherConfig returns the built-in [watcher] defaults.
func DefaultWatcherConfig() WatcherConfig {
	return WatcherConfig{
		Enabled:                   false,
		DefaultCheckInterval:      DefaultWatcherCheckInterval,
		JobTimeout:                DefaultWatcherJobTimeout,
		ChangeLookback:            DefaultWatcherChangeLookback,
		IncidentRetentionDays:     DefaultWatcherIncidentRetentionDays,
		CheckRetentionDays:        DefaultWatcherCheckRetentionDays,
		NotificationRetentionDays: DefaultWatcherNotifyRetentionDays,
		SelfMonitor: WatcherSelfMonitorConfig{
			Enabled:              true,
			RunnerOfflineAfter:   DefaultWatcherRunnerOfflineAfter,
			CheckStaleMultiplier: DefaultWatcherCheckStaleMultiplier,
		},
		Postmortem: WatcherPostmortemConfig{
			Enabled:             true,
			OnSeverities:        []watcher.Severity{watcher.SeveritySev1},
			RecurrenceThreshold: DefaultWatcherRecurrenceThreshold,
			RecurrenceWindow:    DefaultWatcherRecurrenceWindow,
			AutoFileBead:        true,
			BeadLabels:          []string{"postmortem", "toil-reduction"},
		},
		Topology: WatcherTopologyConfig{
			StormWindow: DefaultWatcherStormWindow,
		},
		QuietHours: WatcherQuietHoursConfig{
			Enabled:          false,
			Timezone:         DefaultWatcherQuietHoursTimezone,
			BypassSeverities: []watcher.Severity{watcher.SeveritySev1},
			MorningDigest:    true,
		},
	}
}

type watcherTable struct {
	Enabled                   *bool                              `toml:"enabled"`
	DefaultCheckInterval      string                             `toml:"default_check_interval"`
	JobTimeout                string                             `toml:"job_timeout"`
	ChangeLookback            string                             `toml:"change_lookback"`
	ChangeProviders           []string                           `toml:"change_providers"`
	IncidentRetentionDays     *int                               `toml:"incident_retention_days"`
	CheckRetentionDays        *int                               `toml:"check_retention_days"`
	NotificationRetentionDays *int                               `toml:"notification_retention_days"`
	SilenceProvider           string                             `toml:"silence_provider"`
	SelfMonitor               *watcherSelfMonitorTable           `toml:"self_monitor"`
	Postmortem                *watcherPostmortemTable            `toml:"postmortem"`
	Topology                  *watcherTopologyTable              `toml:"topology"`
	QuietHours                *watcherQuietHoursTable            `toml:"quiet_hours"`
	Providers                 map[string]watcherProviderTable    `toml:"providers"`
	Checks                    map[string]watcherCheckTable       `toml:"checks"`
	Remediations              map[string]watcherRemediationTable `toml:"remediations"`
}

type watcherSelfMonitorTable struct {
	Enabled              *bool  `toml:"enabled"`
	RunnerOfflineAfter   string `toml:"runner_offline_after"`
	CheckStaleMultiplier *int   `toml:"check_stale_multiplier"`
}

type watcherPostmortemTable struct {
	Enabled             *bool    `toml:"enabled"`
	OnSeverities        []string `toml:"on_severities"`
	RecurrenceThreshold *int     `toml:"recurrence_threshold"`
	RecurrenceWindow    string   `toml:"recurrence_window"`
	AutoFileBead        *bool    `toml:"auto_file_bead"`
	BeadLabels          []string `toml:"bead_labels"`
}

type watcherTopologyTable struct {
	StormWindow string                                 `toml:"storm_window"`
	Services    map[string]watcherTopologyServiceTable `toml:"services"`
}

type watcherTopologyServiceTable struct {
	DependsOn []string `toml:"depends_on"`
}

type watcherQuietHoursTable struct {
	Enabled          *bool    `toml:"enabled"`
	Timezone         string   `toml:"timezone"`
	Start            string   `toml:"start"`
	End              string   `toml:"end"`
	BypassSeverities []string `toml:"bypass_severities"`
	MorningDigest    *bool    `toml:"morning_digest"`
}

type watcherProviderTable struct {
	Plugin     string         `toml:"plugin"`
	RunnerTags []string       `toml:"runner_tags"`
	Endpoint   string         `toml:"endpoint"`
	SecretRef  string         `toml:"secret_ref"`
	SecretFile string         `toml:"secret_file"`
	SecretEnv  string         `toml:"secret_env"`
	TagPrefix  string         `toml:"tag_prefix"`
	Timeout    string         `toml:"timeout"`
	Params     map[string]any `toml:"params"`
}

type watcherCheckTable struct {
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

type watcherRemediationTable struct {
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

type notifierTable struct {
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

func (c *SupervisorConfig) applyWatcher(w watcherTable) error {
	out := DefaultWatcherConfig()
	if w.Enabled != nil {
		out.Enabled = *w.Enabled
	}
	if w.DefaultCheckInterval != "" {
		d, err := parseBoundedDuration("watcher.default_check_interval", w.DefaultCheckInterval, maxWatcherCheckInterval)
		if err != nil {
			return err
		}
		out.DefaultCheckInterval = d
	}
	if w.JobTimeout != "" {
		d, err := parseBoundedDuration("watcher.job_timeout", w.JobTimeout, maxWatcherJobTimeout)
		if err != nil {
			return err
		}
		out.JobTimeout = d
	}
	if w.ChangeLookback != "" {
		d, err := parseBoundedDuration("watcher.change_lookback", w.ChangeLookback, maxWatcherChangeLookback)
		if err != nil {
			return err
		}
		out.ChangeLookback = d
	}
	for _, r := range []struct {
		key string
		v   *int
		dst *int
	}{
		{"watcher.incident_retention_days", w.IncidentRetentionDays, &out.IncidentRetentionDays},
		{"watcher.check_retention_days", w.CheckRetentionDays, &out.CheckRetentionDays},
		{"watcher.notification_retention_days", w.NotificationRetentionDays, &out.NotificationRetentionDays},
	} {
		if r.v != nil {
			if *r.v < 1 || *r.v > maxWatcherRetentionDays {
				return fmt.Errorf("%s must be an integer from 1 to %d", r.key, maxWatcherRetentionDays)
			}
			*r.dst = *r.v
		}
	}

	if w.SelfMonitor != nil {
		sm, err := parseWatcherSelfMonitor(*w.SelfMonitor)
		if err != nil {
			return err
		}
		out.SelfMonitor = sm
	}
	if w.Postmortem != nil {
		pm, err := parseWatcherPostmortem(*w.Postmortem)
		if err != nil {
			return err
		}
		out.Postmortem = pm
	}
	if w.Topology != nil {
		topo, err := parseWatcherTopology(*w.Topology)
		if err != nil {
			return err
		}
		out.Topology = topo
	}
	if w.QuietHours != nil {
		qh, err := parseWatcherQuietHours(*w.QuietHours)
		if err != nil {
			return err
		}
		out.QuietHours = qh
	}

	if len(w.Providers) > 0 {
		out.Providers = make(map[string]WatcherProviderConfig, len(w.Providers))
		for _, name := range slices.Sorted(maps.Keys(w.Providers)) {
			if !alertNamePattern.MatchString(name) {
				return fmt.Errorf("watcher.providers.%q: provider names must match %q", name, alertNamePattern.String())
			}
			p, err := parseWatcherProvider("watcher.providers."+name, w.Providers[name])
			if err != nil {
				return err
			}
			out.Providers[name] = p
		}
	}

	if w.SilenceProvider != "" {
		if _, ok := out.Providers[w.SilenceProvider]; !ok {
			return fmt.Errorf("watcher.silence_provider %q is not declared in [watcher.providers]", w.SilenceProvider)
		}
		out.SilenceProvider = w.SilenceProvider
	}
	if len(w.ChangeProviders) > 0 {
		out.ChangeProviders = make([]string, 0, len(w.ChangeProviders))
		for _, name := range w.ChangeProviders {
			if _, ok := out.Providers[name]; !ok {
				return fmt.Errorf("watcher.change_providers: %q is not declared in [watcher.providers]", name)
			}
			out.ChangeProviders = append(out.ChangeProviders, name)
		}
	}

	if len(w.Remediations) > 0 {
		out.Remediations = make(map[string]WatcherRemediationConfig, len(w.Remediations))
		for _, name := range slices.Sorted(maps.Keys(w.Remediations)) {
			if !alertNamePattern.MatchString(name) {
				return fmt.Errorf("watcher.remediations.%q: remediation names must match %q", name, alertNamePattern.String())
			}
			r, err := parseWatcherRemediation("watcher.remediations."+name, w.Remediations[name], out.JobTimeout, out.Providers)
			if err != nil {
				return err
			}
			out.Remediations[name] = r
		}
	}

	if len(w.Checks) > 0 {
		out.Checks = make(map[string]WatcherCheckConfig, len(w.Checks))
		for _, name := range slices.Sorted(maps.Keys(w.Checks)) {
			if !alertNamePattern.MatchString(name) {
				return fmt.Errorf("watcher.checks.%q: check names must match %q", name, alertNamePattern.String())
			}
			chk, err := parseWatcherCheck("watcher.checks."+name, w.Checks[name], out.DefaultCheckInterval, out.JobTimeout, out.Providers, out.Remediations)
			if err != nil {
				return err
			}
			out.Checks[name] = chk
		}
	}

	c.Watcher = out
	return nil
}

func parseWatcherSelfMonitor(raw watcherSelfMonitorTable) (WatcherSelfMonitorConfig, error) {
	out := DefaultWatcherConfig().SelfMonitor
	if raw.Enabled != nil {
		out.Enabled = *raw.Enabled
	}
	if raw.RunnerOfflineAfter != "" {
		d, err := parseBoundedDuration("watcher.self_monitor.runner_offline_after", raw.RunnerOfflineAfter, maxWatcherCheckInterval)
		if err != nil {
			return WatcherSelfMonitorConfig{}, err
		}
		out.RunnerOfflineAfter = d
	}
	if raw.CheckStaleMultiplier != nil {
		v := *raw.CheckStaleMultiplier
		if v < 1 || v > maxWatcherStaleMultiplier {
			return WatcherSelfMonitorConfig{}, fmt.Errorf("watcher.self_monitor.check_stale_multiplier must be an integer from 1 to %d", maxWatcherStaleMultiplier)
		}
		out.CheckStaleMultiplier = v
	}
	return out, nil
}

func parseWatcherPostmortem(raw watcherPostmortemTable) (WatcherPostmortemConfig, error) {
	out := DefaultWatcherConfig().Postmortem
	if raw.Enabled != nil {
		out.Enabled = *raw.Enabled
	}
	if raw.OnSeverities != nil {
		sevs, err := parseSeverityList("watcher.postmortem.on_severities", raw.OnSeverities)
		if err != nil {
			return WatcherPostmortemConfig{}, err
		}
		out.OnSeverities = sevs
	}
	if raw.RecurrenceThreshold != nil {
		v := *raw.RecurrenceThreshold
		if v < 1 || v > maxWatcherRecurrenceLimit {
			return WatcherPostmortemConfig{}, fmt.Errorf("watcher.postmortem.recurrence_threshold must be an integer from 1 to %d", maxWatcherRecurrenceLimit)
		}
		out.RecurrenceThreshold = v
	}
	if raw.RecurrenceWindow != "" {
		d, err := parseBoundedDuration("watcher.postmortem.recurrence_window", raw.RecurrenceWindow, maxWatcherRecurrenceWindow)
		if err != nil {
			return WatcherPostmortemConfig{}, err
		}
		out.RecurrenceWindow = d
	}
	if raw.AutoFileBead != nil {
		out.AutoFileBead = *raw.AutoFileBead
	}
	if raw.BeadLabels != nil {
		for _, lbl := range raw.BeadLabels {
			if strings.TrimSpace(lbl) == "" || hasControl(lbl) {
				return WatcherPostmortemConfig{}, errors.New("watcher.postmortem.bead_labels entries must be non-empty without control characters")
			}
		}
		out.BeadLabels = slices.Clone(raw.BeadLabels)
	}
	return out, nil
}

func parseWatcherTopology(raw watcherTopologyTable) (WatcherTopologyConfig, error) {
	out := DefaultWatcherConfig().Topology
	if raw.StormWindow != "" {
		d, err := parseBoundedDuration("watcher.topology.storm_window", raw.StormWindow, maxWatcherStormWindow)
		if err != nil {
			return WatcherTopologyConfig{}, err
		}
		out.StormWindow = d
	}
	if len(raw.Services) == 0 {
		return out, nil
	}
	out.Services = make(map[string]WatcherTopologyServiceConfig, len(raw.Services))
	for _, svc := range slices.Sorted(maps.Keys(raw.Services)) {
		if !alertNamePattern.MatchString(svc) {
			return WatcherTopologyConfig{}, fmt.Errorf("watcher.topology.services.%q: service names must match %q", svc, alertNamePattern.String())
		}
		deps := raw.Services[svc].DependsOn
		for _, dep := range deps {
			if !alertNamePattern.MatchString(dep) {
				return WatcherTopologyConfig{}, fmt.Errorf("watcher.topology.services.%s.depends_on: service names must match %q", svc, alertNamePattern.String())
			}
		}
		out.Services[svc] = WatcherTopologyServiceConfig{DependsOn: slices.Clone(deps)}
	}
	if err := validateTopologyAcyclic(out.Services); err != nil {
		return WatcherTopologyConfig{}, err
	}
	return out, nil
}

// validateTopologyAcyclic verifies that services forms a directed acyclic graph
// (no self-loops or transitive cycles) using deterministic 3-color DFS.
func validateTopologyAcyclic(services map[string]WatcherTopologyServiceConfig) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(services))
	var path []string

	var dfs func(node string) error
	dfs = func(node string) error {
		state[node] = visiting
		path = append(path, node)
		if svc, ok := services[node]; ok {
			for _, dep := range svc.DependsOn {
				switch state[dep] {
				case visiting:
					idx := slices.Index(path, dep)
					cycle := append(slices.Clone(path[idx:]), dep)
					return fmt.Errorf("watcher.topology.services: cyclic depends_on graph detected (%s)", strings.Join(cycle, " -> "))
				case unvisited:
					if err := dfs(dep); err != nil {
						return err
					}
				}
			}
		}
		path = path[:len(path)-1]
		state[node] = visited
		return nil
	}

	for _, name := range slices.Sorted(maps.Keys(services)) {
		if state[name] == unvisited {
			if err := dfs(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseWatcherQuietHours(raw watcherQuietHoursTable) (WatcherQuietHoursConfig, error) {
	out := DefaultWatcherConfig().QuietHours
	if raw.Enabled != nil {
		out.Enabled = *raw.Enabled
	}
	if raw.Timezone != "" {
		if strings.TrimSpace(raw.Timezone) != raw.Timezone || hasControl(raw.Timezone) || raw.Timezone == "Local" {
			return WatcherQuietHoursConfig{}, fmt.Errorf("watcher.quiet_hours.timezone: invalid IANA timezone %q", raw.Timezone)
		}
		if _, err := time.LoadLocation(raw.Timezone); err != nil {
			return WatcherQuietHoursConfig{}, fmt.Errorf("watcher.quiet_hours.timezone: invalid IANA timezone %q: %w", raw.Timezone, err)
		}
		out.Timezone = raw.Timezone
	}
	if raw.Start != "" {
		if err := validateClockHHMM("watcher.quiet_hours.start", raw.Start); err != nil {
			return WatcherQuietHoursConfig{}, err
		}
		out.Start = raw.Start
	}
	if raw.End != "" {
		if err := validateClockHHMM("watcher.quiet_hours.end", raw.End); err != nil {
			return WatcherQuietHoursConfig{}, err
		}
		out.End = raw.End
	}
	if out.Enabled {
		if out.Start == "" || out.End == "" {
			return WatcherQuietHoursConfig{}, errors.New("watcher.quiet_hours: enabled requires both start and end (HH:MM)")
		}
		if out.Start == out.End {
			return WatcherQuietHoursConfig{}, errors.New("watcher.quiet_hours: start and end must differ")
		}
	}
	if raw.BypassSeverities != nil {
		sevs, err := parseSeverityList("watcher.quiet_hours.bypass_severities", raw.BypassSeverities)
		if err != nil {
			return WatcherQuietHoursConfig{}, err
		}
		out.BypassSeverities = sevs
	}
	if raw.MorningDigest != nil {
		out.MorningDigest = *raw.MorningDigest
	}
	return out, nil
}

func parseWatcherProvider(prefix string, raw watcherProviderTable) (WatcherProviderConfig, error) {
	if err := validateWatcherPlugin(prefix+".plugin", raw.Plugin, []string{"http", "promql", "loki", "alertmanager", "k8s", "external-http"}, true); err != nil {
		return WatcherProviderConfig{}, err
	}
	if err := validateRunnerTags(prefix+".runner_tags", raw.RunnerTags); err != nil {
		return WatcherProviderConfig{}, err
	}
	if raw.Endpoint != "" {
		if err := validateHTTPURL(prefix+".endpoint", raw.Endpoint); err != nil {
			return WatcherProviderConfig{}, err
		}
	}
	if raw.Plugin != "external-http" && (raw.SecretFile != "" || raw.SecretEnv != "") {
		return WatcherProviderConfig{}, fmt.Errorf("%s: secret_file and secret_env are only allowed when plugin = \"external-http\" (use secret_ref for target service credentials)", prefix)
	}
	secretFile, err := validateExclusiveSecretSources(prefix, raw.SecretRef, raw.SecretFile, raw.SecretEnv)
	if err != nil {
		return WatcherProviderConfig{}, err
	}
	if hasControl(raw.TagPrefix) {
		return WatcherProviderConfig{}, fmt.Errorf("%s.tag_prefix must not contain control characters", prefix)
	}
	var timeout time.Duration
	if raw.Timeout != "" {
		if timeout, err = parseBoundedDuration(prefix+".timeout", raw.Timeout, maxWatcherJobTimeout); err != nil {
			return WatcherProviderConfig{}, err
		}
	}
	return WatcherProviderConfig{
		Plugin:     raw.Plugin,
		RunnerTags: slices.Clone(raw.RunnerTags),
		Endpoint:   raw.Endpoint,
		SecretRef:  raw.SecretRef,
		SecretFile: secretFile,
		SecretEnv:  raw.SecretEnv,
		TagPrefix:  raw.TagPrefix,
		Timeout:    timeout,
		Params:     maps.Clone(raw.Params),
	}, nil
}

func parseWatcherCheck(
	prefix string,
	raw watcherCheckTable,
	defaultInterval, defaultTimeout time.Duration,
	providers map[string]WatcherProviderConfig,
	remediations map[string]WatcherRemediationConfig,
) (WatcherCheckConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	repo := strings.ToLower(strings.TrimSpace(raw.Repo))
	if hasControl(raw.Repo) || (enabled && repo == "") {
		return WatcherCheckConfig{}, fmt.Errorf("%s.repo must be a non-empty repository without control characters", prefix)
	}
	if hasControl(raw.Service) {
		return WatcherCheckConfig{}, fmt.Errorf("%s.service must not contain control characters", prefix)
	}
	if err := validateWatcherPlugin(prefix+".plugin", raw.Plugin, []string{"http", "promql", "loki", "k8s", "external-http"}, true); err != nil {
		return WatcherCheckConfig{}, err
	}
	if raw.Provider != "" {
		if _, ok := providers[raw.Provider]; !ok {
			return WatcherCheckConfig{}, fmt.Errorf("%s.provider %q is not declared in [watcher.providers]", prefix, raw.Provider)
		}
	}
	if err := validateRunnerTags(prefix+".runner_tags", raw.RunnerTags); err != nil {
		return WatcherCheckConfig{}, err
	}
	interval := defaultInterval
	if raw.Interval != "" {
		d, err := parseBoundedDuration(prefix+".interval", raw.Interval, maxWatcherCheckInterval)
		if err != nil {
			return WatcherCheckConfig{}, err
		}
		interval = d
	}
	timeout := defaultTimeout
	if raw.Timeout != "" {
		d, err := parseBoundedDuration(prefix+".timeout", raw.Timeout, maxWatcherJobTimeout)
		if err != nil {
			return WatcherCheckConfig{}, err
		}
		timeout = d
	}
	threshold := DefaultWatcherFailureThreshold
	if raw.FailureThreshold != nil {
		v := *raw.FailureThreshold
		if v < 1 || v > maxWatcherFailureThreshold {
			return WatcherCheckConfig{}, fmt.Errorf("%s.failure_threshold must be an integer from 1 to %d", prefix, maxWatcherFailureThreshold)
		}
		threshold = v
	}
	sev := watcher.SeveritySev2
	if raw.Severity != "" {
		parsed, err := parseWatcherSeverity(prefix+".severity", raw.Severity)
		if err != nil {
			return WatcherCheckConfig{}, err
		}
		sev = parsed
	}
	if hasControl(raw.RunbookRef) {
		return WatcherCheckConfig{}, fmt.Errorf("%s.runbook_ref must not contain control characters", prefix)
	}
	if raw.Remediation != "" {
		if _, ok := remediations[raw.Remediation]; !ok {
			return WatcherCheckConfig{}, fmt.Errorf("%s.remediation %q is not declared in [watcher.remediations]", prefix, raw.Remediation)
		}
	}
	return WatcherCheckConfig{
		Enabled:          enabled,
		Repo:             repo,
		Service:          strings.TrimSpace(raw.Service),
		Plugin:           raw.Plugin,
		Provider:         raw.Provider,
		RunnerTags:       slices.Clone(raw.RunnerTags),
		Interval:         interval,
		Timeout:          timeout,
		FailureThreshold: threshold,
		Severity:         sev,
		RunbookRef:       strings.TrimSpace(raw.RunbookRef),
		Remediation:      raw.Remediation,
		Params:           maps.Clone(raw.Params),
	}, nil
}

func parseWatcherRemediation(
	prefix string,
	raw watcherRemediationTable,
	defaultTimeout time.Duration,
	providers map[string]WatcherProviderConfig,
) (WatcherRemediationConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	repo := strings.ToLower(strings.TrimSpace(raw.Repo))
	if hasControl(raw.Repo) || (enabled && repo == "") {
		return WatcherRemediationConfig{}, fmt.Errorf("%s.repo must be a non-empty repository without control characters", prefix)
	}
	if err := validateWatcherPlugin(prefix+".plugin", raw.Plugin, []string{"http", "k8s", "external-http"}, true); err != nil {
		return WatcherRemediationConfig{}, err
	}
	if raw.Provider != "" {
		if _, ok := providers[raw.Provider]; !ok {
			return WatcherRemediationConfig{}, fmt.Errorf("%s.provider %q is not declared in [watcher.providers]", prefix, raw.Provider)
		}
	}
	action := strings.TrimSpace(raw.Action)
	if action == "" || hasControl(raw.Action) || watcher.ContainsShellMetachars(action) {
		return WatcherRemediationConfig{}, fmt.Errorf("%s.action must be a non-empty action name without control characters or shell metacharacters", prefix)
	}
	if err := validateRunnerTags(prefix+".runner_tags", raw.RunnerTags); err != nil {
		return WatcherRemediationConfig{}, err
	}
	requireApproval := true
	if raw.RequireApproval != nil {
		requireApproval = *raw.RequireApproval
	}
	cooldown := DefaultWatcherRemediationCooldown
	if raw.Cooldown != "" {
		d, err := parseBoundedDuration(prefix+".cooldown", raw.Cooldown, maxWatcherRemediationWindow)
		if err != nil {
			return WatcherRemediationConfig{}, err
		}
		cooldown = d
	}
	backoff := DefaultWatcherRemediationBackoff
	if raw.BackoffMultiplier != nil {
		v := *raw.BackoffMultiplier
		if v < 1 || v > maxWatcherRemediationBackoff {
			return WatcherRemediationConfig{}, fmt.Errorf("%s.backoff_multiplier must be an integer from 1 to %d", prefix, maxWatcherRemediationBackoff)
		}
		backoff = v
	}
	maxAttempts := DefaultWatcherRemediationMaxAttempts
	if raw.MaxAttemptsPerWindow != nil {
		v := *raw.MaxAttemptsPerWindow
		if v < 1 || v > maxWatcherRemediationTries {
			return WatcherRemediationConfig{}, fmt.Errorf("%s.max_attempts_per_window must be an integer from 1 to %d", prefix, maxWatcherRemediationTries)
		}
		maxAttempts = v
	}
	attemptWindow := DefaultWatcherRemediationWindow
	if raw.AttemptWindow != "" {
		d, err := parseBoundedDuration(prefix+".attempt_window", raw.AttemptWindow, maxWatcherRemediationWindow)
		if err != nil {
			return WatcherRemediationConfig{}, err
		}
		attemptWindow = d
	}
	circuitDuration := DefaultWatcherCircuitBreakerDuration
	if raw.CircuitBreakerDuration != "" {
		d, err := parseBoundedDuration(prefix+".circuit_breaker_duration", raw.CircuitBreakerDuration, maxWatcherRemediationWindow)
		if err != nil {
			return WatcherRemediationConfig{}, err
		}
		circuitDuration = d
	}
	timeout := defaultTimeout
	if raw.Timeout != "" {
		d, err := parseBoundedDuration(prefix+".timeout", raw.Timeout, maxWatcherJobTimeout)
		if err != nil {
			return WatcherRemediationConfig{}, err
		}
		timeout = d
	}
	if hasControl(raw.RunbookRef) {
		return WatcherRemediationConfig{}, fmt.Errorf("%s.runbook_ref must not contain control characters", prefix)
	}
	var allowed watcher.ParamSchema
	if len(raw.AllowedParams) > 0 {
		if err := raw.AllowedParams.ValidateSchema(); err != nil {
			return WatcherRemediationConfig{}, fmt.Errorf("%s.allowed_params: %w", prefix, err)
		}
		allowed = make(watcher.ParamSchema, len(raw.AllowedParams))
		for k, spec := range raw.AllowedParams {
			spec.Enum = slices.Clone(spec.Enum)
			allowed[k] = spec
		}
	}
	return WatcherRemediationConfig{
		Enabled:                enabled,
		Repo:                   repo,
		Plugin:                 raw.Plugin,
		Provider:               raw.Provider,
		Action:                 action,
		RunnerTags:             slices.Clone(raw.RunnerTags),
		RequireApproval:        requireApproval,
		Cooldown:               cooldown,
		BackoffMultiplier:      backoff,
		MaxAttemptsPerWindow:   maxAttempts,
		AttemptWindow:          attemptWindow,
		CircuitBreakerDuration: circuitDuration,
		Timeout:                timeout,
		RunbookRef:             strings.TrimSpace(raw.RunbookRef),
		FixedParams:            maps.Clone(raw.FixedParams),
		AllowedParams:          allowed,
	}, nil
}

func (c *SupervisorConfig) applyNotifiers(raw map[string]notifierTable) error {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]NotifierConfig, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if !alertNamePattern.MatchString(name) {
			return fmt.Errorf("notifiers.%q: notifier names must match %q", name, alertNamePattern.String())
		}
		n, err := parseNotifier("notifiers."+name, raw[name])
		if err != nil {
			return err
		}
		out[name] = n
	}
	c.Notifiers = out
	return nil
}

func parseNotifier(prefix string, raw notifierTable) (NotifierConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	if err := validateWatcherPlugin(prefix+".plugin", raw.Plugin, []string{"discord", "slack", "webhook", "external-http"}, false); err != nil {
		return NotifierConfig{}, err
	}

	if raw.WebhookURLFile != "" && raw.WebhookURLEnv != "" {
		return NotifierConfig{}, fmt.Errorf("%s.webhook_url_file and %s.webhook_url_env are mutually exclusive", prefix, prefix)
	}
	webhookURLFile := ""
	if raw.WebhookURLFile != "" {
		var err error
		if webhookURLFile, err = expandConfigFilePath(prefix+".webhook_url_file", raw.WebhookURLFile); err != nil {
			return NotifierConfig{}, err
		}
	}
	if raw.WebhookURLEnv != "" && !envNamePattern.MatchString(raw.WebhookURLEnv) {
		return NotifierConfig{}, fmt.Errorf("%s.webhook_url_env must be an environment variable name", prefix)
	}

	if raw.SecretFile != "" && raw.SecretEnv != "" {
		return NotifierConfig{}, fmt.Errorf("%s.secret_file and %s.secret_env are mutually exclusive", prefix, prefix)
	}
	secretFile := ""
	if raw.SecretFile != "" {
		var err error
		if secretFile, err = expandConfigFilePath(prefix+".secret_file", raw.SecretFile); err != nil {
			return NotifierConfig{}, err
		}
	}
	if raw.SecretEnv != "" && !envNamePattern.MatchString(raw.SecretEnv) {
		return NotifierConfig{}, fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
	}

	if raw.HMACSecretFile != "" && raw.HMACSecretEnv != "" {
		return NotifierConfig{}, fmt.Errorf("%s.hmac_secret_file and %s.hmac_secret_env are mutually exclusive", prefix, prefix)
	}
	hmacSecretFile := ""
	if raw.HMACSecretFile != "" {
		var err error
		if hmacSecretFile, err = expandConfigFilePath(prefix+".hmac_secret_file", raw.HMACSecretFile); err != nil {
			return NotifierConfig{}, err
		}
	}
	if raw.HMACSecretEnv != "" && !envNamePattern.MatchString(raw.HMACSecretEnv) {
		return NotifierConfig{}, fmt.Errorf("%s.hmac_secret_env must be an environment variable name", prefix)
	}
	if hasControl(raw.HMACHeader) {
		return NotifierConfig{}, fmt.Errorf("%s.hmac_header must not contain control characters", prefix)
	}

	if raw.Endpoint != "" {
		if err := validateHTTPURL(prefix+".endpoint", raw.Endpoint); err != nil {
			return NotifierConfig{}, err
		}
	}

	switch raw.Plugin {
	case "discord", "slack", "webhook":
		if enabled && webhookURLFile == "" && raw.WebhookURLEnv == "" {
			return NotifierConfig{}, fmt.Errorf("%s: %s notifier requires webhook_url_file or webhook_url_env", prefix, raw.Plugin)
		}
	case "external-http":
		if enabled && raw.Endpoint == "" {
			return NotifierConfig{}, fmt.Errorf("%s.endpoint is required for external-http notifier", prefix)
		}
	}

	events := slices.Clone(validNotifierEvents)
	if raw.Events != nil {
		if len(raw.Events) == 0 && enabled {
			return NotifierConfig{}, fmt.Errorf("%s.events must list at least one event kind", prefix)
		}
		for _, ev := range raw.Events {
			if !slices.Contains(validNotifierEvents, ev) {
				return NotifierConfig{}, fmt.Errorf("%s.events: unknown event kind %q (allowed: %s)", prefix, ev, strings.Join(validNotifierEvents, ", "))
			}
		}
		events = slices.Clone(raw.Events)
	}

	minSev := watcher.SeveritySev3
	if raw.MinSeverity != "" {
		parsed, err := parseWatcherSeverity(prefix+".min_severity", raw.MinSeverity)
		if err != nil {
			return NotifierConfig{}, err
		}
		minSev = parsed
	}

	var repos []string
	if len(raw.Repos) > 0 {
		repos = make([]string, 0, len(raw.Repos))
		for _, r := range raw.Repos {
			trimmed := strings.TrimSpace(r)
			if trimmed == "" || hasControl(r) {
				return NotifierConfig{}, fmt.Errorf("%s.repos entries must be non-empty without control characters", prefix)
			}
			repos = append(repos, strings.ToLower(trimmed))
		}
	}

	repeatInterval := DefaultNotifierRepeatInterval
	if raw.RepeatInterval != "" {
		d, err := parseBoundedDuration(prefix+".repeat_interval", raw.RepeatInterval, maxNotifierRepeatInterval)
		if err != nil {
			return NotifierConfig{}, err
		}
		repeatInterval = d
	}

	timeout := DefaultNotifierTimeout
	if raw.Timeout != "" {
		d, err := parseBoundedDuration(prefix+".timeout", raw.Timeout, maxNotifierTimeout)
		if err != nil {
			return NotifierConfig{}, err
		}
		timeout = d
	}

	return NotifierConfig{
		Enabled:        enabled,
		Plugin:         raw.Plugin,
		WebhookURLFile: webhookURLFile,
		WebhookURLEnv:  raw.WebhookURLEnv,
		Endpoint:       raw.Endpoint,
		SecretFile:     secretFile,
		SecretEnv:      raw.SecretEnv,
		HMACSecretFile: hmacSecretFile,
		HMACSecretEnv:  raw.HMACSecretEnv,
		HMACHeader:     strings.TrimSpace(raw.HMACHeader),
		Events:         events,
		MinSeverity:    minSev,
		Repos:          repos,
		RepeatInterval: repeatInterval,
		Timeout:        timeout,
	}, nil
}

func parseBoundedDuration(key, raw string, maxDur time.Duration) (time.Duration, error) {
	d, err := parsePositiveDuration(key, raw)
	if err != nil {
		return 0, err
	}
	if d > maxDur {
		return 0, fmt.Errorf("%s must be at most %s", key, maxDur)
	}
	return d, nil
}

func parseWatcherSeverity(key, raw string) (watcher.Severity, error) {
	switch watcher.Severity(raw) {
	case watcher.SeverityInfo, watcher.SeveritySev3, watcher.SeveritySev2, watcher.SeveritySev1:
		return watcher.Severity(raw), nil
	default:
		return "", fmt.Errorf(`%s must be "sev1", "sev2", "sev3" or "info"`, key)
	}
}

func parseSeverityList(key string, raw []string) ([]watcher.Severity, error) {
	out := make([]watcher.Severity, 0, len(raw))
	for _, s := range raw {
		sev, err := parseWatcherSeverity(key, s)
		if err != nil {
			return nil, err
		}
		out = append(out, sev)
	}
	return out, nil
}

func validateClockHHMM(key, raw string) error {
	if len(raw) != 5 || raw[2] != ':' {
		return fmt.Errorf("%s must be HH:MM (24-hour clock)", key)
	}
	hh, errH := strconv.Atoi(raw[:2])
	mm, errM := strconv.Atoi(raw[3:])
	if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return fmt.Errorf("%s must be HH:MM (00:00..23:59)", key)
	}
	return nil
}

func validateWatcherPlugin(key, plugin string, allowed []string, allowExtRef bool) error {
	if plugin == "" {
		return fmt.Errorf("%s is required", key)
	}
	if watcher.IsRunnerOnlyKind(plugin) {
		return fmt.Errorf("%s: plugin %q is runner-only and forbidden on lotan-server", key, plugin)
	}
	if slices.Contains(allowed, plugin) {
		return nil
	}
	if allowExtRef && strings.HasPrefix(plugin, "ext:") {
		suffix := strings.TrimPrefix(plugin, "ext:")
		if alertNamePattern.MatchString(suffix) {
			return nil
		}
	}
	return fmt.Errorf("%s: unsupported plugin %q (allowed: %s)", key, plugin, strings.Join(allowed, ", "))
}

func validateRunnerTags(key string, tags []string) error {
	for _, tag := range tags {
		if !alertNamePattern.MatchString(tag) {
			return fmt.Errorf("%s: tag %q must match %q", key, tag, alertNamePattern.String())
		}
	}
	return nil
}

func validateHTTPURL(key, raw string) error {
	if hasControl(raw) {
		return fmt.Errorf("%s must not contain control characters", key)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be an http:// or https:// URL", key)
	}
	return nil
}

func validateExclusiveSecretSources(prefix, secretRef, secretFile, secretEnv string) (string, error) {
	setCount := 0
	if secretRef != "" {
		setCount++
	}
	if secretFile != "" {
		setCount++
	}
	if secretEnv != "" {
		setCount++
	}
	if setCount > 1 {
		return "", fmt.Errorf("%s: secret_ref, secret_file, and secret_env are mutually exclusive", prefix)
	}
	if secretRef != "" {
		if strings.ContainsFunc(secretRef, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return "", fmt.Errorf("%s.secret_ref must not contain whitespace or control characters", prefix)
		}
	}
	expandedFile := ""
	if secretFile != "" {
		var err error
		if expandedFile, err = expandConfigFilePath(prefix+".secret_file", secretFile); err != nil {
			return "", err
		}
	}
	if secretEnv != "" && !envNamePattern.MatchString(secretEnv) {
		return "", fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
	}
	return expandedFile, nil
}
