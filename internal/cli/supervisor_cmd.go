package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	supervisorSubcommand      = "supervisor"
	supervisorHeartbeatVerb   = "heartbeat"
	supervisorPluginsVerb     = "plugins"
	supervisorSelfReleaseVerb = "self-release"
	supervisorHTTPTimeout     = 3 * time.Second
	defaultSupervisorMachine  = "local"
)

// runSupervisorSubcommand dispatches `lotan supervisor <verb>`.
func runSupervisorSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		verb := argv[0]
		switch verb {
		case supervisorHeartbeatVerb:
			return runSupervisorHeartbeat(argv[1:], opts, stdout, stderr)
		case supervisorStartVerb:
			return runSupervisorStart(argv[1:], opts, stdout, stderr)
		case supervisorStopVerb:
			return runSupervisorStop(argv[1:], opts, stdout, stderr)
		case supervisorStatusVerb:
			return runSupervisorStatus(argv[1:], opts, stdout, stderr)
		case supervisorPluginsVerb:
			return runSupervisorPlugins(argv[1:], opts, stdout, stderr)
		case supervisorRunVerb:
			if isSupervisorServerAction(argv) {
				return runSupervisorServerAction(verb, argv[1:], opts, stdout, stderr)
			}
			return runSupervisorRun(argv[1:], opts, stdout, stderr)
		case supervisorSelfReleaseVerb:
			if len(argv) > 1 && argv[1] == supervisorRunVerb {
				return runSupervisorSelfReleaseRun(argv[2:], opts, stdout, stderr)
			}
		case supervisorAttachVerb:
			return runSupervisorAttach(argv[1:], opts, stdout, stderr)
		case supervisorApproveVerb, supervisorRejectVerb:
			return runSupervisorDecide(verb, argv[1:], opts, stdout, stderr)
		case supervisorAnswerVerb:
			return runSupervisorAnswer(argv[1:], opts, stdout, stderr)
		case supervisorEscalationVerb:
			return runSupervisorEscalation(argv[1:], opts, stdout, stderr)
		case supervisorQuestionVerb:
			return runSupervisorQuestion(argv[1:], opts, stdout, stderr)
		case supervisorEpicVerb:
			return runSupervisorEpic(argv[1:], opts, stdout, stderr)
		case supervisorTriageVerb:
			return runSupervisorTriage(argv[1:], opts, stdout, stderr)
		case "-h", "--help":
			supervisorUsage(stdout)
			return exitOK
		}
		if isSupervisorServerAction(argv) {
			return runSupervisorServerAction(verb, argv[1:], opts, stdout, stderr)
		}
		if d, ok := config.LookupBuiltinSupervisorPlugin(verb); ok && d.CLIVerb == verb {
			return runSupervisorBuiltinPlugin(d, argv[1:], opts, stdout, stderr)
		}
	}
	const verbs = "start, stop, status, attach, approve, reject, answer, escalation, question, run, heartbeat, plugins, alerts, renovate, closeout, deploy, defects, devops, security, self-release, self-release run, unblock, vault, host-hygiene, bead, pr, epic, deploy run, release-train, branch, audit, fleet, repos, drains, leases, drain add, lease abort, clear-exhausted, kill-pane, run pane, run logs, triage"
	if len(argv) == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: supervisor needs a verb (%s)\n", config.Program, verbs); err != nil {
			return exitUsage
		}
	} else {
		if _, err := fmt.Fprintf(stderr, "%s: unknown supervisor verb %q (want %s)\n", config.Program, argv[0], verbs); err != nil {
			return exitUsage
		}
	}
	supervisorUsage(stderr)
	return exitUsage
}

// supervisorScope is the layered supervisor configuration an inspection verb
// reads: the repository's resolved config inside a repository, else the
// user-global [supervisor] table.
type supervisorScope struct {
	Scope    string // "repo" or "user"
	RepoRoot string // "" in user scope
	Home     string
	Config   config.Supervisor
}

// resolveSupervisorScope loads the effective [supervisor] settings for opts.
// resolveConfig, not buildConfig: inspection creates nothing.
func resolveSupervisorScope(opts options) (supervisorScope, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return supervisorScope{}, err
	}
	if supervisorInRepoScope(opts) {
		cfg, err := resolveConfig(opts)
		if err != nil {
			return supervisorScope{}, err
		}
		return supervisorScope{Scope: "repo", RepoRoot: cfg.RepoRoot, Home: home, Config: cfg.Supervisor}, nil
	}
	sup, err := config.LoadSupervisor(home)
	if err != nil {
		return supervisorScope{}, err
	}
	return supervisorScope{Scope: "user", Home: home, Config: sup}, nil
}

// runSupervisorQuery is the shared shell of every read-only inspection verb:
// parse `[--json]`, resolve the scope, build the document and its compact text
// and print one of them. Text is scrubbed of terminal escapes.
func runSupervisorQuery(label string, argv []string, opts options, stdout, stderr io.Writer,
	build func(supervisorScope) (doc any, text string, err error)) int {
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + label)
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	sc, err := resolveSupervisorScope(opts)
	var doc any
	var text string
	if err == nil {
		doc, text, err = build(sc)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor %s: %v\n", config.Program, label, err)
		return exitError
	}
	var out []byte
	if asJSON {
		encoded, err := encodeJSONDocument(doc)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: supervisor %s: %v\n", config.Program, label, err)
			return exitError
		}
		out = append(encoded, '\n')
	} else {
		out = []byte(strings.TrimRight(term.ScrubTerminalText(text), "\n") + "\n")
	}
	if _, err := stdout.Write(out); err != nil {
		return exitUsage
	}
	return exitOK
}

// supervisorPluginHeader opens every per-plugin document added with the plugin
// registry (closeout, deploy, self-release, vault, host-hygiene); field order
// is key order. active is what the supervisor gates the plugin's skill on.
type supervisorPluginHeader struct {
	Schema   string `json:"schema"`
	Scope    string `json:"scope"`
	RepoRoot string `json:"repo_root"`
	Enabled  bool   `json:"enabled"`
	Active   bool   `json:"active"`
	Skill    string `json:"skill"`
}

func newSupervisorPluginHeader(d config.SupervisorPluginDescriptor, sc supervisorScope) supervisorPluginHeader {
	return supervisorPluginHeader{
		Schema:   d.Schema,
		Scope:    sc.Scope,
		RepoRoot: sc.RepoRoot,
		Enabled:  d.Enabled(sc.Config),
		Active:   d.Active(sc.Config),
		Skill:    d.SkillRel,
	}
}

// supervisorSettings is one built-in plugin's effective settings, shared by
// its dedicated document and its entry in `supervisor plugins`.
type supervisorSettings interface{ summary() string }

type supervisorCloseoutSettings struct {
	MaxRebaseRounds        int  `json:"max_rebase_rounds"`
	MaxFixRounds           int  `json:"max_fix_rounds"`
	AutoCloseResearchEpics bool `json:"auto_close_research_epics"`
	ReleasePleaseWaitMins  int  `json:"release_please_wait_minutes"`
}

