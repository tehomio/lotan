package sessiontrace

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

const foldRun = "tevel-f1"

// foldFinal runs a Final fold of j's records one hour after its first record.
func foldFinal(j *testJournal, mut func(*Options)) Emission {
	opts := Options{Now: j.at(1).Add(time.Hour), Final: true}
	if mut != nil {
		mut(&opts)
	}
	return Fold(j.runID, j.records(), opts)
}

func foldAttrMap(attrs []attribute.KeyValue) map[string]string {
	m := make(map[string]string, len(attrs))
	for _, kv := range attrs {
		m[string(kv.Key)] = kv.Value.String()
	}
	return m
}

func foldHasAttr(attrs []attribute.KeyValue, key attribute.Key) bool {
	_, ok := foldAttrMap(attrs)[string(key)]
	return ok
}

// foldSpanByIdentity returns the single span with the identity, failing when
// there is not exactly one.
func foldSpanByIdentity(t *testing.T, e Emission, identity string) Span {
	t.Helper()
	var found []Span
	for _, s := range e.Spans {
		if s.Identity == identity {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one span %q, got %d (spans: %v)", identity, len(found), foldSpanNames(e))
	}
	return found[0]
}

func foldSpanNames(e Emission) []string {
	var out []string
	for _, s := range e.Spans {
		out = append(out, s.Name)
	}
	return out
}

// foldSpansWithPrefix returns every span whose name starts with prefix.
func foldSpansWithPrefix(e Emission, prefix string) []Span {
	var out []Span
	for _, s := range e.Spans {
		if strings.HasPrefix(s.Name, prefix) {
			out = append(out, s)
		}
	}
	return out
}

func foldPointsNamed(e Emission, name string) []Metric {
	var out []Metric
	for _, m := range e.Metrics {
		if m.Name == name {
			out = append(out, m)
		}
	}
	return out
}

// foldPoint1 returns the single point of that name.
func foldPoint1(t *testing.T, e Emission, name string) Metric {
	t.Helper()
	pts := foldPointsNamed(e, name)
	if len(pts) != 1 {
		t.Fatalf("want exactly one %s point, got %d", name, len(pts))
	}
	return pts[0]
}

func foldStarted(j *testJournal, spawn string) int64 {
	return j.add(events.WorkerStarted, map[string]any{"spawn": spawn, "pid": int64(7)})
}

func foldFinished(j *testJournal, spawn string, code int64) int64 {
	return j.add(events.WorkerFinished, map[string]any{"spawn": spawn, "exit_code": code})
}

// foldRich is a clean journal that exercises every span family: all stages, a
// worker with usage, an input wait, a build workflow with two steps, a PR and a
// reap.
func foldRich(t *testing.T, claim map[string]any) *testJournal {
	t.Helper()
	j := newTestJournal(t, foldRun)
	j.claim(claim)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	foldStarted(j, "s1")
	j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.InputRequested, map[string]any{"question_id": "q1"})
	j.add(events.InputAnswered, map[string]any{"question_id": "q1"})
	j.phase("build.verify", "step=tevel-mol-s2 mol=tevel-mol-b1")
	j.add(telemetry.WorkerUsageEvent, map[string]any{
		"spawn": "s1", "harness_name": "claude", "harness_version": "2.1",
		"subagents": []any{map[string]any{
			"workflow": "build", "step": "verify", "round": int64(1), "persona": "verifier", "count": int64(2),
		}},
	})
	foldFinished(j, "s1", 0)
	j.add(events.WorkerPR, nil)
	j.add(events.RunBeadClosed, nil)
	j.add(events.RunReaped, nil)
	return j
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Envelope spans are always closed (R2)
func TestFoldClosesEveryEnvelopeSpanWhenThePaneWasKilled(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	foldStarted(j, "s1")
	j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
	foldFinished(j, "s1", 143)
	rel := j.add(events.RunReleased, nil)

	e := foldFinal(j, nil)
	if e.Root != telemetry.IdentityRun || e.TraceID.String() != testTraceHex || e.Watermark != rel {
		t.Fatalf("emission header = %v %q %d", e.TraceID, e.Root, e.Watermark)
	}
	want := []string{
		"stage claim_to_worktree", "stage worktree_to_spawn", "stage spawn_to_agent", "stage agent_to_pr",
		"worker", "step build.implement", "workflow build", "run",
	}
	if got := foldSpanNames(e); !slices.Equal(got, want) {
		t.Fatalf("span order = %v, want %v", got, want)
	}
	for _, s := range e.Spans {
		if s.End.IsZero() || s.End.Before(s.Start) {
			t.Errorf("%s: start %v end %v", s.Name, s.Start, s.End)
		}
		if s.Status != codes.Ok && s.Status != codes.Error {
			t.Errorf("%s: status %v is neither Ok nor Error", s.Name, s.Status)
		}
	}
	status := func(identity string) codes.Code { return foldSpanByIdentity(t, e, identity).Status }
	if status(telemetry.IdentityRun) != codes.Error || status(telemetry.IdentityWorker("s1")) != codes.Error {
		t.Error("run and worker must be ERROR for a signalled exit")
	}
	for _, id := range []string{
		telemetry.IdentityStage("agent_to_pr"), telemetry.IdentityStep(j.recs[4].Seq), telemetry.IdentityWorkflow("tevel-mol-b1"),
	} {
		s := foldSpanByIdentity(t, e, id)
		a := foldAttrMap(s.Attrs)
		if s.Status != codes.Error || s.StatusDescription != statusIncomplete || a[string(telemetry.AttrSpanIncomplete)] != "true" {
			t.Errorf("%s: want incomplete+ERROR, got status %v %q attrs %v", id, s.Status, s.StatusDescription, a)
		}
		if !s.End.Equal(j.at(rel)) {
			t.Errorf("%s ends %v, want the release at %v", id, s.End, j.at(rel))
		}
	}
	for _, id := range []string{telemetry.IdentityStage("claim_to_worktree"), telemetry.IdentityStage("spawn_to_agent")} {
		if s := foldSpanByIdentity(t, e, id); s.Status != codes.Ok || foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
			t.Errorf("%s was closed by its milestone but is %v", id, s.Status)
		}
	}
	// Parenting: stage and worker hang off run; the step is in its workflow; the
	// workflow was first reported inside worker s1.
	step := foldSpanByIdentity(t, e, telemetry.IdentityStep(j.recs[4].Seq))
	flow := foldSpanByIdentity(t, e, telemetry.IdentityWorkflow("tevel-mol-b1"))
	if step.ParentIdentity != flow.Identity || flow.ParentIdentity != telemetry.IdentityWorker("s1") {
		t.Errorf("step parent %q, workflow parent %q", step.ParentIdentity, flow.ParentIdentity)
	}
	if foldSpanByIdentity(t, e, telemetry.IdentityRun).ParentIdentity != "" {
		t.Error("run must be the root")
	}
}

