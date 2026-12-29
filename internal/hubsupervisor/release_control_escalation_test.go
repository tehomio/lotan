package hubsupervisor_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// rcHost routes a release rig's controller passes through the hub host, its
// stale reconciler and a real supervisor runtime.
type rcHost struct {
	t        *testing.T
	g        *rcRig
	h        *hubsupervisor.Host
	sup      *replaySupervisor
	supClock *replayClock
}

func newRCHost(t *testing.T, g *rcRig) *rcHost {
	t.Helper()
	supClock := &replayClock{t: g.clk.now()}
	reg := hubserver.NewRegistry(time.Minute, 0, supClock.now)
	sup := newReplaySupervisor(t, reg, supClock.now)
	h := newHost(t, hubsupervisor.Options{
		Config:         config.DefaultSupervisor(),
		ReleaseControl: g.c,
		Sink:           sup,
		Stale:          &hubsupervisor.StaleReconciler{Repos: g.st, Escalations: sup, Now: g.clk.now},
		Now:            g.clk.now,
	})
	return &rcHost{t: t, g: g, h: h, sup: sup, supClock: supClock}
}

// pass runs one controller pass a minute later and waits for the supervisor.
func (x *rcHost) pass() {
	x.t.Helper()
	x.g.clk.t = x.g.clk.t.Add(time.Minute)
	x.supClock.advance(time.Minute)
	if err := x.h.SyncReleaseControl(context.Background()); err != nil {
		x.t.Fatalf("release control pass: %v", err)
	}
	x.sup.settle()
}

// until runs passes until run id reaches state.
func (x *rcHost) until(id, state string, maxPasses int) {
	x.t.Helper()
	for range maxPasses {
		if x.g.run(x.t, id).State == state {
			return
		}
		x.pass()
	}
	if got := x.g.run(x.t, id).State; got != state {
		x.t.Fatalf("run is %s after %d passes, want %s", got, maxPasses, state)
	}
}

