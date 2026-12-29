package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func testReleaseRunsContract(t *testing.T, s Store) {
	t.Run("runs crud, filter, cas, cascade", func(t *testing.T) {
		testReleaseRunsCRUD(t, s)
	})
	t.Run("one live run per plan, control replaced only while unbound", func(t *testing.T) {
		testReleaseRunPerPlan(t, s)
	})
	t.Run("steps intent, result, transition, adoption", func(t *testing.T) {
		testReleaseStepsCRUD(t, s)
	})
	t.Run("step row locks acquire, renew, expire, release, contention", func(t *testing.T) {
		testReleaseStepLocks(t, s)
	})
	t.Run("release train hold_run_id read, set, clear", func(t *testing.T) {
		testReleaseTrainHoldRunID(t, s)
	})
	t.Run("release train hold and hold_run_id written in one statement", func(t *testing.T) {
		testUpsertReleaseTrainRunHold(t, s)
	})
}

func testReleaseRunsCRUD(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/lotan")
	mustRepo(t, s, "o/other")

	if _, err := s.CreateReleaseRun(ctx, ReleaseRun{HubRepoID: "o/missing", State: ReleaseRunPreparing}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateReleaseRun unknown repo = %v, want ErrNotFound", err)
	}
	if _, err := s.CreateReleaseRun(ctx, ReleaseRun{HubRepoID: "o/lotan", State: "bogus"}); err == nil {
		t.Fatal("CreateReleaseRun accepted invalid state")
	}

	r1, err := s.CreateReleaseRun(ctx, ReleaseRun{
		PlanID:        "plan-1",
		HubRepoID:     "o/lotan",
		State:         ReleaseRunPreparing,
		ControlJSON:   `{"soakMinutes":60}`,
		ControlDigest: "sha256:aaa",
		CreatedAt:     t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun r1: %v", err)
	}
	if r1.RunID == "" || r1.Attempt != 1 || r1.BaselineJSON != "{}" || r1.SoakJSON != "{}" {
		t.Fatalf("unexpected defaults on r1: %+v", r1)
	}
	if _, err := s.CreateReleaseRun(ctx, ReleaseRun{RunID: r1.RunID, HubRepoID: "o/lotan", State: ReleaseRunPreparing}); !errors.Is(err, ErrReleaseRunExists) {
		t.Fatalf("duplicate CreateReleaseRun = %v, want ErrReleaseRunExists", err)
	}

	got, err := s.GetReleaseRun(ctx, r1.RunID)
	if err != nil || !reflect.DeepEqual(got, r1) {
		t.Fatalf("GetReleaseRun = %+v, %v; want %+v", got, err, r1)
	}
	if _, err := s.GetReleaseRun(ctx, "no-such-run"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleaseRun missing = %v, want ErrNotFound", err)
	}

	// Update run state, attempt, baseline and soak JSON.
	r1.State = ReleaseRunSoaking
	r1.BaselineJSON = `{"warnRate":0.1}`
	r1.SoakJSON = `{"samples":5}`
	r1.UpdatedAt = t0.Add(5 * time.Minute)
	if err := s.UpdateReleaseRun(ctx, r1); err != nil {
		t.Fatalf("UpdateReleaseRun: %v", err)
	}
	got, err = s.GetReleaseRun(ctx, r1.RunID)
	if err != nil || !reflect.DeepEqual(got, r1) {
		t.Fatalf("after UpdateReleaseRun = %+v, %v; want %+v", got, err, r1)
	}
	if err := s.UpdateReleaseRun(ctx, ReleaseRun{RunID: "no-such-run", State: ReleaseRunReleased}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleaseRun missing = %v, want ErrNotFound", err)
	}

	// Compare-and-set state transition: the stored state and updated_at
	// must both be the ones the writer read.
	read := r1.UpdatedAt
	r1.State = ReleaseRunFixing
	r1.Attempt = 2
	r1.UpdatedAt = t0.Add(10 * time.Minute)
	if err := s.UpdateReleaseRunIfState(ctx, r1, ReleaseRunPreparing, read); !errors.Is(err, ErrReleaseRunConflict) {
		t.Fatalf("UpdateReleaseRunIfState stale state = %v, want ErrReleaseRunConflict", err)
	}
	// Another writer changed the soak without moving the state: a write
	// based on the earlier read is refused, not applied over it.
	soak := r1
	soak.State, soak.Attempt, soak.SoakJSON, soak.UpdatedAt = ReleaseRunSoaking, 1, `{"failed":"by the supervisor"}`, t0.Add(7*time.Minute)
	if err := s.UpdateReleaseRunIfState(ctx, soak, ReleaseRunSoaking, read); err != nil {
		t.Fatalf("UpdateReleaseRunIfState soak = %v", err)
	}
	if err := s.UpdateReleaseRunIfState(ctx, r1, ReleaseRunSoaking, read); !errors.Is(err, ErrReleaseRunConflict) {
		t.Fatalf("UpdateReleaseRunIfState stale updated_at = %v, want ErrReleaseRunConflict", err)
	}
	if got, _ := s.GetReleaseRun(ctx, r1.RunID); got.SoakJSON != soak.SoakJSON {
		t.Fatalf("soak after a stale write = %q, want the other writer's %q kept", got.SoakJSON, soak.SoakJSON)
	}
	r1.SoakJSON = soak.SoakJSON
	if err := s.UpdateReleaseRunIfState(ctx, r1, ReleaseRunSoaking, soak.UpdatedAt); err != nil {
		t.Fatalf("UpdateReleaseRunIfState matching = %v", err)
	}
	if err := s.UpdateReleaseRunIfState(ctx, ReleaseRun{RunID: "no-such-run", State: ReleaseRunCancelled}, ReleaseRunFixing, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleaseRunIfState missing = %v, want ErrNotFound", err)
	}

	// Create second run on same repo and one on another repo for filtering/ordering.
	r2, err := s.CreateReleaseRun(ctx, ReleaseRun{
		RunID:     "run-2",
		PlanID:    "plan-2",
		HubRepoID: "o/lotan",
		State:     ReleaseRunReleased,
		CreatedAt: t0.Add(1 * time.Minute),
		UpdatedAt: t0.Add(20 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun r2: %v", err)
	}
	if _, err := s.CreateReleaseRun(ctx, ReleaseRun{
		RunID:     "run-other",
		PlanID:    "plan-other",
		HubRepoID: "o/other",
		State:     ReleaseRunPreparing,
		CreatedAt: t0,
		UpdatedAt: t0.Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateReleaseRun other: %v", err)
	}

	// List by repo: newest updated_at first (r2 then r1).
	byRepo, err := s.ListReleaseRuns(ctx, ReleaseRunFilter{HubRepoID: "o/lotan"})
	if err != nil {
		t.Fatalf("ListReleaseRuns by repo: %v", err)
	}
	if len(byRepo) != 2 || byRepo[0].RunID != r2.RunID || byRepo[1].RunID != r1.RunID {
		t.Fatalf("ListReleaseRuns by repo = %+v, want [%s, %s]", byRepo, r2.RunID, r1.RunID)
	}
	byState, err := s.ListReleaseRuns(ctx, ReleaseRunFilter{HubRepoID: "o/lotan", States: []string{ReleaseRunFixing}})
	if err != nil || len(byState) != 1 || byState[0].RunID != r1.RunID {
		t.Fatalf("ListReleaseRuns by state = %+v, %v", byState, err)
	}
	byPlan, err := s.ListReleaseRuns(ctx, ReleaseRunFilter{PlanID: "plan-2", Limit: 1})
	if err != nil || len(byPlan) != 1 || byPlan[0].RunID != r2.RunID {
		t.Fatalf("ListReleaseRuns by plan = %+v, %v", byPlan, err)
	}

	// DeleteRepo cascades runs and their steps.
	step, err := s.CreateReleaseStep(ctx, ReleaseStep{RunID: "run-other", Seq: 1, Kind: "prepare", CreatedAt: t0})
	if err != nil {
		t.Fatalf("CreateReleaseStep for cascade: %v", err)
	}
	if err := s.DeleteRepo(ctx, "o/other"); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if _, err := s.GetReleaseRun(ctx, "run-other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("run survived DeleteRepo: %v", err)
	}
	if _, err := s.GetReleaseStep(ctx, step.StepID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("step survived DeleteRepo cascade: %v", err)
	}
}

// @spec-drift-reviewed: lotan-cxpa7.20
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
func testReleaseRunPerPlan(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/attach")
	live := []string{ReleaseRunPreparing, ReleaseRunSoaking}

	// Concurrent attaches of one plan create exactly one run.
	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created []ReleaseRun
		exists  int
	)
	wg.Add(n)
	for range n {
		go func() {
			defer wg.Done()
			r, err := s.CreateReleaseRunForPlan(ctx, ReleaseRun{PlanID: "plan-a", HubRepoID: "o/attach", State: ReleaseRunPreparing, CreatedAt: t0}, live)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created = append(created, r)
			case errors.Is(err, ErrReleaseRunExists):
				exists++
			default:
				t.Errorf("CreateReleaseRunForPlan: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(created) != 1 || exists != n-1 {
		t.Fatalf("concurrent create: %d created, %d refused; want 1 and %d", len(created), exists, n-1)
	}
	runs, err := s.ListReleaseRuns(ctx, ReleaseRunFilter{HubRepoID: "o/attach", PlanID: "plan-a"})
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs of plan-a = %+v, %v; want one", runs, err)
	}
	run := created[0]

	// Replacing the control works while unbound and is refused once a digest is bound.
	if err := s.ReplaceReleaseRunControl(ctx, run.RunID, ReleaseRunPreparing, `{"items":[{"pr":2}]}`, t0.Add(time.Minute)); err != nil {
		t.Fatalf("ReplaceReleaseRunControl unbound: %v", err)
	}
	if got, _ := s.GetReleaseRun(ctx, run.RunID); got.ControlJSON != `{"items":[{"pr":2}]}` {
		t.Fatalf("control after replace = %s", got.ControlJSON)
	}
	if err := s.ReplaceReleaseRunControl(ctx, run.RunID, ReleaseRunSoaking, `{}`, t0); !errors.Is(err, ErrReleaseRunConflict) {
		t.Fatalf("replace with a stale state = %v, want ErrReleaseRunConflict", err)
	}
	bound, _ := s.GetReleaseRun(ctx, run.RunID)
	bound.ControlDigest = "sha256:bound"
	if err := s.UpdateReleaseRun(ctx, bound); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceReleaseRunControl(ctx, run.RunID, ReleaseRunPreparing, `{}`, t0); !errors.Is(err, ErrReleaseRunConflict) {
		t.Fatalf("replace of a bound run = %v, want ErrReleaseRunConflict", err)
	}
	if err := s.ReplaceReleaseRunControl(ctx, "no-such-run", ReleaseRunPreparing, `{}`, t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replace of a missing run = %v, want ErrNotFound", err)
	}

	// A finished run does not block a new one for the same plan.
	bound.State = ReleaseRunCancelled
	if err := s.UpdateReleaseRun(ctx, bound); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateReleaseRunForPlan(ctx, ReleaseRun{PlanID: "plan-a", HubRepoID: "o/attach", State: ReleaseRunPreparing}, live); err != nil {
		t.Fatalf("create after the live run was cancelled: %v", err)
	}
}

func testReleaseStepsCRUD(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/steps")
	run, err := s.CreateReleaseRun(ctx, ReleaseRun{
		RunID: "run-steps", PlanID: "p1", HubRepoID: "o/steps", State: ReleaseRunPreparing, CreatedAt: t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun: %v", err)
	}

	if _, err := s.CreateReleaseStep(ctx, ReleaseStep{RunID: "no-run", Seq: 1, Kind: "prepare"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateReleaseStep missing run = %v, want ErrNotFound", err)
	}

	// Record step 1 intent, then mark succeeded.
	st1, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Attempt: 1, Seq: 1, Kind: "prepare", TargetRepo: "o/steps", CreatedAt: t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep st1: %v", err)
	}
	if st1.Status != ReleaseStepPending || st1.DetailJSON != "{}" {
		t.Fatalf("unexpected defaults on st1: %+v", st1)
	}
	// Duplicate (run_id, attempt, seq) rejected.
	if _, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Attempt: 1, Seq: 1, Kind: "prepare", CreatedAt: t0,
	}); !errors.Is(err, ErrReleaseStepExists) {
		t.Fatalf("duplicate (run, attempt, seq) = %v, want ErrReleaseStepExists", err)
	}
	// Same seq in attempt 2 is allowed.
	stA2, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Attempt: 2, Seq: 1, Kind: "prepare", CreatedAt: t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep attempt 2: %v", err)
	}

	if err := s.UpdateReleaseStepResult(ctx, st1.StepID, ReleaseStepSucceeded, "pr#42", `{"sha":"abc"}`, t0.Add(time.Minute)); err != nil {
		t.Fatalf("UpdateReleaseStepResult st1: %v", err)
	}
	if err := s.UpdateReleaseStepResult(ctx, "missing", ReleaseStepSucceeded, "", "", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleaseStepResult missing = %v, want ErrNotFound", err)
	}

	// Step 2 dispatched -> atomically claimed to running once.
	st2, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Attempt: 1, Seq: 2, Kind: "operator", TargetRepo: "tehomio/tevel",
		Status: ReleaseStepDispatched, DetailJSON: `{"nonceHash":"h1"}`, CreatedAt: t0.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep st2: %v", err)
	}
	// Step 3 pending after step 2.
	st3, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Attempt: 1, Seq: 3, Kind: "soak", TargetRepo: "o/steps", CreatedAt: t0.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep st3: %v", err)
	}

	// FindUnfinishedReleaseStep returns lowest seq unfinished (st2, not st1 or st3).
	unfinished, err := s.FindUnfinishedReleaseStep(ctx, run.RunID, 1)
	if err != nil || unfinished.StepID != st2.StepID {
		t.Fatalf("FindUnfinishedReleaseStep = %+v, %v; want %s", unfinished, err, st2.StepID)
	}

	// Atomic dispatched -> running succeeds once; second claim returns ErrReleaseStepConflict.
	if err := s.TransitionReleaseStepStatus(ctx, st2.StepID, ReleaseStepDispatched, ReleaseStepRunning, "gha-run-99", `{"claimed":true}`, t0.Add(4*time.Minute)); err != nil {
		t.Fatalf("first TransitionReleaseStepStatus: %v", err)
	}
	if err := s.TransitionReleaseStepStatus(ctx, st2.StepID, ReleaseStepDispatched, ReleaseStepRunning, "gha-run-100", `{}`, t0.Add(5*time.Minute)); !errors.Is(err, ErrReleaseStepConflict) {
		t.Fatalf("second TransitionReleaseStepStatus = %v, want ErrReleaseStepConflict", err)
	}
	if err := s.TransitionReleaseStepStatus(ctx, "no-step", ReleaseStepDispatched, ReleaseStepRunning, "", "", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TransitionReleaseStepStatus missing = %v, want ErrNotFound", err)
	}

	// Complete st2 and st3 -> FindUnfinishedReleaseStep returns ErrNotFound.
	if err := s.UpdateReleaseStepResult(ctx, st2.StepID, ReleaseStepSucceeded, "gha-run-99", `{"ok":true}`, t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("complete st2: %v", err)
	}
	if err := s.UpdateReleaseStepResult(ctx, st3.StepID, ReleaseStepSkipped, "", `{}`, t0.Add(7*time.Minute)); err != nil {
		t.Fatalf("skip st3: %v", err)
	}
	if _, err := s.FindUnfinishedReleaseStep(ctx, run.RunID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindUnfinishedReleaseStep after all finished = %v, want ErrNotFound", err)
	}

	// ListReleaseSteps returns attempt 1 ordered by seq ASC, excluding attempt 2.
	steps, err := s.ListReleaseSteps(ctx, run.RunID, 1)
	if err != nil {
		t.Fatalf("ListReleaseSteps: %v", err)
	}
	if len(steps) != 3 || steps[0].StepID != st1.StepID || steps[1].StepID != st2.StepID || steps[2].StepID != st3.StepID {
		t.Fatalf("ListReleaseSteps attempt 1 = %+v", steps)
	}
	if steps[1].ExternalRef != "gha-run-99" || steps[1].Status != ReleaseStepSucceeded {
		t.Fatalf("step 2 fields = %+v", steps[1])
	}
	stepsA2, err := s.ListReleaseSteps(ctx, run.RunID, 2)
	if err != nil || len(stepsA2) != 1 || stepsA2[0].StepID != stA2.StepID {
		t.Fatalf("ListReleaseSteps attempt 2 = %+v, %v", stepsA2, err)
	}
}

