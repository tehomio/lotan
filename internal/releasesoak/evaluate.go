package releasesoak

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Evaluator samples soak signals and produces verdicts, wake points, and
// missing-data extensions without mutating release run state.
type Evaluator struct {
	Config Config
	Now    func() time.Time
}

// NewEvaluator constructs an Evaluator with default time.Now when Now is nil.
func NewEvaluator(cfg Config) *Evaluator {
	return &Evaluator{Config: cfg, Now: time.Now}
}

func (e *Evaluator) now() time.Time {
	if e != nil && e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// Evaluate reads one sample from sources at the current clock time and
// evaluates it against baseline and state.
func (e *Evaluator) Evaluate(ctx context.Context, state State, baseline Baseline, sources Sources) (State, Decision) {
	cfg := e.Config.normalized(sources.Probes != nil)
	if _, ok := ProbeMinCreatedAt(ctx); !ok && !state.StartedAt.IsZero() {
		ctx = WithProbeMinCreatedAt(ctx, state.StartedAt)
	}
	sample := ReadSample(ctx, sources, cfg.SampleInterval, cfg.EnabledSignals)
	return e.EvaluateSample(state, baseline, sample, e.now(), sources.Probes != nil)
}

// EvaluateSample evaluates a pre-read Sample against state and baseline at now.
// hasProbeReader controls whether SignalProbes is included when
// Config.EnabledSignals is empty.
func (e *Evaluator) EvaluateSample(state State, baseline Baseline, sample Sample, now time.Time, hasProbeReader bool) (State, Decision) {
	now = now.UTC()
	cfg := e.Config.normalized(hasProbeReader)
	next := state.clone()
	next.ensureBounds()

	if next.Outcome.Terminal() {
		return next, Decision{
			Outcome:      next.Outcome,
			Reason:       next.Reason,
			FailedSignal: next.FailedSignal,
			EndAt:        next.EndAt,
			MaxEndAt:     next.MaxEndAt,
		}
	}

	next.SampleCount++
	next.LastSampleAt = &now

	var (
		wakes            []Wake
		newBorderlines   []SignalKind
		borderlineDetail []string
		failedSignal     SignalKind
		failReason       string
	)

	if !next.StartWakeSent {
		next.StartWakeSent = true
		wakes = append(wakes, Wake{
			Kind:    WakeKindSoakCheck,
			Trigger: WakeStart,
			Message: fmt.Sprintf("soak started; planned end %s", next.EndAt.Format(time.RFC3339)),
		})
	}

	recordFail := func(sig SignalKind, reason string) {
		if failedSignal == "" {
			failedSignal = sig
			failReason = reason
		}
		ss := next.signalState(sig)
		ss.Status = StatusFailed
		ss.Detail = reason
		ss.BorderlineWoken = false
	}

	recordBorderline := func(sig SignalKind, detail string) {
		ss := next.signalState(sig)
		ss.Status = StatusBorderline
		ss.Detail = detail
		if !ss.BorderlineWoken {
			ss.BorderlineWoken = true
			newBorderlines = append(newBorderlines, sig)
			borderlineDetail = append(borderlineDetail, fmt.Sprintf("%s: %s", sig, detail))
		}
	}

	recordOK := func(sig SignalKind, detail string) {
		ss := next.signalState(sig)
		ss.Status = StatusOK
		ss.Detail = detail
		ss.BorderlineWoken = false
	}

	recordMissing := func(sig SignalKind, detail string) {
		ss := next.signalState(sig)
		ss.Status = StatusMissing
		ss.Detail = detail
		if ss.UnreadableSince == nil {
			t := now
			ss.UnreadableSince = &t
		}
	}

	// 1. Evaluate each enabled signal.
	for _, sig := range cfg.EnabledSignals {
		ss := next.signalState(sig)
		if err := sample.Errors[sig]; err != nil {
			if sig == SignalProbes && len(sample.Probes) > 0 {
				if failed, _ := updateProbeFailures(&next, sample.Probes, cfg.ProbeConsecutiveFailure); len(failed) > 0 {
					slices.Sort(failed)
					recordFail(sig, "configured probe failed: "+strings.Join(failed, ", "))
					continue
				}
			}
			recordMissing(sig, err.Error())
			continue
		}
		if requiresBaseline(sig) && !baseline.HasReading(sig) {
			recordMissing(sig, "baseline had no readable samples for "+string(sig))
			continue
		}
		if sig == SignalRestarts && strings.TrimSpace(sample.Process.BootID) == "" && sample.Process.StartedAt.IsZero() {
			recordMissing(sig, "process reading missing boot ID and start time")
			continue
		}
		if sig == SignalProbes && len(sample.Probes) == 0 {
			recordMissing(sig, "probe reader returned no probe readings")
			continue
		}
		t := now
		ss.EverRead = true
		ss.LastReadAt = &t
		ss.UnreadableSince = nil

		switch sig {
		case SignalServiceHealth:
			if sample.Health.Healthy {
				next.ConsecutiveHealthFailures = 0
				if next.HealthRecoveryPassesNeeded > 0 {
					next.HealthRecoveryPassesNeeded--
				}
				recordOK(sig, sample.Health.Detail)
			} else {
				next.ConsecutiveHealthFailures++
				next.HealthRecoveryPassesNeeded = cfg.HealthConsecutiveFailure
				detail := strings.TrimSpace(sample.Health.Detail)
				if detail == "" {
					detail = "health probe failed"
				}
				if next.ConsecutiveHealthFailures >= cfg.HealthConsecutiveFailure {
					recordFail(sig, fmt.Sprintf("service health failed %d probes in a row: %s", next.ConsecutiveHealthFailures, detail))
				} else {
					recordBorderline(sig, fmt.Sprintf("service health probe failed (%d/%d): %s", next.ConsecutiveHealthFailures, cfg.HealthConsecutiveFailure, detail))
				}
			}

		case SignalRestarts:
			if next.VerifiedProc.BootID == "" && next.VerifiedProc.StartedAt.IsZero() {
				next.VerifiedProc = sample.Process
				recordOK(sig, "recorded initial post-rollout process")
				continue
			}
			restarted := false
			var detail string
			if sample.Process.BootID != "" && next.VerifiedProc.BootID != "" && sample.Process.BootID != next.VerifiedProc.BootID {
				restarted = true
				detail = fmt.Sprintf("hub restarted after verified rollout (boot %q -> %q)", next.VerifiedProc.BootID, sample.Process.BootID)
			} else if !sample.Process.StartedAt.IsZero() && !next.VerifiedProc.StartedAt.IsZero() && sample.Process.StartedAt.After(next.VerifiedProc.StartedAt) {
				restarted = true
				detail = fmt.Sprintf("hub restarted after verified rollout (started %s > %s)",
					sample.Process.StartedAt.UTC().Format(time.RFC3339),
					next.VerifiedProc.StartedAt.UTC().Format(time.RFC3339))
			}
			if restarted {
				recordFail(sig, detail)
			} else {
				recordOK(sig, "no restart since verified rollout")
			}

		case SignalServerLog:
			limit := baseline.LogWarnErrorPerMin + cfg.LogRateAllowancePerMin
			if sample.LogRate > limit {
				recordFail(sig, fmt.Sprintf("server WARN/ERROR rate %.2f/min exceeds limit %.2f/min (baseline %.2f + allowance %.2f)",
					sample.LogRate, limit, baseline.LogWarnErrorPerMin, cfg.LogRateAllowancePerMin))
			} else if cfg.LogRateAllowancePerMin > 0 && sample.LogRate > baseline.LogWarnErrorPerMin+cfg.BorderlineLogRatio*cfg.LogRateAllowancePerMin {
				recordBorderline(sig, fmt.Sprintf("server WARN/ERROR rate %.2f/min approaching limit %.2f/min", sample.LogRate, limit))
			} else {
				recordOK(sig, fmt.Sprintf("rate %.2f/min <= %.2f/min", sample.LogRate, limit))
			}

		case SignalWorkersSupervisors:
			liveSet := stringSet(sample.Clients.Live)
			plannedSet := stringSet(sample.Clients.PlannedRestart)
			var goneFailed, goneBorderline []string
			for _, id := range baseline.LiveClients {
				if _, ok := liveSet[id]; ok {
					delete(next.MissingClientsSince, id)
					continue
				}
				if _, ok := plannedSet[id]; ok {
					delete(next.MissingClientsSince, id)
					continue
				}
				since, ok := next.MissingClientsSince[id]
				if !ok {
					since = now
					next.MissingClientsSince[id] = since
				}
				absentFor := now.Sub(since)
				if absentFor >= cfg.WorkerGoneThreshold {
					goneFailed = append(goneFailed, fmt.Sprintf("%s (gone %s)", id, absentFor.Round(time.Second)))
				} else if absentFor >= cfg.WorkerGoneThreshold/2 {
					goneBorderline = append(goneBorderline, fmt.Sprintf("%s (gone %s)", id, absentFor.Round(time.Second)))
				}
			}
			switch {
			case len(goneFailed) > 0:
				slices.Sort(goneFailed)
				recordFail(sig, "baseline worker/supervisor missing without planned restart: "+strings.Join(goneFailed, ", "))
			case len(goneBorderline) > 0:
				slices.Sort(goneBorderline)
				recordBorderline(sig, "baseline worker/supervisor absent: "+strings.Join(goneBorderline, ", "))
			default:
				recordOK(sig, "all baseline workers/supervisors accounted for")
			}

		case SignalDrains:
			for _, r := range sample.Drains {
				repo := strings.TrimSpace(r.Repo)
				if repo == "" {
					continue
				}
				ds := next.Drains[repo]
				if ds.Samples == 0 {
					ds.WorkableEverySample = r.WorkableBeads > 0
				} else if r.WorkableBeads <= 0 {
					ds.WorkableEverySample = false
				}
				if r.BeadsClosed > 0 || r.LeasesCompleted > 0 {
					ds.MadeProgress = true
				}
				ds.Samples++
				next.Drains[repo] = ds
			}
			stalledRepos := stalledDrainRepos(next.Drains)
			halfwayAt := next.StartedAt.Add(next.PlannedDuration() / 2)
			if len(stalledRepos) > 0 && !now.Before(halfwayAt) {
				recordBorderline(sig, "no drain progress yet in repos with workable beads: "+strings.Join(stalledRepos, ", "))
			} else {
				recordOK(sig, "drains observed")
			}

		case SignalStuckWork:
			var breaches []string
			if sample.StuckWork.Stalled > baseline.StuckWork.Stalled {
				breaches = append(breaches, fmt.Sprintf("stalled %d > baseline %d", sample.StuckWork.Stalled, baseline.StuckWork.Stalled))
			}
			if sample.StuckWork.Exhausted > baseline.StuckWork.Exhausted {
				breaches = append(breaches, fmt.Sprintf("exhausted %d > baseline %d", sample.StuckWork.Exhausted, baseline.StuckWork.Exhausted))
			}
			if sample.StuckWork.Overdue > baseline.StuckWork.Overdue {
				breaches = append(breaches, fmt.Sprintf("overdue %d > baseline %d", sample.StuckWork.Overdue, baseline.StuckWork.Overdue))
			}
			if sample.StuckWork.OverdueAcceptance > baseline.StuckWork.OverdueAcceptance {
				breaches = append(breaches, fmt.Sprintf("overdue acceptance %d > baseline %d", sample.StuckWork.OverdueAcceptance, baseline.StuckWork.OverdueAcceptance))
			}
			if len(breaches) > 0 {
				recordFail(sig, "stuck work above baseline: "+strings.Join(breaches, ", "))
			} else {
				recordOK(sig, "stuck work within baseline")
			}

		case SignalAlerts:
			baseAlerts := stringSet(baseline.ActiveAlertIDs)
			var newAlerts []string
			for _, al := range sample.Alerts {
				id := strings.TrimSpace(al.ID)
				if id == "" {
					continue
				}
				if _, existed := baseAlerts[id]; !existed {
					label := id
					if t := strings.TrimSpace(al.Title); t != "" {
						label += " (" + t + ")"
					}
					newAlerts = append(newAlerts, label)
				}
			}
			if len(newAlerts) > 0 {
				slices.Sort(newAlerts)
				recordFail(sig, "new alert or defect for released service: "+strings.Join(newAlerts, ", "))
			} else {
				recordOK(sig, "no new alerts")
			}

		case SignalProbes:
			failedProbes, borderlineProbes := updateProbeFailures(&next, sample.Probes, cfg.ProbeConsecutiveFailure)
			switch {
			case len(failedProbes) > 0:
				slices.Sort(failedProbes)
				recordFail(sig, "configured probe failed: "+strings.Join(failedProbes, ", "))
			case len(borderlineProbes) > 0:
				slices.Sort(borderlineProbes)
				recordBorderline(sig, "configured probe failed: "+strings.Join(borderlineProbes, ", "))
			default:
				recordOK(sig, "all configured probes passed")
			}
		}
	}

	// 2. Immediate signal failure ends the soak right away.
	if failedSignal != "" {
		next.Outcome = OutcomeFailed
		next.FailedSignal = failedSignal
		next.Reason = failReason
		return next, Decision{
			Outcome:      OutcomeFailed,
			Reason:       failReason,
			FailedSignal: failedSignal,
			Wakes:        wakes,
			EndAt:        next.EndAt,
			MaxEndAt:     next.MaxEndAt,
		}
	}

	// 3. Missing-data tracking, extension, and escalation (design §8).
	var (
		unreadableSignals []SignalKind
		neverReadSignals  []SignalKind
		maxUnreadable     time.Duration
	)
	for _, sig := range cfg.EnabledSignals {
		ss := next.signalState(sig)
		if ss.UnreadableSince != nil {
			unreadableSignals = append(unreadableSignals, sig)
			if d := now.Sub(*ss.UnreadableSince); d > maxUnreadable {
				maxUnreadable = d
			}
		}
		if !ss.EverRead {
			neverReadSignals = append(neverReadSignals, sig)
		}
	}

	var extendedBy time.Duration
	if maxUnreadable >= cfg.MissingDataThreshold {
		var delta time.Duration
		if !next.MissingExtendActive {
			delta = maxUnreadable
			next.MissingExtendActive = true
			next.MissingExtendLastAt = now
		} else {
			delta = now.Sub(next.MissingExtendLastAt)
			next.MissingExtendLastAt = now
		}
		if delta > 0 && next.EndAt.Before(next.MaxEndAt) {
			newEnd := next.EndAt.Add(delta)
			if newEnd.After(next.MaxEndAt) {
				newEnd = next.MaxEndAt
			}
			extendedBy = newEnd.Sub(next.EndAt)
			if extendedBy > 0 {
				next.EndAt = newEnd
				next.Extensions = append(next.Extensions, ExtensionRecord{
					By:     extendedBy,
					Reason: "missing data for " + joinSignalKinds(unreadableSignals),
					Actor:  "hub",
					At:     now,
				})
			}
		}
	} else {
		next.MissingExtendActive = false
		next.MissingExtendLastAt = time.Time{}
	}

	hasMissingData := len(unreadableSignals) > 0 || len(neverReadSignals) > 0

	// After twice the planned length with missing data, escalate (never pass).
	// A signal that was readable earlier and fails to read for the first time
	// on the final sample gets one confirmation sample before escalating.
	if !now.Before(next.MaxEndAt) && hasMissingData {
		if !next.MaxEndConfirmUsed && len(neverReadSignals) == 0 && maxUnreadable == 0 {
			next.MaxEndConfirmUsed = true
			return next, Decision{
				Outcome:    OutcomeSoaking,
				Reason:     "soaking (confirming unreadable signal(s) at soak end: " + joinSignalKinds(unreadableSignals) + ")",
				Wakes:      wakes,
				ExtendedBy: extendedBy,
				EndAt:      next.EndAt,
				MaxEndAt:   next.MaxEndAt,
			}
		}
		missing := unreadableSignals
		if len(missing) == 0 {
			missing = neverReadSignals
		}
		reason := fmt.Sprintf("soak reached twice its planned length (%s) with unreadable signal(s): %s",
			2*next.PlannedDuration(), joinSignalKinds(missing))
		next.Outcome = OutcomeEscalate
		next.Reason = reason
		return next, Decision{
			Outcome:    OutcomeEscalate,
			Reason:     reason,
			Wakes:      wakes,
			ExtendedBy: extendedBy,
			EndAt:      next.EndAt,
			MaxEndAt:   next.MaxEndAt,
		}
	}

	pendingFailures := pendingFailureSignals(next, cfg.EnabledSignals)
	hasPendingFailures := len(pendingFailures) > 0

	// After twice the planned length with a pending consecutive failure, escalate
	// (never pass healthy and never extend past MaxEndAt).
	if !now.Before(next.MaxEndAt) && hasPendingFailures {
		reason := fmt.Sprintf("soak reached twice its planned length (%s) with failing signal(s): %s",
			2*next.PlannedDuration(), strings.Join(pendingFailures, ", "))
		next.Outcome = OutcomeEscalate
		next.Reason = reason
		return next, Decision{
			Outcome:    OutcomeEscalate,
			Reason:     reason,
			Wakes:      wakes,
			ExtendedBy: extendedBy,
			EndAt:      next.EndAt,
			MaxEndAt:   next.MaxEndAt,
		}
	}

	// 4. End-of-soak evaluation when all enabled signals are readable and no
	// signal has an unresolved consecutive failure.
	if !now.Before(next.EndAt) && !hasMissingData && !hasPendingFailures {
		if slices.Contains(cfg.EnabledSignals, SignalDrains) {
			if stalledRepos := stalledDrainRepos(next.Drains); len(stalledRepos) > 0 {
				reason := "no bead closed or lease completed during soak in repository with workable beads: " + strings.Join(stalledRepos, ", ")
				recordFail(SignalDrains, reason)
				next.Outcome = OutcomeFailed
				next.FailedSignal = SignalDrains
				next.Reason = reason
				return next, Decision{
					Outcome:      OutcomeFailed,
					Reason:       reason,
					FailedSignal: SignalDrains,
					Wakes:        wakes,
					ExtendedBy:   extendedBy,
					EndAt:        next.EndAt,
					MaxEndAt:     next.MaxEndAt,
				}
			}
		}
		if !next.EndWakeSent {
			next.EndWakeSent = true
			wakes = append(wakes, Wake{
				Kind:    WakeKindSoakCheck,
				Trigger: WakeEnd,
				Message: "soak completed healthy across all signals",
			})
		}
		next.Outcome = OutcomeHealthy
		next.Reason = "all soak signals healthy"
		return next, Decision{
			Outcome:    OutcomeHealthy,
			Reason:     next.Reason,
			Wakes:      wakes,
			ExtendedBy: extendedBy,
			EndAt:      next.EndAt,
			MaxEndAt:   next.MaxEndAt,
		}
	}

	// 5. Milestone and borderline wakes while still soaking.
	halfwayAt := next.StartedAt.Add(next.PlannedDuration() / 2)
	if !next.HalfwayWakeSent && !now.Before(halfwayAt) {
		next.HalfwayWakeSent = true
		wakes = append(wakes, Wake{
			Kind:    WakeKindSoakCheck,
			Trigger: WakeHalfway,
			Message: fmt.Sprintf("soak reached halfway point; current end %s", next.EndAt.Format(time.RFC3339)),
		})
	}
	if len(newBorderlines) > 0 {
		wakes = append(wakes, Wake{
			Kind:    WakeKindSoakCheck,
			Trigger: WakeBorderline,
			Signals: newBorderlines,
			Message: "borderline soak signal(s): " + strings.Join(borderlineDetail, "; "),
		})
	}

	reason := "soaking"
	if hasMissingData {
		missing := unreadableSignals
		if len(missing) == 0 {
			missing = neverReadSignals
		}
		reason = "soaking (waiting on unreadable signal(s): " + joinSignalKinds(missing) + ")"
	} else if hasPendingFailures && !now.Before(next.EndAt) {
		reason = "soaking (confirming failing signal(s): " + strings.Join(pendingFailures, ", ") + ")"
	}
	return next, Decision{
		Outcome:    OutcomeSoaking,
		Reason:     reason,
		Wakes:      wakes,
		ExtendedBy: extendedBy,
		EndAt:      next.EndAt,
		MaxEndAt:   next.MaxEndAt,
	}
}

func (s *State) signalState(sig SignalKind) *SignalState {
	if s.Signals == nil {
		s.Signals = make(map[SignalKind]*SignalState)
	}
	ss, ok := s.Signals[sig]
	if !ok || ss == nil {
		ss = &SignalState{}
		s.Signals[sig] = ss
	}
	return ss
}

func stalledDrainRepos(drains map[string]RepoDrainState) []string {
	var out []string
	for repo, ds := range drains {
		if ds.Samples > 0 && ds.WorkableEverySample && !ds.MadeProgress {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out
}

func stringSet(items []string) map[string]struct{} {
	out := make(map[string]struct{}, len(items))
	for _, s := range items {
		if s = strings.TrimSpace(s); s != "" {
			out[s] = struct{}{}
		}
	}
	return out
}

func joinSignalKinds(sigs []SignalKind) string {
	parts := make([]string, len(sigs))
	for i, s := range sigs {
		parts[i] = string(s)
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// pendingFailureSignals lists enabled signals that have a consecutive failure
// in progress or have not yet recorded enough consecutive passing samples
// (matching their failure threshold) after a failure. While non-empty,
// end-of-soak defers completion to take more samples, escalating if MaxEndAt
// is reached.
func pendingFailureSignals(state State, enabled []SignalKind) []string {
	var out []string
	if slices.Contains(enabled, SignalServiceHealth) && (state.ConsecutiveHealthFailures > 0 || state.HealthRecoveryPassesNeeded > 0) {
		out = append(out, string(SignalServiceHealth))
	}
	if slices.Contains(enabled, SignalProbes) {
		seen := make(map[string]struct{})
		for name, count := range state.ConsecutiveProbeFailures {
			if count > 0 {
				seen[name] = struct{}{}
			}
		}
		for name, needed := range state.ProbeRecoveryPassesNeeded {
			if needed > 0 {
				seen[name] = struct{}{}
			}
		}
		if len(seen) > 0 {
			failingProbes := make([]string, 0, len(seen))
			for name := range seen {
				failingProbes = append(failingProbes, name)
			}
			slices.Sort(failingProbes)
			out = append(out, fmt.Sprintf("%s (%s)", SignalProbes, strings.Join(failingProbes, ", ")))
		}
	}
	return out
}

// updateProbeFailures updates per-probe consecutive failure counts and
// post-failure recovery requirements. For workflow probes that report the
// latest completed run, a failing run stays failing across samples until a
// newer passing run supersedes it, so a single failed workflow run is decisive.
func updateProbeFailures(state *State, readings []ProbeReading, threshold int) (failed, borderline []string) {
	if threshold <= 0 {
		threshold = DefaultProbeConsecutiveFailures
	}
	for _, p := range readings {
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = "unnamed-probe"
		}
		if p.OK {
			delete(state.ConsecutiveProbeFailures, name)
			if rem := state.ProbeRecoveryPassesNeeded[name]; rem > 1 {
				state.ProbeRecoveryPassesNeeded[name] = rem - 1
			} else if rem > 0 {
				delete(state.ProbeRecoveryPassesNeeded, name)
			}
			continue
		}
		if state.ConsecutiveProbeFailures == nil {
			state.ConsecutiveProbeFailures = make(map[string]int)
		}
		if state.ProbeRecoveryPassesNeeded == nil {
			state.ProbeRecoveryPassesNeeded = make(map[string]int)
		}
		state.ConsecutiveProbeFailures[name]++
		state.ProbeRecoveryPassesNeeded[name] = threshold
		count := state.ConsecutiveProbeFailures[name]
		label := name
		if d := strings.TrimSpace(p.Detail); d != "" {
			label += " (" + d + ")"
		}
		if count >= threshold {
			failed = append(failed, fmt.Sprintf("%s (%d in a row)", label, count))
		} else {
			borderline = append(borderline, fmt.Sprintf("%s (%d/%d)", label, count, threshold))
		}
	}
	return failed, borderline
}
