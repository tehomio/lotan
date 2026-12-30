package scheduler

import (
	"errors"
	"os"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/zellij"
)

// tickTelSpans returns the exported spans whose name starts with prefix.
func tickTelSpans(rec *telemetrytest.Recorder, prefix string) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, sp := range rec.Spans.GetSpans() {
		if strings.HasPrefix(sp.Name, prefix) {
			out = append(out, sp)
		}
	}
	return out
}

func tickTelAttr(sp tracetest.SpanStub, key string) string {
	for _, kv := range sp.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

// tickTelClaimTrace is the trace id the run.claimed event of runID carries.
func tickTelClaimTrace(t *testing.T, w *world, runID string) trace.TraceID {
	t.Helper()
	claimed := findEvent(w.journal(runID), events.RunClaimed)
	if claimed == nil {
		t.Fatalf("no run.claimed for %s", runID)
	}
	hex, _ := claimed.Data["trace_id"].(string)
	tid, err := trace.TraceIDFromHex(hex)
	if err != nil {
		t.Fatalf("run.claimed trace_id %q: %v", hex, err)
	}
	return tid
}

// tickTelRunSpans are the exported run spans (identity "run") of the trace.
func tickTelRunSpans(rec *telemetrytest.Recorder, tid trace.TraceID) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	want := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() == tid && sp.SpanContext.SpanID() == want {
			out = append(out, sp)
		}
	}
	return out
}

