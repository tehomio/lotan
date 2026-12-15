// Workstation and enterprise tables: the worker environment policy and OS
// sandbox, the repository mode, corporate git hygiene, the forge and its
// review loop, external trackers and notifications — and the trust boundary
// that keeps a committed .agents/scheduler.toml from setting any table that
// could weaken the workstation, redirect a credential or lift a local cap.
//
// These are schemas only: Load decodes, defaults and validates them, and the
// packages that act on them read the resolved values.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// EnvPolicy is [worker.env_policy] (local-only): which ambient environment a
// worker child inherits. "scrub" (default) keeps only a safe baseline plus
// Allow; "inherit" keeps everything. Deny always wins over Allow. Patterns
// are an environment variable name or a NAME_PREFIX* prefix.
type EnvPolicy struct {
	Mode  string     `toml:"mode"`
	Allow StringList `toml:"allow"`
	Deny  StringList `toml:"deny"`
}

// Worker environment policy modes.
const (
	EnvPolicyScrub   = "scrub"
	EnvPolicyInherit = "inherit"
)

// DefaultEnvPolicy returns the built-in [worker.env_policy] defaults.
func DefaultEnvPolicy() EnvPolicy {
	return EnvPolicy{Mode: EnvPolicyScrub, Allow: []string{}, Deny: []string{}}
}

// Sandbox is [worker.sandbox] (local-only): the OS sandbox a worker's agent
// runs under. Backend "none" (default) runs it unwrapped.
type Sandbox struct {
	Backend string `toml:"backend"`
	Network string `toml:"network"`
	// Proxy is the upstream http(s) proxy network = "proxy-only" relays to; it may carry
	// userinfo, so it is never echoed in an error or in `shachar config`.
	Proxy        string     `toml:"proxy"`
	ExtraROPaths StringList `toml:"extra_ro_paths"`
	ExtraRWPaths StringList `toml:"extra_rw_paths"`
	// AllowCredentialPaths are absolute or ~/ paths re-exposed read-only inside the sandbox
	// despite the default credential masks.
	AllowCredentialPaths StringList `toml:"allow_credential_paths"`
	Command              StringList `toml:"command"`
}

// DefaultSandbox returns the built-in [worker.sandbox] defaults.
func DefaultSandbox() Sandbox {
	return Sandbox{Backend: "none", Network: "full", Proxy: "", ExtraROPaths: []string{}, ExtraRWPaths: []string{}, AllowCredentialPaths: []string{}, Command: []string{}}
}

// RepoConfig is [repo]: whether Shachar's assets live in the checkout
// ("committed"), outside it ("stealth"), or are detected ("auto", default).
type RepoConfig struct {
	Mode string `toml:"mode"`
}

// DefaultRepoConfig returns the built-in [repo] defaults.
func DefaultRepoConfig() RepoConfig { return RepoConfig{Mode: "auto"} }

// GitPolicy is [git]: the corporate git hygiene workers follow.
type GitPolicy struct {
	MergeStrategy   string `toml:"merge_strategy"`
	CommitSigning   string `toml:"commit_signing"`
	Signoff         bool   `toml:"signoff"`
	CoAuthoredBy    string `toml:"co_authored_by"`
	PRTitleTemplate string `toml:"pr_title_template"`
}

// DefaultGitPolicy returns the built-in [git] defaults.
func DefaultGitPolicy() GitPolicy {
	return GitPolicy{MergeStrategy: "squash", CommitSigning: "auto", CoAuthoredBy: "omit"}
}

// ReviewLoopConfig is [forge.review_loop]: how review feedback on an open PR
// is fed back to the run.
type ReviewLoopConfig struct {
	Mode                     string     `toml:"mode"`
	MaxRounds                int        `toml:"max_rounds"`
	IgnoreAuthors            StringList `toml:"ignore_authors"`
	RequireReviewerAllowlist StringList `toml:"require_reviewer_allowlist"`
}

// ForgeConfig is [forge]: which code forge hosts the repository. TokenEnv is
// local-only: it names the variable the forge token is read from.
type ForgeConfig struct {
	Type       string           `toml:"type"`
	Host       string           `toml:"host"`
	TokenEnv   string           `toml:"token_env"`
	ReviewLoop ReviewLoopConfig `toml:"review_loop"`
}

// DefaultForge returns the built-in [forge] defaults.
func DefaultForge() ForgeConfig {
	return ForgeConfig{Type: "github", ReviewLoop: ReviewLoopConfig{
		Mode: "auto", MaxRounds: 3, IgnoreAuthors: []string{}, RequireReviewerAllowlist: []string{},
	}}
}

// TrackerExternal is [tracker.external] (local-only): an external issue
// tracker tickets are imported from. The commands run on the operator's
// machine, so a committed layer may not name them.
type TrackerExternal struct {
	Adapter      string     `toml:"adapter"`
	FetchCommand StringList `toml:"fetch_command"`
	SyncCommand  StringList `toml:"sync_command"`
}

