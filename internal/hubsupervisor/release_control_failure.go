package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// ---- failure (design §9) ----

// fixStep is the attempt's fix bookkeeping step, nil when none is stored.
func fixStep(steps []rcStep) *rcStep {
	for i := range steps {
		if steps[i].row.Kind == stepKindFix {
			return &steps[i]
		}
	}
	return nil
}

func maxSeq(steps []rcStep) int {
	n := 0
	for _, s := range steps {
		if s.kind() == releasecontrol.StepCIRerun {
			continue
		}
		n = max(n, s.row.Seq)
	}
	return n
}

// addStep stores a bookkeeping step (rollback or fix) after the attempt's
// table and returns it; an existing one of that kind is returned instead.
func (r *rcRun) addStep(steps []rcStep, kind, target string, d rcDetail) (*rcStep, bool) {
	for i := range steps {
		if steps[i].row.Kind == kind {
			return &steps[i], true
		}
	}
	raw, _ := jsonMarshal(d)
	row, err := r.c.o.Store.CreateReleaseStep(r.ctx, hubstore.ReleaseStep{
		RunID: r.run.RunID, Attempt: r.run.Attempt, Seq: maxSeq(steps) + 1, Kind: kind, TargetRepo: target,
		Status: hubstore.ReleaseStepRunning, DetailJSON: raw, CreatedAt: r.now,
	})
	if err != nil {
		r.fail("run %s: storing the %s step: %w", r.run.RunID, kind, err)
		return nil, false
	}
	r.changed = true
	return &rcStep{row: row, detail: d, stored: row.Status}, true
}

// rolloutMerged reports whether the attempt's rollout merged: the failed
// version may be live and is rolled back.
func rolloutMerged(steps []rcStep) bool {
	s := findStep(steps, releasecontrol.StepRollout)
	return s != nil && (s.detail.RolloutMergeSHA != "" || s.detail.SupersededMergeSHA != "")
}

// operatorRan reports whether an operator step of the attempt was claimed,
// confirmed or finished: it may have changed something.
func operatorRan(steps []rcStep) bool {
	return slices.ContainsFunc(steps, func(s rcStep) bool {
		if s.kind() != releasecontrol.StepOperator {
			return false
		}
		switch s.row.Status {
		case hubstore.ReleaseStepRunning, hubstore.ReleaseStepSucceeded:
			return true
		case hubstore.ReleaseStepFailed:
			return s.row.ExternalRef != "" || !s.detail.NonceVoided
		}
		return false
	})
}

// handleFailure applies the failure rules to failed step s. A failure the
// run already handled, on a run a person since resumed at that step, starts
// the step again (it reports true and the walk continues).
func (r *rcRun) handleFailure(steps []rcStep, s *rcStep) bool {
	if s.detail.HandledAt != nil || s.detail.ResumedAt != nil {
		if stepStateOf(steps, *s) != r.run.State {
			return false
		}
		if s.kind() == releasecontrol.StepSoak {
			if st, err := releasesoak.UnmarshalState(r.run.SoakJSON); err == nil &&
				(st.Outcome == releasesoak.OutcomeEscalate || (st.Outcome == releasesoak.OutcomeSoaking && s.detail.FrozenWaitSince != nil)) {
				next := r.run
				next.SoakJSON = "{}"
				if !r.saveRun(next, "", "") {
					return false
				}
			}
		}
		keep := rcDetail{
			Target: s.detail.Target, Reviews: s.detail.Reviews, Requests: s.detail.Requests, Merged: s.detail.Merged,
			ItemPRs: s.detail.ItemPRs, LastMerge: s.detail.LastMerge,
			HeadSHA: s.detail.HeadSHA, Reruns: s.detail.Reruns, RerunRunID: s.detail.RerunRunID,
			ReleasePR:       s.detail.ReleasePR,
			RolloutRepo:     s.detail.RolloutRepo,
			RolloutMergeSHA: s.detail.RolloutMergeSHA, SupersededMergeSHA: s.detail.SupersededMergeSHA,
			RolloutMergeMethod: s.detail.RolloutMergeMethod,
			MergedAt:           s.detail.MergedAt, PreviousVersion: s.detail.PreviousVersion, FluxClosed: s.detail.FluxClosed,
			FluxChecksTriggeredPR:  s.detail.FluxChecksTriggeredPR,
			FluxChecksTriggeredSHA: s.detail.FluxChecksTriggeredSHA,
			EarlyGeneration:        s.detail.EarlyGeneration,
			Note:                   s.detail.Note,
		}
		if s.detail.RolloutMergeSHA != "" {
			// Keep RolloutPR only when a merge is recorded; an unmerged
			// closed rollout PR is dropped so resume picks a new open PR.
			keep.RolloutPR = s.detail.RolloutPR
		}
		if s.kind() == releasecontrol.StepSoak {
			// After resume, check version and health once and use the current
			// hub process as the new restart reference for the soak.
			keep.ReverifyRuntime = true
		}
		if s.kind() == releasecontrol.StepRollout && r.archetype() == releasecontrol.ArchetypeStagedMonorepo &&
			s.detail.RolloutMergeSHA != "" && s.detail.RolloutPR > 0 {
			newer, pinRepo, ok := r.newerOpenPinPR(steps, s)
			if !ok {
				return false
			}
			if newer > 0 {
				note := fmt.Sprintf("replaced rollout pin pull request %s#%d with newer open pin %s#%d on resume",
					pinRepo.HubRepoID, s.detail.RolloutPR, pinRepo.HubRepoID, newer)
				keep.SupersededMergeSHA = s.detail.RolloutMergeSHA
				keep.RolloutPR = newer
				keep.RolloutMergeSHA, keep.RolloutMergeMethod, keep.MergedAt = "", "", nil
				keep.Note = note
				r.audit(AuditActionReleaseRunStep, s.row.StepID, hubstore.AuditOK, note,
					map[string]any{"run_id": r.run.RunID, "previous_pr": s.detail.RolloutPR, "rollout_pr": newer})
			}
		}
		if keep.RolloutMergeSHA != "" && (r.archetype() == releasecontrol.ArchetypeVersionedArtifact || keep.MergedAt == nil) {
			// The hub's version check times out from MergedAt; workflow runs
			// are still looked up from the rollout's merge.
			keep.MergedAt = new(r.now)
		}
		s.row.Status, s.row.ExternalRef, s.detail = hubstore.ReleaseStepPending, "", keep
		r.relookup = true
		return r.putStep(s)
	}
	merged := rolloutMerged(steps)
	out := releasecontrol.OnFailure(releasecontrol.Failure{
		Step: s.kind(), Attempt: r.run.Attempt, MaxAttempts: r.maxAttempts(), RolloutMerged: merged,
		Rollback:  releasecontrol.RollbackInput{DatabaseRollback: r.control.DatabaseRollback, OperatorStepRan: operatorRan(steps)},
		HumanHold: r.humanHold(),
	})
	if s.detail.NeedsHuman {
		out.State, out.Stops = releasecontrol.StateNeedsHuman, append(slices.Clone(s.detail.Stops), out.Stops...)
	}
	reason := cmp.Or(s.detail.Failure, "step "+s.row.Kind+" failed")
	fix := rcDetail{FailedStep: s.row.Kind, FailedAt: new(r.now), Failure: reason, Stops: out.Stops, BaseSHA: attemptBase(steps)}
	// A failure after the rollout freezes the other plans behind this run's
	// hold; a lagging host is only an escalation.
	freeze := merged && s.kind() != releasecontrol.StepFleet
	if freeze {
		version, _ := releasedVersion(steps)
		fix.HeldVersion = version
		// The plans to freeze are recorded on the fix step before any of
		// them is frozen: a crash in between never loses one, and the thaw
		// reads this list.
		intent, ok := r.freezeIntent()
		if !ok {
			return false
		}
		fix.FrozenPlans = intent
	}
	var (
		rank int
		f    *rcStep
	)
	if f = fixStep(steps); f != nil {
		f.detail.FailedStep, f.detail.FailedAt, f.detail.Failure, f.detail.Stops = fix.FailedStep, fix.FailedAt, fix.Failure, fix.Stops
		f.detail.HeldVersion = cmp.Or(fix.HeldVersion, f.detail.HeldVersion)
		f.detail.FrozenPlans = mergeFrozen(f.detail.FrozenPlans, fix.FrozenPlans)
		f.row.Status = hubstore.ReleaseStepRunning
		rank = r.failureRank(f)
		if !r.putStep(f) {
			return false
		}
	} else {
		fix.Rank = r.failureRank(&rcStep{detail: fix})
		var ok bool
		if f, ok = r.addStep(steps, stepKindFix, r.repo.HubRepoID, fix); !ok {
			return false
		}
		rank = fix.Rank
	}
	var (
		held        bool
		alreadyHeld bool
		newlyFrozen []rcFrozenPlan
	)
	if freeze {
		live, err := r.c.o.Store.GetReleaseRun(r.ctx, r.run.RunID)
		if err != nil {
			r.fail("run %s: re-reading before freeze: %w", r.run.RunID, err)
			return false
		}
		if live.State != r.run.State || !live.UpdatedAt.Equal(r.run.UpdatedAt) {
			return false
		}
		_, h, err := r.hold(r.repo)
		if err != nil {
			r.fail("run %s: reading release hold before freeze: %w", r.run.RunID, err)
			return false
		}
		alreadyHeld = h.Active && h.RunID == r.run.RunID && h.SetByHub
		var ok bool
		if held, newlyFrozen, ok = r.freezeForRun(reason, fix.FrozenPlans); !ok {
			return false
		}
	}
	frozen := len(newlyFrozen)
	next := r.run
	next.State = string(out.State)
	if !r.saveRun(next, releasecontrol.EventFail, "step "+s.row.Kind+" failed: "+reason) {
		if freeze {
			if live, err := r.c.o.Store.GetReleaseRun(r.ctx, r.run.RunID); err == nil && live.State == hubstore.ReleaseRunCancelled {
				r.unfreeze(newlyFrozen)
				if held && !alreadyHeld {
					r.liftRunHold()
				}
			}
		}
		return false
	}
	s.detail.HandledAt = new(r.now)
	r.putStep(s)
	switch {
	case out.State == releasecontrol.StateNeedsHuman:
		r.needsHuman(f, reason, out.Stops, rank)
	case freeze:
		// The run's hold froze the train: a release stuck behind its own
		// failure is a sev1 even while the run retries (design §9).
		hold := "release_hold and patch-only set"
		if !held {
			hold = "a person's release_hold stands"
		}
		r.raise(f, WakeReleaseStepFailed, r.run.RunID,
			fmt.Sprintf("Release run %s of plan %s failed after its rollout at attempt %d (%s): %s, %d other queued plan(s) frozen until its fix lands",
				r.run.RunID, r.plan.PlanID, r.run.Attempt, reason, hold, frozen),
			fmt.Sprintf("freeze:%d", r.run.Attempt),
			releaseBlocked(map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "attempt": r.run.Attempt, "state": r.run.State,
				"step": s.row.Kind, "reason": reason, "frozen_plans": frozen, "fix_label": ReleaseFixLabelPrefix + r.run.RunID},
				"the release train of "+r.repo.HubRepoID+" is held and its queued plans frozen until release run "+r.run.RunID+" is fixed", rank))
	}
	return false
}

