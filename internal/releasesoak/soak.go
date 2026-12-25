// Package releasesoak implements the supervisor release control soak
// measurement contract (design §8): pre-rollout baseline collection, minute-by-
// minute signal sampling, missing-data extension and escalation, supervisor
// wake points, and supervisor extend/fail decisions.
//
// It performs no database writes and never transitions release run state on its
// own; the ReleaseController consumes the returned State and Decision values
// and is the sole writer of healthy/failed/escalated run outcomes.
//
// Missing data is never a pass: any enabled signal that cannot be read blocks
// healthy completion, extends the soak after 10 minutes of unreadability, and
// escalates once the soak reaches twice its planned length.
package releasesoak

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/releasecontrol"
)

// Default soak measurement parameters (design §8).
const (
	// DefaultBaselineWindow is the pre-rollout baseline observation window.
	DefaultBaselineWindow = 60 * time.Minute
	// DefaultSampleInterval is the post-rollout soak sampling cadence.
	DefaultSampleInterval = 1 * time.Minute
	// DefaultMissingDataThreshold is how long a signal may be unreadable
	// before the soak end is extended.
	DefaultMissingDataThreshold = 10 * time.Minute
	// DefaultWorkerGoneThreshold is how long a worker or supervisor that was
	// live at baseline may stay absent without a planned restart before failing.
	DefaultWorkerGoneThreshold = 10 * time.Minute
	// DefaultHealthConsecutiveFailures is the number of consecutive failed
	// service health probes that fails the soak.
	DefaultHealthConsecutiveFailures = 2
	// DefaultProbeConsecutiveFailures is the number of consecutive failed
	// configured probes that fails the soak.
	DefaultProbeConsecutiveFailures = 2
	// DefaultLogRateAllowancePerMin is the fixed WARN+ERROR lines/min allowance
	// above the baseline rate before the server log signal fails.
	DefaultLogRateAllowancePerMin = 1.0
	// DefaultBorderlineLogRatio is the fraction of the fixed log allowance at
	// which the server log signal becomes borderline.
	DefaultBorderlineLogRatio = 0.75
	// WakeKindSoakCheck is the wake kind sent to the supervisor at soak
	// milestones and on borderline signals (design §8, §10).
	WakeKindSoakCheck = "release-soak-check"
)

// SignalKind identifies one of the eight soak signals in design §8.
type SignalKind string

// Soak signal kinds.
const (
	SignalServiceHealth      SignalKind = "service_health"
	SignalRestarts           SignalKind = "restarts"
	SignalServerLog          SignalKind = "server_log"
	SignalWorkersSupervisors SignalKind = "workers_supervisors"
	SignalDrains             SignalKind = "drains"
	SignalStuckWork          SignalKind = "stuck_work"
	SignalAlerts             SignalKind = "alerts"
	SignalProbes             SignalKind = "probes"
)

// CoreSignals lists the seven always-on soak signals. SignalProbes is enabled
// automatically when a ProbeReader is configured or when listed explicitly.
var CoreSignals = []SignalKind{
	SignalServiceHealth,
	SignalRestarts,
	SignalServerLog,
	SignalWorkersSupervisors,
	SignalDrains,
	SignalStuckWork,
	SignalAlerts,
}

// Outcome is the soak verdict returned to the controller.
type Outcome string

// Soak outcomes. Only the hub's evaluator produces OutcomeHealthy.
const (
	OutcomeSoaking  Outcome = "soaking"
	OutcomeHealthy  Outcome = "healthy"
	OutcomeFailed   Outcome = "failed"
	OutcomeEscalate Outcome = "escalate"
)

// Terminal reports whether the soak has reached a final verdict.
func (o Outcome) Terminal() bool {
	return o == OutcomeHealthy || o == OutcomeFailed || o == OutcomeEscalate
}

// SignalHealthStatus is the latest observed status of one signal.
type SignalHealthStatus string

// Per-signal statuses.
const (
	StatusOK         SignalHealthStatus = "ok"
	StatusBorderline SignalHealthStatus = "borderline"
	StatusFailed     SignalHealthStatus = "failed"
	StatusMissing    SignalHealthStatus = "missing"
)

// WakeTrigger names why a release-soak-check wake is emitted.
type WakeTrigger string

// Supervisor soak wake triggers (design §8).
const (
	WakeStart      WakeTrigger = "start"
	WakeHalfway    WakeTrigger = "halfway"
	WakeEnd        WakeTrigger = "end"
	WakeBorderline WakeTrigger = "borderline"
)

// Wake is a release-soak-check wake for the controller to emit to the supervisor.
type Wake struct {
	Kind    string       `json:"kind"`
	Trigger WakeTrigger  `json:"trigger"`
	Signals []SignalKind `json:"signals,omitempty"`
	Message string       `json:"message"`
}