// DefaultTrackerExternal returns the built-in [tracker.external] defaults.
func DefaultTrackerExternal() TrackerExternal {
	return TrackerExternal{Adapter: "none", FetchCommand: []string{}, SyncCommand: []string{}}
}

// Notifications is [notifications] (local-only): where the operator is told
// that a run needs them. WebhookURL is a secret and is never printed.
type Notifications struct {
	Events        StringList `toml:"events"`
	Desktop       bool       `toml:"desktop"`
	WebhookURL    string     `toml:"webhook_url"`
	WebhookURLEnv string     `toml:"webhook_url_env"`
	WebhookFormat string     `toml:"webhook_format"`
	Command       StringList `toml:"command"`
}

// NotificationEvents are the event kinds [notifications] events may list.
var NotificationEvents = []string{"ask", "pr_ready", "parked", "budget_warn", "budget_exceeded"}

// DefaultNotifications returns the built-in [notifications] defaults: every
// event selected, no channel configured.
func DefaultNotifications() Notifications {
	return Notifications{Events: slices.Clone(NotificationEvents), WebhookFormat: "json", Command: []string{}}
}

// localOnlyTables are the tables a committed layer may not define any key
// below; localOnlyKeys are single keys it may not define. Each decides what a
// worker can reach, which credential is read, where data is sent, or how much
// may be spent — a per-workstation decision one merged line must not make for
// every operator who pulls it.
var (
	localOnlyTables = [][]string{
		{"server"}, {"update"}, {"worker", "env_policy"}, {"worker", "sandbox"},
		{"usage", "api_budget"}, {"notifications"}, {"tracker", "external"},
	}
	localOnlyKeys = [][]string{
		{"worker", "command"}, {"worker", "research_command"}, {"forge", "token_env"},
	}
)

// refuseCommittedLocalOnly refuses a committed layer that defines any key in
// a local-only table or any local-only key, in any TOML spelling (table,
// dotted key, inline table) and whatever the value's type, before anything in
// the layer is decoded. An empty local-only table defines nothing and loads.
// A key the schema does not know is left to the unknown-key refusal, which
// names it more usefully. The refusal names the key, never the value.
func refuseCommittedLocalOnly(md toml.MetaData, path string) error {
	root := reflect.TypeFor[Config]()
	for _, k := range md.Keys() {
		if field, ok := fieldByTag(root, k[0]); !ok || !knownBelow(field.Type, k[1:]) {
			continue
		}
		for _, table := range localOnlyTables {
			if len(k) > len(table) && slices.Equal(k[:len(table)], table) {
				return refuseLocalOnly(path, k.String())
			}
		}
		for _, key := range localOnlyKeys {
			if len(k) >= len(key) && slices.Equal(k[:len(key)], key) {
				return refuseLocalOnly(path, k.String())
			}
		}
	}
	return nil
}

func refuseLocalOnly(path, key string) error {
	return errs.Configf("%s: %s may only be set in a local layer (~/.shachar/config.toml or %s), not in the committed %s",
		path, key, LocalLayerName, NeutralConfigRelPath)
}