// failureRank gives fix step f the run's next failure number and returns
// it: one more than any number an attempt of the run gave so far. A failed
// run's wakes carry it as their condition rank, so each later failure of the
// run (a new attempt, or the same attempt after a person resumed it) is
// worse than the one a person answered and reopens it (design §9).
func (r *rcRun) failureRank(f *rcStep) int {
	for attempt := 1; attempt < r.run.Attempt; attempt++ {
		if prev, err := r.steps(attempt); err == nil {
			if pf := fixStep(prev); pf != nil {
				f.detail.Rank = max(f.detail.Rank, pf.detail.Rank)
			}
		}
	}
	f.detail.Rank++
	return f.detail.Rank
}

// releaseBlocked marks a release run's wake as a stuck release that blocks
// everything behind it, which supervisorflows.Classify makes a sev1: an open
// needs_decision escalation that skips triage and counts as needs-you.
// A failure's wake passes its failureRank as rank (0 for none).
func releaseBlocked(facts map[string]any, impact string, rank int) map[string]any {
	facts[supervisorflows.FactAtRisk] = []string{supervisorflows.AtRiskRelease}
	facts[supervisorflows.FactBlocking] = true
	facts[supervisorflows.FactImpact] = impact
	if rank > 0 {
		facts[supervisorflows.FactConditionRank] = rank
	}
	return facts
}

// attemptBase is the default branch head the attempt released from: main
// CI's commit, else the attempt's last planned merge.
func attemptBase(steps []rcStep) string {
	if s := findStep(steps, releasecontrol.StepMainCI); s != nil && s.detail.HeadSHA != "" {
		return s.detail.HeadSHA
	}
	if s := findStep(steps, releasecontrol.StepMerge); s != nil {
		return s.detail.LastMerge
	}
	return ""
}

func mergeFrozen(a, b []rcFrozenPlan) []rcFrozenPlan {
	out := slices.Clone(a)
	for _, p := range b {
		if !slices.ContainsFunc(out, func(x rcFrozenPlan) bool { return x.PlanID == p.PlanID }) {
			out = append(out, p)
		}
	}
	return out
}

// needsHuman escalates the run with its exact state, recorded on the
// attempt's fix step f (nil records nothing). rank is the failure's
// failureRank.
func (r *rcRun) needsHuman(f *rcStep, reason string, stops []releasecontrol.Stop, rank int) {
	codes := make([]string, 0, len(stops))
	details := make([]string, 0, len(stops))
	for _, st := range stops {
		codes = append(codes, string(st.Code))
		if d := strings.TrimSpace(st.Detail); d != "" {
			details = append(details, d)
		}
	}
	summary := fmt.Sprintf("Release run %s of plan %s needs a human at attempt %d: %s", r.run.RunID, r.plan.PlanID, r.run.Attempt, reason)
	if len(details) > 0 {
		summary += " (" + strings.Join(details, "; ") + ")"
	}
	r.raise(f, WakeReleaseNeedsHuman, r.run.RunID,
		summary,
		fmt.Sprintf("%d:%s", r.run.Attempt, strings.Join(codes, ",")),
		releaseBlocked(map[string]any{
			"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "attempt": r.run.Attempt, "state": r.run.State,
			"reason": reason, "stops": codes, "details": details,
			supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
			supervisorflows.FactRecommendation:  fmt.Sprintf("Inspect the failure and resume, retry, or cancel release run %s.", r.run.RunID),
		},
			"release run "+r.run.RunID+" of plan "+r.plan.PlanID+" is stopped until a person decides", rank))
}

// ensureNeedsHumanCard raises the card of a run that needs a human when the
// attempt stores none for its last failure: the hub stopped between storing
// the run and raising the card (handleFailure, afterRollback, stopRetry). The
// card is built from the stored state with the dedup key the lost one had,
// and stored on the fix step (created when missing), so it is raised once.
func (r *rcRun) ensureNeedsHumanCard() {
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return
	}
	f := fixStep(steps)
	if f != nil && hasNeedsHumanCard(steps, f.detail.Rank) {
		return
	}
	if f == nil {
		var ok bool
		if f, ok = r.addStep(steps, stepKindFix, r.repo.HubRepoID, rcDetail{FailedAt: new(r.now), BaseSHA: attemptBase(steps)}); !ok {
			return
		}
	}
	reason, stops := f.detail.Failure, f.detail.Stops
	if rb := findStep(steps, releasecontrol.StepRollback); rb != nil && rb.row.Status == hubstore.ReleaseStepFailed {
		reason = "the rollback failed: " + rb.detail.Failure
		stops = []releasecontrol.Stop{{Code: releasecontrol.StopRollbackFailed, Detail: rb.detail.Failure}}
	} else if reason == "" {
		for _, s := range steps {
			if isForward(s.row.Kind) && s.row.Status == hubstore.ReleaseStepFailed {
				reason, stops = cmp.Or(s.detail.Failure, "step "+s.row.Kind+" failed"), s.detail.Stops
				break
			}
		}
	}
	rank := f.detail.Rank
	if rank == 0 {
		rank = r.failureRank(f)
		if !r.putStep(f) {
			return
		}
	}
	r.needsHuman(f, cmp.Or(reason, "the run stopped"), stops, rank)
}

