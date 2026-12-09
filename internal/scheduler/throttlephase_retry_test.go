// Tests for retrying a forced handoff across ticks: the hand-back and the
// non-workable note are written once however many ticks the pane close takes,
// and a directly forced run whose force failed is really left pending.
package scheduler

import (
	"errors"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/throttle"
)

// unconfirmedClose makes every pane close unconfirmed: the wrapper cannot be
// signalled and the ClosePane fallback is the silent no-op of an unattended
// session. confirmClose undoes it.
func unconfirmedClose(w *world) {
	w.S.OpenProcess = terminate.KillOpener(func(int, syscall.Signal) error { return syscall.EPERM })
	w.S.Mux = adaptFake(failingZellij{Client: w.Zellij, closeNoop: true})
}

func confirmClose(w *world) {
	w.S.OpenProcess = terminate.KillOpener(w.Kill.kill)
	w.S.Mux = adaptFake(w.Zellij)
}

// pendingRetryTicks drives three ticks of one due pending handoff: two whose
// pane close is unconfirmed, then one whose close is confirmed. check runs
// after each tick with its 1-based number.
func pendingRetryTicks(t *testing.T, w *world, check func(tick int, r TickReport)) {
	t.Helper()
	pend := throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30,
		Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: w.clock.now}}})
	zero := 0
	for tick := 1; tick <= 3; tick++ {
		if tick == 3 {
			confirmClose(w)
		} else {
			unconfirmedClose(w)
		}
		w.advance(time.Minute)
		r := w.tickAs(pend, &zero)
		if tick < 3 && !reportHasError(r, "not confirmed closed") {
			t.Fatalf("fixture: tick %d's close was not unconfirmed: errors=%v actions=%v", tick, r.Errors, r.Actions)
		}
		check(tick, r)
	}
}

// A pending handoff whose pane close goes unconfirmed is retried every tick,
// and the bead it handed back on the first attempt now reads "open". The
// retries must not hand it back again: one Release, one note, however many
// ticks the close takes — and the note must not claim the pane was closed.
func TestThrottleHandBackIsWrittenOnceAcrossUnconfirmedCloses(t *testing.T) {
	w, led, _ := throttledWorld(t)
	if got := w.Beads.Statuses[headlessBead]; got != "in_progress" {
		t.Fatalf("fixture: the bead must start in_progress (claimed), got %q", got)
	}
	pendingRetryTicks(t, w, func(tick int, r TickReport) {
		if !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) || len(w.Beads.Notes[headlessBead]) != 0 {
			t.Errorf("tick %d: released=%v notes=%v, want exactly one hand-back",
				tick, w.Beads.Released, w.Beads.Notes[headlessBead])
		}
		if tick < 3 && (len(led.forced) != 0 || !w.run(headlessBead).Active()) {
			t.Errorf("tick %d: finished on an unconfirmed close: forced=%v", tick, led.forced)
		}
		if tick == 3 {
			if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|true"}) ||
				countKind(r, HandoffForcedKind) != 1 {
				t.Errorf("tick 3: forced=%v actions=%v errors=%v", led.forced, r.Actions, r.Errors)
			}
			if !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
				t.Error("tick 3 did not archive the run")
			}
		}
	})
	note := w.Beads.ReleasedReasons[headlessBead]
	if !strings.Contains(note, "is being closed") || strings.Contains(note, "was closed") {
		t.Errorf("hand-back note claims the pane was already closed: %q", note)
	}
}

// A bead in a non-workable status is only noted, and its status never
// changes, so nothing tells a retry it was noted already: the note is written
// once, after the close is confirmed.
func TestThrottleLeftAsIsNoteIsWrittenOnceAfterTheConfirmedClose(t *testing.T) {
	w, led, _ := throttledWorld(t)
	w.Beads.Statuses[headlessBead] = "in_review"
	pendingRetryTicks(t, w, func(tick int, r TickReport) {
		want := 0
		if tick == 3 {
			want = 1
		}
		if n := len(w.Beads.Notes[headlessBead]); n != want || len(w.Beads.Released) != 0 {
			t.Errorf("tick %d: notes=%v released=%v, want %d note(s)", tick, w.Beads.Notes[headlessBead],
				w.Beads.Released, want)
		}
	})
	if !reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|false"}) {
		t.Errorf("forced = %v", led.forced)
	}
}

// A run with no pane to ask is forced at once. When that force fails (here the
// status read), the request must already be in the ledger, or nothing pending
// would retry it: the next tick's orders carry it and the retry completes.
func TestThrottleDirectForceThatFailsIsLeftPendingAndRetried(t *testing.T) {
	w, _, _ := throttledWorld(t)
	led := realLedger(t, w)
	w.record(headlessBead, events.RunLost, map[string]any{}, events.ActorScheduler) // no pane to ask
	w.S.Beads = failingBeads{Client: w.Beads, statusErr: errors.New("bd down")}
	zero := 0
	r1 := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120,
		RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}), &zero)
	if !reportHasError(r1, "could not read the bead's status") || !reportHasError(r1, "still pending") {
		t.Fatalf("fixture: the direct force did not fail on the status read: %v", r1.Errors)
	}
	st := loadLedger(t, led)
	if len(st.Pending) != 1 || st.Pending[0].RunID != headlessBead || st.Pending[0].BeadID != headlessBead {
		t.Fatalf("the failed direct force left nothing pending: %+v", st.Pending)
	}

	w.S.Beads = w.Beads
	// Past the grace, so the retry is due whatever pane tick 1's reconcile
	// re-attached the run to.
	w.advance(3 * time.Minute)
	h := st.Pending[0]
	r2 := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 120,
		Pending: []throttle.PendingHandoff{h}}), &zero)
	if countKind(r2, HandoffForcedKind) != 1 || !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) {
		t.Fatalf("retry: actions=%v released=%v errors=%v", r2.Actions, w.Beads.Released, r2.Errors)
	}
	if st := loadLedger(t, led); len(st.Pending) != 0 || !strings.Contains(strings.Join(st.ResumeFirst, ","), headlessBead) {
		t.Errorf("after the retry: pending=%+v resumeFirst=%v", st.Pending, st.ResumeFirst)
	}
}
