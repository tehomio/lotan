package sessiontrace

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

const envSentinel = "SENTINEL-7f3a"

// envView folds j into a sessionView, failing the test when no session opens.
func envView(t *testing.T, j *testJournal, opts Options) sessionView {
	t.Helper()
	if opts.Now.IsZero() {
		opts.Now = j.at(1).Add(time.Hour)
	}
	sv, ok := newSessionView("run-1", j.records(), "bead-1", opts)
	if !ok {
		t.Fatal("no session")
	}
	return sv
}

// envWaitsOK is envWaitSpans for a journal under the cap: the cap must not fire.
func envWaitsOK(t *testing.T, sv sessionView) []envWait {
	t.Helper()
	ws, trunc := envWaitSpans(sv)
	if trunc {
		t.Fatal("wait cap fired on a journal under the cap")
	}
	return ws
}

// envWorkersOK is envWorkerSpans for a journal under the cap: the cap must not
// fire.
func envWorkersOK(t *testing.T, sv sessionView) []envWorker {
	t.Helper()
	ws, trunc := envWorkerSpans(sv)
	if trunc {
		t.Fatal("worker cap fired on a journal under the cap")
	}
	return ws
}

func envAttr(attrs []attribute.KeyValue, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range attrs {
		if kv.Key == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func envHasEvent(sv sessionView, name string) bool {
	for _, r := range sv.Records {
		if r.Event == name {
			return true
		}
	}
	return false
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Run span error status (R2)
func TestRunStatusTable(t *testing.T) {
	rows := []struct {
		name     string
		build    func(j *testJournal)
		withOpts Options
		want     codes.Code
		desc     string
	}{
		{"worker failed", func(j *testJournal) {
			j.add(events.WorkerFailed, map[string]any{"spawn": "s"})
		}, Options{}, codes.Error, statusWorkerFailed},
		{"non-zero exit", func(j *testJournal) {
			j.add(events.WorkerFinished, map[string]any{"spawn": "s", "exit_code": int64(2)})
		}, Options{}, codes.Error, statusWorkerExit},
		{"holds run.lost but did not end lost", func(j *testJournal) {
			j.add(events.RunLost, nil)
		}, Options{}, codes.Ok, ""},
		{"ended lost", func(j *testJournal) {
			j.add(events.RunLost, nil)
		}, Options{Outcome: OutcomeLost}, codes.Error, statusRunLost},
		{"worker failed then ended lost", func(j *testJournal) {
			j.add(events.WorkerFailed, map[string]any{"spawn": "s"})
			j.add(events.RunLost, nil)
		}, Options{Outcome: OutcomeLost}, codes.Error, statusWorkerFailed},
		{"lost then revived in session", func(j *testJournal) {
			j.add(events.RunLost, nil)
			j.add(events.RunRevived, nil) // no trace_id: stays in the session
		}, Options{}, codes.Ok, ""},
		{"clean reaped", func(j *testJournal) {
			j.add(events.WorkerFinished, map[string]any{"spawn": "s", "exit_code": int64(0)})
			j.add(events.RunReaped, nil)
		}, Options{}, codes.Ok, ""},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			j := newTestJournal(t, "run-1")
			j.claim(nil)
			r.build(j)
			opts := r.withOpts
			opts.Final = true
			sv := envView(t, j, opts)
			if r.name == "lost then revived in session" && !envHasEvent(sv, events.RunRevived) {
				t.Fatal("fixture: run.revived is not inside the session")
			}
			code, desc := envRunStatus(sv)
			if code != r.want || desc != r.desc {
				t.Fatalf("status = %v %q, want %v %q", code, desc, r.want, r.desc)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Run envelope span (R2)
func TestIncidentCountsAndEvents(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	j.add(events.RunStalled, map[string]any{"detail": envSentinel, "reason": envSentinel})
	j.add(events.RunStalled, map[string]any{"detail": envSentinel})
	j.add(events.RunBlocked, map[string]any{"reason": envSentinel, "blocked_by": []any{"tevel-x1"}})
	j.add(events.RunBriefed, map[string]any{"detail": envSentinel})
	j.add(events.RunReaped, nil)
	sv := envView(t, j, Options{Final: true})
	sp := envRunSpan(sv, model.RunState{}, telemetry.RunAbandoned)

	counts := map[attribute.Key]int64{
		telemetry.AttrRunIncidentsStalls: 2, telemetry.AttrRunIncidentsBlocks: 1,
		telemetry.AttrRunIncidentsBriefs: 1, telemetry.AttrRunIncidentsLost: 0,
		telemetry.AttrRunIncidentsRevives: 0, telemetry.AttrRunIncidentsExhaustions: 0,
		telemetry.AttrRunIncidentsPhases: 0, telemetry.AttrRunIncidentsQuestions: 0,
		telemetry.AttrRunIncidentsPRUpdates: 0,
	}
	for k, want := range counts {
		v, ok := envAttr(sp.Attrs, k)
		if !ok || v.AsInt64() != want {
			t.Errorf("%s = %v (present %v), want %d", k, v, ok, want)
		}
	}
	var names []string
	for _, e := range sp.Events {
		names = append(names, e.Name)
	}
	want := []string{events.RunStalled, events.RunStalled, events.RunBlocked, events.RunBriefed}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", names, want)
	}
	// Free-form fields surface only as byte sizes.
	sawDetailBytes := false
	for _, e := range sp.Events {
		for _, kv := range e.Attrs {
			if strings.Contains(kv.Value.String(), envSentinel) {
				t.Errorf("sentinel leaked in event %s attr %s", e.Name, kv.Key)
			}
			if kv.Key == "lotan.journal.data.detail.bytes" {
				sawDetailBytes = true
			}
		}
	}
	if !sawDetailBytes {
		t.Error("detail never appeared as lotan.journal.data.detail.bytes")
	}
	for _, kv := range sp.Attrs {
		if strings.Contains(kv.Value.String(), envSentinel) {
			t.Errorf("sentinel leaked in run attr %s", kv.Key)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Stage envelope spans (R2)
func TestEnvStageSpans(t *testing.T) {
	j := newTestJournal(t, "run-1")
	c := j.claim(nil)
	w := j.add(events.RunWorktreeReady, nil)
	s := j.add(events.RunSpawned, nil)
	a := j.add(events.WorkerStarted, map[string]any{"spawn": "s1"})

	t.Run("non-final yields closed stages only", func(t *testing.T) {
		got := envStageSpans(envView(t, j, Options{}))
		wantNames := []string{"claim_to_worktree", "worktree_to_spawn", "spawn_to_agent"}
		if len(got) != len(wantNames) {
			t.Fatalf("got %d stages, want %v", len(got), wantNames)
		}
		times := [][2]int64{{c, w}, {w, s}, {s, a}}
		for i, n := range wantNames {
			sp := got[i].Span
			if sp.Name != "stage "+n || sp.Identity != telemetry.IdentityStage(n) ||
				sp.ParentIdentity != telemetry.IdentityRun {
				t.Errorf("stage %d = %q %q %q", i, sp.Name, sp.Identity, sp.ParentIdentity)
			}
			if !sp.Start.Equal(j.at(times[i][0])) || !sp.End.Equal(j.at(times[i][1])) {
				t.Errorf("stage %s times %v..%v", n, sp.Start, sp.End)
			}
			if sp.Status != codes.Ok || got[i].OpenAtEnd || got[i].CloseSeq != times[i][1] {
				t.Errorf("stage %s status %v open %v close %d", n, sp.Status, got[i].OpenAtEnd, got[i].CloseSeq)
			}
			if v, ok := envAttr(sp.Attrs, telemetry.AttrRunID); !ok || v.AsString() != "run-1" {
				t.Errorf("stage %s lacks Common run id", n)
			}
		}
	})

	t.Run("final leaves agent_to_pr incomplete", func(t *testing.T) {
		sv := envView(t, j, Options{Final: true})
		got := envStageSpans(sv)
		if len(got) != 4 {
			t.Fatalf("got %d stages, want 4", len(got))
		}
		last := got[3]
		if last.Span.Name != "stage agent_to_pr" || last.Span.Status != codes.Error ||
			last.Span.StatusDescription != statusIncomplete || !last.OpenAtEnd ||
			!last.Span.End.Equal(sv.End) || last.CloseSeq != sv.EndSeq {
			t.Fatalf("agent_to_pr = %+v", last)
		}
		if v, ok := envAttr(last.Span.Attrs, telemetry.AttrSpanIncomplete); !ok || !v.AsBool() {
			t.Error("missing incomplete attr")
		}
	})

	t.Run("revived session has no claim_to_worktree", func(t *testing.T) {
		r := newTestJournal(t, "run-1")
		r.add(events.RunRevived, map[string]any{"trace_id": testTraceHex})
		r.add(events.RunWorktreeReady, nil)
		r.add(events.RunSpawned, nil)
		for _, st := range envStageSpans(envView(t, r, Options{Final: true})) {
			if st.Span.Identity == telemetry.IdentityStage("claim_to_worktree") {
				t.Fatal("claim_to_worktree emitted without run.claimed")
			}
		}
	})
}

func envWaitNames(ws []envWait) string {
	var out []string
	for _, w := range ws {
		out = append(out, fmt.Sprintf("%s@%d", w.Kind, w.OpenSeq))
	}
	return strings.Join(out, ",")
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Wait envelope spans (R2)
func TestEnvWaitSpans(t *testing.T) {
	t.Run("FIFO pairing", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		o1 := j.add(events.RunStalled, nil)
		o2 := j.add(events.RunStalled, nil)
		c1 := j.add(events.RunUnstalled, nil)
		c2 := j.add(events.RunUnstalled, nil)
		ws := envWaitsOK(t, envView(t, j, Options{}))
		if len(ws) != 2 {
			t.Fatalf("got %d waits", len(ws))
		}
		if ws[0].OpenSeq != o1 || ws[0].CloseSeq != c1 || ws[1].OpenSeq != o2 || ws[1].CloseSeq != c2 {
			t.Fatalf("pairing = %+v / %+v", ws[0], ws[1])
		}
		sp := ws[0].Span
		if sp.Name != "wait stalled" || sp.Identity != telemetry.IdentityWait("stalled", o1) ||
			sp.ParentIdentity != telemetry.IdentityRun || sp.Status != codes.Ok {
			t.Fatalf("span = %+v", sp)
		}
		if v, ok := envAttr(sp.Attrs, telemetry.AttrWaitKind); !ok || v.AsString() != "stalled" {
			t.Fatal("missing wait kind")
		}
	})
	t.Run("orphan close ignored", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.InputAnswered, nil)
		if ws := envWaitsOK(t, envView(t, j, Options{Final: true})); len(ws) != 0 {
			t.Fatalf("got %s", envWaitNames(ws))
		}
	})
	t.Run("ordered by open seq across kinds", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.RunStalled, nil)
		j.add(events.InputRequested, nil)
		j.add(events.InputAnswered, nil)
		j.add(events.RunUnstalled, nil)
		if got := envWaitNames(envWaitsOK(t, envView(t, j, Options{}))); got != "stalled@2,input@3" {
			t.Fatalf("order = %s", got)
		}
	})
	t.Run("parked open wait is neither incomplete nor error", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		b := j.add(events.RunBlocked, nil)
		j.add(events.WorkerFinished, map[string]any{"spawn": "s", "exit_code": int64(0)})
		sv := envView(t, j, Options{Final: true})
		if sv.EndKind != OutcomeParked {
			t.Fatalf("fixture: end kind %q", sv.EndKind)
		}
		ws := envWaitsOK(t, sv)
		if len(ws) != 1 || ws[0].OpenSeq != b {
			t.Fatalf("waits = %s", envWaitNames(ws))
		}
		sp := ws[0].Span
		if sp.Status != codes.Ok || sp.StatusDescription != "" || !sp.End.Equal(sv.End) {
			t.Fatalf("span = %+v", sp)
		}
		if _, ok := envAttr(sp.Attrs, telemetry.AttrSpanIncomplete); ok {
			t.Fatal("parked wait marked incomplete")
		}
	})
	t.Run("non-parked final open wait is incomplete", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.RunStalled, nil)
		sv := envView(t, j, Options{Final: true})
		ws := envWaitsOK(t, sv)
		if len(ws) != 1 {
			t.Fatalf("waits = %s", envWaitNames(ws))
		}
		sp := ws[0].Span
		if sp.Status != codes.Error || sp.StatusDescription != statusIncomplete || !ws[0].OpenAtEnd {
			t.Fatalf("span = %+v", sp)
		}
		if v, ok := envAttr(sp.Attrs, telemetry.AttrSpanIncomplete); !ok || !v.AsBool() {
			t.Fatal("missing incomplete attr")
		}
	})
	t.Run("non-final open waits are not returned", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.RunStalled, nil)
		if ws := envWaitsOK(t, envView(t, j, Options{})); len(ws) != 0 {
			t.Fatalf("waits = %s", envWaitNames(ws))
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Worker envelope span (R2)
func TestEnvWorkerSpans(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	st1 := j.add(events.WorkerStarted, map[string]any{"spawn": "s1", "pid": int64(42)})
	j.add(events.WorkerStarted, map[string]any{"spawn": "s1", "pid": int64(99)}) // duplicate
	j.add(telemetry.WorkerUsageEvent, map[string]any{
		"spawn": "other", "harness_name": "wrong", "input_tokens": int64(7), "persona": "wrong",
	})
	j.add(telemetry.WorkerUsageEvent, map[string]any{
		"spawn": "s1", "harness_name": "claude-code", "harness_version": "1.2.3",
		"request_model": "m-req", "response_model": "m-resp", "provider": "anthropic",
		"effort": "high", "input_tokens": int64(10), "output_tokens": int64(20),
		"cache_read_tokens": int64(3), "cache_write_tokens": int64(4),
		"total_input_tokens": int64(30), "total_output_tokens": int64(40),
		"tool_calls": int64(5), "subagent_calls": int64(6),
	})
	j.add(telemetry.WorkerUsageEvent, map[string]any{ // later, other spawn: must not win
		"spawn": "other", "harness_name": "wrong-late", "input_tokens": int64(8),
	})
	fin := j.add(events.WorkerFinished, map[string]any{"spawn": "s1", "exit_code": int64(143)})
	j.add(events.RunReleased, nil)
	sv := envView(t, j, Options{Final: true})
	ws := envWorkersOK(t, sv)
	if len(ws) != 1 {
		t.Fatalf("got %d workers, want 1 (duplicate spawn ignored)", len(ws))
	}
	w := ws[0]
	sp := w.Span
	if sp.Identity != telemetry.IdentityWorker("s1") || sp.Name != "worker" ||
		sp.ParentIdentity != telemetry.IdentityRun || w.Spawn != "s1" || w.StartSeq != st1 ||
		w.CloseSeq != fin || w.OpenAtEnd {
		t.Fatalf("worker = %+v", w)
	}
	if sp.Status != codes.Error || sp.StatusDescription != statusWorkerExit {
		t.Fatalf("status = %v %q", sp.Status, sp.StatusDescription)
	}
	wantStr := map[attribute.Key]string{
		telemetry.AttrHarnessName: "claude-code", telemetry.AttrHarnessVersion: "1.2.3",
		telemetry.AttrGenAIOperationName: "invoke_agent", telemetry.AttrGenAIAgentName: "worker",
		telemetry.AttrGenAIRequestModel: "m-req", telemetry.AttrGenAIResponseModel: "m-resp",
		telemetry.AttrGenAIProviderName: "anthropic", telemetry.AttrRequestEffort: "high",
		telemetry.AttrWorkerSpawn: "s1",
	}
	for k, want := range wantStr {
		if v, ok := envAttr(sp.Attrs, k); !ok || v.AsString() != want {
			t.Errorf("%s = %v, want %s", k, v, want)
		}
	}
	wantInt := map[attribute.Key]int64{
		telemetry.AttrGenAIUsageInputTokens: 10, telemetry.AttrGenAIUsageOutputTokens: 20,
		telemetry.AttrGenAIUsageCacheReadInputTokens: 3, telemetry.AttrGenAIUsageCacheCreationInputTokens: 4,
		telemetry.AttrUsageTotalInputTokens: 30, telemetry.AttrUsageTotalOutputTokens: 40,
		telemetry.AttrAgentToolCalls: 5, telemetry.AttrAgentSubagentCalls: 6,
		telemetry.AttrWorkerPID: 42, telemetry.AttrRunExitCode: 143, telemetry.AttrAgentDepth: 0,
	}
	for k, want := range wantInt {
		if v, ok := envAttr(sp.Attrs, k); !ok || v.AsInt64() != want {
			t.Errorf("%s = %v, want %d", k, v, want)
		}
	}
}

func TestEnvWorkerStatusRows(t *testing.T) {
	t.Run("worker.failed", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.WorkerStarted, map[string]any{"spawn": "a"})
		j.add(events.WorkerFailed, map[string]any{"spawn": "a"})
		ws := envWorkersOK(t, envView(t, j, Options{}))
		if len(ws) != 1 || ws[0].Span.Status != codes.Error || ws[0].Span.StatusDescription != statusWorkerFailed {
			t.Fatalf("workers = %+v", ws)
		}
	})
	t.Run("exit 0 is ok and closer of another spawn is ignored", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.WorkerStarted, map[string]any{"spawn": "a"})
		j.add(events.WorkerFinished, map[string]any{"spawn": "b", "exit_code": int64(1)})
		j.add(events.WorkerFinished, map[string]any{"spawn": "a", "exit_code": int64(0)})
		ws := envWorkersOK(t, envView(t, j, Options{}))
		if len(ws) != 1 || ws[0].Span.Status != codes.Ok || ws[0].CloseSeq != 4 {
			t.Fatalf("workers = %+v", ws)
		}
	})
	t.Run("open non-final is not returned; open final is incomplete", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		j.add(events.WorkerStarted, map[string]any{"spawn": "a"})
		if ws := envWorkersOK(t, envView(t, j, Options{})); len(ws) != 0 {
			t.Fatalf("non-final returned %d", len(ws))
		}
		ws := envWorkersOK(t, envView(t, j, Options{Final: true}))
		if len(ws) != 1 || ws[0].Span.StatusDescription != statusIncomplete || !ws[0].OpenAtEnd {
			t.Fatalf("workers = %+v", ws)
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Run result (R2)
func TestEnvRunResultTable(t *testing.T) {
	type tc struct {
		name     string
		build    func(j *testJournal)
		viewOpts Options
		top      telemetry.WorkflowOutcome
		sup      bool
		want     telemetry.RunResult
	}
	parkBlocked := func(j *testJournal) {
		j.add(events.RunBlocked, map[string]any{"blocked_by": []any{"tevel-x1"}})
		j.add(events.WorkerFinished, map[string]any{"spawn": "s", "exit_code": int64(0)})
	}
	landed := func(j *testJournal) {
		j.add(events.WorkerPR, nil)
		j.add(events.RunBeadClosed, nil)
	}
	rows := []tc{
		{"failed", func(j *testJournal) { j.add(events.WorkerFailed, map[string]any{"spawn": "s"}) }, Options{}, "", false, telemetry.RunFailed},
		{"failed beats released", func(j *testJournal) {
			j.add(events.WorkerFailed, map[string]any{"spawn": "s"})
			j.add(events.RunReleased, nil)
		}, Options{}, "", false, telemetry.RunFailed},
		{"released beats blocked", func(j *testJournal) {
			j.add(events.RunBlocked, nil)
			j.add(events.RunReleased, nil)
		}, Options{}, telemetry.WorkflowBlocked, false, telemetry.RunReleased},
		{"released via option", func(j *testJournal) {}, Options{Outcome: OutcomeReleased}, "", false, telemetry.RunReleased},
		{"parked on block", parkBlocked, Options{}, "", false, telemetry.RunBlocked},
		{"top blocked", func(j *testJournal) {}, Options{}, telemetry.WorkflowBlocked, false, telemetry.RunBlocked},
		{"blocked beats exhausted", func(j *testJournal) {}, Options{}, telemetry.WorkflowBlocked, true, telemetry.RunBlocked},
		{"parked on exhaustion", func(j *testJournal) {
			j.add(events.RunExhausted, nil)
			j.add(events.WorkerFinished, map[string]any{"spawn": "s", "exit_code": int64(0)})
		}, Options{}, "", false, telemetry.RunExhausted},
		{"top exhausted", func(j *testJournal) {}, Options{}, telemetry.WorkflowExhausted, false, telemetry.RunExhausted},
		{"superseded needs flag", func(j *testJournal) {}, Options{}, telemetry.WorkflowSuperseded, true, telemetry.RunSuperseded},
		{"superseded without flag", func(j *testJournal) {}, Options{}, telemetry.WorkflowSuperseded, false, telemetry.RunAbandoned},
		{"superseded beats landed", landed, Options{}, telemetry.WorkflowSuperseded, true, telemetry.RunSuperseded},
		{"landed", landed, Options{}, telemetry.WorkflowCompleted, false, telemetry.RunLanded},
		{"closed without pr", func(j *testJournal) { j.add(events.RunBeadClosed, nil) }, Options{}, "", false, telemetry.RunClosedWithoutPR},
		{"pr without close is abandoned", func(j *testJournal) { j.add(events.WorkerPR, nil) }, Options{}, "", false, telemetry.RunAbandoned},
		{"abandoned", func(j *testJournal) {}, Options{}, "", false, telemetry.RunAbandoned},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			j := newTestJournal(t, "run-1")
			j.claim(nil)
			r.build(j)
			sv := envView(t, j, r.viewOpts)
			if got := envRunResult(sv, r.top, r.sup); got != r.want {
				t.Fatalf("result = %s, want %s", got, r.want)
			}
		})
	}
	t.Run("blocked_by of a parked block", func(t *testing.T) {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		parkBlocked(j)
		got := envBlockedBy(envView(t, j, Options{}))
		if len(got) != 1 || got[0] != "tevel-x1" {
			t.Fatalf("blocked_by = %v", got)
		}
	})
}

