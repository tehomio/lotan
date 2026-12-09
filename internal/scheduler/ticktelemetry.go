package scheduler

import (
	stdctx "context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// throttledRun reports whether runID has a pending usage-throttle handoff in
// the fleet context.
func throttledRun(context *FleetContext, runID string) bool {
	if context == nil || context.Throttle == nil {
		return false
	}
	for _, p := range context.Throttle.Pending {
		if p.RunID == runID {
			return true
		}
	}
	return false
}

// observeSessions runs once per tick after every phase: it parks owned runs
// whose worker exited while blocked (keeping the claim, no archive), emits the
// newly-landed spans of every other traced active run via the per-run
// watermark, and publishes the live run gauges for the domain. A journal
// that cannot be read is skipped; it is never a tick error.
func (s *Scheduler) observeSessions(owned model.Board, context *FleetContext, report *TickReport) {
	s.ensureSessionMaps()
	now := s.Clock()
	gauges := []sessiontrace.RunGauge{}
	for _, run := range owned.Active() {
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			continue
		}
		s.observeRunSession(run, records, now, report)
		gauge := sessiontrace.RunGaugeFor(run, records, now, throttledRun(context, run.RunID))
		if s.Config.DrainsMode() {
			// Keep legacy gauge state empty for the single fleet. Resolve drain
			// membership as admission does for older and revived claims too.
			gauge.Domain = ""
			gauge.DrainEpic = s.drainEpicFor(run.BeadID, gauge.DrainEpic)
		}
		gauges = append(gauges, gauge)
	}
	domain := report.Domain
	if s.Config.DrainsMode() {
		domain = ""
	}
	s.Live.SetRuns(domain, gauges)
}

// observeRunSession finishes a parked session or folds its next incremental
// batch, checkpointing lost-run spans before emission.
func (s *Scheduler) observeRunSession(run model.RunState, records []events.Event, now time.Time, report *TickReport) {
	runID := run.RunID
	sess, traced := telemetry.SessionFromRecords(records)
	if !traced || s.finished[runID] == sess.TraceID {
		return
	}
	if sessiontrace.Parked(records) {
		s.finishSession(runID, sessiontrace.OutcomeParked, "", report)
		return
	}

	path := ""
	afterSeq := s.sessionAfterSeq(runID, sess)
	if run.Lost && s.Telemetry.TracesEnabled() {
		path = s.lostWatermarkPath(runID)
		afterSeq = max(afterSeq, readLostWatermark(path, runID, sess, records, report))
	}
	em := sessiontrace.Fold(runID, records, sessiontrace.Options{Now: now, AfterSeq: afterSeq})
	if path != "" && len(em.Spans) > 0 && !writeLostWatermark(path, runID, em, report) {
		return
	}
	sessiontrace.Emit(stdctx.Background(), s.Telemetry, em)
	s.watermarks[runID] = sessionWatermark{traceID: sess.TraceID, seq: em.Watermark}
}

// drainEpicFor keeps a journaled attribution when no current drain matches.
func (s *Scheduler) drainEpicFor(beadID, fallback string) string {
	if s.tickDrains == nil {
		return fallback
	}
	for _, entry := range s.tickDrains.entries {
		if _, ok := entry.Scope.Members[beadID]; ok {
			return entry.Scope.Epic
		}
	}
	return fallback
}

// tickCounts tallies the reaped and released runs finished this tick and the
// spawned and revived runs among the tick's actions.
func tickCounts(finished []finishedSession, actions []Action) (reaped, released, spawned, revived int) {
	for _, f := range finished {
		switch f.Outcome {
		case sessiontrace.OutcomeReaped:
			reaped++
		case sessiontrace.OutcomeReleased:
			released++
		}
	}
	for _, a := range actions {
		switch a.Kind {
		case SpawnedKind:
			spawned++
		case "revived":
			revived++
		}
	}
	return reaped, released, spawned, revived
}

