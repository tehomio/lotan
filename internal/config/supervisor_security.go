// The [supervisor.security] table: the local-only switch and policy of the
// built-in "security" supervisor plugin (SecurityFlow). Like every other
// [supervisor] subsection it is absent from committableKeys, so a committed
// .agents/lotan.toml that declares it is refused (exit 2) before decode: the
// flow merges pull requests and files beads on the operator's behalf.
// Credential rotation is not configured here; rules and adapters live only in
// the server's own --supervisor-config.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"slices"

	"github.com/tehomio/lotan/internal/errs"
)

// SupervisorSecurity is [supervisor.security]: GitHub Dependabot and Secret
// Scanning triage, CVE fix-PR correlation and the opt-in periodic AppSec
// audit cadence of the standalone SecurityFlow.
type SupervisorSecurity struct {
	// Enabled turns the flow on (default false).
	Enabled bool `toml:"enabled"`
	// PollIntervalMinutes is the flow cadence, 5..1440 (default 60).
	PollIntervalMinutes int `toml:"poll_interval_minutes"`
	// PollGitHub polls GitHub Dependabot and Secret Scanning alerts (default
	// true). A repository without GitHub Advanced Security (HTTP 403/404) is
	// skipped silently.
	PollGitHub bool `toml:"poll_github"`
	// MinSeverity is the CVE triage floor: critical, high, medium or low
	// (default "high"). Findings below it are stored and never filed.
	MinSeverity string `toml:"min_severity"`
	// MaxOpenBeads caps open security-cve beads per repository, 1..20
	// (default 3).
	MaxOpenBeads int `toml:"max_open_beads"`
	// MergeMethod is how a fast-tracked fix PR merges: squash, merge or rebase
	// (default "squash").
	MergeMethod string `toml:"merge_method"`
	// AuditEnabled turns on the periodic AppSec audit bead (default false).
	AuditEnabled bool `toml:"audit_enabled"`
	// AuditIntervalDays is the audit cadence, 1..90 (default 7).
	AuditIntervalDays int `toml:"audit_interval_days"`
}

// DefaultSupervisorSecurity returns the built-in [supervisor.security]
// defaults: off, hourly, GitHub polling on, a high floor, three open CVE
// beads, squash merges and no periodic audit.
func DefaultSupervisorSecurity() SupervisorSecurity {
	return SupervisorSecurity{
		PollIntervalMinutes: 60,
		PollGitHub:          true,
		MinSeverity:         "high",
		MaxOpenBeads:        3,
		MergeMethod:         "squash",
		AuditIntervalDays:   7,
	}
}

// validateSupervisorSecurity refuses an out-of-range or malformed
// [supervisor.security] value, naming the dotted key and never the value.
func validateSupervisorSecurity(s SupervisorSecurity) error {
	if s.PollIntervalMinutes < 5 || s.PollIntervalMinutes > 1440 {
		return errs.Configf("supervisor.security.poll_interval_minutes must be an integer from 5 to 1440")
	}
	if !slices.Contains([]string{"critical", "high", "medium", "low"}, s.MinSeverity) {
		return errs.Configf(`supervisor.security.min_severity must be "critical", "high", "medium" or "low"`)
	}
	if s.MaxOpenBeads < 1 || s.MaxOpenBeads > 20 {
		return errs.Configf("supervisor.security.max_open_beads must be an integer from 1 to 20")
	}
	if !slices.Contains([]string{"squash", "merge", "rebase"}, s.MergeMethod) {
		return errs.Configf(`supervisor.security.merge_method must be "squash", "merge" or "rebase"`)
	}
	if s.AuditIntervalDays < 1 || s.AuditIntervalDays > 90 {
		return errs.Configf("supervisor.security.audit_interval_days must be an integer from 1 to 90")
	}
	return nil
}