func testReleaseStepLocks(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/locks")
	run, err := s.CreateReleaseRun(ctx, ReleaseRun{
		RunID: "run-locks", HubRepoID: "o/locks", State: ReleaseRunRollingOut, CreatedAt: t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun: %v", err)
	}
	st, err := s.CreateReleaseStep(ctx, ReleaseStep{
		RunID: run.RunID, Seq: 1, Kind: "rollout", CreatedAt: t0,
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep: %v", err)
	}

	if _, err := s.AcquireReleaseStepLock(ctx, "no-step", "srv-a", t0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Acquire missing = %v, want ErrNotFound", err)
	}

	// Server A acquires with default 2m TTL.
	locked, err := s.AcquireReleaseStepLock(ctx, st.StepID, "srv-a", t0, 0)
	if err != nil {
		t.Fatalf("Acquire srv-a: %v", err)
	}
	if locked.LockHolder != "srv-a" || locked.LockExpiresAt == nil || !locked.LockExpiresAt.Equal(t0.Add(DefaultReleaseStepLockTTL)) {
		t.Fatalf("locked = %+v, want holder srv-a expiring at %v", locked, t0.Add(DefaultReleaseStepLockTTL))
	}

	// Server B is refused while lock is unexpired.
	if _, err := s.AcquireReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(time.Minute), 0); !errors.Is(err, ErrReleaseStepLocked) {
		t.Fatalf("Acquire srv-b while held = %v, want ErrReleaseStepLocked", err)
	}
	if _, err := s.RenewReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(time.Minute), 0); !errors.Is(err, ErrReleaseStepLocked) {
		t.Fatalf("Renew srv-b while held by srv-a = %v, want ErrReleaseStepLocked", err)
	}
	if err := s.ReleaseReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(time.Minute)); !errors.Is(err, ErrReleaseStepLocked) {
		t.Fatalf("Release srv-b while held by srv-a = %v, want ErrReleaseStepLocked", err)
	}

	// Server A renews and re-acquires cleanly.
	renewed, err := s.RenewReleaseStepLock(ctx, st.StepID, "srv-a", t0.Add(time.Minute), 2*time.Minute)
	if err != nil {
		t.Fatalf("Renew srv-a: %v", err)
	}
	if renewed.LockExpiresAt == nil || !renewed.LockExpiresAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("renewed expiry = %v, want %v", renewed.LockExpiresAt, t0.Add(3*time.Minute))
	}
	reacquired, err := s.AcquireReleaseStepLock(ctx, st.StepID, "srv-a", t0.Add(2*time.Minute), 2*time.Minute)
	if err != nil || reacquired.LockExpiresAt == nil || !reacquired.LockExpiresAt.Equal(t0.Add(4*time.Minute)) {
		t.Fatalf("reacquire srv-a = %+v, %v", reacquired, err)
	}

	// Once expired (at t0+4m), srv-a cannot renew, and srv-b can acquire.
	if _, err := s.RenewReleaseStepLock(ctx, st.StepID, "srv-a", t0.Add(4*time.Minute), 2*time.Minute); !errors.Is(err, ErrReleaseStepLocked) {
		t.Fatalf("Renew srv-a after expiry = %v, want ErrReleaseStepLocked", err)
	}
	takenOver, err := s.AcquireReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(4*time.Minute), 2*time.Minute)
	if err != nil || takenOver.LockHolder != "srv-b" {
		t.Fatalf("Acquire srv-b after expiry = %+v, %v", takenOver, err)
	}

	// Server B releases; step becomes unlocked and srv-a can acquire immediately.
	if err := s.ReleaseReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(5*time.Minute)); err != nil {
		t.Fatalf("Release srv-b: %v", err)
	}
	afterRelease, err := s.GetReleaseStep(ctx, st.StepID)
	if err != nil || afterRelease.LockHolder != "" || afterRelease.LockExpiresAt != nil {
		t.Fatalf("after release = %+v, %v", afterRelease, err)
	}
	// Releasing an already-unlocked step is a no-op.
	if err := s.ReleaseReleaseStepLock(ctx, st.StepID, "srv-b", t0.Add(5*time.Minute)); err != nil {
		t.Fatalf("second Release on unlocked step = %v", err)
	}

	// Concurrent contention: exactly one instance wins an unlocked step.
	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners int
		lockedN int
	)
	wg.Add(n)
	for i := 0; i < n; i++ {
		id := "srv-" + string(rune('a'+i))
		go func() {
			defer wg.Done()
			_, err := s.AcquireReleaseStepLock(ctx, st.StepID, id, t0.Add(6*time.Minute), 2*time.Minute)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners++
			case errors.Is(err, ErrReleaseStepLocked):
				lockedN++
			default:
				t.Errorf("unexpected error for %s: %v", id, err)
			}
		}()
	}
	wg.Wait()
	if winners != 1 || lockedN != n-1 {
		t.Fatalf("concurrent acquire: winners=%d locked=%d, want 1 and %d", winners, lockedN, n-1)
	}
}

