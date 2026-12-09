package scheduler

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Go-only summary.json keys naming the session's root span, read back by the
// next session's previous-session link (mirrors cmd/shachar's constants).
const (
	summaryTraceIDKey    = "otel_trace_id"
	summaryRootSpanIDKey = "otel_root_span_id"
)

// finishedSession records one finishSession call for the tick's bookkeeping.
type finishedSession struct {
	RunID string
	// Outcome is sessiontrace.OutcomeReaped, OutcomeReleased, OutcomeParked or OutcomeLost.
	Outcome string
	// Run is the session's run span; invalid when the journal held no traced session.
	Run trace.SpanContext
}

// sessionWatermark belongs to one trace, even when a run ID is reused.
type sessionWatermark struct {
	traceID trace.TraceID
	seq     int64
}

func (s *Scheduler) sessionAfterSeq(runID string, sess telemetry.Session) int64 {
	watermark := s.watermarks[runID]
	if watermark.traceID != sess.TraceID {
		return 0
	}
	return watermark.seq
}

// ensureSessionMaps lazily makes watermarks and finished non-nil, for a
// Scheduler built without New.
func (s *Scheduler) ensureSessionMaps() {
	if s.watermarks == nil {
		s.watermarks = map[string]sessionWatermark{}
	}
	if s.finished == nil {
		s.finished = map[string]trace.TraceID{}
	}
}

// pruneSessionMaps drops the watermark and parked-session entries of every run
// that is no longer on full — its run directory was archived or removed without
// a finishSession (a manual release or archive) — so a long-lived conductor's
// maps stay bounded. A run still on the board keeps its entries whatever its
// lifecycle or domain: the one Scheduler serves every domain, and a finished
// run awaiting reap still needs its watermark for the final fold.
func (s *Scheduler) pruneSessionMaps(full model.Board) {
	s.ensureSessionMaps()
	for runID := range s.watermarks {
		if _, ok := full.Runs[runID]; !ok {
			delete(s.watermarks, runID)
		}
	}
	for runID := range s.finished {
		if _, ok := full.Runs[runID]; !ok {
			delete(s.finished, runID)
		}
	}
}

// runSpanContext is the (remote, sampled) span context of a session's run span.
func runSpanContext(sess telemetry.Session) trace.SpanContext {
	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    sess.TraceID,
		SpanID:     sess.RunSpanID,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
}

// finishSession folds and emits the final spans of runID's session with the
// given outcome and release kind, then settles the per-run bookkeeping. A
// session that already ended PARKED is never emitted a second time. A journal
// that cannot be read is reported on report.Errors and nothing else happens.
// Callers are reap (reaped), the dead-worker, throttle-handoff and spawn-failure
// releases (released), observeSessions (parked) and revive, which ends a lost
// session with outcome lost after its respawn succeeded and before run.revived
// opens the next one.
func (s *Scheduler) finishSession(runID, outcome string, kind telemetry.ReleaseKind, report *TickReport) {
	s.ensureSessionMaps()
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not read the journal to measure it: %v", runID, err))
		return
	}
	sess, traced := telemetry.SessionFromRecords(records)
	sc := trace.SpanContext{}
	if traced {
		sc = runSpanContext(sess)
	}
	s.finishedThisTick = append(s.finishedThisTick, finishedSession{RunID: runID, Outcome: outcome, Run: sc})
	if traced && s.finished[runID] == sess.TraceID {
		delete(s.watermarks, runID)
		if outcome != sessiontrace.OutcomeParked {
			delete(s.finished, runID)
		}
		return
	}
	afterSeq := int64(0)
	if traced {
		afterSeq = s.sessionAfterSeq(runID, sess)
	}
	if traced && outcome == sessiontrace.OutcomeLost && s.Telemetry.TracesEnabled() {
		afterSeq = max(afterSeq, readLostWatermark(s.lostWatermarkPath(runID), runID, sess, records, report))
	}
	em := sessiontrace.Fold(runID, records, sessiontrace.Options{
		Now:         s.Clock(),
		Final:       true,
		Outcome:     outcome,
		ReleaseKind: kind,
		AfterSeq:    afterSeq,
	})
	sessiontrace.Emit(context.Background(), s.Telemetry, em)
	delete(s.watermarks, runID)
	if traced && outcome == sessiontrace.OutcomeParked {
		s.finished[runID] = sess.TraceID
	} else {
		delete(s.finished, runID)
	}
}

// sessionSummaryExtras returns the summary.json extras naming runID's latest
// session (trace id and run span id as hex), or nil when the journal cannot be
// read or holds no traced session.
func (s *Scheduler) sessionSummaryExtras(runID string) map[string]any {
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		return nil
	}
	sess, ok := telemetry.SessionFromRecords(records)
	if !ok {
		return nil
	}
	return map[string]any{summaryTraceIDKey: sess.TraceID.String(), summaryRootSpanIDKey: sess.RunSpanID.String()}
}
