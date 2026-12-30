// The [supervisor] table: the local-only supervisor-pane launch keys
// (command, cwd, multiplexer, session, pane_name, id), the managed
// [supervisor.runtime], [supervisor.unblock], [supervisor.devops] in
// supervisor_devops.go, [supervisor.security] in supervisor_security.go, the
// other built-in plugins in supervisor_plugins.go, and custom
// [supervisor.plugins.<name>] entries. All
// are LOCAL-ONLY (absent from committableKeys, so a committed layer is refused
// before decode): the launch command runs on the operator's machine, an alert
// source names an MCP server, command or endpoint there, and every other
// subsection is workstation policy that can act on the operator's behalf.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// Supervisor is the [supervisor] table (local-only).
type Supervisor struct {
	// Command is the argv `lotan supervisor start` launches in the pane; empty
	// (the default) makes start fail closed.
	Command StringList `toml:"command"`
	// Cwd is the pane's working directory; "" means the user's home at
	// launch. Only "~" and "~/..." are expanded.
	Cwd string `toml:"cwd"`
	// Multiplexer names the backend for the supervisor pane; "" inherits
	// [multiplexer] backend. "headless" is refused: the supervisor is
	// interactive.
	Multiplexer string `toml:"multiplexer"`
	// Session is the multiplexer session; "" inherits the environment.
	Session string `toml:"session"`
	// PaneName labels the pane (default "lotan-supervisor").
	PaneName string `toml:"pane_name"`
	// ID is the supervisor identity; "" defaults to the hostname at launch.
	ID string `toml:"id"`

	Alerts      SupervisorAlerts                  `toml:"alerts"`
	Renovate    SupervisorRenovate                `toml:"renovate"`
	Unblock     SupervisorUnblock                 `toml:"unblock"`
	Runtime     SupervisorRuntime                 `toml:"runtime"`
	Closeout    SupervisorCloseout                `toml:"closeout"`
	Deploy      SupervisorDeploy                  `toml:"deploy"`
	SelfRelease SupervisorSelfRelease             `toml:"self_release"`
	Vault       SupervisorVault                   `toml:"vault"`
	HostHygiene SupervisorHostHygiene             `toml:"host_hygiene"`
	DevOps      SupervisorDevOps                  `toml:"devops"`
	Defects     SupervisorDefects                 `toml:"defects"`
	Security    SupervisorSecurity                `toml:"security"`
	Plugins     map[string]SupervisorCustomPlugin `toml:"plugins"`
}

// SupervisorUnblock is the [supervisor.unblock] table: whether the supervisor
// mechanically unblocks runs (auto-clearing transient exhaustions, admitting
// eligible blockers, reaping stalled panes, capping branch resets) and its
// safety bounds.
type SupervisorUnblock struct {
	// Enabled turns the unblock flow on (default false).
	Enabled bool `toml:"enabled"`
	// PollIntervalSeconds is the flow cadence, 60..3600 (default 300).
	PollIntervalSeconds int `toml:"poll_interval_seconds"`
	// MaxAutoClearsPerRun bounds automatic clears of transient exhaustions
	// per run, 1..5 (default 2).
	MaxAutoClearsPerRun int `toml:"max_auto_clears_per_run"`
	// StallMinutes is how long a pane may stay unchanged before it is reaped,
	// 5..120 (default 15).
	StallMinutes int `toml:"stall_minutes"`
	// MaxBranchResets bounds clean branch resets before escalating, 0..3
	// (default 1).
	MaxBranchResets int `toml:"max_branch_resets"`
	// AutoAdmitBlockers lets eligible upstream blockers be admitted
	// automatically (default true). A blocker carrying a consent label
	// (no-auto), one whose labels are unknown, or one a person removed from
	// the drain is never admitted; the flow reports it instead.
	AutoAdmitBlockers bool `toml:"auto_admit_blockers"`
	// TransientPatterns are the case-insensitive substrings of exhaustion
	// reasons eligible for auto-clear.
	TransientPatterns StringList `toml:"transient_patterns"`
}

// SupervisorRuntime is the [supervisor.runtime] table: how the managed
// supervisor runtime drives its harness, when it trims and recycles context,
// and its housekeeping switches. It is local-only and holds no secret;
// VaultAddress is an address, never a token.
type SupervisorRuntime struct {
	// Harness names the harness driver: "agy" (the default) or "pi" (opt-in).
	Harness string `toml:"harness"`
	// Command is the harness argv (default derived from Harness, see
	// DefaultSupervisorCommandFor).
	Command StringList `toml:"command"`
	// Model is the model override passed to the harness (default derived from
	// Harness, see DefaultSupervisorModelFor). A local model = "" passes no
	// --model.
	Model string `toml:"model"`
	// InteractivePromptModel overrides the model passed to interactive prompt
	// panes without rewriting InteractivePromptCommand. Under harness "agy" it
	// defaults to DefaultSupervisorAgyPromptModel; setting it to "" passes no
	// --model. Under harness "pi" an unset or empty value falls back to Model,
	// then DefaultSupervisorPiModel.
	InteractivePromptModel string `toml:"interactive_prompt_model"`
	// InteractivePromptEnabled runs interactive prompt panes for supervisor
	// questions when a multiplexer is present (default true).
	InteractivePromptEnabled bool `toml:"interactive_prompt_enabled"`
	// InteractivePromptCommand is the argv of the interactive prompt agent
	// (default empty: derived from Model, see PromptCommand).
	InteractivePromptCommand StringList `toml:"interactive_prompt_command"`
	// TrimHighTokens is the context size that triggers trimming, 20000..400000
	// (default 200000).
	TrimHighTokens int `toml:"trim_high_tokens"`
	// TrimTargetTokens is the size trimming reduces to; it must be below
	// TrimHighTokens (default 140000).
	TrimTargetTokens int `toml:"trim_target_tokens"`
	// IdleRecycleMinutes recycles an idle harness after this many minutes;
	// 0 disables it, otherwise non-negative (default 45).
	IdleRecycleMinutes int `toml:"idle_recycle_minutes"`
	// StatusIntervalSec is the status snapshot cadence, 60..86400 (default 600).
	StatusIntervalSec int `toml:"status_interval_sec"`
	// TmpCleanupEnabled is DEPRECATED: use [supervisor.host_hygiene] enabled.
	// It still applies when that key is unset (default false).
	TmpCleanupEnabled bool `toml:"tmp_cleanup_enabled"`
	// VaultRenewEnabled is DEPRECATED: use [supervisor.vault] enabled. It
	// still applies when that key is unset (default false).
	VaultRenewEnabled bool `toml:"vault_renew_enabled"`
	// VaultAddress is DEPRECATED: use [supervisor.vault] address. It still
	// applies when that key is unset; it never holds a token.
	VaultAddress string `toml:"vault_address"`
	// TriageTimeoutSeconds is the delivery-anchored SLA the LLM judge has to
	// triage a judgeable server wake before it fails open to a needs_decision
	// escalation; 0 disables triage, so a wake pages at once, otherwise
	// 1..3600 (default 240).
	TriageTimeoutSeconds int `toml:"triage_timeout_seconds"`
	// QuestionTriageTimeoutSeconds is the same SLA for a worker `lotan ask`
	// question; -1 disables question triage, 0 and 1..3600 are accepted
	// (default 240).
	QuestionTriageTimeoutSeconds int `toml:"question_triage_timeout_seconds"`
	// TriageMaxQueueWaitSeconds is the queue-starvation backstop for a triage
	// wake that was never delivered, 60..3600 (default 600).
	TriageMaxQueueWaitSeconds int `toml:"triage_max_queue_wait_seconds"`
	// TriageExtendSeconds is how far one `lotan supervisor triage extend`
	// moves a triage deadline, 30..1800 (default 180).
	TriageExtendSeconds int `toml:"triage_extend_seconds"`
	// MCPServers are the read-only MCP servers handed to the ACP session
	// ([[supervisor.runtime.mcp_servers]]). A layer that sets any replaces the
	// whole list of earlier layers.
	MCPServers []SupervisorMCPServer `toml:"mcp_servers"`
	// Digest configures [supervisor.runtime.digest]: batching non-urgent
	// sev2/sev3 maintenance alerts into a single daily ops digest summary.
	Digest SupervisorDigest `toml:"digest"`
}

// SupervisorDigest is the [supervisor.runtime.digest] table: policy for
// routing non-urgent sev2/sev3 maintenance alerts (e.g. HostRebootRequired,
// non-destructive terraform_drift, renovate holds, low-priority DevOps
// regressions) into a single daily ops digest summary instead of individual
// needs_decision interruptions. Sev1 escalations, active worker questions
// (question flow), and destructive or production approvals always remain
// immediate escalations.
type SupervisorDigest struct {
	// Enabled turns daily digest batching on (default true).
	Enabled bool `toml:"enabled"`
	// IntervalMinutes is the cadence between digest flushes, 1..10080
	// (default 1440 = daily).
	IntervalMinutes int `toml:"interval_minutes"`
	// Flows lists flow names whose non-urgent sev2/sev3 wakes are eligible
	// for digest batching (default ["renovate", "devops"]).
	Flows StringList `toml:"flows"`
	// Kinds lists wake kinds eligible for digest batching (exact match or
	// trailing "*" prefix wildcard, e.g. "renovate-*").
	Kinds StringList `toml:"kinds"`
	// AlertPatterns lists case-insensitive substrings matched against alert
	// target, alert key/name, title or summary for non-urgent maintenance
	// alerts.
	AlertPatterns StringList `toml:"alert_patterns"`
}