// open are the supervisor's open release run escalations of kind.
func (x *rcHost) open(kind string) []supervisorrun.EscalationRecord {
	var out []supervisorrun.EscalationRecord
	for _, e := range x.sup.state().Escalations {
		if e.Flow == hubsupervisor.ReleaseRunFlowName && e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// closedFor is why escalation id closed, "" while it is not.
func (x *rcHost) closedFor(id string) string {
	for _, c := range x.sup.state().RecentlyClosed {
		if c.ID == id {
			return c.CloseReason
		}
	}
	return ""
}

// TestAReleaseRunsSev1ClosesOnceAPersonResumesItAndItReleases drives a
// release run through the hub host, its stale reconciler and a real
// supervisor runtime: the run that needs a human raises a sev1, which stays
// open (answered) while the run still needs the human, and closes as
// cause_gone, forgetting the answer, once a person resumed the run and it
// released.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run's escalations close once the run moves on
// @spec-drift-reviewed: lotan-cxpa7.21
func TestAReleaseRunsSev1ClosesOnceAPersonResumesItAndItReleases(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.pol.MaxAttempts = 1
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	// Main CI fails on the only attempt: the run stops for a human.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	x := newRCHost(t, g)

	x.until(run.RunID, hubstore.ReleaseRunNeedsHuman, 15)
	open := x.open(hubsupervisor.WakeReleaseNeedsHuman)
	if len(open) != 1 || open[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("release run escalations = %+v, want one sev1 needs-human card", x.sup.state().Escalations)
	}
	card := open[0]
	if card.SuggestedAction != supervisorflows.OwnerDecisionAction || card.Recommendation == "" {
		t.Fatalf("needsHuman card = %+v, want suggested_action=%q and non-empty recommendation", card, supervisorflows.OwnerDecisionAction)
	}
	x.sup.answer(card.ID, "I look at main CI")

	// While the run still needs the human, later passes keep the card.
	for range 3 {
		x.pass()
	}
	if got := x.open(hubsupervisor.WakeReleaseNeedsHuman); len(got) != 1 || got[0].ID != card.ID || len(x.sup.state().Answers) == 0 {
		t.Fatalf("escalations = %+v, want the answered card %s kept while the run needs a human", x.sup.state().Escalations, card.ID)
	}

	// A person fixes main CI and resumes the run at its failed step.
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
	if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
		t.Fatal(err)
	}
	x.until(run.RunID, hubstore.ReleaseRunReleased, 60)

	if got := x.open(hubsupervisor.WakeReleaseNeedsHuman); len(got) != 0 {
		t.Fatalf("open release run escalations = %+v, want none after the run released", got)
	}
	if reason := x.closedFor(card.ID); !strings.Contains(reason, "no longer reports it") {
		t.Fatalf("card %s closed for %q, want closed because its cause is gone", card.ID, reason)
	}
	// A cause_gone close forgets the answer: a later failure asks again.
	if st := x.sup.state(); len(st.Answers) != 0 {
		t.Fatalf("answers = %+v, want the closed card's answer forgotten", st.Answers)
	}
}

// TestAReleaseRunsFreezeStaysOpenUntilItsNextAttemptStarts pins the freeze
// sev1 of a run that failed after its rollout: it stays open while the run
// rolls back and waits for its fix, and closes once the next attempt starts.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run's escalations close once the run moves on
func TestAReleaseRunsFreezeStaysOpenUntilItsNextAttemptStarts(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	x := newRCHost(t, g)
	x.until(run.RunID, hubstore.ReleaseRunSoaking, 40)
	x.pass()
	if _, err := g.c.FailSoak(ctx, run.RunID, "acceptance runs never finish", supActor); err != nil {
		t.Fatal(err)
	}
	x.until(run.RunID, hubstore.ReleaseRunRetrying, 10)
	for range 3 {
		x.pass()
	}
	open := x.open(hubsupervisor.WakeReleaseStepFailed)
	if len(open) != 1 || open[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("release run escalations = %+v, want the freeze sev1 open while the run waits for its fix", x.sup.state().Escalations)
	}

	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): finish acceptance runs", HeadRef: "fix/acceptance", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/acceptance/run.go")
	x.pass()
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	x.until(run.RunID, hubstore.ReleaseRunPreparing, 5)
	x.pass()
	if got := x.open(hubsupervisor.WakeReleaseStepFailed); len(got) != 0 {
		t.Fatalf("open freeze escalations = %+v, want none once the next attempt started", got)
	}
	if reason := x.closedFor(open[0].ID); !strings.Contains(reason, "no longer reports it") {
		t.Fatalf("freeze %s closed for %q, want closed because its cause is gone", open[0].ID, reason)
	}
}