// A report belongs to the worker span of the spawn it was made in: the newest
// spawn that started before it and had not closed.
// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Step span parenting (R2)
func TestFoldStepParentIsTheSpawnItWasReportedIn(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	before := j.phase("build.intake", "")  // inside s1
	foldFinished(j, "s1", 0)               //
	between := j.phase("build.verify", "") // no worker open: run
	foldStarted(j, "s2")                   //
	inS2 := j.phase("build.implement", "") //
	foldStarted(j, "s3")                   // nested/overlapping: s3 is the newest open
	inS3 := j.phase("build.merge", "")     //
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)
	parent := func(seq int64) string {
		return foldSpanByIdentity(t, e, telemetry.IdentityStep(seq)).ParentIdentity
	}
	for _, c := range []struct {
		seq  int64
		want string
	}{
		{before, "worker:s1"}, {between, telemetry.IdentityRun}, {inS2, "worker:s2"}, {inS3, "worker:s3"},
	} {
		if got := parent(c.seq); got != c.want {
			t.Errorf("step %d parent = %q, want %q", c.seq, got, c.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Wait envelope spans (R2)
func TestFoldEmitsLabelledWaitSpans(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	inReq := j.add(events.InputRequested, map[string]any{"question_id": "q1"})
	j.add(events.InputAnswered, map[string]any{"question_id": "q1"})
	blk := j.add(events.RunBlocked, nil)
	j.add(events.RunUnblocked, nil)
	stall := j.add(events.RunStalled, nil) // never cleared
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	// A later Final fold, past a watermark that already includes the end, still
	// emits the wait that was open at the end (and only that one).
	late := foldFinal(j, func(o *Options) { o.AfterSeq = e.Watermark })
	if lw := foldSpansWithPrefix(late, "wait "); len(lw) != 1 || lw[0].Identity != telemetry.IdentityWait("stalled", stall) {
		t.Fatalf("waits past the watermark = %v", foldSpanNames(late))
	}
	waits := foldSpansWithPrefix(e, "wait ")
	if len(waits) != 3 {
		t.Fatalf("waits = %v", foldSpanNames(e))
	}
	for _, c := range []struct {
		kind       string
		seq        int64
		incomplete bool
	}{{"input", inReq, false}, {"blocked", blk, false}, {"stalled", stall, true}} {
		s := foldSpanByIdentity(t, e, telemetry.IdentityWait(c.kind, c.seq))
		a := foldAttrMap(s.Attrs)
		if s.Name != "wait "+c.kind || a[string(telemetry.AttrWaitKind)] != c.kind || s.ParentIdentity != telemetry.IdentityRun {
			t.Errorf("%s wait = %+v", c.kind, s)
		}
		if got := a[string(telemetry.AttrSpanIncomplete)] == "true"; got != c.incomplete {
			t.Errorf("%s wait incomplete = %v, want %v", c.kind, got, c.incomplete)
		}
		if (s.Status == codes.Error) != c.incomplete {
			t.Errorf("%s wait status = %v", c.kind, s.Status)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Stage envelope spans (R2)
func TestFoldEmitsStageSpansAsMilestonesLand(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	started := foldStarted(j, "s1")

	first := Fold(foldRun, j.records(), Options{Now: j.at(started)})
	stageNames := func(e Emission) []string {
		var out []string
		for _, s := range foldSpansWithPrefix(e, "stage ") {
			out = append(out, s.Name)
		}
		return out
	}
	want := []string{"stage claim_to_worktree", "stage worktree_to_spawn", "stage spawn_to_agent"}
	if got := stageNames(first); !slices.Equal(got, want) || len(first.Spans) != 3 {
		t.Fatalf("first fold spans = %v, want exactly %v", foldSpanNames(first), want)
	}
	if first.Watermark != started {
		t.Fatalf("watermark = %d, want %d", first.Watermark, started)
	}

	// Nothing landed since: the next fold, from the watermark, re-emits nothing.
	again := Fold(foldRun, j.records(), Options{Now: j.at(started), AfterSeq: first.Watermark})
	if len(again.Spans) != 0 || again.Watermark != started {
		t.Fatalf("second fold = %v (watermark %d)", foldSpanNames(again), again.Watermark)
	}

	// The next milestone emits exactly the stage it closes.
	pr := j.add(events.WorkerPR, nil)
	third := Fold(foldRun, j.records(), Options{Now: j.at(pr), AfterSeq: again.Watermark})
	if got := stageNames(third); !slices.Equal(got, []string{"stage agent_to_pr"}) || len(third.Spans) != 1 {
		t.Fatalf("third fold = %v", foldSpanNames(third))
	}
	if third.Watermark != pr {
		t.Fatalf("watermark = %d, want %d", third.Watermark, pr)
	}

	// A Final fold with a watermark still emits the stage that was open at the
	// session end (it was never emitted), and none of the already-emitted ones.
	reap := j.add(events.RunReaped, nil)
	// An incremental fold has already seen the ending record, so the open stage's
	// close seq is no longer past the watermark: only OpenAtEnd lets it through.
	seen := Fold(foldRun, j.records(), Options{Now: j.at(pr).Add(time.Hour), AfterSeq: third.Watermark})
	if seen.Watermark != reap || len(seen.Spans) != 0 {
		t.Fatalf("fold past the reap = %v (watermark %d)", foldSpanNames(seen), seen.Watermark)
	}
	final := Fold(foldRun, j.records(), Options{Now: j.at(pr).Add(time.Hour), Final: true, AfterSeq: seen.Watermark})
	open := foldSpanByIdentity(t, final, telemetry.IdentityStage("pr_to_bead_closed"))
	if open.Status != codes.Error || !foldHasAttr(open.Attrs, telemetry.AttrSpanIncomplete) {
		t.Fatalf("open-at-end stage = %+v", open)
	}
	for _, id := range []string{"claim_to_worktree", "worktree_to_spawn", "spawn_to_agent", "agent_to_pr"} {
		for _, s := range final.Spans {
			if s.Identity == telemetry.IdentityStage(id) {
				t.Errorf("stage %s re-emitted by the final fold", id)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Session trace per work session (R1)
func TestFoldWithoutATraceIdEmitsNothing(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.add(events.RunClaimed, map[string]any{"bead": foldRun}) // no trace_id
	foldStarted(j, "s1")
	j.phase("build.intake", "mol=tevel-mol-b1")
	j.add(events.RunReaped, nil)
	if e := foldFinal(j, nil); !reflect.DeepEqual(e, Emission{}) {
		t.Fatalf("emission = %+v, want the zero value", e)
	}
	if e := Fold(foldRun, nil, Options{Final: true, Now: time.Now()}); !reflect.DeepEqual(e, Emission{}) {
		t.Fatalf("empty journal emission = %+v", e)
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Worker envelope span (R2)
func TestWorkerSpanIdMatchesTheWrapperDerivation(t *testing.T) {
	rec := telemetrytest.Install(t) // mutates telemetry.Current: never parallel
	j := foldRich(t, nil)
	e := foldFinal(j, nil)

	w := foldSpanByIdentity(t, e, telemetry.IdentityWorker("s1"))
	if w.Name != "worker" || e.TraceID.String() != testTraceHex {
		t.Fatalf("worker span %q trace %s", w.Name, e.TraceID)
	}
	Emit(t.Context(), rec.Providers, e)

	want := telemetry.DeriveSpanID(e.TraceID, telemetry.IdentityWorker("s1"))
	var got []trace.SpanID
	for _, s := range rec.Spans.GetSpans() {
		if s.Name == "worker" {
			got = append(got, s.SpanContext.SpanID())
			if s.SpanContext.TraceID() != e.TraceID {
				t.Errorf("worker exported under trace %s", s.SpanContext.TraceID())
			}
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("exported worker span ids = %v, want %v", got, want)
	}
}

func TestWorkerSpanCarriesHarnessIdentity(t *testing.T) {
	j := foldRich(t, nil)
	e := foldFinal(j, nil)
	a := foldAttrMap(foldSpanByIdentity(t, e, telemetry.IdentityWorker("s1")).Attrs)
	if a[string(telemetry.AttrHarnessName)] != "claude" || a[string(telemetry.AttrHarnessVersion)] != "2.1" {
		t.Fatalf("worker attrs = %v", a)
	}
	// Fixture honesty: a worker whose usage names no harness has neither key.
	k := newTestJournal(t, foldRun)
	k.claim(nil)
	foldStarted(k, "s1")
	foldFinished(k, "s1", 0)
	k.add(events.RunReaped, nil)
	w := foldSpanByIdentity(t, foldFinal(k, nil), telemetry.IdentityWorker("s1"))
	if foldHasAttr(w.Attrs, telemetry.AttrHarnessName) || foldHasAttr(w.Attrs, telemetry.AttrHarnessVersion) {
		t.Fatalf("harness identity without usage: %v", foldAttrMap(w.Attrs))
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#No fleet domain attribute
func TestEnvelopeSpansAndAggregatePointsOmitRetiredDomain(t *testing.T) {
	j := foldRich(t, map[string]any{"domain": "agentic"})
	j.add(events.RunAttributed, map[string]any{"domain": "other"})
	e := foldFinal(j, nil)
	if len(e.Spans) < 8 || len(e.Metrics) < 6 {
		t.Fatalf("fixture honesty: %d spans, %d points", len(e.Spans), len(e.Metrics))
	}
	key := attribute.Key("lotan." + "domain")
	for _, s := range e.Spans {
		if foldHasAttr(s.Attrs, key) {
			t.Errorf("span %s carries retired domain", s.Name)
		}
	}
	for _, m := range e.Metrics {
		if foldHasAttr(m.Attrs, key) {
			t.Errorf("point %s carries retired domain", m.Name)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Epic on every span (R1)
func TestEveryEnvelopeSpanCarriesEpics(t *testing.T) {
	check := func(t *testing.T, e Emission, epic, root string, present bool) {
		t.Helper()
		if len(e.Spans) < 8 || len(e.Metrics) < 6 {
			t.Fatalf("fixture honesty: %d spans, %d points", len(e.Spans), len(e.Metrics))
		}
		verify := func(what string, attrs []attribute.KeyValue) {
			a := foldAttrMap(attrs)
			gotE, okE := a[string(telemetry.AttrEpicID)]
			gotR, okR := a[string(telemetry.AttrEpicRoot)]
			if okE != present || okR != present || (present && (gotE != epic || gotR != root)) {
				t.Errorf("%s epics = (%q,%v) (%q,%v)", what, gotE, okE, gotR, okR)
			}
		}
		for _, s := range e.Spans {
			verify("span "+s.Name, s.Attrs)
		}
		for _, m := range e.Metrics {
			verify("point "+m.Name, m.Attrs)
		}
	}
	t.Run("valid", func(t *testing.T) {
		check(t, foldFinal(foldRich(t, map[string]any{"epic": "tevel-e1", "epic_root": "tevel-r1"}), nil), "tevel-e1", "tevel-r1", true)
	})
	t.Run("invalid yields neither", func(t *testing.T) {
		check(t, foldFinal(foldRich(t, map[string]any{"epic": "Not A Token", "epic_root": "ALSO BAD"}), nil), "", "", false)
	})
	t.Run("missing", func(t *testing.T) {
		check(t, foldFinal(foldRich(t, nil), nil), "", "", false)
	})
}

func TestRunUnderFocusLinksTheFocusSpan(t *testing.T) {
	rec := telemetrytest.Install(t)

	fj := newTestJournal(t, config.SchedulerRunID)
	fj.add(events.FocusSet, map[string]any{"epic": "tevel-e1", "trace_id": testFocusTraceHex})
	cleared := fj.add(events.FocusCleared, map[string]any{"kind": "drained"})
	fe, ok := closedBy(FoldFocus(fj.records(), fj.at(cleared)), cleared)
	if !ok {
		t.Fatal("focus journal closed no focus")
	}
	Emit(t.Context(), rec.Providers, fe)

	j := newTestJournal(t, foldRun)
	j.claim(map[string]any{"focus_epic": "tevel-e1", "focus_trace_id": testFocusTraceHex})
	foldStarted(j, "s1")
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)
	run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
	if len(run.Links) != 1 {
		t.Fatalf("run links = %v", run.Links)
	}
	Emit(t.Context(), rec.Providers, e)

	var focusSC trace.SpanContext
	n := 0
	for _, s := range rec.Spans.GetSpans() {
		if strings.HasPrefix(s.Name, "focus") {
			focusSC = s.SpanContext
			n++
		}
	}
	if n != 1 {
		t.Fatalf("exported %d focus spans", n)
	}
	for _, s := range rec.Spans.GetSpans() {
		if s.Name != "run" {
			continue
		}
		if len(s.Links) != 1 || s.Links[0].SpanContext.TraceID() != focusSC.TraceID() ||
			s.Links[0].SpanContext.SpanID() != focusSC.SpanID() {
			t.Fatalf("exported run links = %+v, want the focus span %v", s.Links, focusSC)
		}
	}
}

// foldBoundMaxName is the longest span name a bounded fold may emit.
const foldBoundMaxName = len("step ") + 128 + 1 + 128

// foldBoundCheckAll fails on any span name or span/metric attribute value
// longer than the bounded maximum.
func foldBoundCheckAll(t *testing.T, e Emission) {
	t.Helper()
	for _, s := range e.Spans {
		if len(s.Name) > foldBoundMaxName {
			t.Errorf("span name of %d bytes", len(s.Name))
		}
		for _, kv := range s.Attrs {
			if len(kv.Value.String()) > foldBoundMaxName {
				t.Errorf("span %q attr %s of %d bytes", s.Name, kv.Key, len(kv.Value.String()))
			}
		}
	}
	for _, m := range e.Metrics {
		for _, kv := range m.Attrs {
			if len(kv.Value.String()) > foldBoundMaxName {
				t.Errorf("metric %s attr %s of %d bytes", m.Name, kv.Key, len(kv.Value.String()))
			}
		}
	}
}

func foldBoundRunAttr(t *testing.T, e Emission, key attribute.Key) (attribute.Value, bool) {
	t.Helper()
	sp := foldSpanByIdentity(t, e, telemetry.IdentityRun)
	for _, kv := range sp.Attrs {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func foldBoundSession(t *testing.T, mut func(j *testJournal)) Emission {
	t.Helper()
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	mut(j)
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	return foldFinal(j, nil)
}

func TestFoldBoundLongWorkflowNameIsDropped(t *testing.T) {
	for _, n := range []int{200, 100000} {
		e := foldBoundSession(t, func(j *testJournal) {
			j.phase(strings.Repeat("a", n)+".b", "step=tevel-mol-s1 mol=tevel-mol-m1")
		})
		steps := foldSpansWithPrefix(e, "step")
		if len(steps) != 1 || steps[0].Name != "step" {
			t.Fatalf("n=%d: step spans = %v, want one named exactly \"step\"", n, foldSpanNames(e))
		}
		a := foldAttrMap(steps[0].Attrs)
		if a[string(telemetry.AttrWorkflowStep)] != "b" || foldHasAttr(steps[0].Attrs, telemetry.AttrWorkflow) {
			t.Errorf("n=%d: step attrs = %v", n, a)
		}
		flows := foldSpansWithPrefix(e, "workflow")
		if len(flows) != 1 || flows[0].Name != "workflow" || foldHasAttr(flows[0].Attrs, telemetry.AttrWorkflow) {
			t.Errorf("n=%d: workflow spans = %v", n, foldSpanNames(e))
		}
		for _, name := range []string{
			telemetry.MetricRunStepDuration, telemetry.MetricRunStepRounds, telemetry.MetricWorkflowDuration,
		} {
			p := foldPoint1(t, e, name)
			if foldHasAttr(p.Attrs, telemetry.AttrWorkflow) {
				t.Errorf("n=%d: %s carries lotan.workflow", n, name)
			}
		}
		foldBoundCheckAll(t, e)
	}
}

func TestFoldBoundExhaustionAtTooLong(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		j.add(events.RunExhausted, map[string]any{"at": strings.Repeat("w", 200) + ".s"})
		j.add(events.RunResumed, nil)
	})
	p := foldPoint1(t, e, telemetry.MetricRunExhaustions)
	a := foldAttrMap(p.Attrs)
	if a[string(telemetry.AttrWorkflowStep)] != "s" || foldHasAttr(p.Attrs, telemetry.AttrWorkflow) {
		t.Fatalf("exhaustion attrs = %v", a)
	}
}

func foldBoundSub(step, persona string) map[string]any {
	return map[string]any{
		"workflow": "build", "step": step, "round": int64(1), "persona": persona, "count": int64(1),
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Typed journal derivations are bounded (R11)
func TestFoldBoundPersonaSafeToken(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		j.phase("build.verify", "step=tevel-mol-s1 mol=tevel-mol-m1")
		j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": []any{
			foldBoundSub("verify", "verifier"), foldBoundSub("verify", "SECRET sk-123 \x1b[31m"),
		}})
	})
	pts := foldPointsNamed(e, telemetry.MetricRunStepSubagents)
	if len(pts) != 2 {
		t.Fatalf("subagent points = %d, want 2", len(pts))
	}
	named, anon := 0, 0
	for _, p := range pts {
		if foldHasAttr(p.Attrs, telemetry.AttrGenAIAgentName) {
			if foldAttrMap(p.Attrs)[string(telemetry.AttrGenAIAgentName)] != "verifier" {
				t.Errorf("agent name = %v", foldAttrMap(p.Attrs))
			}
			named++
		} else {
			anon++
		}
	}
	if named != 1 || anon != 1 {
		t.Errorf("named=%d anon=%d, want 1 and 1", named, anon)
	}
	for _, s := range e.Spans {
		for _, kv := range s.Attrs {
			if strings.Contains(kv.Value.String(), "SECRET") {
				t.Errorf("span %q leaks SECRET in %s", s.Name, kv.Key)
			}
		}
	}
	for _, m := range e.Metrics {
		for _, kv := range m.Attrs {
			if strings.Contains(kv.Value.String(), "SECRET") {
				t.Errorf("metric %s leaks SECRET in %s", m.Name, kv.Key)
			}
		}
	}
}

func TestFoldBoundSubagentKeysCapped(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		j.phase("build.verify", "step=tevel-mol-s1 mol=tevel-mol-m1")
		for part := range 2 {
			var subs []any
			for i := part * 150; i < part*150+150; i++ {
				subs = append(subs, foldBoundSub("verify", "p"+strconv.Itoa(i)))
			}
			j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": subs})
		}
	})
	if n := len(foldPointsNamed(e, telemetry.MetricRunStepSubagents)); n != foldMaxSubagentKeys {
		t.Errorf("subagent points = %d, want %d", n, foldMaxSubagentKeys)
	}
	if v, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Error("run span lacks lotan.run.truncated=true")
	}
}

// The marker assertion below is also satisfied by the incident-event cap
// (every worker.phase is an incident), so tree truncation itself is pinned by
// the tree-level tests (TestTreeCap*), not here.
func TestFoldBoundTreeTruncatedMarksRun(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		for i := range 2001 {
			j.phase([]string{"build.a", "build.b"}[i%2], "mol=tevel-mol-m1")
		}
	})
	if n := len(foldSpansWithPrefix(e, "step")); n > treeMaxSteps {
		t.Errorf("step spans = %d, want <= %d", n, treeMaxSteps)
	}
	if v, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Error("run span lacks lotan.run.truncated=true")
	}
	if v, _ := foldBoundRunAttr(t, e, telemetry.AttrRunIncidentsPhases); v.AsInt64() != 2001 {
		t.Errorf("incidents.phases = %d, want 2001", v.AsInt64())
	}
}

func TestFoldBoundCleanSessionHasNoMarker(t *testing.T) {
	e := foldFinal(foldRich(t, nil), nil)
	if _, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); ok {
		t.Error("clean session carries lotan.run.truncated")
	}
}

// foldTreeCapPhases appends n distinct worker.phase reports.
func foldTreeCapPhases(j *testJournal, n int, phase, detail string) {
	for i := range n {
		j.phase(phase, detail+" step=cap"+strconv.Itoa(i))
	}
}

func TestFoldTreeCapNoStalePositionAfterDroppedStep(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		j.phase("build.a", "")
		j.add(events.RunMemoryWedged, nil) // positive control: before the cap
		j.add(events.RunMemoryRecovered, nil)
		foldTreeCapPhases(j, treeMaxSteps, "build.a", "") // the last one is dropped
		j.add(events.RunMemoryWedged, nil)
		j.add(events.RunMemoryRecovered, nil)
		j.add(events.RunExhausted, nil)
	})
	waits := foldPointsNamed(e, telemetry.MetricRunWaitDuration)
	if len(waits) != 2 {
		t.Fatalf("wait points = %d, want 2", len(waits))
	}
	// Points are ordered by open seq: the first opened before the cap.
	if a := foldAttrMap(waits[0].Attrs); a[string(telemetry.AttrWorkflow)] != "build" || a[string(telemetry.AttrWorkflowStep)] != "a" {
		t.Errorf("pre-cap wait attrs = %v, want build.a", a)
	}
	late := []Metric{waits[1], foldPoint1(t, e, telemetry.MetricRunExhaustions)}
	for _, m := range late {
		if foldHasAttr(m.Attrs, telemetry.AttrWorkflow) || foldHasAttr(m.Attrs, telemetry.AttrWorkflowStep) {
			t.Errorf("%s after a dropped step carries a position: %v", m.Name, foldAttrMap(m.Attrs))
		}
	}
}

// A created workflow parented by a step bead the step cap dropped is not
// top-level: its blocked end must not become the run result after the real
// top-level workflow ended completed. Its span still hangs under the worker.
func TestFoldTreeCapCreatedChildOfDroppedBeadDoesNotSetResult(t *testing.T) {
	e := foldBoundSession(t, func(j *testJournal) {
		foldTreeCapPhases(j, treeMaxSteps, "w.a", "mol=tevel-mol-mp")
		j.phase("w.b", "mol=tevel-mol-mp step=bx") // dropped by the step cap
		j.phase("w.end", "mol=tevel-mol-mc parent=bx arm=x")
		j.phase("w.end", "mol=tevel-mol-mp outcome=completed")
		j.phase("w.end", "mol=tevel-mol-mc outcome=blocked")
	})
	run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
	if got := foldAttrMap(run.Attrs)[string(telemetry.AttrRunResult)]; got == string(telemetry.RunBlocked) {
		t.Errorf("result = %q: the dropped bead's child overrode the top-level completed end", got)
	}
	mc := foldSpanByIdentity(t, e, telemetry.IdentityWorkflow("tevel-mol-mc"))
	if got := foldAttrMap(mc.Attrs)[string(telemetry.AttrWorkflowOutcome)]; got != "blocked" {
		t.Errorf("child workflow outcome = %q, want blocked", got)
	}
	mp := foldSpanByIdentity(t, e, telemetry.IdentityWorkflow("tevel-mol-mp"))
	if mc.ParentIdentity != mp.ParentIdentity {
		t.Errorf("child parent = %q, want the worker %q", mc.ParentIdentity, mp.ParentIdentity)
	}
}
