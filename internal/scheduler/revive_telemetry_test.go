package scheduler

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// reviveTelSpawned spawns tevel-a1 and returns its session's trace id.
func reviveTelSpawned(t *testing.T, w *world) trace.TraceID {
	t.Helper()
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	return tickTelClaimTrace(t, w, "tevel-a1")
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Tick traces only when a tick acted (R8)
func TestRevivingALostRunExportsTheLostSessionFirst(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := reviveTelSpawned(t, w)

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	report := w.tick()
	if !hasAction(report, "lost") || !hasAction(report, "revived") {
		t.Fatalf("want lost and revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	lost := tickTelLastEvent(w.journal("tevel-a1"), events.RunLost)
	if lost == nil {
		t.Fatal("no run.lost event")
	}
	lostAt, ok := events.ParseTS(lost.TS)
	if !ok {
		t.Fatalf("run.lost ts %q unparsable", lost.TS)
	}

	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 {
		t.Fatalf("run spans = %d (%v), want exactly one", len(runs), runs)
	}
	for key, want := range map[string]string{
		"lotan.session.outcome":        "lost",
		"lotan.session.release_reason": "",
		"lotan.run.result":             "lost",
		"lotan.run.incidents.lost":     "1",
		"lotan.run.incidents.revives":  "0",
	} {
		if got := tickTelAttr(runs[0], key); got != want {
			t.Errorf("run span %s = %q, want %q", key, got, want)
		}
	}
	if runs[0].Status.Code != codes.Error || runs[0].Status.Description != "run lost" {
		t.Errorf("run span status = %+v, want Error \"run lost\"", runs[0].Status)
	}
	if !runs[0].EndTime.Equal(lostAt) {
		t.Errorf("run span ends %v, want the run.lost ts %v", runs[0].EndTime, lostAt)
	}

	incomplete := 0
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() != tid || !strings.HasPrefix(sp.Name, "stage ") ||
			tickTelAttr(sp, "lotan.span.incomplete") != "true" {
			continue
		}
		incomplete++
		if !sp.EndTime.Equal(lostAt) {
			t.Errorf("%s ends %v, want the run.lost ts %v", sp.Name, sp.EndTime, lostAt)
		}
	}
	if incomplete == 0 {
		t.Error("no incomplete stage span closed by the loss")
	}

	revived := tickTelLastEvent(w.journal("tevel-a1"), events.RunRevived)
	if revived == nil {
		t.Fatal("no run.revived event")
	}
	if got, _ := revived.Data["prev_trace_id"].(string); got != tid.String() {
		t.Errorf("prev_trace_id = %q, want %s", got, tid)
	}
	if got, _ := revived.Data["prev_span_id"].(string); got != telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String() {
		t.Errorf("prev_span_id = %q, want the lost run span", got)
	}
	// The telemetry keys ride beside the Build route keys, not instead of them.
	if revived.Data[events.RunSpawnedProviderKey] != events.ProviderAnthropic || revived.Data[events.RunSpawnedCrossFamilyKey] != false {
		t.Errorf("run.revived provider/cross_family = %v/%v, want anthropic/false", revived.Data[events.RunSpawnedProviderKey], revived.Data[events.RunSpawnedCrossFamilyKey])
	}
	if revived.Seq <= lost.Seq {
		t.Errorf("run.revived seq %d, want after run.lost seq %d", revived.Seq, lost.Seq)
	}
	newTrace, _ := revived.Data["trace_id"].(string)
	newTID, err := trace.TraceIDFromHex(newTrace)
	if err != nil || newTrace == "" || newTID == tid {
		t.Fatalf("revived trace_id %q (err %v), want a fresh one", newTrace, err)
	}

	ticks := tickTelSpans(rec, "tick")
	rv := ticks[len(ticks)-1]
	if got := tickTelAttr(rv, "lotan.tick.revived"); got != "1" {
		t.Errorf("lotan.tick.revived = %q, want 1", got)
	}
	tickTelAssertLinksTo(t, rv, tid, newTID)

	w.tick()
	if got := len(tickTelRunSpans(rec, tid)); got != 1 {
		t.Errorf("run spans after another tick = %d, want still 1", got)
	}
}

func TestFailedReviveDoesNotFinishTheLostSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := reviveTelSpawned(t, w)

	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	tickTelRejectingSpawns(w)
	report := w.tick()

	if got := len(tickTelRunSpans(rec, tid)); got != 0 {
		t.Errorf("run spans = %d, want none while the run is still lost", got)
	}
	if tickTelLastEvent(w.journal("tevel-a1"), events.RunRevived) != nil {
		t.Error("run.revived recorded despite the failed spawn")
	}
	if !w.run("tevel-a1").Lost {
		t.Error("run is no longer lost")
	}
	found := false
	for _, e := range report.Errors {
		found = found || strings.Contains(e, "tevel-a1: revive failed")
	}
	if !found {
		t.Errorf("errors = %v, want a revive failure for tevel-a1", report.Errors)
	}
}

func TestSkippedLostRunIsNotEnded(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := reviveTelSpawned(t, w)
	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)

	w.record("tevel-a1", events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	report := w.tick()

	skipped := false
	for _, a := range report.Actions {
		skipped = skipped || (a.Kind == "revive-skipped" && a.RunID == "tevel-a1")
	}
	if !skipped {
		t.Fatalf("no revive-skipped: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := len(tickTelRunSpans(rec, tid)); got != 0 {
		t.Errorf("run spans = %d, want none for a skipped lost run", got)
	}
	if tickTelLastEvent(w.journal("tevel-a1"), events.RunRevived) != nil {
		t.Error("blocked run was revived")
	}

	// Reaping it afterwards ends the session reaped, never lost. The bead is
	// closed bd-side so refreshBlockers cannot unblock (and revive) it first.
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")
	report = w.tick()

	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 {
		t.Fatalf("run spans = %d, want one (actions=%v errors=%v)", len(runs), report.Actions, report.Errors)
	}
	if got := tickTelAttr(runs[0], "lotan.session.outcome"); got != "reaped" {
		t.Errorf("session outcome = %q, want reaped", got)
	}
}

// The exhausted branch of revive() is a separate skip from the blocked one;
// ending the session there would also be wrong, and the blocked test above
// cannot see it.
func TestSkippedExhaustedLostRunIsNotEnded(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := reviveTelSpawned(t, w)
	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)

	w.record("tevel-a1", events.RunExhausted, map[string]any{"reason": "gave up"}, events.ActorWorker)
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	report := w.tick()

	skipped := false
	for _, a := range report.Actions {
		skipped = skipped || (a.Kind == "revive-skipped" && a.RunID == "tevel-a1" &&
			strings.Contains(a.Detail, "exhausted"))
	}
	if !skipped {
		t.Fatalf("no exhausted revive-skipped: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := len(tickTelRunSpans(rec, tid)); got != 0 {
		t.Errorf("run spans = %d, want none for a skipped lost run", got)
	}
	if tickTelLastEvent(w.journal("tevel-a1"), events.RunRevived) != nil {
		t.Error("exhausted run was revived")
	}

	pr := model.NewPullRequest(532)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")
	report = w.tick()

	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 {
		t.Fatalf("run spans = %d, want one (actions=%v errors=%v)", len(runs), report.Actions, report.Errors)
	}
	if got := tickTelAttr(runs[0], "lotan.session.outcome"); got != "reaped" {
		t.Errorf("session outcome = %q, want reaped", got)
	}
}

// A dragged pane can close spans after loss while revive is blocked. The lost
// fold must not replace those closed versions, including after a restart. If
// no tick observed the closers, the lost fold must still cut at run.lost.
func TestRevivedLostSessionPreservesSpanVersions(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		restart, observeClosers, failFirstCheckpoint bool
	}{
		{name: "same scheduler", observeClosers: true},
		{name: "restart after export", restart: true, observeClosers: true},
		{name: "restart without export", restart: true},
		{name: "retry after checkpoint failure", restart: true, observeClosers: true, failFirstCheckpoint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			w := newWorld(t)
			tid := reviveTelSpawned(t, w)
			id := "tevel-a1"
			question := map[string]any{"question_id": "q1"}
			w.record(id, events.InputRequested, question, events.ActorWorker)
			w.record(id, events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
			w.Zellij.RemovePane(paneOrEmpty(w.run(id).PaneID))
			w.storeClock.now = worldNow.Add(time.Second)
			if report := w.tick(); !hasAction(report, "revive-skipped") || !hasAction(report, "lost") {
				t.Fatalf("want lost and revive-skipped: actions=%v errors=%v", report.Actions, report.Errors)
			}
			lostAt := w.storeClock.now

			w.storeClock.now = lostAt.Add(time.Second)
			w.clock.now = w.storeClock.now
			w.record(id, events.WorkerStarted, map[string]any{"spawn": w.run(id).SpawnToken}, events.ActorWorker)
			w.record(id, events.InputAnswered, question, events.ActorHuman)
			closedAt := w.storeClock.now
			if tc.failFirstCheckpoint {
				blockLostCheckpoint(t, w, rec, id, tid)
			}
			if tc.observeClosers {
				if report := w.tick(); !hasAction(report, "revive-skipped") || len(report.Errors) != 0 {
					t.Fatalf("want revive-skipped: actions=%v errors=%v", report.Actions, report.Errors)
				}
				assertLostTelSpan(t, rec, tid, "stage spawn_to_agent", closedAt, false)
				assertLostTelSpan(t, rec, tid, "wait input", closedAt, false)
			}

			if tc.restart {
				restartReviveTel(w)
			}
			w.record(id, events.RunUnblocked, nil, events.ActorWorker)
			if report := w.tick(); !hasAction(report, "revived") || len(report.Errors) != 0 {
				t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
			}

			end := lostAt
			if tc.observeClosers {
				end = closedAt
			}
			assertLostTelSpan(t, rec, tid, "stage spawn_to_agent", end, !tc.observeClosers)
			assertLostTelSpan(t, rec, tid, "wait input", end, !tc.observeClosers)
			// The unblock was never folded incrementally, so this wait
			// is open at the cutoff even with a restored watermark.
			assertLostTelSpan(t, rec, tid, "wait blocked", lostAt, true)
			runs := tickTelRunSpans(rec, tid)
			if len(runs) != 1 || !runs[0].EndTime.Equal(lostAt) || tickTelAttr(runs[0], "lotan.session.outcome") != "lost" {
				t.Errorf("run spans = %v, want one lost run ending at %v", runs, lostAt)
			}
		})
	}
}

// A directory at the target prevents atomic replacement even under root.
// The failed tick must leave the batch pending, not submit it without a
// checkpoint or consume it so the next tick cannot retry after recovery.
func blockLostCheckpoint(t *testing.T, w *world, rec *telemetrytest.Recorder, id string, tid trace.TraceID) {
	t.Helper()
	path := w.S.lostWatermarkPath(id)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	report := w.tick()
	if !hasAction(report, "revive-skipped") || !slices.ContainsFunc(report.Errors, func(e string) bool {
		return strings.Contains(e, "could not checkpoint lost spans")
	}) {
		t.Fatalf("want skipped revive and a checkpoint error: actions=%v errors=%v", report.Actions, report.Errors)
	}
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() == tid && (sp.Name == "stage spawn_to_agent" || sp.Name == "wait input") {
			t.Errorf("%s submitted without a checkpoint", sp.Name)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// restartReviveTel keeps the external world and disk state but none of the
// Scheduler's or Store's process-local state.
func restartReviveTel(w *world) {
	old := w.S
	w.Store = store.New(old.Config, w.storeClock.at)
	w.S = New(Options{
		Config: old.Config, Mux: old.Mux, MuxEndpoint: old.MuxEndpoint,
		Beads: w.Beads, Github: w.Github, Store: w.Store, Runner: w.Runner,
		Clock: old.Clock, Sleep: old.Sleep, OpenProcess: old.OpenProcess, Tied: old.Tied,
	})
}

func assertLostTelSpan(t *testing.T, rec *telemetrytest.Recorder, tid trace.TraceID, name string, end time.Time, incomplete bool) {
	t.Helper()
	wantCode := codes.Ok
	if incomplete {
		wantCode = codes.Error
	}
	n := 0
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() != tid || sp.Name != name {
			continue
		}
		n++
		if got := tickTelAttr(sp, "lotan.span.incomplete") == "true"; got != incomplete || sp.Status.Code != wantCode || !sp.EndTime.Equal(end) {
			t.Errorf("%s: got %v at %v (incomplete=%v), want %v at %v (incomplete=%v)", name, sp.Status.Code, sp.EndTime, got, wantCode, end, incomplete)
		}
	}
	if n != 1 {
		t.Errorf("%s: got %d versions, want 1", name, n)
	}
}
