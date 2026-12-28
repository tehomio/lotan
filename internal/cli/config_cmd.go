// The `config` subcommand: print the fully-resolved configuration as JSON.
//
// The typed document below fixes the key order at every level:
// encoding/json writes struct fields in declaration order, so the key order IS
// the struct order, pinned by TestConfigGolden. Whole floats print `30` not
// `30.0`; non-ASCII is literal UTF-8, not \uXXXX; a non-finite float is
// refused rather than printed.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"sort"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
)

// runConfigSubcommand parses what follows `config` and runs it.
//
// The subcommand gets a FlagSet of its own, even though it declares no flags,
// so that `shachar config -h` prints the subcommand's help and exits 0.
func runConfigSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(configSubcommand)
	paths := fs.Bool("paths", false, "print where this repository's home-local files live, instead of the configuration")
	if code, ok := parseNoPositional(fs, argv, configUsage, stdout, stderr); !ok {
		return code
	}

	run := runConfig
	if *paths {
		run = runConfigPaths
	}
	if err := run(stdout, opts); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	return exitOK
}

// runConfig writes the resolved configuration for opts to w. --json is
// intentionally irrelevant: the text and JSON representations are the same
// document, so config always emits it.
func runConfig(w io.Writer, opts options) error {
	// resolveConfig, not buildConfig: inspecting the configuration must not create the home
	// state directory.
	cfg, err := resolveConfig(opts)
	if err != nil {
		return err
	}
	encoded, err := encodeJSONDocument(newConfigDocument(cfg))
	if err != nil {
		return err
	}
	if _, err := w.Write(encoded); err != nil {
		return err
	}
	_, err = fmt.Fprintln(w)
	return err
}

// configPathsDocument is the `config --paths` diagnostic: where this repository's home-scoped
// files live, and nothing read from them. effective_state_dir is null while a legacy migration is
// pending, since no state directory is in effect yet.
type configPathsDocument struct {
	RepoRoot          string  `json:"repo_root"`
	RepoKey           string  `json:"repo_key"`
	OwnerRepoKey      string  `json:"owner_repo_key"`
	Scope             string  `json:"scope"`
	CoreRoot          string  `json:"core_root"`
	FormulasDir       string  `json:"formulas_dir"`
	RenderedRoot      string  `json:"rendered_root"`
	UserLayerDir      string  `json:"user_layer_dir"`
	RepoLayerDir      string  `json:"repo_layer_dir"`
	LocalConfig       string  `json:"local_config"`
	DefaultStateDir   string  `json:"default_state_dir"`
	EffectiveStateDir *string `json:"effective_state_dir"`
	UsageSnapshot     string  `json:"usage_snapshot"`
	UsageWriter       string  `json:"usage_writer"`
	PendingMigration  bool    `json:"pending_migration"`
}

// runConfigPaths writes the `config --paths` document for opts to w. It is read-only and prints
// paths only: it never reads or dumps a config value, never reads the usage-writer record and
// creates nothing. A pending legacy migration is reported (pending_migration=true,
// effective_state_dir=null) rather than refused, so the operator can see where the migrated layer
// will live; any other layout failure is an error.
func runConfigPaths(w io.Writer, opts options) error {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return err
	}
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return err
	}
	plan, err := config.InspectLegacy(layout)
	if err != nil {
		return err
	}
	scope := scopeForLayout(layout)
	coreRoot, formulasDir, renderedRoot, repoLayerDir, ownerRepoKey := layout.UserCoreRoot, layout.FormulasDir, layout.UserRenderedRoot, "", ""
	switch scope {
	case scopeSource:
		coreRoot = layout.RepoRoot
		formulasDir = filepath.Join(layout.RepoRoot, ".beads", "formulas")
		renderedRoot = layout.RepoRoot
		repoLayerDir = layout.RepoLayerDir
		ownerRepoKey = layout.OwnerRepoKey
	case scopeConsumer:
		renderedRoot = filepath.Join(layout.RepoDir, config.RenderedDirName)
		repoLayerDir = layout.RepoLayerDir
		ownerRepoKey = layout.OwnerRepoKey
	}
	doc := configPathsDocument{
		RepoRoot:         layout.RepoRoot,
		RepoKey:          layout.RepoKey,
		OwnerRepoKey:     ownerRepoKey,
		Scope:            string(scope),
		CoreRoot:         coreRoot,
		FormulasDir:      formulasDir,
		RenderedRoot:     renderedRoot,
		UserLayerDir:     layout.UserLayerDir,
		RepoLayerDir:     repoLayerDir,
		LocalConfig:      layout.LocalConfigPath,
		DefaultStateDir:  layout.DefaultStateDir,
		UsageSnapshot:    layout.UsageSnapshotPath,
		UsageWriter:      layout.UsageWriterPath,
		PendingMigration: plan.Pending(),
	}
	if !plan.Pending() {
		cfg, err := resolveConfigForPaths(opts)
		if err != nil {
			return err
		}
		doc.EffectiveStateDir = &cfg.StateDir
	}
	encoded, err := encodeJSONDocument(doc)
	if err != nil {
		return err
	}
	if _, err := w.Write(encoded); err != nil {
		return err
	}
	_, err = fmt.Fprintln(w)
	return err
}

// checkConfigLayers reports the layout, legacy-state and user/home config-layer trust failures
// config.Load would (config.ResolvedLayerPaths) for the repository and --config opts name, without
// reading any layer's contents. Each failure names the refused path and reason.
func checkConfigLayers(opts options) error {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return err
	}
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return homeDirError("--config", opts.config)
		}
		explicit = expanded
	}
	_, err = config.ResolvedLayerPaths(repoRoot, explicit)
	return err
}

// resolveConfigForPaths is resolveConfig for the paths-only diagnostic, whose errors must carry no
// configuration values. Trust, layout and legacy failures are path-and-reason only by
// construction, so they pass through (ResolvedLayerPaths reports exactly those). Anything the full
// load then fails on — a decode or validation refusal that can quote the offending value, such as
// an out-of-range update.channel — is reduced to a fixed, value-free line pointing at the
// diagnostic that is allowed to show it.
func resolveConfigForPaths(opts options) (config.Config, error) {
	if err := checkConfigLayers(opts); err != nil {
		return config.Config{}, err
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return config.Config{}, fmt.Errorf("the configuration does not load, so the effective state directory cannot be shown; "+
			"run `%s config` to see why (this diagnostic prints paths only)", config.Program)
	}
	return cfg, nil
}