// hasNeedsHumanCard reports whether a step of the attempt stores the
// needs-human card of the run's failure numbered rank (failureRank).
func hasNeedsHumanCard(steps []rcStep, rank int) bool {
	for _, s := range steps {
		for _, raw := range s.detail.Raised {
			var w supervisorflows.WakeException
			if json.Unmarshal(raw, &w) != nil || w.Kind != WakeReleaseNeedsHuman || w.Facts["state"] != hubstore.ReleaseRunNeedsHuman {
				continue
			}
			if got, _ := w.Facts[supervisorflows.FactConditionRank].(float64); int(got) == rank {
				return true
			}
		}
	}
	return false
}

// maxRaised bounds the escalations a step keeps for reraise.
const maxRaised = 8

// raise wakes the supervisor with an escalation of the run and stores it
// on step s, so the first pass after a restart raises it again from the
// stored state (reraise): a wake no supervisor received lives only in the
// host's memory and is lost with the process, and a run that waits for a
// person never raises it again by itself. A nil s stores nothing.
func (r *rcRun) raise(s *rcStep, kind, target, summary, dedupPart string, facts map[string]any) {
	r.wake(kind, supervisorflows.WakeEscalate, target, summary, dedupPart, facts)
	if s == nil {
		return
	}
	w := r.wakes[len(r.wakes)-1]
	raw, err := json.Marshal(w)
	if err != nil {
		return
	}
	kept := make([]json.RawMessage, 0, len(s.detail.Raised)+1)
	for _, old := range s.detail.Raised {
		var o supervisorflows.WakeException
		if json.Unmarshal(old, &o) == nil && o.DedupKey == w.DedupKey {
			continue
		}
		kept = append(kept, old)
	}
	kept = append(kept, raw)
	if len(kept) > maxRaised {
		kept = kept[len(kept)-maxRaised:]
	}
	s.detail.Raised = kept
	r.putStep(s)
}

// reraise raises again, once per run on the controller's first pass after
// a start, the escalations stored on the run's current attempt (raise): of
// every step still in flight or waiting, and of the fix step while the run
// is stopped, rolling back or retrying. The supervisor merges a repeat of an
// open or answered escalation quietly; one that was lost reaches it again.
// It runs after the pass's step and standBehind and raises only what the
// run still stands behind and the pass did not raise itself, so a stored
// escalation whose cause is gone (a resumed run's needs-human, a review
// that arrived) is not opened again only for level pruning to close it.
func (r *rcRun) reraise() {
	r.c.mu.Lock()
	done := r.c.reraised[r.run.RunID]
	r.c.mu.Unlock()
	if done {
		return
	}
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return
	}
	stopped := slices.Contains([]string{hubstore.ReleaseRunNeedsHuman, hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunRetrying}, r.run.State)
	for _, s := range steps {
		switch {
		case s.kind() == releasecontrol.StepCIRerun:
			continue
		case s.row.Kind == stepKindFix:
			if !stopped || s.row.Status != hubstore.ReleaseStepRunning {
				continue
			}
		case slices.Contains([]string{hubstore.ReleaseStepSucceeded, hubstore.ReleaseStepSkipped, hubstore.ReleaseStepCancelled}, s.row.Status):
			continue
		}
		for _, raw := range s.detail.Raised {
			var w supervisorflows.WakeException
			if json.Unmarshal(raw, &w) == nil && w.Kind != "" && r.standsBehind(w.DedupKey) && !r.raised(w.DedupKey) {
				r.wakes = append(r.wakes, w)
			}
		}
	}
	r.c.mu.Lock()
	r.c.reraised[r.run.RunID] = true
	r.c.mu.Unlock()
}

// standsBehind reports whether the pass found dedup key key still standing
// (standBehind), exactly or by prefix.
func (r *rcRun) standsBehind(key string) bool {
	return slices.ContainsFunc(r.standing, func(k rcStandingKey) bool {
		return k.key == key || (k.prefix && k.key != "" && strings.HasPrefix(key, k.key))
	})
}

// raised reports whether the pass already raised a wake with dedup key key.
func (r *rcRun) raised(key string) bool {
	return slices.ContainsFunc(r.wakes, func(w supervisorflows.WakeException) bool { return w.DedupKey == key })
}

// runFreezeReason is the freeze reason of the plans run runID's failed
// soak froze; thaw only returns a plan whose freeze reason starts with it.
func runFreezeReason(runID string) string {
	return fmt.Sprintf("release run %s failed after its rollout", runID)
}

// freezeIntent lists the other queued plans the failed soak freezes, with
// the states they have now.
func (r *rcRun) freezeIntent() ([]rcFrozenPlan, bool) {
	plans, err := r.c.o.Store.ListReleasePlans(r.ctx, hubstore.ReleasePlanFilter{HubRepoID: r.repo.HubRepoID, States: releaseplan.FreezeOnSoakFailureStates()})
	if err != nil {
		r.fail("run %s: listing plans to freeze: %w", r.run.RunID, err)
		return nil, false
	}
	var out []rcFrozenPlan
	for _, p := range plans {
		if p.PlanID == r.plan.PlanID || p.HubRepoID != r.repo.HubRepoID {
			continue
		}
		if _, err := releaseplan.CheckPlan(releaseplan.Request{From: p.State, Event: releaseplan.EventSoakFailed, To: hubstore.ReleasePlanFrozen, Actor: releaseplan.ActorHub}); err != nil {
			continue
		}
		out = append(out, rcFrozenPlan{PlanID: p.PlanID, From: p.State})
	}
	return out, true
}

// freezeForRun is the failed soak's freeze with release control (design
// §9): release_hold and patch-only with this run named in hold_run_id, so
// only its fix and release pull requests pass, and every plan of intent
// (freezeIntent, already recorded) that still has its recorded state
// frozen. A person's release_hold is never taken over: it stands unchanged
// and held is false. The run's own plan keeps its state for the retry. It
// returns how many plans it froze.
func (r *rcRun) freezeForRun(reason string, intent []rcFrozenPlan) (held bool, newlyFrozen []rcFrozenPlan, ok bool) {
	holdReason := fmt.Sprintf("%s: %s", runFreezeReason(r.run.RunID), reason)
	unlock := r.lockTrain()
	held, err := SetRunHold(r.ctx, r.c.o.Store, r.repo.HubRepoID, r.run.RunID, holdReason, r.c.o.Actor, r.now)
	unlock()
	if held {
		r.deployHoldChanged()
	}
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return held, nil, false
	}
	if held {
		r.audit(AuditActionReleaseRunHold, r.run.RunID, hubstore.AuditOK, holdReason, map[string]any{"hold_run_id": r.run.RunID})
	} else {
		r.audit(AuditActionReleaseRunHold, r.run.RunID, hubstore.AuditDenied, "a person's release_hold stands; the run does not take it over", map[string]any{"hold_run_id": ""})
	}
	for _, fp := range intent {
		p, err := r.c.o.Store.GetReleasePlan(r.ctx, fp.PlanID)
		if err != nil {
			r.fail("run %s: reading plan %s to freeze: %w", r.run.RunID, fp.PlanID, err)
			continue
		}
		if p.State != fp.From || p.HubRepoID != r.repo.HubRepoID {
			continue
		}
		p.State, p.FreezeReason, p.WaitingReason, p.UpdatedAt = hubstore.ReleasePlanFrozen, supervisorflows.Scrub(holdReason, 512), "", r.now
		switch err := r.c.o.Store.UpdateReleasePlanIfState(r.ctx, p, fp.From); {
		case err == nil:
			newlyFrozen = append(newlyFrozen, fp)
		case errors.Is(err, hubstore.ErrReleasePlanConflict):
		default:
			r.fail("run %s: freezing plan %s: %w", r.run.RunID, p.PlanID, err)
		}
	}
	r.changed = true
	return held, newlyFrozen, true
}

