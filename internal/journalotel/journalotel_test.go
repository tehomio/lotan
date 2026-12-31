package journalotel_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func clock() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC) }

func setup(t *testing.T) *telemetrytest.Recorder {
	t.Helper()
	rec := telemetrytest.Install(t)
	journalotel.Install(rec.Providers)
	t.Cleanup(func() { journal.SetObserver(nil) })
	return rec
}

func jpath(t *testing.T) string {
	return journal.Path(filepath.Join(t.TempDir(), "tevel-x1"))
}

func app(t *testing.T, path, actor, event string, data map[string]any) {
	t.Helper()
	if _, err := journal.Append(path, journal.Entry{Actor: actor, Event: event, Run: "tevel-x1", Data: data}, clock); err != nil {
		t.Fatal(err)
	}
}

func allText(r sdklog.Record) string {
	var sb strings.Builder
	sb.WriteString(r.Body().AsString())
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		sb.WriteString(" " + string(kv.Key) + "=" + kv.Value.String())
		return true
	})
	return sb.String()
}

// attrMap returns key -> attribute.Value.
func attrMap(r sdklog.Record) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		m[string(kv.Key)] = kv.Value
		return true
	})
	return m
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Journal appends mirrored as correlated logs (R7)
func TestEveryAppendProducesACorrelatedLogRecord(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	tid := telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": tid.String(), "bead": "tevel-x1"})
	app(t, path, "scheduler", "run.spawned", map[string]any{"spawn": "w1"})
	app(t, path, "worker", "worker.phase", map[string]any{"phase": "build"})
	app(t, path, "worker", events.Note, map[string]any{})

	recs := rec.Logs.Records()
	if len(recs) != 4 {
		t.Fatalf("records = %d, want 4", len(recs))
	}
	names := []string{events.RunClaimed, "run.spawned", "worker.phase", events.Note}
	actors := []string{"scheduler", "scheduler", "worker", "worker"}
	for i, r := range recs {
		if r.TraceID() != tid || r.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) || !r.TraceFlags().IsSampled() {
			t.Errorf("record %d not correlated: %v %v", i, r.TraceID(), r.SpanID())
		}
		if r.Body().AsString() != names[i] || r.Severity() != log.SeverityInfo || r.SeverityText() != "INFO" {
			t.Errorf("record %d body/severity wrong: %q %v %q", i, r.Body().AsString(), r.Severity(), r.SeverityText())
		}
		if !r.Timestamp().Equal(clock()) {
			t.Errorf("record %d ts = %v", i, r.Timestamp())
		}
		m := attrMap(r)
		if m["lotan.journal.seq"].AsInt64() != int64(i+1) ||
			m["lotan.journal.actor"].AsString() != actors[i] ||
			m["lotan.journal.event"].AsString() != names[i] ||
			m["lotan.run.id"].AsString() != "tevel-x1" ||
			m["lotan.bead.id"].AsString() != "tevel-x1" {
			t.Errorf("record %d attrs = %v", i, m)
		}
	}
	if v := attrMap(recs[1])["lotan.journal.data.spawn"]; v.AsString() != "w1" {
		t.Errorf("spawn attr = %v", v)
	}
}

func TestCacheMissReadsTheSessionFromTheJournal(t *testing.T) {
	path := jpath(t)
	tid := telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": tid.String()})
	rec := setup(t)
	app(t, path, "worker", events.Note, nil)
	recs := rec.Logs.Records()
	if len(recs) != 1 || recs[0].TraceID() != tid {
		t.Fatalf("after cache miss: %d records, trace %v want %v", len(recs), recs[0].TraceID(), tid)
	}

	// Journal replaced at the same path: seq resets to 1 <= lastSeq(2).
	if err := removeFile(path); err != nil {
		t.Fatal(err)
	}
	app(t, path, "worker", events.Note, nil)
	recs = rec.Logs.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d", len(recs))
	}
	if recs[1].TraceID().IsValid() {
		t.Fatalf("recreated journal mis-correlated to stale trace %v", recs[1].TraceID())
	}
}