func (s supervisorCloseoutSettings) summary() string {
	return fmt.Sprintf("max_rebase_rounds=%d, max_fix_rounds=%d, auto_close_research_epics=%t, release_please_wait_minutes=%d",
		s.MaxRebaseRounds, s.MaxFixRounds, s.AutoCloseResearchEpics, s.ReleasePleaseWaitMins)
}

type supervisorDeploySettings struct {
	RequireApproval bool   `json:"require_approval"`
	Persona         string `json:"persona"`
}

func (s supervisorDeploySettings) summary() string {
	return fmt.Sprintf("require_approval=%t, persona=%s", s.RequireApproval, s.Persona)
}

type supervisorSelfReleaseSettings struct {
	SourceRepo      string `json:"source_repo"`
	TagPrefix       string `json:"tag_prefix"`
	RequireApproval bool   `json:"require_approval"`
}

func (s supervisorSelfReleaseSettings) summary() string {
	return fmt.Sprintf("source_repo=%s, tag_prefix=%s, require_approval=%t", s.SourceRepo, s.TagPrefix, s.RequireApproval)
}

type supervisorUnblockSettings struct {
	PollIntervalSeconds int      `json:"poll_interval_seconds"`
	MaxAutoClearsPerRun int      `json:"max_auto_clears_per_run"`
	StallMinutes        int      `json:"stall_minutes"`
	MaxBranchResets     int      `json:"max_branch_resets"`
	AutoAdmitBlockers   bool     `json:"auto_admit_blockers"`
	TransientPatterns   []string `json:"transient_patterns"`
}

func (s supervisorUnblockSettings) summary() string {
	return fmt.Sprintf("poll %ds, max_auto_clears_per_run=%d, stall_minutes=%d, max_branch_resets=%d, auto_admit_blockers=%t",
		s.PollIntervalSeconds, s.MaxAutoClearsPerRun, s.StallMinutes, s.MaxBranchResets, s.AutoAdmitBlockers)
}

// supervisorVaultSettings carries the Vault address and the token file PATH
// (expanded); a token's contents are never read or projected.
type supervisorVaultSettings struct {
	Address                 string `json:"address"`
	TokenFile               string `json:"token_file"`
	RenewIntervalMinutes    int    `json:"renew_interval_minutes"`
	EscalateInteractiveAuth bool   `json:"escalate_interactive_auth"`
}

func (s supervisorVaultSettings) summary() string {
	return fmt.Sprintf("address=%s, token_file=%s, renew_interval_minutes=%d, escalate_interactive_auth=%t",
		s.Address, s.TokenFile, s.RenewIntervalMinutes, s.EscalateInteractiveAuth)
}

type supervisorHostHygieneSettings struct {
	TmpDir        string `json:"tmp_dir"`
	PrunePercent  int    `json:"prune_percent"`
	AlertPercent  int    `json:"alert_percent"`
	MinAgeMinutes int    `json:"min_age_minutes"`
}

func (s supervisorHostHygieneSettings) summary() string {
	return fmt.Sprintf("tmp_dir=%s, prune_percent=%d, alert_percent=%d, min_age_minutes=%d",
		s.TmpDir, s.PrunePercent, s.AlertPercent, s.MinAgeMinutes)
}

