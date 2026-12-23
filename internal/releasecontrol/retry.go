package releasecontrol

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// Attempt limits: max_attempts is 1..3 and defaults to 3, counting the first.
const (
	MinAttempts     = 1
	MaxAttemptLimit = 3
)

// MaxAttempts returns the configured attempt limit, or the default for 0. A
// value outside 1..3 is an error; configuration loading refuses it at start.
func MaxAttempts(configured int) (int, error) {
	switch {
	case configured == 0:
		return MaxAttemptLimit, nil
	case configured < MinAttempts || configured > MaxAttemptLimit:
		return 0, fmt.Errorf("max_attempts %d is outside %d..%d", configured, MinAttempts, MaxAttemptLimit)
	}
	return configured, nil
}

// StopCode names why a run stops and asks a person.
type StopCode string

// Stop rules (design §9): the run always stops and asks for these.
const (
	StopAttemptsExhausted  StopCode = "attempts-exhausted"
	StopGateChange         StopCode = "gate-change"
	StopWaiver             StopCode = "waiver"
	StopUnplanned          StopCode = "unplanned"
	StopRollbackImpossible StopCode = "rollback-impossible"
	StopRollbackFailed     StopCode = "rollback-failed"
	StopOperatorStepFailed StopCode = "operator-step-failed"
	StopHumanHold          StopCode = "human-hold"
	// StopFleetUpdate is a live host that failed to update: an escalation,
	// never a rollback.
	StopFleetUpdate StopCode = "fleet-update-failed"
)

// Stop is one reason a run needs a human.
type Stop struct {
	Code   StopCode
	Detail string
}