// ---- rollback (design §5) ----

// revertBranch is the branch of the attempt's rollback pull request; its
// name is how a restarted controller finds the one it opened.
func revertBranch(runID string, attempt int) string {
	return fmt.Sprintf("lotan-release/%s/attempt-%d/rollback", runID, attempt)
}

func (r *rcRun) rollingBack() {
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return
	}
	ro := findStep(steps, releasecontrol.StepRollout)
	if ro == nil || ro.detail.RolloutMergeSHA == "" {
		r.afterRollback(steps, false, "no rollout merge is recorded to revert")
		return
	}
	rb, ok := r.addStep(steps, string(releasecontrol.StepRollback), ro.detail.RolloutRepo,
		rcDetail{StartedAt: new(r.now), RolloutRepo: ro.detail.RolloutRepo, RevertBranch: revertBranch(r.run.RunID, r.run.Attempt)})
	if !ok || !r.lockStep(*rb) {
		return
	}
	defer r.unlockStep(*rb)
	switch rb.row.Status {
	case hubstore.ReleaseStepSucceeded:
		r.afterRollback(steps, true, "")
		return
	case hubstore.ReleaseStepFailed:
		// Only a person's Resume stamps ResumedAt on the failed rollback step.
		// Without it, the hub stopped before recording the failure on the run.
		if rb.detail.ResumedAt == nil {
			r.afterRollback(steps, false, rb.detail.Failure)
			return
		}
		if !r.restartRollback(rb) {
			return
		}
	}
	if merges := findStep(steps, releasecontrol.StepMerge); r.archetype() == releasecontrol.ArchetypeContinuousGitOps && merges != nil && len(merges.detail.Merged) > 1 {
		r.failRollback(steps, rb, fmt.Sprintf("the attempt merged %d pull requests; one revert cannot roll them back together", len(merges.detail.Merged)))
		return
	}
	if r.archetype() == releasecontrol.ArchetypeContinuousGitOps && r.run.Attempt > 1 {
		// A retry rolled out the planned merge plus its fixes: no one
		// commit reverts them together.
		r.failRollback(steps, rb, "a retried continuous-gitops attempt has no single merge to revert")
		return
	}
	repo := r.repoFor(ro.detail.RolloutRepo)
	if rb.detail.RolloutMergeSHA == "" {
		if r.rollbackWaits(rb, repo) || !r.mergeRevert(steps, ro, rb, repo) {
			return
		}
	}
	r.verifyRollback(steps, ro, rb, repo)
}

// restartRollback starts failed rollback step rb again after a person
// resumed the run: the revert pull request, its branch, its merge and the
// published fleet generation are kept; the failure and the merge wait are
// cleared. A recorded revert merge is verified again from now on.
func (r *rcRun) restartRollback(rb *rcStep) bool {
	next := *rb
	d := &next.detail
	if d.RolloutMergeSHA != "" && d.MergedAt == nil {
		// Keep MergedAt set for workflow/probe lookups; verification timeouts
		// are measured from VerifySince, which is cleared below.
		d.MergedAt = new(r.now)
	}
	d.Failure, d.NeedsHuman, d.Stops, d.Waiting, d.MergeSince, d.MergeHead, d.HandledAt, d.ResumedAt, d.VerifySince, d.ProbeSince = "", false, nil, "", nil, "", nil, nil, nil, nil
	next.row.Status = hubstore.ReleaseStepRunning
	if !r.putStep(&next) {
		return false
	}
	*rb = next
	r.audit(AuditActionReleaseRunRollback, r.run.RunID, hubstore.AuditOK, "the failed rollback starts again after a person resumed the run",
		map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt, "step_id": rb.row.StepID})
	return true
}

// rollbackWaits reports, records as rb's wait reason and escalates a
// person's decision that stops the rollback before it acts: an admin who
// owns the release (repairing production by hand), a release hold a person
// set, or the run's own plan frozen or cancelled. No migration collision
// stops it, and a run a person cancelled or resumed reverts nothing more.
// The hub opens, merges and publishes nothing until the person lets it.
func (r *rcRun) rollbackWaits(rb *rcStep, repo hubstore.Repo) bool {
	why, err := r.personNo(true, repo)
	switch {
	case errors.Is(err, errRunMoved):
		return true // a person cancelled or resumed it: nothing is written
	case err != nil:
		why = "reading the release's owner, holds and plan: " + scrubError(err)
	}
	if why == "" {
		return false
	}
	why = "the rollback waits: " + why
	r.heldWait(rb, why)
	r.wake(WakeReleaseNeedsHuman, supervisorflows.WakeEscalate, r.run.RunID,
		fmt.Sprintf("Release run %s attempt %d failed after its rollout and its rollback is stopped (%s); decide whether the hub rolls back", r.run.RunID, r.run.Attempt, why),
		fmt.Sprintf("rollback-waits:%d:%s", r.run.Attempt, why),
		releaseBlocked(map[string]any{
			"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "attempt": r.run.Attempt, "state": r.run.State, "reason": why,
			supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
			supervisorflows.FactRecommendation:  fmt.Sprintf("Lift the hold or return release ownership so the hub can roll back, or roll back by hand and cancel release run %s.", r.run.RunID),
		},
			"release run "+r.run.RunID+" cannot roll back until a person decides", 0))
	return true
}