// TestAnOperatorStepsConfirmCardClosesOnceAPersonConfirmsIt pins the sev1 of
// an operator step that waits for a person: open while it waits, closed once
// a person confirmed the step.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run's escalations close once the run moves on
func TestAnOperatorStepsConfirmCardClosesOnceAPersonConfirmsIt(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"prod/moloch","after":"merge"}],"databaseRollback"`, 1))
	run := g.attach(t)
	x := newRCHost(t, g)
	for range 10 {
		x.pass()
	}
	open := x.open(hubsupervisor.WakeReleaseNeedsHuman)
	if len(open) != 1 || open[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("release run escalations = %+v, want the operator step's sev1 open while it waits", x.sup.state().Escalations)
	}
	if open[0].SuggestedAction != supervisorflows.OwnerDecisionAction || open[0].Recommendation == "" {
		t.Fatalf("operator confirm card = %+v, want suggested_action=%q and non-empty recommendation", open[0], supervisorflows.OwnerDecisionAction)
	}
	step := g.steps(t, run.RunID, 1)["operator:prod/moloch"]
	if _, err := g.c.ConfirmStep(ctx, step.StepID, adminActor); err != nil {
		t.Fatal(err)
	}
	x.pass()
	if got := x.open(hubsupervisor.WakeReleaseNeedsHuman); len(got) != 0 {
		t.Fatalf("open escalations = %+v, want the confirmed step's card closed", got)
	}
	if reason := x.closedFor(open[0].ID); !strings.Contains(reason, "no longer reports it") {
		t.Fatalf("card %s closed for %q, want closed because its cause is gone", open[0].ID, reason)
	}
}

// TestAReleaseRunsMissingDiagnosisReopensOnceItsFixPRClosesUnmerged pins
// the needs-human escalation of a run that failed before its rollout and got
// no fix in time: a fix pull request closes it, and once that pull request
// closes unmerged the run again waits for a diagnosis, so the escalation is
// open again.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run's escalations close once the run moves on
func TestAReleaseRunsMissingDiagnosisReopensOnceItsFixPRClosesUnmerged(t *testing.T) {
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	x := newRCHost(t, g)
	x.until(run.RunID, hubstore.ReleaseRunRetrying, 15)
	g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseSupervisorWait)
	x.supClock.advance(hubsupervisor.ReleaseSupervisorWait)
	x.pass()
	open := x.open(hubsupervisor.WakeReleaseNeedsHuman)
	if len(open) != 1 || open[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("release run escalations = %+v, want the missing diagnosis's sev1 open", x.sup.state().Escalations)
	}
	// A2 negative: the retrying diagnosis:<attempt> card must NOT carry owner-decision.
	if open[0].SuggestedAction == supervisorflows.OwnerDecisionAction {
		t.Fatalf("diagnosis:<attempt> card = %+v, must NOT have suggested_action=%q", open[0], supervisorflows.OwnerDecisionAction)
	}

	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): main CI", HeadRef: "fix/ci", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/hub/ci.go")
	x.pass()
	if got := x.open(hubsupervisor.WakeReleaseNeedsHuman); len(got) != 0 {
		t.Fatalf("open escalations = %+v, want the diagnosis's sev1 closed while a fix is on its way", got)
	}

	// The fix closes unmerged: the run waits for a diagnosis again.
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.closed = true })
	for range 3 {
		x.pass()
	}
	if got := g.run(t, run.RunID).State; got != hubstore.ReleaseRunRetrying {
		t.Fatalf("run is %s, want it still retrying", got)
	}
	if got := x.open(hubsupervisor.WakeReleaseNeedsHuman); len(got) != 1 || got[0].Severity != supervisorflows.Sev1 {
		t.Fatalf("open escalations = %+v, want the missing diagnosis's sev1 open again", got)
	}
}

// TestReleaseControlEmitsRolloutAndTerminalStateWakesForSupervisorOutage pins
// the hub-to-supervisor wire contract via hubsupervisor.WakeOf: the release
// controller emits release-run-state wakes on entering rolling_out, on rollout
// merge (with repo, PR, SHA, and squash merge method), on released, and on
// Cancel (cancelled), enriches release-soak-check with rollout metadata, raises
// no human-facing escalation for release-run-state, and lets HubBridge cache
// and clear the rollout snapshot from the real hub wakes.
func TestReleaseControlEmitsRolloutAndTerminalStateWakesForSupervisorOutage(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	// Hold rollout PR checks pending so we observe the pre-merge rolling_out wake.
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 30)

	preMerge := g.woke(hubsupervisor.WakeReleaseState)
	if len(preMerge) == 0 {
		t.Fatalf("wakes = %+v, want %s on entering rolling_out", g.wakes, hubsupervisor.WakeReleaseState)
	}
	lastPre := preMerge[len(preMerge)-1]
	if lastPre.Facts["state"] != hubstore.ReleaseRunRollingOut || lastPre.Facts["rollout_repo"] != rcTevel {
		t.Fatalf("pre-merge state wake facts = %+v, want state=rolling_out rollout_repo=%s", lastPre.Facts, rcTevel)
	}

	// Let the rollout PR merge and drive the run through soaking to released.
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)

	wantSHA := fmt.Sprintf("%040x", 0xabc000+rcCompanion)
	var mergedWake, releasedWake *supervisorflows.WakeException
	for i := range g.wakes {
		w := &g.wakes[i]
		if w.Kind != hubsupervisor.WakeReleaseState {
			continue
		}
		if w.Facts["state"] == hubstore.ReleaseRunRollingOut && w.Facts["rollout_merge_sha"] == wantSHA {
			mergedWake = w
		}
		if w.Facts["state"] == hubstore.ReleaseRunReleased {
			releasedWake = w
		}
	}
	if mergedWake == nil {
		t.Fatalf("state wakes = %+v, want rolling_out wake carrying rollout_merge_sha=%s", g.woke(hubsupervisor.WakeReleaseState), wantSHA)
	}
	if mergedWake.Facts["rollout_repo"] != rcTevel || mergedWake.Facts["rollout_pr"] != rcCompanion || mergedWake.Facts["rollout_merge_method"] != string(supervisorforge.MergeSquash) {
		t.Fatalf("merged state wake facts = %+v, want repo=%s pr=%d method=squash", mergedWake.Facts, rcTevel, rcCompanion)
	}
	if releasedWake == nil {
		t.Fatalf("state wakes = %+v, want released terminal wake", g.woke(hubsupervisor.WakeReleaseState))
	}

	soakWakes := g.woke(hubsupervisor.WakeReleaseSoakCheck)
	if len(soakWakes) == 0 || soakWakes[0].Facts["rollout_merge_sha"] != wantSHA || soakWakes[0].Facts["rollout_repo"] != rcTevel || soakWakes[0].Facts["rollout_pr"] != rcCompanion {
		t.Fatalf("soak wakes = %+v, want rollout_repo/rollout_pr/rollout_merge_sha on soak-check", soakWakes)
	}

	// Cancel on a rolling_out run emits a cancelled state wake on the next tick.
	g2 := newRCRig(t, lotanControl)
	run2 := g2.attach(t)
	g2.qualify(t, rcRelSHA, "0.16.0")
	g2.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	g2.until(t, run2.RunID, hubstore.ReleaseRunRollingOut, 30)
	g2.wakes = nil
	if _, err := g2.c.Cancel(ctx, run2.RunID, adminActor); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	g2.tick(t)
	var cancelledWake *supervisorflows.WakeException
	for i := range g2.wakes {
		if g2.wakes[i].Kind == hubsupervisor.WakeReleaseState && g2.wakes[i].Facts["state"] == hubstore.ReleaseRunCancelled {
			cancelledWake = &g2.wakes[i]
			break
		}
	}
	if cancelledWake == nil {
		t.Fatalf("wakes after Cancel = %+v, want %s with state=cancelled", g2.wakes, hubsupervisor.WakeReleaseState)
	}

	// Pin the WakeOf wire contract into a real supervisorrun.HubBridge.
	hub := &wakeBridgeHub{
		in:  make(chan *hubpb.SupervisorConnectRequest, 16),
		out: make(chan *hubpb.SupervisorConnectResponse, 16),
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, hub)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = ln.Close()
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	store := supervisorrun.NewStore(home)
	feed := supervisorrun.NewFeed()
	b, err := supervisorrun.NewHubBridge(supervisorrun.HubBridgeConfig{
		Address:      ln.Addr().String(),
		SupervisorID: "sup-contract",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &supervisorrun.Dispatcher{Sink: nopInputSink{}, Feed: feed, Store: store},
	})
	if err != nil {
		t.Fatal(err)
	}
	bctx, bcancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- b.Run(bctx) }()
	t.Cleanup(func() {
		bcancel()
		if err := <-done; err != nil {
			t.Errorf("HubBridge.Run = %v, want nil", err)
		}
	})

	// Wait for hello.
	helloCtx, helloCancel := context.WithTimeout(ctx, 5*time.Second)
	defer helloCancel()
	for {
		if m := hub.recv(t, helloCtx, "hello"); m.GetHello() != nil {
			break
		}
	}
	sendWake := func(reqID string, e supervisorflows.WakeException) {
		t.Helper()
		hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: &hubpb.SupervisorCommand{
			RequestId: reqID,
			Kind:      &hubpb.SupervisorCommand_Wake{Wake: hubsupervisor.WakeOf(e.Normalize(hubsupervisor.ReleaseRunFlowName, g.clk.now()))},
		}}}
		replyCtx, replyCancel := context.WithTimeout(ctx, 5*time.Second)
		defer replyCancel()
		for {
			if rep := hub.recv(t, replyCtx, "reply to "+reqID).GetReply(); rep != nil && rep.GetRequestId() == reqID {
				if rep.GetAck() == nil {
					t.Fatalf("reply to %s = %v, want ack", reqID, rep)
				}
				return
			}
		}
	}

	sendWake("w-merged", *mergedWake)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := st.ReleaseRuns[repoID]
	if !ok || snap.State != hubstore.ReleaseRunRollingOut || snap.RolloutMergeSHA != wantSHA || snap.RolloutPR != rcCompanion {
		t.Fatalf("cached release run after WakeOf(merged) = %+v, want rolling_out with sha=%s pr=%d", st.ReleaseRuns, wantSHA, rcCompanion)
	}
	if len(st.Escalations) != 0 {
		t.Fatalf("escalations after release-run-state wake = %+v, want none", st.Escalations)
	}
	wantCmd := fmt.Sprintf("git revert --no-edit %s (in %s PR #%d)", wantSHA, rcTevel, rcCompanion)
	if got := supervisorrun.RolloutRevertCommand(snap); !strings.Contains(got, wantCmd) {
		t.Fatalf("RolloutRevertCommand = %q, want %q", got, wantCmd)
	}

	sendWake("w-released", *releasedWake)
	st, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ReleaseRuns) != 0 {
		t.Fatalf("cached release runs after WakeOf(released) = %+v, want cleared", st.ReleaseRuns)
	}
}

func TestNeedsHumanCardWithNoStopsHasNoEmptyParens(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	run = g.run(t, run.RunID)
	// Put the run directly in needs_human with no stops stored so ensureNeedsHumanCard raises it.
	prev, read := run.State, run.UpdatedAt
	run.State, run.UpdatedAt = hubstore.ReleaseRunNeedsHuman, read.Add(time.Second)
	if err := g.st.UpdateReleaseRunIfState(ctx, run, prev, read); err != nil {
		t.Fatal(err)
	}
	x := newRCHost(t, g)
	x.pass()
	open := x.open(hubsupervisor.WakeReleaseNeedsHuman)
	if len(open) != 1 {
		t.Fatalf("open needs-human escalations = %+v, want 1", open)
	}
	if strings.Contains(open[0].Summary, "()") {
		t.Fatalf("needs-human summary = %q, must not contain empty ()", open[0].Summary)
	}
	if open[0].SuggestedAction != supervisorflows.OwnerDecisionAction || open[0].Recommendation == "" {
		t.Fatalf("needs-human card = %+v, want owner-decision and recommendation", open[0])
	}
}

func TestNotApprovableCardCarriesOwnerDecisionAndRecommendation(t *testing.T) {
	ctx := context.Background()
	control := strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"databaseRollback"`, 1)
	g := newRCRig(t, control)
	if _, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(g.control), supActor); err != nil {
		t.Fatal(err)
	}
	// Drop the configured operator target so bindApproval's CheckApprovable fails.
	g.pol.OperatorTargets = nil
	x := newRCHost(t, g)
	x.pass()
	open := x.open(hubsupervisor.WakeReleaseNeedsHuman)
	if len(open) != 1 {
		t.Fatalf("open needs-human escalations = %+v, want 1", open)
	}
	if !strings.Contains(open[0].Summary, "cannot be approved") {
		t.Fatalf("not-approvable summary = %q, want 'cannot be approved'", open[0].Summary)
	}
	if open[0].SuggestedAction != supervisorflows.OwnerDecisionAction || open[0].Recommendation == "" {
		t.Fatalf("not-approvable card = %+v, want owner-decision and recommendation", open[0])
	}
}