func stop(code StopCode, format string, args ...any) Stop {
	return Stop{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// CIOutcome is what a main CI run concluded.
type CIOutcome string

// CI outcomes.
const (
	CIPending CIOutcome = "pending"
	CISuccess CIOutcome = "success"
	CIFailure CIOutcome = "failure"
	// CIActionRequired is a run GitHub only holds for approval.
	CIActionRequired CIOutcome = "action_required"
	// CINoJobs is a run that started no jobs.
	CINoJobs CIOutcome = "no_jobs"
)

// CIAction is what the controller does about a CI outcome.
type CIAction string

// CI actions.
const (
	CIActionWait     CIAction = "wait"
	CIActionPass     CIAction = "pass"
	CIActionRerun    CIAction = "rerun"
	CIActionDiagnose CIAction = "diagnose"
)

// DecideCI applies the CI rule: a run that GitHub only holds for approval, or
// one with no jobs, is rerun once; a real failure, a second such run, or an
// outcome this version does not know wakes the supervisor for a diagnosis.
// The one rerun does not count as an attempt.
func DecideCI(o CIOutcome, rerunsUsed int) CIAction {
	switch o {
	case CIPending:
		return CIActionWait
	case CISuccess:
		return CIActionPass
	case CIActionRequired, CINoJobs:
		if rerunsUsed < 1 {
			return CIActionRerun
		}
	}
	return CIActionDiagnose
}

// RollbackInput is what decides whether a rollback may run automatically.
type RollbackInput struct {
	// DatabaseRollback is the plan's databaseRollback.
	DatabaseRollback string
	// OperatorStepRan is set when an operator step already ran in this attempt.
	OperatorStepRan bool
	// RevertConflicts is set when the revert of the rollout merge conflicts.
	RevertConflicts bool
}

// CanRollBack reports whether the rollout may be reverted automatically, and
// otherwise why not: an unproven database rollback, an operator step that
// already ran in this attempt, or a conflicting revert.
func CanRollBack(in RollbackInput) (bool, []Stop) {
	var stops []Stop
	if strings.ToLower(strings.TrimSpace(in.DatabaseRollback)) != DatabaseRollbackProven {
		stops = append(stops, stop(StopRollbackImpossible, "the database rollback is unproven"))
	}
	if in.OperatorStepRan {
		stops = append(stops, stop(StopRollbackImpossible, "an operator step already ran in this attempt"))
	}
	if in.RevertConflicts {
		stops = append(stops, stop(StopRollbackImpossible, "the revert of the rollout conflicts"))
	}
	return len(stops) == 0, stops
}

// Failure describes one failed step.
type Failure struct {
	Step StepKind
	// Attempt is the 1-based attempt that failed; MaxAttempts its limit.
	Attempt, MaxAttempts int
	// RolloutMerged is set once the attempt's rollout merged: the failed
	// version may be live and must be rolled back.
	RolloutMerged bool
	Rollback      RollbackInput
	// HumanHold is set when a person set the freeze or release_hold.
	HumanHold bool
}

// Outcome is where a failure or a retry decision sends a run.
type Outcome struct {
	State RunState
	Stops []Stop
	// CountsAttempt is set when the failure used up its attempt.
	CountsAttempt bool
}

// OnFailure applies the failure rules of design §9 to a failed step:
//
//   - a failed rollback always stops for a human: it is never rolled back
//     again or retried, and does not use an attempt;
//   - a failed operator step, a failed fleet update or a hold set by a
//     person stops for a human (an operator step may have partly applied and
//     is never retried);
//   - a failure after the rollout merged rolls back when it can, else stops;
//   - a failure before the rollout goes to retrying, or stops when it used
//     the last attempt.
//
// Every failure but a failed fleet update or rollback uses its attempt. Conflict tries,
// the one CI rerun and soak extensions are not failures and never get here.
func OnFailure(f Failure) Outcome {
	limit := f.MaxAttempts
	if limit < MinAttempts || limit > MaxAttemptLimit {
		limit = MaxAttemptLimit
	}
	exhausted := f.Attempt >= limit
	out := Outcome{CountsAttempt: f.Step != StepFleet && f.Step != StepRollback}
	if f.HumanHold {
		out.Stops = append(out.Stops, stop(StopHumanHold, "a person set the freeze or release hold"))
	}
	if f.Step == StepRollback {
		out.Stops = append(out.Stops, stop(StopRollbackFailed, "the rollback failed"))
		out.State = StateNeedsHuman
		return out
	}
	switch f.Step {
	case StepOperator:
		out.Stops = append(out.Stops, stop(StopOperatorStepFailed, "a failed operator step is never retried automatically"))
	case StepFleet:
		out.Stops = append(out.Stops, stop(StopFleetUpdate, "a live host did not update"))
	}
	if f.RolloutMerged && f.Step != StepFleet && f.Step != StepOperator {
		if ok, why := CanRollBack(f.Rollback); !ok {
			out.Stops = append(out.Stops, why...)
		} else if len(out.Stops) == 0 {
			out.State = StateRollingBack
			return out
		}
	}
	if len(out.Stops) == 0 && exhausted {
		out.Stops = append(out.Stops, stop(StopAttemptsExhausted, "attempt %d of %d failed", f.Attempt, limit))
	}
	if len(out.Stops) > 0 {
		out.State = StateNeedsHuman
		return out
	}
	out.State = StateRetrying
	return out
}

// AfterRollback decides where a rollback sends the run: retrying when it was
// verified, else a human.
func AfterRollback(verified bool) Outcome {
	if !verified {
		return Outcome{State: StateNeedsHuman, Stops: []Stop{stop(StopRollbackFailed, "the rollback did not verify")}}
	}
	return Outcome{State: StateRetrying}
}

// ChangeKind classifies a pull request merged between attempts.
type ChangeKind string

// Change kinds.
const (
	// ChangeFix is a pull request of a fix bead filed for a run.
	ChangeFix ChangeKind = "fix"
	// ChangeArchive is an archive or spec-sync commit from closeout.
	ChangeArchive ChangeKind = "archive"
	// ChangeAsset is a host's asset pull request.
	ChangeAsset ChangeKind = "asset"
	// ChangeOther is anything else.
	ChangeOther ChangeKind = "other"
)

// Change is one pull request merged, or proposed to merge, for a retry.
type Change struct {
	PR   int
	Kind ChangeKind
	// RunID is the run whose fix bead the pull request belongs to.
	RunID        string
	ChangedFiles []string
	// AddsMigration, AddsCompanion and AddsOperatorStep are set when the
	// change brings content the approval does not cover.
	AddsMigration, AddsCompanion, AddsOperatorStep bool
	// GateChange and Waiver are set by the supervisor's diagnosis.
	GateChange, Waiver bool
}

// RetryInput is what decides whether the next attempt may start.
type RetryInput struct {
	RunID string
	// Attempt is the attempt that failed; MaxAttempts the limit.
	Attempt, MaxAttempts int
	// Changes are everything merged since the last attempt.
	Changes []Change
	// GatePaths are the configured gate_paths globs.
	GatePaths []string
	// HumanHold is set when a person set the freeze or release_hold.
	HumanHold bool
}

// CheckChange applies the retry rule to one change before it merges for a
// retry: a fix pull request of this run, or an archive or asset commit, that
// adds no migration, companion or operator step and changes no gate or
// limit. Any stop means the hub does not merge it for the retry and asks.
func CheckChange(runID string, c Change, gatePaths []string) []Stop {
	var stops []Stop
	name := fmt.Sprintf("#%d", c.PR)
	switch c.Kind {
	case ChangeFix:
		if strings.TrimSpace(c.RunID) == "" || strings.TrimSpace(c.RunID) != strings.TrimSpace(runID) {
			stops = append(stops, stop(StopUnplanned, "%s is a fix for another run", name))
		}
	case ChangeArchive, ChangeAsset:
	default:
		stops = append(stops, stop(StopUnplanned, "%s is not a fix for this run", name))
	}
	if c.AddsMigration {
		stops = append(stops, stop(StopUnplanned, "%s adds a migration", name))
	}
	if c.AddsCompanion {
		stops = append(stops, stop(StopUnplanned, "%s adds a companion", name))
	}
	if c.AddsOperatorStep {
		stops = append(stops, stop(StopUnplanned, "%s adds an operator step", name))
	}
	if files := MatchGatePaths(gatePaths, c.ChangedFiles); len(files) > 0 {
		stops = append(stops, stop(StopGateChange, "%s changes gate paths %s", name, strings.Join(files, ", ")))
	} else if c.GateChange {
		stops = append(stops, stop(StopGateChange, "%s changes a gate or limit", name))
	}
	if c.Waiver {
		stops = append(stops, stop(StopWaiver, "%s waives a check", name))
	}
	return stops
}

// CheckRetry decides whether the next attempt starts without asking. It
// does when attempts are left, no person holds the release and every change
// passes CheckChange; then all gates, qualification and the soak run again
// and the promote approval carries over to the new head. Otherwise the run
// stops for a human with every reason found.
func CheckRetry(in RetryInput) Outcome {
	var stops []Stop
	if in.HumanHold {
		stops = append(stops, stop(StopHumanHold, "a person set the freeze or release hold"))
	}
	limit := in.MaxAttempts
	if limit < MinAttempts || limit > MaxAttemptLimit {
		limit = MaxAttemptLimit
	}
	if in.Attempt >= limit {
		stops = append(stops, stop(StopAttemptsExhausted, "attempt %d of %d failed", in.Attempt, limit))
	}
	for _, c := range in.Changes {
		stops = append(stops, CheckChange(in.RunID, c, in.GatePaths)...)
	}
	if len(stops) > 0 {
		return Outcome{State: StateNeedsHuman, Stops: stops}
	}
	return Outcome{State: StatePreparing}
}

// MatchGatePaths returns the files that match any gate_paths glob. "*", "?"
// and "[...]" match within one path component; a "**" component matches any
// number of components. Paths and patterns are compared slash-separated,
// with a leading "./" ignored.
func MatchGatePaths(patterns, files []string) []string {
	var out []string
	for _, f := range files {
		fc := splitPath(f)
		if len(fc) == 0 {
			continue
		}
		if slices.ContainsFunc(patterns, func(p string) bool {
			pc := splitPath(p)
			return len(pc) > 0 && matchComponents(pc, fc)
		}) {
			out = append(out, strings.Join(fc, "/"))
		}
	}
	return out
}

func splitPath(p string) []string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	var out []string
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." {
			out = append(out, c)
		}
	}
	return out
}

func matchComponents(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		for i := 0; i <= len(name); i++ {
			if matchComponents(pat[1:], name[i:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], name[0])
	return err == nil && ok && matchComponents(pat[1:], name[1:])
}
