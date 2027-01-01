package hubcmd

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// maxSupervisorConfigBytes bounds a --supervisor-config file.
const maxSupervisorConfigBytes = 256 << 10

// Defaults and bounds of the trusted --supervisor-config.
const (
	// DefaultReleaseWatchInterval is how often the release-train watcher
	// looks for a newly cut .0 release when [release_train] watch is on.
	DefaultReleaseWatchInterval = 5 * time.Minute
	// DefaultBranchSyncInterval is how often the branch syncer checks held PRs
	// when [release_train] sync_held_prs is on.
	DefaultBranchSyncInterval = hubsupervisor.DefaultBranchSyncInterval
	// workerTokenTTLMargin is added to --lease-ttl for a worker's Vault token
	// when [vault] sets no lease_token_ttl.
	workerTokenTTLMargin  = 2 * time.Minute
	minVaultRenewInterval = time.Minute
	maxVaultRenewInterval = 24 * time.Hour

	minAlertPollInterval    = 60 * time.Second
	maxAlertPollInterval    = 24 * time.Hour
	minNoiseRewakeCooldown  = time.Minute
	maxNoiseRewakeCooldown  = 168 * time.Hour
	maxNoiseRewakeThreshold = 1000

	minDevOpsPollInterval = 5 * time.Minute
	maxDevOpsPollInterval = 24 * time.Hour
	minDevOpsCooldown     = time.Hour
	maxDevOpsCooldown     = 168 * time.Hour

	// [release_prs] defaults and bounds.
	DefaultReleasePRsInterval    = hubsupervisor.DefaultReleasePRsInterval
	DefaultReleasePRNudgeAfter   = hubsupervisor.DefaultReleasePRNudgeAfter
	DefaultReleasePRSyncCooldown = hubsupervisor.DefaultReleasePRSyncCooldown
	maxReleasePRsInterval        = time.Hour
	maxReleasePRNudgeAfter       = 30 * time.Minute
	maxReleasePRSyncCooldown     = 30 * time.Minute
	minReleaseTimeoutMinutes     = 1
	maxReleaseTimeoutMinutes     = 240

	// [release_pipeline] defaults and bounds.
	DefaultReleasePipelineInterval     = hubsupervisor.DefaultReleasePipelineInterval
	minReleasePipelineInterval         = 30 * time.Second
	maxReleasePipelineInterval         = time.Hour
	maxReleasePipelineDeterministicCap = 20 * time.Minute
	maxReleasePipelineAgenticCap       = 15 * time.Minute
	minReleasePipelineRCCycles         = 1
	maxReleasePipelineRCCycles         = hubsupervisor.MaxRCCyclesCeiling
)

// Names of the flows lotan-server can host from --supervisor-config.
const (
	flowVault    = hubsupervisor.VaultFlowName
	flowAlerts   = supervisorflows.AlertsFlowName
	flowUnblock  = supervisorflows.UnblockFlowName
	flowCloseout = supervisorflows.CloseoutFlowName
	flowRenovate = supervisorflows.RenovateFlowName
	flowDeploy   = supervisorflows.DeployFlowName
	flowDevOps   = supervisorflows.DevOpsFlowName
	flowDefects  = supervisorflows.DefectsFlowName
	flowSecurity = supervisorflows.SecurityFlowName
)