func TestAppendsWithoutASessionProduceUncorrelatedRecords(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"bead": "tevel-b9"})
	app(t, path, "worker", events.Note, nil)
	app(t, path, "worker", events.Note, nil)
	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("records = %d", len(recs))
	}
	for i, r := range recs {
		if r.TraceID().IsValid() || r.SpanID().IsValid() {
			t.Errorf("record %d correlated", i)
		}
		want := "tevel-x1"
		if i == 0 {
			want = "tevel-b9"
		}
		if got := attrMap(r)["lotan.bead.id"].AsString(); got != want {
			t.Errorf("record %d bead = %q want %q", i, got, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Journal appends mirrored as correlated logs (R7)
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Other journal data is exported only as a size (R11)
func TestArgvIsRecordedAsByteSizeOnly(t *testing.T) {
	rec := setup(t)
	argv := []string{"agent", "--token=SENTINEL-argv-9c1e"}
	app(t, jpath(t), "scheduler", events.WorkerStarted, map[string]any{"pid": 42, "argv": argv, "spawn": "w1"})
	recs := rec.Logs.Records()
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	if strings.Contains(allText(recs[0]), "SENTINEL-argv-9c1e") {
		t.Fatalf("argv leaked: %s", allText(recs[0]))
	}
	m := attrMap(recs[0])
	if _, ok := m["lotan.journal.data.argv"]; ok {
		t.Error("raw argv attribute present")
	}
	enc, _ := json.Marshal(argv)
	if got := m["lotan.journal.data.argv.bytes"].AsInt64(); got != int64(len(enc)) {
		t.Errorf("argv.bytes = %d want %d", got, len(enc))
	}
	if m["lotan.journal.data.pid"].AsInt64() != 42 || m["lotan.journal.data.spawn"].AsString() != "w1" {
		t.Errorf("pid/spawn missing: %v", m)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Other journal data is exported only as a size (R11)
func TestFreeFormJournalTextIsRecordedAsByteSizeOnly(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	s := "SENTINEL-free-4b7a"
	app(t, path, "worker", events.InputRequested, map[string]any{"question_id": "q1", "question": "pick " + s, "options": []any{"a", s}})
	app(t, path, "scheduler", events.InputAnswered, map[string]any{"question_id": "q1", "answer": s})
	app(t, path, "scheduler", events.RunBriefed, map[string]any{"text": s, "fingerprint": "f1"})
	app(t, path, "worker", events.Note, map[string]any{"text": s})
	recs := rec.Logs.Records()
	if len(recs) != 4 {
		t.Fatalf("records = %d", len(recs))
	}
	fields := [][]string{{"question", "options"}, {"answer"}, {"text"}, {"text"}}
	for i, r := range recs {
		if strings.Contains(allText(r), s) {
			t.Errorf("record %d leaked sentinel: %s", i, allText(r))
		}
		m := attrMap(r)
		for _, f := range fields[i] {
			if _, ok := m["lotan.journal.data."+f+".bytes"]; !ok {
				t.Errorf("record %d missing %s.bytes", i, f)
			}
			if _, ok := m["lotan.journal.data."+f]; ok {
				t.Errorf("record %d has raw %s", i, f)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler errors and notify messages as logs (R7)
func TestLogTickErrorsEmitsOneWarnPerError(t *testing.T) {
	rec := telemetrytest.Install(t)
	journalotel.LogTickErrors(context.Background(), rec.Providers, "shachar", []string{"e1", "e2"})
	recs := rec.Logs.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d", len(recs))
	}
	for i, r := range recs {
		if r.Body().AsString() != fmt.Sprintf("e%d", i+1) || r.Severity() != log.SeverityWarn || r.SeverityText() != "WARN" {
			t.Errorf("record %d: %q %v %q", i, r.Body().AsString(), r.Severity(), r.SeverityText())
		}
		if _, found := attrMap(r)["lotan."+"domain"]; found {
			t.Errorf("record %d carries retired domain", i)
		}
	}
	tid := telemetry.NewTraceID()
	sid := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	journalotel.LogTickErrors(ctx, rec.Providers, "shachar", []string{"e3"})
	recs = rec.Logs.Records()
	if len(recs) != 3 || recs[2].TraceID() != tid || recs[2].SpanID() != sid {
		t.Fatalf("ctx correlation missing: %d records", len(recs))
	}
	journalotel.LogTickErrors(ctx, nil, "d", []string{"x"})
	journalotel.LogNotify(ctx, nil, "d", "x")
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler errors and notify messages as logs (R7)
func TestLogNotifyEmitsAWarn(t *testing.T) {
	rec := telemetrytest.Install(t)
	journalotel.LogNotify(context.Background(), rec.Providers, "rust", "hello")
	recs := rec.Logs.Records()
	if len(recs) != 1 || recs[0].Body().AsString() != "hello" || recs[0].Severity() != log.SeverityWarn {
		t.Fatalf("records = %v", recs)
	}
	if _, found := attrMap(recs[0])["lotan."+"domain"]; found {
		t.Fatal("notify carries retired domain")
	}
}

func TestScrubTextMatchesTheWarnScrub(t *testing.T) {
	in := "fetch https://bob:pw@h.invalid/x\x00\n" + strings.Repeat("é", 2000)
	rec := telemetrytest.Install(t)
	journalotel.LogNotify(context.Background(), rec.Providers, "d", in)
	recs := rec.Logs.Records()
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	got := journalotel.ScrubText(in)
	if got != recs[0].Body().AsString() {
		t.Fatalf("ScrubText != exported body")
	}
	if strings.Contains(got, "bob") || strings.Contains(got, "pw@") || !strings.Contains(got, "[REDACTED]@") || len([]rune(got)) > 512 {
		t.Fatalf("not scrubbed/capped: %q", got)
	}
}

// wantSession asserts r carries the trace tid and the run span id derived from it.
func wantSession(t *testing.T, label string, r sdklog.Record, tid trace.TraceID) {
	t.Helper()
	if r.TraceID() != tid || r.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityRun) {
		t.Errorf("%s: trace/span = %v/%v, want %v/%v", label, r.TraceID(), r.SpanID(), tid, telemetry.DeriveSpanID(tid, telemetry.IdentityRun))
	}
}

func TestRevivalSwitchesTheCachedSessionWhileObserved(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	a, b := telemetry.NewTraceID(), telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": a.String()})
	app(t, path, "worker", events.Note, nil)
	app(t, path, "scheduler", events.RunRevived, map[string]any{"trace_id": b.String()})
	app(t, path, "worker", events.Note, nil)
	recs := rec.Logs.Records()
	if len(recs) != 4 {
		t.Fatalf("records = %d", len(recs))
	}
	for i, want := range []trace.TraceID{a, a, b, b} {
		wantSession(t, fmt.Sprintf("record %d", i), recs[i], want)
	}
}

// writeJournal replaces the file at path with exactly the given records, bypassing the
// observer-visible Append path, so the bridge's cache and the journal disagree.
func writeJournal(t *testing.T, path string, recs ...events.Event) {
	t.Helper()
	var sb strings.Builder
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(line)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An opening record with no valid trace_id must not be served from the cache: the bridge
// re-reads the journal. The journal is swapped behind the cache (claimed(B) at seq 1, so
// the next append has seq 2 > the cached lastSeq 1 and the "journal replaced" guard stays
// quiet) so only the opening-record eviction can make the result B rather than stale A.
func TestOpeningWithoutTraceIDEvictsTheCachedSession(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	a, b := telemetry.NewTraceID(), telemetry.NewTraceID()
	app(t, path, "scheduler", events.RunClaimed, map[string]any{"trace_id": a.String()})
	writeJournal(t, path, events.Event{Actor: "scheduler", Event: events.RunClaimed, Run: "tevel-x1", Seq: 1,
		TS: "2026-01-02T03:04:05.123456Z", Data: map[string]any{"trace_id": b.String()}})
	app(t, path, "scheduler", events.RunRevived, map[string]any{"bead": "tevel-x1"})
	recs := rec.Logs.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d", len(recs))
	}
	wantSession(t, "claimed(A)", recs[0], a)
	wantSession(t, "trace-less revived", recs[1], b)
}

func TestBeadIDFallsBackToRunWhenDataBeadIsEmpty(t *testing.T) {
	rec := setup(t)
	app(t, jpath(t), "worker", events.Note, map[string]any{"bead": ""})
	recs := rec.Logs.Records()
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	if got := attrMap(recs[0])["lotan.bead.id"].AsString(); got != "tevel-x1" {
		t.Errorf("bead = %q, want run id fallback", got)
	}
}

// Install with nil or disabled providers removes a previously installed observer.
func TestInstallWithDisabledOrNilProvidersRemovesTheObserver(t *testing.T) {
	for name, off := range map[string]*telemetry.Providers{"disabled": telemetry.Disabled(), "nil": nil} {
		t.Run(name, func(t *testing.T) {
			rec := setup(t)
			path := jpath(t)
			app(t, path, "a", events.Note, nil)
			if n := len(rec.Logs.Records()); n != 1 {
				t.Fatalf("enabled observer recorded %d, want 1", n)
			}
			journalotel.Install(off)
			app(t, path, "a", events.Note, nil)
			if n := len(rec.Logs.Records()); n != 1 {
				t.Fatalf("records after removal = %d, want still 1", n)
			}
		})
	}
}

func removeFile(p string) error { return os.Remove(p) }

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Direct-lane run summary and step stall metric
func TestRunSummaryFlattensStepDurations(t *testing.T) {
	rec := setup(t)
	app(t, jpath(t), "scheduler", "run.summary", map[string]any{
		"formula": "shachar-build", "lane": "single", "packages": 1, "wall_clock_seconds": 12.5,
		"step_durations": map[string]any{"claim": 3.0, "pr": 4.0, "Bad Step": 1.0},
	})
	recs := rec.Logs.Records()
	if len(recs) != 1 {
		t.Fatalf("records = %d", len(recs))
	}
	m := attrMap(recs[0])
	p := "lotan.journal.data."
	if m[p+"lane"].AsString() != "single" || m[p+"packages"].AsInt64() != 1 || m[p+"wall_clock_seconds"].AsFloat64() != 12.5 {
		t.Fatalf("scalars: %s", allText(recs[0]))
	}
	if m[p+"step_durations.claim"].AsFloat64() != 3 || m[p+"step_durations.pr"].AsFloat64() != 4 {
		t.Fatalf("steps: %s", allText(recs[0]))
	}
	if _, ok := m[p+"step_durations.Bad Step"]; ok {
		t.Fatalf("unsafe step exported")
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Journal data allowlist (R11)
func TestRunSpawnedTierIsExportedOnTheLogRecord(t *testing.T) {
	rec := setup(t)
	path := jpath(t)
	app(t, path, "scheduler", "run.spawned", map[string]any{
		events.RunSpawnedProviderKey:    "openai-codex",
		events.RunSpawnedCrossFamilyKey: false,
		events.RunSpawnedTierKey:        "fast",
	})
	app(t, path, "scheduler", "run.spawned", map[string]any{
		events.RunSpawnedProviderKey:    "openai-codex",
		events.RunSpawnedCrossFamilyKey: false,
	})
	recs := rec.Logs.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	withTier := attrMap(recs[0])
	if v := withTier["lotan.journal.data.tier"]; v.Type() != attribute.STRING || v.AsString() != "fast" {
		t.Errorf("tier attr = %v (%v), want fast", v, v.Type())
	}
	if v := withTier["lotan.journal.data.provider"]; v.AsString() != "openai-codex" {
		t.Errorf("provider attr = %v", v)
	}
	withoutTier := attrMap(recs[1])
	if _, ok := withoutTier["lotan.journal.data.tier"]; ok {
		t.Error("tier attribute present on a record appended without tier")
	}
	if _, ok := withoutTier["lotan.journal.data.tier.bytes"]; ok {
		t.Error("tier.bytes present on a record appended without tier")
	}
}