// Typed errors for supervisor soak actions.
var (
	// ErrInvalidReason is returned when soak extend or soak fail omits a reason.
	ErrInvalidReason = errors.New("releasesoak: reason is required")
	// ErrInvalidExtension is returned when soak extend asks for a non-positive duration.
	ErrInvalidExtension = errors.New("releasesoak: extension duration must be positive")
	// ErrExtendCapReached is returned when a supervisor extension would push
	// the soak past twice its planned length.
	ErrExtendCapReached = errors.New("releasesoak: soak cannot be extended beyond twice its planned length")
	// ErrSoakFinished is returned when soak extend or soak fail targets a soak
	// that has already reached a terminal verdict.
	ErrSoakFinished = errors.New("releasesoak: soak is already finished")
)

// Config tunes soak evaluation thresholds. Zero fields take design §8 defaults.
type Config struct {
	SampleInterval           time.Duration
	MissingDataThreshold     time.Duration
	WorkerGoneThreshold      time.Duration
	HealthConsecutiveFailure int
	ProbeConsecutiveFailure  int
	// LogRateAllowancePerMin is the fixed allowance added to the baseline
	// WARN+ERROR rate (lines/min). Negative values are clamped to 0; 0 uses
	// DefaultLogRateAllowancePerMin unless ZeroLogAllowance is true.
	LogRateAllowancePerMin float64
	ZeroLogAllowance       bool
	// BorderlineLogRatio is the fraction of LogRateAllowancePerMin (0..1) above
	// baseline that triggers a borderline wake. Defaults to DefaultBorderlineLogRatio.
	BorderlineLogRatio float64
	// EnabledSignals overrides the default signal set when non-empty.
	EnabledSignals []SignalKind
}

func (c Config) normalized(hasProbeReader bool) Config {
	out := c
	if out.SampleInterval <= 0 {
		out.SampleInterval = DefaultSampleInterval
	}
	if out.MissingDataThreshold <= 0 {
		out.MissingDataThreshold = DefaultMissingDataThreshold
	}
	if out.WorkerGoneThreshold <= 0 {
		out.WorkerGoneThreshold = DefaultWorkerGoneThreshold
	}
	if out.HealthConsecutiveFailure <= 0 {
		out.HealthConsecutiveFailure = DefaultHealthConsecutiveFailures
	}
	if out.ProbeConsecutiveFailure <= 0 {
		out.ProbeConsecutiveFailure = DefaultProbeConsecutiveFailures
	}
	if out.ZeroLogAllowance {
		out.LogRateAllowancePerMin = 0
	} else if out.LogRateAllowancePerMin <= 0 {
		out.LogRateAllowancePerMin = DefaultLogRateAllowancePerMin
	}
	if out.BorderlineLogRatio <= 0 || out.BorderlineLogRatio >= 1 {
		out.BorderlineLogRatio = DefaultBorderlineLogRatio
	}
	if len(out.EnabledSignals) == 0 {
		out.EnabledSignals = slices.Clone(CoreSignals)
		if hasProbeReader {
			out.EnabledSignals = append(out.EnabledSignals, SignalProbes)
		}
	}
	return out
}

// SignalState tracks the persisted status of one soak signal across samples.
type SignalState struct {
	Status          SignalHealthStatus `json:"status"`
	Detail          string             `json:"detail,omitempty"`
	EverRead        bool               `json:"everRead"`
	LastReadAt      *time.Time         `json:"lastReadAt,omitempty"`
	UnreadableSince *time.Time         `json:"unreadableSince,omitempty"`
	BorderlineWoken bool               `json:"borderlineWoken,omitempty"`
}

// RepoDrainState tracks whether a repository had workable beads across the
// whole soak and whether it closed any bead or completed any lease.
type RepoDrainState struct {
	Samples             int  `json:"samples"`
	WorkableEverySample bool `json:"workableEverySample"`
	MadeProgress        bool `json:"madeProgress"`
}

// ExtensionRecord records one supervisor or missing-data soak extension.
type ExtensionRecord struct {
	By     time.Duration `json:"by"`
	Reason string        `json:"reason"`
	Actor  string        `json:"actor"`
	At     time.Time     `json:"at"`
}