var (
	alertNamePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	alertParentEpicPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
	envNamePattern         = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	deployPersonaPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	ownerRepoPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9._-]{1,100}$`)
)

// SupervisorBudgets are the rolling 24h caps on governed supervisor remediation
// actions, from [supervisor.budgets]. Each counts per target within its scope
// (a hub repository or standalone client); 0 refuses the action outright.
type SupervisorBudgets struct {
	MaxFixBeadsPer24h       int
	MaxClearExhaustedPer24h int
	MaxKillPanePer24h       int
	MaxLeaseAbortPer24h     int
}

// Defaults and upper bounds of [supervisor.budgets].
const (
	defaultMaxFixBeadsPer24h       = 3
	defaultMaxClearExhaustedPer24h = 1
	defaultMaxKillPanePer24h       = 1
	defaultMaxLeaseAbortPer24h     = 1
	maxFixBeadsPer24h              = 50
	maxActionPer24h                = 20
)

// DefaultSupervisorBudgets returns the built-in [supervisor.budgets] caps.
func DefaultSupervisorBudgets() SupervisorBudgets {
	return SupervisorBudgets{
		MaxFixBeadsPer24h:       defaultMaxFixBeadsPer24h,
		MaxClearExhaustedPer24h: defaultMaxClearExhaustedPer24h,
		MaxKillPanePer24h:       defaultMaxKillPanePer24h,
		MaxLeaseAbortPer24h:     defaultMaxLeaseAbortPer24h,
	}
}

// RepoOverride holds optional per-repository overrides under [repos."owner/repo"].
type RepoOverride struct {
	Guardrails config.Guardrails
	Closeout   hubsupervisor.CloseoutRepoPolicy
	Renovate   *hubsupervisor.RenovateRepoOverride
	Deploy     RepoDeployOverride
	// Vault is the trusted [repos."<id>".vault] mount defaults and prefix
	// allowlists; nil when absent.
	Vault *hubvault.RepoVaultPolicy
	// DevOps is the raw [repos."owner/repo".devops] table: committable
	// lifecycle [devops] SLO keys layered over the repository's own
	// .agents/lifecycle.toml (validated by
	// hubsupervisor.ValidateDevOpsSLOOverride); nil when absent.
	DevOps     map[string]any
	Acceptance RepoAcceptanceOverride
	// Release is the trusted [repos."<id>".release] policy; the zero value
	// (Mode "") when the repository configures none.
	Release hubsupervisor.ReleaseRepoPolicy
	// ReleasePipeline is the trusted [repos."<id>".release_pipeline] override.
	ReleasePipeline RepoReleasePipelineOverride
	Security        *hubsupervisor.SecurityRepoOverride
	// ReleaseControl is the trusted [repos."<id>".release_control] policy; the
	// zero value (disabled) when the repository configures none.
	ReleaseControl hubsupervisor.ReleaseControlRepoPolicy
}

// ReleasePipelineConfig is the trusted server-side [release_pipeline] table.
type ReleasePipelineConfig struct {
	Enabled                        bool
	PollInterval                   time.Duration
	RequireAttestationForReleasePR bool
	DeterministicCap               time.Duration
	AgenticCap                     time.Duration
	MaxRCCycles                    int
}

// RepoReleasePipelineOverride holds per-repository release pipeline overrides
// under [repos."<id>".release_pipeline].
type RepoReleasePipelineOverride struct {
	Enabled                        *bool
	Archetype                      string
	RCQualifyWorkflow              string
	StagingAdapter                 string
	ProdSoakAdapter                string
	FreezeOnSoakFailure            *bool
	AutoFileFixBead                *bool
	RequireAttestationForReleasePR *bool
	MaxRCCycles                    *int
}

// RepoAcceptanceOverride holds per-repository epic acceptance gate overrides
// under [repos.<r>.acceptance]; an unset field keeps the default (mode
// "required", max_remediation_rounds 2).
type RepoAcceptanceOverride struct {
	Mode                 string
	MaxRemediationRounds *int
}

// SecurityRotationRuleSpec pairs a hubrotate.RotationRuleConfig with the
// SecurityFlow matching metadata (secret types, path globs, repo scope).
type SecurityRotationRuleSpec struct {
	Config      hubrotate.RotationRuleConfig
	TargetRef   string
	SecretTypes []string
	Paths       []string
	Repos       []string
}

// RepoDeployOverride holds per-repository deploy overrides under [repos.<r>.deploy].
type RepoDeployOverride struct {
	Enabled         *bool
	RequireApproval *bool
	Adapter         string
	PreflightVault  []hubdeploy.VaultPreflightSpec
}

// SupervisorConfig is the validated, trusted server-side --supervisor-config.
// It is read only from the operator's own file, never from a repository.
type SupervisorConfig struct {
	// Vault is the server's Vault client; nil without a [vault] table.
	Vault *hubvault.Client
	// VaultPolicy is the validated Vault probe/seed policy resolver; nil
	// without a [vault] table.
	VaultPolicy *hubvault.PolicyResolver
	// VaultPolicyConfig is the validated configuration VaultPolicy was built
	// from (non-secret metadata used for /vault/status); zero without [vault].
	VaultPolicyConfig hubvault.VaultPolicyConfig
	// WorkerPolicy resolves the per-lease worker Vault policy; nil when no
	// worker policy is configured.
	WorkerPolicy hubvault.PolicyFunc
	// WorkerTokenTTL is the worker token lifetime; zero means --lease-ttl plus
	// a margin.
	WorkerTokenTTL time.Duration
	// VaultRenewInterval is the server token's renewal cadence; zero means the
	// flow's default.
	VaultRenewInterval time.Duration
	// Flow enablement switches. VaultFlow defaults true when [vault] is
	// present; all other flows default false (explicit opt-in).
	VaultFlow    bool
	AlertsFlow   bool
	UnblockFlow  bool
	CloseoutFlow bool
	RenovateFlow bool
	DeployFlow   bool
	DevOpsFlow   bool
	// DevOpsGitHubPoll turns Layer 1 GitHub Actions polling on for the
	// DevOps flow ([devops] github_poll, default true); it needs a server
	// forge when the flow is enabled.
	DevOpsGitHubPoll bool
	// DevOpsMaxAPICallsPerTick bounds one repository's GitHub calls per
	// DevOps tick ([devops] max_api_calls_per_tick, 10..500, default 100).
	DevOpsMaxAPICallsPerTick int
	// DevOpsIngest holds the per-repository ingest secrets of POST
	// /api/v1/repos/{repoId}/devops/ingest, keyed by lowercased owner/repo.
	DevOpsIngest map[string]hubsupervisor.DevOpsIngestConfig
	// DefectsFlow turns the escaped-defect flow on ([flows.defects]); default
	// false.
	DefectsFlow  bool
	SecurityFlow bool
	// Guardrails is the top-level [guardrails] table (defaults from
	// config.DefaultGuardrails).
	Guardrails config.Guardrails
	// Supervisor holds the resolved flow configuration (alerts, unblock,
	// closeout, renovate, deploy, security, vault) passed to hubsupervisor.Host.
	Supervisor config.Supervisor
	// DefectWebhooks are the configured defect webhooks by source name.
	DefectWebhooks map[string]hubsupervisor.DefectWebhookConfig
	// Budgets are the [supervisor.budgets] rolling 24h caps on governed
	// supervisor actions (defaults from DefaultSupervisorBudgets).
	Budgets SupervisorBudgets
	// Webhooks are the configured push alert webhooks by source name.
	Webhooks map[string]hubsupervisor.WebhookConfig
	// SecurityWebhooks are the configured push security-ingest webhooks by source name.
	SecurityWebhooks map[string]hubsupervisor.SecurityWebhookConfig
	// RotationAdapters are the trusted security rotation adapters, by name.
	RotationAdapters map[string]hubrotate.RotationAdapterConfig
	// RotationRules are the trusted security rotation rules, by name.
	RotationRules map[string]SecurityRotationRuleSpec
	// Adapters are the trusted deploy adapters, by name.
	Adapters map[string]hubdeploy.DeployAdapterConfig
	// DefaultDeployAdapter is the optional [deploy] default_adapter name.
	DefaultDeployAdapter string
	// Repos holds per-repository overrides keyed by lowercased repo name or id.
	Repos map[string]RepoOverride
	// ReleaseWatch turns the release-train watcher on, every
	// ReleaseWatchInterval.
	ReleaseWatch         bool
	ReleaseWatchInterval time.Duration
	// SyncHeldPRs turns the server-side branch syncer on for held pull
	// requests (when a server forge is configured), every SyncInterval.
	SyncHeldPRs  bool
	SyncInterval time.Duration
	// ReleasePRsInterval, ReleasePRNudgeAfter and ReleasePRSyncCooldown are
	// the [release_prs] cadence of the Release Please PR manager.
	ReleasePRsInterval    time.Duration
	ReleasePRNudgeAfter   time.Duration
	ReleasePRSyncCooldown time.Duration
	// ReleasePipeline is the trusted [release_pipeline] configuration.
	ReleasePipeline ReleasePipelineConfig
	// ReleaseOperatorTargets are the operator targets of the repositories with
	// release control, by name, as the hub's claim route resolves them.
	ReleaseOperatorTargets map[string]hubserver.ReleaseOperatorTarget
	// Dependencies selects pending dependency-update pull requests for the
	// release-train API and branch syncer exclusion.
	Dependencies releasetrain.DepMatcher
	// Forge is the server's pure-Go GitHub client; nil without a [forge]
	// table. ForgeConfig is the validated configuration it was built from (its
	// host and CA settings also configure the mirrors' git auth); the zero
	// value without a [forge] table.
	Forge       *hubforge.Client
	ForgeConfig hubforge.Config
	// Watcher is the trusted server-side [watcher] incident patrol, topology,
	// postmortem, self-monitor, quiet-hours, and Tier 1 remediation config.
	Watcher WatcherConfig
	// Notifiers are the trusted server-side [notifiers.*] outbound notification
	// channels, keyed by notifier name.
	Notifiers map[string]NotifierConfig
}

// DefaultSupervisorConfig returns the server-side supervisor defaults applied
// when --supervisor-config is omitted.
func DefaultSupervisorConfig() SupervisorConfig {
	return SupervisorConfig{
		Guardrails:           config.DefaultGuardrails(),
		Supervisor:           config.DefaultSupervisor(),
		Budgets:              DefaultSupervisorBudgets(),
		ReleaseWatchInterval: DefaultReleaseWatchInterval,
		SyncHeldPRs:          true,
		SyncInterval:         DefaultBranchSyncInterval,
		Dependencies:         releasetrain.DefaultDepMatcher(),

		DevOpsGitHubPoll:         true,
		DevOpsMaxAPICallsPerTick: hubsupervisor.DefaultMaxAPICallsPerTick,

		ReleasePRsInterval:    DefaultReleasePRsInterval,
		ReleasePRNudgeAfter:   DefaultReleasePRNudgeAfter,
		ReleasePRSyncCooldown: DefaultReleasePRSyncCooldown,
		ReleasePipeline: ReleasePipelineConfig{
			PollInterval:                   DefaultReleasePipelineInterval,
			RequireAttestationForReleasePR: true,
			DeterministicCap:               maxReleasePipelineDeterministicCap,
			AgenticCap:                     maxReleasePipelineAgenticCap,
			MaxRCCycles:                    maxReleasePipelineRCCycles,
		},
		Watcher: DefaultWatcherConfig(),
	}
}

// ValidateWithRuntime verifies cross-flag runtime invariants that depend on
// serve flags outside --supervisor-config (such as --forge-*). Failures cause
// lotan-server serve to exit 2 before opening the hub store.
func (c SupervisorConfig) ValidateWithRuntime(hasForge bool) error {
	if c.CloseoutFlow && !hasForge {
		return errors.New("flows.closeout: enabled requires a server forge ([forge] or --forge-*)")
	}
	if c.RenovateFlow && !hasForge {
		return errors.New("flows.renovate: enabled requires a server forge ([forge] or --forge-*)")
	}
	if c.DevOpsFlow && c.DevOpsGitHubPoll && !hasForge {
		return errors.New("flows.devops: enabled with [devops] github_poll = true requires a server forge ([forge] or --forge-*); set github_poll = false to score ingested reports only")
	}
	if !hasForge {
		if ids := c.releaseControlRepos(); len(ids) > 0 {
			return fmt.Errorf("repos.%s.release_control: enabled requires a server forge ([forge] or --forge-*)", ids[0])
		}
		if id := c.releasePleaseRepo(); id != "" {
			return fmt.Errorf("repos.%s.release: mode %q requires a server forge ([forge] or --forge-*)", id, hubsupervisor.ReleaseModeReleasePlease)
		}
		if c.ReleasePipeline.Enabled {
			return errors.New("release_pipeline: enabled requires a server forge ([forge] or --forge-*)")
		}
		if id := c.releasePipelineEnabledRepo(); id != "" {
			return fmt.Errorf("repos.%s.release_pipeline: enabled requires a server forge ([forge] or --forge-*)", id)
		}
	}
	if c.SecurityFlow && !hasForge {
		if c.Supervisor.Security.PollGitHub {
			return errors.New("flows.security: poll_github requires a server forge ([forge] or --forge-*); set [security] poll_github = false for webhook-only mode")
		}
		for name, ov := range c.Repos {
			if ov.Security != nil && ov.Security.PollGitHub != nil && *ov.Security.PollGitHub {
				if ov.Security.Enabled == nil || *ov.Security.Enabled {
					return fmt.Errorf("repos.%s.security.poll_github: enabled requires a server forge ([forge] or --forge-*)", name)
				}
			}
		}
	}
	return nil
}

// releasePipelineEnabledRepo is the (lowest sorting) configured repository key
// whose [repos."<id>".release_pipeline] explicitly sets enabled = true, or ""
// when none does.
func (c SupervisorConfig) releasePipelineEnabledRepo() string {
	var ids []string
	for id, ov := range c.Repos {
		if ov.ReleasePipeline.Enabled != nil && *ov.ReleasePipeline.Enabled {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	return ids[0]
}

// releasePipelineActive reports whether [release_pipeline] is enabled globally
// or for at least one configured repository.
func (c SupervisorConfig) releasePipelineActive() bool {
	return c.ReleasePipeline.Enabled || c.releasePipelineEnabledRepo() != ""
}

// ReleasePipelinePolicy is repo's trusted release pipeline policy from
// [release_pipeline] and [repos."<id>".release_pipeline], matched by hub
// repository id or repository name; the zero value (disabled) when off.
func (c SupervisorConfig) ReleasePipelinePolicy(repo hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy {
	ov, hasOv := c.repoOverride(repo)
	enabled := c.ReleasePipeline.Enabled
	if hasOv && ov.ReleasePipeline.Enabled != nil {
		enabled = *ov.ReleasePipeline.Enabled
	}
	if !enabled {
		return hubsupervisor.ReleasePipelineRepoPolicy{}
	}
	pol := hubsupervisor.DefaultReleasePipelineRepoPolicy()
	pol.RequireAttestationForReleasePR = c.ReleasePipeline.RequireAttestationForReleasePR
	if c.ReleasePipeline.MaxRCCycles > 0 {
		pol.MaxRCCycles = c.ReleasePipeline.MaxRCCycles
	}
	if hasOv {
		rp := ov.ReleasePipeline
		if rp.RequireAttestationForReleasePR != nil {
			pol.RequireAttestationForReleasePR = *rp.RequireAttestationForReleasePR
		}
		if rp.MaxRCCycles != nil {
			pol.MaxRCCycles = *rp.MaxRCCycles
		}
		pol.StagingAdapter = rp.StagingAdapter
		pol.ProdSoakAdapter = rp.ProdSoakAdapter
		if rp.FreezeOnSoakFailure != nil {
			pol.FreezeOnSoakFailure = *rp.FreezeOnSoakFailure
		}
		if rp.AutoFileFixBead != nil {
			pol.AutoFileFixBead = *rp.AutoFileFixBead
		}
		pol.RCQualifyWorkflow = rp.RCQualifyWorkflow
		if pol.RCQualifyWorkflow == "" && rp.Archetype == hubstore.ReleaseArchetypeVersionedArtifact {
			pol.RCQualifyWorkflow = hubsupervisor.DefaultRCQualifyWorkflow
		}
	}
	return pol
}

// releasePleaseRepo is the (lowest sorting) configured repository key whose
// release mode is "release-please", or "" when none is.
func (c SupervisorConfig) releasePleaseRepo() string {
	var ids []string
	for id, ov := range c.Repos {
		if ov.Release.Mode == hubsupervisor.ReleaseModeReleasePlease {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	return ids[0]
}

// ReleasePolicy is repo's trusted release policy from
// [repos."<id>".release], matched by hub repository id or repository name;
// the zero value (Mode "") when none is configured.
func (c SupervisorConfig) ReleasePolicy(repo hubstore.Repo) hubsupervisor.ReleaseRepoPolicy {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return hubsupervisor.ReleaseRepoPolicy{}
	}
	p := ov.Release
	p.ComponentsAllow = slices.Clone(p.ComponentsAllow)
	p.ComponentsDeny = slices.Clone(p.ComponentsDeny)
	p.ComponentMerge = maps.Clone(p.ComponentMerge)
	return p
}

type supervisorConfigFile struct {
	Vault           *vaultTable              `toml:"vault"`
	Forge           *forgeTable              `toml:"forge"`
	Guardrails      *guardrailsTable         `toml:"guardrails"`
	Flows           map[string]flowTable     `toml:"flows"`
	Alerts          *alertsTable             `toml:"alerts"`
	Unblock         *unblockTable            `toml:"unblock"`
	Closeout        *closeoutTable           `toml:"closeout"`
	Renovate        *renovateTable           `toml:"renovate"`
	Deploy          deployTable              `toml:"deploy"`
	Defects         *defectsTable            `toml:"defects"`
	DevOps          *devopsTable             `toml:"devops"`
	Security        *securityTable           `toml:"security"`
	Repos           map[string]repoTable     `toml:"repos"`
	ReleaseTrain    releaseTrainTable        `toml:"release_train"`
	ReleasePRs      *releasePRsTable         `toml:"release_prs"`
	ReleasePipeline *releasePipelineTable    `toml:"release_pipeline"`
	Dependencies    dependenciesTable        `toml:"dependencies"`
	Supervisor      *supervisorTable         `toml:"supervisor"`
	Watcher         *watcherTable            `toml:"watcher"`
	Notifiers       map[string]notifierTable `toml:"notifiers"`
}

// supervisorTable is the [supervisor] table: only [supervisor.budgets]
// is trusted server configuration; the runtime keys are local-only.
type supervisorTable struct {
	Budgets *budgetsTable `toml:"budgets"`
}

type budgetsTable struct {
	MaxFixBeadsPer24h       *int `toml:"max_fix_beads_per_24h"`
	MaxClearExhaustedPer24h *int `toml:"max_clear_exhausted_per_24h"`
	MaxKillPanePer24h       *int `toml:"max_kill_pane_per_24h"`
	MaxLeaseAbortPer24h     *int `toml:"max_lease_abort_per_24h"`
}

type guardrailsTable struct {
	NeverUnattended []string `toml:"never_unattended"`
}

type vaultTable struct {
	Address          string                      `toml:"address"`
	Namespace        string                      `toml:"namespace"`
	TokenFile        string                      `toml:"token_file"`
	CACert           string                      `toml:"ca_cert"`
	CAPath           string                      `toml:"ca_path"`
	Timeout          string                      `toml:"timeout"`
	RenewInterval    string                      `toml:"renew_interval"`
	WorkerPolicy     string                      `toml:"worker_policy"`
	WorkerPolicies   map[string]string           `toml:"worker_policies"`
	LeaseTokenTTL    string                      `toml:"lease_token_ttl"`
	ProbePolicy      string                      `toml:"probe_policy"`
	SeedPolicy       string                      `toml:"seed_policy"`
	ProbeTTL         string                      `toml:"probe_ttl"`
	SeedTTL          string                      `toml:"seed_ttl"`
	DefaultMount     string                      `toml:"default_mount"`
	DefaultAuthMount string                      `toml:"default_auth_mount"`
	Secrets          map[string]vaultSecretTable `toml:"secrets"`
}

type vaultSecretTable struct {
	Repos           []string                       `toml:"repos"`
	Source          string                         `toml:"source"`
	Mount           string                         `toml:"mount"`
	Path            string                         `toml:"path"`
	ReaderPolicy    string                         `toml:"reader_policy"`
	ReaderAuthRole  string                         `toml:"reader_auth_role"`
	ReaderAuthMount string                         `toml:"reader_auth_mount"`
	RequiredKeys    []string                       `toml:"required_keys"`
	Generator       string                         `toml:"generator"`
	Encoding        string                         `toml:"encoding"`
	Length          int                            `toml:"length"`
	BcryptCost      int                            `toml:"bcrypt_cost"`
	Comment         string                         `toml:"comment"`
	PrivateKeyField string                         `toml:"private_key_field"`
	PublicKeyField  string                         `toml:"public_key_field"`
	ValueField      string                         `toml:"value_field"`
	PasswordField   string                         `toml:"password_field"`
	HashField       string                         `toml:"hash_field"`
	Keys            map[string]vaultSecretKeyTable `toml:"keys"`
}

type vaultSecretKeyTable struct {
	Generator string `toml:"generator"`
	Encoding  string `toml:"encoding"`
	Length    int    `toml:"length"`
}

type preflightVaultTable struct {
	SecretID           string   `toml:"secret_id"`
	Mount              string   `toml:"mount"`
	Path               string   `toml:"path"`
	CheckKeys          bool     `toml:"check_keys"`
	RequiredKeys       []string `toml:"required_keys"`
	ReaderPolicy       string   `toml:"reader_policy"`
	ReaderAuthRole     string   `toml:"reader_auth_role"`
	ReaderAuthMount    string   `toml:"reader_auth_mount"`
	AutoSeedMechanical bool     `toml:"auto_seed_mechanical"`
	SeedMode           string   `toml:"seed_mode"`
}

// forgeTable is the [forge] table: exactly one credential mode (the GitHub
// App fields, token_file or token_env) plus optional transport settings.
// hubforge.New validates it.
type forgeTable struct {
	AppID          int64    `toml:"app_id"`
	InstallationID int64    `toml:"installation_id"`
	PrivateKeyFile string   `toml:"private_key_file"`
	Repositories   []string `toml:"repositories"`
	TokenFile      string   `toml:"token_file"`
	TokenEnv       string   `toml:"token_env"`
	Host           string   `toml:"host"`
	APIURL         string   `toml:"api_url"`
	CACert         string   `toml:"ca_cert"`
	CAPath         string   `toml:"ca_path"`
	Timeout        string   `toml:"timeout"`
}

type alertsTable struct {
	PollInterval           string                       `toml:"poll_interval"`
	PollIntervalSeconds    *int                         `toml:"poll_interval_seconds"`
	LookbackHours          *int                         `toml:"lookback_hours"`
	DrainMode              string                       `toml:"drain_mode"`
	MaxDrainPriority       *int                         `toml:"max_drain_priority"`
	NoiseRewakeOccurrences *int                         `toml:"noise_rewake_occurrences"`
	NoiseRewakeCooldown    string                       `toml:"noise_rewake_cooldown"`
	Sources                map[string]alertSourceTable  `toml:"sources"`
	Webhooks               map[string]alertWebhookTable `toml:"webhooks"`
}

type alertSourceTable struct {
	Enabled          *bool                 `toml:"enabled"`
	Provider         string                `toml:"provider"`
	Transport        string                `toml:"transport"`
	Endpoint         string                `toml:"endpoint"`
	Server           string                `toml:"server"`
	CredentialEnv    string                `toml:"credential_env"`
	CredentialFile   string                `toml:"credential_file"`
	ChannelPatterns  []string              `toml:"channel_patterns"`
	ExcludeChannels  []string              `toml:"exclude_channels"`
	TargetRepo       string                `toml:"target_repo"`
	ChannelRepos     map[string]string     `toml:"channel_repos"`
	DrainMode        string                `toml:"drain_mode"`
	MaxDrainPriority *int                  `toml:"max_drain_priority"`
	ParentEpic       string                `toml:"parent_epic"`
	OIDC             *alertSourceOIDCTable `toml:"oidc"`
}

type alertSourceOIDCTable struct {
	Issuer           string   `toml:"issuer"`
	TokenURL         string   `toml:"token_url"`
	ClientIDEnv      string   `toml:"client_id_env"`
	ClientIDFile     string   `toml:"client_id_file"`
	ClientSecretEnv  string   `toml:"client_secret_env"`
	ClientSecretFile string   `toml:"client_secret_file"`
	TokenAuthMethod  string   `toml:"token_auth_method"`
	Scopes           []string `toml:"scopes"`
	Audience         string   `toml:"audience"`
}

type alertWebhookTable struct {
	Enabled          *bool             `toml:"enabled"`
	SecretFile       string            `toml:"secret_file"`
	SecretEnv        string            `toml:"secret_env"`
	Channel          string            `toml:"channel"`
	ChannelPatterns  []string          `toml:"channel_patterns"`
	ExcludeChannels  []string          `toml:"exclude_channels"`
	TargetRepo       string            `toml:"target_repo"`
	ChannelRepos     map[string]string `toml:"channel_repos"`
	DrainMode        string            `toml:"drain_mode"`
	MaxDrainPriority *int              `toml:"max_drain_priority"`
	ParentEpic       string            `toml:"parent_epic"`
}

type unblockTable struct {
	PollIntervalSeconds *int     `toml:"poll_interval_seconds"`
	MaxAutoClearsPerRun *int     `toml:"max_auto_clears_per_run"`
	StallMinutes        *int     `toml:"stall_minutes"`
	MaxBranchResets     *int     `toml:"max_branch_resets"`
	AutoAdmitBlockers   *bool    `toml:"auto_admit_blockers"`
	TransientPatterns   []string `toml:"transient_patterns"`
}

type closeoutTable struct {
	MaxRebaseRounds        *int  `toml:"max_rebase_rounds"`
	MaxFixRounds           *int  `toml:"max_fix_rounds"`
	AutoCloseResearchEpics *bool `toml:"auto_close_research_epics"`
	ReleasePleaseWaitMins  *int  `toml:"release_please_wait_minutes"`
}

type renovateTable struct {
	PollIntervalMinutes *int     `toml:"poll_interval_minutes"`
	AutoMergeMajors     *bool    `toml:"auto_merge_majors"`
	MergeMethod         string   `toml:"merge_method"`
	MaxFixAttempts      *int     `toml:"max_fix_attempts"`
	Authors             []string `toml:"authors"`
	Labels              []string `toml:"labels"`
}

type deployTable struct {
	RequireApproval *bool                   `toml:"require_approval"`
	Persona         string                  `toml:"persona"`
	DefaultAdapter  string                  `toml:"default_adapter"`
	Adapters        map[string]adapterTable `toml:"adapters"`
}

type adapterTable struct {
	Command         []string          `toml:"command"`
	Timeout         string            `toml:"timeout"`
	RequireApproval bool              `toml:"require_approval"`
	VaultPolicy     string            `toml:"vault_policy"`
	BlastPatterns   []string          `toml:"blast_patterns"`
	Env             map[string]string `toml:"env"`
	VerifyCommand   []string          `toml:"verify_command"`
	VerifyTimeout   string            `toml:"verify_timeout"`
	RollbackCommand []string          `toml:"rollback_command"`
	RollbackTimeout string            `toml:"rollback_timeout"`
	SoakWindow      string            `toml:"soak_window"`
	// SoakErrorThreshold is a pointer so an explicit value <= 0 is refused
	// rather than read as unset.
	SoakErrorThreshold *int                  `toml:"soak_error_threshold"`
	PreflightVault     []preflightVaultTable `toml:"preflight_vault"`
}

// defectsTable is the server's [defects] table: the breaker, retention and
// drain knobs of [supervisor.defects] (minus the standalone-only
// inbound_revert_poll), plus the defect webhooks.
type defectsTable struct {
	PollInterval           string                        `toml:"poll_interval"`
	RetentionDays          *int                          `toml:"retention_days"`
	DrainMode              string                        `toml:"drain_mode"`
	MaxDrainPriority       *int                          `toml:"max_drain_priority"`
	MaxOpenDefectsPerRepo  *int                          `toml:"max_open_defects_per_repo"`
	MaxDailyAutoPRsPerRepo *int                          `toml:"max_daily_auto_prs_per_repo"`
	StormWindow            string                        `toml:"storm_window"`
	StormThreshold         *int                          `toml:"storm_threshold"`
	StormCooldown          string                        `toml:"storm_cooldown"`
	MaxFixAttempts         *int                          `toml:"max_fix_attempts"`
	RecurrenceWindow       string                        `toml:"recurrence_window"`
	Webhooks               map[string]defectWebhookTable `toml:"webhooks"`
}

type defectWebhookTable struct {
	Enabled    *bool  `toml:"enabled"`
	Mapper     string `toml:"mapper"`
	SecretFile string `toml:"secret_file"`
	SecretEnv  string `toml:"secret_env"`
	TargetRepo string `toml:"target_repo"`
	DrainMode  string `toml:"drain_mode"`
}

type repoTable struct {
	Guardrails      *guardrailsTable          `toml:"guardrails"`
	Closeout        *repoCloseoutTable        `toml:"closeout"`
	Renovate        *repoRenovateTable        `toml:"renovate"`
	Deploy          *repoDeployTable          `toml:"deploy"`
	Vault           *repoVaultTable           `toml:"vault"`
	Acceptance      *repoAcceptanceTable      `toml:"acceptance"`
	Release         *repoReleaseTable         `toml:"release"`
	ReleasePipeline *repoReleasePipelineTable `toml:"release_pipeline"`
	ReleaseControl  *repoReleaseControlTable  `toml:"release_control"`
	DevOps          map[string]any            `toml:"devops"`
	Security        *repoSecurityTable        `toml:"security"`
}

type repoVaultTable struct {
	DefaultMount     string   `toml:"default_mount"`
	DefaultAuthMount string   `toml:"default_auth_mount"`
	ProbePrefixes    []string `toml:"probe_prefixes"`
	SeedPrefixes     []string `toml:"seed_prefixes"`
}

// repoReleaseControlTable is the [repos."<id>".release_control] table.
type repoReleaseControlTable struct {
	Enabled             *bool                          `toml:"enabled"`
	ApprovalMode        string                         `toml:"approval_mode"`
	MaxAttempts         *int                           `toml:"max_attempts"`
	SoakMinutes         *int                           `toml:"soak_minutes"`
	SoakMinutesHighRisk *int                           `toml:"soak_minutes_high_risk"`
	GatePaths           []string                       `toml:"gate_paths"`
	RolloutRepo         string                         `toml:"rollout_repo"`
	RolloutFile         string                         `toml:"rollout_file"`
	RolloutMarker       string                         `toml:"rollout_marker"`
	RolloutBranch       string                         `toml:"rollout_branch"`
	RolloutWorkflows    []string                       `toml:"rollout_workflows"`
	InstancePinPrefix   string                         `toml:"instance_pin_prefix"`
	Fleet               *bool                          `toml:"fleet"`
	OperatorTargets     map[string]operatorTargetTable `toml:"operator_targets"`
	RequireProbes       *bool                          `toml:"require_probes"`
	Probes              map[string]releaseProbeTable   `toml:"probes"`
}

// operatorTargetTable is one [repos."<id>".release_control.operator_targets."<name>"].
type operatorTargetTable struct {
	Workflow string `toml:"workflow"`
	Repo     string `toml:"repo"`
	Ref      string `toml:"ref"`
}

// releaseProbeTable is one [repos."<id>".release_control.probes."<name>"].
type releaseProbeTable struct {
	URL      string `toml:"url"`
	Workflow string `toml:"workflow"`
	Repo     string `toml:"repo"`
	Ref      string `toml:"ref"`
}

type repoAcceptanceTable struct {
	Mode                 string `toml:"mode"`
	MaxRemediationRounds *int   `toml:"max_remediation_rounds"`
}

// releasePRsTable is the [release_prs] table.
type releasePRsTable struct {
	PollInterval string `toml:"poll_interval"`
	NudgeAfter   string `toml:"nudge_after"`
	SyncCooldown string `toml:"sync_cooldown"`
}

// releasePipelineTable is the [release_pipeline] table.
type releasePipelineTable struct {
	Enabled                        *bool  `toml:"enabled"`
	PollInterval                   string `toml:"poll_interval"`
	RequireAttestationForReleasePR *bool  `toml:"require_attestation_for_release_pr"`
	DeterministicCap               string `toml:"deterministic_cap"`
	AgenticCap                     string `toml:"agentic_cap"`
	MaxRCCycles                    *int   `toml:"max_rc_cycles"`
}

// repoReleasePipelineTable is the [repos."<id>".release_pipeline] table.
type repoReleasePipelineTable struct {
	Enabled                        *bool  `toml:"enabled"`
	Archetype                      string `toml:"archetype"`
	RCQualifyWorkflow              string `toml:"rc_qualify_workflow"`
	StagingAdapter                 string `toml:"staging_adapter"`
	ProdSoakAdapter                string `toml:"prod_soak_adapter"`
	FreezeOnSoakFailure            *bool  `toml:"freeze_on_soak_failure"`
	AutoFileFixBead                *bool  `toml:"auto_file_fix_bead"`
	RequireAttestationForReleasePR *bool  `toml:"require_attestation_for_release_pr"`
	MaxRCCycles                    *int   `toml:"max_rc_cycles"`
}

// repoReleaseTable is the [repos."<id>".release] table.
type repoReleaseTable struct {
	Mode           string                  `toml:"mode"`
	WorkflowName   string                  `toml:"workflow_name"`
	ReleasePRMerge string                  `toml:"release_pr_merge"`
	AllowNoChecks  *bool                   `toml:"allow_no_checks"`
	MergeMethod    string                  `toml:"merge_method"`
	TimeoutMinutes *int                    `toml:"timeout_minutes"`
	Components     *releaseComponentsTable `toml:"components"`
}

type releaseComponentsTable struct {
	Allow          []string          `toml:"allow"`
	Deny           []string          `toml:"deny"`
	ReleasePRMerge map[string]string `toml:"release_pr_merge"`
}

// devopsTable is the server's [devops] policy of the DevOps flow.
type devopsTable struct {
	PollInterval        string                       `toml:"poll_interval"`
	GitHubPoll          *bool                        `toml:"github_poll"`
	RetentionDays       *int                         `toml:"retention_days"`
	MaxOpenBeadsPerRepo *int                         `toml:"max_open_beads_per_repo"`
	Cooldown            string                       `toml:"cooldown"`
	DrainMode           string                       `toml:"drain_mode"`
	MaxDrainPriority    *int                         `toml:"max_drain_priority"`
	ParentEpic          string                       `toml:"parent_epic"`
	MaxAPICallsPerTick  *int                         `toml:"max_api_calls_per_tick"`
	CPDMinSamples       *int                         `toml:"cpd_min_samples"`
	CPDWindowSize       *int                         `toml:"cpd_window_size"`
	CPDMaxPValue        *float64                     `toml:"cpd_max_p_value"`
	CPDMinRelativeDelta *float64                     `toml:"cpd_min_relative_delta"`
	CPDMinAbsoluteMS    *float64                     `toml:"cpd_min_absolute_ms"`
	Ingest              map[string]devopsIngestTable `toml:"ingest"`
}

// devopsIngestTable is one [devops.ingest."owner/repo"] entry.
type devopsIngestTable struct {
	Enabled    *bool  `toml:"enabled"`
	SecretFile string `toml:"secret_file"`
	SecretEnv  string `toml:"secret_env"`
}

type securityTable struct {
	PollIntervalMinutes *int                   `toml:"poll_interval_minutes"`
	PollGitHub          *bool                  `toml:"poll_github"`
	MinSeverity         string                 `toml:"min_severity"`
	MaxOpenBeads        *int                   `toml:"max_open_beads"`
	MergeMethod         string                 `toml:"merge_method"`
	Ingest              *securityIngestTable   `toml:"ingest"`
	Rotation            *securityRotationTable `toml:"rotation"`
	Audit               *securityAuditTable    `toml:"audit"`
}

type securityIngestTable struct {
	Webhooks map[string]securityWebhookTable `toml:"webhooks"`
}

type securityWebhookTable struct {
	Enabled    *bool    `toml:"enabled"`
	Format     string   `toml:"format"`
	SecretFile string   `toml:"secret_file"`
	SecretEnv  string   `toml:"secret_env"`
	Repos      []string `toml:"repos"`
}

type securityRotationTable struct {
	Adapters map[string]rotationAdapterTable `toml:"adapters"`
	Rules    map[string]rotationRuleTable    `toml:"rules"`
}

type rotationAdapterTable struct {
	Command       []string          `toml:"command"`
	VerifyCommand []string          `toml:"verify_command"`
	Timeout       string            `toml:"timeout"`
	VaultPolicy   string            `toml:"vault_policy"`
	Env           map[string]string `toml:"env"`
}

type rotationRuleTable struct {
	Backend          string   `toml:"backend"`
	Adapter          string   `toml:"adapter"`
	Mount            string   `toml:"mount"`
	Path             string   `toml:"path"`
	Key              string   `toml:"key"`
	Role             string   `toml:"role"`
	Bytes            int      `toml:"bytes"`
	Encoding         string   `toml:"encoding"`
	AutoRotate       bool     `toml:"auto_rotate"`
	RotationCooldown string   `toml:"rotation_cooldown"`
	Cooldown         string   `toml:"cooldown"`
	RotateInterval   string   `toml:"rotate_interval"`
	TargetRef        string   `toml:"target_ref"`
	SecretTypes      []string `toml:"secret_types"`
	Paths            []string `toml:"paths"`
	Repos            []string `toml:"repos"`
}

type securityAuditTable struct {
	Enabled      *bool `toml:"enabled"`
	IntervalDays *int  `toml:"interval_days"`
}

type repoSecurityTable struct {
	Enabled           *bool  `toml:"enabled"`
	PollGitHub        *bool  `toml:"poll_github"`
	MinSeverity       string `toml:"min_severity"`
	MaxOpenBeads      *int   `toml:"max_open_beads"`
	MergeMethod       string `toml:"merge_method"`
	AuditEnabled      *bool  `toml:"audit_enabled"`
	AuditIntervalDays *int   `toml:"audit_interval_days"`
}

type repoCloseoutTable struct {
	Enabled      *bool  `toml:"enabled"`
	TerminalGate string `toml:"terminal_gate"`
}

type repoRenovateTable struct {
	Enabled         *bool    `toml:"enabled"`
	AutoMergeMajors *bool    `toml:"auto_merge_majors"`
	MergeMethod     string   `toml:"merge_method"`
	MaxFixAttempts  *int     `toml:"max_fix_attempts"`
	Authors         []string `toml:"authors"`
	Labels          []string `toml:"labels"`
}

type repoDeployTable struct {
	Enabled         *bool                 `toml:"enabled"`
	RequireApproval *bool                 `toml:"require_approval"`
	Adapter         string                `toml:"adapter"`
	PreflightVault  []preflightVaultTable `toml:"preflight_vault"`
}

type flowTable struct {
	Enabled *bool `toml:"enabled"`
}

type releaseTrainTable struct {
	Watch         bool   `toml:"watch"`
	WatchInterval string `toml:"watch_interval"`
	SyncHeldPRs   *bool  `toml:"sync_held_prs"`
	SyncInterval  string `toml:"sync_interval"`
}

type dependenciesTable struct {
	Authors []string `toml:"authors"`
	Labels  []string `toml:"labels"`
}

// LoadSupervisorConfig reads and validates the --supervisor-config file at
// path. Unknown keys are refused (the file is trusted and fails closed), as
// are an unsafe Vault address, an invalid deploy adapter (see
// hubdeploy.DeployAdapterConfig.Validate) and a flow lotan-server cannot host.
func LoadSupervisorConfig(path string) (SupervisorConfig, error) {
	f, err := os.Open(path) //nolint:gosec // operator-chosen --supervisor-config
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSupervisorConfigBytes+1))
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: %w", path, err)
	}
	if len(b) > maxSupervisorConfigBytes {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: larger than %d bytes", path, maxSupervisorConfigBytes)
	}
	cfg, err := ParseSupervisorConfig(string(b))
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: %w", path, err)
	}
	return cfg, nil
}

// ParseSupervisorConfig parses and validates a --supervisor-config TOML
// document.
func ParseSupervisorConfig(doc string) (SupervisorConfig, error) {
	var raw supervisorConfigFile
	md, err := toml.Decode(doc, &raw)
	if err != nil {
		return SupervisorConfig{}, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		return SupervisorConfig{}, fmt.Errorf("unknown key %s", un[0])
	}
	cfg := DefaultSupervisorConfig()
	if raw.Vault != nil {
		if err := cfg.applyVault(*raw.Vault); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Forge != nil {
		if err := cfg.applyForge(*raw.Forge); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Guardrails != nil {
		if err := cfg.applyGuardrails(*raw.Guardrails); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if err := cfg.applyDeploy(raw.Deploy); err != nil {
		return SupervisorConfig{}, err
	}
	if err := cfg.applyFlows(raw.Flows); err != nil {
		return SupervisorConfig{}, err
	}
	if err := cfg.applyDefects(raw.Defects); err != nil {
		return SupervisorConfig{}, err
	}
	if raw.Alerts != nil {
		if err := cfg.applyAlerts(*raw.Alerts); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Watcher != nil {
		if err := cfg.applyWatcher(*raw.Watcher); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if len(raw.Notifiers) > 0 {
		if err := cfg.applyNotifiers(raw.Notifiers); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if err := cfg.validateAlertsFlow(); err != nil {
		return SupervisorConfig{}, err
	}
	if err := cfg.validateDefectsFlow(); err != nil {
		return SupervisorConfig{}, err
	}
	if raw.Unblock != nil {
		if err := cfg.applyUnblock(*raw.Unblock); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Closeout != nil {
		if err := cfg.applyCloseout(*raw.Closeout); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Renovate != nil {
		if err := cfg.applyRenovate(*raw.Renovate); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.DevOps != nil {
		if err := cfg.applyDevOps(*raw.DevOps); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Supervisor != nil && raw.Supervisor.Budgets != nil {
		if err := cfg.applyBudgets(*raw.Supervisor.Budgets); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Security != nil {
		if err := cfg.applySecurity(*raw.Security); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if err := cfg.validateSecurityFlow(); err != nil {
		return SupervisorConfig{}, err
	}
	if len(raw.Repos) > 0 {
		if err := cfg.applyRepos(raw.Repos); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Vault != nil {
		resolver, err := hubvault.NewPolicyResolver(cfg.VaultPolicyConfig)
		if err != nil {
			return SupervisorConfig{}, fmt.Errorf("vault: %w", err)
		}
		cfg.VaultPolicy = resolver
	}
	if err := cfg.validatePreflightVault(); err != nil {
		return SupervisorConfig{}, err
	}
	rt := raw.ReleaseTrain
	cfg.ReleaseWatch = rt.Watch
	if rt.WatchInterval != "" {
		if cfg.ReleaseWatchInterval, err = parsePositiveDuration("release_train.watch_interval", rt.WatchInterval); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if rt.SyncHeldPRs != nil {
		cfg.SyncHeldPRs = *rt.SyncHeldPRs
	}
	if rt.SyncInterval != "" {
		if cfg.SyncInterval, err = parsePositiveDuration("release_train.sync_interval", rt.SyncInterval); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.ReleasePRs != nil {
		if err := cfg.applyReleasePRs(*raw.ReleasePRs); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.ReleasePipeline != nil {
		if err := cfg.applyReleasePipeline(*raw.ReleasePipeline); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if err := cfg.validateReleaseControl(); err != nil {
		return SupervisorConfig{}, err
	}
	deps := releasetrain.DepMatcher{
		Authors: raw.Dependencies.Authors,
		Labels:  raw.Dependencies.Labels,
	}
	if !md.IsDefined("dependencies", "authors") {
		deps.Authors = releasetrain.DefaultDepMatcher().Authors
	}
	if err := deps.Validate(); err != nil {
		return SupervisorConfig{}, err
	}
	cfg.Dependencies = deps
	// Sync flow switches onto Supervisor so Host.Run's Periodic scheduler
	// respects [flows.<name>].
	cfg.Supervisor.Vault.Enabled = cfg.VaultFlow
	cfg.Supervisor.Alerts.Enabled = cfg.AlertsFlow
	cfg.Supervisor.Unblock.Enabled = cfg.UnblockFlow
	cfg.Supervisor.Closeout.Enabled = cfg.CloseoutFlow
	cfg.Supervisor.Renovate.Enabled = cfg.RenovateFlow
	cfg.Supervisor.Deploy.Enabled = cfg.DeployFlow
	cfg.Supervisor.DevOps.Enabled = cfg.DevOpsFlow
	cfg.Supervisor.Defects.Enabled = cfg.DefectsFlow
	cfg.Supervisor.Security.Enabled = cfg.SecurityFlow
	if cfg.VaultRenewInterval > 0 {
		cfg.Supervisor.Vault.RenewIntervalMinutes = int(cfg.VaultRenewInterval / time.Minute)
	}
	return cfg, nil
}

func (c *SupervisorConfig) applyGuardrails(g guardrailsTable) error {
	if g.NeverUnattended == nil {
		return nil
	}
	if err := validateNeverUnattended("guardrails.never_unattended", g.NeverUnattended); err != nil {
		return err
	}
	c.Guardrails.NeverUnattended = slices.Clone(g.NeverUnattended)
	return nil
}

func validateNeverUnattended(key string, list []string) error {
	for _, item := range list {
		if strings.TrimSpace(item) == "" || hasControl(item) {
			return fmt.Errorf("%s entries must be non-empty without control characters", key)
		}
	}
	return nil
}

func (c *SupervisorConfig) applyForge(t forgeTable) error {
	timeout := time.Duration(0)
	if t.Timeout != "" {
		var err error
		if timeout, err = parsePositiveDuration("forge.timeout", t.Timeout); err != nil {
			return err
		}
	}
	fc, client, err := newForgeClient(hubforge.Config{
		AppID: t.AppID, InstallationID: t.InstallationID, PrivateKeyFile: t.PrivateKeyFile, Repositories: t.Repositories,
		TokenFile: t.TokenFile, TokenEnv: t.TokenEnv, Host: t.Host, APIURL: t.APIURL,
		CACert: t.CACert, CAPath: t.CAPath, Timeout: timeout,
	})
	if err != nil {
		return fmt.Errorf("forge: %w", err)
	}
	c.Forge, c.ForgeConfig = client, fc
	return nil
}

// newForgeClient home-expands the file paths of fc and builds the client with
// hubforge.New, which refuses mixed or incomplete credential modes and
// unsafe values; it does no network and opens no key or token file. It returns
// the expanded configuration alongside the client.
func newForgeClient(fc hubforge.Config) (hubforge.Config, *hubforge.Client, error) {
	for _, f := range []struct {
		name string
		p    *string
	}{
		{"private_key_file", &fc.PrivateKeyFile}, {"token_file", &fc.TokenFile}, {"ca_cert", &fc.CACert}, {"ca_path", &fc.CAPath},
	} {
		if *f.p == "" {
			continue
		}
		out, err := expandHome(*f.p)
		if err != nil {
			return hubforge.Config{}, nil, fmt.Errorf("%s: %w", f.name, err)
		}
		*f.p = out
	}
	client, err := hubforge.New(fc)
	if err != nil {
		return hubforge.Config{}, nil, err
	}
	return fc, client, nil
}

func (c *SupervisorConfig) applyVault(v vaultTable) error {
	vc := hubvault.Config{
		Address: v.Address, Namespace: v.Namespace, CACert: v.CACert, CAPath: v.CAPath,
	}
	if v.TokenFile != "" {
		p, err := expandHome(v.TokenFile)
		if err != nil {
			return fmt.Errorf("vault.token_file: %w", err)
		}
		vc.TokenFile = p
	}
	var err error
	if v.Timeout != "" {
		if vc.Timeout, err = parsePositiveDuration("vault.timeout", v.Timeout); err != nil {
			return err
		}
	}
	// hubvault.New refuses an empty or unsafe address (not https and not
	// loopback http, or with user info) and a missing token; it does no I/O.
	if c.Vault, err = hubvault.New(vc); err != nil {
		return fmt.Errorf("vault: %w", err)
	}
	if v.RenewInterval != "" {
		d, err := parsePositiveDuration("vault.renew_interval", v.RenewInterval)
		if err != nil {
			return err
		}
		if d < minVaultRenewInterval || d > maxVaultRenewInterval {
			return fmt.Errorf("vault.renew_interval must be from %s to %s", minVaultRenewInterval, maxVaultRenewInterval)
		}
		c.VaultRenewInterval = d
	}
	if v.LeaseTokenTTL != "" {
		if c.WorkerTokenTTL, err = parsePositiveDuration("vault.lease_token_ttl", v.LeaseTokenTTL); err != nil {
			return err
		}
	}
	policies := map[string]string{}
	seenKeys := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(v.WorkerPolicies)) {
		p := v.WorkerPolicies[k]
		norm := strings.ToLower(strings.TrimSpace(k))
		if norm == "" {
			return errors.New("vault.worker_policies: a key (hub_repo_id or hub_repo_id/workflow) is empty")
		}
		if err := checkPolicyName("vault.worker_policies."+k, p); err != nil {
			return err
		}
		if prev, dup := policies[norm]; dup && prev != p {
			return fmt.Errorf("vault.worker_policies: keys %q and %q collide as %q with different policies (%q vs %q)", seenKeys[norm], k, norm, prev, p)
		}
		policies[norm] = p
		seenKeys[norm] = k
	}
	if v.WorkerPolicy != "" {
		if err := checkPolicyName("vault.worker_policy", v.WorkerPolicy); err != nil {
			return err
		}
	}
	if v.WorkerPolicy != "" || len(policies) > 0 {
		def := v.WorkerPolicy
		c.WorkerPolicy = func(hubRepoID, workflow string) string {
			repo := strings.ToLower(strings.TrimSpace(hubRepoID))
			wf := strings.ToLower(strings.TrimSpace(workflow))
			if wf != "" {
				if p, ok := policies[repo+"/"+wf]; ok {
					return p
				}
			}
			if p, ok := policies[repo]; ok {
				return p
			}
			return def
		}
	}
	vpc := hubvault.VaultPolicyConfig{
		ProbePolicy:      v.ProbePolicy,
		SeedPolicy:       v.SeedPolicy,
		DefaultMount:     v.DefaultMount,
		DefaultAuthMount: v.DefaultAuthMount,
	}
	if v.ProbePolicy != "" {
		if err := checkPolicyName("vault.probe_policy", v.ProbePolicy); err != nil {
			return err
		}
	}
	if v.SeedPolicy != "" {
		if err := checkPolicyName("vault.seed_policy", v.SeedPolicy); err != nil {
			return err
		}
	}
	if v.ProbeTTL != "" {
		if vpc.ProbeTTL, err = parsePositiveDuration("vault.probe_ttl", v.ProbeTTL); err != nil {
			return err
		}
	}
	if v.SeedTTL != "" {
		if vpc.SeedTTL, err = parsePositiveDuration("vault.seed_ttl", v.SeedTTL); err != nil {
			return err
		}
	}
	if len(v.Secrets) > 0 {
		vpc.Secrets = make(map[string]hubvault.SecretSpec, len(v.Secrets))
		for _, id := range slices.Sorted(maps.Keys(v.Secrets)) {
			st := v.Secrets[id]
			var keys map[string]hubvault.KeyGeneratorSpec
			if len(st.Keys) > 0 {
				keys = make(map[string]hubvault.KeyGeneratorSpec, len(st.Keys))
				for k, kt := range st.Keys {
					keys[k] = hubvault.KeyGeneratorSpec{
						Generator: hubvault.GeneratorKind(kt.Generator),
						Encoding:  kt.Encoding,
						Length:    kt.Length,
					}
				}
			}
			vpc.Secrets[id] = hubvault.SecretSpec{
				ID:              id,
				Repos:           slices.Clone(st.Repos),
				Source:          hubvault.SecretSource(st.Source),
				Mount:           st.Mount,
				Path:            st.Path,
				ReaderPolicy:    st.ReaderPolicy,
				ReaderAuthRole:  st.ReaderAuthRole,
				ReaderAuthMount: st.ReaderAuthMount,
				RequiredKeys:    slices.Clone(st.RequiredKeys),
				Generator: hubvault.SecretGeneratorSpec{
					Generator:       hubvault.GeneratorKind(st.Generator),
					Encoding:        st.Encoding,
					Length:          st.Length,
					BcryptCost:      st.BcryptCost,
					Comment:         st.Comment,
					PrivateKeyField: st.PrivateKeyField,
					PublicKeyField:  st.PublicKeyField,
					ValueField:      st.ValueField,
					PasswordField:   st.PasswordField,
					HashField:       st.HashField,
					Keys:            keys,
				},
			}
		}
	}
	c.VaultPolicyConfig = vpc
	c.VaultFlow = true
	return nil
}

func checkPolicyName(key, p string) error {
	if p == "" || strings.ContainsFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%s must be a non-empty Vault policy name without whitespace or control characters", key)
	}
	return nil
}

func (c *SupervisorConfig) applyDeploy(d deployTable) error {
	var err error
	if c.Adapters, err = parseAdapters(d.Adapters, c.Vault != nil); err != nil {
		return err
	}
	if d.RequireApproval != nil {
		c.Supervisor.Deploy.RequireApproval = *d.RequireApproval
	}
	if d.Persona != "" {
		if !deployPersonaPattern.MatchString(d.Persona) {
			return fmt.Errorf("deploy.persona must match %q", deployPersonaPattern.String())
		}
		c.Supervisor.Deploy.Persona = d.Persona
	}
	if d.DefaultAdapter != "" {
		if _, ok := c.Adapters[d.DefaultAdapter]; !ok {
			return fmt.Errorf("deploy.default_adapter %q is not declared in [deploy.adapters]", d.DefaultAdapter)
		}
		c.DefaultDeployAdapter = d.DefaultAdapter
	}
	return nil
}

func parseAdapters(raw map[string]adapterTable, haveVault bool) (map[string]hubdeploy.DeployAdapterConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]hubdeploy.DeployAdapterConfig, len(raw))
	for _, name := range names {
		a := raw[name]
		key := "deploy.adapters." + name
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("deploy.adapters: an adapter name is empty")
		}
		ac := hubdeploy.DeployAdapterConfig{
			Command: a.Command, RequireApproval: a.RequireApproval, VaultPolicy: strings.TrimSpace(a.VaultPolicy),
			BlastPatterns: a.BlastPatterns, Env: a.Env,
			PreflightVault: toPreflightVaultSpecs(a.PreflightVault),
		}
		if a.Timeout != "" {
			var err error
			if ac.Timeout, err = parsePositiveDuration(key+".timeout", a.Timeout); err != nil {
				return nil, err
			}
		}
		if err := parseAdapterRollout(key, a, &ac); err != nil {
			return nil, err
		}
		if err := ac.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if ac.VaultPolicy != "" {
			if !haveVault {
				return nil, fmt.Errorf("%s: vault_policy needs a [vault] table", key)
			}
			if err := checkPolicyName(key+".vault_policy", ac.VaultPolicy); err != nil {
				return nil, err
			}
		}
		out[name] = ac
	}
	return out, nil
}

// parseAdapterRollout reads an adapter's post-deploy verify, rollback and soak
// keys into ac; hubdeploy.DeployAdapterConfig.Validate then refuses shell and
// relative argv, a soak window outside 30s..24h and a soak without a
// rollback_command. An explicit soak_error_threshold must be 1..100: zero and
// negative values are refused, not read as the default.
func parseAdapterRollout(key string, a adapterTable, ac *hubdeploy.DeployAdapterConfig) error {
	ac.VerifyCommand, ac.RollbackCommand = a.VerifyCommand, a.RollbackCommand
	var err error
	if a.VerifyTimeout != "" {
		if ac.VerifyTimeout, err = parsePositiveDuration(key+".verify_timeout", a.VerifyTimeout); err != nil {
			return err
		}
	}
	if a.RollbackTimeout != "" {
		if ac.RollbackTimeout, err = parsePositiveDuration(key+".rollback_timeout", a.RollbackTimeout); err != nil {
			return err
		}
	}
	if a.SoakWindow != "" {
		d, err := time.ParseDuration(a.SoakWindow)
		if err != nil {
			return fmt.Errorf("%s.soak_window: %w", key, err)
		}
		if d != 0 && (d < hubdeploy.MinSoakWindow || d > hubdeploy.MaxSoakWindow) {
			return fmt.Errorf("%s.soak_window must be 0 or between %s and %s", key, hubdeploy.MinSoakWindow, hubdeploy.MaxSoakWindow)
		}
		ac.SoakWindow = d
	}
	if t := a.SoakErrorThreshold; t != nil {
		if *t < 1 || *t > hubdeploy.MaxSoakErrorThreshold {
			return fmt.Errorf("%s.soak_error_threshold must be an integer from 1 to %d, not %d", key, hubdeploy.MaxSoakErrorThreshold, *t)
		}
		ac.SoakErrorThreshold = *t
	}
	return nil
}

func (c *SupervisorConfig) applyFlows(raw map[string]flowTable) error {
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := raw[name]
		switch name {
		case flowVault:
			if f.Enabled != nil {
				if *f.Enabled && c.Vault == nil {
					return fmt.Errorf("flows.%s: enabled needs a [vault] table", name)
				}
				c.VaultFlow = *f.Enabled
			}
		case flowAlerts:
			if f.Enabled != nil {
				c.AlertsFlow = *f.Enabled
			}
		case flowUnblock:
			if f.Enabled != nil {
				c.UnblockFlow = *f.Enabled
			}
		case flowCloseout:
			if f.Enabled != nil {
				c.CloseoutFlow = *f.Enabled
			}
		case flowRenovate:
			if f.Enabled != nil {
				c.RenovateFlow = *f.Enabled
			}
		case flowDeploy:
			if f.Enabled != nil {
				c.DeployFlow = *f.Enabled
			}
		case flowDevOps:
			if f.Enabled != nil {
				c.DevOpsFlow = *f.Enabled
			}
		case flowDefects:
			if f.Enabled != nil {
				c.DefectsFlow = *f.Enabled
			}
		case flowSecurity:
			if f.Enabled != nil {
				c.SecurityFlow = *f.Enabled
			}
		default:
			return fmt.Errorf("flows.%s: unknown flow (allowed: %s, %s, %s, %s, %s, %s, %s, %s, %s)",
				name, flowVault, flowAlerts, flowUnblock, flowCloseout, flowRenovate, flowDeploy, flowDefects, flowDevOps, flowSecurity)
		}
	}
	return nil
}

// applyDefects reads the server's [defects] table: the breaker, retention and
// drain policy of every defect-managed repository, and the defect webhooks.
// Configuring webhooks needs [flows.defects] enabled.
func (c *SupervisorConfig) applyDefects(t *defectsTable) error {
	out := config.DefaultSupervisorDefects()
	if t == nil {
		c.Supervisor.Defects = out
		return nil
	}
	for _, d := range []struct {
		key string
		v   string
		dst *string
	}{
		{"poll_interval", t.PollInterval, &out.PollInterval}, {"storm_window", t.StormWindow, &out.StormWindow},
		{"storm_cooldown", t.StormCooldown, &out.StormCooldown}, {"recurrence_window", t.RecurrenceWindow, &out.RecurrenceWindow},
	} {
		if d.v != "" {
			*d.dst = d.v
		}
	}
	for _, n := range []struct {
		v   *int
		dst *int
	}{
		{t.RetentionDays, &out.RetentionDays}, {t.MaxOpenDefectsPerRepo, &out.MaxOpenDefectsPerRepo},
		{t.MaxDailyAutoPRsPerRepo, &out.MaxDailyAutoPRsPerRepo}, {t.StormThreshold, &out.StormThreshold},
		{t.MaxFixAttempts, &out.MaxFixAttempts},
	} {
		if n.v != nil {
			*n.dst = *n.v
		}
	}
	if t.DrainMode != "" {
		out.DrainMode = t.DrainMode
	}
	if t.MaxDrainPriority != nil {
		p := *t.MaxDrainPriority
		out.MaxDrainPriority = &p
	}
	if err := config.ValidateServerDefects(out); err != nil {
		return err
	}
	c.Supervisor.Defects = out

	names := make([]string, 0, len(t.Webhooks))
	for name := range t.Webhooks {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) > 0 {
		c.DefectWebhooks = make(map[string]hubsupervisor.DefectWebhookConfig, len(names))
	}
	for _, name := range names {
		if !alertNamePattern.MatchString(name) {
			return fmt.Errorf("defects.webhooks.%q: webhook names must match %q", name, alertNamePattern.String())
		}
		wh, err := parseDefectWebhook("defects.webhooks."+name, t.Webhooks[name])
		if err != nil {
			return err
		}
		c.DefectWebhooks[name] = wh
	}
	return nil
}

func parseDefectWebhook(prefix string, raw defectWebhookTable) (hubsupervisor.DefectWebhookConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	kind, ok := defects.ParseSourceKind(raw.Mapper)
	if !ok {
		return hubsupervisor.DefectWebhookConfig{}, fmt.Errorf("%s.mapper must be one of %v, not %q", prefix, defects.SourceKinds(), raw.Mapper)
	}
	if (raw.SecretFile == "") == (raw.SecretEnv == "") {
		return hubsupervisor.DefectWebhookConfig{}, fmt.Errorf("%s.secret_file and %s.secret_env: exactly one must be set", prefix, prefix)
	}
	secretFile := ""
	if raw.SecretFile != "" {
		var err error
		if secretFile, err = expandConfigFilePath(prefix+".secret_file", raw.SecretFile); err != nil {
			return hubsupervisor.DefectWebhookConfig{}, err
		}
	}
	if raw.SecretEnv != "" && !envNamePattern.MatchString(raw.SecretEnv) {
		return hubsupervisor.DefectWebhookConfig{}, fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
	}
	target := strings.TrimSpace(raw.TargetRepo)
	if hasControl(raw.TargetRepo) || (enabled && target == "") {
		return hubsupervisor.DefectWebhookConfig{}, fmt.Errorf("%s.target_repo must be a repository without control characters", prefix)
	}
	if raw.DrainMode != "" {
		if err := validateDrainMode(prefix+".drain_mode", raw.DrainMode); err != nil {
			return hubsupervisor.DefectWebhookConfig{}, err
		}
	}
	return hubsupervisor.DefectWebhookConfig{
		Enabled: enabled, Mapper: kind, SecretFile: secretFile, SecretEnv: raw.SecretEnv, TargetRepo: target, DrainMode: raw.DrainMode,
	}, nil
}

func (c *SupervisorConfig) applyAlerts(a alertsTable) error {
	out := config.DefaultSupervisorAlerts()
	if a.PollInterval != "" && a.PollIntervalSeconds != nil {
		return errors.New("alerts.poll_interval and alerts.poll_interval_seconds are mutually exclusive")
	}
	if a.PollInterval != "" {
		d, err := parsePositiveDuration("alerts.poll_interval", a.PollInterval)
		if err != nil {
			return err
		}
		if d < minAlertPollInterval || d > maxAlertPollInterval || d%time.Second != 0 {
			return fmt.Errorf("alerts.poll_interval must be whole seconds from %s to %s", minAlertPollInterval, maxAlertPollInterval)
		}
		out.PollIntervalSeconds = int(d / time.Second)
	}
	if a.PollIntervalSeconds != nil {
		v := *a.PollIntervalSeconds
		if v < 60 || v > 86400 {
			return fmt.Errorf("alerts.poll_interval_seconds must be between 60 and 86400, not %d", v)
		}
		out.PollIntervalSeconds = v
	}
	if a.LookbackHours != nil {
		v := *a.LookbackHours
		if v < 1 || v > 168 {
			return fmt.Errorf("alerts.lookback_hours must be between 1 and 168, not %d", v)
		}
		out.LookbackHours = v
	}
	if a.DrainMode != "" {
		if err := validateDrainMode("alerts.drain_mode", a.DrainMode); err != nil {
			return err
		}
		out.DrainMode = a.DrainMode
	}
	if a.MaxDrainPriority != nil {
		if err := validateDrainPriority("alerts.max_drain_priority", a.MaxDrainPriority); err != nil {
			return err
		}
		p := *a.MaxDrainPriority
		out.MaxDrainPriority = &p
	}
	if a.NoiseRewakeOccurrences != nil {
		v := *a.NoiseRewakeOccurrences
		if v < 0 || v > maxNoiseRewakeThreshold {
			return fmt.Errorf("alerts.noise_rewake_occurrences must be 0 (disabled) or an integer from 1 to %d, not %d", maxNoiseRewakeThreshold, v)
		}
		out.NoiseRewakeOccurrences = v
	}
	if a.NoiseRewakeCooldown != "" {
		d, err := parsePositiveDuration("alerts.noise_rewake_cooldown", a.NoiseRewakeCooldown)
		if err != nil {
			return err
		}
		if d < minNoiseRewakeCooldown || d > maxNoiseRewakeCooldown || d%time.Minute != 0 {
			return fmt.Errorf("alerts.noise_rewake_cooldown must be whole minutes from %s to %s", minNoiseRewakeCooldown, maxNoiseRewakeCooldown)
		}
		out.NoiseRewakeCooldownMinutes = int(d / time.Minute)
	}

	sourceNames := make([]string, 0, len(a.Sources))
	for name := range a.Sources {
		sourceNames = append(sourceNames, name)
	}
	sort.Strings(sourceNames)
	for _, name := range sourceNames {
		if !alertNamePattern.MatchString(name) {
			return fmt.Errorf("alerts.sources.%q: source names must match %q", name, alertNamePattern.String())
		}
		src, err := parseAlertSource("alerts.sources."+name, a.Sources[name])
		if err != nil {
			return err
		}
		out.Sources[name] = src
	}

	if len(a.Webhooks) > 0 {
		whNames := make([]string, 0, len(a.Webhooks))
		for name := range a.Webhooks {
			whNames = append(whNames, name)
		}
		sort.Strings(whNames)
		c.Webhooks = make(map[string]hubsupervisor.WebhookConfig, len(a.Webhooks))
		for _, name := range whNames {
			if !alertNamePattern.MatchString(name) {
				return fmt.Errorf("alerts.webhooks.%q: webhook names must match %q", name, alertNamePattern.String())
			}
			wh, err := parseAlertWebhook("alerts.webhooks."+name, name, a.Webhooks[name])
			if err != nil {
				return err
			}
			c.Webhooks[name] = wh
		}
	}

	c.Supervisor.Alerts = out
	return nil
}

func (c *SupervisorConfig) validateDefectsFlow() error {
	if len(c.DefectWebhooks) > 0 && !c.DefectsFlow {
		return errors.New("defects.webhooks: configuring webhooks requires [flows.defects] enabled = true")
	}
	return nil
}

func (c *SupervisorConfig) validateSecurityFlow() error {
	if len(c.SecurityWebhooks) > 0 && !c.SecurityFlow {
		return errors.New("security.ingest.webhooks: configuring webhooks requires [flows.security] enabled = true")
	}
	return nil
}

func (c *SupervisorConfig) validateAlertsFlow() error {
	if len(c.Webhooks) > 0 && !c.AlertsFlow {
		return errors.New("alerts.webhooks: configuring webhooks requires [flows.alerts] enabled = true")
	}
	if !c.AlertsFlow {
		return nil
	}
	enabledCount := 0
	for _, s := range c.Supervisor.Alerts.Sources {
		if s.Enabled {
			enabledCount++
		}
	}
	for _, wh := range c.Webhooks {
		if wh.Source.Enabled {
			enabledCount++
		}
	}
	if enabledCount == 0 && !c.Watcher.Enabled {
		return errors.New("flows.alerts: enabled requires at least one enabled [alerts.sources.*], [alerts.webhooks.*], or [watcher] enabled = true")
	}
	return nil
}

func parseAlertSource(prefix string, raw alertSourceTable) (config.AlertSource, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	if !slices.Contains([]string{"discord", "datadog", "slack", "custom"}, raw.Provider) {
		return config.AlertSource{}, fmt.Errorf(`%s.provider must be "discord", "datadog", "slack" or "custom"`, prefix)
	}
	switch raw.Transport {
	case "command":
		return config.AlertSource{}, fmt.Errorf(`%s.transport: "command" is refused on lotan-server`, prefix)
	case "http":
		if !config.IsSafeEndpointURL(raw.Endpoint) {
			return config.AlertSource{}, fmt.Errorf("%s.endpoint must be an https URL (or loopback http) with a host and no user info", prefix)
		}
		if raw.Server != "" {
			return config.AlertSource{}, fmt.Errorf(`%s.server must be empty for transport "http"`, prefix)
		}
	case "mcp":
		if raw.Server == "" || strings.ContainsFunc(raw.Server, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return config.AlertSource{}, fmt.Errorf(`%s.server must be a non-empty name without whitespace or control characters for transport "mcp"`, prefix)
		}
		if raw.Endpoint != "" {
			return config.AlertSource{}, fmt.Errorf(`%s.endpoint must be empty for transport "mcp"`, prefix)
		}
	default:
		return config.AlertSource{}, fmt.Errorf(`%s.transport must be "http" or "mcp"`, prefix)
	}

	credModes := 0
	if raw.CredentialEnv != "" {
		credModes++
	}
	if raw.CredentialFile != "" {
		credModes++
	}
	if raw.OIDC != nil {
		credModes++
	}
	if credModes > 1 {
		return config.AlertSource{}, fmt.Errorf("%s: credential_env, credential_file and oidc are mutually exclusive", prefix)
	}
	if raw.CredentialEnv != "" && !envNamePattern.MatchString(raw.CredentialEnv) {
		return config.AlertSource{}, fmt.Errorf("%s.credential_env must be an environment variable name", prefix)
	}
	credFile := ""
	if raw.CredentialFile != "" {
		var err error
		if credFile, err = expandConfigFilePath(prefix+".credential_file", raw.CredentialFile); err != nil {
			return config.AlertSource{}, err
		}
	}
	var oidcCfg *config.AlertSourceOIDC
	if raw.OIDC != nil {
		if raw.Transport != "http" {
			return config.AlertSource{}, fmt.Errorf(`%s.oidc must be set only for transport "http"`, prefix)
		}
		var err error
		if oidcCfg, err = parseAlertSourceOIDC(prefix+".oidc", *raw.OIDC); err != nil {
			return config.AlertSource{}, err
		}
	}

	if (raw.Provider == "discord" || raw.Provider == "slack") && len(raw.ChannelPatterns) == 0 {
		return config.AlertSource{}, fmt.Errorf("%s.channel_patterns must be set for provider %q", prefix, raw.Provider)
	}
	if err := validateAlertRouting(prefix, raw.ChannelPatterns, raw.ExcludeChannels, raw.TargetRepo, raw.ChannelRepos, raw.DrainMode, raw.MaxDrainPriority, raw.ParentEpic); err != nil {
		return config.AlertSource{}, err
	}
	if enabled && raw.Transport == "http" && strings.TrimSpace(raw.TargetRepo) == "" && len(raw.ChannelRepos) == 0 {
		return config.AlertSource{}, fmt.Errorf("%s: enabled http alert source must set target_repo or channel_repos", prefix)
	}

	src := config.DefaultAlertSource()
	src.Enabled = enabled
	src.Provider = raw.Provider
	src.Transport = raw.Transport
	src.Endpoint = raw.Endpoint
	src.Server = raw.Server
	src.CredentialEnv = raw.CredentialEnv
	src.CredentialFile = credFile
	src.OIDC = oidcCfg
	if len(raw.ChannelPatterns) > 0 {
		src.ChannelPatterns = slices.Clone(raw.ChannelPatterns)
	}
	if len(raw.ExcludeChannels) > 0 {
		src.ExcludeChannels = slices.Clone(raw.ExcludeChannels)
	}
	src.TargetRepo = strings.TrimSpace(raw.TargetRepo)
	for glob, repo := range raw.ChannelRepos {
		src.ChannelRepos[glob] = strings.TrimSpace(repo)
	}
	src.DrainMode = raw.DrainMode
	if raw.MaxDrainPriority != nil {
		p := *raw.MaxDrainPriority
		src.MaxDrainPriority = &p
	}
	src.ParentEpic = raw.ParentEpic
	return src, nil
}

func parseAlertSourceOIDC(prefix string, raw alertSourceOIDCTable) (*config.AlertSourceOIDC, error) {
	if (raw.Issuer != "") == (raw.TokenURL != "") {
		return nil, fmt.Errorf("%s.issuer and %s.token_url: exactly one must be set", prefix, prefix)
	}
	if raw.TokenURL != "" && !config.IsSafeEndpointURL(raw.TokenURL) {
		return nil, fmt.Errorf("%s.token_url must be an https URL (or loopback http) with a host and no user info", prefix)
	}
	if raw.Issuer != "" {
		u, err := url.Parse(raw.Issuer)
		if err != nil || !config.IsSafeEndpointURL(raw.Issuer) || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, fmt.Errorf("%s.issuer must be an https URL (or loopback http) with a host, no user info, query or fragment", prefix)
		}
	}
	out := config.DefaultAlertSourceOIDC()
	out.Issuer = raw.Issuer
	out.TokenURL = raw.TokenURL

	if (raw.ClientIDEnv == "") == (raw.ClientIDFile == "") {
		return nil, fmt.Errorf("%s.client_id_env and %s.client_id_file: exactly one must be set", prefix, prefix)
	}
	if raw.ClientIDEnv != "" {
		if !envNamePattern.MatchString(raw.ClientIDEnv) {
			return nil, fmt.Errorf("%s.client_id_env must be an environment variable name", prefix)
		}
		out.ClientIDEnv = raw.ClientIDEnv
	} else {
		p, err := expandConfigFilePath(prefix+".client_id_file", raw.ClientIDFile)
		if err != nil {
			return nil, err
		}
		out.ClientIDFile = p
	}

	if (raw.ClientSecretEnv == "") == (raw.ClientSecretFile == "") {
		return nil, fmt.Errorf("%s.client_secret_env and %s.client_secret_file: exactly one must be set", prefix, prefix)
	}
	if raw.ClientSecretEnv != "" {
		if !envNamePattern.MatchString(raw.ClientSecretEnv) {
			return nil, fmt.Errorf("%s.client_secret_env must be an environment variable name", prefix)
		}
		out.ClientSecretEnv = raw.ClientSecretEnv
	} else {
		p, err := expandConfigFilePath(prefix+".client_secret_file", raw.ClientSecretFile)
		if err != nil {
			return nil, err
		}
		out.ClientSecretFile = p
	}

	switch raw.TokenAuthMethod {
	case "":
	case config.OIDCAuthClientSecretBasic, config.OIDCAuthClientSecretPost:
		out.TokenAuthMethod = raw.TokenAuthMethod
	default:
		return nil, fmt.Errorf("%s.token_auth_method must be %q or %q", prefix, config.OIDCAuthClientSecretBasic, config.OIDCAuthClientSecretPost)
	}
	for _, scope := range raw.Scopes {
		if scope == "" || strings.ContainsFunc(scope, unicode.IsSpace) || hasControl(scope) {
			return nil, fmt.Errorf("%s.scopes entries must be non-empty without whitespace or control characters", prefix)
		}
	}
	if len(raw.Scopes) > 0 {
		out.Scopes = slices.Clone(raw.Scopes)
	}
	if raw.Audience != "" && (strings.TrimSpace(raw.Audience) != raw.Audience || hasControl(raw.Audience)) {
		return nil, fmt.Errorf("%s.audience must have no leading or trailing whitespace or control characters", prefix)
	}
	out.Audience = raw.Audience
	return &out, nil
}

func parseAlertWebhook(prefix, name string, raw alertWebhookTable) (hubsupervisor.WebhookConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	if (raw.SecretFile == "") == (raw.SecretEnv == "") {
		return hubsupervisor.WebhookConfig{}, fmt.Errorf("%s.secret_file and %s.secret_env: exactly one must be set", prefix, prefix)
	}
	secretFile := ""
	if raw.SecretFile != "" {
		var err error
		if secretFile, err = expandConfigFilePath(prefix+".secret_file", raw.SecretFile); err != nil {
			return hubsupervisor.WebhookConfig{}, err
		}
	}
	if raw.SecretEnv != "" && !envNamePattern.MatchString(raw.SecretEnv) {
		return hubsupervisor.WebhookConfig{}, fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
	}
	channel := strings.TrimSpace(raw.Channel)
	if hasControl(raw.Channel) {
		return hubsupervisor.WebhookConfig{}, fmt.Errorf("%s.channel must not contain control characters", prefix)
	}
	if channel == "" {
		channel = name
	}
	if err := validateAlertRouting(prefix, raw.ChannelPatterns, raw.ExcludeChannels, raw.TargetRepo, raw.ChannelRepos, raw.DrainMode, raw.MaxDrainPriority, raw.ParentEpic); err != nil {
		return hubsupervisor.WebhookConfig{}, err
	}
	if enabled && strings.TrimSpace(raw.TargetRepo) == "" && len(raw.ChannelRepos) == 0 {
		return hubsupervisor.WebhookConfig{}, fmt.Errorf("%s: enabled alert webhook must set target_repo or channel_repos", prefix)
	}

	src := config.DefaultAlertSource()
	src.Enabled = enabled
	src.Provider = "custom"
	src.Transport = "http"
	if len(raw.ChannelPatterns) > 0 {
		src.ChannelPatterns = slices.Clone(raw.ChannelPatterns)
	}
	if len(raw.ExcludeChannels) > 0 {
		src.ExcludeChannels = slices.Clone(raw.ExcludeChannels)
	}
	src.TargetRepo = strings.TrimSpace(raw.TargetRepo)
	for glob, repo := range raw.ChannelRepos {
		src.ChannelRepos[glob] = strings.TrimSpace(repo)
	}
	src.DrainMode = raw.DrainMode
	if raw.MaxDrainPriority != nil {
		p := *raw.MaxDrainPriority
		src.MaxDrainPriority = &p
	}
	src.ParentEpic = raw.ParentEpic
	return hubsupervisor.WebhookConfig{
		Source:     src,
		SecretFile: secretFile,
		SecretEnv:  raw.SecretEnv,
		Channel:    channel,
	}, nil
}

func validateAlertRouting(prefix string, patterns, excludes []string, targetRepo string, channelRepos map[string]string, drainMode string, maxPriority *int, parentEpic string) error {
	if err := validateGlobs(prefix+".channel_patterns", patterns); err != nil {
		return err
	}
	if err := validateGlobs(prefix+".exclude_channels", excludes); err != nil {
		return err
	}
	if targetRepo != "" && (strings.TrimSpace(targetRepo) == "" || hasControl(targetRepo)) {
		return fmt.Errorf("%s.target_repo must be non-empty without control characters", prefix)
	}
	routes := make([]string, 0, len(channelRepos))
	for glob := range channelRepos {
		routes = append(routes, glob)
	}
	sort.Strings(routes)
	if err := validateGlobs(prefix+".channel_repos", routes); err != nil {
		return err
	}
	for _, glob := range routes {
		if strings.TrimSpace(channelRepos[glob]) == "" || hasControl(channelRepos[glob]) {
			return fmt.Errorf("%s.channel_repos values must be non-empty without control characters", prefix)
		}
	}
	if drainMode != "" {
		if err := validateDrainMode(prefix+".drain_mode", drainMode); err != nil {
			return err
		}
	}
	if err := validateDrainPriority(prefix+".max_drain_priority", maxPriority); err != nil {
		return err
	}
	if parentEpic != "" && !alertParentEpicPattern.MatchString(parentEpic) {
		return fmt.Errorf("%s.parent_epic must match %q", prefix, alertParentEpicPattern.String())
	}
	return nil
}

func validateDrainMode(key, value string) error {
	if !slices.Contains([]string{config.AlertDrainAuto, config.AlertDrainAsk, config.AlertDrainBeadOnly}, value) {
		return fmt.Errorf("%s must be %q, %q or %q", key, config.AlertDrainAuto, config.AlertDrainAsk, config.AlertDrainBeadOnly)
	}
	return nil
}

func validateDrainPriority(key string, p *int) error {
	if p != nil && (*p < 0 || *p > 4) {
		return fmt.Errorf("%s must be between 0 and 4, not %d", key, *p)
	}
	return nil
}

func validateGlobs(key string, globs []string) error {
	for _, g := range globs {
		if strings.TrimSpace(g) == "" || hasControl(g) {
			return fmt.Errorf("%s entries must be non-empty globs without control characters", key)
		}
		if _, err := path.Match(g, ""); errors.Is(err, path.ErrBadPattern) {
			return fmt.Errorf("%s entries must be valid globs", key)
		}
	}
	return nil
}

func expandConfigFilePath(key, p string) (string, error) {
	if strings.TrimSpace(p) == "" || hasControl(p) {
		return "", fmt.Errorf("%s must be a non-empty path without control characters", key)
	}
	out, err := expandHome(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return out, nil
}

// applyBudgets applies [supervisor.budgets]. A refusal names the key and the
// allowed range, never the offending value.
func (c *SupervisorConfig) applyBudgets(b budgetsTable) error {
	out := DefaultSupervisorBudgets()
	for _, f := range []struct {
		key string
		in  *int
		max int
		dst *int
	}{
		{"max_fix_beads_per_24h", b.MaxFixBeadsPer24h, maxFixBeadsPer24h, &out.MaxFixBeadsPer24h},
		{"max_clear_exhausted_per_24h", b.MaxClearExhaustedPer24h, maxActionPer24h, &out.MaxClearExhaustedPer24h},
		{"max_kill_pane_per_24h", b.MaxKillPanePer24h, maxActionPer24h, &out.MaxKillPanePer24h},
		{"max_lease_abort_per_24h", b.MaxLeaseAbortPer24h, maxActionPer24h, &out.MaxLeaseAbortPer24h},
	} {
		if f.in == nil {
			continue
		}
		if *f.in < 0 || *f.in > f.max {
			return fmt.Errorf("supervisor.budgets.%s must be an integer from 0 to %d", f.key, f.max)
		}
		*f.dst = *f.in
	}
	c.Budgets = out
	return nil
}

func (c *SupervisorConfig) applyUnblock(u unblockTable) error {
	out := config.DefaultSupervisorUnblock()
	if u.PollIntervalSeconds != nil {
		v := *u.PollIntervalSeconds
		if v < 60 || v > 3600 {
			return fmt.Errorf("unblock.poll_interval_seconds must be an integer from 60 to 3600, not %d", v)
		}
		out.PollIntervalSeconds = v
	}
	if u.MaxAutoClearsPerRun != nil {
		v := *u.MaxAutoClearsPerRun
		if v < 1 || v > 5 {
			return fmt.Errorf("unblock.max_auto_clears_per_run must be an integer from 1 to 5, not %d", v)
		}
		out.MaxAutoClearsPerRun = v
	}
	if u.StallMinutes != nil {
		v := *u.StallMinutes
		if v < 5 || v > 120 {
			return fmt.Errorf("unblock.stall_minutes must be an integer from 5 to 120, not %d", v)
		}
		out.StallMinutes = v
	}
	if u.MaxBranchResets != nil {
		v := *u.MaxBranchResets
		if v < 0 || v > 3 {
			return fmt.Errorf("unblock.max_branch_resets must be an integer from 0 to 3, not %d", v)
		}
		out.MaxBranchResets = v
	}
	if u.AutoAdmitBlockers != nil {
		out.AutoAdmitBlockers = *u.AutoAdmitBlockers
	}
	if u.TransientPatterns != nil {
		for _, p := range u.TransientPatterns {
			if strings.TrimSpace(p) == "" || hasControl(p) {
				return errors.New("unblock.transient_patterns entries must be non-empty without control characters")
			}
		}
		out.TransientPatterns = slices.Clone(u.TransientPatterns)
	}
	c.Supervisor.Unblock = out
	return nil
}

func (c *SupervisorConfig) applyCloseout(cl closeoutTable) error {
	out := config.DefaultSupervisorCloseout()
	if cl.MaxRebaseRounds != nil {
		v := *cl.MaxRebaseRounds
		if v < 1 || v > 10 {
			return fmt.Errorf("closeout.max_rebase_rounds must be an integer from 1 to 10, not %d", v)
		}
		out.MaxRebaseRounds = v
	}
	if cl.MaxFixRounds != nil {
		v := *cl.MaxFixRounds
		if v < 0 || v > 10 {
			return fmt.Errorf("closeout.max_fix_rounds must be an integer from 0 to 10, not %d", v)
		}
		out.MaxFixRounds = v
	}
	if cl.AutoCloseResearchEpics != nil {
		out.AutoCloseResearchEpics = *cl.AutoCloseResearchEpics
	}
	if cl.ReleasePleaseWaitMins != nil {
		v := *cl.ReleasePleaseWaitMins
		if v < 1 || v > 30 {
			return fmt.Errorf("closeout.release_please_wait_minutes must be an integer from 1 to 30, not %d", v)
		}
		out.ReleasePleaseWaitMins = v
	}
	c.Supervisor.Closeout = out
	return nil
}

func (c *SupervisorConfig) applyRenovate(r renovateTable) error {
	out := config.DefaultSupervisorRenovate()
	if r.PollIntervalMinutes != nil {
		v := *r.PollIntervalMinutes
		if v < 1 || v > 1440 {
			return fmt.Errorf("renovate.poll_interval_minutes must be an integer from 1 to 1440, not %d", v)
		}
		out.PollIntervalMinutes = v
	}
	if r.AutoMergeMajors != nil {
		out.AutoMergeMajors = *r.AutoMergeMajors
	}
	if r.MergeMethod != "" {
		if !slices.Contains([]string{"squash", "merge", "rebase"}, r.MergeMethod) {
			return errors.New(`renovate.merge_method must be "squash", "merge" or "rebase"`)
		}
		out.MergeMethod = r.MergeMethod
	}
	if r.MaxFixAttempts != nil {
		v := *r.MaxFixAttempts
		if v < 0 || v > 10 {
			return fmt.Errorf("renovate.max_fix_attempts must be an integer from 0 to 10, not %d", v)
		}
		out.MaxFixAttempts = v
	}
	if r.Authors != nil {
		if len(r.Authors) == 0 {
			return errors.New("renovate.authors must list at least one author")
		}
		if err := validateRenovateAuthors("renovate.authors", r.Authors); err != nil {
			return err
		}
		out.Authors = slices.Clone(r.Authors)
	}
	if r.Labels != nil {
		if err := validateRenovateLabels("renovate.labels", r.Labels); err != nil {
			return err
		}
		out.Labels = slices.Clone(r.Labels)
	}
	c.Supervisor.Renovate = out
	return nil
}

func validateRenovateAuthors(key string, authors []string) error {
	for _, a := range authors {
		if a == "" || strings.ContainsFunc(a, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return fmt.Errorf("%s entries must be non-empty without whitespace or control characters", key)
		}
	}
	return nil
}

func validateRenovateLabels(key string, labels []string) error {
	for _, l := range labels {
		if l == "" || hasControl(l) {
			return fmt.Errorf("%s entries must be non-empty without control characters", key)
		}
	}
	return nil
}

func (c *SupervisorConfig) applyRepos(raw map[string]repoTable) error {
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]RepoOverride, len(raw))
	for _, name := range names {
		norm := strings.ToLower(strings.TrimSpace(name))
		if norm == "" || hasControl(norm) {
			return errors.New("repos: repository key must be non-empty without control characters")
		}
		if _, dup := out[norm]; dup {
			return fmt.Errorf("repos.%q: duplicate repository key after lowercasing", norm)
		}
		prefix := "repos." + norm
		rt := raw[name]
		var ov RepoOverride
		if rt.Guardrails != nil && rt.Guardrails.NeverUnattended != nil {
			if err := validateNeverUnattended(prefix+".guardrails.never_unattended", rt.Guardrails.NeverUnattended); err != nil {
				return err
			}
			ov.Guardrails.NeverUnattended = slices.Clone(rt.Guardrails.NeverUnattended)
		}
		if rt.Closeout != nil {
			if rt.Closeout.TerminalGate != "" && !slices.Contains([]string{"commit", "draft-pr", "ready-pr", "merged-pr"}, rt.Closeout.TerminalGate) {
				return fmt.Errorf(`%s.closeout.terminal_gate must be "commit", "draft-pr", "ready-pr" or "merged-pr"`, prefix)
			}
			ov.Closeout = hubsupervisor.CloseoutRepoPolicy{
				Enabled:      rt.Closeout.Enabled,
				TerminalGate: rt.Closeout.TerminalGate,
			}
		}
		if rt.Renovate != nil {
			if rt.Renovate.MergeMethod != "" && !slices.Contains([]string{"squash", "merge", "rebase"}, rt.Renovate.MergeMethod) {
				return fmt.Errorf(`%s.renovate.merge_method must be "squash", "merge" or "rebase"`, prefix)
			}
			if rt.Renovate.MaxFixAttempts != nil && (*rt.Renovate.MaxFixAttempts < 0 || *rt.Renovate.MaxFixAttempts > 10) {
				return fmt.Errorf("%s.renovate.max_fix_attempts must be an integer from 0 to 10", prefix)
			}
			if rt.Renovate.Authors != nil {
				if len(rt.Renovate.Authors) == 0 {
					return fmt.Errorf("%s.renovate.authors must list at least one author", prefix)
				}
				if err := validateRenovateAuthors(prefix+".renovate.authors", rt.Renovate.Authors); err != nil {
					return err
				}
			}
			if rt.Renovate.Labels != nil {
				if err := validateRenovateLabels(prefix+".renovate.labels", rt.Renovate.Labels); err != nil {
					return err
				}
			}
			ov.Renovate = &hubsupervisor.RenovateRepoOverride{
				Enabled:         rt.Renovate.Enabled,
				AutoMergeMajors: rt.Renovate.AutoMergeMajors,
				MergeMethod:     rt.Renovate.MergeMethod,
				MaxFixAttempts:  rt.Renovate.MaxFixAttempts,
				Authors:         slices.Clone(rt.Renovate.Authors),
				Labels:          slices.Clone(rt.Renovate.Labels),
				Guardrails:      ov.Guardrails,
			}
		}
		if rt.DevOps != nil {
			if err := hubsupervisor.ValidateDevOpsSLOOverride(rt.DevOps); err != nil {
				return fmt.Errorf("%s.devops: %w", prefix, err)
			}
			ov.DevOps = rt.DevOps
		}
		if rt.Deploy != nil {
			if rt.Deploy.Adapter != "" {
				if _, ok := c.Adapters[rt.Deploy.Adapter]; !ok {
					return fmt.Errorf("%s.deploy.adapter %q is not declared in [deploy.adapters]", prefix, rt.Deploy.Adapter)
				}
			}
			ov.Deploy = RepoDeployOverride{
				Enabled:         rt.Deploy.Enabled,
				RequireApproval: rt.Deploy.RequireApproval,
				Adapter:         rt.Deploy.Adapter,
				PreflightVault:  toPreflightVaultSpecs(rt.Deploy.PreflightVault),
			}
		}
		if rt.Vault != nil {
			rp, err := parseRepoVault(prefix+".vault", *rt.Vault, c.Vault != nil)
			if err != nil {
				return err
			}
			ov.Vault = &rp
			if c.VaultPolicyConfig.Repos == nil {
				c.VaultPolicyConfig.Repos = make(map[string]hubvault.RepoVaultPolicy)
			}
			c.VaultPolicyConfig.Repos[norm] = rp
			if trimmed := strings.TrimSpace(name); trimmed != norm {
				c.VaultPolicyConfig.Repos[trimmed] = rp
			}
		}
		if rt.Acceptance != nil {
			mode := strings.TrimSpace(rt.Acceptance.Mode)
			if mode != "" && mode != lifecycleconfig.AcceptanceModeRequired && mode != lifecycleconfig.AcceptanceModeOff {
				return fmt.Errorf(`%s.acceptance.mode must be "required" or "off"`, prefix)
			}
			if r := rt.Acceptance.MaxRemediationRounds; r != nil && (*r < 0 || *r > maxAcceptanceRemediationRounds) {
				return fmt.Errorf("%s.acceptance.max_remediation_rounds must be an integer from 0 to %d", prefix, maxAcceptanceRemediationRounds)
			}
			ov.Acceptance = RepoAcceptanceOverride{Mode: mode, MaxRemediationRounds: rt.Acceptance.MaxRemediationRounds}
		}
		if rt.Release != nil {
			rel, err := parseRepoRelease(prefix+".release", *rt.Release)
			if err != nil {
				return err
			}
			ov.Release = rel
		}
		if rt.ReleasePipeline != nil {
			rp, err := parseRepoReleasePipeline(prefix+".release_pipeline", *rt.ReleasePipeline, c.Adapters)
			if err != nil {
				return err
			}
			ov.ReleasePipeline = rp
		}
		if rt.Security != nil {
			secOv, err := parseRepoSecurity(prefix+".security", *rt.Security, ov.Guardrails)
			if err != nil {
				return err
			}
			ov.Security = secOv
		}
		if rt.ReleaseControl != nil {
			rc, err := parseRepoReleaseControl(prefix+".release_control", norm, *rt.ReleaseControl)
			if err != nil {
				return err
			}
			ov.ReleaseControl = rc
		}
		out[norm] = ov
	}
	c.Repos = out
	return nil
}

func (c *SupervisorConfig) applyDevOps(d devopsTable) error {
	out := c.Supervisor.DevOps
	if d.PollInterval != "" {
		v, err := parsePositiveDuration("devops.poll_interval", d.PollInterval)
		if err != nil {
			return err
		}
		if v < minDevOpsPollInterval || v > maxDevOpsPollInterval || v%time.Minute != 0 {
			return fmt.Errorf("devops.poll_interval must be whole minutes from %s to %s", minDevOpsPollInterval, maxDevOpsPollInterval)
		}
		out.PollIntervalMinutes = int(v / time.Minute)
	}
	if d.Cooldown != "" {
		v, err := parsePositiveDuration("devops.cooldown", d.Cooldown)
		if err != nil {
			return err
		}
		if v < minDevOpsCooldown || v > maxDevOpsCooldown || v%time.Hour != 0 {
			return fmt.Errorf("devops.cooldown must be whole hours from %s to %s", minDevOpsCooldown, maxDevOpsCooldown)
		}
		out.CooldownHours = int(v / time.Hour)
	}
	for _, r := range []struct {
		key      string
		v        *int
		dst      *int
		low, top int
	}{
		{"retention_days", d.RetentionDays, &out.RetentionDays, 7, 365},
		{"max_open_beads_per_repo", d.MaxOpenBeadsPerRepo, &out.MaxOpenBeadsPerRepo, 1, 20},
		{"max_api_calls_per_tick", d.MaxAPICallsPerTick, &c.DevOpsMaxAPICallsPerTick, 10, 500},
		{"cpd_min_samples", d.CPDMinSamples, &out.CPDMinSamples, 5, 50},
		{"cpd_window_size", d.CPDWindowSize, &out.CPDWindowSize, 10, 200},
	} {
		if r.v == nil {
			continue
		}
		if *r.v < r.low || *r.v > r.top {
			return fmt.Errorf("devops.%s must be an integer from %d to %d, not %d", r.key, r.low, r.top, *r.v)
		}
		*r.dst = *r.v
	}
	if out.CPDWindowSize < 2*out.CPDMinSamples {
		return errors.New("devops.cpd_window_size must be at least twice cpd_min_samples")
	}
	for _, r := range []struct {
		key      string
		v        *float64
		dst      *float64
		low, top float64
	}{
		{"cpd_max_p_value", d.CPDMaxPValue, &out.CPDMaxPValue, 0.0001, 0.05},
		{"cpd_min_relative_delta", d.CPDMinRelativeDelta, &out.CPDMinRelativeDelta, 0.05, 2.0},
		{"cpd_min_absolute_ms", d.CPDMinAbsoluteMS, &out.CPDMinAbsoluteMS, 0, 86400000},
	} {
		if r.v == nil {
			continue
		}
		if !(*r.v >= r.low && *r.v <= r.top) {
			return fmt.Errorf("devops.%s must be a number from %g to %g", r.key, r.low, r.top)
		}
		*r.dst = *r.v
	}
	if d.DrainMode != "" {
		if err := validateDrainMode("devops.drain_mode", d.DrainMode); err != nil {
			return err
		}
		out.DrainMode = d.DrainMode
	}
	if err := validateDrainPriority("devops.max_drain_priority", d.MaxDrainPriority); err != nil {
		return err
	}
	if d.MaxDrainPriority != nil {
		p := *d.MaxDrainPriority
		out.MaxDrainPriority = &p
	}
	if d.ParentEpic != "" {
		if !alertParentEpicPattern.MatchString(d.ParentEpic) {
			return fmt.Errorf("devops.parent_epic must match %q", alertParentEpicPattern.String())
		}
		out.ParentEpic = d.ParentEpic
	}
	if d.GitHubPoll != nil {
		c.DevOpsGitHubPoll = *d.GitHubPoll
	}
	ingest, err := parseDevOpsIngest(d.Ingest)
	if err != nil {
		return err
	}
	c.DevOpsIngest = ingest
	c.Supervisor.DevOps = out
	return nil
}

// parseDevOpsIngest validates the [devops.ingest."owner/repo"] entries:
// exactly one of secret_file and secret_env each, keyed by a lowercased
// owner/repo.
func parseDevOpsIngest(raw map[string]devopsIngestTable) (map[string]hubsupervisor.DevOpsIngestConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]hubsupervisor.DevOpsIngestConfig, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		norm := strings.ToLower(strings.TrimSpace(name))
		prefix := fmt.Sprintf("devops.ingest.%q", norm)
		if !ownerRepoPattern.MatchString(norm) {
			return nil, fmt.Errorf("devops.ingest: repository keys must be \"owner/repo\" matching %q", ownerRepoPattern.String())
		}
		if _, dup := out[norm]; dup {
			return nil, fmt.Errorf("%s: duplicate repository key after lowercasing", prefix)
		}
		t := raw[name]
		if (t.SecretFile == "") == (t.SecretEnv == "") {
			return nil, fmt.Errorf("%s.secret_file and %s.secret_env: exactly one must be set", prefix, prefix)
		}
		ic := hubsupervisor.DevOpsIngestConfig{Enabled: true, SecretEnv: t.SecretEnv}
		if t.Enabled != nil {
			ic.Enabled = *t.Enabled
		}
		if t.SecretEnv != "" && !envNamePattern.MatchString(t.SecretEnv) {
			return nil, fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
		}
		if t.SecretFile != "" {
			p, err := expandConfigFilePath(prefix+".secret_file", t.SecretFile)
			if err != nil {
				return nil, err
			}
			ic.SecretFile = p
		}
		out[norm] = ic
	}
	return out, nil
}

// maxAcceptanceRemediationRounds bounds [repos.<r>.acceptance]
// max_remediation_rounds, as lifecycle [acceptance] does.
const maxAcceptanceRemediationRounds = 5

// acceptancePolicy is repo's epic acceptance gate policy: the defaults (mode
// "required", max_remediation_rounds 2) with any [repos.<r>.acceptance]
// override applied.
func (c SupervisorConfig) acceptancePolicy(repo hubstore.Repo) lifecycleconfig.Acceptance {
	a := lifecycleconfig.Acceptance{
		Mode:                 lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired, Source: lifecycleconfig.Core},
		MaxRemediationRounds: lifecycleconfig.Point[int]{Value: lifecycleconfig.DefaultAcceptanceMaxRemediationRounds, Source: lifecycleconfig.Core},
	}
	ov, ok := c.repoOverride(repo)
	if !ok {
		return a
	}
	if ov.Acceptance.Mode != "" {
		a.Mode = lifecycleconfig.Point[string]{Value: ov.Acceptance.Mode, Source: lifecycleconfig.Global}
	}
	if r := ov.Acceptance.MaxRemediationRounds; r != nil {
		a.MaxRemediationRounds = lifecycleconfig.Point[int]{Value: *r, Source: lifecycleconfig.Global}
	}
	return a
}

// acceptanceResolver is acceptancePolicy as the resolver the hub's
// components take.
func (c SupervisorConfig) acceptanceResolver(repo hubstore.Repo) (lifecycleconfig.Acceptance, error) {
	return c.acceptancePolicy(repo), nil
}

// neverUnattended is the guardrail tokens of repo: the top-level
// [guardrails] never_unattended plus the repository's own.
func (c SupervisorConfig) neverUnattended(repo hubstore.Repo) []string {
	out := slices.Clone(c.Guardrails.NeverUnattended)
	for _, tok := range c.repoGuardrails(repo).NeverUnattended {
		if !slices.Contains(out, tok) {
			out = append(out, tok)
		}
	}
	return out
}

func (c *SupervisorConfig) applyReleasePRs(t releasePRsTable) error {
	for _, f := range []struct {
		key string
		raw string
		max time.Duration
		dst *time.Duration
	}{
		{"release_prs.poll_interval", t.PollInterval, maxReleasePRsInterval, &c.ReleasePRsInterval},
		{"release_prs.nudge_after", t.NudgeAfter, maxReleasePRNudgeAfter, &c.ReleasePRNudgeAfter},
		{"release_prs.sync_cooldown", t.SyncCooldown, maxReleasePRSyncCooldown, &c.ReleasePRSyncCooldown},
	} {
		if f.raw == "" {
			continue
		}
		d, err := parsePositiveDuration(f.key, f.raw)
		if err != nil {
			return err
		}
		if d > f.max {
			return fmt.Errorf("%s must be at most %s", f.key, f.max)
		}
		*f.dst = d
	}
	return nil
}

// parseRepoRelease validates one [repos."<id>".release] table and fills the
// fail-closed defaults: human merges, no merging without CI signal, squash,
// the "release-please" workflow and a 45 minute release timeout.
func parseRepoRelease(prefix string, t repoReleaseTable) (hubsupervisor.ReleaseRepoPolicy, error) {
	p := hubsupervisor.ReleaseRepoPolicy{
		Mode:           t.Mode,
		WorkflowName:   hubsupervisor.DefaultReleaseWorkflowName,
		ReleasePRMerge: hubsupervisor.ReleasePRMergeHuman,
		MergeMethod:    "squash",
		TimeoutMinutes: hubsupervisor.DefaultReleaseTimeoutMinutes,
	}
	if !slices.Contains([]string{"", "none", hubsupervisor.ReleaseModeReleasePlease, "workflow"}, t.Mode) {
		return p, fmt.Errorf(`%s.mode must be "", "none", "release-please" or "workflow"`, prefix)
	}
	if t.WorkflowName != "" {
		// GitHub Actions workflow names routinely contain spaces
		// ("Release Please"); only padding and control characters are refused.
		if strings.TrimSpace(t.WorkflowName) != t.WorkflowName || strings.ContainsFunc(t.WorkflowName, unicode.IsControl) {
			return p, fmt.Errorf("%s.workflow_name must not have leading or trailing whitespace or contain control characters", prefix)
		}
		p.WorkflowName = t.WorkflowName
	}
	if t.ReleasePRMerge != "" {
		if err := checkReleasePRMerge(prefix+".release_pr_merge", t.ReleasePRMerge); err != nil {
			return p, err
		}
		p.ReleasePRMerge = t.ReleasePRMerge
	}
	if t.AllowNoChecks != nil {
		p.AllowNoChecks = *t.AllowNoChecks
	}
	if t.MergeMethod != "" {
		if !slices.Contains([]string{"squash", "merge", "rebase"}, t.MergeMethod) {
			return p, fmt.Errorf(`%s.merge_method must be "squash", "merge" or "rebase"`, prefix)
		}
		p.MergeMethod = t.MergeMethod
	}
	if t.TimeoutMinutes != nil {
		v := *t.TimeoutMinutes
		if v < minReleaseTimeoutMinutes || v > maxReleaseTimeoutMinutes {
			return p, fmt.Errorf("%s.timeout_minutes must be an integer from %d to %d, not %d", prefix, minReleaseTimeoutMinutes, maxReleaseTimeoutMinutes, v)
		}
		p.TimeoutMinutes = v
	}
	if t.Components != nil {
		cp := prefix + ".components"
		for _, l := range []struct {
			key  string
			list []string
		}{{cp + ".allow", t.Components.Allow}, {cp + ".deny", t.Components.Deny}} {
			for _, name := range l.list {
				if err := checkComponentName(l.key, name); err != nil {
					return p, err
				}
			}
		}
		p.ComponentsAllow = slices.Clone(t.Components.Allow)
		p.ComponentsDeny = slices.Clone(t.Components.Deny)
		for _, name := range slices.Sorted(maps.Keys(t.Components.ReleasePRMerge)) {
			v := t.Components.ReleasePRMerge[name]
			if err := checkComponentName(cp+".release_pr_merge", name); err != nil {
				return p, err
			}
			if err := checkReleasePRMerge(cp+".release_pr_merge."+name, v); err != nil {
				return p, err
			}
		}
		p.ComponentMerge = maps.Clone(t.Components.ReleasePRMerge)
	}
	return p, nil
}

func checkReleasePRMerge(key, v string) error {
	if v != hubsupervisor.ReleasePRMergeAuto && v != hubsupervisor.ReleasePRMergeHuman {
		return fmt.Errorf(`%s must be "auto" or "human"`, key)
	}
	return nil
}

func checkComponentName(key, name string) error {
	if strings.TrimSpace(name) == "" || hasControl(name) {
		return fmt.Errorf("%s entries must be non-empty component names without control characters", key)
	}
	return nil
}

func (c *SupervisorConfig) applyReleasePipeline(t releasePipelineTable) error {
	if t.Enabled != nil {
		c.ReleasePipeline.Enabled = *t.Enabled
	}
	if t.PollInterval != "" {
		d, err := parsePositiveDuration("release_pipeline.poll_interval", t.PollInterval)
		if err != nil {
			return err
		}
		if d < minReleasePipelineInterval || d > maxReleasePipelineInterval {
			return fmt.Errorf("release_pipeline.poll_interval must be between %s and %s", minReleasePipelineInterval, maxReleasePipelineInterval)
		}
		c.ReleasePipeline.PollInterval = d
	}
	if t.RequireAttestationForReleasePR != nil {
		c.ReleasePipeline.RequireAttestationForReleasePR = *t.RequireAttestationForReleasePR
	}
	if t.DeterministicCap != "" {
		d, err := parsePositiveDuration("release_pipeline.deterministic_cap", t.DeterministicCap)
		if err != nil {
			return err
		}
		if d > maxReleasePipelineDeterministicCap {
			return fmt.Errorf("release_pipeline.deterministic_cap must be at most %s", maxReleasePipelineDeterministicCap)
		}
		c.ReleasePipeline.DeterministicCap = d
	}
	if t.AgenticCap != "" {
		d, err := parsePositiveDuration("release_pipeline.agentic_cap", t.AgenticCap)
		if err != nil {
			return err
		}
		if d > maxReleasePipelineAgenticCap {
			return fmt.Errorf("release_pipeline.agentic_cap must be at most %s", maxReleasePipelineAgenticCap)
		}
		c.ReleasePipeline.AgenticCap = d
	}
	if t.MaxRCCycles != nil {
		v := *t.MaxRCCycles
		if v < minReleasePipelineRCCycles || v > maxReleasePipelineRCCycles {
			return fmt.Errorf("release_pipeline.max_rc_cycles must be an integer from %d to %d, not %d", minReleasePipelineRCCycles, maxReleasePipelineRCCycles, v)
		}
		c.ReleasePipeline.MaxRCCycles = v
	}
	return nil
}

func parseRepoReleasePipeline(prefix string, t repoReleasePipelineTable, adapters map[string]hubdeploy.DeployAdapterConfig) (RepoReleasePipelineOverride, error) {
	if t.Archetype != "" && !slices.Contains([]string{
		hubstore.ReleaseArchetypeVersionedArtifact,
		hubstore.ReleaseArchetypeStagedMonorepo,
		hubstore.ReleaseArchetypeContinuousGitOps,
	}, t.Archetype) {
		return RepoReleasePipelineOverride{}, fmt.Errorf(`%s.archetype must be %q, %q or %q`,
			prefix, hubstore.ReleaseArchetypeVersionedArtifact, hubstore.ReleaseArchetypeStagedMonorepo, hubstore.ReleaseArchetypeContinuousGitOps)
	}
	if t.RCQualifyWorkflow != "" {
		if strings.TrimSpace(t.RCQualifyWorkflow) != t.RCQualifyWorkflow || hasControl(t.RCQualifyWorkflow) ||
			strings.ContainsAny(t.RCQualifyWorkflow, `/\`) || strings.Contains(t.RCQualifyWorkflow, "..") {
			return RepoReleasePipelineOverride{}, fmt.Errorf("%s.rc_qualify_workflow must be a workflow filename without path separators or control characters", prefix)
		}
	}
	if t.StagingAdapter != "" {
		if _, ok := adapters[t.StagingAdapter]; !ok {
			return RepoReleasePipelineOverride{}, fmt.Errorf("%s.staging_adapter %q is not declared in [deploy.adapters]", prefix, t.StagingAdapter)
		}
	}
	if t.ProdSoakAdapter != "" {
		if _, ok := adapters[t.ProdSoakAdapter]; !ok {
			return RepoReleasePipelineOverride{}, fmt.Errorf("%s.prod_soak_adapter %q is not declared in [deploy.adapters]", prefix, t.ProdSoakAdapter)
		}
	}
	if t.MaxRCCycles != nil {
		v := *t.MaxRCCycles
		if v < minReleasePipelineRCCycles || v > maxReleasePipelineRCCycles {
			return RepoReleasePipelineOverride{}, fmt.Errorf("%s.max_rc_cycles must be an integer from %d to %d, not %d", prefix, minReleasePipelineRCCycles, maxReleasePipelineRCCycles, v)
		}
	}
	return RepoReleasePipelineOverride(t), nil
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func (c *SupervisorConfig) applySecurity(s securityTable) error {
	out := config.DefaultSupervisorSecurity()
	if s.PollIntervalMinutes != nil {
		v := *s.PollIntervalMinutes
		if v < 5 || v > 1440 {
			return fmt.Errorf("security.poll_interval_minutes must be an integer from 5 to 1440, not %d", v)
		}
		out.PollIntervalMinutes = v
	}
	if s.PollGitHub != nil {
		out.PollGitHub = *s.PollGitHub
	}
	if s.MinSeverity != "" {
		if !slices.Contains([]string{"critical", "high", "medium", "low"}, s.MinSeverity) {
			return errors.New(`security.min_severity must be "critical", "high", "medium" or "low"`)
		}
		out.MinSeverity = s.MinSeverity
	}
	if s.MaxOpenBeads != nil {
		v := *s.MaxOpenBeads
		if v < 1 || v > 20 {
			return fmt.Errorf("security.max_open_beads must be an integer from 1 to 20, not %d", v)
		}
		out.MaxOpenBeads = v
	}
	if s.MergeMethod != "" {
		if !slices.Contains([]string{"squash", "merge", "rebase"}, s.MergeMethod) {
			return errors.New(`security.merge_method must be "squash", "merge" or "rebase"`)
		}
		out.MergeMethod = s.MergeMethod
	}
	if s.Audit != nil {
		if s.Audit.Enabled != nil {
			out.AuditEnabled = *s.Audit.Enabled
		}
		if s.Audit.IntervalDays != nil {
			v := *s.Audit.IntervalDays
			if v < 1 || v > 90 {
				return fmt.Errorf("security.audit.interval_days must be an integer from 1 to 90, not %d", v)
			}
			out.AuditIntervalDays = v
		}
	}
	if s.Ingest != nil && len(s.Ingest.Webhooks) > 0 {
		names := make([]string, 0, len(s.Ingest.Webhooks))
		for name := range s.Ingest.Webhooks {
			names = append(names, name)
		}
		sort.Strings(names)
		c.SecurityWebhooks = make(map[string]hubsupervisor.SecurityWebhookConfig, len(s.Ingest.Webhooks))
		for _, name := range names {
			if err := security.ValidateSource(name); err != nil {
				return fmt.Errorf("security.ingest.webhooks.%q: %w", name, err)
			}
			if security.IsReservedPollSource(name) {
				return fmt.Errorf("security.ingest.webhooks.%q: reserved for server-side GitHub alert polling", name)
			}
			wh, err := parseSecurityWebhook("security.ingest.webhooks."+name, s.Ingest.Webhooks[name])
			if err != nil {
				return err
			}
			c.SecurityWebhooks[name] = wh
		}
	}
	if s.Rotation != nil {
		adapters, err := parseRotationAdapters(s.Rotation.Adapters, c.Vault != nil)
		if err != nil {
			return err
		}
		c.RotationAdapters = adapters
		rules, err := parseRotationRules(s.Rotation.Rules, adapters, c.Vault != nil)
		if err != nil {
			return err
		}
		c.RotationRules = rules
	}
	c.Supervisor.Security = out
	return nil
}

func parseSecurityWebhook(prefix string, raw securityWebhookTable) (hubsupervisor.SecurityWebhookConfig, error) {
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}
	if raw.Format != "" {
		switch raw.Format {
		case security.SourceGeneric, security.SourceGovulncheck, security.SourceTrivy, security.SourceGitleaks, security.SourceSARIF:
		default:
			return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf(`%s.format must be "generic", "govulncheck", "trivy", "gitleaks" or "sarif"`, prefix)
		}
	}
	if (raw.SecretFile == "") == (raw.SecretEnv == "") {
		return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf("%s.secret_file and %s.secret_env: exactly one must be set", prefix, prefix)
	}
	secretFile := ""
	if raw.SecretFile != "" {
		var err error
		if secretFile, err = expandConfigFilePath(prefix+".secret_file", raw.SecretFile); err != nil {
			return hubsupervisor.SecurityWebhookConfig{}, err
		}
		if enabled {
			st, err := os.Stat(secretFile)
			if err != nil {
				return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf("%s.secret_file: %w", prefix, err)
			}
			if st.IsDir() {
				return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf("%s.secret_file is a directory", prefix)
			}
		}
	}
	if raw.SecretEnv != "" && !envNamePattern.MatchString(raw.SecretEnv) {
		return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf("%s.secret_env must be an environment variable name", prefix)
	}
	var repos []string
	for _, r := range raw.Repos {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" || hasControl(trimmed) {
			return hubsupervisor.SecurityWebhookConfig{}, fmt.Errorf("%s.repos entries must be non-empty without control characters", prefix)
		}
		repos = append(repos, trimmed)
	}
	return hubsupervisor.SecurityWebhookConfig{
		Enabled:    enabled,
		Format:     raw.Format,
		SecretFile: secretFile,
		SecretEnv:  raw.SecretEnv,
		Repos:      repos,
	}, nil
}

func parseRotationAdapters(raw map[string]rotationAdapterTable, haveVault bool) (map[string]hubrotate.RotationAdapterConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]hubrotate.RotationAdapterConfig, len(raw))
	for _, name := range names {
		a := raw[name]
		key := "security.rotation.adapters." + name
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("security.rotation.adapters: an adapter name is empty")
		}
		ac := hubrotate.RotationAdapterConfig{
			Command:       a.Command,
			VerifyCommand: a.VerifyCommand,
			VaultPolicy:   strings.TrimSpace(a.VaultPolicy),
			Env:           a.Env,
		}
		if a.Timeout != "" {
			var err error
			if ac.Timeout, err = parsePositiveDuration(key+".timeout", a.Timeout); err != nil {
				return nil, err
			}
		}
		if err := ac.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if ac.VaultPolicy != "" {
			if !haveVault {
				return nil, fmt.Errorf("%s: vault_policy needs a [vault] table", key)
			}
			if err := checkPolicyName(key+".vault_policy", ac.VaultPolicy); err != nil {
				return nil, err
			}
		}
		out[name] = ac
	}
	return out, nil
}

func parseRotationRules(raw map[string]rotationRuleTable, adapters map[string]hubrotate.RotationAdapterConfig, haveVault bool) (map[string]SecurityRotationRuleSpec, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]SecurityRotationRuleSpec, len(raw))
	for _, name := range names {
		r := raw[name]
		key := "security.rotation.rules." + name
		if strings.TrimSpace(name) == "" || hasControl(name) {
			return nil, errors.New("security.rotation.rules: rule name must be non-empty without control characters")
		}
		if r.RotationCooldown != "" && r.Cooldown != "" {
			return nil, fmt.Errorf("%s: rotation_cooldown and cooldown are mutually exclusive", key)
		}
		var cooldown time.Duration
		rawCD := r.RotationCooldown
		cdField := ".rotation_cooldown"
		if rawCD == "" {
			rawCD = r.Cooldown
			cdField = ".cooldown"
		}
		if rawCD != "" {
			var err error
			if cooldown, err = parsePositiveDuration(key+cdField, rawCD); err != nil {
				return nil, err
			}
		}
		var interval time.Duration
		if r.RotateInterval != "" {
			var err error
			if interval, err = parsePositiveDuration(key+".rotate_interval", r.RotateInterval); err != nil {
				return nil, err
			}
		}
		rc := hubrotate.RotationRuleConfig{
			Backend:        hubrotate.Backend(strings.TrimSpace(r.Backend)),
			Adapter:        strings.TrimSpace(r.Adapter),
			Mount:          strings.TrimSpace(r.Mount),
			Path:           strings.TrimSpace(r.Path),
			Key:            strings.TrimSpace(r.Key),
			Role:           strings.TrimSpace(r.Role),
			Bytes:          r.Bytes,
			Encoding:       strings.TrimSpace(r.Encoding),
			AutoRotate:     r.AutoRotate,
			Cooldown:       cooldown,
			RotateInterval: interval,
		}
		if err := rc.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if rc.Backend != hubrotate.BackendAdapter && !haveVault {
			return nil, fmt.Errorf("%s: backend %q needs a [vault] table", key, rc.Backend)
		}
		if rc.Adapter != "" {
			ac, ok := adapters[rc.Adapter]
			if !ok {
				return nil, fmt.Errorf("%s.adapter %q is not declared in [security.rotation.adapters]", key, rc.Adapter)
			}
			if rc.Backend == hubrotate.BackendAppRole && len(ac.VerifyCommand) == 0 {
				return nil, fmt.Errorf("%s: vault_approle adapter %q must set verify_command", key, rc.Adapter)
			}
		}
		if err := validateGlobs(key+".paths", r.Paths); err != nil {
			return nil, err
		}
		for _, st := range r.SecretTypes {
			if strings.TrimSpace(st) == "" || hasControl(st) {
				return nil, fmt.Errorf("%s.secret_types entries must be non-empty without control characters", key)
			}
		}
		for _, repo := range r.Repos {
			if strings.TrimSpace(repo) == "" || hasControl(repo) {
				return nil, fmt.Errorf("%s.repos entries must be non-empty without control characters", key)
			}
		}
		targetRef := strings.TrimSpace(r.TargetRef)
		if hasControl(targetRef) {
			return nil, fmt.Errorf("%s.target_ref must not contain control characters", key)
		}
		if targetRef == "" {
			targetRef = defaultRotationTargetRef(rc)
		}
		out[name] = SecurityRotationRuleSpec{
			Config:      rc,
			TargetRef:   targetRef,
			SecretTypes: slices.Clone(r.SecretTypes),
			Paths:       slices.Clone(r.Paths),
			Repos:       slices.Clone(r.Repos),
		}
	}
	return out, nil
}

func defaultRotationTargetRef(rc hubrotate.RotationRuleConfig) string {
	switch rc.Backend {
	case hubrotate.BackendKVv2:
		return rc.Mount + "/" + rc.Path + "#" + rc.Key
	case hubrotate.BackendAppRole:
		return rc.Mount + "/role/" + rc.Role
	case hubrotate.BackendLease:
		return "vault_lease"
	default:
		return rc.Adapter
	}
}

func parseRepoSecurity(prefix string, raw repoSecurityTable, guard config.Guardrails) (*hubsupervisor.SecurityRepoOverride, error) {
	if raw.MinSeverity != "" && !slices.Contains([]string{"critical", "high", "medium", "low"}, raw.MinSeverity) {
		return nil, fmt.Errorf(`%s.min_severity must be "critical", "high", "medium" or "low"`, prefix)
	}
	if raw.MaxOpenBeads != nil && (*raw.MaxOpenBeads < 1 || *raw.MaxOpenBeads > 20) {
		return nil, fmt.Errorf("%s.max_open_beads must be an integer from 1 to 20", prefix)
	}
	if raw.MergeMethod != "" && !slices.Contains([]string{"squash", "merge", "rebase"}, raw.MergeMethod) {
		return nil, fmt.Errorf(`%s.merge_method must be "squash", "merge" or "rebase"`, prefix)
	}
	if raw.AuditIntervalDays != nil && (*raw.AuditIntervalDays < 1 || *raw.AuditIntervalDays > 90) {
		return nil, fmt.Errorf("%s.audit_interval_days must be an integer from 1 to 90", prefix)
	}
	return &hubsupervisor.SecurityRepoOverride{
		Enabled:           raw.Enabled,
		PollGitHub:        raw.PollGitHub,
		MinSeverity:       raw.MinSeverity,
		MaxOpenBeads:      raw.MaxOpenBeads,
		MergeMethod:       raw.MergeMethod,
		AuditEnabled:      raw.AuditEnabled,
		AuditIntervalDays: raw.AuditIntervalDays,
		Guardrails:        guard,
	}, nil
}

func toPreflightVaultSpecs(raw []preflightVaultTable) []hubdeploy.VaultPreflightSpec {
	if len(raw) == 0 {
		return nil
	}
	out := make([]hubdeploy.VaultPreflightSpec, len(raw))
	for i, r := range raw {
		out[i] = hubdeploy.VaultPreflightSpec{
			SecretID:           r.SecretID,
			Mount:              r.Mount,
			Path:               r.Path,
			CheckKeys:          r.CheckKeys,
			RequiredKeys:       slices.Clone(r.RequiredKeys),
			ReaderPolicy:       r.ReaderPolicy,
			ReaderAuthRole:     r.ReaderAuthRole,
			ReaderAuthMount:    r.ReaderAuthMount,
			AutoSeedMechanical: r.AutoSeedMechanical,
			SeedMode:           r.SeedMode,
		}
	}
	return out
}

func parseRepoVault(prefix string, raw repoVaultTable, haveVault bool) (hubvault.RepoVaultPolicy, error) {
	if raw.DefaultMount != "" {
		if err := hubvault.ValidateVaultMount(raw.DefaultMount); err != nil {
			return hubvault.RepoVaultPolicy{}, fmt.Errorf("%s.default_mount: %w", prefix, err)
		}
	}
	if raw.DefaultAuthMount != "" {
		if err := hubvault.ValidateVaultMount(raw.DefaultAuthMount); err != nil {
			return hubvault.RepoVaultPolicy{}, fmt.Errorf("%s.default_auth_mount: %w", prefix, err)
		}
	}
	for _, p := range raw.ProbePrefixes {
		if err := hubvault.ValidateVaultPrefix(p); err != nil {
			return hubvault.RepoVaultPolicy{}, fmt.Errorf("%s.probe_prefixes: %w", prefix, err)
		}
	}
	for _, p := range raw.SeedPrefixes {
		if err := hubvault.ValidateVaultPrefix(p); err != nil {
			return hubvault.RepoVaultPolicy{}, fmt.Errorf("%s.seed_prefixes: %w", prefix, err)
		}
	}
	if !haveVault {
		return hubvault.RepoVaultPolicy{}, fmt.Errorf("%s: requires a [vault] table", prefix)
	}
	return hubvault.RepoVaultPolicy{
		DefaultMount:     raw.DefaultMount,
		DefaultAuthMount: raw.DefaultAuthMount,
		ProbePrefixes:    slices.Clone(raw.ProbePrefixes),
		SeedPrefixes:     slices.Clone(raw.SeedPrefixes),
	}, nil
}

func (c SupervisorConfig) validatePreflightVault() error {
	haveVault := c.Vault != nil && c.VaultPolicy != nil
	for _, name := range slices.Sorted(maps.Keys(c.Adapters)) {
		ac := c.Adapters[name]
		for i, spec := range ac.PreflightVault {
			key := fmt.Sprintf("deploy.adapters.%s.preflight_vault[%d]", name, i)
			if err := validatePreflightVaultSpec(key, spec, haveVault, c.VaultPolicy); err != nil {
				return err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		ov := c.Repos[name]
		for i, spec := range ov.Deploy.PreflightVault {
			key := fmt.Sprintf("repos.%s.deploy.preflight_vault[%d]", name, i)
			if err := validatePreflightVaultSpec(key, spec, haveVault, c.VaultPolicy); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePreflightVaultSpec(key string, spec hubdeploy.VaultPreflightSpec, haveVault bool, resolver *hubvault.PolicyResolver) error {
	if !haveVault {
		return fmt.Errorf("%s: preflight_vault requires a [vault] table", key)
	}
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if spec.SecretID != "" {
		reg, ok := resolver.LookupSecret(spec.SecretID)
		if !ok {
			return fmt.Errorf("%s: unknown secret_id %q (not declared in [vault.secrets])", key, spec.SecretID)
		}
		if spec.Mount != "" && spec.Mount != reg.Mount {
			return fmt.Errorf("%s: mount %q does not match [vault.secrets.%q] mount %q", key, spec.Mount, spec.SecretID, reg.Mount)
		}
		if spec.Path != "" && spec.Path != reg.Path {
			return fmt.Errorf("%s: path %q does not match [vault.secrets.%q] path %q", key, spec.Path, spec.SecretID, reg.Path)
		}
	} else if spec.AutoSeedMechanical && spec.SeedMode == hubvault.SeedModeAddMissingKeys {
		return fmt.Errorf("%s: auto_seed_mechanical with seed_mode=%q requires a registered secret_id", key, hubvault.SeedModeAddMissingKeys)
	}
	if spec.Mount != "" {
		if err := hubvault.ValidateVaultMount(spec.Mount); err != nil {
			return fmt.Errorf("%s.mount: %w", key, err)
		}
	}
	if spec.Path != "" {
		if err := hubvault.ValidateVaultPath(spec.Path); err != nil {
			return fmt.Errorf("%s.path: %w", key, err)
		}
	}
	for _, k := range spec.RequiredKeys {
		if err := hubvault.ValidateVaultKeyName(k); err != nil {
			return fmt.Errorf("%s.required_keys: %w", key, err)
		}
	}
	if spec.ReaderPolicy != "" {
		if err := checkPolicyName(key+".reader_policy", spec.ReaderPolicy); err != nil {
			return err
		}
	}
	if spec.ReaderAuthRole != "" {
		if strings.Contains(spec.ReaderAuthRole, "/") || strings.Contains(spec.ReaderAuthRole, "..") ||
			strings.ContainsFunc(spec.ReaderAuthRole, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return fmt.Errorf("%s.reader_auth_role: invalid auth role name", key)
		}
	}
	if spec.ReaderAuthMount != "" {
		if err := hubvault.ValidateVaultMount(spec.ReaderAuthMount); err != nil {
			return fmt.Errorf("%s.reader_auth_mount: %w", key, err)
		}
	}
	return nil
}