func tickAssertNoDomain(t *testing.T, sp tracetest.SpanStub) {
	t.Helper()
	for _, kv := range sp.Attributes {
		if string(kv.Key) == "lotan.domain" {
			t.Errorf("span carries lotan.domain = %v", kv.Value)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Tick traces only when a tick acted (R8)
func TestTickSpanGateIdleAndSpawn(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)

	w.tick()
	if got := tickTelSpans(rec, "tick"); len(got) != 0 {
		t.Fatalf("idle tick exported %d tick spans, want 0", len(got))
	}

	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	spans := tickTelSpans(rec, "tick")
	if len(spans) != 1 || spans[0].Name != "tick" {
		t.Fatalf("tick spans = %v, want exactly [tick]", spans)
	}
	sp := spans[0]
	tickAssertNoDomain(t, sp)
	for key, want := range map[string]string{
		"lotan.tick.spawned": "1", "lotan.tick.reaped": "0",
		"lotan.tick.released": "0", "lotan.tick.revived": "0",
	} {
		if got := tickTelAttr(sp, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if sp.Status.Code == codes.Error {
		t.Errorf("status = %v, want not Error", sp.Status)
	}
	if sp.Parent.IsValid() {
		t.Errorf("tick span has parent %v, want a fresh root", sp.Parent)
	}
	tid := tickTelClaimTrace(t, w, "tevel-a1")
	if len(sp.Links) != 1 ||
		sp.Links[0].SpanContext.TraceID() != tid ||
		sp.Links[0].SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
		t.Fatalf("links = %v, want one to run span of trace %s", sp.Links, tid)
	}
	if sp.SpanContext.TraceID() == tid {
		t.Error("tick span must be its own trace, not the run's")
	}

	// Another idle tick (nothing spawned, run still working) adds no tick span.
	w.Beads.ReadyBeads = nil
	w.tick()
	if got := tickTelSpans(rec, "tick"); len(got) != 1 {
		t.Errorf("tick spans after an idle tick = %d, want still 1", len(got))
	}
}

func TestTickErrorsAndNotifyBecomeCorrelatedLogs(t *testing.T) {
	t.Run("idle tick with an error logs but has no span", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		w := newWorld(t, worldConfig(func(c *config.Config) {
			c.Worktree.Enabled = false
			c.Guardrails.RequireWorktree = true
		}))
		w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
		report := w.tick()
		if len(report.Errors) == 0 {
			t.Fatalf("fixture: no tick error reported")
		}
		if got := tickTelSpans(rec, "tick"); len(got) != 0 {
			t.Fatalf("tick spans = %v, want none", got)
		}
		var recs []sdklog.Record
		for _, r := range rec.Logs.Records() {
			if !strings.HasPrefix(r.Body().AsString(), "audit.") {
				recs = append(recs, r)
			}
		}
		if len(recs) != len(report.Errors) {
			t.Fatalf("log records = %d, want %d", len(recs), len(report.Errors))
		}
		r := recs[0]
		if !strings.Contains(r.Body().AsString(), "require_worktree") {
			t.Errorf("body = %q, want the guardrail error", r.Body().AsString())
		}
		found := false
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			if string(kv.Key) == "lotan.domain" {
				found = true
			}
			return true
		})
		if found {
			t.Error("log record carries lotan.domain")
		}
		if r.TraceID().IsValid() {
			t.Errorf("log trace id %v, want none without a tick span", r.TraceID())
		}
	})
	t.Run("spawning tick with an error correlates the log to the tick span", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		w := newWorld(t, worldConfig(func(c *config.Config) {
			c.Worktree.SetupCommands = [][]string{{"setup-check", "--verify"}}
		}))
		w.Runner.Register([]string{"git"}, "", 0)
		w.Runner.Register([]string{"setup-check", "--verify"}, "boom", 1)
		w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
		report := w.tick()
		if !hasAction(report, SpawnedKind) || len(report.Errors) == 0 {
			t.Fatalf("fixture: actions=%v errors=%v, want a spawn and an error", report.Actions, report.Errors)
		}
		spans := tickTelSpans(rec, "tick")
		if len(spans) != 1 || spans[0].Name != "tick" {
			t.Fatalf("tick spans = %v", spans)
		}
		var recs []sdklog.Record
		for _, r := range rec.Logs.Records() {
			if !strings.HasPrefix(r.Body().AsString(), "audit.") {
				recs = append(recs, r)
			}
		}
		if len(recs) != len(report.Errors) {
			t.Fatalf("log records = %d, want %d", len(recs), len(report.Errors))
		}
		for _, r := range recs {
			if !strings.Contains(r.Body().AsString(), "worktree setup") {
				t.Errorf("body = %q", r.Body().AsString())
			}
			if r.TraceID() != spans[0].SpanContext.TraceID() || r.SpanID() != spans[0].SpanContext.SpanID() {
				t.Errorf("log trace/span = %v/%v, want the tick span's %v/%v",
					r.TraceID(), r.SpanID(), spans[0].SpanContext.TraceID(), spans[0].SpanContext.SpanID())
			}
		}
	})
}

// tickTelFailingZellij fails every Snapshot with a credentialed URL.
type tickTelFailingZellij struct{ *zellij.Fake }

func (tickTelFailingZellij) Snapshot() (zellij.Snapshot, error) {
	return zellij.Snapshot{}, errors.New("zellij dump: could not reach https://user:pw@example.invalid/x")
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Tick traces only when a tick acted (R8)
func TestTickSpanIsErrorWhenTheTickFails(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.S.Mux = adaptFake(tickTelFailingZellij{w.Zellij})

	if _, err := w.tickErr(nil, nil); err == nil {
		t.Fatal("tick succeeded, want the snapshot error")
	}
	spans := tickTelSpans(rec, "tick")
	if len(spans) != 1 || spans[0].Name != "tick" {
		t.Fatalf("tick spans = %v, want exactly one named \"tick\"", spans)
	}
	sp := spans[0]
	if sp.Status.Code != codes.Error {
		t.Fatalf("status = %v, want Error", sp.Status)
	}
	if !strings.Contains(sp.Status.Description, "example.invalid") || strings.Contains(sp.Status.Description, "user:pw") {
		t.Errorf("status description = %q, want the host but not the credentials", sp.Status.Description)
	}
	for _, k := range []string{"lotan.tick.spawned", "lotan.tick.reaped", "lotan.tick.released", "lotan.tick.revived"} {
		if got := tickTelAttr(sp, k); got != "0" {
			t.Errorf("%s = %q, want 0", k, got)
		}
	}
}

// tickTelActive returns bead -> state for the lotan.run.active series.
func tickTelActive(t *testing.T, rec *telemetrytest.Recorder) map[string]string {
	t.Helper()
	out := map[string]string{}
	rm := rec.Collect(t)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunActive {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("run.active data = %T", m.Data)
			}
			for _, dp := range g.DataPoints {
				if _, has := dp.Attributes.Value("lotan.domain"); has {
					t.Error("run.active carries lotan.domain")
				}
				bead, _ := dp.Attributes.Value(telemetry.AttrBeadID)
				state, _ := dp.Attributes.Value(telemetry.AttrRunState)
				out[bead.AsString()] = state.AsString()
			}
		}
	}
	return out
}