func TestEnvBlockedBy(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	if got := envBlockedBy(envView(t, j, Options{})); got != nil {
		t.Fatalf("no record: %v", got)
	}
	j.add(events.RunBlocked, map[string]any{"blocked_by": []any{"stale-1"}})
	var list []any
	list = append(list, "has space", 42)
	for i := 0; i < 17; i++ {
		list = append(list, fmt.Sprintf("tevel-%02d", i))
	}
	j.add(events.RunBlocked, map[string]any{"blocked_by": list})
	got := envBlockedBy(envView(t, j, Options{}))
	if len(got) != 16 || got[0] != "tevel-00" || got[15] != "tevel-15" {
		t.Fatalf("blocked_by = %v", got)
	}
	k := newTestJournal(t, "run-1")
	k.claim(nil)
	k.add(events.RunBlocked, map[string]any{"blocked_by": []any{"has space"}})
	if got := envBlockedBy(envView(t, k, Options{})); got != nil {
		t.Fatalf("nothing survives: %v", got)
	}
}

func TestEnvRunSpanFocusAndLinks(t *testing.T) {
	prev := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	j := newTestJournal(t, "run-1")
	j.claim(map[string]any{
		"prev_trace_id": prev, "prev_span_id": "bbbbbbbbbbbbbbbb",
		"focus_epic": "epic-1", "focus_trace_id": testFocusTraceHex,
	})
	j.add(events.RunReaped, nil)
	sv := envView(t, j, Options{Final: true, Outcome: OutcomeReaped})
	exit := int64(3)
	run := model.RunState{ExitCode: &exit, PR: &model.PullRequest{Number: 9, State: "OPEN", CI: "SUCCESS"}}
	sp := envRunSpan(sv, run, telemetry.RunLanded)

	if sp.Name != "run" || sp.Identity != telemetry.IdentityRun || sp.ParentIdentity != "" ||
		!sp.Start.Equal(sv.Start) || !sp.End.Equal(sv.End) {
		t.Fatalf("span = %+v", sp)
	}
	if len(sp.Attrs) == 0 || sp.Attrs[0] != sv.Common[0] {
		t.Fatal("attrs do not start with Common")
	}
	strs := map[attribute.Key]string{
		telemetry.AttrFocusEpic: "epic-1", telemetry.AttrRunResult: "landed",
		telemetry.AttrSessionOutcome: "reaped", telemetry.AttrRunPRState: "OPEN", telemetry.AttrRunPRCI: "SUCCESS",
	}
	for k, want := range strs {
		if v, ok := envAttr(sp.Attrs, k); !ok || v.AsString() != want {
			t.Errorf("%s = %v, want %s", k, v, want)
		}
	}
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunPRNumber); !ok || v.AsInt64() != 9 {
		t.Error("pr number")
	}
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunExitCode); !ok || v.AsInt64() != 3 {
		t.Error("exit code")
	}
	if _, ok := envAttr(sp.Attrs, telemetry.AttrSessionReleaseReason); ok {
		t.Error("release reason present without a release kind")
	}
	if len(sp.Links) != 2 {
		t.Fatalf("links = %d, want previous then focus", len(sp.Links))
	}
	if sp.Links[0].TraceID().String() != prev {
		t.Errorf("first link = %s, want previous", sp.Links[0].TraceID())
	}
	ftid, _ := trace.TraceIDFromHex(testFocusTraceHex)
	if sp.Links[1].TraceID() != ftid || sp.Links[1].SpanID() != telemetry.DeriveSpanID(ftid, telemetry.IdentityFocus) {
		t.Errorf("second link = %v, want focus", sp.Links[1])
	}

	// Without focus or previous, no links and no focus attribute.
	k := newTestJournal(t, "run-1")
	k.claim(nil)
	sp = envRunSpan(envView(t, k, Options{Final: true, Outcome: OutcomeReleased, ReleaseKind: telemetry.ReleaseKind("")}),
		model.RunState{}, telemetry.RunAbandoned)
	if len(sp.Links) != 0 {
		t.Errorf("links = %d", len(sp.Links))
	}
	if _, ok := envAttr(sp.Attrs, telemetry.AttrFocusEpic); ok {
		t.Error("focus epic present")
	}
	if _, ok := envAttr(sp.Attrs, telemetry.AttrRunBlockedBy); ok {
		t.Error("blocked_by present without blocks")
	}
}

