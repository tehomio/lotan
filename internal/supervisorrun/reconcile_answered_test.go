package supervisorrun

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestAnsweredEscalationAutoClosesOnBackingResolution(t *testing.T) {
	t.Run("approval card resolution and withdrawal close answered escalation", func(t *testing.T) {
		ctx := context.Background()
		clock := newFakeClock()
		store := NewStore(testHome(t))
		es := NewEscalationStore(store, clock)
		approvals := NewApprovalStore(store, clock)

		if err := approvals.Publish(ctx, supervisorflows.DeployCard{ID: "apr-1", Kind: supervisorflows.DeployCardKind, Repo: "o/r", Summary: "deploy"}); err != nil {
			t.Fatal(err)
		}
		if err := approvals.Publish(ctx, supervisorflows.DeployCard{ID: "apr-2", Kind: supervisorflows.DeployCardKind, Repo: "o/r", Summary: "deploy 2"}); err != nil {
			t.Fatal(err)
		}

		e1, _, err := es.Record(ctx, EscalationFields{Flow: "deploy", Kind: "deploy-approval", Repo: "o/r", Target: "apr-1", Summary: "needs approval", Cause: "approval:apr-1"})
		if err != nil {
			t.Fatal(err)
		}
		e2, _, err := es.Record(ctx, EscalationFields{Flow: "deploy", Kind: "deploy-approval", Repo: "o/r", Target: "apr-2", Summary: "needs approval 2", Cause: "approval:apr-2"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := es.Answer(ctx, e1.ID, "approved in hub", "", "alice", "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := es.Answer(ctx, e2.ID, "withdrawing", "", "alice", "admin"); err != nil {
			t.Fatal(err)
		}

		clock.Advance(time.Minute)
		if err := approvals.Resolve(ctx, "apr-1", supervisorflows.DeployApproved, "ship it"); err != nil {
			t.Fatal(err)
		}
		if err := approvals.Withdraw(ctx, "apr-2"); err != nil {
			t.Fatal(err)
		}

		st, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Escalations) != 0 {
			t.Fatalf("open escalations = %+v, want none after approval resolve/withdraw", st.Escalations)
		}
		if len(st.RecentlyClosed) != 2 || len(st.Answers) != 0 {
			t.Fatalf("recentlyClosed=%d answers=%d, want 2 closed and answer memory forgotten", len(st.RecentlyClosed), len(st.Answers))
		}
	})

	t.Run("ReconcileAnswered closes answered escalations on resolved approval, deploy run, and bead while leaving non-answered untouched", func(t *testing.T) {
		ctx := context.Background()
		clock := newFakeClock()
		store := NewStore(testHome(t))
		es := NewEscalationStore(store, clock)

		// Pre-seed a resolved approval in RuntimeState so local reconciliation handles it with nil or non-nil checker.
		if _, err := store.Update(func(s *RuntimeState) {
			s.ResolvedApprovals = map[string]ApprovalDecisionRecord{
				"apr-local": {ID: "apr-local", Decision: "approved", ResolvedAt: clock.Now()},
			}
		}); err != nil {
			t.Fatal(err)
		}

		eApproval, _, err := es.Record(ctx, EscalationFields{Kind: "approval-wait", Repo: "o/r", Target: "apr-local", Summary: "approval wait", Cause: "approval:apr-local"})
		if err != nil {
			t.Fatal(err)
		}
		eRun, _, err := es.Record(ctx, EscalationFields{Flow: supervisorflows.ReleaseRunFlowName, Kind: "release-needs-human", Repo: "o/r", Target: "run-99", RunID: "run-99", Summary: "rollout paused"})
		if err != nil {
			t.Fatal(err)
		}
		eBead, _, err := es.Record(ctx, EscalationFields{Flow: "alerts", Kind: "new-alert", Repo: "o/r", Target: "bd-42", BeadID: "bd-42", Summary: "disk alert", Cause: "bead:bd-42"})
		if err != nil {
			t.Fatal(err)
		}
		eOpen, _, err := es.Record(ctx, EscalationFields{Flow: "alerts", Kind: "new-alert", Repo: "o/r", Target: "bd-99", BeadID: "bd-99", Summary: "still needs decision", Cause: "bead:bd-99"})
		if err != nil {
			t.Fatal(err)
		}

		for _, id := range []string{eApproval.ID, eRun.ID, eBead.ID} {
			if _, err := es.Answer(ctx, id, "handled", "", "alice", "admin"); err != nil {
				t.Fatal(err)
			}
		}

		checker := &fakeBackingChecker{
			closedRuns:  map[string]string{"run-99": "release run run-99 released"},
			closedBeads: map[string]string{"bd-42": "bead bd-42 is closed", "bd-99": "bead bd-99 is closed"},
		}
		clock.Advance(2 * time.Hour)
		closed, err := es.ReconcileAnswered(ctx, checker)
		if err != nil {
			t.Fatalf("ReconcileAnswered: %v", err)
		}
		if len(closed) != 3 {
			t.Fatalf("closed = %+v, want 3 answered escalations closed", closed)
		}
		open, err := es.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(open) != 1 || open[0].ID != eOpen.ID {
			t.Fatalf("open = %+v, want only non-answered %s", open, eOpen.ID)
		}
	})

	t.Run("ObserveReleaseRun and Runner release-state wake close answered escalation only on terminal state, not soak_ended", func(t *testing.T) {
		ctx := context.Background()
		clock := newFakeClock()
		store := NewStore(testHome(t))
		es := NewEscalationStore(store, clock)

		rec, _, err := es.Record(ctx, EscalationFields{
			Flow: supervisorflows.ReleaseRunFlowName, Kind: "release-needs-human",
			Repo: "o/r", Target: "rel-7", RunID: "rel-7", Summary: "release paused",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := es.Answer(ctx, rec.ID, "resumed manually", "", "alice", "admin"); err != nil {
			t.Fatal(err)
		}

		bridge, err := NewHubBridge(HubBridgeConfig{
			Address:      "127.0.0.1:1",
			SupervisorID: "sup-1",
			Feed:         NewFeed(),
			Dispatcher:   &Dispatcher{Store: store},
			Clock:        clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		bridge.ObserveReleaseRun(ReleaseRunSnapshot{RunID: "rel-7", Repo: "o/r", State: "soaking"})
		bridge.ObserveReleaseRun(ReleaseRunSnapshot{RunID: "rel-7", Repo: "o/r", State: stateSoakEnded})

		st, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(st.ReleaseRuns) != 0 {
			t.Fatalf("ReleaseRuns = %+v, want outage-watch cache cleared on soak_ended", st.ReleaseRuns)
		}
		if open, err := es.List(ctx); err != nil || len(open) != 1 {
			t.Fatalf("open escalations after soak_ended = %+v (err=%v), want answered escalation kept open", open, err)
		}

		bridge.ObserveReleaseRun(ReleaseRunSnapshot{RunID: "rel-7", Repo: "o/r", State: "released"})
		if open, err := es.List(ctx); err != nil || len(open) != 0 {
			t.Fatalf("open escalations after released = %+v (err=%v), want none", open, err)
		}

		g := newRig(t, nil)
		g.prompt() // bootstrap
		g.settle()
		ges := NewEscalationStore(g.store, g.clock)
		gRec, _, err := ges.Record(ctx, EscalationFields{
			Flow: supervisorflows.ReleaseRunFlowName, Kind: "release-needs-human",
			Repo: "o/r", Target: "rel-7", RunID: "rel-7", Summary: "release paused",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ges.Answer(ctx, gRec.ID, "resumed manually", "", "alice", "admin"); err != nil {
			t.Fatal(err)
		}

		sendReleaseState := func(state string) {
			t.Helper()
			if err := g.runner.Send(ctx, Input{
				Kind: InputWake,
				Exception: &supervisorflows.WakeException{
					Flow:   supervisorflows.ReleaseRunFlowName,
					Kind:   wakeKindReleaseState,
					Repo:   "o/r",
					Target: "rel-7",
					Facts:  map[string]any{"run_id": "rel-7", "state": state},
				},
			}); err != nil {
				t.Fatal(err)
			}
			// Round-trip a follow-up input on the same FIFO channel so the
			// preceding InputWake has been processed before asserting state.
			if err := g.runner.Send(ctx, Input{Kind: InputMessage, Text: "sync-" + state}); err != nil {
				t.Fatal(err)
			}
			g.prompt()
			g.settle()
		}

		sendReleaseState(stateSoakEnded)
		if open, err := ges.List(ctx); err != nil || len(open) != 1 {
			t.Fatalf("open escalations after runner soak_ended wake = %+v (err=%v), want answered escalation kept open", open, err)
		}

		sendReleaseState("released")
		if open, err := ges.List(ctx); err != nil || len(open) != 0 {
			t.Fatalf("open escalations after runner released wake = %+v (err=%v), want none", open, err)
		}
	})

	t.Run("checker error leaves answered escalation open for retry", func(t *testing.T) {
		ctx := context.Background()
		clock := newFakeClock()
		store := NewStore(testHome(t))
		es := NewEscalationStore(store, clock)

		rec, _, err := es.Record(ctx, EscalationFields{Kind: "k", Repo: "o/r", Target: "bd-err", BeadID: "bd-err", Summary: "bead issue"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := es.Answer(ctx, rec.ID, "on it", "", "alice", "admin"); err != nil {
			t.Fatal(err)
		}

		closed, err := es.ReconcileAnswered(ctx, &fakeBackingChecker{err: errBoom})
		if err == nil || !strings.Contains(err.Error(), errBoom.Error()) {
			t.Fatalf("err = %v, want %v", err, errBoom)
		}
		if len(closed) != 0 {
			t.Fatalf("closed = %+v, want none on checker error", closed)
		}
		if open, _ := es.List(ctx); len(open) != 1 {
			t.Fatalf("open = %+v, want escalation preserved on error", open)
		}
	})
}