// envNamePattern is an environment variable name.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// envPatternRule is an environment variable name, or a prefix ending in "*".
var envPatternRule = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\*?$`)

// oneOf refuses value unless it is one of allowed, naming key and the
// allowed spellings.
func oneOf(key, value string, allowed ...string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	quoted := make([]string, len(allowed))
	for i, a := range allowed {
		quoted[i] = `"` + a + `"`
	}
	return errs.Configf("%s must be one of %s, not %q", key, strings.Join(quoted, ", "), value)
}

// hasControl reports whether s carries a control, format or bidi character.
func hasControl(s string) bool { return strings.ContainsFunc(s, displayUnsafe) }

func validateEnvPolicy(section EnvPolicy) error {
	if err := oneOf("worker.env_policy.mode", section.Mode, EnvPolicyScrub, EnvPolicyInherit); err != nil {
		return err
	}
	for _, list := range []struct {
		key   string
		items StringList
	}{{"worker.env_policy.allow", section.Allow}, {"worker.env_policy.deny", section.Deny}} {
		for _, p := range list.items {
			if !envPatternRule.MatchString(p) {
				return errs.Configf("%s entries must be an environment variable name or a NAME_PREFIX* prefix", list.key)
			}
		}
	}
	return nil
}

func validateSandbox(section Sandbox) error {
	if err := oneOf("worker.sandbox.backend", section.Backend, "none", "auto", "sandbox-exec", "bwrap", "command"); err != nil {
		return err
	}
	if err := oneOf("worker.sandbox.network", section.Network, "full", "none", "proxy-only"); err != nil {
		return err
	}
	if section.Backend == "command" && len(section.Command) == 0 {
		return errs.Configf("worker.sandbox.command must be set when worker.sandbox.backend is \"command\"")
	}
	for _, p := range slices.Concat(section.ExtraROPaths, section.ExtraRWPaths) {
		if strings.TrimSpace(p) == "" || hasControl(p) {
			return errs.Configf("worker.sandbox extra paths must be non-empty paths without control characters")
		}
	}
	if err := validateSandboxProxy(section.Proxy); err != nil {
		return err
	}
	for _, p := range section.AllowCredentialPaths {
		if strings.TrimSpace(p) == "" || hasControl(p) {
			return errs.Configf("worker.sandbox.allow_credential_paths entries must be non-empty paths without control characters")
		}
		if p == "~" || (!filepath.IsAbs(p) && !strings.HasPrefix(p, "~/")) {
			return errs.Configf("worker.sandbox.allow_credential_paths entries must be absolute or start with \"~/\" (and may not be the home directory itself)")
		}
	}
	return nil
}

// validateSandboxProxy refuses a proxy that is not an http(s) URL with a host. Its messages name
// the key and the rule only: the value may carry user:password@ and is never echoed.
func validateSandboxProxy(raw string) error {
	if raw == "" {
		return nil
	}
	if hasControl(raw) {
		return errs.Configf("worker.sandbox.proxy must not contain control characters")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errs.Configf("worker.sandbox.proxy must be an http:// or https:// URL with a host")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return errs.Configf("worker.sandbox.proxy must not carry a path, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strings.Trim(port, "0123456789") != "" {
			return errs.Configf("worker.sandbox.proxy port must be 1..65535")
		}
	}
	return nil
}

func validateRepoConfig(section RepoConfig) error {
	return oneOf("repo.mode", section.Mode, "auto", "stealth", "committed")
}

func validateGitPolicy(section GitPolicy) error {
	if err := oneOf("git.merge_strategy", section.MergeStrategy, "squash", "merge", "rebase"); err != nil {
		return err
	}
	if err := oneOf("git.commit_signing", section.CommitSigning, "auto", "off", "human-handoff"); err != nil {
		return err
	}
	if strings.TrimSpace(section.CoAuthoredBy) == "" || hasControl(section.CoAuthoredBy) {
		return errs.Configf("git.co_authored_by must be \"omit\", \"include\" or a trailer without control characters")
	}
	if hasControl(section.PRTitleTemplate) {
		return errs.Configf("git.pr_title_template must not contain control characters")
	}
	return nil
}

func validateForge(section ForgeConfig) error {
	if err := oneOf("forge.type", section.Type, "github"); err != nil {
		return err
	}
	if section.Host != "" && (strings.ContainsAny(section.Host, "/@ \t") || hasControl(section.Host)) {
		return errs.Configf("forge.host must be a bare hostname (no scheme, path, user info or whitespace)")
	}
	if section.TokenEnv != "" && !envNamePattern.MatchString(section.TokenEnv) {
		return errs.Configf("forge.token_env must be an environment variable name")
	}
	loop := section.ReviewLoop
	if err := oneOf("forge.review_loop.mode", loop.Mode, "auto", "ask", "manual"); err != nil {
		return err
	}
	if loop.MaxRounds < 1 {
		return errs.Configf("forge.review_loop.max_rounds must be at least 1, not %d", loop.MaxRounds)
	}
	for _, login := range slices.Concat(loop.IgnoreAuthors, loop.RequireReviewerAllowlist) {
		if strings.TrimSpace(login) == "" || strings.ContainsFunc(login, unicode.IsSpace) || hasControl(login) {
			return errs.Configf("forge.review_loop author lists must hold logins without whitespace or control characters")
		}
	}
	return nil
}

func validateTrackerExternal(section TrackerExternal) error {
	if err := oneOf("tracker.external.adapter", section.Adapter, "none", "github", "command"); err != nil {
		return err
	}
	if section.Adapter == "command" && len(section.FetchCommand) == 0 {
		return errs.Configf("tracker.external.fetch_command must be set when tracker.external.adapter is \"command\"")
	}
	return nil
}

func validateNotifications(section Notifications) error {
	for _, event := range section.Events {
		if err := oneOf("notifications.events entry", event, NotificationEvents...); err != nil {
			return err
		}
	}
	if err := oneOf("notifications.webhook_format", section.WebhookFormat, "slack", "teams", "json"); err != nil {
		return err
	}
	// The URL is a credential: the refusal names the key and the rule, never the value.
	if section.WebhookURL != "" && !isOTLPEndpointURL(section.WebhookURL) {
		return errs.Configf("notifications.webhook_url must %s", telemetryEndpointRule)
	}
	if section.WebhookURLEnv != "" && !envNamePattern.MatchString(section.WebhookURLEnv) {
		return errs.Configf("notifications.webhook_url_env must be an environment variable name")
	}
	return nil
}

func validateEpicBranchTemplate(template string) error {
	if strings.TrimSpace(template) == "" || strings.ContainsFunc(template, unicode.IsSpace) || hasControl(template) {
		return errs.Configf("worktree.epic_branch_template must be a non-empty template without whitespace or control characters")
	}
	return nil
}
