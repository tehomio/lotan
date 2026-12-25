// The built-in supervisor plugin registry: one descriptor table that the
// config package and the CLI share, so the built-in plugin names, verbs,
// skills and schemas have a single source of truth.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"slices"
	"strings"
)

// SupervisorPluginDescriptor describes one built-in supervisor plugin.
type SupervisorPluginDescriptor struct {
	// Name is the TOML key under [supervisor], e.g. "self_release".
	Name string
	// CLIVerb is the verb under `lotan supervisor`, e.g. "self-release".
	CLIVerb string
	// SkillName is the core skill stem, e.g. "lotan-supervisor-self-release".
	SkillName string
	// SkillRel is the skill path relative to the repository root.
	SkillRel string
	// Schema is the dedicated CLI JSON schema, e.g. "lotan.supervisor.self-release/v1".
	Schema string
	// StateFile returns the plugin's state file under home; nil when stateless.
	StateFile func(home string) string
	// Enabled reports the plugin's enabled switch.
	Enabled func(Supervisor) bool
	// Active reports whether the plugin has enough configuration to act.
	Active func(Supervisor) bool
}

// BuiltinSupervisorPlugins returns the built-in plugin descriptors,
// sorted by Name.
func BuiltinSupervisorPlugins() []SupervisorPluginDescriptor {
	builtin := func(name, verb string, state func(string) string, enabled, active func(Supervisor) bool) SupervisorPluginDescriptor {
		skill := "lotan-supervisor-" + verb
		return SupervisorPluginDescriptor{
			Name:      name,
			CLIVerb:   verb,
			SkillName: skill,
			SkillRel:  ".lotan/skills/" + skill + ".md",
			Schema:    "lotan.supervisor." + verb + "/v1",
			StateFile: state,
			Enabled:   enabled,
			Active:    active,
		}
	}
	plain := func(enabled func(Supervisor) bool) (func(Supervisor) bool, func(Supervisor) bool) {
		return enabled, enabled
	}
	closeoutEnabled, closeoutActive := plain(func(s Supervisor) bool { return s.Closeout.Enabled })
	deployEnabled, deployActive := plain(func(s Supervisor) bool { return s.Deploy.Enabled })
	devopsEnabled, devopsActive := plain(func(s Supervisor) bool { return s.DevOps.Enabled })
	defectsEnabled, defectsActive := plain(func(s Supervisor) bool { return s.Defects.Enabled })
	hygieneEnabled, hygieneActive := plain(func(s Supervisor) bool { return s.HostHygiene.Enabled })
	releaseEnabled, releaseActive := plain(func(s Supervisor) bool { return s.SelfRelease.Enabled })
	unblockEnabled, unblockActive := plain(func(s Supervisor) bool { return s.Unblock.Enabled })
	vaultEnabled, vaultActive := plain(func(s Supervisor) bool { return s.Vault.Enabled })
	return []SupervisorPluginDescriptor{
		builtin("alerts", "alerts", SupervisorAlertsStatePath,
			func(s Supervisor) bool { return s.Alerts.Enabled },
			func(s Supervisor) bool { return s.Alerts.Enabled && hasEnabledAlertSource(s.Alerts) }),
		builtin("closeout", "closeout", nil, closeoutEnabled, closeoutActive),
		builtin("defects", "defects", nil, defectsEnabled, defectsActive),
		builtin("deploy", "deploy", nil, deployEnabled, deployActive),
		builtin("devops", "devops", SupervisorDevOpsStatePath, devopsEnabled, devopsActive),
		builtin("host_hygiene", "host-hygiene", nil, hygieneEnabled, hygieneActive),
		builtin("renovate", "renovate", SupervisorRenovateStatePath,
			func(s Supervisor) bool { return s.Renovate.Enabled },
			func(s Supervisor) bool { return s.Renovate.Enabled && len(s.Renovate.Authors) > 0 }),
		builtin("self_release", "self-release", nil, releaseEnabled, releaseActive),
		builtin("unblock", "unblock", nil, unblockEnabled, unblockActive),
		builtin("vault", "vault", nil, vaultEnabled, vaultActive),
	}
}

// LookupBuiltinSupervisorPlugin finds a built-in plugin by its TOML name or
// its CLI verb.
func LookupBuiltinSupervisorPlugin(nameOrVerb string) (SupervisorPluginDescriptor, bool) {
	for _, d := range BuiltinSupervisorPlugins() {
		if d.Name == nameOrVerb || d.CLIVerb == nameOrVerb {
			return d, true
		}
	}
	return SupervisorPluginDescriptor{}, false
}

func hasEnabledAlertSource(a SupervisorAlerts) bool {
	for _, s := range a.Sources {
		if s.Enabled {
			return true
		}
	}
	return false
}

// reservedSupervisorPluginName reports whether name collides with a built-in
// plugin name or verb, or a `lotan supervisor` verb of its own.
func reservedSupervisorPluginName(name string) bool {
	if _, ok := LookupBuiltinSupervisorPlugin(name); ok {
		return true
	}
	return slices.Contains([]string{"plugins", "heartbeat"}, strings.ToLower(name))
}