// configDocument is the `config` document; field order is key order. Every leaf has exactly the Go type of the config field it copies.
type configDocument struct {
	RepoRoot            string                       `json:"repo_root"`
	StateDir            string                       `json:"state_dir"`
	PollIntervalSeconds float64                      `json:"poll_interval_seconds"`
	Zellij              configZellijDocument         `json:"zellij"`
	Multiplexer         configMultiplexerDocument    `json:"multiplexer"`
	Selection           configSelectionDocument      `json:"selection"`
	Worker              configWorkerDocument         `json:"worker"`
	Antigravity         *config.Antigravity          `json:"antigravity,omitempty"`
	Worktree            configWorktreeDocument       `json:"worktree"`
	Fleet               configFleetDocument          `json:"fleet"`
	Guardrails          configGuardrailsDocument     `json:"guardrails"`
	Reap                configReapDocument           `json:"reap"`
	Reload              configReloadDocument         `json:"reload"`
	Refresh             configRefreshDocument        `json:"refresh"`
	Tracker             configTrackerDocument        `json:"tracker"`
	Stall               configStallDocument          `json:"stall"`
	Compact             configCompactDocument        `json:"compact"`
	Prompts             configPromptsDocument        `json:"prompts"`
	Usage               configUsageDocument          `json:"usage"`
	Update              configUpdateDocument         `json:"update"`
	Telemetry           configTelemetryDocument      `json:"telemetry"`
	Server              configServerDocument         `json:"server"`
	Git                 configGitDocument            `json:"git"`
	Forge               configForgeDocument          `json:"forge"`
	Notifications       configNotificationsDocument  `json:"notifications"`
	Supervisor          configSupervisorDocument     `json:"supervisor"`
	Disk                configDiskDocument           `json:"disk"`
	Registrations       []configRegistrationDocument `json:"registrations"`
	RegistryErrors      []string                     `json:"registry_errors"`
}

// configRegistrationDocument is one fleet registration as fleets.Scan read it.
type configRegistrationDocument struct {
	Domain      string  `json:"domain"`
	TabBase     string  `json:"tab_base"`
	HomePaneID  *string `json:"home_pane_id"`
	Source      string  `json:"source"`
	MaxPriority *int    `json:"max_priority"`
}

type configUpdateDocument struct {
	Channel               string `json:"channel"`
	AutoUpdate            bool   `json:"auto_update"`
	Follow                string `json:"follow"`
	SoakSeconds           int    `json:"soak_seconds"`
	RollbackKeepSnapshots int    `json:"rollback_keep_snapshots"`
}

type configServerDocument struct {
	Enabled            bool     `json:"enabled"`
	AutoStart          bool     `json:"auto_start"`
	Address            string   `json:"address"`
	TokenFile          string   `json:"token_file"`
	Mode               string   `json:"mode"`
	WorkerTags         []string `json:"worker_tags"`
	LeaseRenewInterval string   `json:"lease_renew_interval"`
}

type configGitDocument struct {
	MergeStrategy   string `json:"merge_strategy"`
	CommitSigning   string `json:"commit_signing"`
	Signoff         bool   `json:"signoff"`
	CoAuthoredBy    string `json:"co_authored_by"`
	PRTitleTemplate string `json:"pr_title_template"`
}

type configForgeDocument struct {
	Type       string                   `json:"type"`
	Host       string                   `json:"host"`
	TokenEnv   string                   `json:"token_env"`
	ReviewLoop configReviewLoopDocument `json:"review_loop"`
}

type configReviewLoopDocument struct {
	Mode                     string   `json:"mode"`
	MaxRounds                int      `json:"max_rounds"`
	IgnoreAuthors            []string `json:"ignore_authors"`
	RequireReviewerAllowlist []string `json:"require_reviewer_allowlist"`
}

// configNotificationsDocument is the [notifications] table. The webhook URL is
// a credential and is NEVER printed: webhook_url_set says only whether one is
// configured; webhook_url_env names the variable it is read from.
type configNotificationsDocument struct {
	Events        []string `json:"events"`
	Desktop       bool     `json:"desktop"`
	WebhookURLSet bool     `json:"webhook_url_set"`
	WebhookURLEnv string   `json:"webhook_url_env"`
	WebhookFormat string   `json:"webhook_format"`
	Command       []string `json:"command"`
}

// configSupervisorDocument is the local-only [supervisor] table: the pane
// launch keys, then the watches. The schema holds no secret: credential_env
// names an environment variable and endpoint forbids user info. command prints
// as [] when unset, never null.
type configSupervisorDocument struct {
	Command     []string                                  `json:"command"`
	Cwd         string                                    `json:"cwd"`
	Multiplexer string                                    `json:"multiplexer"`
	Session     string                                    `json:"session"`
	PaneName    string                                    `json:"pane_name"`
	ID          string                                    `json:"id"`
	Alerts      configSupervisorAlertsDocument            `json:"alerts"`
	Renovate    configSupervisorRenovateDocument          `json:"renovate"`
	Closeout    configSupervisorCloseoutDocument          `json:"closeout"`
	Deploy      configSupervisorDeployDocument            `json:"deploy"`
	SelfRelease configSupervisorSelfReleaseDocument       `json:"self_release"`
	Unblock     configSupervisorUnblockDocument           `json:"unblock"`
	Vault       configSupervisorVaultDocument             `json:"vault"`
	HostHygiene configSupervisorHostHygieneDocument       `json:"host_hygiene"`
	DevOps      configSupervisorDevOpsDocument            `json:"devops"`
	Defects     configSupervisorDefectsDocument           `json:"defects"`
	Security    configSupervisorSecurityDocument          `json:"security"`
	Plugins     map[string]configSupervisorPluginDocument `json:"plugins"`
}

// configSupervisorDefectsDocument is [supervisor.defects]; durations print as
// configured.
type configSupervisorDefectsDocument struct {
	Enabled                bool   `json:"enabled"`
	PollInterval           string `json:"poll_interval"`
	RetentionDays          int    `json:"retention_days"`
	DrainMode              string `json:"drain_mode"`
	MaxDrainPriority       *int   `json:"max_drain_priority"`
	MaxOpenDefectsPerRepo  int    `json:"max_open_defects_per_repo"`
	MaxDailyAutoPRsPerRepo int    `json:"max_daily_auto_prs_per_repo"`
	StormWindow            string `json:"storm_window"`
	StormThreshold         int    `json:"storm_threshold"`
	StormCooldown          string `json:"storm_cooldown"`
	MaxFixAttempts         int    `json:"max_fix_attempts"`
	RecurrenceWindow       string `json:"recurrence_window"`
	InboundRevertPoll      bool   `json:"inbound_revert_poll"`
}