type supervisorDevOpsSettings struct {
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

func (s supervisorDevOpsSettings) summary() string {
	return fmt.Sprintf("poll %dm, retention %dd, max_open_beads=%d, cooldown %dh, drain %s",
		s.PollIntervalMinutes, s.RetentionDays, s.MaxOpenBeadsPerRepo, s.CooldownHours, s.DrainMode)
}

// supervisorAlertsSettings and supervisorRenovateSettings are the alerts and
// renovate fields of the `plugins` listing; their dedicated documents keep
// their own v1 layout.
type supervisorAlertsSettings struct {
	PollIntervalSeconds int                             `json:"poll_interval_seconds"`
	LookbackHours       int                             `json:"lookback_hours"`
	DrainMode           string                          `json:"drain_mode"`
	MaxDrainPriority    *int                            `json:"max_drain_priority"`
	Sources             []supervisorAlertSourceDocument `json:"sources"`
}

func (s supervisorAlertsSettings) summary() string {
	return fmt.Sprintf("poll %ds, lookback %dh, drain %s, sources=%d", s.PollIntervalSeconds, s.LookbackHours, s.DrainMode, len(s.Sources))
}

type supervisorRenovateSettings struct {
	PollIntervalMinutes int      `json:"poll_interval_minutes"`
	AutoMergeMajors     bool     `json:"auto_merge_majors"`
	MergeMethod         string   `json:"merge_method"`
	MaxFixAttempts      int      `json:"max_fix_attempts"`
	Authors             []string `json:"authors"`
	Labels              []string `json:"labels"`
}

func (s supervisorRenovateSettings) summary() string {
	return fmt.Sprintf("poll %dm, merge %s, auto_merge_majors=%t, max_fix_attempts=%d, authors=%s",
		s.PollIntervalMinutes, s.MergeMethod, s.AutoMergeMajors, s.MaxFixAttempts, strings.Join(s.Authors, ","))
}

// supervisorDefectsSettings is [supervisor.defects]; durations print as
// configured.
type supervisorDefectsSettings struct {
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

func (s supervisorDefectsSettings) summary() string {
	return fmt.Sprintf("poll %s, drain %s, max_open_defects_per_repo=%d, max_daily_auto_prs_per_repo=%d, storm %d/%s cooldown %s, max_fix_attempts=%d, recurrence_window=%s, inbound_revert_poll=%t",
		s.PollInterval, s.DrainMode, s.MaxOpenDefectsPerRepo, s.MaxDailyAutoPRsPerRepo, s.StormThreshold, s.StormWindow,
		s.StormCooldown, s.MaxFixAttempts, s.RecurrenceWindow, s.InboundRevertPoll)
}

// supervisorSecuritySettings are the effective [supervisor.security] policy.
// They hold no secret: rotation rules and credentials live only in the
// server's --supervisor-config. Its field names match
// security.SupervisorReport (lotan.supervisor.security/v1).
type supervisorSecuritySettings struct {
	PollIntervalMinutes int    `json:"poll_interval_minutes"`
	PollGitHub          bool   `json:"poll_github"`
	MinSeverity         string `json:"min_severity"`
	MaxOpenBeads        int    `json:"max_open_beads"`
	MergeMethod         string `json:"merge_method"`
	AutoRotate          bool   `json:"auto_rotate"`
	AuditEnabled        bool   `json:"audit_enabled"`
	AuditIntervalDays   int    `json:"audit_interval_days"`
}

func (s supervisorSecuritySettings) summary() string {
	return fmt.Sprintf("poll %dm, poll_github=%t, min_severity=%s, max_open_beads=%d, merge %s, audit_enabled=%t, audit_interval_days=%d",
		s.PollIntervalMinutes, s.PollGitHub, s.MinSeverity, s.MaxOpenBeads, s.MergeMethod, s.AuditEnabled, s.AuditIntervalDays)
}

// builtinSupervisorSettings resolves the named built-in plugin's effective
// settings in sc, expanding paths.
func builtinSupervisorSettings(name string, sc supervisorScope) (supervisorSettings, error) {
	s := sc.Config
	switch name {
	case "alerts":
		sources, err := effectiveAlertSources(s.Alerts, sc.RepoRoot)
		if err != nil {
			return nil, err
		}
		return supervisorAlertsSettings{
			PollIntervalSeconds: s.Alerts.PollIntervalSeconds,
			LookbackHours:       s.Alerts.LookbackHours,
			DrainMode:           s.Alerts.DrainMode,
			MaxDrainPriority:    s.Alerts.MaxDrainPriority,
			Sources:             sources,
		}, nil
	case "renovate":
		return supervisorRenovateSettings{
			PollIntervalMinutes: s.Renovate.PollIntervalMinutes,
			AutoMergeMajors:     s.Renovate.AutoMergeMajors,
			MergeMethod:         s.Renovate.MergeMethod,
			MaxFixAttempts:      s.Renovate.MaxFixAttempts,
			Authors:             nonNilStrings(s.Renovate.Authors),
			Labels:              nonNilStrings(s.Renovate.Labels),
		}, nil
	case "security":
		c := s.Security
		// auto_rotate is always false locally: rotation runs only on
		// lotan-server, gated per rule by its own --supervisor-config.
		return supervisorSecuritySettings{
			PollIntervalMinutes: c.PollIntervalMinutes, PollGitHub: c.PollGitHub, MinSeverity: c.MinSeverity,
			MaxOpenBeads: c.MaxOpenBeads, MergeMethod: c.MergeMethod,
			AuditEnabled: c.AuditEnabled, AuditIntervalDays: c.AuditIntervalDays,
		}, nil
	case "closeout":
		c := s.Closeout
		return supervisorCloseoutSettings{c.MaxRebaseRounds, c.MaxFixRounds, c.AutoCloseResearchEpics, c.ReleasePleaseWaitMins}, nil
	case "deploy":
		return supervisorDeploySettings{s.Deploy.RequireApproval, s.Deploy.Persona}, nil
	case "defects":
		d := s.Defects
		return supervisorDefectsSettings{
			d.PollInterval, d.RetentionDays, d.DrainMode, d.MaxDrainPriority, d.MaxOpenDefectsPerRepo,
			d.MaxDailyAutoPRsPerRepo, d.StormWindow, d.StormThreshold, d.StormCooldown, d.MaxFixAttempts,
			d.RecurrenceWindow, d.InboundRevertPoll,
		}, nil
	case "self_release":
		source := sc.RepoRoot
		if s.SelfRelease.SourceRepo != "" {
			expanded, err := expandSupervisorPath("supervisor.self_release.source_repo", s.SelfRelease.SourceRepo)
			if err != nil {
				return nil, err
			}
			source = expanded
		}
		return supervisorSelfReleaseSettings{source, s.SelfRelease.TagPrefix, s.SelfRelease.RequireApproval}, nil
	case "unblock":
		u := s.Unblock
		return supervisorUnblockSettings{
			u.PollIntervalSeconds, u.MaxAutoClearsPerRun, u.StallMinutes, u.MaxBranchResets,
			u.AutoAdmitBlockers, nonNilStrings(u.TransientPatterns),
		}, nil
	case "vault":
		tokenFile := ""
		if s.Vault.TokenFile != "" {
			expanded, err := expandSupervisorPath("supervisor.vault.token_file", s.Vault.TokenFile)
			if err != nil {
				return nil, err
			}
			tokenFile = expanded
		}
		return supervisorVaultSettings{s.Vault.Address, tokenFile, s.Vault.RenewIntervalMinutes, s.Vault.EscalateInteractiveAuth}, nil
	case "host_hygiene":
		tmp, err := expandSupervisorPath("supervisor.host_hygiene.tmp_dir", s.HostHygiene.TmpDir)
		if err != nil {
			return nil, err
		}
		h := s.HostHygiene
		return supervisorHostHygieneSettings{tmp, h.PrunePercent, h.AlertPercent, h.MinAgeMinutes}, nil
	case "devops":
		tokenFile := ""
		if s.DevOps.IngestTokenFile != "" {
			expanded, err := expandSupervisorPath("supervisor.devops.ingest_token_file", s.DevOps.IngestTokenFile)
			if err != nil {
				return nil, err
			}
			tokenFile = expanded
		}
		d := s.DevOps
		return supervisorDevOpsSettings{
			PollIntervalMinutes: d.PollIntervalMinutes,
			RetentionDays:       d.RetentionDays,
			MaxOpenBeadsPerRepo: d.MaxOpenBeadsPerRepo,
			CooldownHours:       d.CooldownHours,
			DrainMode:           d.DrainMode,
			MaxDrainPriority:    d.MaxDrainPriority,
			ParentEpic:          d.ParentEpic,
			CPDMinSamples:       d.CPDMinSamples,
			CPDWindowSize:       d.CPDWindowSize,
			CPDMaxPValue:        d.CPDMaxPValue,
			CPDMinRelativeDelta: d.CPDMinRelativeDelta,
			CPDMinAbsoluteMS:    d.CPDMinAbsoluteMS,
			IngestURL:           d.IngestURL,
			IngestTokenFile:     tokenFile,
			IngestTokenEnv:      d.IngestTokenEnv,
		}, nil
	}
	return nil, fmt.Errorf("unknown built-in supervisor plugin %q", name)
}

func expandSupervisorPath(key, value string) (string, error) {
	expanded, ok := fspath.ExpandUser(value)
	if !ok {
		return "", fmt.Errorf("%s: cannot expand the home directory", key)
	}
	return expanded, nil
}

type supervisorCloseoutDocument struct {
	supervisorPluginHeader
	supervisorCloseoutSettings
}

type supervisorDeployDocument struct {
	supervisorPluginHeader
	supervisorDeploySettings
}

// supervisorDefectsDocument is `supervisor defects --json`
// (lotan.supervisor.defects/v1): the header, the effective settings and, in
// repository scope, the standalone defect store's path (read-only: nothing is
// created).
type supervisorDefectsDocument struct {
	supervisorPluginHeader
	Store string `json:"store"`
	supervisorDefectsSettings
}

type supervisorSelfReleaseDocument struct {
	supervisorPluginHeader
	supervisorSelfReleaseSettings
}

type supervisorUnblockDocument struct {
	supervisorPluginHeader
	supervisorUnblockSettings
}

type supervisorVaultDocument struct {
	supervisorPluginHeader
	supervisorVaultSettings
}

type supervisorHostHygieneDocument struct {
	supervisorPluginHeader
	supervisorHostHygieneSettings
}

type supervisorDevOpsDocument struct {
	supervisorPluginHeader
	StateFile string `json:"state_file"`
	supervisorDevOpsSettings
}

type supervisorSecurityDocument struct {
	supervisorPluginHeader
	supervisorSecuritySettings
}

// runSupervisorBuiltinPlugin implements `supervisor <verb> [--json]` for a
// built-in plugin: its effective settings for a repository (layered) or,
// outside any repository, the user-global ones. It is strictly read-only.
func runSupervisorBuiltinPlugin(d config.SupervisorPluginDescriptor, argv []string, opts options, stdout, stderr io.Writer) int {
	return runSupervisorQuery(d.CLIVerb, argv, opts, stdout, stderr, func(sc supervisorScope) (any, string, error) {
		if d.Name == "alerts" {
			doc, err := newSupervisorAlertsDocument(sc)
			return doc, doc.text(), err
		}
		settings, err := builtinSupervisorSettings(d.Name, sc)
		if err != nil {
			return nil, "", err
		}
		hdr := newSupervisorPluginHeader(d, sc)
		var doc any
		switch v := settings.(type) {
		case supervisorRenovateSettings:
			rd := supervisorRenovateDocument{
				Schema: d.Schema, Scope: sc.Scope, RepoRoot: sc.RepoRoot,
				Enabled: hdr.Enabled, Active: hdr.Active,
				StateFile:           d.StateFile(sc.Home),
				PollIntervalMinutes: v.PollIntervalMinutes, AutoMergeMajors: v.AutoMergeMajors,
				MergeMethod: v.MergeMethod, MaxFixAttempts: v.MaxFixAttempts,
				Authors: v.Authors, Labels: v.Labels,
			}
			return rd, renderSupervisorRenovate(rd), nil
		case supervisorCloseoutSettings:
			doc = supervisorCloseoutDocument{hdr, v}
		case supervisorDeploySettings:
			doc = supervisorDeployDocument{hdr, v}
		case supervisorDefectsSettings:
			store := ""
			if sc.RepoRoot != "" {
				if layout, err := config.ResolveLayout(sc.RepoRoot); err == nil {
					store = config.DefectsStorePath(layout)
				}
			}
			doc = supervisorDefectsDocument{hdr, store, v}
		case supervisorSelfReleaseSettings:
			doc = supervisorSelfReleaseDocument{hdr, v}
		case supervisorUnblockSettings:
			doc = supervisorUnblockDocument{hdr, v}
		case supervisorVaultSettings:
			doc = supervisorVaultDocument{hdr, v}
		case supervisorHostHygieneSettings:
			doc = supervisorHostHygieneDocument{hdr, v}
		case supervisorDevOpsSettings:
			doc = supervisorDevOpsDocument{hdr, d.StateFile(sc.Home), v}
		case supervisorSecuritySettings:
			doc = supervisorSecurityDocument{hdr, v}
		}
		head := d.CLIVerb + ": disabled"
		if hdr.Enabled {
			head = d.CLIVerb + ": enabled (" + settings.summary() + ")"
		}
		return doc, head + "\nskill: " + d.SkillRel, nil
	})
}

// supervisorPluginsSchema names the `supervisor plugins --json` document.
const supervisorPluginsSchema = "lotan.supervisor.plugins/v1"

// supervisorPluginsDocument is the `supervisor plugins --json` document:
// every built-in plugin alphabetically, then every custom plugin
// alphabetically. Field order is key order.
type supervisorPluginsDocument struct {
	Schema   string                  `json:"schema"`
	Scope    string                  `json:"scope"`
	RepoRoot string                  `json:"repo_root"`
	Plugins  []supervisorPluginEntry `json:"plugins"`
}

// supervisorPluginEntry is one plugin with its effective state; config is the
// built-in's effective settings or the custom plugin's freeform table.
type supervisorPluginEntry struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	CLIVerb   string `json:"cli_verb,omitempty"`
	Enabled   bool   `json:"enabled"`
	Active    bool   `json:"active"`
	Skill     string `json:"skill"`
	StateFile string `json:"state_file,omitempty"`
	When      string `json:"when,omitempty"`
	Notes     string `json:"notes,omitempty"`
	// Command and IntervalSeconds are a custom plugin's deterministic hook;
	// both are omitted when unset.
	Command         []string `json:"command,omitempty"`
	IntervalSeconds int      `json:"interval_seconds,omitempty"`
	Config          any      `json:"config"`
}

// runSupervisorPlugins implements `supervisor plugins [--json]`: the unified
// read-only view of every built-in and custom supervisor plugin.
func runSupervisorPlugins(argv []string, opts options, stdout, stderr io.Writer) int {
	return runSupervisorQuery(supervisorPluginsVerb, argv, opts, stdout, stderr, func(sc supervisorScope) (any, string, error) {
		doc, err := newSupervisorPluginsDocument(sc)
		return doc, doc.text(), err
	})
}

func newSupervisorPluginsDocument(sc supervisorScope) (supervisorPluginsDocument, error) {
	doc := supervisorPluginsDocument{
		Schema:   supervisorPluginsSchema,
		Scope:    sc.Scope,
		RepoRoot: sc.RepoRoot,
		Plugins:  []supervisorPluginEntry{},
	}
	for _, d := range config.BuiltinSupervisorPlugins() {
		settings, err := builtinSupervisorSettings(d.Name, sc)
		if err != nil {
			return supervisorPluginsDocument{}, err
		}
		entry := supervisorPluginEntry{
			Name:    d.Name,
			Kind:    "builtin",
			CLIVerb: d.CLIVerb,
			Enabled: d.Enabled(sc.Config),
			Active:  d.Active(sc.Config),
			Skill:   d.SkillRel,
			Config:  settings,
		}
		if d.StateFile != nil {
			entry.StateFile = d.StateFile(sc.Home)
		}
		doc.Plugins = append(doc.Plugins, entry)
	}
	names := make([]string, 0, len(sc.Config.Plugins))
	for name := range sc.Config.Plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := sc.Config.Plugins[name]
		skill := p.Skill
		if skill != "" {
			expanded, err := expandSupervisorPath("supervisor.plugins."+name+".skill", skill)
			if err != nil {
				return supervisorPluginsDocument{}, err
			}
			skill = expanded
			if !filepath.IsAbs(skill) && sc.Scope == "repo" {
				skill = filepath.Join(sc.RepoRoot, skill)
			}
		}
		pluginConfig := p.Config
		if pluginConfig == nil {
			pluginConfig = map[string]any{}
		}
		doc.Plugins = append(doc.Plugins, supervisorPluginEntry{
			Name:            name,
			Kind:            "custom",
			Enabled:         p.Enabled,
			Active:          p.Enabled && skill != "",
			Skill:           skill,
			When:            p.When,
			Notes:           p.Notes,
			Command:         nonNilStrings(p.Command),
			IntervalSeconds: p.IntervalSeconds,
			Config:          pluginConfig,
		})
	}
	return doc, nil
}

