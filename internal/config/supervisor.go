// The [supervisor] table: the local-only supervisor-pane launch keys
// (command, cwd, multiplexer, session, pane_name, id) and watches
// ([supervisor.alerts] and [supervisor.renovate]). All are LOCAL-ONLY
// (absent from committableKeys, so a committed layer is refused before
// decode): the launch command runs on the operator's machine, an alert source
// names an MCP server, command or endpoint there, and Renovate watch
// thresholds are workstation policy.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"errors"
	"maps"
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

	Alerts   SupervisorAlerts   `toml:"alerts"`
	Renovate SupervisorRenovate `toml:"renovate"`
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
	Enabled             bool                   `toml:"enabled"`
	PollIntervalSeconds int                    `toml:"poll_interval_seconds"`
	LookbackHours       int                    `toml:"lookback_hours"`
	DrainMode           string                 `toml:"drain_mode"`
	MaxDrainPriority    *int                   `toml:"max_drain_priority"`
	Sources             map[string]AlertSource `toml:"sources"`
}

// AlertSource is [supervisor.alerts.sources.<name>]. DrainMode and
// MaxDrainPriority override the top-level values only when set; TargetRepo
// "" inherits the repository the supervisor is run for. The schema holds no
// secret: CredentialEnv names an environment variable and Endpoint forbids
// user info.
type AlertSource struct {
	Enabled          bool              `toml:"enabled"`
	Provider         string            `toml:"provider"`
	Transport        string            `toml:"transport"`
	Server           string            `toml:"server"`
	Command          StringList        `toml:"command"`
	Endpoint         string            `toml:"endpoint"`
	CredentialEnv    string            `toml:"credential_env"`
	ChannelPatterns  StringList        `toml:"channel_patterns"`
	ExcludeChannels  StringList        `toml:"exclude_channels"`
	TargetRepo       string            `toml:"target_repo"`
	ChannelRepos     map[string]string `toml:"channel_repos"`
	DrainMode        string            `toml:"drain_mode"`
	MaxDrainPriority *int              `toml:"max_drain_priority"`
	ParentEpic       string            `toml:"parent_epic"`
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
		Command:  StringList{},
		PaneName: DefaultSupervisorPaneName,
		Alerts:   DefaultSupervisorAlerts(),
		Renovate: DefaultSupervisorRenovate(),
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

// DefaultSupervisorAlerts returns the built-in [supervisor.alerts] defaults:
// off, no sources.
func DefaultSupervisorAlerts() SupervisorAlerts {
	return SupervisorAlerts{
		PollIntervalSeconds: 600,
		LookbackHours:       24,
		DrainMode:           AlertDrainAuto,
		Sources:             map[string]AlertSource{},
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

// LoadSupervisor resolves the whole [supervisor] table from the user-global
// config file under home, for callers without a repository root (`lotan
// supervisor start`, `lotan up --all`). Like LoadServer it opens the file
// through the private-file rule; a missing file or one without [supervisor]
// yields DefaultSupervisor. An unknown key under [supervisor] or an invalid
// value is an error naming the key and file, never echoing the value.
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
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&sup, md, p); err != nil {
			return DefaultSupervisor(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if u.section == "supervisor" {
			return DefaultSupervisor(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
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
		if u.section == "supervisor" && !strings.HasPrefix(u.key, "supervisor.renovate.") {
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

// decodeSupervisor decodes one layer's [supervisor] table into dst, merging
// rather than replacing: scalar keys the layer omits keep their earlier value,
// sources merge by name, a named source merges field by field, and
// channel_repos merges key by key. (The struct decoder would replace a whole
// map entry with a zeroed struct, dropping a lower layer's fields.)
func decodeSupervisor(dst *Supervisor, md toml.MetaData, p toml.Primitive) error {
	var top map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &top); err != nil {
		return err
	}
	rp, hasRenovate := top["renovate"]
	ap, hasAlerts := top["alerts"]
	delete(top, "renovate")
	delete(top, "alerts")
	// What is left are the scalar launch keys; decodeFields leaves any
	// unrecognised one to the unknown-key refusal.
	if err := decodeFields(md, top, reflect.ValueOf(dst).Elem()); err != nil {
		return err
	}
	if hasRenovate {
		if err := md.PrimitiveDecode(rp, &dst.Renovate); err != nil {
			return err
		}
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
		if err := decodeFields(md, fields, reflect.ValueOf(&src).Elem()); err != nil {
			return err
		}
		dst.Alerts.Sources[name] = src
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