// configSupervisorCloseoutDocument is [supervisor.closeout].
type configSupervisorCloseoutDocument struct {
	Enabled                bool `json:"enabled"`
	MaxRebaseRounds        int  `json:"max_rebase_rounds"`
	MaxFixRounds           int  `json:"max_fix_rounds"`
	AutoCloseResearchEpics bool `json:"auto_close_research_epics"`
	ReleasePleaseWaitMins  int  `json:"release_please_wait_minutes"`
}

// configSupervisorDeployDocument is [supervisor.deploy].
type configSupervisorDeployDocument struct {
	Enabled         bool   `json:"enabled"`
	RequireApproval bool   `json:"require_approval"`
	Persona         string `json:"persona"`
}

// configSupervisorSelfReleaseDocument is [supervisor.self_release].
type configSupervisorSelfReleaseDocument struct {
	Enabled         bool   `json:"enabled"`
	SourceRepo      string `json:"source_repo"`
	TagPrefix       string `json:"tag_prefix"`
	RequireApproval bool   `json:"require_approval"`
}

// configSupervisorUnblockDocument is [supervisor.unblock]; transient_patterns
// prints as [] when empty, never null.
type configSupervisorUnblockDocument struct {
	Enabled             bool     `json:"enabled"`
	PollIntervalSeconds int      `json:"poll_interval_seconds"`
	MaxAutoClearsPerRun int      `json:"max_auto_clears_per_run"`
	StallMinutes        int      `json:"stall_minutes"`
	MaxBranchResets     int      `json:"max_branch_resets"`
	AutoAdmitBlockers   bool     `json:"auto_admit_blockers"`
	TransientPatterns   []string `json:"transient_patterns"`
}

// configSupervisorVaultDocument is [supervisor.vault].
// address and token_file are as configured (token_file is a path, not expanded).
type configSupervisorVaultDocument struct {
	Enabled                 bool   `json:"enabled"`
	Address                 string `json:"address"`
	TokenFile               string `json:"token_file"`
	RenewIntervalMinutes    int    `json:"renew_interval_minutes"`
	EscalateInteractiveAuth bool   `json:"escalate_interactive_auth"`
}

// configSupervisorHostHygieneDocument is [supervisor.host_hygiene].
type configSupervisorHostHygieneDocument struct {
	Enabled       bool   `json:"enabled"`
	TmpDir        string `json:"tmp_dir"`
	PrunePercent  int    `json:"prune_percent"`
	AlertPercent  int    `json:"alert_percent"`
	MinAgeMinutes int    `json:"min_age_minutes"`
}

// configSupervisorDevOpsDocument is [supervisor.devops]; ingest_token_file is
// the configured path (not expanded) and ingest_token_env is the variable name.
type configSupervisorDevOpsDocument struct {
	Enabled             bool    `json:"enabled"`
	PollIntervalMinutes int     `json:"poll_interval_minutes"`
	RetentionDays       int     `json:"retention_days"`
	MaxOpenBeadsPerRepo int     `json:"max_open_beads_per_repo"`
	CooldownHours       int     `json:"cooldown_hours"`
	DrainMode           string  `json:"drain_mode"`
	MaxDrainPriority    *int    `json:"max_drain_priority"`
	ParentEpic          string  `json:"parent_epic"`
	CPDMinSamples       int     `json:"cpd_min_samples"`
	CPDWindowSize       int     `json:"cpd_window_size"`
	CPDMaxPValue        float64 `json:"cpd_max_p_value"`
	CPDMinRelativeDelta float64 `json:"cpd_min_relative_delta"`
	CPDMinAbsoluteMS    float64 `json:"cpd_min_absolute_ms"`
	IngestURL           string  `json:"ingest_url"`
	IngestTokenFile     string  `json:"ingest_token_file"`
	IngestTokenEnv      string  `json:"ingest_token_env"`
}

// configSupervisorSecurityDocument is [supervisor.security].
type configSupervisorSecurityDocument struct {
	Enabled             bool   `json:"enabled"`
	PollIntervalMinutes int    `json:"poll_interval_minutes"`
	PollGitHub          bool   `json:"poll_github"`
	MinSeverity         string `json:"min_severity"`
	MaxOpenBeads        int    `json:"max_open_beads"`
	MergeMethod         string `json:"merge_method"`
	AuditEnabled        bool   `json:"audit_enabled"`
	AuditIntervalDays   int    `json:"audit_interval_days"`
}

// configSupervisorPluginDocument is [supervisor.plugins.<name>] as configured
// (the skill path is not expanded); command prints as [] and config as {} when
// empty, never null.
type configSupervisorPluginDocument struct {
	Enabled         bool           `json:"enabled"`
	Skill           string         `json:"skill"`
	When            string         `json:"when"`
	Notes           string         `json:"notes"`
	Command         []string       `json:"command"`
	IntervalSeconds int            `json:"interval_seconds"`
	Config          map[string]any `json:"config"`
}

// configSupervisorRenovateDocument is [supervisor.renovate]; authors and labels
// print as [] when empty, never null.
type configSupervisorRenovateDocument struct {
	Enabled             bool     `json:"enabled"`
	PollIntervalMinutes int      `json:"poll_interval_minutes"`
	AutoMergeMajors     bool     `json:"auto_merge_majors"`
	MergeMethod         string   `json:"merge_method"`
	MaxFixAttempts      int      `json:"max_fix_attempts"`
	Authors             []string `json:"authors"`
	Labels              []string `json:"labels"`
}

type configSupervisorAlertsDocument struct {
	Enabled             bool                                 `json:"enabled"`
	PollIntervalSeconds int                                  `json:"poll_interval_seconds"`
	LookbackHours       int                                  `json:"lookback_hours"`
	DrainMode           string                               `json:"drain_mode"`
	MaxDrainPriority    *int                                 `json:"max_drain_priority"`
	Sources             map[string]configAlertSourceDocument `json:"sources"`
}