// DefaultDigestIntervalMinutes is the default [supervisor.runtime.digest]
// interval_minutes (24 hours = daily).
const DefaultDigestIntervalMinutes = 1440

// DefaultSupervisorDigest returns the built-in [supervisor.runtime.digest]
// defaults: enabled, daily (1440m) cadence, and non-urgent maintenance flows,
// kinds and alert patterns.
func DefaultSupervisorDigest() SupervisorDigest {
	return SupervisorDigest{
		Enabled:         true,
		IntervalMinutes: DefaultDigestIntervalMinutes,
		Flows:           StringList{"renovate", "devops"},
		Kinds: StringList{
			"renovate-*",
			"alert-recurring-noise",
			"terraform_drift",
			"terraform-drift",
			"ci-latency-regression",
			"test-latency-regression",
			"flaky-test-waste",
			"cache-hit-collapse",
			"factory-velocity-regression",
			"slo-budget-breach",
		},
		AlertPatterns: StringList{
			"HostRebootRequired",
			"terraform_drift",
			"terraform-drift",
			"renovate hold",
		},
	}
}

// Transports of a [[supervisor.runtime.mcp_servers]] entry.
const (
	SupervisorMCPTypeStdio = "stdio"
	SupervisorMCPTypeHTTP  = "http"
	SupervisorMCPTypeSSE   = "sse"
)

// SupervisorMCPServer is one [[supervisor.runtime.mcp_servers]] entry. A
// "stdio" server names Command, Args, Env and EnvFrom; an "http" or "sse"
// server names URL (no user info) and HeadersFrom. EnvFrom maps a child
// environment variable to the host variable whose value it takes, and
// HeadersFrom maps a request header to the host variable holding its value;
// the config holds only those names, never a secret value, so literal Env
// values are for non-secret settings.
type SupervisorMCPServer struct {
	Name        string            `toml:"name"`
	Type        string            `toml:"type"`
	Command     string            `toml:"command"`
	Args        StringList        `toml:"args"`
	URL         string            `toml:"url"`
	Env         map[string]string `toml:"env"`
	EnvFrom     map[string]string `toml:"env_from"`
	HeadersFrom map[string]string `toml:"headers_from"`
}

// SupervisorRenovate is the [supervisor.renovate] table: whether the
// supervisor watches Renovate PRs, how often, and what it may merge.
type SupervisorRenovate struct {
	// Enabled turns the watch on (default false).
	Enabled bool `toml:"enabled"`
	// PollIntervalMinutes is the watch cadence, 1..1440 (default 15).
	PollIntervalMinutes int `toml:"poll_interval_minutes"`
	// AutoMergeMajors lets a major-version update merge without a human
	// (default false).
	AutoMergeMajors bool `toml:"auto_merge_majors"`
	// MergeMethod is squash, merge or rebase (default squash).
	MergeMethod string `toml:"merge_method"`
	// MaxFixAttempts bounds fix beads filed per failing PR, 0..10; 0 escalates
	// at once (default 2).
	MaxFixAttempts int `toml:"max_fix_attempts"`
	// Authors are the PR author logins treated as Renovate (default
	// ["renovate[bot]"]).
	Authors StringList `toml:"authors"`
	// Labels, when non-empty, further require one matching PR label; empty
	// matches any PR by Authors (default []).
	Labels StringList `toml:"labels"`
}

// SupervisorAlerts is [supervisor.alerts]: the alert-watch switch, its
// cadence and the drain policy sources inherit.
type SupervisorAlerts struct {
	Enabled             bool   `toml:"enabled"`
	PollIntervalSeconds int    `toml:"poll_interval_seconds"`
	LookbackHours       int    `toml:"lookback_hours"`
	DrainMode           string `toml:"drain_mode"`
	MaxDrainPriority    *int   `toml:"max_drain_priority"`
	// NoiseRewakeOccurrences is how many firings of an alert with an open bead
	// trigger an alert-recurring-noise wake: 0 disables, else 1..1000
	// (default 5). NoiseRewakeCooldownMinutes is the minimum whole minutes
	// since the last wake before another, 1..10080 (default 360).
	NoiseRewakeOccurrences     int `toml:"noise_rewake_occurrences"`
	NoiseRewakeCooldownMinutes int `toml:"noise_rewake_cooldown_minutes"`
	// QuietClearMinutes is how many whole minutes a non-critical alert must
	// stay quiet (no new firing message) before the flow reports its cause
	// gone and its escalation closes by itself, 1..10080 (default 360). A
	// critical alert never clears this way: it closes only on an explicit
	// resolve or when its bead closes.
	QuietClearMinutes int                    `toml:"quiet_clear_minutes"`
	Sources           map[string]AlertSource `toml:"sources"`
}

// AlertSource is [supervisor.alerts.sources.<name>]. DrainMode and
// MaxDrainPriority override the top-level values only when set; TargetRepo
// "" inherits the repository the supervisor is run for. The schema holds no
// secret: CredentialEnv names an environment variable, CredentialFile a file
// (read through symlinks on every use, so a mounted rotation applies live) and
// Endpoint forbids user info. CredentialEnv, CredentialFile and OIDC are
// mutually exclusive.
type AlertSource struct {
	Enabled          bool              `toml:"enabled"`
	Provider         string            `toml:"provider"`
	Transport        string            `toml:"transport"`
	Server           string            `toml:"server"`
	Command          StringList        `toml:"command"`
	Endpoint         string            `toml:"endpoint"`
	CredentialEnv    string            `toml:"credential_env"`
	CredentialFile   string            `toml:"credential_file"`
	ChannelPatterns  StringList        `toml:"channel_patterns"`
	ExcludeChannels  StringList        `toml:"exclude_channels"`
	TargetRepo       string            `toml:"target_repo"`
	ChannelRepos     map[string]string `toml:"channel_repos"`
	DrainMode        string            `toml:"drain_mode"`
	MaxDrainPriority *int              `toml:"max_drain_priority"`
	ParentEpic       string            `toml:"parent_epic"`
	// OIDC is [supervisor.alerts.sources.<name>.oidc] (local-only): OIDC
	// client-credentials configuration for transport "http". It holds no
	// secret: each client credential names an environment variable or a file.
	OIDC *AlertSourceOIDC `toml:"oidc"`
}

// AlertSourceOIDC is [supervisor.alerts.sources.<name>.oidc] (local-only): the
// OIDC client-credentials configuration of a transport "http" source. Exactly
// one of Issuer (discovered via RFC 8414) or TokenURL is set; exactly one of
// ClientIDEnv and ClientIDFile, and of ClientSecretEnv and ClientSecretFile.
type AlertSourceOIDC struct {
	Issuer           string     `toml:"issuer"`
	TokenURL         string     `toml:"token_url"`
	ClientIDEnv      string     `toml:"client_id_env"`
	ClientIDFile     string     `toml:"client_id_file"`
	ClientSecretEnv  string     `toml:"client_secret_env"`
	ClientSecretFile string     `toml:"client_secret_file"`
	TokenAuthMethod  string     `toml:"token_auth_method"`
	Scopes           StringList `toml:"scopes"`
	Audience         string     `toml:"audience"`
}

// OIDC token_auth_method values.
const (
	OIDCAuthClientSecretBasic = "client_secret_basic"
	OIDCAuthClientSecretPost  = "client_secret_post"
)

// DefaultAlertSourceOIDC returns the defaults applied when a layer first
// declares [supervisor.alerts.sources.<name>.oidc].
func DefaultAlertSourceOIDC() AlertSourceOIDC {
	return AlertSourceOIDC{
		TokenAuthMethod: OIDCAuthClientSecretBasic,
		Scopes:          StringList{},
	}
}

// Alert drain modes.
const (
	AlertDrainAuto     = "auto"
	AlertDrainAsk      = "ask"
	AlertDrainBeadOnly = "bead-only"
)

// DefaultSupervisorPaneName is the built-in [supervisor] pane_name.
const DefaultSupervisorPaneName = "lotan-supervisor"

// DefaultSupervisor returns the built-in [supervisor] defaults.
func DefaultSupervisor() Supervisor {
	return Supervisor{
		Command:     StringList{},
		PaneName:    DefaultSupervisorPaneName,
		Alerts:      DefaultSupervisorAlerts(),
		Renovate:    DefaultSupervisorRenovate(),
		Unblock:     DefaultSupervisorUnblock(),
		Runtime:     DefaultSupervisorRuntime(),
		Closeout:    DefaultSupervisorCloseout(),
		Deploy:      DefaultSupervisorDeploy(),
		SelfRelease: DefaultSupervisorSelfRelease(),
		Vault:       DefaultSupervisorVault(),
		HostHygiene: DefaultSupervisorHostHygiene(),
		DevOps:      DefaultSupervisorDevOps(),
		Defects:     DefaultSupervisorDefects(),
		Security:    DefaultSupervisorSecurity(),
		Plugins:     map[string]SupervisorCustomPlugin{},
	}
}