// text renders one line per plugin.
func (d supervisorPluginsDocument) text() string {
	var b strings.Builder
	for _, p := range d.Plugins {
		state, active := "disabled", "inactive"
		if p.Enabled {
			state = "enabled"
		}
		if p.Active {
			active = "active"
		}
		fmt.Fprintf(&b, "%s [%s]: %s (%s) skill=%s\n", p.Name, p.Kind, state, active, p.Skill)
	}
	return b.String()
}

// supervisorRenovateDocument is the `supervisor renovate --json` payload; field
// order is key order. active is what the supervisor gates the Renovate skill on.
type supervisorRenovateDocument struct {
	Schema              string   `json:"schema"`
	Scope               string   `json:"scope"`
	RepoRoot            string   `json:"repo_root"`
	Enabled             bool     `json:"enabled"`
	Active              bool     `json:"active"`
	StateFile           string   `json:"state_file"`
	PollIntervalMinutes int      `json:"poll_interval_minutes"`
	AutoMergeMajors     bool     `json:"auto_merge_majors"`
	MergeMethod         string   `json:"merge_method"`
	MaxFixAttempts      int      `json:"max_fix_attempts"`
	Authors             []string `json:"authors"`
	Labels              []string `json:"labels"`
}

// renderSupervisorRenovate is the compact text form of the document.
func renderSupervisorRenovate(d supervisorRenovateDocument) string {
	head := "renovate: disabled"
	if d.Active {
		head = fmt.Sprintf("renovate: enabled (poll %dm, merge %s, auto_merge_majors=%t, max_fix_attempts=%d, authors=%s)",
			d.PollIntervalMinutes, d.MergeMethod, d.AutoMergeMajors, d.MaxFixAttempts, strings.Join(d.Authors, ","))
	}
	return head + "\nstate: " + d.StateFile
}

