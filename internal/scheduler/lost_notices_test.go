package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/throttle"
)

// Pins for a run whose pane this tick's reconcile LOSES: outside this fleet's worker
// tabs with its worker reported exiting. Its wrapper exited, so the pane may have fallen
// back to a shell in a tab this fleet does not own; nothing is typed into it.

// lostNoticeWrittenAnywhere is every text typed this tick, whatever pane it targeted.
func lostNoticeWrittenAnywhere(w *world) []string {
	out := make([]string, 0, len(w.Zellij.Written))
	for _, wr := range w.Zellij.Written {
		out = append(out, wr[0]+": "+wr[1])
	}
	return out
}

func TestRequestHandoffDoesNotTypeIntoAPaneReconcileLoses(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			keptNoticeMove(w, pane, move)
			moved, _ := w.Zellij.Pane(pane)
			keptExitWorkerFinished(w, headlessBead)
			w.Zellij.Written = nil
			before := keptNoticeBriefed(w, headlessBead)

			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120,
				RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), nil)

			if got := lostNoticeWrittenAnywhere(w); len(got) != 0 {
				t.Errorf("typed into a pane reconcile loses: %q", got)
			}
			if keptNoticeBriefed(w, headlessBead) != before || countKind(report, HandoffRequestedKind) != 0 {
				t.Errorf("asked an exited worker: briefed=%d actions=%+v", keptNoticeBriefed(w, headlessBead), report.Actions)
			}
			if n := countKind(report, HandoffSkippedKind); n != 0 {
				t.Errorf("a lost pane's handoff was skipped as kept (%d): %+v", n, report.Actions)
			}
			// There is nobody to ask, so the handoff is journaled pending as for a gone pane;
			// the force waits for the next tick, which finds the run lost.
			if len(led.requested) != 1 || len(led.forced) != 0 || len(report.StuckHandoffs) != 0 {
				t.Errorf("requested=%v forced=%v stuck=%v, want one pending request, no force, nothing stuck",
					led.requested, led.forced, report.StuckHandoffs)
			}
			if !hasAction(report, "lost") || !w.run(headlessBead).Lost {
				t.Errorf("actions = %v, want the run marked lost", report.Actions)
			}
			if p, ok := w.Zellij.Pane(pane); !ok || p.TabID != moved.TabID || len(w.terminated()) != 0 {
				t.Errorf("pane = %+v (present %v) terminated=%v, want left where it was",
					p, ok, w.terminated())
			}

			w.advance(time.Minute)
			next := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120,
				Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}}), nil)
			assertHandoffCompleted(t, w, led, next)
			if got := lostNoticeWrittenAnywhere(w); len(got) != 0 {
				t.Errorf("next tick typed: %q", got)
			}
		})
	}
}

// Brief runs after reconcile, whose run.lost clears the run's pane, so Briefable refuses
// it; this pins that a lost run left unrevived is never briefed, this tick or the next.
func TestBriefSkipsARunReconcileLostWhileReviveIsOff(t *testing.T) {
	for name, move := range keptNoticeMoves {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, worldHeadless())
			w.S.ReviveEnabled = false
			pane := headlessSpawn(t, w, headlessBead)
			keptNoticeMove(w, pane, move)
			keptExitWorkerFinished(w, headlessBead)
			w.S.SourceFingerprint = "src-v2"
			before := keptNoticeBriefed(w, headlessBead)
			w.Zellij.Written = nil

			report := w.tickAs(headlessContext(), nil)

			if !hasAction(report, "lost") || !w.run(headlessBead).Lost {
				t.Fatalf("fixture: actions = %v, want the run marked lost", report.Actions)
			}
			if got := lostNoticeWrittenAnywhere(w); len(got) != 0 {
				t.Errorf("typed for a lost run: %q", got)
			}
			if hasAction(report, "briefed") || keptNoticeBriefed(w, headlessBead) != before {
				t.Errorf("lost run briefed: actions=%v", report.Actions)
			}
			for _, e := range report.Errors {
				if strings.Contains(e, "could not brief pane") {
					t.Errorf("error %q: a lost run has no pane to brief", e)
				}
			}

			w.advance(time.Minute)
			report = w.tickAs(headlessContext(), nil)
			if got := lostNoticeWrittenAnywhere(w); len(got) != 0 || hasAction(report, "briefed") {
				t.Errorf("next tick: written=%q actions=%v, want a still-lost run left unbriefed", got, report.Actions)
			}
		})
	}
}