type configAlertSourceDocument struct {
	Enabled          bool                     `json:"enabled"`
	Provider         string                   `json:"provider"`
	Transport        string                   `json:"transport"`
	Server           string                   `json:"server"`
	Command          []string                 `json:"command"`
	Endpoint         string                   `json:"endpoint"`
	CredentialEnv    string                   `json:"credential_env"`
	OIDC             *alertSourceOIDCDocument `json:"oidc,omitempty"`
	ChannelPatterns  []string                 `json:"channel_patterns"`
	ExcludeChannels  []string                 `json:"exclude_channels"`
	TargetRepo       string                   `json:"target_repo"`
	ChannelRepos     map[string]string        `json:"channel_repos"`
	DrainMode        string                   `json:"drain_mode"`
	MaxDrainPriority *int                     `json:"max_drain_priority"`
	ParentEpic       string                   `json:"parent_epic"`
}

func newConfigSupervisorDocument(s config.Supervisor) configSupervisorDocument {
	sources := make(map[string]configAlertSourceDocument, len(s.Alerts.Sources))
	for name, src := range s.Alerts.Sources {
		sources[name] = configAlertSourceDocument{
			Enabled:          src.Enabled,
			Provider:         src.Provider,
			Transport:        src.Transport,
			Server:           src.Server,
			Command:          nonNilStrings(src.Command),
			Endpoint:         src.Endpoint,
			CredentialEnv:    src.CredentialEnv,
			OIDC:             projectAlertSourceOIDC(src.OIDC),
			ChannelPatterns:  nonNilStrings(src.ChannelPatterns),
			ExcludeChannels:  nonNilStrings(src.ExcludeChannels),
			TargetRepo:       src.TargetRepo,
			ChannelRepos:     nonNilEnv(src.ChannelRepos),
			DrainMode:        src.DrainMode,
			MaxDrainPriority: src.MaxDrainPriority,
			ParentEpic:       src.ParentEpic,
		}
	}
	plugins := make(map[string]configSupervisorPluginDocument, len(s.Plugins))
	for name, p := range s.Plugins {
		pluginConfig := p.Config
		if pluginConfig == nil {
			pluginConfig = map[string]any{}
		}
		plugins[name] = configSupervisorPluginDocument{
			Enabled: p.Enabled, Skill: p.Skill, When: p.When, Notes: p.Notes,
			Command: nonNilStrings(p.Command), IntervalSeconds: p.IntervalSeconds, Config: pluginConfig,
		}
	}
	return configSupervisorDocument{
		Command:     nonNilStrings(s.Command),
		Cwd:         s.Cwd,
		Multiplexer: s.Multiplexer,
		Session:     s.Session,
		PaneName:    s.PaneName,
		ID:          s.ID,
		Alerts: configSupervisorAlertsDocument{
			Enabled:             s.Alerts.Enabled,
			PollIntervalSeconds: s.Alerts.PollIntervalSeconds,
			LookbackHours:       s.Alerts.LookbackHours,
			DrainMode:           s.Alerts.DrainMode,
			MaxDrainPriority:    s.Alerts.MaxDrainPriority,
			Sources:             sources,
		},
		Renovate: newConfigSupervisorRenovateDocument(s.Renovate),
		Closeout: configSupervisorCloseoutDocument{
			Enabled:                s.Closeout.Enabled,
			MaxRebaseRounds:        s.Closeout.MaxRebaseRounds,
			MaxFixRounds:           s.Closeout.MaxFixRounds,
			AutoCloseResearchEpics: s.Closeout.AutoCloseResearchEpics,
			ReleasePleaseWaitMins:  s.Closeout.ReleasePleaseWaitMins,
		},
		Deploy: configSupervisorDeployDocument(s.Deploy),
		SelfRelease: configSupervisorSelfReleaseDocument{
			Enabled:         s.SelfRelease.Enabled,
			SourceRepo:      s.SelfRelease.SourceRepo,
			TagPrefix:       s.SelfRelease.TagPrefix,
			RequireApproval: s.SelfRelease.RequireApproval,
		},
		Unblock: configSupervisorUnblockDocument{
			Enabled:             s.Unblock.Enabled,
			PollIntervalSeconds: s.Unblock.PollIntervalSeconds,
			MaxAutoClearsPerRun: s.Unblock.MaxAutoClearsPerRun,
			StallMinutes:        s.Unblock.StallMinutes,
			MaxBranchResets:     s.Unblock.MaxBranchResets,
			AutoAdmitBlockers:   s.Unblock.AutoAdmitBlockers,
			TransientPatterns:   nonNilStrings(s.Unblock.TransientPatterns),
		},
		Vault:       configSupervisorVaultDocument(s.Vault),
		HostHygiene: configSupervisorHostHygieneDocument(s.HostHygiene),
		DevOps:      configSupervisorDevOpsDocument(s.DevOps),
		Defects:     configSupervisorDefectsDocument(s.Defects),
		Security:    configSupervisorSecurityDocument(s.Security),
		Plugins:     plugins,
	}
}

// configTelemetryDocument is the [telemetry] table. It holds no credential
// and no value that could be one: only where the ingest token is read from
// (credential_source names the kind; vault_*, credential_env and
// credential_file say where) and where telemetry is sent.
//
// The first five fields are the pre-independence document, unchanged in order
// and meaning; every later field is additive. Endpoints print in full, exactly
// as otlp_endpoint always has (validation admits no user info, so an endpoint
// carries no secret). NEVER printed: credential_prefix, the values of
// [telemetry.headers] (header_names lists names only) and the values of
// [telemetry.attributes] (attribute_keys lists keys only, one sorted list
// across the local and committed layers).
type configTelemetryDocument struct {
	OTLPEndpoint     string   `json:"otlp_endpoint"`
	OTLPProtocol     string   `json:"otlp_protocol"`
	VaultAddress     string   `json:"vault_address"`
	VaultSecret      string   `json:"vault_secret"`
	VaultField       string   `json:"vault_field"`
	Enabled          bool     `json:"enabled"`
	TracesEndpoint   string   `json:"traces_endpoint"`
	MetricsEndpoint  string   `json:"metrics_endpoint"`
	LogsEndpoint     string   `json:"logs_endpoint"`
	TracesEnabled    bool     `json:"traces_enabled"`
	MetricsEnabled   bool     `json:"metrics_enabled"`
	LogsEnabled      bool     `json:"logs_enabled"`
	CredentialSource string   `json:"credential_source"`
	CredentialEnv    string   `json:"credential_env"`
	CredentialFile   string   `json:"credential_file"`
	CredentialHeader string   `json:"credential_header"`
	HeaderNames      []string `json:"header_names"`
	AttributeKeys    []string `json:"attribute_keys"`
	LocalLogMaxBytes int64    `json:"local_log_max_bytes"`
}

