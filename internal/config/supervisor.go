package config

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// Supervisor is the [supervisor] table: per-workstation behaviour of the
// supervisor pane. It is LOCAL-ONLY: the user-global config.toml, the
// per-repository home layer, the environment-named layer or --config may set
// it, a committed policy (.agents/lotan.toml) may not, because supervisor is
// absent from committableKeys.
type Supervisor struct {
	// Renovate is the [supervisor.renovate] watch over dependency-update PRs.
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

// DefaultSupervisor returns the built-in [supervisor] defaults.
func DefaultSupervisor() Supervisor {
	return Supervisor{Renovate: DefaultSupervisorRenovate()}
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

// SupervisorDir is the supervisor's private state directory under home:
// <home>/.lotan/supervisor. It is a pure path computation.
func SupervisorDir(home string) string {
	return filepath.Join(fspath.PrivateRootUnder(home), "supervisor")
}

// SupervisorRenovateStatePath is the Renovate watch's state file under home:
// <home>/.lotan/supervisor/renovate-state.json. It is a pure path computation.
func SupervisorRenovateStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "renovate-state.json")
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
		if err := md.PrimitiveDecode(p, &section); err != nil {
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