func runSupervisorHeartbeat(argv []string, opts options, stdout, stderr io.Writer) int {
	var id, statusText, machine, terminalID, clientID string
	var offline bool
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorHeartbeatVerb)
	fs.StringVar(&id, "id", "", "stable supervisor id (default: $LOTAN_SUPERVISOR_ID, else <host> or <host>:<terminal>)")
	fs.StringVar(&statusText, "status", "", "short status summary (at most 256 bytes)")
	fs.StringVar(&machine, "machine", defaultSupervisorMachine, "terminal machine name")
	fs.StringVar(&terminalID, "terminal", "", "terminal id (default: $HC_TERMINAL_ID, $HERDR_PANE_ID, $ZELLIJ_PANE_ID or $TMUX_PANE)")
	fs.StringVar(&clientID, "client-id", "", "hub client id hosting the terminal (default: local repo client)")
	fs.BoolVar(&offline, "offline", false, "deregister this supervisor from the hub and the local registry")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}

	home, err := os.UserHomeDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	server, err := config.LoadServer(home)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	pane := detectSupervisorPane(terminalID, os.Getenv)
	terminalID = pane.terminalID
	if id == "" {
		// A pane `supervisor start` launched carries the id its registry entry
		// was seeded under, so its heartbeats refresh that entry.
		switch env := os.Getenv(supervisor.EnvSupervisorID); {
		case env != "":
			id = env
		case terminalID != "":
			id = host + ":" + terminalID
		default:
			id = host
		}
	}
	if machine == "" {
		machine = defaultSupervisorMachine
	}
	// The same-host registry is kept whether or not a hub is configured, so a
	// hub-less host's live supervisor is still discoverable for direct briefs.
	syncSupervisorRegistry(home, supervisor.Entry{
		SupervisorID:    id,
		Host:            host,
		TerminalID:      terminalID,
		TerminalMachine: machine,
		MuxBackend:      string(pane.backend),
		Session:         pane.session,
	}, offline, stderr)
	if !server.Enabled {
		return exitOK // [server] enabled = false: there is no hub to report to
	}
	inRuntime := isSupervisorRuntime()
	token, err := resolveSupervisorHubToken(server, inRuntime, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	if !offline && clientID == "" && terminalID != "" {
		clientID = resolveLocalHubClientID(opts, host)
	}

	baseURL, err := supervisorHubURL(server.Address)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	hub := hubHTTP{
		// Proxy- and corporate-CA-aware; redirects are never followed so the
		// bearer token cannot travel to another host.
		client:  netutil.NewHTTPClient(supervisorHTTPTimeout, true),
		baseURL: baseURL,
		token:   token,
		actor:   supervisorDeclaredActor(stderr, inRuntime, id),
	}
	if offline {
		return sendSupervisorOffline(hub, id, stderr)
	}
	hb := &hubpb.SupervisorHeartbeat{
		SupervisorId:     id,
		Host:             host,
		StatusText:       statusText,
		TerminalClientId: clientID,
		TerminalMachine:  machine,
		TerminalId:       terminalID,
	}
	return sendSupervisorHeartbeat(hub, hb, opts.json, stdout, stderr)
}

// supervisorPane is the terminal a supervisor heartbeat reports from.
type supervisorPane struct {
	terminalID string
	backend    multiplexer.Backend // "" when the terminal's multiplexer is unknown
	session    string
}

// detectSupervisorPane resolves the supervisor's terminal and multiplexer
// from the flag value, else the first marker the environment carries:
// $HC_TERMINAL_ID (herdr-core), $HERDR_PANE_ID (herdr), $ZELLIJ_PANE_ID with
// $ZELLIJ_SESSION_NAME (zellij) or $TMUX_PANE (tmux). A flag terminal that is
// not the ambient pane has no known multiplexer.
func detectSupervisorPane(flag string, getenv func(string) string) supervisorPane {
	zellijPane := getenv("ZELLIJ_PANE_ID")
	if zellijPane != "" && !strings.HasPrefix(zellijPane, zellij.TerminalPanePrefix) {
		zellijPane = zellij.TerminalPanePrefix + zellijPane
	}
	candidates := []supervisorPane{
		{terminalID: getenv(herdrcore.EnvTerminalID), backend: multiplexer.BackendHerdrCore},
		{terminalID: getenv("HERDR_PANE_ID"), backend: multiplexer.BackendHerdr},
		{terminalID: zellijPane, backend: multiplexer.BackendZellij, session: getenv("ZELLIJ_SESSION_NAME")},
		{terminalID: getenv("TMUX_PANE"), backend: multiplexer.BackendTmux},
	}
	for _, c := range candidates {
		if c.terminalID == "" {
			continue
		}
		if flag == "" || flag == c.terminalID {
			return c
		}
	}
	return supervisorPane{terminalID: flag}
}

// syncSupervisorRegistry records e in (or, offline, removes it from) the local
// same-host registry and, on herdr-core, stamps (or clears) the pane's
// lotan.supervisor label that opts it in to direct briefs. Both are best
// effort: a failure is a stderr warning and never fails the heartbeat.
func syncSupervisorRegistry(home string, e supervisor.Entry, offline bool, stderr io.Writer) {
	now := time.Now()
	var err error
	if offline {
		err = supervisor.RemoveRegistry(home, e.SupervisorID, now)
	} else {
		err = supervisor.UpsertRegistry(home, e, now)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: warning: local supervisor registry: %v\n", config.Program, err)
	}
	if e.MuxBackend != string(multiplexer.BackendHerdrCore) || e.TerminalID == "" {
		return
	}
	label := e.SupervisorID
	if offline {
		label = ""
	}
	hc := herdrcore.NewCLI(herdrCoreRunner, zellij.EnvironMap(), 0, nil)
	if err := hc.SetSupervisorLabel(e.TerminalID, label); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: warning: herdr-core supervisor label: %v\n", config.Program, err)
	}
}

// supervisorAlertsSchema versions the `supervisor alerts --json` document.
const supervisorAlertsSchema = "lotan.supervisor.alerts/v1"

