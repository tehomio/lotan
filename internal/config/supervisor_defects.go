// The [supervisor.defects] table: the escaped-defect flow (built-in supervisor
// plugin "defects"). Like every [supervisor] subsection it is LOCAL-ONLY:
// absent from committableKeys, so a committed .agents/lotan.toml declaring it
// is refused before decode (exit 2). Durations are Go duration strings.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

// SupervisorDefects is [supervisor.defects]: the deterministic defects flow's
// switch, cadence, retention, drain policy and circuit-breaker bounds.
type SupervisorDefects struct {
	// Enabled turns the flow on (default false).
	Enabled bool `toml:"enabled"`
	// PollInterval is the flow cadence, 15s..1h (default "1m").
	PollInterval string `toml:"poll_interval"`
	// RetentionDays prunes resolved defects and old events, 7..365 (default 90).
	RetentionDays int `toml:"retention_days"`
	// DrainMode is auto, ask or bead-only (default auto): whether a filed
	// defect bead is admitted to a drain, offered to the operator, or only
	// filed.
	DrainMode string `toml:"drain_mode"`
	// MaxDrainPriority, when set (0..4), auto-drains only defects at that
	// priority or more urgent; less urgent ones are filed bead-only.
	MaxDrainPriority *int `toml:"max_drain_priority"`
	// MaxOpenDefectsPerRepo caps open remediations per repository, 1..20
	// (default 5).
	MaxOpenDefectsPerRepo int `toml:"max_open_defects_per_repo"`
	// MaxDailyAutoPRsPerRepo caps automatic drains per repository per UTC day,
	// 1..10 (default 3).
	MaxDailyAutoPRsPerRepo int `toml:"max_daily_auto_prs_per_repo"`
	// StormWindow is the sliding window of the storm breaker, 1m..1h
	// (default "5m").
	StormWindow string `toml:"storm_window"`
	// StormThreshold is the distinct fingerprints within StormWindow that
	// pause new drains, 3..100 (default 10).
	StormThreshold int `toml:"storm_threshold"`
	// StormCooldown is how long a storm pause lasts, 5m..24h (default "30m").
	StormCooldown string `toml:"storm_cooldown"`
	// MaxFixAttempts is how many fixes a fingerprint gets before it is marked
	// oscillating, 1..5 (default 2).
	MaxFixAttempts int `toml:"max_fix_attempts"`
	// RecurrenceWindow is how long after a fix deploys a recurrence trips the
	// oscillation breaker, 1h..720h (default "168h").
	RecurrenceWindow string `toml:"recurrence_window"`
	// InboundRevertPoll reads new `git revert` commits on the repository's
	// checkout as defect signals (default true). Lotan never reverts itself.
	InboundRevertPoll bool `toml:"inbound_revert_poll"`
}

// DefaultSupervisorDefects returns the built-in [supervisor.defects] defaults.
func DefaultSupervisorDefects() SupervisorDefects {
	return SupervisorDefects{
		PollInterval:           "1m",
		RetentionDays:          90,
		DrainMode:              AlertDrainAuto,
		MaxOpenDefectsPerRepo:  5,
		MaxDailyAutoPRsPerRepo: 3,
		StormWindow:            "5m",
		StormThreshold:         10,
		StormCooldown:          "30m",
		MaxFixAttempts:         2,
		RecurrenceWindow:       "168h",
		InboundRevertPoll:      true,
	}
}

// PollIntervalDuration is PollInterval parsed; 0 when it does not parse
// (validation refuses that before any caller sees it).
func (d SupervisorDefects) PollIntervalDuration() time.Duration { return parseDur(d.PollInterval) }

// StormWindowDuration is StormWindow parsed.
func (d SupervisorDefects) StormWindowDuration() time.Duration { return parseDur(d.StormWindow) }

// StormCooldownDuration is StormCooldown parsed.
func (d SupervisorDefects) StormCooldownDuration() time.Duration { return parseDur(d.StormCooldown) }

// RecurrenceWindowDuration is RecurrenceWindow parsed.
func (d SupervisorDefects) RecurrenceWindowDuration() time.Duration {
	return parseDur(d.RecurrenceWindow)
}

func parseDur(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d
}

// validateSupervisorDefects refuses an out-of-range or malformed
// [supervisor.defects] value, naming the dotted key.
func validateSupervisorDefects(d SupervisorDefects) error {
	for _, r := range []struct {
		key    string
		value  string
		lo, hi time.Duration
		bounds string
	}{
		{"poll_interval", d.PollInterval, 15 * time.Second, time.Hour, "15s to 1h"},
		{"storm_window", d.StormWindow, time.Minute, time.Hour, "1m to 1h"},
		{"storm_cooldown", d.StormCooldown, 5 * time.Minute, 24 * time.Hour, "5m to 24h"},
		{"recurrence_window", d.RecurrenceWindow, time.Hour, 720 * time.Hour, "1h to 720h"},
	} {
		v, err := time.ParseDuration(r.value)
		if err != nil || v < r.lo || v > r.hi {
			return errs.Configf("supervisor.defects.%s must be a duration from %s", r.key, r.bounds)
		}
	}
	for _, r := range []struct {
		key       string
		v, lo, hi int
	}{
		{"retention_days", d.RetentionDays, 7, 365},
		{"max_open_defects_per_repo", d.MaxOpenDefectsPerRepo, 1, 20},
		{"max_daily_auto_prs_per_repo", d.MaxDailyAutoPRsPerRepo, 1, 10},
		{"storm_threshold", d.StormThreshold, 3, 100},
		{"max_fix_attempts", d.MaxFixAttempts, 1, 5},
	} {
		if r.v < r.lo || r.v > r.hi {
			return errs.Configf("supervisor.defects.%s must be an integer from %d to %d", r.key, r.lo, r.hi)
		}
	}
	if err := alertDrainMode("supervisor.defects.drain_mode", d.DrainMode, false); err != nil {
		return err
	}
	return alertDrainPriority("supervisor.defects.max_drain_priority", d.MaxDrainPriority)
}

// ValidateServerDefects refuses an out-of-range or malformed breaker and
// retention policy of the server's trusted [defects] table, which takes the
// same knobs as [supervisor.defects]; errors name the key under "defects.".
func ValidateServerDefects(d SupervisorDefects) error {
	if err := validateSupervisorDefects(d); err != nil {
		return errs.Configf("%s", strings.Replace(err.Error(), "supervisor.defects.", "defects.", 1))
	}
	return nil
}

// defectsStoreName is the standalone defect store's file under a
// repository's home directory.
const defectsStoreName = "defects.sqlite"

// DefectsStorePath is the standalone defects flow's SQLite store of the
// repository l was resolved for: ~/.lotan/repos/<key>/defects.sqlite. It is a
// pure path helper; nothing is created.
func DefectsStorePath(l Layout) string { return filepath.Join(l.RepoDir, defectsStoreName) }