// DefaultSupervisorUnblock returns the built-in [supervisor.unblock] defaults:
// off, polling every 5 minutes, the standard transient exhaustion allowlist.
func DefaultSupervisorUnblock() SupervisorUnblock {
	return SupervisorUnblock{
		PollIntervalSeconds: 300,
		MaxAutoClearsPerRun: 2,
		StallMinutes:        15,
		MaxBranchResets:     1,
		AutoAdmitBlockers:   true,
		TransientPatterns: StringList{
			"429", "rate limit", "rate-limit", "timeout",
			"temporary failure in name resolution", "no such host",
			"502", "503", "504", "already merged",
		},
	}
}

// The [supervisor.runtime] harness names and their built-in models.
const (
	SupervisorHarnessAgy            = "agy"
	SupervisorHarnessPi             = "pi"
	DefaultSupervisorAgyModel       = "gemini-4-neon-high"
	DefaultSupervisorAgyPromptModel = "gemini-4-hydrogen-low"
	DefaultSupervisorPiModel        = "anthropic/claude-opus-5-5"
	// DefaultSupervisorModel is the built-in [supervisor.runtime] model of the
	// built-in harness, which is agy.
	DefaultSupervisorModel = DefaultSupervisorAgyModel
)

// DefaultSupervisorCommandFor returns the built-in harness argv for harness:
// agy ACP for "agy", pi RPC otherwise (pi is the opt-in alternative).
func DefaultSupervisorCommandFor(harness string) StringList {
	if harness == SupervisorHarnessAgy {
		return StringList{"agy", "acp", "--dangerously-skip-permissions"}
	}
	return StringList{"pi", "--mode", "rpc"}
}

// DefaultSupervisorModelFor returns the built-in model for harness.
func DefaultSupervisorModelFor(harness string) string {
	if harness == SupervisorHarnessAgy {
		return DefaultSupervisorAgyModel
	}
	return DefaultSupervisorPiModel
}

// PromptCommand returns the argv of the interactive prompt agent: a clone of
// InteractivePromptCommand when set. Under harness "pi" it is pi with --model
// set to InteractivePromptModel, else Model, else DefaultSupervisorPiModel.
// Otherwise it is agy in auto mode with a trailing -i (the instruction is
// appended as its argument), carrying --model InteractivePromptModel unless
// that is "".
func (r SupervisorRuntime) PromptCommand() []string {
	if len(r.InteractivePromptCommand) > 0 {
		return slices.Clone([]string(r.InteractivePromptCommand))
	}
	if r.Harness == SupervisorHarnessPi {
		m := cmp.Or(r.InteractivePromptModel, r.Model, DefaultSupervisorPiModel)
		return []string{"pi", "--model", m}
	}
	if r.InteractivePromptModel != "" {
		return []string{"agy", "--model", r.InteractivePromptModel, "--mode", "auto", "-i"}
	}
	return []string{"agy", "--mode", "auto", "-i"}
}

// DefaultSupervisorRuntime returns the built-in [supervisor.runtime] defaults:
// the agy ACP harness with its built-in model and interactive-prompt model,
// interactive prompt panes on, trimming between 140000 and 200000 tokens, idle
// recycle after 45 minutes, a 10-minute status cadence, and the deprecated duplicate
// switches off (the authoritative ones are [supervisor.vault] and
// [supervisor.host_hygiene]).
func DefaultSupervisorRuntime() SupervisorRuntime {
	return SupervisorRuntime{
		Harness: SupervisorHarnessAgy,
		Command: DefaultSupervisorCommandFor(SupervisorHarnessAgy),
		Model:   DefaultSupervisorModel,
		// InteractivePromptModel is the agy prompt-pane model.
		InteractivePromptModel: DefaultSupervisorAgyPromptModel,
		// InteractivePromptEnabled defaults on (the field comment says so).
		InteractivePromptEnabled: true,
		TrimHighTokens:           200000,
		TrimTargetTokens:         140000,
		IdleRecycleMinutes:       45,
		StatusIntervalSec:        600,

		TriageTimeoutSeconds:         240,
		QuestionTriageTimeoutSeconds: 240,
		TriageMaxQueueWaitSeconds:    600,
		TriageExtendSeconds:          180,
		Digest:                       DefaultSupervisorDigest(),
	}
}

// DefaultSupervisorRenovate returns the built-in [supervisor.renovate]
// defaults: off, polling every 15 minutes, squash merges, no major auto-merge.
func DefaultSupervisorRenovate() SupervisorRenovate {
	return SupervisorRenovate{
		PollIntervalMinutes: 15,
		MergeMethod:         "squash",
		MaxFixAttempts:      2,
		Authors:             StringList{"renovate[bot]"},
		Labels:              StringList{},
	}
}

// Defaults of [supervisor.alerts] noise_rewake_occurrences,
// noise_rewake_cooldown_minutes and quiet_clear_minutes.
const (
	DefaultNoiseRewakeOccurrences     = 5
	DefaultNoiseRewakeCooldownMinutes = 360
	DefaultQuietClearMinutes          = 360
)

// DefaultSupervisorAlerts returns the built-in [supervisor.alerts] defaults:
// off, no sources.
func DefaultSupervisorAlerts() SupervisorAlerts {
	return SupervisorAlerts{
		PollIntervalSeconds: 600,
		LookbackHours:       24,
		DrainMode:           AlertDrainAuto,

		NoiseRewakeOccurrences:     DefaultNoiseRewakeOccurrences,
		NoiseRewakeCooldownMinutes: DefaultNoiseRewakeCooldownMinutes,
		QuietClearMinutes:          DefaultQuietClearMinutes,
		Sources:                    map[string]AlertSource{},
	}
}

// DefaultAlertSource is what a source starts from the first time a layer
// names it: enabled, with every other field unset so it inherits.
func DefaultAlertSource() AlertSource {
	return AlertSource{
		Enabled:         true,
		Command:         []string{},
		ChannelPatterns: []string{},
		ExcludeChannels: []string{},
		ChannelRepos:    map[string]string{},
	}
}

// SupervisorDir is the supervisor's private state directory under home.
func SupervisorDir(home string) string {
	return filepath.Join(fspath.PrivateRootUnder(home), "supervisor")
}

// SupervisorAlertsStatePath is the alert-watch watermark file under home.
func SupervisorAlertsStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "alerts-state.json")
}

// SupervisorOIDCTokensPath is the OIDC access-token cache under home:
// <home>/.lotan/supervisor/oidc-tokens.json. It is a pure path computation.
func SupervisorOIDCTokensPath(home string) string {
	return filepath.Join(SupervisorDir(home), "oidc-tokens.json")
}

// SupervisorRuntimeStatePath is the managed runtime's operational state file
// under home: <home>/.lotan/supervisor/runtime-state.json.
func SupervisorRuntimeStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "runtime-state.json")
}

// SupervisorAttachSocketPath is the local attach socket for supervisor id under
// home. An empty id or "default" names attach.sock; any other id is reduced to
// letters, digits, '.', '_' and '-' so it cannot leave the directory.
func SupervisorAttachSocketPath(home, id string) string {
	name := "attach.sock"
	if id != "" && id != "default" {
		name = "attach-" + sanitizeSupervisorID(id) + ".sock"
	}
	return filepath.Join(SupervisorDir(home), name)
}

// sanitizeSupervisorID maps each byte outside [A-Za-z0-9._-] to '_'. A leading
// dot is also replaced so the name is never hidden or a relative reference.
func sanitizeSupervisorID(id string) string {
	b := []byte(id)
	for i, c := range b {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok || (i == 0 && c == '.') {
			b[i] = '_'
		}
	}
	return string(b)
}

// SupervisorRegistryPath is the same-host live-supervisor registry under home.
func SupervisorRegistryPath(home string) string {
	return filepath.Join(SupervisorDir(home), "registry.json")
}

// SupervisorBriefStatePath is the skill-brief dedup file under home.
func SupervisorBriefStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "skill-briefs.json")
}

// SupervisorRenovateStatePath is the Renovate watch's state file under home:
// <home>/.lotan/supervisor/renovate-state.json. It is a pure path computation.
func SupervisorRenovateStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "renovate-state.json")
}