// mergeRevert opens (or adopts) the one pull request that reverts the
// rollout merge, so the tag and its settings go back together, and merges
// it at its green head. A revert that conflicts cannot roll back.
func (r *rcRun) mergeRevert(steps []rcStep, ro, rb *rcStep, repo hubstore.Repo) bool {
	if rb.detail.RolloutPR == 0 {
		if r.c.o.Reverter == nil {
			r.failRollback(steps, rb, "no reverter is configured to open the rollback pull request")
			return false
		}
		version, tag := releasedVersion(steps)
		created, err := r.c.o.Forge.OpenRevertPR(r.ctx, repo, r.c.o.Reverter, hubforge.RevertPRRequest{
			Commit: ro.detail.RolloutMergeSHA, Base: cmp.Or(repo.DefaultBranch, r.pol.rolloutBranch()), Branch: rb.detail.RevertBranch,
			Title: fmt.Sprintf("revert: roll back %s (release run %s attempt %d)", cmp.Or(tag, version, shortSHA(ro.detail.RolloutMergeSHA)), r.run.RunID, r.run.Attempt),
			Body: fmt.Sprintf("Release run %s attempt %d failed after its rollout (%s).\n\nThis reverts the rollout merge %s, so the version and its settings go back together.",
				r.run.RunID, r.run.Attempt, r.failureReason(steps), ro.detail.RolloutMergeSHA),
		})
		switch {
		case errors.Is(err, hubforge.ErrRevertConflict):
			r.failRollback(steps, rb, "the revert of the rollout conflicts: "+scrubError(err))
			return false
		case err != nil:
			r.fail("run %s: opening the rollback pull request: %w", r.run.RunID, err)
			return false
		}
		rb.detail.RolloutPR = created.Number
		if !r.putStep(rb) {
			return false
		}
		r.audit(AuditActionReleaseRunRollback, fmt.Sprintf("%s#%d", repo.HubRepoID, created.Number), hubstore.AuditOK, "rollback pull request opened",
			map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt, "reverts": ro.detail.RolloutMergeSHA})
	}
	pr, open, merged, mergeSHA, err := r.prState(repo, rb.detail.RolloutPR)
	if err != nil {
		r.wait(rb, scrubError(err))
		return false
	}
	if merged {
		mergedAt := r.now.Add(-time.Minute)
		if !pr.MergedAt.IsZero() {
			mergedAt = pr.MergedAt.UTC()
		}
		rb.detail.RolloutMergeSHA, rb.detail.MergedAt = cmp.Or(mergeSHA, "adopted"), new(mergedAt)
		return r.putStep(rb)
	}
	if !open {
		r.failRollback(steps, rb, fmt.Sprintf("the rollback pull request %s#%d was closed", repo.HubRepoID, rb.detail.RolloutPR))
		return false
	}
	if !mergeReady(pr) {
		if why := r.mergeStuck(rb, repo, pr, "rollback"); why != "" {
			r.failRollback(steps, rb, why)
			return false
		}
		r.wait(rb, fmt.Sprintf("rollback %s#%d waits for green checks", repo.HubRepoID, pr.Number))
		return false
	}
	auth, err := r.authorizationOf(true, pr.Number)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	// The rollback ships inside the run's own hold: a hold the hub set for
	// this run does not block its revert, any other hold does.
	rt, hold, err := r.hold(repo)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	rb.detail.RolloutHead = pr.HeadSHA
	if !r.putStep(rb) || r.rollbackWaits(rb, repo) {
		return false
	}
	if err := r.c.o.Forge.MergePR(r.ctx, repo, hubcloseout.MergeRequest{
		Number: pr.Number, HeadSHA: pr.HeadSHA, Method: supervisorforge.MergeSquash, Title: pr.Title, PRLabels: pr.Labels, HeadRef: pr.HeadRef,
		Mode: releasetrain.Mode(rt.Mode), ReleaseHold: rt.ReleaseHold && (hold.RunID != r.run.RunID || !hold.SetByHub),
		Plan: auth, ChecksState: pr.ChecksState,
	}); err != nil {
		if why := r.mergeStuck(rb, repo, pr, "rollback"); why != "" {
			r.failRollback(steps, rb, why+": "+scrubError(err))
			return false
		}
		r.wait(rb, fmt.Sprintf("rollback %s#%d did not merge: %s", repo.HubRepoID, pr.Number, scrubError(err)))
		return false
	}
	_, mergeSHA, _, _ = r.c.o.Forge.GetPR(r.ctx, repo, pr.Number)
	rb.detail.RolloutMergeSHA, rb.detail.MergedAt = cmp.Or(mergeSHA, "merged"), new(r.now)
	if !r.putStep(rb) {
		return false
	}
	r.audit(AuditActionReleaseRunRollback, fmt.Sprintf("%s#%d", repo.HubRepoID, pr.Number), hubstore.AuditOK, "rollback merged",
		map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt, "merge_sha": mergeSHA})
	return true
}

// verifyRollback verifies the old version runs again: the hub runs its
// previous version, or the apply workflows pass on the revert. Host
// settings the old version would refuse leave the early host group with a
// rollback target before its hosts go back.
func (r *rcRun) verifyRollback(steps []rcStep, ro, rb *rcStep, repo hubstore.Repo) {
	if soak := findStep(steps, releasecontrol.StepSoak); soak != nil && soak.detail.EarlyGeneration > 0 && r.c.o.Fleet != nil {
		// Hub targets live in memory: the rollback is published above every
		// generation the early hosts may have acted on, and republished at
		// its stored generation when a hub restart lost it.
		_, cur, ok, err := r.c.o.Fleet.CurrentFleetTarget(r.ctx, r.repo.HubRepoID, r.control.EarlyHostGroup)
		if err != nil {
			r.wait(rb, "reading the early group's fleet target: "+scrubError(err))
			return
		}
		if rb.detail.Generation == 0 || !ok || cur < rb.detail.Generation {
			if r.rollbackWaits(rb, repo) {
				return
			}
			floor := rb.detail.Generation
			if floor == 0 {
				floor = soak.detail.EarlyGeneration + 1
				if fl := findStep(steps, releasecontrol.StepFleet); fl != nil {
					floor = max(floor, fl.detail.Generation+1)
				}
			}
			gen, err := r.c.o.Fleet.PublishFleetTarget(r.ctx, r.repo.HubRepoID, ReleaseFleetTarget{
				Version: fleetVersion(ro.detail.PreviousVersion), Rollback: true, Group: r.control.EarlyHostGroup, Early: true,
				// The hosts remove these settings before they go back.
				Settings: fleetSettings(r.control.HostSettings), MinGeneration: floor,
			})
			if err != nil {
				r.fail("run %s: publishing the early group's rollback: %w", r.run.RunID, err)
				return
			}
			rb.detail.Generation = gen
			r.putStep(rb)
		}
	}
	switch r.archetype() {
	case releasecontrol.ArchetypeVersionedArtifact:
		if r.c.o.Runtime == nil {
			r.failRollback(steps, rb, "no runtime reader is configured to verify the rollback")
			return
		}
		if rb.detail.VerifySince == nil {
			rb.detail.VerifySince = new(r.now)
			if !r.putStep(rb) {
				return
			}
		}
		rt, err := r.c.o.Runtime.ReadRuntime(r.ctx)
		if err == nil && rt.Healthy && strings.TrimPrefix(rt.Version, "v") == strings.TrimPrefix(ro.detail.PreviousVersion, "v") {
			r.succeed(rb)
			r.afterRollback(steps, true, "")
			return
		}
		if rb.detail.VerifySince != nil && r.now.Sub(*rb.detail.VerifySince) >= ReleaseRolloutVerifyTimeout {
			r.failRollback(steps, rb, fmt.Sprintf("the hub does not run %s again %s after verification began", ro.detail.PreviousVersion, ReleaseRolloutVerifyTimeout))
			return
		}
		r.wait(rb, "waiting for the hub to run "+ro.detail.PreviousVersion+" again")
	default:
		before := rb.row.Status
		r.verifyWorkflows(repo, rb, rb.detail.RolloutMergeSHA, *rb.detail.MergedAt)
		switch {
		case rb.row.Status == hubstore.ReleaseStepSucceeded:
			r.afterRollback(steps, true, "")
		case rb.row.Status == hubstore.ReleaseStepFailed && before != hubstore.ReleaseStepFailed:
			r.afterRollback(steps, false, rb.detail.Failure)
		}
	}
}

func (r *rcRun) failRollback(steps []rcStep, rb *rcStep, why string) {
	r.failStep(rb, why, true, releasecontrol.Stop{Code: releasecontrol.StopRollbackFailed, Detail: why})
	r.afterRollback(steps, false, why)
}

// afterRollback sends the run on: retrying once the rollback is verified,
// else to a person.
func (r *rcRun) afterRollback(steps []rcStep, verified bool, why string) {
	out := releasecontrol.AfterRollback(verified)
	if !verified && why != "" {
		out.Stops = []releasecontrol.Stop{{Code: releasecontrol.StopRollbackFailed, Detail: why}}
	}
	next := r.run
	next.State = string(out.State)
	event := releasecontrol.EventRollbackVerified
	if !verified {
		event = releasecontrol.EventFail
	}
	if !r.saveRun(next, event, cmp.Or(why, "rollback verified")) {
		return
	}
	if verified {
		return
	}
	rank := 0
	f := fixStep(steps)
	if f != nil {
		f.detail.Stops = append(f.detail.Stops, out.Stops...)
		rank = r.failureRank(f)
		r.putStep(f)
	}
	r.needsHuman(f, "the rollback failed: "+why, out.Stops, rank)
}