type configZellijDocument struct {
	MaxPanes         int    `json:"max_panes"`
	SlavesTabSuffix  string `json:"slaves_tab_suffix"`
	NeedsInputMarker string `json:"needs_input_marker"`
	BlockedMarker    string `json:"blocked_marker"`
	ExhaustedMarker  string `json:"exhausted_marker"`
	StalledMarker    string `json:"stalled_marker"`
	TitleMaxLength   int    `json:"title_max_length"`
	Session          string `json:"session"`
}

type configMultiplexerDocument struct {
	Backend     string `json:"backend"`
	PanesPerTab int    `json:"panes_per_tab"`
	Space       string `json:"space"`
}

type configSelectionDocument struct {
	IncludeLabels   []string `json:"include_labels"`
	DomainDimension string   `json:"domain_dimension"`
	Domain          string   `json:"domain"`
	RequireDomain   bool     `json:"require_domain"`
	ExcludeLabels   []string `json:"exclude_labels"`
	AllowedStatuses []string `json:"allowed_statuses"`
	MaxPriority     int      `json:"max_priority"`
	BeadIDPattern   string   `json:"bead_id_pattern"`
}

// configWorkerDocument is the one hand-built section: command, env and
// limits, deliberately not wrapper. research_command is Go-only and sits
// beside the command it mirrors; so does orchestrator_persona, the persona
// every Build pane's {model} and {effort} come from; research_persona is the
// same for scheduler-dispatched Research panes.
type configWorkerDocument struct {
	Harness             string                  `json:"harness"`
	Harnesses           []string                `json:"harnesses"`
	Command             []string                `json:"command"`
	ResearchCommand     []string                `json:"research_command"`
	ResearchPersona     string                  `json:"research_persona"`
	OrchestratorPersona string                  `json:"orchestrator_persona"`
	Env                 map[string]string       `json:"env"`
	Limits              configLimitsDocument    `json:"limits"`
	EnvPolicy           configEnvPolicyDocument `json:"env_policy"`
	Sandbox             configSandboxDocument   `json:"sandbox"`
}

type configEnvPolicyDocument struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"`
	Deny  []string `json:"deny"`
}

type configSandboxDocument struct {
	Backend              string   `json:"backend"`
	Network              string   `json:"network"`
	Proxy                string   `json:"proxy"`
	ExtraROPaths         []string `json:"extra_ro_paths"`
	ExtraRWPaths         []string `json:"extra_rw_paths"`
	AllowCredentialPaths []string `json:"allow_credential_paths"`
	AllowHostPorts       []int    `json:"allow_host_ports"`
	Command              []string `json:"command"`
}

type configLimitsDocument struct {
	Cpu           bool   `json:"cpu"`
	ReserveCores  int    `json:"reserve_cores"`
	Nice          int    `json:"nice"`
	Cgroup        bool   `json:"cgroup"`
	MemoryHigh    string `json:"memory_high"`
	MemoryMax     string `json:"memory_max"`
	MemorySwapMax string `json:"memory_swap_max"`
}

type configWorktreeDocument struct {
	Enabled               bool       `json:"enabled"`
	Root                  string     `json:"root"`
	NameTemplate          string     `json:"name_template"`
	BranchTemplate        string     `json:"branch_template"`
	BaseRef               string     `json:"base_ref"`
	CopyPaths             []string   `json:"copy_paths"`
	SetupCommands         [][]string `json:"setup_commands"`
	RemoveOnArchive       bool       `json:"remove_on_archive"`
	SweepEnabled          bool       `json:"sweep_enabled"`
	SweepGraceDays        int        `json:"sweep_grace_days"`
	SweepRefRetentionDays int        `json:"sweep_ref_retention_days"`
	EpicBranchTemplate    string     `json:"epic_branch_template"`
	StripArtifactsEnabled bool       `json:"strip_artifacts_enabled"`
	ArtifactDirs          []string   `json:"artifact_dirs"`
}

type configDiskDocument struct {
	Enabled                        bool    `json:"enabled"`
	HygieneIntervalMinutes         int     `json:"hygiene_interval_minutes"`
	SoftMinFreeGiB                 float64 `json:"soft_min_free_gib"`
	SoftMinFreePercent             float64 `json:"soft_min_free_percent"`
	SoftMinFreeInodePercent        float64 `json:"soft_min_free_inode_percent"`
	HardMinFreeGiB                 float64 `json:"hard_min_free_gib"`
	HardMinFreePercent             float64 `json:"hard_min_free_percent"`
	HardMinFreeInodePercent        float64 `json:"hard_min_free_inode_percent"`
	RecoveryHysteresisGiB          float64 `json:"recovery_hysteresis_gib"`
	RecoveryHysteresisInodePercent float64 `json:"recovery_hysteresis_inode_percent"`
	CacheMaxAgeDays                int     `json:"cache_max_age_days"`
	GoCacheMaxGiB                  float64 `json:"gocache_max_gib"`
	GolangCILintCacheMaxGiB        float64 `json:"golangci_lint_cache_max_gib"`
	UVCacheMaxGiB                  float64 `json:"uv_cache_max_gib"`
	NPMCacheMaxGiB                 float64 `json:"npm_cache_max_gib"`
	ArchiveMaxDays                 int     `json:"archive_max_days"`
	ArchiveMaxGiB                  float64 `json:"archive_max_gib"`
	HandoffArchiveMaxDays          int     `json:"handoff_archive_max_days"`
	BenchMaxRuns                   int     `json:"bench_max_runs"`
	BenchMaxDays                   int     `json:"bench_max_days"`
	BenchMaxGiB                    float64 `json:"bench_max_gib"`
	GitMaintenanceEnabled          bool    `json:"git_maintenance_enabled"`
	GitMaintenanceIntervalHours    int     `json:"git_maintenance_interval_hours"`
	TmpDir                         string  `json:"tmp_dir"`
	TmpMinAgeMinutes               int     `json:"tmp_min_age_minutes"`
}

type configFleetDocument struct {
	Slice         string `json:"slice"`
	MemoryHigh    string `json:"memory_high"`
	MemorySwapMax string `json:"memory_swap_max"`
}