// State is the persisted soak state stored in hub_release_runs.soak_json so a
// hub restart mid-soak continues without losing counters, extensions, or wake
// deduplication.
type State struct {
	Outcome        Outcome        `json:"outcome"`
	Reason         string         `json:"reason,omitempty"`
	FailedSignal   SignalKind     `json:"failedSignal,omitempty"`
	StartedAt      time.Time      `json:"startedAt"`
	PlannedMinutes int            `json:"plannedMinutes"`
	EndAt          time.Time      `json:"endAt"`
	MaxEndAt       time.Time      `json:"maxEndAt"`
	LastSampleAt   *time.Time     `json:"lastSampleAt,omitempty"`
	SampleCount    int            `json:"sampleCount"`
	VerifiedProc   ProcessReading `json:"verifiedProcess,omitempty"`

	ConsecutiveHealthFailures  int                         `json:"consecutiveHealthFailures,omitempty"`
	HealthRecoveryPassesNeeded int                         `json:"healthRecoveryPassesNeeded,omitempty"`
	ConsecutiveProbeFailures   map[string]int              `json:"consecutiveProbeFailures,omitempty"`
	ProbeRecoveryPassesNeeded  map[string]int              `json:"probeRecoveryPassesNeeded,omitempty"`
	MissingClientsSince        map[string]time.Time        `json:"missingClientsSince,omitempty"`
	Drains                     map[string]RepoDrainState   `json:"drains,omitempty"`
	Signals                    map[SignalKind]*SignalState `json:"signals,omitempty"`

	MissingExtendActive bool      `json:"missingExtendActive,omitempty"`
	MissingExtendLastAt time.Time `json:"missingExtendLastAt,omitempty"`
	MaxEndConfirmUsed   bool      `json:"maxEndConfirmUsed,omitempty"`

	StartWakeSent   bool `json:"startWakeSent,omitempty"`
	HalfwayWakeSent bool `json:"halfwayWakeSent,omitempty"`
	EndWakeSent     bool `json:"endWakeSent,omitempty"`

	Extensions []ExtensionRecord `json:"extensions,omitempty"`
}

// PlannedDuration returns the initial planned soak length.
func (s State) PlannedDuration() time.Duration {
	mins := s.PlannedMinutes
	if mins <= 0 {
		mins = releasecontrol.DefaultSoakMinutes
	}
	return time.Duration(mins) * time.Minute
}

// RemainingExtendBudget returns how much more time the soak may be extended
// before hitting twice its planned length.
func (s State) RemainingExtendBudget() time.Duration {
	if s.MaxEndAt.IsZero() || s.EndAt.IsZero() {
		return 0
	}
	rem := s.MaxEndAt.Sub(s.EndAt)
	if rem < 0 {
		return 0
	}
	return rem
}

// Decision is the output of evaluating one soak tick or applying a supervisor
// soak action. The controller consumes it to update run state and emit wakes.
type Decision struct {
	Outcome      Outcome       `json:"outcome"`
	Reason       string        `json:"reason,omitempty"`
	FailedSignal SignalKind    `json:"failedSignal,omitempty"`
	Wakes        []Wake        `json:"wakes,omitempty"`
	ExtendedBy   time.Duration `json:"extendedBy,omitempty"`
	EndAt        time.Time     `json:"endAt"`
	MaxEndAt     time.Time     `json:"maxEndAt"`
}

// NewState initializes soak State for a rollout verified at startedAt with
// plannedMinutes (defaulting to releasecontrol.DefaultSoakMinutes when <= 0).
func NewState(startedAt time.Time, plannedMinutes int, verified ProcessReading) State {
	startedAt = startedAt.UTC()
	if plannedMinutes <= 0 {
		plannedMinutes = releasecontrol.DefaultSoakMinutes
	}
	planned := time.Duration(plannedMinutes) * time.Minute
	return State{
		Outcome:             OutcomeSoaking,
		StartedAt:           startedAt,
		PlannedMinutes:      plannedMinutes,
		EndAt:               startedAt.Add(planned),
		MaxEndAt:            startedAt.Add(2 * planned),
		VerifiedProc:        verified,
		MissingClientsSince: make(map[string]time.Time),
		Drains:              make(map[string]RepoDrainState),
		Signals:             make(map[SignalKind]*SignalState),
	}
}

// ApplyExtend applies a supervisor `soak extend` request (design §8).
// Extensions require a non-empty reason, a positive duration, an active
// (non-terminal) soak, and must not exceed twice the planned length in total.
func ApplyExtend(state State, by time.Duration, reason, actor string, now time.Time) (State, Decision, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return state, Decision{}, ErrInvalidReason
	}
	if by <= 0 {
		return state, Decision{}, ErrInvalidExtension
	}
	if state.Outcome.Terminal() {
		return state, Decision{}, fmt.Errorf("%w: outcome is %s", ErrSoakFinished, state.Outcome)
	}
	next := state.clone()
	next.ensureBounds()
	newEnd := next.EndAt.Add(by)
	if newEnd.After(next.MaxEndAt) {
		return state, Decision{}, fmt.Errorf("%w: requested %s exceeds remaining cap %s",
			ErrExtendCapReached, by, next.RemainingExtendBudget())
	}
	next.EndAt = newEnd
	next.Extensions = append(next.Extensions, ExtensionRecord{
		By:     by,
		Reason: reason,
		Actor:  strings.TrimSpace(actor),
		At:     now.UTC(),
	})
	return next, Decision{
		Outcome:    OutcomeSoaking,
		Reason:     fmt.Sprintf("soak extended by %s: %s", by, reason),
		ExtendedBy: by,
		EndAt:      next.EndAt,
		MaxEndAt:   next.MaxEndAt,
	}, nil
}