// supervisorAlertsDocument is the `supervisor alerts --json` document; field
// order is key order. Slices and maps are never nil.
type supervisorAlertsDocument struct {
	Schema              string                          `json:"schema"`
	Scope               string                          `json:"scope"`
	RepoRoot            string                          `json:"repo_root"`
	Enabled             bool                            `json:"enabled"`
	Active              bool                            `json:"active"`
	StateFile           string                          `json:"state_file"`
	PollIntervalSeconds int                             `json:"poll_interval_seconds"`
	LookbackHours       int                             `json:"lookback_hours"`
	DrainMode           string                          `json:"drain_mode"`
	MaxDrainPriority    *int                            `json:"max_drain_priority"`
	Sources             []supervisorAlertSourceDocument `json:"sources"`
}

// supervisorAlertSourceDocument is one source with its effective values:
// target_repo, drain_mode, max_drain_priority and channel_repos are resolved.
type supervisorAlertSourceDocument struct {
	Name             string                   `json:"name"`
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

// alertSourceOIDCDocument is the non-secret projection of a source's
// [supervisor.alerts.sources.<name>.oidc] table, shared by the supervisor and
// config documents. Env fields carry variable NAMES only; values are never
// resolved by read-only commands. Scopes is never null.
type alertSourceOIDCDocument struct {
	Issuer          string   `json:"issuer,omitempty"`
	TokenURL        string   `json:"token_url,omitempty"`
	ClientIDEnv     string   `json:"client_id_env"`
	ClientSecretEnv string   `json:"client_secret_env"`
	TokenAuthMethod string   `json:"token_auth_method"`
	Scopes          []string `json:"scopes"`
	Audience        string   `json:"audience,omitempty"`
}

// projectAlertSourceOIDC projects an OIDC table, or nil when the source has none.
func projectAlertSourceOIDC(o *config.AlertSourceOIDC) *alertSourceOIDCDocument {
	if o == nil {
		return nil
	}
	return &alertSourceOIDCDocument{
		Issuer:          o.Issuer,
		TokenURL:        o.TokenURL,
		ClientIDEnv:     o.ClientIDEnv,
		ClientSecretEnv: o.ClientSecretEnv,
		TokenAuthMethod: o.TokenAuthMethod,
		Scopes:          nonNilStrings([]string(o.Scopes)),
		Audience:        o.Audience,
	}
}

// supervisorInRepoScope reports whether the invocation names or sits in
// a repository: an explicit repo or config (flag or environment), or a git
// work tree (through the runGit seam). An ambiguous git failure also selects
// the repo scope, so the layered load reports it rather than the user scope
// hiding it.
func supervisorInRepoScope(opts options) bool {
	if opts.repo != "" || opts.config != "" || os.Getenv(repoEnv) != "" || os.Getenv(config.ConfigPathEnv) != "" {
		return true
	}
	lastGitFailure = nil
	if out, ok := runGit("rev-parse", "--show-toplevel"); ok {
		return strings.TrimSpace(out) != ""
	}
	return lastGitFailure != nil
}

func newSupervisorAlertsDocument(sc supervisorScope) (supervisorAlertsDocument, error) {
	alerts := sc.Config.Alerts
	doc := supervisorAlertsDocument{
		Schema:              supervisorAlertsSchema,
		Scope:               sc.Scope,
		RepoRoot:            sc.RepoRoot,
		Enabled:             alerts.Enabled,
		StateFile:           config.SupervisorAlertsStatePath(sc.Home),
		PollIntervalSeconds: alerts.PollIntervalSeconds,
		LookbackHours:       alerts.LookbackHours,
		DrainMode:           alerts.DrainMode,
		MaxDrainPriority:    alerts.MaxDrainPriority,
	}
	sources, err := effectiveAlertSources(alerts, sc.RepoRoot)
	if err != nil {
		return supervisorAlertsDocument{}, err
	}
	doc.Sources = sources
	for _, src := range sources {
		doc.Active = doc.Active || (alerts.Enabled && src.Enabled)
	}
	return doc, nil
}

// effectiveAlertSources resolves every source, alphabetically; never nil.
func effectiveAlertSources(alerts config.SupervisorAlerts, repoRoot string) ([]supervisorAlertSourceDocument, error) {
	sources := []supervisorAlertSourceDocument{}
	names := make([]string, 0, len(alerts.Sources))
	for name := range alerts.Sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		src, err := effectiveAlertSource(name, alerts, repoRoot)
		if err != nil {
			return nil, err
		}
		sources = append(sources, src)
	}
	return sources, nil
}

// effectiveAlertSource resolves one source against the top-level policy and
// the repository: an empty target_repo inherits repoRoot, an empty drain_mode
// or nil max_drain_priority inherits the top level, and every path is
// expanded.
func effectiveAlertSource(name string, alerts config.SupervisorAlerts, repoRoot string) (supervisorAlertSourceDocument, error) {
	src := alerts.Sources[name]
	target := repoRoot
	if src.TargetRepo != "" {
		expanded, err := expandAlertPath(name, "target_repo", src.TargetRepo)
		if err != nil {
			return supervisorAlertSourceDocument{}, err
		}
		target = expanded
	}
	channelRepos := make(map[string]string, len(src.ChannelRepos))
	for glob, repo := range src.ChannelRepos {
		expanded, err := expandAlertPath(name, "channel_repos", repo)
		if err != nil {
			return supervisorAlertSourceDocument{}, err
		}
		channelRepos[glob] = expanded
	}
	drainMode := alerts.DrainMode
	if src.DrainMode != "" {
		drainMode = src.DrainMode
	}
	maxPriority := alerts.MaxDrainPriority
	if src.MaxDrainPriority != nil {
		maxPriority = src.MaxDrainPriority
	}
	return supervisorAlertSourceDocument{
		Name:             name,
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
		TargetRepo:       target,
		ChannelRepos:     channelRepos,
		DrainMode:        drainMode,
		MaxDrainPriority: maxPriority,
		ParentEpic:       src.ParentEpic,
	}, nil
}

func expandAlertPath(source, key, value string) (string, error) {
	expanded, ok := fspath.ExpandUser(value)
	if !ok {
		return "", fmt.Errorf("supervisor.alerts.sources.%s.%s: cannot expand the home directory", source, key)
	}
	return expanded, nil
}

// text renders the document compactly for a human.
func (d supervisorAlertsDocument) text() string {
	var b strings.Builder
	active := 0
	for _, s := range d.Sources {
		if s.Enabled {
			active++
		}
	}
	switch {
	case !d.Enabled:
		b.WriteString("alerts: disabled\n")
	case !d.Active:
		b.WriteString("alerts: enabled (no active sources)\n")
	default:
		fmt.Fprintf(&b, "alerts: enabled (%d active source(s), poll %ds, lookback %dh, drain %s)\n",
			active, d.PollIntervalSeconds, d.LookbackHours, d.DrainMode)
		for _, s := range d.Sources {
			state := "disabled"
			if s.Enabled {
				state = "enabled"
			}
			fmt.Fprintf(&b, "- %s [%s/%s]: %s target=%s patterns=%s\n",
				s.Name, s.Provider, s.Transport, state, s.TargetRepo, strings.Join(s.ChannelPatterns, ","))
		}
	}
	fmt.Fprintf(&b, "state: %s\n", d.StateFile)
	return b.String()
}