func testReleaseTrainHoldRunID(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/train")

	if _, err := s.GetReleaseTrainHoldRunID(ctx, "o/train"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleaseTrainHoldRunID before train row = %v, want ErrNotFound", err)
	}
	if err := s.SetReleaseTrainHoldRunID(ctx, "o/train", "run-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetReleaseTrainHoldRunID before train row = %v, want ErrNotFound", err)
	}
	// ClearReleaseTrainHoldRunID is idempotent when no row exists.
	if err := s.ClearReleaseTrainHoldRunID(ctx, "o/train"); err != nil {
		t.Fatalf("ClearReleaseTrainHoldRunID before train row = %v", err)
	}

	train := ReleaseTrain{
		HubRepoID:   "o/train",
		Mode:        ModePatchOnly,
		ReleaseHold: true,
		HoldReason:  "soak failed",
		UpdatedBy:   "lotan-hub",
		UpdatedAt:   t0,
	}
	if err := s.UpsertReleaseTrain(ctx, train); err != nil {
		t.Fatalf("UpsertReleaseTrain: %v", err)
	}

	if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/train"); err != nil || got != "" {
		t.Fatalf("initial hold_run_id = %q, %v; want empty", got, err)
	}
	if err := s.SetReleaseTrainHoldRunID(ctx, "o/train", "run-42"); err != nil {
		t.Fatalf("SetReleaseTrainHoldRunID: %v", err)
	}
	if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/train"); err != nil || got != "run-42" {
		t.Fatalf("hold_run_id after set = %q, %v; want run-42", got, err)
	}
	// Existing ReleaseTrain read path stays unaffected.
	if gotTrain, err := s.GetReleaseTrain(ctx, "o/train"); err != nil || !reflect.DeepEqual(gotTrain, train) {
		t.Fatalf("GetReleaseTrain after set hold_run_id = %+v, %v; want %+v", gotTrain, err, train)
	}

	if err := s.ClearReleaseTrainHoldRunID(ctx, "o/train"); err != nil {
		t.Fatalf("ClearReleaseTrainHoldRunID: %v", err)
	}
	if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/train"); err != nil || got != "" {
		t.Fatalf("hold_run_id after clear = %q, %v; want empty", got, err)
	}
}