func TestLiveGaugesAreSetFromActiveRunsEachTick(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t, worldHeadless())
	ctx := &FleetContext{Domain: worldDomain, TabBase: headlessTabBase}
	w.ready([]beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-a2", "two")}...)
	w.tickAs(ctx, nil)
	w.Beads.ReadyBeads = nil

	got := tickTelActive(t, rec)
	if len(got) != 2 || got["tevel-a1"] != "working" || got["tevel-a2"] != "working" {
		t.Fatalf("run.active = %v, want both working", got)
	}

	// A real pending handoff throttles exactly the run it names.
	ctx.Throttle = &ThrottleOrders{Level: "90%", Pct: 91, GraceSeconds: 3600,
		Pending: []throttle.PendingHandoff{{RunID: "tevel-a2", BeadID: "tevel-a2", Domain: "agentic", RequestedAt: w.clock.now}}}
	w.tickAs(ctx, nil)
	got = tickTelActive(t, rec)
	if got["tevel-a1"] != "working" || got["tevel-a2"] != "throttled" {
		t.Fatalf("run.active with a pending handoff = %v, want a1 working, a2 throttled", got)
	}
	ctx.Throttle = nil

	// Close one bead: its run is reaped and leaves the gauge.
	// A Build run reports a build.* position before its PR appears; a merged
	// PR with no workflow sign would be parked by the off-workflow rule.
	w.record("tevel-a1", events.WorkerPhase, map[string]any{"phase": "build.implement"}, events.ActorWorker)
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	w.Github.ByBranch["sched/a1"] = pr
	w.Beads.WorkerCloses("tevel-a1")
	w.tickAs(ctx, nil)
	got = tickTelActive(t, rec)
	if _, still := got["tevel-a1"]; still {
		t.Errorf("reaped run still in run.active: %v", got)
	}
	if got["tevel-a2"] != "working" {
		t.Errorf("run.active = %v, want a2 still working", got)
	}
}