// LoadSupervisor resolves the whole [supervisor] table (launch keys,
// [supervisor.runtime], every built-in plugin and [supervisor.plugins.<name>])
// from the machine-local user-global config file under home (~/.lotan/config.toml,
// never the shareable ~/.lotan/overlay/config.toml: out-of-repository supervisor
// configuration is machine-local), for callers without a repository root
// (`lotan supervisor start`, `lotan up --all`). The file is
// opened through the private-file rule Load applies to the user-global layer
// (owner-owned, 0600, regular, single-link, no symlink) before any byte is
// decoded. A missing file, or one without [supervisor], yields
// DefaultSupervisor. An unknown key under supervisor.* or an invalid value is
// an error naming the key and the file but never echoing the value.
func LoadSupervisor(home string) (Supervisor, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultSupervisor(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultSupervisor(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	sup := DefaultSupervisor()
	var seen supervisorDefinedKeys
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&sup, md, p); err != nil {
			return DefaultSupervisor(), decodeFailure(path, err)
		}
		seen.observe(md, path)
	}
	for _, u := range unknownKeys(md, path, nil) {
		if u.section == "supervisor" {
			return DefaultSupervisor(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	reconcileSupervisorPlugins(&sup, seen)
	reconcileSupervisorRuntime(&sup.Runtime, seen)
	if err := validateSupervisor(sup); err != nil {
		return DefaultSupervisor(), errs.Configf("%s: %v", path, err)
	}
	return sup, nil
}

// LoadSupervisorAlerts resolves [supervisor.alerts] from the user-global
// config file under home, for callers without a repository root. Like
// LoadServer it opens the file through the private-file rule; a missing file
// or one without [supervisor] yields DefaultSupervisorAlerts. An unknown key
// under [supervisor.alerts] or an invalid value is an error naming the key
// and file; sibling tables under [supervisor] are not this loader's concern.
func LoadSupervisorAlerts(home string) (SupervisorAlerts, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultSupervisorAlerts(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultSupervisorAlerts(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	sup := DefaultSupervisor()
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&sup, md, p); err != nil {
			return DefaultSupervisorAlerts(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if strings.HasPrefix(u.key, "supervisor.alerts.") {
			return DefaultSupervisorAlerts(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	if err := validateSupervisorAlerts(sup.Alerts); err != nil {
		return DefaultSupervisorAlerts(), errs.Configf("%s: %v", path, err)
	}
	return sup.Alerts, nil
}

// LoadSupervisorRenovate resolves [supervisor.renovate] from the user-global
// config file under home, for callers without a repository root. The file is
// opened through the private-file rule Load applies to the user-global layer
// (owner-owned, 0600, regular, single-link, no symlink). A missing file, or
// one without [supervisor.renovate], yields DefaultSupervisorRenovate. An
// unknown key inside [supervisor.renovate] or an invalid value is an error
// naming the key and the file but never echoing the value; sibling tables
// under [supervisor] are not this loader's concern.
func LoadSupervisorRenovate(home string) (SupervisorRenovate, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultSupervisorRenovate(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultSupervisorRenovate(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	section := DefaultSupervisor()
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&section, md, p); err != nil {
			return DefaultSupervisorRenovate(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if strings.HasPrefix(u.key, "supervisor.renovate.") {
			return DefaultSupervisorRenovate(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	if err := validateSupervisorRenovate(section.Renovate); err != nil {
		return DefaultSupervisorRenovate(), errs.Configf("%s: %v", path, err)
	}
	return section.Renovate, nil
}

// LoadSupervisorRuntime resolves [supervisor.runtime] from the user-global
// config file under home, for callers without a repository root. A missing
// file, or one without [supervisor.runtime], yields DefaultSupervisorRuntime.
// An unknown key or an out-of-bounds value is an error naming the key and the
// file; sibling tables under [supervisor] are not this loader's concern.
func LoadSupervisorRuntime(home string) (SupervisorRuntime, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultSupervisorRuntime(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultSupervisorRuntime(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	section := DefaultSupervisor()
	var seen supervisorDefinedKeys
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&section, md, p); err != nil {
			return DefaultSupervisorRuntime(), decodeFailure(path, err)
		}
		seen.observe(md, path)
	}
	for _, u := range unknownKeys(md, path, nil) {
		if strings.HasPrefix(u.key, "supervisor.runtime.") {
			return DefaultSupervisorRuntime(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	reconcileSupervisorRuntime(&section.Runtime, seen)
	if err := validateSupervisorRuntime(section.Runtime); err != nil {
		return DefaultSupervisorRuntime(), errs.Configf("%s: %v", path, err)
	}
	return section.Runtime, nil
}

// resetRuntimeLists clears the runtime lists a layer sets, so the layer
// replaces the earlier list as a whole. The decoder would otherwise reuse the
// earlier slice and decode into its existing entries, leaking an earlier
// server's env, env_from, url, headers_from or args into a later layer's
// entry at the same index.
func resetRuntimeLists(md toml.MetaData, tp toml.Primitive, rt *SupervisorRuntime) error {
	var tbl map[string]toml.Primitive
	if err := md.PrimitiveDecode(tp, &tbl); err != nil {
		return err
	}
	if _, ok := tbl["mcp_servers"]; ok {
		rt.MCPServers = nil
	}
	return nil
}

// decodeSupervisor decodes one layer's [supervisor] table into dst, merging
// rather than replacing: scalar keys the layer omits keep their earlier value,
// sources merge by name, a named source merges field by field, and
// channel_repos merges key by key. Custom plugins merge by name and their
// freeform config key by key. (The struct decoder would replace a whole map
// entry with a zeroed struct, dropping a lower layer's fields.)
func decodeSupervisor(dst *Supervisor, md toml.MetaData, p toml.Primitive) error {
	var top map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &top); err != nil {
		return err
	}
	ap, hasAlerts := top["alerts"]
	delete(top, "alerts")
	for _, t := range []struct {
		key string
		dst any
	}{
		{"renovate", &dst.Renovate},
		{"closeout", &dst.Closeout},
		{"deploy", &dst.Deploy},
		{"self_release", &dst.SelfRelease},
		{"unblock", &dst.Unblock},
		{"vault", &dst.Vault},
		{"host_hygiene", &dst.HostHygiene},
		{"defects", &dst.Defects},
		{"security", &dst.Security},
		{"runtime", &dst.Runtime},
		{"devops", &dst.DevOps},
	} {
		if tp, ok := top[t.key]; ok {
			if t.key == "runtime" {
				if err := resetRuntimeLists(md, tp, &dst.Runtime); err != nil {
					return err
				}
			}
			if err := md.PrimitiveDecode(tp, t.dst); err != nil {
				return err
			}
			delete(top, t.key)
		}
	}
	if pp, ok := top["plugins"]; ok {
		if err := decodeCustomPlugins(dst, md, pp); err != nil {
			return err
		}
		delete(top, "plugins")
	}
	// What is left are the scalar launch keys; decodeFields leaves any
	// unrecognised one to the unknown-key refusal.
	if err := decodeFields(md, top, reflect.ValueOf(dst).Elem()); err != nil {
		return err
	}
	if !hasAlerts {
		return nil
	}
	var alerts map[string]toml.Primitive
	if err := md.PrimitiveDecode(ap, &alerts); err != nil {
		return err
	}
	var sources map[string]toml.Primitive
	if sp, ok := alerts["sources"]; ok {
		if err := md.PrimitiveDecode(sp, &sources); err != nil {
			return err
		}
		delete(alerts, "sources")
	}
	if err := decodeFields(md, alerts, reflect.ValueOf(&dst.Alerts).Elem()); err != nil {
		return err
	}
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)
	if dst.Alerts.Sources == nil {
		dst.Alerts.Sources = map[string]AlertSource{}
	}
	for _, name := range names {
		src, ok := dst.Alerts.Sources[name]
		if ok {
			src.ChannelRepos = cloneStringMap(src.ChannelRepos)
		} else {
			src = DefaultAlertSource()
		}
		var fields map[string]toml.Primitive
		if err := md.PrimitiveDecode(sources[name], &fields); err != nil {
			return err
		}
		var oidcFields map[string]toml.Primitive
		if op, ok := fields["oidc"]; ok {
			if err := md.PrimitiveDecode(op, &oidcFields); err != nil {
				return err
			}
			delete(fields, "oidc")
		}
		if err := decodeFields(md, fields, reflect.ValueOf(&src).Elem()); err != nil {
			return err
		}
		if oidcFields != nil {
			// Field by field: a key this layer omits keeps the earlier
			// layer's value (or the default when no layer set it).
			oidc := DefaultAlertSourceOIDC()
			if src.OIDC != nil {
				oidc = *src.OIDC
				oidc.Scopes = slices.Clone(src.OIDC.Scopes)
			}
			if err := decodeFields(md, oidcFields, reflect.ValueOf(&oidc).Elem()); err != nil {
				return err
			}
			src.OIDC = &oidc
		}
		dst.Alerts.Sources[name] = src
	}
	return nil
}

// decodeCustomPlugins merges one layer's [supervisor.plugins] into dst by
// plugin name: a plugin an earlier layer defined keeps its omitted scalars and
// its config keys the layer does not set; a new plugin starts from the
// disabled defaults.
func decodeCustomPlugins(dst *Supervisor, md toml.MetaData, p toml.Primitive) error {
	var plugins map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &plugins); err != nil {
		return err
	}
	names := make([]string, 0, len(plugins))
	for name := range plugins {
		names = append(names, name)
	}
	slices.Sort(names)
	if dst.Plugins == nil {
		dst.Plugins = map[string]SupervisorCustomPlugin{}
	}
	for _, name := range names {
		plugin, ok := dst.Plugins[name]
		if ok {
			plugin.Config = maps.Clone(plugin.Config)
		}
		if plugin.Config == nil {
			plugin.Config = map[string]any{}
		}
		var fields map[string]toml.Primitive
		if err := md.PrimitiveDecode(plugins[name], &fields); err != nil {
			return err
		}
		var config map[string]any
		if cp, ok := fields["config"]; ok {
			if err := md.PrimitiveDecode(cp, &config); err != nil {
				return err
			}
			delete(fields, "config")
		}
		if err := decodeFields(md, fields, reflect.ValueOf(&plugin).Elem()); err != nil {
			return err
		}
		maps.Copy(plugin.Config, config)
		dst.Plugins[name] = plugin
	}
	return nil
}

// decodeFields decodes each key of fields into the struct field of dst whose
// toml tag it matches (as the struct decoder does, ignoring case); a key
// matching none is left to the unknown-key refusal.
func decodeFields(md toml.MetaData, fields map[string]toml.Primitive, dst reflect.Value) error {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, key := range keys {
		for i := range dst.NumField() {
			if !strings.EqualFold(dst.Type().Field(i).Tag.Get("toml"), key) {
				continue
			}
			if err := md.PrimitiveDecode(fields[key], dst.Field(i).Addr().Interface()); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

var (
	alertSourceNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	alertParentEpicPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
)

// validateSupervisor refuses what the decoder's types cannot. Every refusal
// names the dotted key; none echoes an endpoint, path or pattern.
func validateSupervisor(section Supervisor) error {
	if err := validateSupervisorLaunch(section); err != nil {
		return err
	}
	if err := validateSupervisorAlerts(section.Alerts); err != nil {
		return err
	}
	if err := validateSupervisorRenovate(section.Renovate); err != nil {
		return errs.Configf("%v", err)
	}
	if err := validateSupervisorUnblock(section.Unblock); err != nil {
		return err
	}
	if err := validateSupervisorRuntime(section.Runtime); err != nil {
		return errs.Configf("%v", err)
	}
	if err := validateSupervisorCloseout(section.Closeout); err != nil {
		return err
	}
	if err := validateSupervisorDeploy(section.Deploy); err != nil {
		return err
	}
	if err := validateSupervisorSelfRelease(section.SelfRelease); err != nil {
		return err
	}
	if err := validateSupervisorVault(section.Vault); err != nil {
		return err
	}
	if err := validateSupervisorHostHygiene(section.HostHygiene); err != nil {
		return err
	}
	if err := validateSupervisorDevOps(section.DevOps); err != nil {
		return err
	}
	if err := validateSupervisorDefects(section.Defects); err != nil {
		return err
	}
	if err := validateSupervisorSecurity(section.Security); err != nil {
		return err
	}
	return validateSupervisorPlugins(section.Plugins)
}

// validateSupervisorUnblock refuses an out-of-range or malformed
// [supervisor.unblock] value, naming the dotted key and never the value.
func validateSupervisorUnblock(u SupervisorUnblock) error {
	if u.PollIntervalSeconds < 60 || u.PollIntervalSeconds > 3600 {
		return errs.Configf("supervisor.unblock.poll_interval_seconds must be an integer from 60 to 3600")
	}
	if u.MaxAutoClearsPerRun < 1 || u.MaxAutoClearsPerRun > 5 {
		return errs.Configf("supervisor.unblock.max_auto_clears_per_run must be an integer from 1 to 5")
	}
	if u.StallMinutes < 5 || u.StallMinutes > 120 {
		return errs.Configf("supervisor.unblock.stall_minutes must be an integer from 5 to 120")
	}
	if u.MaxBranchResets < 0 || u.MaxBranchResets > 3 {
		return errs.Configf("supervisor.unblock.max_branch_resets must be an integer from 0 to 3")
	}
	for _, p := range u.TransientPatterns {
		if strings.TrimSpace(p) == "" || strings.ContainsFunc(p, unicode.IsControl) {
			return errs.Configf("supervisor.unblock.transient_patterns entries must be non-empty without control characters")
		}
	}
	return nil
}

// validateSupervisorRuntime refuses an out-of-bounds [supervisor.runtime]
// value, naming the dotted key and never the value.
func validateSupervisorRuntime(r SupervisorRuntime) error {
	if r.Harness != SupervisorHarnessAgy && r.Harness != SupervisorHarnessPi {
		return fmt.Errorf("supervisor.runtime.harness must be %q or %q", SupervisorHarnessAgy, SupervisorHarnessPi)
	}
	if len(r.Command) == 0 {
		return errors.New("supervisor.runtime.command must name the harness program")
	}
	for _, w := range r.Command {
		if w == "" || hasControl(w) {
			return errors.New("supervisor.runtime.command entries must be non-empty without control characters")
		}
	}
	if hasControl(r.Model) || hasControl(r.InteractivePromptModel) || hasControl(r.VaultAddress) {
		return errors.New("supervisor.runtime.model, supervisor.runtime.interactive_prompt_model and supervisor.runtime.vault_address must not contain control characters")
	}
	if r.Harness == SupervisorHarnessAgy {
		for _, m := range []struct{ key, value string }{
			{"supervisor.runtime.model", r.Model},
			{"supervisor.runtime.interactive_prompt_model", r.InteractivePromptModel},
		} {
			if strings.Contains(m.value, "/") {
				return fmt.Errorf("%s uses Pi-style provider/model syntax, which is invalid for harness %q; run 'agy models' for valid IDs or set harness = %q", m.key, SupervisorHarnessAgy, SupervisorHarnessPi)
			}
		}
	}
	for _, w := range r.InteractivePromptCommand {
		if w == "" || hasControl(w) {
			return errors.New("supervisor.runtime.interactive_prompt_command entries must be non-empty without control characters")
		}
	}
	if r.TrimHighTokens < 20000 || r.TrimHighTokens > 400000 {
		return errors.New("supervisor.runtime.trim_high_tokens must be an integer from 20000 to 400000")
	}
	if r.TrimTargetTokens < 1 || r.TrimTargetTokens >= r.TrimHighTokens {
		return errors.New("supervisor.runtime.trim_target_tokens must be positive and below supervisor.runtime.trim_high_tokens")
	}
	if r.IdleRecycleMinutes < 0 {
		return errors.New("supervisor.runtime.idle_recycle_minutes must be 0 (disabled) or a positive integer")
	}
	if r.StatusIntervalSec < 60 || r.StatusIntervalSec > 86400 {
		return errors.New("supervisor.runtime.status_interval_sec must be an integer from 60 to 86400")
	}
	if r.TriageTimeoutSeconds < 0 || r.TriageTimeoutSeconds > 3600 {
		return errors.New("supervisor.runtime.triage_timeout_seconds must be 0 (disabled) or an integer from 1 to 3600")
	}
	if r.QuestionTriageTimeoutSeconds < -1 || r.QuestionTriageTimeoutSeconds > 3600 {
		return errors.New("supervisor.runtime.question_triage_timeout_seconds must be -1 (disabled) or an integer from 0 to 3600")
	}
	if r.TriageMaxQueueWaitSeconds < 60 || r.TriageMaxQueueWaitSeconds > 3600 {
		return errors.New("supervisor.runtime.triage_max_queue_wait_seconds must be an integer from 60 to 3600")
	}
	if r.TriageExtendSeconds < 30 || r.TriageExtendSeconds > 1800 {
		return errors.New("supervisor.runtime.triage_extend_seconds must be an integer from 30 to 1800")
	}
	if err := validateSupervisorMCPServers(r.MCPServers); err != nil {
		return err
	}
	return validateSupervisorDigest(r.Digest)
}

const (
	maxSupervisorDigestEntries      = 64
	minSupervisorDigestPatternBytes = 3
	maxSupervisorDigestPatternBytes = 256
)

var (
	digestFlowPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	digestKindPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,62}\*?$`)
)

// validateSupervisorDigest refuses out-of-bounds or malformed
// [supervisor.runtime.digest] values, naming the dotted key and never echoing
// the value.
func validateSupervisorDigest(d SupervisorDigest) error {
	if d.IntervalMinutes < 1 || d.IntervalMinutes > 10080 {
		return errors.New("supervisor.runtime.digest.interval_minutes must be an integer from 1 to 10080")
	}
	if len(d.Flows) > maxSupervisorDigestEntries {
		return fmt.Errorf("supervisor.runtime.digest.flows must list at most %d entries", maxSupervisorDigestEntries)
	}
	for _, f := range d.Flows {
		if !digestFlowPattern.MatchString(f) {
			return errors.New("supervisor.runtime.digest.flows entries must be valid flow names without whitespace or control characters")
		}
	}
	if len(d.Kinds) > maxSupervisorDigestEntries {
		return fmt.Errorf("supervisor.runtime.digest.kinds must list at most %d entries", maxSupervisorDigestEntries)
	}
	for _, k := range d.Kinds {
		if !digestKindPattern.MatchString(k) {
			return errors.New("supervisor.runtime.digest.kinds entries must be valid wake kinds (optional trailing *) without whitespace or control characters")
		}
	}
	if len(d.AlertPatterns) > maxSupervisorDigestEntries {
		return fmt.Errorf("supervisor.runtime.digest.alert_patterns must list at most %d entries", maxSupervisorDigestEntries)
	}
	for _, p := range d.AlertPatterns {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" || hasControl(p) || len(trimmed) < minSupervisorDigestPatternBytes || len(p) > maxSupervisorDigestPatternBytes {
			return fmt.Errorf("supervisor.runtime.digest.alert_patterns entries must be %d to %d bytes without control characters", minSupervisorDigestPatternBytes, maxSupervisorDigestPatternBytes)
		}
	}
	return nil
}

// maxSupervisorMCPServers bounds [[supervisor.runtime.mcp_servers]].
const maxSupervisorMCPServers = 16

var (
	mcpServerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	mcpHeaderNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
)

// validateSupervisorMCPServers refuses an invalid [[supervisor.runtime.mcp_servers]]
// list. A refusal names the dotted key by entry index and never echoes a name,
// URL, header or variable.
func validateSupervisorMCPServers(servers []SupervisorMCPServer) error {
	if len(servers) > maxSupervisorMCPServers {
		return fmt.Errorf("supervisor.runtime.mcp_servers must list at most %d servers", maxSupervisorMCPServers)
	}
	seen := map[string]bool{}
	for i, m := range servers {
		prefix := fmt.Sprintf("supervisor.runtime.mcp_servers[%d]", i)
		if !mcpServerNamePattern.MatchString(m.Name) {
			return fmt.Errorf("%s.name must match %q", prefix, mcpServerNamePattern.String())
		}
		if seen[m.Name] {
			return fmt.Errorf("%s.name duplicates an earlier server", prefix)
		}
		seen[m.Name] = true
		if err := validateSupervisorMCPServer(prefix, m); err != nil {
			return err
		}
	}
	return nil
}

func validateSupervisorMCPServer(prefix string, m SupervisorMCPServer) error {
	switch m.Type {
	case SupervisorMCPTypeStdio:
		if m.URL != "" || len(m.HeadersFrom) > 0 {
			return fmt.Errorf("%s.url and %s.headers_from are valid only for type %q or %q", prefix, prefix, SupervisorMCPTypeHTTP, SupervisorMCPTypeSSE)
		}
		if strings.TrimSpace(m.Command) == "" || hasControl(m.Command) {
			return fmt.Errorf("%s.command must be a non-empty program without control characters", prefix)
		}
		for _, a := range m.Args {
			if hasControl(a) {
				return fmt.Errorf("%s.args entries must not contain control characters", prefix)
			}
		}
		for k, v := range m.Env {
			if !envNamePattern.MatchString(k) {
				return fmt.Errorf("%s.env keys must be environment variable names", prefix)
			}
			if hasControl(v) {
				return fmt.Errorf("%s.env values must not contain control characters", prefix)
			}
		}
		for k, v := range m.EnvFrom {
			if !envNamePattern.MatchString(k) || !envNamePattern.MatchString(v) {
				return fmt.Errorf("%s.env_from must map environment variable names to host environment variable names", prefix)
			}
			if _, dup := m.Env[k]; dup {
				return fmt.Errorf("%s.env and %s.env_from must not both set one variable", prefix, prefix)
			}
		}
	case SupervisorMCPTypeHTTP, SupervisorMCPTypeSSE:
		if m.Command != "" || len(m.Args) > 0 || len(m.Env) > 0 || len(m.EnvFrom) > 0 {
			return fmt.Errorf("%s.command, %s.args, %s.env and %s.env_from are valid only for type %q", prefix, prefix, prefix, prefix, SupervisorMCPTypeStdio)
		}
		if !isMCPServerURL(m.URL) {
			return fmt.Errorf("%s.url must be an http or https URL with a host and no user info", prefix)
		}
		for k, v := range m.HeadersFrom {
			if !mcpHeaderNamePattern.MatchString(k) || !envNamePattern.MatchString(v) {
				return fmt.Errorf("%s.headers_from must map header names to host environment variable names", prefix)
			}
		}
	default:
		return fmt.Errorf("%s.type must be %q, %q or %q", prefix, SupervisorMCPTypeStdio, SupervisorMCPTypeHTTP, SupervisorMCPTypeSSE)
	}
	return nil
}

// isMCPServerURL reports whether raw is an absolute http or https URL with a
// host and no user info.
func isMCPServerURL(raw string) bool {
	if raw == "" || hasControl(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

var (
	deployPersonaPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	pluginNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// maxPluginTextBytes bounds a custom plugin's when and notes.
const maxPluginTextBytes = 1024

func validateSupervisorCloseout(c SupervisorCloseout) error {
	for _, r := range []struct {
		key       string
		v, lo, hi int
	}{
		{"max_rebase_rounds", c.MaxRebaseRounds, 1, 10},
		{"max_fix_rounds", c.MaxFixRounds, 0, 10},
		{"release_please_wait_minutes", c.ReleasePleaseWaitMins, 1, 30},
	} {
		if r.v < r.lo || r.v > r.hi {
			return errs.Configf("supervisor.closeout.%s must be an integer from %d to %d", r.key, r.lo, r.hi)
		}
	}
	return nil
}

func validateSupervisorDeploy(d SupervisorDeploy) error {
	if !deployPersonaPattern.MatchString(d.Persona) {
		return errs.Configf("supervisor.deploy.persona must match %q", deployPersonaPattern.String())
	}
	return nil
}

func validateSupervisorSelfRelease(s SupervisorSelfRelease) error {
	if s.SourceRepo != "" {
		if err := validateAlertPath("supervisor.self_release.source_repo", s.SourceRepo); err != nil {
			return err
		}
	}
	if s.TagPrefix == "" || badRefName(s.TagPrefix+"0.0.0") != "" {
		return errs.Configf("supervisor.self_release.tag_prefix must be a non-empty git tag prefix without whitespace or control characters")
	}
	return nil
}

// validateSupervisorVault refuses a malformed [supervisor.vault] value, naming
// the dotted key and never echoing the address or token path.
func validateSupervisorVault(v SupervisorVault) error {
	if v.RenewIntervalMinutes < 1 || v.RenewIntervalMinutes > 1440 {
		return errs.Configf("supervisor.vault.renew_interval_minutes must be an integer from 1 to 1440")
	}
	if v.Address != "" && !IsSafeEndpointURL(v.Address) {
		return errs.Configf("supervisor.vault.address must be an https URL (or loopback http) with a host and no user info")
	}
	if v.TokenFile != "" {
		if err := validateAlertPath("supervisor.vault.token_file", v.TokenFile); err != nil {
			return err
		}
	}
	return nil
}

func validateSupervisorHostHygiene(h SupervisorHostHygiene) error {
	if err := validateAlertPath("supervisor.host_hygiene.tmp_dir", h.TmpDir); err != nil {
		return err
	}
	if !filepath.IsAbs(h.TmpDir) && !strings.HasPrefix(h.TmpDir, "~/") {
		return errs.Configf("supervisor.host_hygiene.tmp_dir must be an absolute path or start with ~/")
	}
	if h.PrunePercent < 1 || h.PrunePercent > 99 {
		return errs.Configf("supervisor.host_hygiene.prune_percent must be an integer from 1 to 99")
	}
	if h.AlertPercent < 1 || h.AlertPercent > 99 || h.AlertPercent < h.PrunePercent {
		return errs.Configf("supervisor.host_hygiene.alert_percent must be an integer from 1 to 99, at least prune_percent")
	}
	if h.MinAgeMinutes < 1 || h.MinAgeMinutes > 10080 {
		return errs.Configf("supervisor.host_hygiene.min_age_minutes must be an integer from 1 to 10080")
	}
	return nil
}

// validateSupervisorPlugins refuses a malformed custom plugin, naming the
// dotted key and never echoing a path, note or config value.
func validateSupervisorPlugins(plugins map[string]SupervisorCustomPlugin) error {
	names := make([]string, 0, len(plugins))
	for name := range plugins {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !pluginNamePattern.MatchString(name) {
			return errs.Configf("supervisor.plugins.%q: plugin names must match %q", name, pluginNamePattern.String())
		}
		prefix := "supervisor.plugins." + name
		if reservedSupervisorPluginName(name) {
			return errs.Configf("%s: the name collides with a built-in supervisor plugin or verb", prefix)
		}
		p := plugins[name]
		switch {
		case p.Skill == "" && p.Enabled:
			return errs.Configf("%s.skill must be set when the plugin is enabled", prefix)
		case p.Skill != "":
			if err := validateAlertPath(prefix+".skill", p.Skill); err != nil {
				return err
			}
			if !strings.HasSuffix(p.Skill, ".md") {
				return errs.Configf("%s.skill must be a .md file", prefix)
			}
		}
		for _, word := range p.Command {
			if word == "" || hasControl(word) {
				return errs.Configf("%s.command entries must be non-empty without control characters", prefix)
			}
		}
		if p.IntervalSeconds != 0 && (p.IntervalSeconds < 60 || p.IntervalSeconds > 86400) {
			return errs.Configf("%s.interval_seconds must be 0 (default) or an integer from 60 to 86400", prefix)
		}
		for _, f := range []struct{ key, v string }{{"when", p.When}, {"notes", p.Notes}} {
			if hasControl(f.v) || len(f.v) > maxPluginTextBytes {
				return errs.Configf("%s.%s must be at most %d bytes without control characters", prefix, f.key, maxPluginTextBytes)
			}
		}
	}
	return nil
}

// supervisorIDPattern bounds supervisor.id to what is safe as a registry key,
// a terminal label value and a Hub path segment.
var supervisorIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,128}$`)

// validateSupervisorLaunch refuses a malformed launch key, naming the dotted
// key (only the session name, already shown by RequireSessionName, is echoed).
func validateSupervisorLaunch(s Supervisor) error {
	for _, word := range s.Command {
		if word == "" || hasControl(word) {
			return errs.Configf("supervisor.command entries must be non-empty without control characters")
		}
	}
	if s.Cwd != "" {
		if hasControl(s.Cwd) {
			return errs.Configf("supervisor.cwd must not contain control characters")
		}
		if _, ok := fspath.ExpandUser(s.Cwd); !ok {
			return errs.Configf("supervisor.cwd must not use ~user (only \"~\" and \"~/...\" are expanded)")
		}
	}
	if s.Multiplexer != "" {
		backend, err := multiplexer.Parse(s.Multiplexer)
		if err != nil {
			return errs.Configf("supervisor.multiplexer must be one of %s", multiplexer.BackendNames())
		}
		if backend == multiplexer.BackendHeadless {
			return errs.Configf("supervisor.multiplexer cannot be \"headless\": supervisor requires an interactive multiplexer pane")
		}
	}
	if _, err := RequireSessionName(s.Session, "supervisor.session"); err != nil {
		return err
	}
	if strings.TrimSpace(s.PaneName) == "" || hasControl(s.PaneName) {
		return errs.Configf("supervisor.pane_name must be non-empty without control characters")
	}
	if s.ID != "" && !supervisorIDPattern.MatchString(s.ID) {
		return errs.Configf("supervisor.id must match %q", supervisorIDPattern.String())
	}
	return nil
}

func validateSupervisorAlerts(a SupervisorAlerts) error {
	if a.PollIntervalSeconds < 60 || a.PollIntervalSeconds > 86400 {
		return errs.Configf("supervisor.alerts.poll_interval_seconds must be between 60 and 86400, not %d", a.PollIntervalSeconds)
	}
	if a.LookbackHours < 1 || a.LookbackHours > 168 {
		return errs.Configf("supervisor.alerts.lookback_hours must be between 1 and 168, not %d", a.LookbackHours)
	}
	if err := alertDrainMode("supervisor.alerts.drain_mode", a.DrainMode, false); err != nil {
		return err
	}
	if err := alertDrainPriority("supervisor.alerts.max_drain_priority", a.MaxDrainPriority); err != nil {
		return err
	}
	if a.NoiseRewakeOccurrences < 0 || a.NoiseRewakeOccurrences > 1000 {
		return errs.Configf("supervisor.alerts.noise_rewake_occurrences must be 0 (disabled) or an integer from 1 to 1000, not %d", a.NoiseRewakeOccurrences)
	}
	if a.NoiseRewakeCooldownMinutes < 1 || a.NoiseRewakeCooldownMinutes > 10080 {
		return errs.Configf("supervisor.alerts.noise_rewake_cooldown_minutes must be an integer from 1 to 10080, not %d", a.NoiseRewakeCooldownMinutes)
	}
	if a.QuietClearMinutes < 1 || a.QuietClearMinutes > 10080 {
		return errs.Configf("supervisor.alerts.quiet_clear_minutes must be an integer from 1 to 10080, not %d", a.QuietClearMinutes)
	}
	names := make([]string, 0, len(a.Sources))
	for name := range a.Sources {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !alertSourceNamePattern.MatchString(name) {
			return errs.Configf("supervisor.alerts.sources.%q: source names must match %q", name, alertSourceNamePattern.String())
		}
		if err := validateAlertSource("supervisor.alerts.sources."+name, a.Sources[name]); err != nil {
			return err
		}
	}
	return nil
}

func alertDrainMode(key, value string, allowEmpty bool) error {
	if allowEmpty && value == "" {
		return nil
	}
	return oneOf(key, value, AlertDrainAuto, AlertDrainAsk, AlertDrainBeadOnly)
}

func alertDrainPriority(key string, p *int) error {
	if p != nil && (*p < 0 || *p > 4) {
		return errs.Configf("%s must be between 0 and 4, not %d", key, *p)
	}
	return nil
}

func validateAlertSource(prefix string, s AlertSource) error {
	if err := oneOf(prefix+".provider", s.Provider, "discord", "datadog", "slack", "custom"); err != nil {
		return err
	}
	if err := oneOf(prefix+".transport", s.Transport, "mcp", "command", "http"); err != nil {
		return err
	}
	if err := validateAlertTransport(prefix, s); err != nil {
		return err
	}
	if s.CredentialEnv != "" && !envNamePattern.MatchString(s.CredentialEnv) {
		return errs.Configf("%s.credential_env must be an environment variable name", prefix)
	}
	if s.CredentialFile != "" {
		if err := validateAlertPath(prefix+".credential_file", s.CredentialFile); err != nil {
			return err
		}
		if s.CredentialEnv != "" {
			return errs.Configf("%s.credential_env and %s.credential_file are mutually exclusive", prefix, prefix)
		}
	}
	if s.OIDC != nil {
		if err := validateAlertSourceOIDC(prefix, s); err != nil {
			return err
		}
	}
	if (s.Provider == "discord" || s.Provider == "slack") && len(s.ChannelPatterns) == 0 {
		return errs.Configf("%s.channel_patterns must be set for provider %q", prefix, s.Provider)
	}
	if err := validateGlobs(prefix+".channel_patterns", s.ChannelPatterns); err != nil {
		return err
	}
	if err := validateGlobs(prefix+".exclude_channels", s.ExcludeChannels); err != nil {
		return err
	}
	if s.TargetRepo != "" {
		if err := validateAlertPath(prefix+".target_repo", s.TargetRepo); err != nil {
			return err
		}
	}
	routes := make([]string, 0, len(s.ChannelRepos))
	for glob := range s.ChannelRepos {
		routes = append(routes, glob)
	}
	slices.Sort(routes)
	if err := validateGlobs(prefix+".channel_repos", routes); err != nil {
		return err
	}
	for _, glob := range routes {
		if err := validateAlertPath(prefix+".channel_repos", s.ChannelRepos[glob]); err != nil {
			return err
		}
	}
	if err := alertDrainMode(prefix+".drain_mode", s.DrainMode, true); err != nil {
		return err
	}
	if err := alertDrainPriority(prefix+".max_drain_priority", s.MaxDrainPriority); err != nil {
		return err
	}
	if s.ParentEpic != "" && !alertParentEpicPattern.MatchString(s.ParentEpic) {
		return errs.Configf("%s.parent_epic must match %q", prefix, alertParentEpicPattern.String())
	}
	return nil
}

// validateAlertSourceOIDC refuses a malformed [...oidc] table. It requires an
// "http" transport, no credential_env, exactly one endpoint, and checks each
// field. No refusal echoes a URL, env var name, scope or audience.
func validateAlertSourceOIDC(prefix string, s AlertSource) error {
	o := s.OIDC
	key := prefix + ".oidc"
	if s.Transport != "http" {
		return errs.Configf("%s must be set only for transport \"http\"", key)
	}
	if s.CredentialEnv != "" {
		return errs.Configf("%s and %s.credential_env are mutually exclusive", key, prefix)
	}
	if s.CredentialFile != "" {
		return errs.Configf("%s and %s.credential_file are mutually exclusive", key, prefix)
	}
	if (o.TokenURL != "") == (o.Issuer != "") {
		return errs.Configf("%s.token_url and %s.issuer: exactly one must be set", key, key)
	}
	if o.TokenURL != "" && !IsSafeEndpointURL(o.TokenURL) {
		return errs.Configf("%s.token_url must be an https URL (or loopback http) with a host and no user info", key)
	}
	if o.Issuer != "" {
		u, ok := parseTelemetryURL(o.Issuer)
		if !ok || !isOTLPEndpointURL(o.Issuer) || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return errs.Configf("%s.issuer must be an https URL (or loopback http) with a host, no user info, query or fragment", key)
		}
	}
	for _, c := range []struct{ name, env, file string }{
		{"client_id", o.ClientIDEnv, o.ClientIDFile},
		{"client_secret", o.ClientSecretEnv, o.ClientSecretFile},
	} {
		if (c.env == "") == (c.file == "") {
			return errs.Configf("%s.%s_env and %s.%s_file: exactly one must be set", key, c.name, key, c.name)
		}
		if c.env != "" && !envNamePattern.MatchString(c.env) {
			return errs.Configf("%s.%s_env must be an environment variable name", key, c.name)
		}
		if c.file != "" {
			if err := validateAlertPath(key+"."+c.name+"_file", c.file); err != nil {
				return err
			}
		}
	}
	switch o.TokenAuthMethod {
	case "", OIDCAuthClientSecretBasic, OIDCAuthClientSecretPost:
	default:
		return errs.Configf("%s.token_auth_method must be %q or %q", key, OIDCAuthClientSecretBasic, OIDCAuthClientSecretPost)
	}
	for _, scope := range o.Scopes {
		if scope == "" || strings.ContainsFunc(scope, unicode.IsSpace) || hasControl(scope) {
			return errs.Configf("%s.scopes entries must be non-empty without whitespace or control characters", key)
		}
	}
	if o.Audience != "" && (strings.TrimSpace(o.Audience) != o.Audience || hasControl(o.Audience)) {
		return errs.Configf("%s.audience must have no leading or trailing whitespace or control characters", key)
	}
	return nil
}

// validateAlertTransport requires the fields the transport reads and refuses
// the ones it ignores.
func validateAlertTransport(prefix string, s AlertSource) error {
	type field struct {
		name string
		set  bool
	}
	forbid := func(transport string, fields ...field) error {
		for _, f := range fields {
			if f.set {
				return errs.Configf("%s.%s must be empty for transport %q", prefix, f.name, transport)
			}
		}
		return nil
	}
	switch s.Transport {
	case "mcp":
		if s.Server == "" || strings.ContainsFunc(s.Server, func(r rune) bool { return unicode.IsSpace(r) || displayUnsafe(r) }) {
			return errs.Configf("%s.server must be a non-empty name without whitespace or control characters for transport \"mcp\"", prefix)
		}
		return forbid("mcp", field{"command", len(s.Command) > 0}, field{"endpoint", s.Endpoint != ""})
	case "command":
		if len(s.Command) == 0 {
			return errs.Configf("%s.command must be set for transport \"command\"", prefix)
		}
		for _, word := range s.Command {
			if word == "" || hasControl(word) {
				return errs.Configf("%s.command entries must be non-empty without control characters", prefix)
			}
		}
		return forbid("command", field{"server", s.Server != ""}, field{"endpoint", s.Endpoint != ""})
	default: // http
		if !isOTLPEndpointURL(s.Endpoint) {
			return errs.Configf("%s.endpoint must be an https URL (or loopback http) with a host and no user info", prefix)
		}
		return forbid("http", field{"server", s.Server != ""}, field{"command", len(s.Command) > 0})
	}
}

// validateGlobs refuses an empty, control-laden or malformed path.Match glob.
func validateGlobs(key string, globs []string) error {
	for _, g := range globs {
		if strings.TrimSpace(g) == "" || hasControl(g) {
			return errs.Configf("%s entries must be non-empty globs without control characters", key)
		}
		if _, err := path.Match(g, ""); errors.Is(err, path.ErrBadPattern) {
			return errs.Configf("%s entries must be valid globs", key)
		}
	}
	return nil
}

// validateAlertPath refuses an empty or control-laden path, or a ~user form
// (only "~" and "~/..." are expanded).
func validateAlertPath(key, p string) error {
	if strings.TrimSpace(p) == "" || hasControl(p) {
		return errs.Configf("%s must be a non-empty path without control characters", key)
	}
	if strings.HasPrefix(p, "~") && p != "~" && !strings.HasPrefix(p, "~/") {
		return errs.Configf("%s must not use ~user", key)
	}
	return nil
}

// validateSupervisorRenovate refuses an out-of-range or malformed
// [supervisor.renovate] value, naming the dotted key and never the value.
func validateSupervisorRenovate(r SupervisorRenovate) error {
	if r.PollIntervalMinutes < 1 || r.PollIntervalMinutes > 1440 {
		return errors.New("supervisor.renovate.poll_interval_minutes must be an integer from 1 to 1440")
	}
	if !slices.Contains([]string{"squash", "merge", "rebase"}, r.MergeMethod) {
		return errors.New(`supervisor.renovate.merge_method must be "squash", "merge" or "rebase"`)
	}
	if r.MaxFixAttempts < 0 || r.MaxFixAttempts > 10 {
		return errors.New("supervisor.renovate.max_fix_attempts must be an integer from 0 to 10")
	}
	if len(r.Authors) == 0 {
		return errors.New("supervisor.renovate.authors must list at least one author")
	}
	for _, a := range r.Authors {
		if a == "" || strings.ContainsFunc(a, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) {
			return errors.New("supervisor.renovate.authors entries must be non-empty without whitespace or control characters")
		}
	}
	for _, l := range r.Labels {
		if l == "" || strings.ContainsFunc(l, unicode.IsControl) {
			return errors.New("supervisor.renovate.labels entries must be non-empty without control characters")
		}
	}
	return nil
}

// supervisorDefinedKeys records which of the duplicated vault / host-hygiene
// switches a local layer set explicitly: the authoritative plugin-table keys
// and the deprecated [supervisor.runtime] ones. The deprecated keys apply only
// when the authoritative key is set by no layer.
type supervisorDefinedKeys struct {
	vaultEnabled       bool
	vaultAddress       bool
	hostHygieneEnabled bool
	runtimeVaultRenew  bool
	runtimeVaultAddr   bool
	runtimeTmpCleanup  bool
	runtimeCommand     bool
	runtimeModel       bool
	runtimePromptModel bool
	runtimeTrimTarget  bool
}

// observe records the keys the layer md (read from path) sets, and writes one
// deprecation line to RetiredKeyWarnings per deprecated key it defines. A
// warning names the file, the deprecated key and its replacement, never a value.
func (k *supervisorDefinedKeys) observe(md toml.MetaData, path string) {
	k.vaultEnabled = k.vaultEnabled || md.IsDefined("supervisor", "vault", "enabled")
	k.vaultAddress = k.vaultAddress || md.IsDefined("supervisor", "vault", "address")
	k.hostHygieneEnabled = k.hostHygieneEnabled || md.IsDefined("supervisor", "host_hygiene", "enabled")
	k.runtimeCommand = k.runtimeCommand || md.IsDefined("supervisor", "runtime", "command")
	k.runtimeModel = k.runtimeModel || md.IsDefined("supervisor", "runtime", "model")
	k.runtimePromptModel = k.runtimePromptModel || md.IsDefined("supervisor", "runtime", "interactive_prompt_model")
	k.runtimeTrimTarget = k.runtimeTrimTarget || md.IsDefined("supervisor", "runtime", "trim_target_tokens")
	for _, d := range []struct {
		key, replacement string
		seen             *bool
	}{
		{"vault_renew_enabled", "[supervisor.vault] enabled", &k.runtimeVaultRenew},
		{"vault_address", "[supervisor.vault] address", &k.runtimeVaultAddr},
		{"tmp_cleanup_enabled", "[supervisor.host_hygiene] enabled", &k.runtimeTmpCleanup},
	} {
		if !md.IsDefined("supervisor", "runtime", d.key) {
			continue
		}
		*d.seen = true
		_, _ = fmt.Fprintf(RetiredKeyWarnings, "%s: warning: %s: [supervisor.runtime] %s is deprecated; use %s\n", Program, path, d.key, d.replacement)
	}
}

// reconcileSupervisorPlugins applies each deprecated [supervisor.runtime]
// switch to its authoritative plugin table, only when no layer set that
// authoritative key. It runs once, after every layer has decoded.
func reconcileSupervisorPlugins(sup *Supervisor, seen supervisorDefinedKeys) {
	if seen.runtimeVaultRenew && !seen.vaultEnabled {
		sup.Vault.Enabled = sup.Runtime.VaultRenewEnabled
	}
	if seen.runtimeVaultAddr && !seen.vaultAddress {
		sup.Vault.Address = sup.Runtime.VaultAddress
	}
	if seen.runtimeTmpCleanup && !seen.hostHygieneEnabled {
		sup.HostHygiene.Enabled = sup.Runtime.TmpCleanupEnabled
	}
}

// reconcileSupervisorRuntime derives the harness-matched defaults of
// [supervisor.runtime] command, model and interactive_prompt_model for each key
// no layer set, so a layer that only sets harness resolves that harness's
// defaults rather than the built-in harness's. It runs once, after every layer
// has decoded.
func reconcileSupervisorRuntime(r *SupervisorRuntime, seen supervisorDefinedKeys) {
	if !seen.runtimeCommand {
		r.Command = DefaultSupervisorCommandFor(r.Harness)
	}
	if !seen.runtimeModel {
		r.Model = DefaultSupervisorModelFor(r.Harness)
	}
	if !seen.runtimePromptModel {
		r.InteractivePromptModel = ""
		if r.Harness == SupervisorHarnessAgy {
			r.InteractivePromptModel = DefaultSupervisorAgyPromptModel
		}
	}
	if !seen.runtimeTrimTarget && r.TrimHighTokens > 0 {
		r.TrimTargetTokens = r.TrimHighTokens * 7 / 10
	}
}

// ValidateCustomPluginSkills verifies the skill file of every enabled custom
// plugin: "~/" is expanded, a relative path is joined to repoRoot (refused
// when repoRoot is empty, as a user-scope load has no repository), and the
// result must exist, be a regular file and open for reading. A refusal names
// the dotted key and never echoes the path.
func ValidateCustomPluginSkills(sup Supervisor, repoRoot string) error {
	names := make([]string, 0, len(sup.Plugins))
	for name := range sup.Plugins {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		p := sup.Plugins[name]
		if !p.Enabled {
			continue
		}
		key := "supervisor.plugins." + name + ".skill"
		skill, ok := fspath.ExpandUser(p.Skill)
		if !ok {
			return errs.Configf("%s must not use ~user", key)
		}
		if !filepath.IsAbs(skill) {
			if repoRoot == "" {
				return errs.Configf("%s is a relative path and needs a repository root (use an absolute or ~/ path in a user-scope config)", key)
			}
			skill = filepath.Join(repoRoot, skill)
		}
		info, err := os.Stat(skill)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return errs.Configf("%s is not readable", key)
			}
			return errs.Configf("%s does not name an existing file", key)
		}
		if !info.Mode().IsRegular() {
			return errs.Configf("%s must be a regular file", key)
		}
		f, err := os.Open(skill)
		if err != nil {
			return errs.Configf("%s is not readable", key)
		}
		_ = f.Close()
	}
	return nil
}