func TestEnvRunSpanDoesNotCountItsOpeningRecord(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.add(events.RunRevived, map[string]any{"trace_id": testTraceHex, "detail": "x"})
	j.add(events.RunLost, nil)
	sp := envRunSpan(envView(t, j, Options{Final: true}), model.RunState{}, telemetry.RunAbandoned)
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunIncidentsRevives); !ok || v.AsInt64() != 0 {
		t.Fatalf("revives = %v, want 0 (opener not counted)", v)
	}
	if len(sp.Events) != 1 || sp.Events[0].Name != events.RunLost {
		t.Fatalf("events = %+v", sp.Events)
	}
}

func envBoundAttrKeys(attrs []attribute.KeyValue) map[attribute.Key]bool {
	m := map[attribute.Key]bool{}
	for _, kv := range attrs {
		m[kv.Key] = true
	}
	return m
}

func TestEnvBoundIncidentEventsCapped(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	var seqs []int64
	for range 300 {
		seqs = append(seqs, j.add(events.WorkerPhase, map[string]any{"phase": "wf.step"}))
	}
	seqs = append(seqs, j.add(events.RunStalled, nil), j.add(events.RunStalled, nil))
	sv := envView(t, j, Options{})
	sp := envRunSpan(sv, model.RunState{}, telemetry.RunAbandoned)

	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunIncidentsPhases); !ok || v.AsInt64() != 300 {
		t.Fatalf("phases = %v", v)
	}
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunIncidentsStalls); !ok || v.AsInt64() != 2 {
		t.Fatalf("stalls = %v", v)
	}
	if len(sp.Events) != envMaxIncidentEvents {
		t.Fatalf("events = %d, want %d", len(sp.Events), envMaxIncidentEvents)
	}
	first := seqs[len(seqs)-envMaxIncidentEvents]
	if !sp.Events[0].Time.Equal(j.at(first)) || sp.Events[0].Name != events.WorkerPhase {
		t.Fatalf("first kept event = %s at %v, want worker.phase at %v", sp.Events[0].Name, sp.Events[0].Time, j.at(first))
	}
	last := sp.Events[len(sp.Events)-1]
	if last.Name != events.RunStalled || !last.Time.Equal(j.at(seqs[len(seqs)-1])) {
		t.Fatalf("last kept event = %s at %v", last.Name, last.Time)
	}
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Fatal("missing lotan.run.truncated=true")
	}

	small := newTestJournal(t, "run-1")
	small.claim(nil)
	for range 5 {
		small.add(events.WorkerPhase, map[string]any{"phase": "wf.step"})
	}
	sp = envRunSpan(envView(t, small, Options{}), model.RunState{}, telemetry.RunAbandoned)
	if len(sp.Events) != 5 {
		t.Fatalf("events = %d, want 5", len(sp.Events))
	}
	if envBoundAttrKeys(sp.Attrs)[telemetry.AttrRunTruncated] {
		t.Fatal("lotan.run.truncated must be absent when nothing was capped")
	}
}