// ApplyFail applies a supervisor `soak fail` request (design §8). Failing
// requires a non-empty reason and an active (non-terminal) soak.
func ApplyFail(state State, reason, actor string, now time.Time) (State, Decision, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return state, Decision{}, ErrInvalidReason
	}
	if state.Outcome.Terminal() {
		return state, Decision{}, fmt.Errorf("%w: outcome is %s", ErrSoakFinished, state.Outcome)
	}
	next := state.clone()
	next.ensureBounds()
	next.Outcome = OutcomeFailed
	if actor = strings.TrimSpace(actor); actor != "" {
		next.Reason = fmt.Sprintf("supervisor (%s) failed soak: %s", actor, reason)
	} else {
		next.Reason = fmt.Sprintf("supervisor failed soak: %s", reason)
	}
	t := now.UTC()
	next.LastSampleAt = &t
	return next, Decision{
		Outcome:  OutcomeFailed,
		Reason:   next.Reason,
		EndAt:    next.EndAt,
		MaxEndAt: next.MaxEndAt,
	}, nil
}

func (s *State) ensureBounds() {
	if s.Outcome == "" {
		s.Outcome = OutcomeSoaking
	}
	planned := s.PlannedDuration()
	if s.EndAt.IsZero() && !s.StartedAt.IsZero() {
		s.EndAt = s.StartedAt.Add(planned)
	}
	if s.MaxEndAt.IsZero() && !s.StartedAt.IsZero() {
		s.MaxEndAt = s.StartedAt.Add(2 * planned)
	}
	if s.MissingClientsSince == nil {
		s.MissingClientsSince = make(map[string]time.Time)
	}
	if s.Drains == nil {
		s.Drains = make(map[string]RepoDrainState)
	}
	if s.Signals == nil {
		s.Signals = make(map[SignalKind]*SignalState)
	}
}

func (s State) clone() State {
	out := s
	if s.LastSampleAt != nil {
		t := *s.LastSampleAt
		out.LastSampleAt = &t
	}
	if s.MissingClientsSince != nil {
		out.MissingClientsSince = make(map[string]time.Time, len(s.MissingClientsSince))
		for k, v := range s.MissingClientsSince {
			out.MissingClientsSince[k] = v
		}
	}
	if s.ConsecutiveProbeFailures != nil {
		out.ConsecutiveProbeFailures = make(map[string]int, len(s.ConsecutiveProbeFailures))
		for k, v := range s.ConsecutiveProbeFailures {
			out.ConsecutiveProbeFailures[k] = v
		}
	}
	if s.ProbeRecoveryPassesNeeded != nil {
		out.ProbeRecoveryPassesNeeded = make(map[string]int, len(s.ProbeRecoveryPassesNeeded))
		for k, v := range s.ProbeRecoveryPassesNeeded {
			out.ProbeRecoveryPassesNeeded[k] = v
		}
	}
	if s.Drains != nil {
		out.Drains = make(map[string]RepoDrainState, len(s.Drains))
		for k, v := range s.Drains {
			out.Drains[k] = v
		}
	}
	if s.Signals != nil {
		out.Signals = make(map[SignalKind]*SignalState, len(s.Signals))
		for k, v := range s.Signals {
			if v == nil {
				continue
			}
			cp := *v
			if v.LastReadAt != nil {
				t := *v.LastReadAt
				cp.LastReadAt = &t
			}
			if v.UnreadableSince != nil {
				t := *v.UnreadableSince
				cp.UnreadableSince = &t
			}
			out.Signals[k] = &cp
		}
	}
	out.Extensions = slices.Clone(s.Extensions)
	return out
}

// MarshalState encodes soak state for hub_release_runs.soak_json.
func MarshalState(s State) (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// UnmarshalState decodes soak state from hub_release_runs.soak_json.
func UnmarshalState(raw string) (State, error) {
	var s State
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return State{}, err
	}
	s.ensureBounds()
	return s, nil
}

// MarshalBaseline encodes a baseline for hub_release_runs.baseline_json.
func MarshalBaseline(b Baseline) (string, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// UnmarshalBaseline decodes a baseline from hub_release_runs.baseline_json.
func UnmarshalBaseline(raw string) (Baseline, error) {
	var b Baseline
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "{}" {
		return b, nil
	}
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		return Baseline{}, err
	}
	return b, nil
}