type configGuardrailsDocument struct {
	RequireWorktree        bool     `json:"require_worktree"`
	NeverUnattended        []string `json:"never_unattended"`
	MaxSpawnsPerTick       int      `json:"max_spawns_per_tick"`
	SilentPaneSeconds      float64  `json:"silent_pane_seconds"`
	DeadWorkerAttempts     int      `json:"dead_worker_attempts"`
	DeadWorkerGraceSeconds float64  `json:"dead_worker_grace_seconds"`
	MinMemoryAvailableMB   float64  `json:"min_memory_available_mb"`
	MaxMemoryPressure      float64  `json:"max_memory_pressure"`
}

type configReapDocument struct {
	RequirePRMerged bool `json:"require_pr_merged"`
}

type configReloadDocument struct {
	Enabled bool `json:"enabled"`
}

type configRefreshDocument struct {
	Enabled         bool     `json:"enabled"`
	IntervalSeconds float64  `json:"interval_seconds"`
	Paths           []string `json:"paths"`
	IncludeRepoRoot bool     `json:"include_repo_root"`

	MainSyncTimeoutSeconds float64 `json:"main_sync_timeout_seconds"`
}

type configTrackerDocument struct {
	CommitIntervalSeconds float64                       `json:"commit_interval_seconds"`
	External              configTrackerExternalDocument `json:"external"`
}

type configTrackerExternalDocument struct {
	Adapter      string   `json:"adapter"`
	FetchCommand []string `json:"fetch_command"`
	SyncCommand  []string `json:"sync_command"`
}

type configStallDocument struct {
	Enabled                 bool    `json:"enabled"`
	GraceSeconds            float64 `json:"grace_seconds"`
	FirstReportGraceSeconds float64 `json:"first_report_grace_seconds"`
	SettleSeconds           float64 `json:"settle_seconds"`
}

type configCompactDocument struct {
	Enabled              bool     `json:"enabled"`
	OnBeadClosed         bool     `json:"on_bead_closed"`
	TokenThreshold       int      `json:"token_threshold"`
	TokensCommand        []string `json:"tokens_command"`
	ResetLine            string   `json:"reset_line"`
	SkillCommand         string   `json:"skill_command"`
	SettlePollSeconds    float64  `json:"settle_poll_seconds"`
	SettleTimeoutSeconds float64  `json:"settle_timeout_seconds"`
	CooldownSeconds      float64  `json:"cooldown_seconds"`
}

type configPromptsDocument struct {
	Supervisor []string `json:"supervisor"`
	Worker     []string `json:"worker"`
}

type configUsageDocument struct {
	Mode                string          `json:"mode"`
	AuthFile            string          `json:"auth_file"`
	AuthKey             string          `json:"auth_key"`
	AuthKeys            []string        `json:"auth_keys"`
	ProviderWeights     map[string]int  `json:"provider_weights"`
	DiscoverAccounts    bool            `json:"discover_accounts"`
	PollSeconds         float64         `json:"poll_seconds"`
	StaleAfterSeconds   float64         `json:"stale_after_seconds"`
	HandoffGraceSeconds float64         `json:"handoff_grace_seconds"`
	AgyFallback         string          `json:"agy_fallback"`
	APIBudget           configAPIBudget `json:"api_budget"`
}

type configAPIBudget struct {
	MaxUSDPerRun       float64 `json:"max_usd_per_run"`
	MaxUSDPerDay       float64 `json:"max_usd_per_day"`
	MaxTokensPerRun    int64   `json:"max_tokens_per_run"`
	MaxTokensPerDay    int64   `json:"max_tokens_per_day"`
	WarnRatio          float64 `json:"warn_ratio"`
	BackoffBaseSeconds float64 `json:"backoff_base_seconds"`
	BackoffMaxSeconds  float64 `json:"backoff_max_seconds"`
}