// Hub URL override for the supervisor.
const hubURLEnv = "LOTAN_HUB"

// supervisorHubURL is the hub base URL the supervisor reports to: LOTAN_HUB, an http(s) URL such as http://host:7420, when set;
// otherwise http://<[server] address>.
func supervisorHubURL(address string) (string, error) {
	raw := os.Getenv(hubURLEnv)
	if raw == "" {
		return "http://" + address, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s=%q is not an http(s)://host[:port] hub URL", hubURLEnv, raw)
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// hubHTTP is the hub's JSON API as the supervisor command calls it.
type hubHTTP struct {
	client  *http.Client
	baseURL string
	token   string
	actor   string
}

// do sends req with the bearer token, when there is one.
func (h hubHTTP) do(req *http.Request) (*http.Response, error) {
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if h.actor != "" {
		req.Header.Set(hubserver.HeaderLotanActor, h.actor)
	}
	return h.client.Do(req)
}

func resolveLocalHubClientID(opts options, host string) string {
	cfg, err := buildConfig(opts)
	if err != nil {
		return ""
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return ""
	}
	return hubserver.ClientID(hubclient.MachineID(), host, layout.RepoKey, cfg.StateDir)
}

func sendSupervisorOffline(hub hubHTTP, id string, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), supervisorHTTPTimeout)
	defer cancel()
	if err := hubSupervisorOffline(ctx, hub, id); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	return exitOK
}

// hubSupervisorOffline deregisters id from the hub; an id the hub does not
// know is already offline.
func hubSupervisorOffline(ctx context.Context, hub hubHTTP, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, hub.baseURL+"/api/v1/supervisors/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	resp, err := hub.do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("hub returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func sendSupervisorHeartbeat(hub hubHTTP, hb *hubpb.SupervisorHeartbeat, asJSON bool, stdout, stderr io.Writer) int {
	payload, err := protojson.Marshal(hb)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hub.baseURL+"/api/v1/supervisors/heartbeat", bytes.NewReader(payload))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hub.do(req)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: %v\n", config.Program, err)
		return exitError
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor heartbeat: hub returned %d: %s\n", config.Program, resp.StatusCode, strings.TrimSpace(string(body)))
		return exitError
	}
	if asJSON {
		if _, err := fmt.Fprintf(stdout, "%s\n", bytes.TrimSpace(body)); err != nil {
			return exitUsage
		}
	}
	return exitOK
}

func supervisorUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s supervisor start [--id ID] [--new] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor stop [--id ID | --all] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor status [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor run [--id ID]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor attach [--id ID]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor approve|reject [--id ID] [--note TEXT] [--json] APPROVAL_ID\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor answer --client CLIENT_ID [--run RUN] --question-id QID --answer TEXT\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor escalation list|record|update|resolve|park|unpark [--json] (see `%s supervisor escalation --help`)\n", config.Program, config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor triage extend [--json] ID\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor question escalate [--reason TEXT] [--json] QUESTION_ID\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor heartbeat [--id ID] [--status TEXT] [--machine MACHINE] [--terminal ID] [--client-id ID] [--offline]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor plugins [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor alerts|renovate|closeout|deploy|defects|devops|security|self-release|unblock|vault|host-hygiene [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s supervisor self-release run [--json]\n", config.Program); err != nil {
		return
	}
	for _, line := range supervisorServerActionUsage {
		if _, err := fmt.Fprintf(w, "       %s supervisor %s\n", config.Program, line); err != nil {
			return
		}
	}
	if _, err := fmt.Fprintln(w); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "start     launches the local-only [supervisor] command in an interactive multiplexer pane; one per host unless --new."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "stop      closes the supervisor pane(s) and clears them from the registry."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "status    lists this host's supervisors and whether each pane is alive."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "run       runs the managed supervisor: the harness, the deterministic loops and the local attach socket; SIGINT/SIGTERM stops it and deregisters."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "attach    opens a terminal UI on a running supervisor's local attach socket, or focuses a live interactive supervisor pane."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "approve, reject  decide a pending approval on a running supervisor's attach socket."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "answer    relays a human answer to a remote client's pending question through the Hub."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "heartbeat publishes a supervisor liveness heartbeat to the lotan-server hub and the local same-host registry, or deregisters with --offline."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "plugins   lists every built-in and custom local-only supervisor plugin with its effective state (repo scope inside a repository, user scope outside)."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "alerts, renovate, closeout, deploy, defects, devops, security, self-release, unblock, vault, host-hygiene"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "          print that built-in plugin's effective local-only [supervisor.<name>] configuration (same scoping); all are read-only."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "bead, pr, deploy run, release-train, branch reset, audit  server-backed actions: each calls lotan-server's supervisor action API ([server] must be enabled; --hub-repo names the hub repository), prints a summary or, with --json, the hub's reply, and exits 1 with the hub's reason when it refuses."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "self-release run  runs the deterministic self-release flow once (RELEASE_HOLD check, tag, install, re-exec check); exits 2 on any failure."); err != nil {
		return
	}
}

// The interactive supervisor lifecycle verbs (internal/supervisor's Start,
// Stop, Status and Attach).
const (
	supervisorStartVerb  = "start"
	supervisorStopVerb   = "stop"
	supervisorStatusVerb = "status"

	// supervisorControlSchema versions the `supervisor start|stop --json` documents.
	supervisorControlSchema = "lotan.supervisor.control/v1"
	// supervisorStatusSchema versions the `supervisor status --json` document.
	supervisorStatusSchema = "lotan.supervisor.status/v1"
)

// supervisorStartDocument is `supervisor start --json`.
type supervisorStartDocument struct {
	Schema string `json:"schema"`
	Verb   string `json:"verb"`
	supervisor.StartResult
}

// supervisorStopDocument is `supervisor stop --json`; stopped is [] when
// nothing ran.
type supervisorStopDocument struct {
	Schema   string                   `json:"schema"`
	Verb     string                   `json:"verb"`
	Action   string                   `json:"action"`
	Stopped  []supervisor.StatusEntry `json:"stopped"`
	Warnings []string                 `json:"warnings"`
}

// supervisorStatusDocument is `supervisor status --json`.
type supervisorStatusDocument struct {
	Schema        string                   `json:"schema"`
	HubCredential string                   `json:"hub_credential"`
	Supervisors   []supervisor.StatusEntry `json:"supervisors"`
	Warnings      []string                 `json:"warnings"`
}