func TestEnvBoundSessionTruncatedMarksRunSpan(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	sv := envView(t, j, Options{})
	sp := envRunSpan(sv, model.RunState{}, telemetry.RunAbandoned)
	if envBoundAttrKeys(sp.Attrs)[telemetry.AttrRunTruncated] {
		t.Fatal("attribute present without truncation")
	}
	sv.Truncated = true
	sp = envRunSpan(sv, model.RunState{}, telemetry.RunAbandoned)
	if v, ok := envAttr(sp.Attrs, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Fatal("missing lotan.run.truncated=true")
	}
}

func TestEnvBoundUsageStringsStripControlChars(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	j.add(events.WorkerStarted, map[string]any{"spawn": "s1"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{
		"spawn": "s1", "persona": "ver\x1b[31mifier\n", "request_model": "m\x00odel", "provider": "\x07",
	})
	j.add(events.WorkerStarted, map[string]any{"spawn": "s2"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s2", "persona": "\n\t"})
	ws := envWorkersOK(t, envView(t, j, Options{Final: true}))
	if len(ws) != 2 {
		t.Fatalf("workers = %d", len(ws))
	}
	a := ws[0].Span.Attrs
	if v, _ := envAttr(a, telemetry.AttrGenAIAgentName); v.AsString() != "ver[31mifier" {
		t.Fatalf("agent = %q", v.AsString())
	}
	if v, _ := envAttr(a, telemetry.AttrGenAIRequestModel); v.AsString() != "model" {
		t.Fatalf("model = %q", v.AsString())
	}
	if envBoundAttrKeys(a)[telemetry.AttrGenAIProviderName] {
		t.Fatal("provider attribute must be omitted")
	}
	if v, _ := envAttr(ws[1].Span.Attrs, telemetry.AttrGenAIAgentName); v.AsString() != "worker" {
		t.Fatalf("agent = %q, want worker", v.AsString())
	}
}

func TestEnvBoundWorkerUsageLastPerSpawn(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	j.add(events.WorkerStarted, map[string]any{"spawn": "a"})
	j.add(events.WorkerStarted, map[string]any{"spawn": "b"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "a", "persona": "a-old"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "b", "persona": "b-old"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "a", "persona": "a-new"})
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "b", "persona": "b-new"})
	ws := envWorkersOK(t, envView(t, j, Options{Final: true}))
	if len(ws) != 2 {
		t.Fatalf("workers = %d", len(ws))
	}
	for i, want := range []string{"a-new", "b-new"} {
		if v, _ := envAttr(ws[i].Span.Attrs, telemetry.AttrGenAIAgentName); v.AsString() != want {
			t.Errorf("worker %d agent = %q, want %q", i, v.AsString(), want)
		}
	}
}

func envWorkerCapJournal(t *testing.T, n int) Emission {
	t.Helper()
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	for i := 0; i < n; i++ {
		spawn := fmt.Sprintf("s%03d", i)
		foldStarted(j, spawn)
		foldFinished(j, spawn, 0)
	}
	j.add(events.RunReaped, nil)
	return foldFinal(j, nil)
}

func TestEnvWorkerCapBoundary(t *testing.T) {
	e := envWorkerCapJournal(t, envMaxWorkerSpans)
	if got := len(foldSpansWithPrefix(e, "worker")); got != envMaxWorkerSpans {
		t.Fatalf("at the cap: %d worker spans", got)
	}
	if _, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); ok {
		t.Fatal("at the cap: lotan.run.truncated must be absent")
	}
	e = envWorkerCapJournal(t, envMaxWorkerSpans+1)
	ws := foldSpansWithPrefix(e, "worker")
	if len(ws) != envMaxWorkerSpans {
		t.Fatalf("over the cap: %d worker spans", len(ws))
	}
	if ws[0].Identity != telemetry.IdentityWorker("s000") || ws[len(ws)-1].Identity != telemetry.IdentityWorker("s255") {
		t.Fatal("the first 256 spawns by start order must be kept")
	}
	if v, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Fatal("over the cap: lotan.run.truncated missing")
	}
}