// newConfigDocument builds the top-level document from cfg, in the field order
// of the structs above.
func newConfigDocument(cfg config.Config) configDocument {
	regs, registryErrors := fleets.Scan(cfg.StateDir)
	// The repository has one fleet, so the registry holds one registration; a
	// leftover written by an earlier binary is listed as it is, never hidden.
	registrations := make([]configRegistrationDocument, 0, len(regs))
	for _, reg := range regs {
		registrations = append(registrations, configRegistrationDocument{Domain: reg.Domain, TabBase: reg.TabBase,
			HomePaneID: reg.HomePaneID, Source: reg.Source, MaxPriority: reg.MaxPriority})
	}

	return configDocument{
		RepoRoot:            cfg.RepoRoot,
		StateDir:            cfg.StateDir,
		PollIntervalSeconds: cfg.PollIntervalSeconds,
		Zellij: configZellijDocument{
			MaxPanes:         cfg.Zellij.MaxPanes,
			SlavesTabSuffix:  cfg.Zellij.SlavesTabSuffix,
			NeedsInputMarker: cfg.Zellij.NeedsInputMarker,
			BlockedMarker:    cfg.Zellij.BlockedMarker,
			ExhaustedMarker:  cfg.Zellij.ExhaustedMarker,
			StalledMarker:    cfg.Zellij.StalledMarker,
			TitleMaxLength:   cfg.Zellij.TitleMaxLength,
			Session:          cfg.Zellij.Session,
		},
		Multiplexer: configMultiplexerDocument{
			Backend:     cfg.Multiplexer.Backend,
			PanesPerTab: cfg.Multiplexer.PanesPerTab,
			Space:       cfg.Multiplexer.Space,
		},
		Selection: configSelectionDocument{
			IncludeLabels:   nonNilStrings(cfg.Selection.IncludeLabels),
			DomainDimension: cfg.Selection.DomainDimension,
			Domain:          cfg.Selection.Domain,
			RequireDomain:   cfg.Selection.RequireDomain,
			ExcludeLabels:   nonNilStrings(cfg.Selection.ExcludeLabels),
			AllowedStatuses: nonNilStrings(cfg.Selection.AllowedStatuses),
			MaxPriority:     cfg.Selection.MaxPriority,
			BeadIDPattern:   cfg.Selection.BeadIDPattern,
		},
		Worker: configWorkerDocument{
			Harness:             cfg.Worker.Harness,
			Harnesses:           nonNilStrings(cfg.Worker.HarnessList()),
			Command:             nonNilStrings(cfg.Worker.Command),
			ResearchCommand:     nonNilStrings(cfg.Worker.ResearchCommand),
			ResearchPersona:     cfg.Worker.ResearchPersona,
			OrchestratorPersona: cfg.Worker.OrchestratorPersona,
			Env:                 nonNilEnv(cfg.Worker.Env),
			Limits: configLimitsDocument{
				Cpu:           cfg.Worker.Limits.Cpu,
				ReserveCores:  cfg.Worker.Limits.ReserveCores,
				Nice:          cfg.Worker.Limits.Nice,
				Cgroup:        cfg.Worker.Limits.Cgroup,
				MemoryHigh:    cfg.Worker.Limits.MemoryHigh,
				MemoryMax:     cfg.Worker.Limits.MemoryMax,
				MemorySwapMax: cfg.Worker.Limits.MemorySwapMax,
			},
			EnvPolicy: configEnvPolicyDocument{
				Mode:  cfg.Worker.EnvPolicy.Mode,
				Allow: nonNilStrings(cfg.Worker.EnvPolicy.Allow),
				Deny:  nonNilStrings(cfg.Worker.EnvPolicy.Deny),
			},
			Sandbox: configSandboxDocument{
				Backend:              cfg.Worker.Sandbox.Backend,
				Network:              cfg.Worker.Sandbox.Network,
				Proxy:                redactURLUserinfo(cfg.Worker.Sandbox.Proxy),
				ExtraROPaths:         nonNilStrings(cfg.Worker.Sandbox.ExtraROPaths),
				ExtraRWPaths:         nonNilStrings(cfg.Worker.Sandbox.ExtraRWPaths),
				AllowCredentialPaths: nonNilStrings(cfg.Worker.Sandbox.AllowCredentialPaths),
				AllowHostPorts:       nonNilInts(cfg.Worker.Sandbox.AllowHostPorts),
				Command:              nonNilStrings(cfg.Worker.Sandbox.Command),
			},
		},
		Worktree: configWorktreeDocument{
			Enabled:               cfg.Worktree.Enabled,
			Root:                  cfg.Worktree.Root,
			NameTemplate:          cfg.Worktree.NameTemplate,
			BranchTemplate:        cfg.Worktree.BranchTemplate,
			BaseRef:               cfg.Worktree.BaseRef,
			CopyPaths:             nonNilStrings(cfg.Worktree.CopyPaths),
			SetupCommands:         nonNilArgvs(cfg.Worktree.SetupCommands),
			RemoveOnArchive:       cfg.Worktree.RemoveOnArchive,
			SweepEnabled:          cfg.Worktree.SweepEnabled,
			SweepGraceDays:        cfg.Worktree.SweepGraceDays,
			SweepRefRetentionDays: cfg.Worktree.SweepRefRetentionDays,
			EpicBranchTemplate:    cfg.Worktree.EpicBranchTemplate,
			StripArtifactsEnabled: cfg.Worktree.StripArtifactsEnabled,
			ArtifactDirs:          nonNilStrings(cfg.Worktree.ArtifactDirs),
		},
		Fleet: configFleetDocument{
			Slice:         cfg.Fleet.Slice,
			MemoryHigh:    cfg.Fleet.MemoryHigh,
			MemorySwapMax: cfg.Fleet.MemorySwapMax,
		},
		Guardrails: configGuardrailsDocument{
			RequireWorktree:        cfg.Guardrails.RequireWorktree,
			NeverUnattended:        nonNilStrings(cfg.Guardrails.NeverUnattended),
			MaxSpawnsPerTick:       cfg.Guardrails.MaxSpawnsPerTick,
			SilentPaneSeconds:      cfg.Guardrails.SilentPaneSeconds,
			DeadWorkerAttempts:     cfg.Guardrails.DeadWorkerAttempts,
			DeadWorkerGraceSeconds: cfg.Guardrails.DeadWorkerGraceSeconds,
			MinMemoryAvailableMB:   cfg.Guardrails.MinMemoryAvailableMB,
			MaxMemoryPressure:      cfg.Guardrails.MaxMemoryPressure,
		},
		Reap:   configReapDocument{RequirePRMerged: cfg.Reap.RequirePRMerged},
		Reload: configReloadDocument{Enabled: cfg.Reload.Enabled},
		Refresh: configRefreshDocument{
			Enabled:         cfg.Refresh.Enabled,
			IntervalSeconds: cfg.Refresh.IntervalSeconds,
			Paths:           nonNilStrings(cfg.Refresh.Paths),
			IncludeRepoRoot: cfg.Refresh.IncludeRepoRoot,

			MainSyncTimeoutSeconds: cfg.Refresh.MainSyncTimeoutSeconds,
		},
		Tracker: configTrackerDocument{
			CommitIntervalSeconds: cfg.Tracker.CommitIntervalSeconds,
			External: configTrackerExternalDocument{
				Adapter:      cfg.Tracker.External.Adapter,
				FetchCommand: nonNilStrings(cfg.Tracker.External.FetchCommand),
				SyncCommand:  nonNilStrings(cfg.Tracker.External.SyncCommand),
			},
		},
		Stall: configStallDocument{
			Enabled:                 cfg.Stall.Enabled,
			GraceSeconds:            cfg.Stall.GraceSeconds,
			FirstReportGraceSeconds: cfg.Stall.FirstReportGraceSeconds,
			SettleSeconds:           cfg.Stall.SettleSeconds,
		},
		Compact: configCompactDocument{
			Enabled:              cfg.Compact.Enabled,
			OnBeadClosed:         cfg.Compact.OnBeadClosed,
			TokenThreshold:       cfg.Compact.TokenThreshold,
			TokensCommand:        nonNilStrings(cfg.Compact.TokensCommand),
			ResetLine:            cfg.Compact.ResetLine,
			SkillCommand:         cfg.Compact.SkillCommand,
			SettlePollSeconds:    cfg.Compact.SettlePollSeconds,
			SettleTimeoutSeconds: cfg.Compact.SettleTimeoutSeconds,
			CooldownSeconds:      cfg.Compact.CooldownSeconds,
		},
		Prompts: configPromptsDocument{
			Supervisor: nonNilStrings(cfg.Prompts.Supervisor),
			Worker:     nonNilStrings(cfg.Prompts.Worker),
		},
		Antigravity: antigravityDocument(cfg),
		Usage: configUsageDocument{
			Mode:                cfg.Usage.Mode,
			AuthFile:            cfg.Usage.AuthFile,
			AuthKey:             cfg.Usage.AuthKey,
			AuthKeys:            cfg.Usage.AuthKeys,
			ProviderWeights:     cfg.Usage.ProviderWeights,
			DiscoverAccounts:    cfg.Usage.DiscoverAccounts,
			PollSeconds:         cfg.Usage.PollSeconds,
			StaleAfterSeconds:   cfg.Usage.StaleAfterSeconds,
			HandoffGraceSeconds: cfg.Usage.HandoffGraceSeconds,
			AgyFallback:         cfg.Usage.AgyFallback,
			APIBudget:           configAPIBudget(cfg.Usage.APIBudget),
		},
		Update: configUpdateDocument{
			Channel: cfg.Update.Channel, AutoUpdate: cfg.Update.AutoUpdate, Follow: cfg.Update.Follow,
			SoakSeconds: cfg.Update.SoakSeconds, RollbackKeepSnapshots: cfg.Update.RollbackKeepSnapshots,
		},
		Telemetry: configTelemetryDocument{
			OTLPEndpoint: cfg.Telemetry.OTLPEndpoint,
			OTLPProtocol: cfg.Telemetry.OTLPProtocol,
			VaultAddress: cfg.Telemetry.VaultAddress,
			VaultSecret:  cfg.Telemetry.VaultSecret,
			VaultField:   cfg.Telemetry.VaultField,

			Enabled:          cfg.Telemetry.Enabled,
			TracesEndpoint:   cfg.Telemetry.TracesEndpoint,
			MetricsEndpoint:  cfg.Telemetry.MetricsEndpoint,
			LogsEndpoint:     cfg.Telemetry.LogsEndpoint,
			TracesEnabled:    cfg.Telemetry.TracesEnabled,
			MetricsEnabled:   cfg.Telemetry.MetricsEnabled,
			LogsEnabled:      cfg.Telemetry.LogsEnabled,
			CredentialSource: cfg.Telemetry.CredentialSource(),
			CredentialEnv:    cfg.Telemetry.CredentialEnv,
			CredentialFile:   cfg.Telemetry.CredentialFile,
			CredentialHeader: cfg.Telemetry.CredentialHeader,
			HeaderNames:      sortedKeys(cfg.Telemetry.Headers),
			AttributeKeys:    sortedKeys(cfg.Telemetry.LocalAttributes, cfg.Telemetry.CommittedAttributes),
			LocalLogMaxBytes: cfg.Telemetry.LocalLogMaxBytes,
		},
		Server: configServerDocument{
			Enabled:            cfg.Server.Enabled,
			AutoStart:          cfg.Server.AutoStart,
			Address:            cfg.Server.Address,
			TokenFile:          cfg.Server.TokenFile,
			Mode:               cfg.Server.Mode,
			WorkerTags:         nonNilStrings(cfg.Server.WorkerTags),
			LeaseRenewInterval: cfg.Server.LeaseRenewInterval,
		},
		Git: configGitDocument(cfg.Git),
		Forge: configForgeDocument{
			Type:     cfg.Forge.Type,
			Host:     cfg.Forge.Host,
			TokenEnv: cfg.Forge.TokenEnv,
			ReviewLoop: configReviewLoopDocument{
				Mode:                     cfg.Forge.ReviewLoop.Mode,
				MaxRounds:                cfg.Forge.ReviewLoop.MaxRounds,
				IgnoreAuthors:            nonNilStrings(cfg.Forge.ReviewLoop.IgnoreAuthors),
				RequireReviewerAllowlist: nonNilStrings(cfg.Forge.ReviewLoop.RequireReviewerAllowlist),
			},
		},
		Notifications: configNotificationsDocument{
			Events:        nonNilStrings(cfg.Notifications.Events),
			Desktop:       cfg.Notifications.Desktop,
			WebhookURLSet: cfg.Notifications.WebhookURL != "",
			WebhookURLEnv: cfg.Notifications.WebhookURLEnv,
			WebhookFormat: cfg.Notifications.WebhookFormat,
			Command:       nonNilStrings(cfg.Notifications.Command),
		},
		Supervisor:     newConfigSupervisorDocument(cfg.Supervisor),
		Disk:           configDiskDocument(cfg.Disk),
		Registrations:  registrations,
		RegistryErrors: nonNilStrings(registryErrors),
	}
}