// supervisorLifecycleOptions resolves what the lifecycle needs: the
// [supervisor] launch keys and [multiplexer] backend from the layered config
// inside a repository (user-global outside one), the user-global [server],
// the global --multiplexer and --session, and the real multiplexer clients.
func supervisorLifecycleOptions(opts options) (supervisor.Options, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return supervisor.Options{}, err
	}
	cfg := config.Config{Multiplexer: config.DefaultMultiplexer()}
	if supervisorInRepoScope(opts) {
		// resolveConfig: starting a pane creates nothing in the repository.
		// The user-layout migration runs first (best effort,
		// idempotent), as for the conductor commands.
		migrateUserLayoutQuietly(opts)
		if cfg, err = resolveConfig(opts); err != nil {
			return supervisor.Options{}, err
		}
	} else {
		if cfg.Supervisor, err = config.LoadSupervisor(home); err != nil {
			return supervisor.Options{}, err
		}
		if cfg.Multiplexer, err = config.LoadMultiplexer(home); err != nil {
			return supervisor.Options{}, err
		}
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return supervisor.Options{}, err
	}
	return supervisor.Options{
		Home:          home,
		Supervisor:    cfg.Supervisor,
		Server:        server,
		HubTokenFile:  supervisorHubTokenFile(server, isSupervisorRuntime()),
		MuxFlag:       opts.multiplexer,
		MuxConfigured: cfg.Multiplexer.Backend,
		Session:       opts.session,
		Client: func(backend multiplexer.Backend, session string) (multiplexer.Client, error) {
			return newMultiplexer(cfg, backend, session, nil)
		},
		HubOffline: func(ctx context.Context, id string) error {
			inRuntime := isSupervisorRuntime()
			token, err := resolveSupervisorHubToken(server, inRuntime, nil)
			if err != nil {
				return err
			}
			baseURL, err := supervisorHubURL(server.Address)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, supervisorHTTPTimeout)
			defer cancel()
			hub := hubHTTP{
				client:  netutil.NewHTTPClient(supervisorHTTPTimeout, true),
				baseURL: baseURL,
				token:   token,
				actor:   supervisorDeclaredActor(os.Stderr, inRuntime, id),
			}
			return hubSupervisorOffline(ctx, hub, id)
		},
	}, nil
}

// supervisorFailure reports a lifecycle error, exit 2.
func supervisorFailure(stderr io.Writer, verb string, err error) int {
	scrubbedPrintf(stderr, "%s: supervisor %s: %v\n", config.Program, verb, err)
	return exitError
}

func runSupervisorStart(argv []string, opts options, stdout, stderr io.Writer) int {
	var req supervisor.StartRequest
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStartVerb)
	fs.StringVar(&req.ID, "id", "", "supervisor id (default: [supervisor] id, else the host name)")
	fs.BoolVar(&req.New, "new", false, "start another supervisor even when one is live")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStartVerb, err)
	}
	res, err := supervisor.Start(context.Background(), o, req)
	if err != nil {
		return supervisorFailure(stderr, supervisorStartVerb, err)
	}
	doc := supervisorStartDocument{Schema: supervisorControlSchema, Verb: supervisorStartVerb, StartResult: res}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStartText(res)), asJSON)
	return exitOK
}

func supervisorStartText(res supervisor.StartResult) string {
	var b strings.Builder
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for _, id := range res.Pruned {
		fmt.Fprintf(&b, "pruned dead supervisor %s\n", id)
	}
	fmt.Fprintf(&b, "supervisor %s: %s (%s %s)", res.SupervisorID, strings.ReplaceAll(res.Action, "_", " "), res.MuxBackend, res.TerminalID)
	return b.String()
}

func runSupervisorStop(argv []string, opts options, stdout, stderr io.Writer) int {
	var req supervisor.StopRequest
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStopVerb)
	fs.StringVar(&req.ID, "id", "", "the supervisor to stop")
	fs.BoolVar(&req.All, "all", false, "stop every supervisor on this host")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	if req.ID != "" && req.All {
		return refuseUsage(stderr, "supervisor stop takes --id or --all, not both", supervisorUsage)
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStopVerb, err)
	}
	res, err := supervisor.Stop(context.Background(), o, req)
	doc := newSupervisorStopDocument(res)
	if err != nil {
		if len(res.Stopped) > 0 {
			emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStopText(res)), asJSON)
		}
		return supervisorFailure(stderr, supervisorStopVerb, err)
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStopText(res)), asJSON)
	return exitOK
}

func newSupervisorStopDocument(res supervisor.StopResult) supervisorStopDocument {
	stopped := res.Stopped
	if stopped == nil {
		stopped = []supervisor.StatusEntry{}
	}
	return supervisorStopDocument{
		Schema: supervisorControlSchema, Verb: supervisorStopVerb, Action: res.Action,
		Stopped: stopped, Warnings: nonNilStrings(res.Warnings),
	}
}

func supervisorStopText(res supervisor.StopResult) string {
	var b strings.Builder
	for _, w := range res.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if len(res.Stopped) == 0 {
		b.WriteString("supervisor: already stopped")
	}
	for _, s := range res.Stopped {
		fmt.Fprintf(&b, "supervisor %s: stopped (%s %s)\n", s.SupervisorID, s.MuxBackend, s.TerminalID)
	}
	return b.String()
}

func runSupervisorStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorStatusVerb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return supervisorFailure(stderr, supervisorStatusVerb, err)
	}
	res, err := supervisor.Status(context.Background(), o)
	if err != nil {
		return supervisorFailure(stderr, supervisorStatusVerb, err)
	}
	cred := supervisorHubCredential(o.Server)
	warnings := nonNilStrings(res.Warnings)
	if o.Server.Enabled && cred == hubCredentialAdminFallback {
		warnings = append(warnings, supervisorAdminFallbackWarning)
	}
	doc := supervisorStatusDocument{
		Schema:        supervisorStatusSchema,
		HubCredential: cred,
		Supervisors:   res.Supervisors,
		Warnings:      warnings,
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(supervisorStatusText(doc)), asJSON)
	return exitOK
}

func supervisorStatusText(doc supervisorStatusDocument) string {
	var b strings.Builder
	for _, w := range doc.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if len(doc.Supervisors) == 0 {
		b.WriteString("no supervisor is running on this host")
	}
	for _, s := range doc.Supervisors {
		state := "pane alive"
		switch {
		case s.Error != "":
			state = "pane unverified: " + s.Error
		case !s.PaneAlive:
			state = "pane gone"
		}
		fmt.Fprintf(&b, "%s  %s %s  %s\n", s.SupervisorID, s.MuxBackend, s.TerminalID, state)
	}
	return b.String()
}

// tryAttachSupervisorPane focuses a live interactive multiplexer supervisor
// pane when no `supervisor run` attach socket is listening. It returns
// handled=false when no live pane exists (ErrNotRunning) so the caller can
// report that neither runtime nor pane is running.
func tryAttachSupervisorPane(opts options, id string, stdout, stderr io.Writer) (bool, int) {
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return true, supervisorFailure(stderr, supervisorAttachVerb, err)
	}
	res, err := supervisor.Attach(context.Background(), o, supervisor.AttachRequest{ID: id})
	if err != nil {
		if errors.Is(err, supervisor.ErrNotRunning) {
			return false, 0
		}
		return true, supervisorFailure(stderr, supervisorAttachVerb, err)
	}
	if res.Focused {
		scrubbedPrintf(stdout, "focused supervisor %s (%s %s)\n", res.SupervisorID, res.MuxBackend, res.TerminalID)
	} else {
		scrubbedPrintf(stdout, "supervisor %s is live in %s terminal %s; %s has no focus verb, open it from the multiplexer\n",
			res.SupervisorID, res.MuxBackend, res.TerminalID, res.MuxBackend)
	}
	return true, exitOK
}