func (r *rcRun) failureReason(steps []rcStep) string {
	if f := fixStep(steps); f != nil {
		return f.detail.Failure
	}
	return "failed"
}

// closeHeldFluxPRs closes the tag-only pull requests Flux reopens for a
// version the run holds after its rollback (design §12).
func (r *rcRun) closeHeldFluxPRs() {
	if r.archetype() != releasecontrol.ArchetypeVersionedArtifact || r.pol.RolloutRepo == "" || r.pol.RolloutFile == "" {
		return
	}
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		return
	}
	f := fixStep(steps)
	if f == nil || f.detail.HeldVersion == "" {
		return
	}
	_, tag := releasedVersion(steps)
	r.closeFluxPRs(r.repoFor(r.pol.RolloutRepo), f, cmp.Or(tag, "v"+f.detail.HeldVersion), 0,
		fmt.Sprintf("Closed by release run %s: %s is held after its rollback.", r.run.RunID, cmp.Or(tag, f.detail.HeldVersion)))
}

// ---- retry (design §9) ----

var prNumberSuffix = regexp.MustCompile(`\(#(\d+)\)\s*$`)

// assetUpdateSubject starts the title of a host's asset pull request
// (internal/update publish: "chore(lotan): update repo assets to v<ver>").
const assetUpdateSubject = "chore(lotan): update repo assets"

func (r *rcRun) retrying() {
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return
	}
	f := fixStep(steps)
	if f == nil {
		var ok bool
		if f, ok = r.addStep(steps, stepKindFix, r.repo.HubRepoID, rcDetail{FailedAt: new(r.now), BaseSHA: attemptBase(steps)}); !ok {
			return
		}
	}
	// The stop rules no fix can change are decided first: the last attempt
	// failed, or a person holds the release.
	held, err := r.humanHoldErr()
	if err != nil {
		r.fail("run %s: reading the release hold: %w", r.run.RunID, err)
		return
	}
	if out := releasecontrol.CheckRetry(releasecontrol.RetryInput{
		RunID: r.run.RunID, Attempt: r.run.Attempt, MaxAttempts: r.maxAttempts(), HumanHold: held,
	}); out.State == releasecontrol.StateNeedsHuman {
		r.stopRetry(f, out.Stops)
		return
	}
	if r.tryAutoAdvanceMainCI(steps, f) {
		return
	}
	if r.tryAutoAdvanceRelease(steps, f) {
		return
	}
	r.closeHeldFluxPRs()
	label := ReleaseFixLabelPrefix + r.run.RunID
	open, err := r.c.o.Forge.ListOpenPRs(r.ctx, r.repo, nil, []string{label})
	if err != nil {
		r.wait(f, "listing fix pull requests: "+scrubError(err))
		return
	}
	var stops []releasecontrol.Stop
	changed, nOpen := false, 0
	for _, pr := range open {
		if !slices.Contains(pr.Labels, label) {
			continue
		}
		nOpen++
		head := strings.TrimSpace(pr.HeadSHA)
		if head == "" {
			r.wait(f, fmt.Sprintf("fix pull request #%d has no head commit", pr.Number))
			return
		}
		// A fix pull request becomes the run's fix (passing its hold) only
		// once its change is read and checked at its current head: one whose
		// files cannot be read waits unstored.
		change, err := r.fixChange(pr.Number)
		if err != nil {
			r.wait(f, scrubError(err))
			return
		}
		if st := releasecontrol.CheckChange(r.run.RunID, change, r.pol.GatePaths); len(st) > 0 {
			// Not merged for the retry: it stays behind the hold and a
			// person decides.
			if !slices.Contains(f.detail.RefusedPRs, pr.Number) {
				f.detail.RefusedPRs = append(f.detail.RefusedPRs, pr.Number)
			}
			delete(f.detail.FixPRHeads, prKey(pr.Number))
			stops = append(stops, st...)
			continue
		}
		if !slices.Contains(f.detail.FixPRs, pr.Number) {
			f.detail.FixPRs, changed = append(f.detail.FixPRs, pr.Number), true
		}
		if f.detail.FixPRHeads == nil {
			f.detail.FixPRHeads = map[string]string{}
		}
		if key := prKey(pr.Number); !strings.EqualFold(f.detail.FixPRHeads[key], head) {
			f.detail.FixPRHeads[key], changed = head, true
		}
	}
	if len(stops) > 0 {
		r.stopRetry(f, stops)
		return
	}
	// A new fix pull request is stored at once: the merge gate reads the
	// run's fix pull requests from it.
	if changed && !r.putStep(f) {
		return
	}
	if nOpen > 0 {
		r.wait(f, fmt.Sprintf("waiting for %d fix pull request(s) labeled %s", nOpen, label))
		return
	}
	// Only fix pull requests that merged count; one closed unmerged (or no
	// longer labeled) is dropped.
	if !r.pruneFixPRs(f, label) {
		return
	}
	if len(f.detail.FixPRs) == 0 {
		if f.detail.FailedAt != nil && r.now.Sub(*f.detail.FailedAt) >= ReleaseSupervisorWait && f.detail.EscalatedAt == nil {
			f.detail.EscalatedAt = new(r.now)
			rank := r.failureRank(f)
			if r.putStep(f) {
				diagSummary := fmt.Sprintf("Release run %s: no fix pull request labeled %s arrived within %s of the failure", r.run.RunID, label, ReleaseSupervisorWait)
				if detail := strings.TrimSpace(f.detail.Failure); detail != "" {
					diagSummary += " (" + detail + ")"
				}
				r.raise(f, WakeReleaseNeedsHuman, r.run.RunID,
					diagSummary,
					fmt.Sprintf("diagnosis:%d", r.run.Attempt), releaseBlocked(map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt, "fix_label": label},
						"release run "+r.run.RunID+" failed and no fix is on its way; the release stays stopped until a person acts", rank))
			}
		}
		r.wait(f, "waiting for the supervisor's diagnosis and a fix pull request labeled "+label)
		return
	}
	changes, ok := r.mergedSince(f)
	if !ok {
		return
	}
	out := releasecontrol.CheckRetry(releasecontrol.RetryInput{
		RunID: r.run.RunID, Attempt: r.run.Attempt, MaxAttempts: r.maxAttempts(), Changes: changes,
		GatePaths: r.pol.GatePaths, HumanHold: held,
	})
	if out.State == releasecontrol.StateNeedsHuman {
		r.stopRetry(f, out.Stops)
		return
	}
	r.startRetry(f)
}

// tryAutoAdvanceMainCI re-reads main_ci at the exact failed commit while the
// run is retrying. When every workflow run at that commit is green now, and no
// rollout merged, no admin owns the release, and no plan hold stands, it marks
// the fix step succeeded, stamps ResumedAt on main_ci, transitions
// retrying->merging via EventResume, and calls walk() so main_ci is re-judged
// without a waiver.
func (r *rcRun) tryAutoAdvanceMainCI(steps []rcStep, f *rcStep) bool {
	if r.owner != nil || rolloutMerged(steps) {
		return false
	}
	if f.detail.FailedStep != "" && f.detail.FailedStep != string(releasecontrol.StepMainCI) {
		return false
	}
	mc := findStep(steps, releasecontrol.StepMainCI)
	if mc == nil || mc.row.Status != hubstore.ReleaseStepFailed || strings.TrimSpace(mc.detail.HeadSHA) == "" {
		return false
	}
	if held, err := r.planHeld(false); err != nil || held != "" {
		return false
	}
	runs, err := r.c.o.Forge.WorkflowRunsForSHA(r.ctx, r.repo, mc.detail.HeadSHA)
	if err != nil || !allRunsGreenAtSHA(runs, mc.detail.HeadSHA) {
		return false
	}
	f.row.Status, f.detail.Waiting = hubstore.ReleaseStepSucceeded, ""
	if !r.putStep(f) {
		return false
	}
	mc.detail.ResumedAt = new(r.now)
	if !r.putStep(mc) {
		return false
	}
	next := r.run
	next.State = hubstore.ReleaseRunMerging
	if !r.saveRun(next, releasecontrol.EventResume, fmt.Sprintf("main_ci at %s is green now", mc.detail.HeadSHA)) {
		return false
	}
	r.walk()
	return true
}