func TestStageSpansAreEmittedAsMilestonesLandWithoutDuplicates(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil

	count := func(name string) int { return len(tickTelSpans(rec, name)) }
	if count("stage worktree_to_spawn") != 1 {
		t.Fatalf("stage worktree_to_spawn after the spawn tick = %d, want 1", count("stage worktree_to_spawn"))
	}
	if count("stage spawn_to_agent") != 0 {
		t.Fatalf("spawn_to_agent exported before worker.started")
	}

	w.record("tevel-a1", events.WorkerStarted, map[string]any{"spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.tick()
	w.tick()
	w.tick()

	seen := map[string]int{}
	for _, sp := range tickTelSpans(rec, "stage ") {
		seen[sp.Name+"/"+sp.SpanContext.SpanID().String()]++
	}
	if len(seen) < 3 {
		t.Fatalf("stage spans = %v, want claim_to_worktree, worktree_to_spawn, spawn_to_agent", seen)
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("stage span %s exported %d times, want once", k, n)
		}
	}
	if count("stage spawn_to_agent") != 1 {
		t.Errorf("stage spawn_to_agent = %d, want 1", count("stage spawn_to_agent"))
	}
}

func TestBlockedWorkerExitParksTheSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	tid := tickTelClaimTrace(t, w, "tevel-a1")
	token := w.run("tevel-a1").SpawnToken

	w.record("tevel-a1", events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
	w.record("tevel-a1", events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": token}, events.ActorWorker)
	w.tick()

	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 || tickTelAttr(runs[0], "lotan.session.outcome") != "parked" {
		t.Fatalf("run spans = %d (%v), want exactly one parked", len(runs), runs)
	}
	if !w.run("tevel-a1").Active() {
		t.Error("parked run is no longer active on the board")
	}
	if _, err := os.Stat(w.S.Config.RunDir("tevel-a1")); err != nil {
		t.Errorf("parked run directory is gone: %v", err)
	}
	if entries, err := os.ReadDir(w.S.Config.ArchiveDir()); err == nil && len(entries) != 0 {
		t.Errorf("parked run was archived: %v", entries)
	}

	w.tick()
	if runs := tickTelRunSpans(rec, tid); len(runs) != 1 {
		t.Fatalf("run spans after a second tick = %d, want still 1", len(runs))
	}

	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorWorker)
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	report := w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
	}
	revived := tickTelLastEvent(w.journal("tevel-a1"), events.RunRevived)
	if revived == nil {
		t.Fatal("no run.revived event")
	}
	newTrace, _ := revived.Data["trace_id"].(string)
	if newTrace == "" || newTrace == tid.String() {
		t.Errorf("revived trace_id = %q, want a fresh one (parked was %s)", newTrace, tid)
	}
	if got, _ := revived.Data["prev_trace_id"].(string); got != tid.String() {
		t.Errorf("prev_trace_id = %q, want %s", got, tid)
	}
	if got, _ := revived.Data["prev_span_id"].(string); got != telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String() {
		t.Errorf("prev_span_id = %q, want the parked run span", got)
	}

	// The revive tick's span counts the revive and links the parked session's
	// run span, then the NEW session's.
	newTID, err := trace.TraceIDFromHex(newTrace)
	if err != nil {
		t.Fatalf("revived trace_id %q: %v", newTrace, err)
	}
	ticks := tickTelSpans(rec, "tick")
	if len(ticks) != 2 {
		t.Fatalf("tick spans = %d, want the spawn tick and the revive tick", len(ticks))
	}
	rv := ticks[1]
	for key, want := range map[string]string{
		"lotan.tick.revived": "1", "lotan.tick.spawned": "0",
		"lotan.tick.reaped": "0", "lotan.tick.released": "0",
	} {
		if got := tickTelAttr(rv, key); got != want {
			t.Errorf("revive tick %s = %q, want %q", key, got, want)
		}
	}
	tickTelAssertLinksTo(t, rv, tid, newTID)
	for range 2 {
		runs := tickTelRunSpans(rec, tid)
		if len(runs) != 1 || tickTelAttr(runs[0], "lotan.session.outcome") != "parked" {
			t.Errorf("parked session run spans = %d (%v), want exactly one, parked", len(runs), runs)
		}
		w.tick()
	}
}