// envWedgedPairs journals n run.memory_wedged/recovered pairs. That kind is
// not an incident, so lotan.run.truncated can only come from the wait cap
// (blocked, stalled and input waits are incidents and would trip
// envMaxIncidentEvents regardless).
func envWedgedPairs(j *testJournal, n int) {
	for i := 0; i < n; i++ {
		j.add(events.RunMemoryWedged, nil)
		j.add(events.RunMemoryRecovered, nil)
	}
}

func envWaitCapJournal(t *testing.T, n int) *testJournal {
	t.Helper()
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	envWedgedPairs(j, n)
	j.add(events.RunReaped, nil)
	return j
}

func TestEnvWaitCapBoundary(t *testing.T) {
	e := foldFinal(envWaitCapJournal(t, envMaxWaitSpans), nil)
	if got := len(foldSpansWithPrefix(e, "wait memory_wedged")); got != envMaxWaitSpans {
		t.Fatalf("at the cap: %d wait spans", got)
	}
	if got := len(foldPointsNamed(e, telemetry.MetricRunWaitDuration)); got != envMaxWaitSpans {
		t.Fatalf("at the cap: %d wait points", got)
	}
	if _, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); ok {
		t.Fatal("at the cap: lotan.run.truncated must be absent")
	}
	e = foldFinal(envWaitCapJournal(t, envMaxWaitSpans+1), nil)
	if got := len(foldSpansWithPrefix(e, "wait memory_wedged")); got != envMaxWaitSpans {
		t.Fatalf("over the cap: %d wait spans", got)
	}
	if got := len(foldPointsNamed(e, telemetry.MetricRunWaitDuration)); got != envMaxWaitSpans {
		t.Fatalf("over the cap: %d wait points", got)
	}
	if v, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated); !ok || !v.AsBool() {
		t.Fatal("over the cap: lotan.run.truncated missing")
	}
}