// SupervisorCloseout is [supervisor.closeout]: the epic-closeout workflow.
type SupervisorCloseout struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// MaxRebaseRounds bounds rebase attempts, 1..10 (default 3).
	MaxRebaseRounds int `toml:"max_rebase_rounds"`
	// MaxFixRounds bounds CI fix loops, 0..10 (default 3).
	MaxFixRounds int `toml:"max_fix_rounds"`
	// AutoCloseResearchEpics closes finished research epics (default true).
	AutoCloseResearchEpics bool `toml:"auto_close_research_epics"`
	// ReleasePleaseWaitMins is the Release Please PR wait, 1..30 (default 5).
	ReleasePleaseWaitMins int `toml:"release_please_wait_minutes"`
}

// SupervisorDeploy is [supervisor.deploy]: proactive subagent deploys.
type SupervisorDeploy struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// RequireApproval asks a human before executing (default true).
	RequireApproval bool `toml:"require_approval"`
	// Persona is the subagent persona that runs the deploy (default
	// "release-mechanic").
	Persona string `toml:"persona"`
}

// SupervisorSelfRelease is [supervisor.self_release]: cutting lotan patch
// releases.
type SupervisorSelfRelease struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// SourceRepo is the lotan source checkout; "" means the current repo
	// when it contains cmd/lotan (default "").
	SourceRepo string `toml:"source_repo"`
	// TagPrefix prefixes release tags (default "v").
	TagPrefix string `toml:"tag_prefix"`
	// RequireApproval asks a human before tagging (default false).
	RequireApproval bool `toml:"require_approval"`
}

// SupervisorVault is [supervisor.vault]: Vault session keepalive.
type SupervisorVault struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// Address is the optional Vault server address (https, or loopback http);
	// "" falls back to VAULT_ADDR. It is an address, never a token.
	Address string `toml:"address"`
	// TokenFile is the optional path of the Vault token file ("~/" expanded);
	// "" falls back to VAULT_TOKEN, then ~/.vault-token. Only the path is
	// configuration: its contents are never read by config nor projected.
	TokenFile string `toml:"token_file"`
	// RenewIntervalMinutes is the renewal cadence, 1..1440 (default 10).
	RenewIntervalMinutes int `toml:"renew_interval_minutes"`
	// EscalateInteractiveAuth asks a human when re-auth needs interaction
	// (default true).
	EscalateInteractiveAuth bool `toml:"escalate_interactive_auth"`
	// LocalRenewInHubMode opts in to running the local host Vault renewer even
	// when [server] enabled = true (default false: lotan-server owns Vault
	// liveness in hub mode).
	LocalRenewInHubMode bool `toml:"local_renew_in_hub_mode"`
}

// SupervisorHostHygiene is [supervisor.host_hygiene]: shared-host temp
// directory cleanup.
type SupervisorHostHygiene struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// TmpDir is the directory watched (default "/tmp").
	TmpDir string `toml:"tmp_dir"`
	// PrunePercent is the usage that starts pruning, 1..99 (default 70).
	PrunePercent int `toml:"prune_percent"`
	// AlertPercent is the usage that alerts a human, 1..99 and at least
	// PrunePercent (default 80).
	AlertPercent int `toml:"alert_percent"`
	// MinAgeMinutes is how long an entry must be untouched before it may be
	// pruned, 1..10080 (default 120).
	MinAgeMinutes int `toml:"min_age_minutes"`
}

// SupervisorCustomPlugin is [supervisor.plugins.<name>]: an operator-defined
// plugin whose workflow lives in a markdown skill file.
type SupervisorCustomPlugin struct {
	// Enabled turns the plugin on (default false).
	Enabled bool `toml:"enabled"`
	// Skill is the path to the plugin's .md skill file (required when enabled).
	Skill string `toml:"skill"`
	// When is an optional trigger summary.
	When string `toml:"when"`
	// Notes are optional operator notes.
	Notes string `toml:"notes"`
	// Command is an optional deterministic hook argv, run without a shell
	// (default none). Every word is non-empty and free of control characters.
	Command StringList `toml:"command"`
	// IntervalSeconds is the hook cadence: 0 (the runtime default applies when
	// Command is set) or 60..86400.
	IntervalSeconds int `toml:"interval_seconds"`
	// Config is a freeform table passed to the skill.
	Config map[string]any `toml:"config"`
}

// DefaultSupervisorCloseout returns the built-in [supervisor.closeout] defaults.
func DefaultSupervisorCloseout() SupervisorCloseout {
	return SupervisorCloseout{MaxRebaseRounds: 3, MaxFixRounds: 3, AutoCloseResearchEpics: true, ReleasePleaseWaitMins: 5}
}

// DefaultSupervisorDeploy returns the built-in [supervisor.deploy] defaults.
func DefaultSupervisorDeploy() SupervisorDeploy {
	return SupervisorDeploy{RequireApproval: true, Persona: "release-mechanic"}
}

// DefaultSupervisorSelfRelease returns the built-in [supervisor.self_release] defaults.
func DefaultSupervisorSelfRelease() SupervisorSelfRelease {
	return SupervisorSelfRelease{TagPrefix: "v"}
}

// DefaultSupervisorVault returns the built-in [supervisor.vault] defaults.
func DefaultSupervisorVault() SupervisorVault {
	return SupervisorVault{RenewIntervalMinutes: 10, EscalateInteractiveAuth: true}
}

// DefaultSupervisorHostHygiene returns the built-in [supervisor.host_hygiene] defaults.
func DefaultSupervisorHostHygiene() SupervisorHostHygiene {
	return SupervisorHostHygiene{TmpDir: "/tmp", PrunePercent: 70, AlertPercent: 80, MinAgeMinutes: 120}
}