// tickTelAssertCounts checks the four tick counts of sp.
func tickTelAssertCounts(t *testing.T, sp tracetest.SpanStub, spawned, reaped, released, revived string) {
	t.Helper()
	for key, want := range map[string]string{
		"lotan.tick.spawned": spawned, "lotan.tick.reaped": reaped,
		"lotan.tick.released": released, "lotan.tick.revived": revived,
	} {
		if got := tickTelAttr(sp, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// tickTelAssertLinksTo checks sp links exactly the run spans of tids, in order.
func tickTelAssertLinksTo(t *testing.T, sp tracetest.SpanStub, tids ...trace.TraceID) {
	t.Helper()
	if len(sp.Links) != len(tids) {
		t.Fatalf("links = %v, want %d run-span links", sp.Links, len(tids))
	}
	for i, tid := range tids {
		if sp.Links[i].SpanContext.TraceID() != tid ||
			sp.Links[i].SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
			t.Errorf("link %d = %v, want the run span of trace %s", i, sp.Links[i].SpanContext, tid)
		}
	}
}

// tickTelRejectingSpawns makes every pane creation of the world fail, so the
// scheduler claims a bead and releases it again within the tick.
func tickTelRejectingSpawns(w *world) {
	w.S.Mux = adaptFake(&spawnFailingZellij{Fake: w.Zellij, err: errs.Zellijf("zellij is wedged")})
}

func TestFinishedThisTickIsResetBetweenTicks(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)

	// Tick N: the spawn fails and a1 is released.
	tickTelRejectingSpawns(w)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	spans := tickTelSpans(rec, "tick")
	if len(spans) != 1 {
		t.Fatalf("tick spans after the release = %d, want 1", len(spans))
	}
	tickTelAssertCounts(t, spans[0], "0", "0", "1", "0")

	// Tick N+1: a2 spawns. The release of N must not leak into this span.
	w.S.Mux = adaptFake(w.Zellij)
	w.ready([]beads.Record{agenticBead("tevel-a2", "two")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	spans = tickTelSpans(rec, "tick")
	if len(spans) != 2 {
		t.Fatalf("tick spans after the spawn = %d, want 2", len(spans))
	}
	tickTelAssertCounts(t, spans[1], "1", "0", "0", "0")
	tickTelAssertLinksTo(t, spans[1], tickTelClaimTrace(t, w, "tevel-a2"))

	// Tick N+2: idle, so no tick span (a stale release would resurrect one).
	w.tick()
	if got := len(tickTelSpans(rec, "tick")); got != 2 {
		t.Errorf("tick spans after an idle tick = %d, want still 2", got)
	}
}

// No real tick touches one run twice (a reaped run is archived before any spawn
// can reuse its id), so the link dedupe is driven through traceTick directly:
// two finishes and a spawn action all naming the same run span.
// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Tick traces only when a tick acted (R8)
func TestTraceTickLinksEachRunSpanOnce(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	tid := tickTelClaimTrace(t, w, "tevel-a1")
	sess, ok := telemetry.SessionFromRecords(w.journal("tevel-a1"))
	if !ok {
		t.Fatal("fixture: a1 has no traced session")
	}
	sc := runSpanContext(sess)
	w.S.finishedThisTick = []finishedSession{
		{RunID: "tevel-a1", Outcome: sessiontrace.OutcomeReaped, Run: sc},
		{RunID: "tevel-a1", Outcome: sessiontrace.OutcomeReleased, Run: sc},
	}
	report := TickReport{Domain: "agentic"}
	report.Add(SpawnedKind, "tevel-a1", "")
	report.Add("revived", "tevel-a1", "")
	before := len(tickTelSpans(rec, "tick"))

	w.S.traceTick(w.clock.now, nil, report, nil)

	spans := tickTelSpans(rec, "tick")
	if len(spans) != before+1 {
		t.Fatalf("tick spans = %d, want %d", len(spans), before+1)
	}
	sp := spans[len(spans)-1]
	tickTelAssertCounts(t, sp, "1", "1", "1", "1")
	tickTelAssertLinksTo(t, sp, tid)
}

func TestFailingTickFallsBackToTheContextDomain(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.S.Mux = adaptFake(tickTelFailingZellij{w.Zellij})

	if _, err := w.tickErr(&FleetContext{Domain: "agentic"}, nil); err == nil {
		t.Fatal("tick succeeded, want the snapshot error")
	}
	spans := tickTelSpans(rec, "tick")
	if len(spans) != 1 || spans[0].Name != "tick agentic" {
		t.Fatalf("tick spans = %v, want exactly [tick agentic]", spans)
	}
	tickAssertNoDomain(t, spans[0])
	if spans[0].Status.Code != codes.Error {
		t.Errorf("status = %v, want Error", spans[0].Status)
	}
}

func TestUnreadableJournalIsSkippedNotFatal(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t, worldHeadless())
	ctx := &FleetContext{Domain: worldDomain, TabBase: headlessTabBase}
	w.ready([]beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-a2", "two")}...)
	w.tickAs(ctx, nil)
	w.Beads.ReadyBeads = nil
	badTID := tickTelClaimTrace(t, w, "tevel-a1")
	goodTID := tickTelClaimTrace(t, w, "tevel-a2")

	// Both runs have a pending stage span; then a1's journal becomes unreadable.
	for _, id := range []string{"tevel-a1", "tevel-a2"} {
		w.record(id, events.WorkerStarted, map[string]any{"spawn": w.run(id).SpawnToken}, events.ActorWorker)
	}
	// Other tick phases fail hard on such a journal, so observeSessions is
	// driven directly; it returns nothing, and must not touch the report.
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	jp := w.Store.JournalPath("tevel-a1")
	if err := os.Remove(jp); err != nil {
		t.Fatal(err)
	}
	// journal.Read yields (nil, nil) for a missing or non-regular file; a
	// self-referential symlink fails with ELOOP instead.
	if err := os.Symlink(jp, jp); err != nil {
		t.Fatal(err)
	}
	stageOf := func(tid trace.TraceID) int {
		n := 0
		for _, sp := range tickTelSpans(rec, "stage ") {
			if sp.SpanContext.TraceID() == tid {
				n++
			}
		}
		return n
	}
	badBefore, goodBefore := stageOf(badTID), stageOf(goodTID)

	report := TickReport{Domain: "agentic"}
	w.S.observeSessions(board, ctx, &report)
	if len(report.Errors) != 0 {
		t.Errorf("report.Errors = %v, want an unreadable journal to be skipped silently", report.Errors)
	}

	if got := stageOf(goodTID); got <= goodBefore {
		t.Errorf("healthy run stage spans %d -> %d, want a new one", goodBefore, got)
	}
	if got := stageOf(badTID); got != badBefore {
		t.Errorf("unreadable run stage spans %d -> %d, want unchanged", badBefore, got)
	}
	got := tickTelActive(t, rec)
	if got["tevel-a2"] != "working" {
		t.Errorf("run.active = %v, want the healthy run still gauged", got)
	}
	if _, bad := got["tevel-a1"]; bad {
		t.Errorf("run.active = %v, want no series for the unreadable run", got)
	}
}

// tickTelLastEvent is the last record of the given kind, or nil.
func tickTelLastEvent(records []events.Event, kind string) *events.Event {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == kind {
			return &records[i]
		}
	}
	return nil
}

// tickTelFailAfterSpawnZellij fails every Snapshot once a worker pane has been
// spawned, so a tick spawns and then fails at its post-spawn snapshot.
type tickTelFailAfterSpawnZellij struct{ *zellij.Fake }

func (z tickTelFailAfterSpawnZellij) Snapshot() (zellij.Snapshot, error) {
	if len(z.Spawns) > 0 {
		return zellij.Snapshot{}, errors.New("zellij dump: session went away")
	}
	return z.Fake.Snapshot()
}

// tickTelSpawnThenFail runs one direct (nil-context) tick that resolves the
// agentic domain, spawns tevel-a1 and then fails, and returns the single
// exported tick span — named for the domain the tick resolved — and a1's claim
// trace id.
func tickTelSpawnThenFail(t *testing.T, rec *telemetrytest.Recorder, w *world) (tracetest.SpanStub, trace.TraceID) {
	t.Helper()
	w.S.Mux = adaptFake(tickTelFailAfterSpawnZellij{w.Zellij})
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	if _, err := w.tickErr(nil, nil); err == nil || !strings.Contains(err.Error(), "session went away") {
		t.Fatalf("tick err = %v, want the post-spawn snapshot error", err)
	}
	if len(w.Zellij.Spawns) != 1 || findEvent(w.journal("tevel-a1"), events.RunSpawned) == nil {
		t.Fatalf("fixture: spawns = %v, want tevel-a1 spawned before the failure", w.Zellij.Spawns)
	}
	spans := tickTelSpans(rec, "tick")
	if len(spans) != 1 || spans[0].Name != "tick" {
		t.Fatalf("tick spans = %v, want exactly one named \"tick\"", spans)
	}
	return spans[0], tickTelClaimTrace(t, w, "tevel-a1")
}

func TestFailingTickStillCountsAndLinksTheRunItSpawned(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	sp, tid := tickTelSpawnThenFail(t, rec, w)

	if sp.Status.Code != codes.Error || !strings.Contains(sp.Status.Description, "session went away") {
		t.Errorf("status = %v, want Error with the snapshot failure", sp.Status)
	}
	tickTelAssertCounts(t, sp, "1", "0", "0", "0")
	tickTelAssertLinksTo(t, sp, tid)
}

// A direct tick has no context to fall back on, so a failed one must take its
// domain from the report it was building — the same domain its errors carry
// when the tick succeeds.
func TestFailingDirectTickKeepsTheDomainItResolved(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.SetupCommands = [][]string{{"setup-check", "--verify"}}
	}))
	w.Runner.Register([]string{"git"}, "", 0)
	w.Runner.Register([]string{"setup-check", "--verify"}, "boom", 1)
	sp, _ := tickTelSpawnThenFail(t, rec, w)

	tickAssertNoDomain(t, sp)
	var recs []sdklog.Record
	for _, r := range rec.Logs.Records() {
		if !strings.HasPrefix(r.Body().AsString(), "audit.") {
			recs = append(recs, r)
		}
	}
	if len(recs) != 1 {
		t.Fatalf("log records = %d, want the one worktree-setup error", len(recs))
	}
	recs[0].WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == "lotan.domain" {
			t.Errorf("WARN carries lotan.domain = %q", kv.Value.AsString())
		}
		return true
	})
}