// testUpsertReleaseTrainRunHold: the train row and hold_run_id are written
// together (lotan-cxpa7.25 N4), so a hold never stands without the run it
// names, on an insert and on an update, and a failed write stores neither.
func testUpsertReleaseTrainRunHold(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/runhold")
	held := ReleaseTrain{HubRepoID: "o/runhold", Mode: ModePatchOnly, ReleaseHold: true, HoldReason: "soak failed",
		UpdatedBy: "lotan-hub", UpdatedAt: t0}
	read := func() (ReleaseTrain, string) {
		t.Helper()
		rt, err := s.GetReleaseTrain(ctx, "o/runhold")
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.GetReleaseTrainHoldRunID(ctx, "o/runhold")
		if err != nil {
			t.Fatal(err)
		}
		return rt, id
	}

	// A failing write (unknown repository) stores nothing.
	if err := s.UpsertReleaseTrainRunHold(ctx, ReleaseTrain{HubRepoID: "o/missing", ReleaseHold: true, UpdatedAt: t0}, "run-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpsertReleaseTrainRunHold unknown repo = %v, want ErrNotFound", err)
	}
	if err := s.UpsertReleaseTrainRunHold(ctx, ReleaseTrain{HubRepoID: "o/runhold", Mode: "bogus", ReleaseHold: true, UpdatedAt: t0}, "run-1"); err == nil {
		t.Fatal("UpsertReleaseTrainRunHold accepted an invalid mode")
	}
	if _, err := s.GetReleaseTrain(ctx, "o/runhold"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("release train after failed writes = %v, want none stored", err)
	}

	// Inserted with its run.
	if err := s.UpsertReleaseTrainRunHold(ctx, held, "run-1"); err != nil {
		t.Fatalf("UpsertReleaseTrainRunHold insert: %v", err)
	}
	if rt, id := read(); !reflect.DeepEqual(rt, held) || id != "run-1" {
		t.Fatalf("after insert = %+v (hold_run_id %q), want %+v naming run-1", rt, id, held)
	}

	// Updated with another run, then with none.
	moved := held
	moved.HoldReason, moved.DeployHold, moved.UpdatedAt = "soak failed again", true, t0.Add(time.Minute)
	if err := s.UpsertReleaseTrainRunHold(ctx, moved, "run-2"); err != nil {
		t.Fatalf("UpsertReleaseTrainRunHold update: %v", err)
	}
	if rt, id := read(); !reflect.DeepEqual(rt, moved) || id != "run-2" {
		t.Fatalf("after update = %+v (hold_run_id %q), want %+v naming run-2", rt, id, moved)
	}
	lifted := moved
	lifted.ReleaseHold, lifted.HoldReason = false, ""
	if err := s.UpsertReleaseTrainRunHold(ctx, lifted, ""); err != nil {
		t.Fatalf("UpsertReleaseTrainRunHold without a run: %v", err)
	}
	if rt, id := read(); !reflect.DeepEqual(rt, lifted) || id != "" {
		t.Fatalf("after clearing = %+v (hold_run_id %q), want %+v naming no run", rt, id, lifted)
	}

	// Conditional CAS writes (P2-4): insert on zero expectedUpdatedAt, conflict
	// on concurrent insert/update, and hold_run_id preservation on UpsertReleaseTrainIfUpdatedAt.
	mustRepo(t, s, "o/runcas")
	casT1 := t0.Add(10 * time.Minute)
	casT2 := t0.Add(11 * time.Minute)
	casT3 := t0.Add(12 * time.Minute)
	casInit := ReleaseTrain{HubRepoID: "o/runcas", Mode: ModePatchOnly, ReleaseHold: true, HoldReason: "soak", UpdatedBy: "lotan-server", UpdatedAt: casT1}
	if err := s.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, casInit, "run-cas", time.Time{}); err != nil {
		t.Fatalf("UpsertReleaseTrainRunHoldIfUpdatedAt initial insert: %v", err)
	}
	if err := s.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, casInit, "run-other", time.Time{}); !errors.Is(err, ErrReleaseTrainConflict) {
		t.Fatalf("duplicate zero-timestamp insert = %v, want ErrReleaseTrainConflict", err)
	}
	if err := s.UpsertReleaseTrainIfUpdatedAt(ctx, ReleaseTrain{HubRepoID: "o/missing", UpdatedAt: casT1}, time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpsertReleaseTrainIfUpdatedAt unknown repo = %v, want ErrNotFound", err)
	}
	// UpsertReleaseTrainIfUpdatedAt with matching updated_at updates fields
	// while keeping hold_run_id untouched.
	casNext := casInit
	casNext.Mode, casNext.UpdatedAt = ModeAcceptingCapabilities, casT2
	if err := s.UpsertReleaseTrainIfUpdatedAt(ctx, casNext, casT1); err != nil {
		t.Fatalf("UpsertReleaseTrainIfUpdatedAt matching updated_at: %v", err)
	}
	if id, err := s.GetReleaseTrainHoldRunID(ctx, "o/runcas"); err != nil || id != "run-cas" {
		t.Fatalf("hold_run_id after UpsertReleaseTrainIfUpdatedAt = (%q, %v), want run-cas", id, err)
	}
	// Stale updated_at conflicts on both conditional methods.
	casStale := casNext
	casStale.UpdatedAt = casT3
	if err := s.UpsertReleaseTrainIfUpdatedAt(ctx, casStale, casT1); !errors.Is(err, ErrReleaseTrainConflict) {
		t.Fatalf("stale UpsertReleaseTrainIfUpdatedAt = %v, want ErrReleaseTrainConflict", err)
	}
	if err := s.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, casStale, "", casT1); !errors.Is(err, ErrReleaseTrainConflict) {
		t.Fatalf("stale UpsertReleaseTrainRunHoldIfUpdatedAt = %v, want ErrReleaseTrainConflict", err)
	}
	// Matching updated_at clears hold_run_id atomically.
	casClear := casNext
	casClear.ReleaseHold, casClear.HoldReason, casClear.UpdatedAt = false, "", casT3
	if err := s.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, casClear, "", casT2); err != nil {
		t.Fatalf("UpsertReleaseTrainRunHoldIfUpdatedAt clear: %v", err)
	}
	if id, err := s.GetReleaseTrainHoldRunID(ctx, "o/runcas"); err != nil || id != "" {
		t.Fatalf("hold_run_id after CAS clear = (%q, %v), want empty", id, err)
	}
}