func TestEnvWaitCapSharedBudgetAcrossKinds(t *testing.T) {
	j := newTestJournal(t, "run-1")
	j.claim(nil)
	var closeOrder []int64 // open seqs in closing-record order
	for i := 0; i < 200; i++ {
		o := j.add(events.InputRequested, nil)
		j.add(events.InputAnswered, nil)
		closeOrder = append(closeOrder, o)
		if i%2 == 0 {
			b := j.add(events.RunBlocked, nil)
			j.add(events.RunUnblocked, nil)
			closeOrder = append(closeOrder, b)
		}
	}
	ws, trunc := envWaitSpans(envView(t, j, Options{}))
	if !trunc || len(ws) != envMaxWaitSpans {
		t.Fatalf("got %d waits, trunc=%v", len(ws), trunc)
	}
	want := append([]int64(nil), closeOrder[:envMaxWaitSpans]...)
	sort.Slice(want, func(a, b int) bool { return want[a] < want[b] })
	for i, w := range ws {
		if w.OpenSeq != want[i] {
			t.Fatalf("wait %d open seq %d, want %d: kept set is not the first 256 pairings", i, w.OpenSeq, want[i])
		}
	}
}

func TestEnvWaitCapIncrementalStability(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	envWedgedPairs(j, 300)
	all := j.records()
	seen := map[string]bool{}
	var after int64
	for n := 1; n <= len(all); n++ {
		e := Fold(foldRun, all[:n], Options{Now: j.at(1).Add(time.Hour), AfterSeq: after})
		for _, s := range foldSpansWithPrefix(e, "wait memory_wedged") {
			seen[s.Identity] = true
		}
		after = e.Watermark
	}
	final := Fold(foldRun, all, Options{Now: j.at(1).Add(time.Hour), Final: true})
	want := map[string]bool{}
	for _, s := range foldSpansWithPrefix(final, "wait memory_wedged") {
		want[s.Identity] = true
	}
	if len(seen) != envMaxWaitSpans || !reflect.DeepEqual(seen, want) {
		t.Fatalf("emitted union %d, final set %d, want both %d and equal", len(seen), len(want), envMaxWaitSpans)
	}
}

