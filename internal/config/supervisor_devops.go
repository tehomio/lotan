// The [supervisor.devops] table: the local-only policy of the deterministic
// DevOps velocity flow (polling cadence, retention, bead cap, cooldowns,
// change-point sensitivity and the optional ingest push target). Like every
// other [supervisor] subsection it is absent from committableKeys, so a
// committed .agents/lotan.toml that declares it is refused before decode; the
// committable numeric SLO targets live in lifecycle.toml [devops].
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// SupervisorDevOps is the [supervisor.devops] table (local-only). The schema
// holds no secret: IngestTokenEnv names an environment variable and
// IngestTokenFile a file (read through symlinks on every use, so a mounted
// rotation applies live); IngestTokenFile and IngestTokenEnv are mutually
// exclusive.
type SupervisorDevOps struct {
	// Enabled turns the flow on (default false).
	Enabled bool `toml:"enabled"`
	// PollIntervalMinutes is the flow cadence, 5..1440 (default 30).
	PollIntervalMinutes int `toml:"poll_interval_minutes"`
	// RetentionDays is how long run, job, test and regression rows are kept
	// before the daily prune deletes them, 7..365 (default 90).
	RetentionDays int `toml:"retention_days"`
	// MaxOpenBeadsPerRepo caps the open devops-velocity beads per repository;
	// the flow wakes no further auto-drain work at the cap, 1..20 (default 3).
	MaxOpenBeadsPerRepo int `toml:"max_open_beads_per_repo"`
	// CooldownHours is the minimum time between two wakes for one regression
	// fingerprint, 1..168 (default 24).
	CooldownHours int `toml:"cooldown_hours"`
	// DrainMode is "auto", "ask" or "bead-only" (default "auto").
	DrainMode string `toml:"drain_mode"`
	// MaxDrainPriority is the lowest-urgency priority drained unattended,
	// 0..4; nil means no bound.
	MaxDrainPriority *int `toml:"max_drain_priority"`
	// ParentEpic is the epic bead filed velocity beads attach to; "" none.
	ParentEpic string `toml:"parent_epic"`
	// CPDMinSamples is the fewest samples on each side of a change point,
	// 5..50 (default 5); detection needs at least twice as many in all.
	CPDMinSamples int `toml:"cpd_min_samples"`
	// CPDWindowSize is how many newest samples detection looks at, 10..200
	// (default 50), at least twice CPDMinSamples.
	CPDWindowSize int `toml:"cpd_window_size"`
	// CPDMaxPValue is the Welch's t-test significance bound, 0.0001..0.05
	// (default 0.005).
	CPDMaxPValue float64 `toml:"cpd_max_p_value"`
	// CPDMinRelativeDelta is the smallest relative shift reported, 0.05..2.0
	// (default 0.15).
	CPDMinRelativeDelta float64 `toml:"cpd_min_relative_delta"`
	// CPDMinAbsoluteMS overrides the smallest absolute shift in milliseconds;
	// 0 (the default) keeps the per-series defaults.
	CPDMinAbsoluteMS float64 `toml:"cpd_min_absolute_ms"`
	// IngestURL is the hub ingest endpoint a standalone supervisor pushes
	// reports to: https, or loopback http, without user info. "" disables the
	// push. It requires exactly one token source.
	IngestURL       string `toml:"ingest_url"`
	IngestTokenFile string `toml:"ingest_token_file"`
	IngestTokenEnv  string `toml:"ingest_token_env"`
}

// DefaultSupervisorDevOps returns the built-in [supervisor.devops] defaults:
// off, polling every 30 minutes, 90-day retention, at most 3 open beads per
// repository, a 24-hour per-fingerprint cooldown, auto drain.
func DefaultSupervisorDevOps() SupervisorDevOps {
	return SupervisorDevOps{
		PollIntervalMinutes: 30,
		RetentionDays:       90,
		MaxOpenBeadsPerRepo: 3,
		CooldownHours:       24,
		DrainMode:           AlertDrainAuto,
		CPDMinSamples:       5,
		CPDWindowSize:       50,
		CPDMaxPValue:        0.005,
		CPDMinRelativeDelta: 0.15,
	}
}

// SupervisorDevOpsStatePath is the standalone DevOps flow's state file under
// home: <home>/.lotan/supervisor/devops-state.json. It is a pure path
// computation.
func SupervisorDevOpsStatePath(home string) string {
	return filepath.Join(SupervisorDir(home), "devops-state.json")
}