// TestMigrateV9ToV13PreservesDataAndSupportsDowngrade verifies:
//   - LatestSchemaVersion is at least 13 (tolerating the reserved v11 gap);
//   - upgrading a v9-seeded store via MigrateTo preserves existing
//     hub_release_train and hub_release_plans rows;
//   - v13 tables and hold_run_id work across reopen; and
//   - pre-v13 release-train queries (old-new-old downgrade) continue to work
//     against the v13 schema without clearing hold_run_id.
func TestMigrateV9ToV13PreservesDataAndSupportsDowngrade(t *testing.T) {
	ctx := context.Background()
	if got := LatestSchemaVersion(); got < 13 {
		t.Fatalf("LatestSchemaVersion() = %d, want >= 13", got)
	}

	path := filepath.Join(t.TempDir(), "hub.sqlite")
	cfg := Config{DSN: path}

	// Seed a DB frozen at schema v9 using MigrateTo.
	if err := MigrateTo(ctx, cfg, 9); err != nil {
		t.Fatalf("MigrateTo(9): %v", err)
	}

	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at) VALUES ('o/v9', 'h', 3306, 'd', ?)`,
		`INSERT INTO hub_release_train (hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at)
VALUES ('o/v9', 'patch-only', 'v1.0.0', 0, 1, 'pre-v13 hold', '', 'ops', ?)`,
	} {
		if _, err := db.ExecContext(ctx, stmt, formatTime(t0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_release_runs`); err == nil {
		t.Fatal("v9 store already has hub_release_runs")
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_release_steps`); err == nil {
		t.Fatal("v9 store already has hub_release_steps")
	}
	_ = db.Close()

	wantTrain := ReleaseTrain{
		HubRepoID: "o/v9", Mode: ModePatchOnly, LastMajorTag: "v1.0.0",
		ReleaseHold: true, HoldReason: "pre-v13 hold", UpdatedBy: "ops", UpdatedAt: t0,
	}

	// Upgrade to v13, exercise new tables + hold_run_id, then reopen idempotently.
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, cfg)
		if err != nil {
			t.Fatalf("Open #%d: %v", i, err)
		}
		if got, err := s.GetReleaseTrain(ctx, "o/v9"); err != nil || !reflect.DeepEqual(got, wantTrain) {
			t.Fatalf("Open #%d: GetReleaseTrain = %+v, %v; want %+v", i, got, err, wantTrain)
		}
		if i == 0 {
			if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/v9"); err != nil || got != "" {
				t.Fatalf("initial hold_run_id after upgrade = %q, %v; want empty", got, err)
			}
			run, err := s.CreateReleaseRun(ctx, ReleaseRun{
				RunID: "run-v13", PlanID: "p1", HubRepoID: "o/v9", State: ReleaseRunPreparing, CreatedAt: t0,
			})
			if err != nil {
				t.Fatalf("CreateReleaseRun after upgrade: %v", err)
			}
			step, err := s.CreateReleaseStep(ctx, ReleaseStep{
				StepID: "step-v13", RunID: run.RunID, Seq: 1, Kind: "prepare", CreatedAt: t0,
			})
			if err != nil {
				t.Fatalf("CreateReleaseStep after upgrade: %v", err)
			}
			if _, err := s.AcquireReleaseStepLock(ctx, step.StepID, "srv-1", t0, 2*time.Minute); err != nil {
				t.Fatalf("AcquireReleaseStepLock after upgrade: %v", err)
			}
			if err := s.SetReleaseTrainHoldRunID(ctx, "o/v9", run.RunID); err != nil {
				t.Fatalf("SetReleaseTrainHoldRunID after upgrade: %v", err)
			}
		} else {
			if r, err := s.GetReleaseRun(ctx, "run-v13"); err != nil || r.State != ReleaseRunPreparing {
				t.Fatalf("reopened run = %+v, %v", r, err)
			}
			if st, err := s.GetReleaseStep(ctx, "step-v13"); err != nil || st.LockHolder != "srv-1" {
				t.Fatalf("reopened step = %+v, %v", st, err)
			}
			if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/v9"); err != nil || got != "run-v13" {
				t.Fatalf("reopened hold_run_id = %q, %v; want run-v13", got, err)
			}
		}
		_ = s.Close()
	}

	// Old-new-old downgrade safety: simulate an older binary reading and
	// writing hub_release_train with only the 9 pre-v13 columns.
	oldDB, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldDB.Close() }()

	var mode, reason string
	if err := oldDB.QueryRowContext(ctx,
		`SELECT mode, hold_reason FROM hub_release_train WHERE hub_repo_id = ?`, "o/v9").Scan(&mode, &reason); err != nil {
		t.Fatalf("pre-v13 SELECT on v13 schema: %v", err)
	}
	if mode != ModePatchOnly || reason != "pre-v13 hold" {
		t.Fatalf("pre-v13 SELECT got (%q, %q)", mode, reason)
	}
	if _, err := oldDB.ExecContext(ctx,
		`INSERT INTO hub_release_train (hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at)
VALUES ('o/v9', 'patch-only', 'v1.0.0', 0, 1, 'old binary update', '', 'old-hub', ?)
ON CONFLICT (hub_repo_id) DO UPDATE SET
  mode = excluded.mode, last_major_tag = excluded.last_major_tag, deploy_hold = excluded.deploy_hold,
  release_hold = excluded.release_hold, hold_reason = excluded.hold_reason,
  prompt_approval_id = excluded.prompt_approval_id, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		formatTime(t0.Add(time.Hour))); err != nil {
		t.Fatalf("pre-v13 UPSERT on v13 schema: %v", err)
	}
	if err := oldDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen with v13 store and verify the old-binary upsert updated the
	// pre-v13 columns without clearing hold_run_id.
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open after pre-v13 UPSERT: %v", err)
	}
	defer func() { _ = s.Close() }()
	if got, err := s.GetReleaseTrainHoldRunID(ctx, "o/v9"); err != nil || got != "run-v13" {
		t.Fatalf("hold_run_id after pre-v13 UPSERT = %q, %v; want run-v13", got, err)
	}
	if gotTrain, err := s.GetReleaseTrain(ctx, "o/v9"); err != nil || gotTrain.UpdatedBy != "old-hub" {
		t.Fatalf("GetReleaseTrain after pre-v13 UPSERT = %+v, %v; want UpdatedBy=old-hub", gotTrain, err)
	}
}