func TestEnvWaitCapOpenAtEndAfterBudget(t *testing.T) {
	for _, tc := range []struct {
		closed, want int
		trunc        bool
	}{{envMaxWaitSpans, envMaxWaitSpans, true}, {250, 253, false}} {
		j := newTestJournal(t, "run-1")
		j.claim(nil)
		envWedgedPairs(j, tc.closed)
		for i := 0; i < 3; i++ {
			j.add(events.RunMemoryWedged, nil)
		}
		ws, trunc := envWaitSpans(envView(t, j, Options{Final: true}))
		if len(ws) != tc.want || trunc != tc.trunc {
			t.Errorf("%d closed + 3 open: %d spans trunc=%v, want %d / %v", tc.closed, len(ws), trunc, tc.want, tc.trunc)
		}
	}
}

func TestEnvPrintableTable(t *testing.T) {
	// A cost floor: these controls bound these families, they do not prove the
	// predicate unique.
	stripped := map[string][]rune{
		"Cc": {0x0000, 0x0085},
		"Cf": {0x200b, 0x202e, 0xe0001},
		"Zl": {0x2028},
		"Zp": {0x2029},
	}
	for cat, rs := range stripped {
		for _, r := range rs {
			if got := envPrintable("a" + string(r) + "b"); got != "ab" {
				t.Errorf("%s U+%04X: got %q, want stripped", cat, r, got)
			}
		}
	}
	// Negative controls on two axes: other separators and non-ASCII letters.
	for _, s := range []string{"a b", "a\u00a0b", "a\u00e9b", "a-b_c.1"} {
		if got := envPrintable(s); got != s {
			t.Errorf("%q must be kept, got %q", s, got)
		}
	}
}

// BenchmarkEnvWorkerSpans guards envWorkerSpans against quadratic growth in the
// worker count: ns/op should grow roughly linearly across the sub-benchmarks.
func BenchmarkEnvWorkerSpans(b *testing.B) {
	for _, n := range []int{5000, 10000, 20000} {
		b.Run(fmt.Sprintf("workers=%d", n), func(b *testing.B) {
			j := newTestJournal(b, foldRun)
			j.claim(nil)
			for i := 0; i < n; i++ {
				spawn := fmt.Sprintf("s%05d", i)
				foldStarted(j, spawn)
				foldFinished(j, spawn, 0)
			}
			sv, ok := newSessionView("run-1", j.records(), "bead-1", Options{Final: true, Now: j.at(1).Add(time.Hour)})
			if !ok {
				b.Fatal("no session")
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				envWorkerSpans(sv)
			}
		})
	}
}
