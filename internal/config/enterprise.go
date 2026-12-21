// Workstation and enterprise tables: the worker environment policy and OS
// sandbox, the repository mode, corporate git hygiene, the forge and its
// review loop, external trackers and notifications — and the trust boundary
// that keeps a committed .agents/lotan.toml from setting any table that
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
	"maps"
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
	// AllowHostPorts are host loopback TCP ports (1..65535) explicitly forwarded into an
	// isolated sandbox network namespace.
	AllowHostPorts []int      `toml:"allow_host_ports"`
	Command        StringList `toml:"command"`
}

// DefaultSandbox returns the built-in [worker.sandbox] defaults.
func DefaultSandbox() Sandbox {
	return Sandbox{
		Backend:              "none",
		Network:              "full",
		Proxy:                "",
		ExtraROPaths:         []string{},
		ExtraRWPaths:         []string{},
		AllowCredentialPaths: []string{},
		AllowHostPorts:       []int{},
		Command:              []string{},
	}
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

// committableKeys is the committed .agents/scheduler.toml allowlist: the only
// keys (dotted; an entry also admits every key below it) a committed layer may
// define. EVERY OTHER KEY THE SCHEMA KNOWS IS LOCAL-ONLY, including every key
// added to Config in future: a key that decides what a worker can reach or
// run, which credential is read, where data is sent, where state lives or how
// much may be spent is a per-workstation decision one merged line must not
// make for every operator who pulls it, and default-deny is what keeps a new
// key from silently becoming one.
//
// The retired [selection] keys are listed so they keep their warning and are
// ignored rather than refused; the other retired keys have no Config field and
// are skipped through the retired set. [telemetry] is judged by
// refuseCommittedTelemetry (which also refuses keys the schema does not know).
var committableKeys = func() [][]string {
	dotted := []string{
		"poll_interval_seconds",
		"zellij.slaves_tab_suffix", "zellij.needs_input_marker", "zellij.blocked_marker",
		"zellij.exhausted_marker", "zellij.stalled_marker", "zellij.title_max_length",
		"selection.mode", "selection.exclude_labels", "selection.allowed_statuses",
		"selection.max_priority", "selection.bead_id_pattern",
		"selection.include_labels", "selection.domain", "selection.domain_dimension", "selection.require_domain",
		"worker.orchestrator_persona", "worker.research_persona",
		"antigravity.default_family",
		"worktree.branch_template", "worktree.base_ref", "worktree.remove_on_archive", "worktree.sweep_enabled",
		"worktree.sweep_grace_days", "worktree.sweep_ref_retention_days", "worktree.epic_branch_template",
		"worktree.strip_artifacts_enabled", "worktree.artifact_dirs",
		"reap.require_pr_merged",
		"reload.enabled",
		"refresh.enabled", "refresh.interval_seconds", "refresh.paths", "refresh.include_repo_root",
		"refresh.main_sync_timeout_seconds",
		"tracker.commit_interval_seconds", "tracker.shape", "tracker.server_host", "tracker.server_port",
		"tracker.server_database",
		"stall.enabled", "stall.grace_seconds", "stall.first_report_grace_seconds", "stall.settle_seconds",
		"prompts.supervisor", "prompts.worker",
		"usage.auth_keys", "usage.provider_weights", "usage.discover_accounts", "usage.poll_seconds",
		"usage.stale_after_seconds", "usage.handoff_grace_seconds", "usage.agy_fallback",
		"telemetry.enabled", "telemetry.attributes",
		"spawn_budget.default_seconds", "spawn_budget.frontier_seconds", "spawn_budget.personas", "spawn_budget.tiers",
		"top_tier.tier",
		"git.merge_strategy", "git.commit_signing", "git.signoff", "git.co_authored_by", "git.pr_title_template",
		"forge.type", "forge.review_loop.mode", "forge.review_loop.max_rounds", "forge.review_loop.ignore_authors",
		"forge.review_loop.require_reviewer_allowlist",
	}
	out := make([][]string, len(dotted))
	for i, d := range dotted {
		out[i] = strings.Split(d, ".")
	}
	return out
}()

// committableKey reports whether k is, or lies below, an allowlisted key.
func committableKey(k toml.Key) bool {
	for _, entry := range committableKeys {
		if len(k) >= len(entry) && slices.Equal(k[:len(entry)], entry) {
			return true
		}
	}
	return false
}

// refuseCommittedNonAllowlisted refuses a committed layer that defines any key
// the schema knows but committableKeys does not list, in any TOML spelling
// (table, dotted key, inline table) and whatever the value's type, before
// anything in the layer is decoded. A key naming a table (an empty header, or
// a non-table value where a table belongs, which the decoder reports) defines
// nothing by itself; its children are judged one by one. That holds only where
// the schema has a struct or map field at exactly that key: a table below a
// map key or leaf ([worker.env.PATH]) is a value, and is refused. A retired key (the
// retired set) keeps its warning, a key the schema does not know is left to the
// unknown-key refusal, which names it more usefully, and [telemetry] is
// refuseCommittedTelemetry's. The refusal names the key, never the value.
func refuseCommittedNonAllowlisted(md toml.MetaData, path string, retired map[string]bool) error {
	root := reflect.TypeFor[Config]()
	for _, k := range md.Keys() {
		if len(k) == 0 || k[0] == "repo_root" || k[0] == "telemetry" {
			continue
		}
		if retired[k[0]] || (len(k) >= 2 && retired[k[0]+"."+k[1]]) {
			continue
		}
		field, ok := fieldByTag(root, k[0])
		if !ok || !knownBelow(field.Type, k[1:]) || committableKey(k) {
			continue
		}
		if t, exact := typeBelow(field.Type, k[1:]); exact && (t.Kind() == reflect.Struct || md.Type(k...) == "Hash") {
			continue
		}
		return refuseLocalOnly(path, k.String())
	}
	return nil
}

// typeBelow is the type rest names below t; exact is false when the walk
// ended early at a map or leaf.
func typeBelow(t reflect.Type, rest []string) (reflect.Type, bool) {
	for _, segment := range rest {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Struct {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return t, false
		}
		field, ok := fieldByTag(t, segment)
		if !ok {
			return t, false
		}
		t = field.Type
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t, true
}

func refuseLocalOnly(path, key string) error {
	return errs.Configf("%s: %s may only be set in a local layer (~/.lotan/config.toml or %s), not in the committed %s",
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
	if err := oneOf("worker.sandbox.network", section.Network, "full", "isolated", "none", "proxy-only"); err != nil {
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
	for _, port := range section.AllowHostPorts {
		if port < 1 || port > 65535 {
			return errs.Configf("worker.sandbox.allow_host_ports entries must be 1..65535, not %d", port)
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
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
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

// envPatternMatches reports whether name matches any of patterns: an exact
// variable name, or a NAME_PREFIX* prefix (the rule internal/worker's ScrubEnv
// applies).
func envPatternMatches(patterns []string, name string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		} else if p == name {
			return true
		}
	}
	return false
}

// validateWorkerEnvDeny refuses a [worker] env key that [worker.env_policy]
// deny names: env is added after the scrub, so a denied key there would hand
// the worker exactly the variable the policy exists to withhold. The refusal
// names the key, never the value.
func validateWorkerEnvDeny(worker Worker) error {
	keys := slices.Sorted(maps.Keys(worker.Env))
	for _, k := range keys {
		if envPatternMatches(worker.EnvPolicy.Deny, k) {
			return errs.Configf("worker.env.%s is denied by worker.env_policy.deny; remove it from [worker.env] or adjust [worker.env_policy] deny", k)
		}
	}
	return nil
}

// remoteNamePattern is a bare git remote name: git also accepts a URL, an
// SCP-style user@host:path or ext::<cmd> wherever a remote is named.
var remoteNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// gitRefForbidden are the characters git refuses in a ref name.
const gitRefForbidden = "~^:?*[\\"

// badRefName is why name is not a safe git ref name, or "" when it is.
func badRefName(name string) string {
	switch {
	case strings.TrimSpace(name) == "":
		return "is empty"
	case strings.HasPrefix(name, "-"):
		return "begins with a dash"
	case strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || displayUnsafe(r) }):
		return "contains whitespace or a control character"
	case strings.Contains(name, ".."), strings.Contains(name, "@{"), strings.Contains(name, "//"):
		return `contains ".." or "@{" or "//"`
	case strings.HasPrefix(name, "/"), strings.HasSuffix(name, "/"), strings.HasSuffix(name, "."),
		strings.HasSuffix(name, ".lock"), name == "@":
		return "is not a valid ref name"
	case strings.ContainsAny(name, gitRefForbidden):
		return "contains one of ~^:?*[\\"
	}
	return ""
}

// validateWorktreeBaseRef refuses a base_ref git could read as anything but a
// ref on a named remote: the remote half (before the first "/") is passed to
// git fetch, which would also take a URL, an SCP-style address or ext::<cmd>.
func validateWorktreeBaseRef(baseRef string) error {
	if reason := badRefName(baseRef); reason != "" {
		return errs.Configf("worktree.base_ref %s", reason)
	}
	if remote, _, found := strings.Cut(baseRef, "/"); found &&
		(!remoteNamePattern.MatchString(remote) || strings.HasPrefix(remote, ".")) {
		return errs.Configf("worktree.base_ref must name a bare remote (letters, digits, \".\", \"_\", \"-\"; not starting with \".\" or \"-\") before its first \"/\", not a URL, a local path or an SCP-style address")
	}
	return nil
}

// branchTemplatePlaceholders are the fields [worktree] branch_template may name.
var branchTemplatePlaceholders = []string{"slug", "bead", "external_ref", "external_slug"}

// validateWorktreeBranchTemplate refuses a branch_template whose rendering
// could never be a safe branch: an unknown or unbalanced placeholder, or a
// sample rendering that git would refuse or read as an option.
func validateWorktreeBranchTemplate(tmpl string) error {
	var sample strings.Builder
	for i := 0; i < len(tmpl); i++ {
		switch c := tmpl[i]; {
		case c == '{' && i+1 < len(tmpl) && tmpl[i+1] == '{', c == '}' && i+1 < len(tmpl) && tmpl[i+1] == '}':
			sample.WriteByte(c)
			i++
		case c == '{':
			end := strings.IndexByte(tmpl[i+1:], '}')
			if end == -1 {
				return errs.Configf("worktree.branch_template has an unbalanced '{'")
			}
			if name := tmpl[i+1 : i+1+end]; !slices.Contains(branchTemplatePlaceholders, name) {
				return errs.Configf("worktree.branch_template names an unknown placeholder %q (known: %s)",
					name, strings.Join(branchTemplatePlaceholders, ", "))
			}
			sample.WriteString("sample")
			i += end + 1
		case c == '}':
			return errs.Configf("worktree.branch_template has an unbalanced '}'")
		default:
			sample.WriteByte(c)
		}
	}
	if reason := badRefName(sample.String()); reason != "" {
		return errs.Configf("worktree.branch_template renders a branch that %s", reason)
	}
	return nil
}

// refuseCommittedPromptPaths refuses a committed [prompts] pattern that could
// reach outside the repository: an absolute path, a drive or backslash path,
// or a ".." component. A local layer may still name an absolute path.
func refuseCommittedPromptPaths(section Prompts, md toml.MetaData, path string) error {
	for _, list := range []struct {
		key   string
		items StringList
	}{{"supervisor", section.Supervisor}, {"worker", section.Worker}} {
		if !md.IsDefined("prompts", list.key) {
			continue
		}
		for _, item := range list.items {
			text := strings.TrimSpace(item)
			if text == "" {
				continue
			}
			if filepath.IsAbs(text) || strings.HasPrefix(text, "/") || strings.Contains(text, `\`) ||
				drivePrefix.MatchString(text) || slices.Contains(strings.Split(filepath.ToSlash(text), "/"), "..") {
				return errs.Configf("%s: prompts.%s entries in the committed %s must be relative paths inside the repository (no absolute path, drive prefix, backslash or \"..\" component)",
					path, list.key, NeutralConfigRelPath)
			}
		}
	}
	return nil
}

// drivePrefix is a Windows drive prefix.
var drivePrefix = regexp.MustCompile(`^[A-Za-z]:`)