// A stuck forced handoff is a TickReport.StuckHandoffs entry, not a tick error,
// so the tick still exits 0 for it; each entry must therefore reach a WARN-log
// monitor on its own, beside the tick's errors (tevel-mmt3jw.57).
func TestStuckHandoffsBecomeWarnLogs(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	report := TickReport{Domain: "agentic", Errors: []string{"boom"}}
	report.StuckHandoffs = []map[string]any{
		stuckHandoffSummary(model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1"},
			multiplexer.PaneInfo{PaneID: "terminal_7", TabName: "home"}, StuckKindHomePane),
		stuckHandoffSummary(model.RunState{RunID: "tevel-a2", BeadID: "tevel-a2"},
			multiplexer.PaneInfo{PaneID: "terminal_9", TabName: "other"}, StuckKindNotWorkerPane),
	}

	w.S.traceTick(w.clock.now, nil, report, nil)

	if got := tickTelSpans(rec, "tick"); len(got) != 0 {
		t.Fatalf("tick spans = %v, want none for an idle tick", got)
	}
	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("log records = %d, want the error plus one per stuck handoff", len(recs))
	}
	if got := recs[0].Body().AsString(); got != "boom" {
		t.Errorf("first WARN = %q, want the tick error", got)
	}
	want := []string{
		"forced handoff stuck: run tevel-a1 pane terminal_7 (home-pane): it is the supervisor's home pane",
		"forced handoff stuck: run tevel-a2 pane terminal_9 (not-worker-pane): it is not a worker pane in this fleet (a worker candidate in one of its worker tabs)",
	}
	for i, r := range recs[1:] {
		if got := r.Body().AsString(); got != want[i] {
			t.Errorf("stuck WARN %d = %q, want %q", i, got, want[i])
		}
		if r.SeverityText() != "WARN" {
			t.Errorf("stuck WARN %d severity = %q", i, r.SeverityText())
		}
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			if string(kv.Key) == "lotan.domain" {
				t.Errorf("stuck WARN %d carries lotan.domain = %q", i, kv.Value.AsString())
			}
			return true
		})
	}
}
