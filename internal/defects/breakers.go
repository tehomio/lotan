package defects

import "time"

// Breaker defaults, matching the [supervisor.defects] configuration defaults.
const (
	DefaultMaxOpenDefects     = 5
	DefaultMaxDailyAutoPRs    = 3
	DefaultStormWindow        = 5 * time.Minute
	DefaultStormThreshold     = 10
	DefaultStormCooldown      = 30 * time.Minute
	DefaultMaxFixAttempts     = 2
	DefaultRecurrenceWindow   = 168 * time.Hour
	DefaultSoakErrorThreshold = 1
)

func orInt(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func orDuration(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

// ---- Breaker 1: repro-or-stop ----

// ReproInput is the state of a build claiming a defect bead.
type ReproInput struct {
	// Required is true when the bead carries defect:repro-required.
	Required bool
	// Reproduced is true when a red-first test reproduced the failure
	// deterministically from the sanitized telemetry.
	Reproduced bool
}

// ReproDecision is the ReproGate verdict.
type ReproDecision struct {
	// Proceed is false when the run must make zero production edits.
	Proceed bool
	// Labels to add to the bead when stopping.
	Labels []string
	// Reason is a stable machine-readable reason.
	Reason string
}

// ReproGate fails closed: a repro-required defect that has not been
// reproduced may not be patched speculatively.
func ReproGate(in ReproInput) ReproDecision {
	switch {
	case !in.Required:
		return ReproDecision{Proceed: true, Reason: "repro-not-required"}
	case in.Reproduced:
		return ReproDecision{Proceed: true, Reason: "reproduced"}
	default:
		return ReproDecision{Labels: []string{LabelNeedsHuman}, Reason: "repro-failed"}
	}
}

// ---- Breaker 2: per-repo caps ----

// CapsInput is the repo's current defect load and its limits; a zero limit
// selects the default.
type CapsInput struct {
	OpenDefects     int
	DailyAutoPRs    int
	MaxOpenDefects  int
	MaxDailyAutoPRs int
}

// CapsDecision is the RepoCaps verdict.
type CapsDecision struct {
	// Allowed is false when new auto-drains are suppressed.
	Allowed bool
	// Reason is ReasonCapReached when suppressed.
	Reason string
	// Cap names the tripped cap: "open-defects" or "daily-auto-prs".
	Cap string
}

// RepoCaps suppresses a new auto-drain once openDefects >= max_open_defects or
// dailyAutoPRs >= max_daily_auto_prs.
func RepoCaps(in CapsInput) CapsDecision {
	if in.OpenDefects >= orInt(in.MaxOpenDefects, DefaultMaxOpenDefects) {
		return CapsDecision{Reason: ReasonCapReached, Cap: "open-defects"}
	}
	if in.DailyAutoPRs >= orInt(in.MaxDailyAutoPRs, DefaultMaxDailyAutoPRs) {
		return CapsDecision{Reason: ReasonCapReached, Cap: "daily-auto-prs"}
	}
	return CapsDecision{Allowed: true}
}

// ---- Breaker 3: deploy-soak collapse and storm pause ----

// SoakWindow is the active deploy soak an alert may correlate to.
type SoakWindow struct {
	SoakID         string
	DeploySHA      string
	Status         SoakStatus
	ErrorCount     int
	ErrorThreshold int
	StartedAt      time.Time
	EndsAt         time.Time
}

// SoakInput is one firing event against a soak window.
type SoakInput struct {
	Soak SoakWindow
	// EventAt is the event's occurred_at; EventDeploySHA its deploy_sha, if any.
	EventAt        time.Time
	EventDeploySHA string
}

// SoakDecision is the SoakCollapse verdict.
type SoakDecision struct {
	// Correlated is true when the event collapses onto the deploy-regression
	// defect of the active soak instead of becoming its own defect.
	Correlated bool
	// ErrorCount is the soak's error count after this event.
	ErrorCount int
	// TriggerRollback is true once ErrorCount reaches the error threshold.
	TriggerRollback bool
}

// SoakCollapse correlates an event to an active (verifying or soaking) deploy
// window: the event must fall inside [StartedAt, EndsAt] and, when it names a
// deploy_sha, name the soaking one. Correlated events increment the error count
// and trip a rollback at the threshold.
func SoakCollapse(in SoakInput) SoakDecision {
	s := in.Soak
	none := SoakDecision{ErrorCount: s.ErrorCount}
	if s.Status != SoakSoaking && s.Status != SoakVerifying {
		return none
	}
	if in.EventAt.Before(s.StartedAt) || (!s.EndsAt.IsZero() && in.EventAt.After(s.EndsAt)) {
		return none
	}
	if in.EventDeploySHA != "" && in.EventDeploySHA != s.DeploySHA {
		return none
	}
	count := s.ErrorCount + 1
	return SoakDecision{
		Correlated:      true,
		ErrorCount:      count,
		TriggerRollback: count >= orInt(s.ErrorThreshold, DefaultSoakErrorThreshold),
	}
}

// Sighting is one defect fingerprint seen at a time.
type Sighting struct {
	Fingerprint string
	At          time.Time
}

// StormInput is the sliding-window state of a repo.
type StormInput struct {
	Now time.Time
	// Seen are recent sightings; those outside the window are ignored.
	Seen []Sighting
	// Window, Threshold and Cooldown select defaults when zero.
	Window    time.Duration
	Threshold int
	Cooldown  time.Duration
	// Paused and PausedAt carry the repo's stored storm_paused state.
	Paused   bool
	PausedAt time.Time
}

// StormDecision is the StormBreaker verdict.
type StormDecision struct {
	// Paused is the repo's storm_paused state after this evaluation.
	Paused bool
	// Tripped is true only on the evaluation that enters the paused state, so
	// exactly one defect-storm-paused wake is emitted per storm.
	Tripped bool
	// Resumed is true when the cooldown expired on this evaluation.
	Resumed bool
	// Distinct is the number of distinct fingerprints in the window.
	Distinct int
}

// StormBreaker pauses new drains once Threshold distinct fingerprints land
// within Window, and resumes after Cooldown. A resume evaluation does not
// recount the window, so a still-hot window cannot re-trip in the same call.
// An operator resume is the caller clearing the stored state.
func StormBreaker(in StormInput) StormDecision {
	window := orDuration(in.Window, DefaultStormWindow)
	threshold := orInt(in.Threshold, DefaultStormThreshold)
	cooldown := orDuration(in.Cooldown, DefaultStormCooldown)

	if in.Paused {
		if in.Now.Sub(in.PausedAt) >= cooldown {
			return StormDecision{Resumed: true}
		}
		return StormDecision{Paused: true, Distinct: distinctSince(in.Seen, in.Now, window)}
	}
	n := distinctSince(in.Seen, in.Now, window)
	if n >= threshold {
		return StormDecision{Paused: true, Tripped: true, Distinct: n}
	}
	return StormDecision{Distinct: n}
}

// distinctSince counts distinct fingerprints with At in [now-window, now].
func distinctSince(seen []Sighting, now time.Time, window time.Duration) int {
	cut := now.Add(-window)
	set := make(map[string]struct{}, len(seen))
	for _, s := range seen {
		if s.At.Before(cut) || s.At.After(now) {
			continue
		}
		set[s.Fingerprint] = struct{}{}
	}
	return len(set)
}

// ---- Breaker 4: oscillation and failed rollback ----

// RecurrenceInput is a defect's fix history and a new firing event for it.
type RecurrenceInput struct {
	// FixDeployedAt is when fix_deploy_sha deployed; zero when no fix has.
	FixDeployedAt time.Time
	FixAttempts   int
	// MaxFixAttempts and RecurrenceWindow select defaults when zero.
	MaxFixAttempts   int
	RecurrenceWindow time.Duration
	// EventAt is when the recurrence was observed.
	EventAt time.Time
}

// RecurrenceDecision is the RecurrenceBreaker verdict.
type RecurrenceDecision struct {
	// Oscillating is true when autonomous drains for the fingerprint must stop
	// and the defect escalate needs-human (wake defect-oscillation).
	Oscillating bool
	// Reason is "max-fix-attempts" or "recurred-after-fix".
	Reason string
}

// RecurrenceBreaker trips when a fingerprint reaches max_fix_attempts or
// fires again after its fix deployed, within the recurrence window.
func RecurrenceBreaker(in RecurrenceInput) RecurrenceDecision {
	if in.FixAttempts >= orInt(in.MaxFixAttempts, DefaultMaxFixAttempts) {
		return RecurrenceDecision{Oscillating: true, Reason: "max-fix-attempts"}
	}
	if in.FixDeployedAt.IsZero() || !in.EventAt.After(in.FixDeployedAt) {
		return RecurrenceDecision{}
	}
	if in.EventAt.Sub(in.FixDeployedAt) <= orDuration(in.RecurrenceWindow, DefaultRecurrenceWindow) {
		return RecurrenceDecision{Oscillating: true, Reason: "recurred-after-fix"}
	}
	return RecurrenceDecision{}
}

// RollbackOutcome is what a runtime or host rollback attempt reported.
type RollbackOutcome struct {
	// CommandOK is true when the rollback command (or host restore) succeeded.
	CommandOK bool
	// VerifyRan is true when a post-rollback verify or healthcheck ran;
	// VerifyOK is its result.
	VerifyRan bool
	VerifyOK  bool
}

// RollbackDecision is the FailedRollbackBreaker verdict.
type RollbackDecision struct {
	// Failed is true when the rollback or its re-verification failed.
	Failed bool
	// SoakStatus is the status the soak must be recorded as.
	SoakStatus SoakStatus
	// Wake is WakeRollbackFailed when Failed.
	Wake string
	// HaltRepo is true when autonomous actions for the repo must stop and the
	// deploy and release holds stay set.
	HaltRepo bool
}

// FailedRollbackBreaker halts the repo when the rollback command fails or its
// post-rollback verification fails.
func FailedRollbackBreaker(out RollbackOutcome) RollbackDecision {
	if !out.CommandOK || (out.VerifyRan && !out.VerifyOK) {
		return RollbackDecision{Failed: true, SoakStatus: SoakRollbackFailed, Wake: WakeRollbackFailed, HaltRepo: true}
	}
	return RollbackDecision{SoakStatus: SoakRolledBack}
}
