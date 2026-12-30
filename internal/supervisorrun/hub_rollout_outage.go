package supervisorrun

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	// DefaultHubLostRolloutDelay is how long the hub connection must remain
	// lost while a known release run is rolling_out or soaking before the
	// supervisor raises a local escalation with the rollout revert command
	// (design supervisor-release-control §12).
	DefaultHubLostRolloutDelay = 10 * time.Minute

	// EscalationKindHubLostDuringRollout is the local escalation kind raised
	// when the hub stays unreachable during a release rollout or soak.
	EscalationKindHubLostDuringRollout = "hub-lost-during-rollout"

	// DefaultReleaseRunSnapshotTTL bounds how long a cached rolling_out or
	// soaking snapshot without an explicit max_end_at can trigger a local
	// outage escalation, so a stale entry never fires a false sev1.
	DefaultReleaseRunSnapshotTTL = 2 * time.Hour

	// soakExpiryGrace extends a soak's max_end_at slightly so an outage
	// starting near the end of the soak window still crosses
	// DefaultHubLostRolloutDelay before expiring.
	soakExpiryGrace = DefaultHubLostRolloutDelay + 5*time.Minute

	// wakeKindReleaseSoakCheck matches hubsupervisor.WakeReleaseSoakCheck
	// (releasesoak.WakeKindSoakCheck) without pulling hubsupervisor in.
	wakeKindReleaseSoakCheck = "release-soak-check"

	// wakeKindReleaseState matches hubsupervisor.WakeReleaseState without
	// pulling hubsupervisor in.
	wakeKindReleaseState = "release-run-state"

	// stateSoakEnded is the internal marker for a release-soak-check wake
	// with trigger=end, which clears the cached soaking run.
	stateSoakEnded = "soak_ended"
)

// RolloutRevertCommand returns the manual git revert command for a rollout
// merge commit, matching internal/hubcloseout/mirror_revert.go (which runs
// `git revert --no-edit -m 1 <sha>` for merge commits and `git revert --no-edit <sha>`
// for squash/plain commits) and internal/hubsupervisor/release_control_failure.go.
func RolloutRevertCommand(run ReleaseRunSnapshot) string {
	sha := supervisorflows.Scrub(strings.TrimSpace(run.RolloutMergeSHA), 64)
	if sha == "" {
		sha = "<rollout-merge-sha>"
	}
	repo := supervisorflows.Scrub(strings.TrimSpace(run.RolloutRepo), 128)
	if repo == "" {
		repo = "the rollout repo"
	}
	loc := repo
	if run.RolloutPR > 0 {
		loc = fmt.Sprintf("%s PR #%d", repo, run.RolloutPR)
	}
	switch strings.ToLower(strings.TrimSpace(run.RolloutMergeMethod)) {
	case "squash", "rebase":
		return fmt.Sprintf("git revert --no-edit %s (in %s) and open a revert PR", sha, loc)
	case "merge":
		return fmt.Sprintf("git revert --no-edit -m 1 %s (in %s) and open a revert PR", sha, loc)
	default:
		return fmt.Sprintf("git revert --no-edit -m 1 %s (in %s; omit -m 1 if squash-merged) and open a revert PR", sha, loc)
	}
}

func isRolloutOutageState(state string) bool {
	s := releasecontrol.RunState(strings.ToLower(strings.TrimSpace(state)))
	return s == releasecontrol.StateRollingOut || s == releasecontrol.StateSoaking
}

func isClearReleaseState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	return s == stateSoakEnded || releasecontrol.RunState(s).Terminal()
}

func isTerminalReleaseState(state string) bool {
	return releasecontrol.RunState(strings.ToLower(strings.TrimSpace(state))).Terminal()
}

func isReleaseRunExpired(run ReleaseRunSnapshot, now time.Time) bool {
	if !run.ExpiresAt.IsZero() {
		return !now.Before(run.ExpiresAt)
	}
	if !run.UpdatedAt.IsZero() {
		return now.Sub(run.UpdatedAt) >= DefaultReleaseRunSnapshotTTL
	}
	return false
}

func releaseRunKey(run ReleaseRunSnapshot) string {
	return cmp.Or(strings.TrimSpace(run.Repo), strings.TrimSpace(run.RunID))
}