// tickLinks builds the tick span's links, de-duplicated and valid-only: the
// run span of every run reaped, released or ended lost this tick, then of every run the
// tick spawned or revived (read from its journal; unreadable ones are skipped).
func (s *Scheduler) tickLinks(actions []Action) []trace.Link {
	var links []trace.Link
	seen := map[[2]string]bool{}
	add := func(sc trace.SpanContext) {
		key := [2]string{sc.TraceID().String(), sc.SpanID().String()}
		if !sc.IsValid() || seen[key] {
			return
		}
		seen[key] = true
		links = append(links, trace.Link{SpanContext: sc})
	}
	for _, f := range s.finishedThisTick {
		if f.Outcome == sessiontrace.OutcomeReaped || f.Outcome == sessiontrace.OutcomeReleased || f.Outcome == sessiontrace.OutcomeLost {
			add(f.Run)
		}
	}
	for _, a := range actions {
		if a.Kind != SpawnedKind && a.Kind != "revived" {
			continue
		}
		if sc, ok := s.journalRunSpan(a.RunID); ok {
			add(sc)
		}
	}
	return links
}

// journalRunSpan returns the run span of the session runID's journal last
// opened; ok is false when the journal is unreadable or has no session.
func (s *Scheduler) journalRunSpan(runID string) (trace.SpanContext, bool) {
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		return trace.SpanContext{}, false
	}
	sess, ok := telemetry.SessionFromRecords(records)
	if !ok {
		return trace.SpanContext{}, false
	}
	return runSpanContext(sess), true
}

// tickActivity is the domain, actions and WARN-log bodies of the tick: the
// returned report's, or — when the tick failed, and so returned an empty
// report — those of the report it was building (s.tickWorking). The domain
// falls back to the context's when the tick failed before resolving one. The
// warnings are the non-fatal errors followed by one line per stuck forced
// handoff (stuckHandoffWarnings).
func (s *Scheduler) tickActivity(context *FleetContext, report TickReport, err error) (domain string, actions []Action, warnings []string) {
	if err != nil && s.tickWorking != nil {
		report = *s.tickWorking
	}
	domain = report.Domain
	if domain == "" && context != nil {
		domain = context.Domain
	}
	warnings = append(append(warnings, report.Errors...), stuckHandoffWarnings(report.StuckHandoffs)...)
	return domain, report.Actions, warnings
}

// stuckHandoffWarnings renders one WARN body per TickReport.StuckHandoffs entry.
// A stuck handoff is deliberately not a tick error (the tick exits 0 for it), so
// without these lines an exit-code or WARN-log monitor would never see it. Each
// line names the run, the pane and the stable kind beside the prose reason; the
// tab name is left out because it is free-form multiplexer text.
func stuckHandoffWarnings(stuck []map[string]any) []string {
	out := make([]string, 0, len(stuck))
	for _, item := range stuck {
		run, _ := item["run"].(string)
		pane, _ := item["pane"].(string)
		kind, _ := item["kind"].(string)
		reason, _ := item["reason"].(string)
		out = append(out, fmt.Sprintf("forced handoff stuck: run %s pane %s (%s): %s", run, pane, kind, reason))
	}
	return out
}

// traceTick exports the "tick <domain>" span when the tick acted (spawned,
// reaped, released or revived a run) or failed, linking it to the run span of
// every run it touched. An idle clean tick exports no trace. Tick-error and
// stuck-handoff WARN logs are emitted either way, correlated to the span when there is one. A
// failed tick still names, counts, links and logs what it resolved and did
// before failing (see tickActivity); one that failed before resolving its
// domain, with no context, is named plain "tick".
func (s *Scheduler) traceTick(start time.Time, context *FleetContext, report TickReport, err error) {
	domain, actions, warnings := s.tickActivity(context, report, err)
	reaped, released, spawned, revived := tickCounts(s.finishedThisTick, actions)
	if spawned+reaped+released+revived == 0 && err == nil {
		journalotel.LogTickErrors(stdctx.Background(), s.Telemetry, domain, warnings)
		return
	}
	if s.Telemetry == nil {
		journalotel.LogTickErrors(stdctx.Background(), nil, domain, warnings)
		return
	}

	links := s.tickLinks(actions)

	name := strings.TrimRight("tick "+domain, " ")
	ctx, span := s.Telemetry.Tracer().Start(stdctx.Background(), name, trace.WithNewRoot(),
		trace.WithTimestamp(start),
		trace.WithAttributes(
			telemetry.AttrTickSpawned.Int(spawned),
			telemetry.AttrTickReaped.Int(reaped),
			telemetry.AttrTickReleased.Int(released),
			telemetry.AttrTickRevived.Int(revived),
		),
		trace.WithLinks(links...))
	if err != nil {
		span.SetStatus(codes.Error, journalotel.ScrubText(err.Error()))
	}
	journalotel.LogTickErrors(ctx, s.Telemetry, domain, warnings)
	span.End(trace.WithTimestamp(s.Clock()))
}