// TestMigrateV13AfterLaterRealMigrations: a store that already ran every
// real migration except v13 (as a hub on main that reached a later version
// before this epic merged) takes the real v13 on the next open, records
// exactly the registered versions and serves release runs and steps.
func TestMigrateV13AfterLaterRealMigrations(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")}
	latest := LatestSchemaVersion()
	if latest <= 13 {
		t.Skipf("no real migration after v13 (latest v%d)", latest)
	}
	saved := migrations
	t.Cleanup(func() { migrations = saved })
	migrations = nil
	for _, m := range saved {
		if m.version != 13 {
			migrations = append(migrations, m)
		}
	}
	if err := MigrateTo(ctx, cfg, latest); err != nil {
		t.Fatalf("MigrateTo(%d) without v13: %v", latest, err)
	}
	migrations = saved

	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open (v13 after v%d): %v", latest, err)
	}
	defer func() { _ = s.Close() }()
	if err := s.UpsertRepo(ctx, Repo{HubRepoID: "o/gap", DoltHost: "h", DoltPort: 3306, DoltDatabase: "d", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateReleaseRun(ctx, ReleaseRun{RunID: "run-gap", PlanID: "p1", HubRepoID: "o/gap", State: ReleaseRunPreparing, CreatedAt: t0})
	if err != nil {
		t.Fatalf("CreateReleaseRun after the gapped v13: %v", err)
	}
	if _, err := s.CreateReleaseStep(ctx, ReleaseStep{StepID: "step-gap", RunID: run.RunID, Seq: 1, Kind: "prepare", CreatedAt: t0}); err != nil {
		t.Fatalf("CreateReleaseStep after the gapped v13: %v", err)
	}

	db, err := openSQLite(ctx, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if want := SchemaVersions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("recorded versions = %v, want %v", got, want)
	}
}