func pruneReleaseRuns(m map[string]ReleaseRunSnapshot) {
	if len(m) <= maxReleaseRuns {
		return
	}
	keys := slices.Collect(maps.Keys(m))
	sort.Slice(keys, func(i, j int) bool {
		a, b := m[keys[i]], m[keys[j]]
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.Before(b.UpdatedAt)
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys[:len(keys)-maxReleaseRuns] {
		delete(m, k)
	}
}

func mergeReleaseRun(prev, next ReleaseRunSnapshot) ReleaseRunSnapshot {
	if prev.RunID != "" && prev.RunID == next.RunID {
		if next.Repo == "" {
			next.Repo = prev.Repo
		}
		if next.Attempt == 0 {
			next.Attempt = prev.Attempt
		}
		if next.Attempt == prev.Attempt {
			if next.RolloutRepo == "" {
				next.RolloutRepo = prev.RolloutRepo
			}
			if next.RolloutPR == 0 {
				next.RolloutPR = prev.RolloutPR
			}
			if next.RolloutMergeSHA == "" {
				next.RolloutMergeSHA = prev.RolloutMergeSHA
			}
			if next.RolloutMergeMethod == "" {
				next.RolloutMergeMethod = prev.RolloutMergeMethod
			}
			if next.ExpiresAt.IsZero() && next.State == prev.State {
				next.ExpiresAt = prev.ExpiresAt
			}
		}
	}
	return next
}

// releaseRunFromWake extracts a release run state snapshot from a hub
// release-run wake when the wake carries enough information to know the run's
// state.
func releaseRunFromWake(e supervisorflows.WakeException, now time.Time) (ReleaseRunSnapshot, bool) {
	if e.Flow != supervisorflows.ReleaseRunFlowName {
		return ReleaseRunSnapshot{}, false
	}
	state := strings.ToLower(strings.TrimSpace(wakeFactString(e.Facts, "state")))
	var expiresAt time.Time
	if e.Kind == wakeKindReleaseSoakCheck {
		trigger := strings.ToLower(strings.TrimSpace(wakeFactString(e.Facts, "trigger")))
		if trigger == "end" {
			state = stateSoakEnded
		} else if state == "" {
			state = string(releasecontrol.StateSoaking)
		}
		if maxEnd, ok := wakeFactTime(e.Facts, "max_end_at"); ok {
			expiresAt = maxEnd.Add(soakExpiryGrace).UTC()
		}
	}
	if state == "" {
		return ReleaseRunSnapshot{}, false
	}
	runID := strings.TrimSpace(wakeFactString(e.Facts, "run_id"))
	if runID == "" && e.Target != "" && !strings.HasPrefix(e.Target, "#") {
		runID = strings.TrimSpace(e.Target)
	}
	if runID == "" {
		return ReleaseRunSnapshot{}, false
	}
	if expiresAt.IsZero() && isRolloutOutageState(state) {
		expiresAt = now.UTC().Add(DefaultReleaseRunSnapshotTTL)
	}
	return ReleaseRunSnapshot{
		RunID:              runID,
		Repo:               strings.TrimSpace(e.Repo),
		State:              state,
		Attempt:            wakeFactInt(e.Facts, "attempt"),
		RolloutRepo:        strings.TrimSpace(wakeFactString(e.Facts, "rollout_repo")),
		RolloutPR:          wakeFactInt(e.Facts, "rollout_pr"),
		RolloutMergeSHA:    strings.TrimSpace(wakeFactString(e.Facts, "rollout_merge_sha")),
		RolloutMergeMethod: strings.ToLower(strings.TrimSpace(wakeFactString(e.Facts, "rollout_merge_method"))),
		ExpiresAt:          expiresAt,
		UpdatedAt:          now.UTC(),
	}, true
}

func wakeFactTime(facts map[string]any, key string) (time.Time, bool) {
	if len(facts) == 0 {
		return time.Time{}, false
	}
	switch v := facts[key].(type) {
	case time.Time:
		return v, !v.IsZero()
	case string:
		if s := strings.TrimSpace(v); s != "" {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return t, true
			}
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func wakeFactString(facts map[string]any, key string) string {
	if len(facts) == 0 {
		return ""
	}
	s, _ := facts[key].(string)
	return s
}

func wakeFactInt(facts map[string]any, key string) int {
	if len(facts) == 0 {
		return 0
	}
	switch v := facts[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}

func (b *HubBridge) store() *Store {
	if b.cfg.Dispatcher == nil {
		return nil
	}
	return b.cfg.Dispatcher.Store
}

// loadCachedReleaseRuns seeds the bridge's in-memory release run cache from
// runtime-state.json so a supervisor that restarts while the hub is already
// down still knows about an active rollout or soak.
func (b *HubBridge) loadCachedReleaseRuns() {
	st := b.store()
	if st == nil {
		return
	}
	s, err := st.Load()
	if err != nil || len(s.ReleaseRuns) == 0 {
		return
	}
	now := b.clock.Now().UTC()
	b.mu.Lock()
	if b.releaseRuns == nil {
		b.releaseRuns = map[string]ReleaseRunSnapshot{}
	}
	for k, v := range s.ReleaseRuns {
		if !isClearReleaseState(v.State) && !isReleaseRunExpired(v, now) {
			b.releaseRuns[k] = v
		}
	}
	b.mu.Unlock()
}

// ObserveReleaseRun caches a hub release run's last-known state in memory and
// persists it in runtime-state.json so it survives both a hub outage and a
// supervisor restart. Terminal states (released, cancelled) and soak-end clear
// the entry.
func (b *HubBridge) ObserveReleaseRun(snap ReleaseRunSnapshot) {
	snap.RunID = strings.TrimSpace(snap.RunID)
	snap.Repo = strings.TrimSpace(snap.Repo)
	snap.State = strings.ToLower(strings.TrimSpace(snap.State))
	if snap.RunID == "" || snap.State == "" {
		return
	}
	if snap.UpdatedAt.IsZero() {
		snap.UpdatedAt = b.clock.Now().UTC()
	}
	if snap.ExpiresAt.IsZero() && isRolloutOutageState(snap.State) {
		snap.ExpiresAt = snap.UpdatedAt.Add(DefaultReleaseRunSnapshotTTL)
	}
	key := releaseRunKey(snap)
	clear := isClearReleaseState(snap.State)
	terminal := isTerminalReleaseState(snap.State)

	b.mu.Lock()
	if b.releaseRuns == nil {
		b.releaseRuns = map[string]ReleaseRunSnapshot{}
	}
	if clear {
		delete(b.releaseRuns, key)
	} else {
		snap = mergeReleaseRun(b.releaseRuns[key], snap)
		b.releaseRuns[key] = snap
		pruneReleaseRuns(b.releaseRuns)
	}
	b.mu.Unlock()

	if st := b.store(); st != nil {
		now := b.clock.Now().UTC()
		_, _ = st.Update(func(s *RuntimeState) {
			if clear {
				delete(s.ReleaseRuns, key)
				if len(s.ReleaseRuns) == 0 {
					s.ReleaseRuns = nil
				}
				if terminal {
					closeAnsweredForRun(s, snap.RunID, snap.Repo, "release run "+snap.RunID+" "+snap.State, now)
				}
				return
			}
			if s.ReleaseRuns == nil {
				s.ReleaseRuns = map[string]ReleaseRunSnapshot{}
			}
			s.ReleaseRuns[key] = mergeReleaseRun(s.ReleaseRuns[key], snap)
		})
	}
}

func (b *HubBridge) observeReleaseWake(e supervisorflows.WakeException) {
	if snap, ok := releaseRunFromWake(e, b.clock.Now()); ok {
		b.ObserveReleaseRun(snap)
	}
}

// onConnected resets the lost-connection outage tracker once the hub stream
// has stayed up for hubHealthyAfter, and resolves any open hub-lost-during-
// rollout escalations.
func (b *HubBridge) onConnected() {
	b.clearOutage("hub connection restored")
}

// clearOutage resets the lost-connection outage tracker and resolves any open
// hub-lost-during-rollout escalations with reason.
func (b *HubBridge) clearOutage(reason string) {
	b.mu.Lock()
	b.disconnectedSince = time.Time{}
	b.escalatedOutage = false
	b.outageRank = 0
	b.mu.Unlock()

	if st := b.store(); st != nil {
		now := b.clock.Now()
		if _, err := st.Update(func(s *RuntimeState) {
			closeEscalationsWhere(s, func(r EscalationRecord) (bool, string) {
				if r.Kind == EscalationKindHubLostDuringRollout {
					return true, reason
				}
				return false, ""
			}, true, now)
		}); err != nil {
			b.logf("resolving local rollout outage escalations failed: %v", err)
		}
	}
}

// markDisconnected records the start of a hub outage if not already set.
func (b *HubBridge) markDisconnected() {
	now := b.clock.Now()
	b.mu.Lock()
	if b.disconnectedSince.IsZero() {
		b.disconnectedSince = now
	}
	b.mu.Unlock()
}

// onDisconnected records the start of a hub outage (preserving the start time
// across repeated reconnect failures) and checks whether the outage has
// crossed HubLostRolloutDelay during an active rollout or soak.
func (b *HubBridge) onDisconnected(ctx context.Context) {
	b.markDisconnected()
	b.checkLostRollout(ctx)
}

// nextLostRolloutWait reports how long until an active rollout/soak outage
// reaches HubLostRolloutDelay, when one is pending and has not escalated yet.
func (b *HubBridge) nextLostRolloutWait() (time.Duration, bool) {
	now := b.clock.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.disconnectedSince.IsZero() || b.escalatedOutage {
		return 0, false
	}
	hasActive := false
	for _, r := range b.releaseRuns {
		if isRolloutOutageState(r.State) && !isReleaseRunExpired(r, now) {
			hasActive = true
			break
		}
	}
	if !hasActive {
		return 0, false
	}
	rem := b.lostRolloutDelay - now.Sub(b.disconnectedSince)
	if rem < 0 {
		rem = 0
	}
	return rem, true
}

// checkLostRollout raises one local sev1 escalation per active rolling_out or
// soaking release run once the hub connection has been lost for at least
// HubLostRolloutDelay, including the exact rollout revert command.
func (b *HubBridge) checkLostRollout(ctx context.Context) {
	now := b.clock.Now()
	b.mu.Lock()
	if b.disconnectedSince.IsZero() || b.escalatedOutage {
		b.mu.Unlock()
		return
	}
	elapsed := now.Sub(b.disconnectedSince)
	if elapsed < b.lostRolloutDelay {
		b.mu.Unlock()
		return
	}
	var active []ReleaseRunSnapshot
	for k, r := range b.releaseRuns {
		if isReleaseRunExpired(r, now) {
			delete(b.releaseRuns, k)
			continue
		}
		if isRolloutOutageState(r.State) {
			active = append(active, r)
		}
	}
	if len(active) == 0 {
		b.mu.Unlock()
		return
	}
	if b.outageRank == 0 {
		b.outageCount++
		b.outageRank = b.outageCount
	}
	rank := b.outageRank
	b.mu.Unlock()

	sort.Slice(active, func(i, j int) bool {
		if active[i].Repo != active[j].Repo {
			return active[i].Repo < active[j].Repo
		}
		return active[i].RunID < active[j].RunID
	})

	elapsedRounded := elapsed.Truncate(time.Second)
	var escStore *EscalationStore
	if st := b.store(); st != nil {
		escStore = NewEscalationStore(st, b.clock)
	}
	allWritten := true
	for _, run := range active {
		revertCmd := RolloutRevertCommand(run)
		fields := EscalationFields{
			Flow:           supervisorflows.ReleaseRunFlowName,
			Kind:           EscalationKindHubLostDuringRollout,
			Repo:           run.Repo,
			Target:         run.RunID,
			RunID:          run.RunID,
			Summary:        fmt.Sprintf("Hub unreachable from this host for %s while release run %s is %s", elapsedRounded, run.RunID, run.State),
			Diagnosis:      fmt.Sprintf("Hub at %s has been unreachable from this host for %s during release run %s (%s); if the hub is down, it cannot roll itself back.", b.cfg.Address, elapsedRounded, run.RunID, run.State),
			Recommendation: revertCmd,
			AtRisk:         []string{supervisorflows.AtRiskProduction, supervisorflows.AtRiskRelease},
			Blocking:       true,
			Impact:         fmt.Sprintf("Hub is unreachable from this host during release run %s (%s); if the hub is down it cannot roll itself back", run.RunID, run.State),
			ConditionRank:  &rank,
		}
		var rec EscalationRecord
		if escStore != nil {
			var err error
			rec, _, err = escStore.Record(ctx, fields)
			if err != nil {
				allWritten = false
				b.logf("recording local rollout outage escalation for %s failed: %v", run.RunID, err)
				continue
			}
		}
		if b.cfg.Dispatcher != nil && b.cfg.Dispatcher.Sink != nil {
			dedupKey := rec.DedupKey
			if dedupKey == "" {
				dedupKey = strings.Join([]string{fields.Flow, fields.Kind, fields.Repo, fields.Target}, "|")
			}
			we := supervisorflows.WakeException{
				Schema:    supervisorflows.WakeSchema,
				Flow:      supervisorflows.ReleaseRunFlowName,
				Kind:      EscalationKindHubLostDuringRollout,
				Severity:  supervisorflows.WakeEscalate,
				Repo:      run.Repo,
				Target:    run.RunID,
				Summary:   fields.Summary,
				DedupKey:  dedupKey,
				CreatedAt: now.UTC().Format(time.RFC3339),
				Facts: map[string]any{
					"run_id":         run.RunID,
					"state":          run.State,
					"attempt":        run.Attempt,
					"hub_address":    b.cfg.Address,
					"revert_command": revertCmd,
					"escalation_id":  rec.ID,
				},
			}
			if err := b.cfg.Dispatcher.Wake(ctx, we); err != nil {
				b.logf("delivering local wake for rollout outage %s failed: %v", run.RunID, err)
			}
		}
		b.logf("local escalation (%s): %s — revert: %s", EscalationKindHubLostDuringRollout, fields.Summary, revertCmd)
	}
	if allWritten {
		b.mu.Lock()
		if !b.disconnectedSince.IsZero() {
			b.escalatedOutage = true
		}
		b.mu.Unlock()
	}
}