// tryAutoAdvanceRelease re-checks a failed post-merge release step while the
// run is retrying. When the merged release PR is now released (or its release
// workflow on the merge commit succeeded on rerun), and no rollout merged, no
// admin owns the release, and no plan hold stands, it marks the fix step
// succeeded, stamps ResumedAt on release, transitions retrying->releasing via
// EventResume, and calls walk() so step 6 verifies the release and advances.
func (r *rcRun) tryAutoAdvanceRelease(steps []rcStep, f *rcStep) bool {
	if r.owner != nil || rolloutMerged(steps) {
		return false
	}
	if f.detail.FailedStep != "" && f.detail.FailedStep != string(releasecontrol.StepRelease) {
		return false
	}
	rel := findStep(steps, releasecontrol.StepRelease)
	if rel == nil || rel.row.Status != hubstore.ReleaseStepFailed {
		return false
	}
	if held, err := r.planHeld(false); err != nil || held != "" {
		return false
	}
	row, ok, err := r.findTrackedReleasePR(rel)
	if err != nil || !ok || row.MergedAt == nil {
		return false
	}
	switch row.State {
	case hubstore.ReleasePRReleased:
	case hubstore.ReleasePRFailed:
		_, outcome, verr := r.reverifyMergedReleasePR(row)
		if verr != nil || outcome != "released" {
			return false
		}
	default:
		return false
	}
	f.row.Status, f.detail.Waiting = hubstore.ReleaseStepSucceeded, ""
	if !r.putStep(f) {
		return false
	}
	rel.detail.ResumedAt = new(r.now)
	if !r.putStep(rel) {
		return false
	}
	next := r.run
	next.State = hubstore.ReleaseRunReleasing
	if !r.saveRun(next, releasecontrol.EventResume, fmt.Sprintf("release PR #%d workflow succeeded", row.PRNumber)) {
		return false
	}
	r.walk()
	return true
}

// pruneFixPRs keeps the run's fix pull requests that merged, dropping one
// closed without merging or no longer labeled label. Once the last one is
// dropped the run again waits for a diagnosis, so the missing diagnosis
// escalates again. It reports false when a pull request could not be read.
func (r *rcRun) pruneFixPRs(f *rcStep, label string) bool {
	kept := make([]int, 0, len(f.detail.FixPRs))
	for _, n := range f.detail.FixPRs {
		pr, open, merged, _, err := r.prState(r.repo, n)
		if err != nil {
			r.wait(f, fmt.Sprintf("reading fix pull request #%d: %s", n, scrubError(err)))
			return false
		}
		if merged || (open && slices.Contains(pr.Labels, label)) {
			kept = append(kept, n)
		} else {
			delete(f.detail.FixPRHeads, prKey(n))
		}
	}
	if len(kept) == len(f.detail.FixPRs) {
		return true
	}
	f.detail.FixPRs = kept
	if len(kept) == 0 {
		f.detail.EscalatedAt = nil
	}
	return r.putStep(f)
}

// fixChange classifies fix pull request n for the retry rule.
func (r *rcRun) fixChange(n int) (releasecontrol.Change, error) {
	files, err := r.c.o.Forge.PRFiles(r.ctx, r.repo, n)
	if err != nil {
		return releasecontrol.Change{}, fmt.Errorf("reading the files of #%d: %w", n, err)
	}
	c := releasecontrol.Change{PR: n, Kind: releasecontrol.ChangeFix, RunID: r.run.RunID, ChangedFiles: files}
	c.AddsMigration = slices.ContainsFunc(files, func(f string) bool { return isMigrationFile(f, r.pol.RiskPaths) })
	return c, nil
}

func isMigrationFile(f string, rp releaseplan.RiskPaths) bool {
	return f == "internal/hubstore/migrations.go" || slices.Contains(rp.MigrationFiles, f)
}

// mergedSince lists everything merged to the default branch since the
// failed attempt's base, classified for the retry rule. Without a history
// source only the run's own fix pull requests are known.
func (r *rcRun) mergedSince(f *rcStep) ([]releasecontrol.Change, bool) {
	var changes []releasecontrol.Change
	if r.c.o.History == nil || f.detail.BaseSHA == "" {
		for _, n := range f.detail.FixPRs {
			c, err := r.fixChange(n)
			if err != nil {
				r.wait(f, scrubError(err))
				return nil, false
			}
			changes = append(changes, c)
		}
		return changes, true
	}
	head, err := r.c.o.Forge.BranchHeadSHA(r.ctx, r.repo, r.defaultBranch())
	if err != nil {
		r.wait(f, "reading "+r.defaultBranch()+": "+scrubError(err))
		return nil, false
	}
	landed, err := r.c.o.History.MergedBetween(r.ctx, r.repo, f.detail.BaseSHA, head)
	if err != nil {
		r.wait(f, "listing what landed since the attempt: "+scrubError(err))
		return nil, false
	}
	f.detail.Changes = nil
	for _, m := range landed {
		n := m.PR
		if n == 0 {
			if mm := prNumberSuffix.FindStringSubmatch(m.Subject); mm != nil {
				_, _ = fmt.Sscan(mm[1], &n)
			}
		}
		var c releasecontrol.Change
		switch {
		case n > 0 && slices.Contains(f.detail.FixPRs, n):
			if c, err = r.fixChange(n); err != nil {
				r.wait(f, scrubError(err))
				return nil, false
			}
		case strings.HasPrefix(m.Subject, "chore(openspec): archive"):
			c = releasecontrol.Change{PR: n, Kind: releasecontrol.ChangeArchive}
		case strings.HasPrefix(m.Subject, assetUpdateSubject):
			// A host's asset pull request (lotan update's publish).
			c = releasecontrol.Change{PR: n, Kind: releasecontrol.ChangeAsset}
		default:
			c = releasecontrol.Change{PR: n, Kind: releasecontrol.ChangeOther}
		}
		changes = append(changes, c)
		f.detail.Changes = append(f.detail.Changes, rcFixChange{PR: n, Kind: string(c.Kind)})
	}
	r.putStep(f)
	return changes, true
}

func (r *rcRun) stopRetry(f *rcStep, stops []releasecontrol.Stop) {
	next := r.run
	next.State = hubstore.ReleaseRunNeedsHuman
	if !r.saveRun(next, releasecontrol.EventFail, "the retry needs a human") {
		return
	}
	f.detail.Stops = append(f.detail.Stops, stops...)
	rank := r.failureRank(f)
	r.putStep(f)
	r.needsHuman(f, "the retry cannot go ahead without asking", stops, rank)
}