// LoadSupervisorDevOps resolves [supervisor.devops] from the user-global
// config file under home, for callers without a repository root. The file is
// opened through the private-file rule Load applies to the user-global layer.
// A missing file, or one without [supervisor.devops], yields
// DefaultSupervisorDevOps. An unknown key inside [supervisor.devops] or an
// invalid value is an error naming the key and the file but never echoing the
// value; sibling tables under [supervisor] are not this loader's concern.
func LoadSupervisorDevOps(home string) (SupervisorDevOps, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultSupervisorDevOps(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultSupervisorDevOps(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	section := DefaultSupervisor()
	if p, ok := top["supervisor"]; ok {
		if err := decodeSupervisor(&section, md, p); err != nil {
			return DefaultSupervisorDevOps(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if strings.HasPrefix(u.key, "supervisor.devops.") {
			return DefaultSupervisorDevOps(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	if err := validateSupervisorDevOps(section.DevOps); err != nil {
		return DefaultSupervisorDevOps(), errs.Configf("%s: %v", path, err)
	}
	return section.DevOps, nil
}

// validateSupervisorDevOps refuses an out-of-range or malformed
// [supervisor.devops] value, naming the dotted key and never echoing a URL,
// path or variable name.
func validateSupervisorDevOps(d SupervisorDevOps) error {
	for _, r := range []struct {
		key      string
		v        int
		low, top int
	}{
		{"poll_interval_minutes", d.PollIntervalMinutes, 5, 1440},
		{"retention_days", d.RetentionDays, 7, 365},
		{"max_open_beads_per_repo", d.MaxOpenBeadsPerRepo, 1, 20},
		{"cooldown_hours", d.CooldownHours, 1, 168},
		{"cpd_min_samples", d.CPDMinSamples, 5, 50},
		{"cpd_window_size", d.CPDWindowSize, 10, 200},
	} {
		if r.v < r.low || r.v > r.top {
			return errs.Configf("supervisor.devops.%s must be an integer from %d to %d", r.key, r.low, r.top)
		}
	}
	if d.CPDWindowSize < 2*d.CPDMinSamples {
		return errs.Configf("supervisor.devops.cpd_window_size must be at least twice cpd_min_samples")
	}
	if !(d.CPDMaxPValue >= 0.0001 && d.CPDMaxPValue <= 0.05) {
		return errs.Configf("supervisor.devops.cpd_max_p_value must be a number from 0.0001 to 0.05")
	}
	if !(d.CPDMinRelativeDelta >= 0.05 && d.CPDMinRelativeDelta <= 2.0) {
		return errs.Configf("supervisor.devops.cpd_min_relative_delta must be a number from 0.05 to 2.0")
	}
	if !(d.CPDMinAbsoluteMS >= 0 && d.CPDMinAbsoluteMS <= 86400000) {
		return errs.Configf("supervisor.devops.cpd_min_absolute_ms must be a number from 0 to 86400000")
	}
	if err := alertDrainMode("supervisor.devops.drain_mode", d.DrainMode, false); err != nil {
		return err
	}
	if err := alertDrainPriority("supervisor.devops.max_drain_priority", d.MaxDrainPriority); err != nil {
		return err
	}
	if d.ParentEpic != "" && !alertParentEpicPattern.MatchString(d.ParentEpic) {
		return errs.Configf("supervisor.devops.parent_epic must match %q", alertParentEpicPattern.String())
	}
	return validateSupervisorDevOpsIngest(d)
}

// validateSupervisorDevOpsIngest checks the push target: a safe endpoint, and
// exactly one token source when it is set, none otherwise.
func validateSupervisorDevOpsIngest(d SupervisorDevOps) error {
	if d.IngestTokenEnv != "" && !envNamePattern.MatchString(d.IngestTokenEnv) {
		return errs.Configf("supervisor.devops.ingest_token_env must be an environment variable name")
	}
	if d.IngestTokenFile != "" {
		if err := validateAlertPath("supervisor.devops.ingest_token_file", d.IngestTokenFile); err != nil {
			return err
		}
	}
	if d.IngestTokenEnv != "" && d.IngestTokenFile != "" {
		return errs.Configf("supervisor.devops.ingest_token_env and supervisor.devops.ingest_token_file are mutually exclusive")
	}
	hasToken := d.IngestTokenEnv != "" || d.IngestTokenFile != ""
	switch {
	case d.IngestURL == "" && hasToken:
		return errs.Configf("supervisor.devops.ingest_url must be set with an ingest token source")
	case d.IngestURL == "":
		return nil
	case !IsSafeEndpointURL(d.IngestURL):
		return errs.Configf("supervisor.devops.ingest_url must be an https URL (or loopback http) with a host and no user info")
	case !hasToken:
		return errs.Configf("supervisor.devops.ingest_token_env or supervisor.devops.ingest_token_file must be set with ingest_url")
	}
	return nil
}