func newConfigSupervisorRenovateDocument(r config.SupervisorRenovate) configSupervisorRenovateDocument {
	return configSupervisorRenovateDocument{
		Enabled:             r.Enabled,
		PollIntervalMinutes: r.PollIntervalMinutes,
		AutoMergeMajors:     r.AutoMergeMajors,
		MergeMethod:         r.MergeMethod,
		MaxFixAttempts:      r.MaxFixAttempts,
		Authors:             nonNilStrings(r.Authors),
		Labels:              nonNilStrings(r.Labels),
	}
}

// sortedKeys returns the keys of every map, deduplicated and sorted, never
// nil. Values are deliberately not reachable from here.
func sortedKeys(maps ...map[string]string) []string {
	seen := map[string]struct{}{}
	for _, m := range maps {
		for k := range m {
			seen[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// redactURLUserinfo replaces any user:password@ in raw with "redacted@" so a credential-bearing
// URL is never printed. A value that does not parse is dropped rather than echoed.
func redactURLUserinfo(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.User != nil {
		u.User = url.User("redacted")
	}
	return u.String()
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func nonNilInts(values []int) []int {
	if values == nil {
		return []int{}
	}
	return values
}

func nonNilArgvs(rows [][]string) [][]string {
	out := make([][]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, nonNilStrings(row))
	}
	return out
}

func nonNilEnv(env map[string]string) map[string]string {
	if env == nil {
		return map[string]string{}
	}
	return env
}

// configUsage writes the `config` subcommand's own usage to w.
//
// Its one option is --paths; every other flag is global and belongs before
// the subcommand, which the text says since an unexplained split otherwise
// reads as an omission.
func configUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] config [--paths]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Print the resolved configuration as JSON.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --paths  print where this repository's home-local config and state live\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "           (paths only, never config values) instead of the configuration\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "The global options go BEFORE the subcommand, e.g.\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "`%s --repo /path --json config`.\n", config.Program); err != nil {
		return
	}
}

func antigravityDocument(cfg config.Config) *config.Antigravity {
	if !cfg.Antigravity.Equal(config.DefaultAntigravity()) {
		return &cfg.Antigravity
	}
	return nil
}