// startRetry starts the next attempt without asking: all gates,
// qualification and the soak run again; the promote approval carries over.
func (r *rcRun) startRetry(f *rcStep) {
	if r.owner != nil {
		r.wait(f, "the next attempt waits while the release is owned by "+r.owner.OwnerName)
		return
	}
	// The next attempt qualifies again: the failed attempt's qualifications
	// are superseded and its RC head is cleared first, so the pipeline never
	// promotes (and the run never releases) the failed version again.
	before := r.now
	if f.detail.FailedAt != nil {
		before = *f.detail.FailedAt
	}
	if !r.supersedeQuals(before) {
		return
	}
	if r.plan.State == hubstore.ReleasePlanActive && (r.plan.RCHeadSHA != "" || r.plan.RCTag != "") {
		p := r.plan
		p.RCHeadSHA, p.RCTag, p.UpdatedAt = "", "", r.now
		if err := r.c.o.Store.UpdateReleasePlanIfState(r.ctx, p, p.State); err != nil {
			if !errors.Is(err, hubstore.ErrReleasePlanConflict) {
				r.fail("run %s: clearing plan %s's RC head: %w", r.run.RunID, p.PlanID, err)
			}
			return
		}
	} else if !slices.Contains([]string{hubstore.ReleasePlanActive, hubstore.ReleasePlanFrozen, hubstore.ReleasePlanCancelled, hubstore.ReleasePlanReleased}, r.plan.State) {
		p := r.plan
		if _, err := releaseplan.CheckPlan(releaseplan.Request{From: p.State, Event: releaseplan.EventRetry, To: hubstore.ReleasePlanActive, Actor: releaseplan.ActorHub}); err != nil {
			r.fail("run %s: returning plan %s for the retry: %w", r.run.RunID, p.PlanID, err)
			return
		}
		from := p.State
		p.State, p.WaitingReason, p.RCHeadSHA, p.RCTag, p.UpdatedAt = hubstore.ReleasePlanActive, "", "", "", r.now
		if err := r.c.o.Store.UpdateReleasePlanIfState(r.ctx, p, from); err != nil {
			if !errors.Is(err, hubstore.ErrReleasePlanConflict) {
				r.fail("run %s: returning plan %s for the retry: %w", r.run.RunID, p.PlanID, err)
			}
			return
		}
	}
	f.row.Status = hubstore.ReleaseStepSucceeded
	if !r.putStep(f) {
		return
	}
	next := r.run
	next.State, next.Attempt, next.SoakJSON, next.BaselineJSON = hubstore.ReleaseRunPreparing, r.run.Attempt+1, "{}", "{}"
	if r.saveRun(next, releasecontrol.EventRetry, fmt.Sprintf("attempt %d starts after the run's fixes merged", next.Attempt)) {
		r.wake(WakeReleaseResumed, supervisorflows.WakeActionable, r.run.RunID,
			fmt.Sprintf("Release run %s starts attempt %d of %d after its fixes merged", r.run.RunID, r.run.Attempt, r.maxAttempts()),
			fmt.Sprintf("attempt:%d", r.run.Attempt), map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt})
	}
}

// supersedeQuals marks the plan's qualifications that started before the
// failure superseded: the failed attempt's. One started since qualifies the
// fixed head. An admin waiver stays; execQualification refuses an earlier
// attempt's head anyway.
func (r *rcRun) supersedeQuals(before time.Time) bool {
	quals, err := r.c.o.Store.ListReleaseQualifications(r.ctx, hubstore.ReleaseQualificationFilter{HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID})
	if err != nil {
		r.fail("run %s: listing qualifications: %w", r.run.RunID, err)
		return false
	}
	for _, q := range quals {
		if q.Status == hubstore.ReleaseQualSuperseded || q.Status == hubstore.ReleaseQualWaived || q.WaivedBy != "" || q.StartedAt.After(before) {
			continue
		}
		q.Status, q.UpdatedAt = hubstore.ReleaseQualSuperseded, r.now
		if _, err := r.c.o.Store.UpsertReleaseQualification(r.ctx, q); err != nil {
			r.fail("run %s: superseding qualification %s: %w", r.run.RunID, q.QualID, err)
			return false
		}
		r.changed = true
	}
	return true
}

// ---- success ----

// complete records a released run. The run's freeze is undone first: its
// hold is lifted and the plans its failed soaks froze return to the states
// they had. A released run is never driven again, so when any of that
// fails the run is not recorded released and the next pass tries again.
func (r *rcRun) complete() {
	if !r.undoFreeze() {
		return
	}
	next := r.run
	next.State = hubstore.ReleaseRunReleased
	r.saveRun(next, releasecontrol.EventComplete, "every step passed")
}

// undoFreeze lifts the run's own hold and thaws the plans every attempt
// froze; it reports whether all of it succeeded.
func (r *rcRun) undoFreeze() bool {
	ok := r.liftRunHold()
	for attempt := 1; attempt <= r.run.Attempt; attempt++ {
		all, err := r.steps(attempt)
		if err != nil {
			r.fail("run %s: %w", r.run.RunID, err)
			ok = false
			continue
		}
		if f := fixStep(all); f != nil && !r.unfreeze(f.detail.FrozenPlans) {
			ok = false
		}
	}
	return ok
}

// lockTrain takes the server's per-repository release-state lock, so the
// run's read and rewrite of the train row never erases a hold another
// writer sets meanwhile; without a lock configured it does nothing.
func (r *rcRepo) lockTrain() func() {
	if f := r.c.o.LockReleaseState; f != nil {
		return f(r.repo.HubRepoID)
	}
	return func() {}
}

// liftRunHold lifts the release hold this run's failed soak set, unless a
// person has written the release train since. It reports false when the
// hold could not be read or lifted.
func (r *rcRun) liftRunHold() bool {
	for attempt := 0; attempt < maxReleaseTrainCASAttempts; attempt++ {
		unlock := r.lockTrain()
		rt, h, err := r.hold(r.repo)
		if err != nil {
			unlock()
			r.fail("run %s: reading the release hold: %w", r.run.RunID, err)
			return false
		}
		if !h.Active || h.RunID != r.run.RunID || !h.SetByHub {
			unlock()
			return true
		}
		expectedUpdatedAt := rt.UpdatedAt
		// The hold and the run it names are lifted in one statement: a stale
		// hold_run_id never outlives the hold.
		rt.ReleaseHold, rt.HoldReason, rt.UpdatedBy, rt.UpdatedAt = false, "", hubstore.DefaultHubActor, laterThan(r.now, expectedUpdatedAt)
		err = r.c.o.Store.UpsertReleaseTrainRunHoldIfUpdatedAt(r.ctx, rt, "", expectedUpdatedAt)
		unlock()
		if errors.Is(err, hubstore.ErrReleaseTrainConflict) {
			continue
		}
		if err != nil {
			r.fail("run %s: lifting the release hold: %w", r.run.RunID, err)
			return false
		}
		r.deployHoldChanged()
		r.audit(AuditActionReleaseRunHold, r.run.RunID, hubstore.AuditOK, "release hold of the run lifted", nil)
		return true
	}
	r.fail("run %s: lifting the release hold: %w", r.run.RunID, hubstore.ErrReleaseTrainConflict)
	return false
}

// deployHoldChanged pushes the repository's deploy authorization after the
// run wrote its release hold.
func (r *rcRun) deployHoldChanged() {
	if f := r.c.o.DeployHoldChanged; f != nil {
		f(context.WithoutCancel(r.ctx), r.repo.HubRepoID)
	}
}

// unfreeze returns plans the run froze to their earlier states: only a plan
// still frozen with this run's freeze reason (another freeze, a person's
// included, keeps it frozen). It reports false when a plan could not be read
// or written.
func (r *rcRun) unfreeze(plans []rcFrozenPlan) bool {
	ok := true
	for _, fp := range plans {
		p, err := r.c.o.Store.GetReleasePlan(r.ctx, fp.PlanID)
		if err != nil {
			r.fail("run %s: reading frozen plan %s: %w", r.run.RunID, fp.PlanID, err)
			ok = false
			continue
		}
		if p.State != hubstore.ReleasePlanFrozen || !strings.HasPrefix(p.FreezeReason, runFreezeReason(r.run.RunID)) {
			continue
		}
		if _, err := releaseplan.CheckPlan(releaseplan.Request{From: p.State, Event: releaseplan.EventUnfreeze, To: fp.From, Actor: releaseplan.ActorHub}); err != nil {
			continue
		}
		p.State, p.FreezeReason, p.UpdatedAt = fp.From, "", r.now
		if err := r.c.o.Store.UpdateReleasePlanIfState(r.ctx, p, hubstore.ReleasePlanFrozen); err != nil && !errors.Is(err, hubstore.ErrReleasePlanConflict) {
			r.fail("run %s: unfreezing plan %s: %w", r.run.RunID, fp.PlanID, err)
			ok = false
		}
	}
	return ok
}
