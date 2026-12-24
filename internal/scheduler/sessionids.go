package scheduler

import (
	"strings"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// maxEpicLevels bounds the ancestor walk epicsFor makes.
const maxEpicLevels = 16

// claimTelemetry returns the keys a new session's run.claimed adds: a fresh
// trace id, a link to the previous archived session of the same run id (when
// its summary names a valid one), the drain that selected the bead (focusEpic)
// and its trace id, and the bead's nearest and top-most epics. Every lookup failure merely omits keys.
func (s *Scheduler) claimTelemetry(beadID, runID, focusEpic string) map[string]any {
	out := map[string]any{"trace_id": telemetry.NewTraceID().String()}

	if tid, sid, ok := prevSessionLink(s.Config.ArchiveDir(), runID); ok {
		out["prev_trace_id"] = tid
		out["prev_span_id"] = sid
	}

	if focusEpic != "" {
		if tid := s.focusTraceID(focusEpic); tid != "" {
			out["focus_epic"] = focusEpic
			out["focus_trace_id"] = tid
		}
	}
	e, r := s.epicsFor(beadID, focusEpic)
	if e != "" {
		out["epic"] = e
	}
	if r != "" {
		out["epic_root"] = r
	}
	return out
}

// prevSessionLink returns the trace and root span ids of the latest archived
// session of runID; ok is false unless its summary names a valid pair.
func prevSessionLink(archiveDir, runID string) (traceID, spanID string, ok bool) {
	summary, found, err := archive.LatestSummary(archiveDir, runID)
	if err != nil || !found {
		return "", "", false
	}
	pt, _ := summary[summaryTraceIDKey].(string)
	ps, _ := summary[summaryRootSpanIDKey].(string)
	tid, e1 := trace.TraceIDFromHex(pt)
	sid, e2 := trace.SpanIDFromHex(ps)
	if e1 != nil || e2 != nil || !tid.IsValid() || !sid.IsValid() {
		return "", "", false
	}
	return tid.String(), sid.String(), true
}

// focusTraceID reads the shared scheduler journal: the trace id the open
// drain on epic carried ("" when it is not open or the id is invalid).
func (s *Scheduler) focusTraceID(epic string) string {
	records, err := journal.Read(s.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		return ""
	}
	for _, open := range sessiontrace.FoldFocus(records, s.Clock()).Open() {
		if open.Epic == epic {
			if open.TraceID.IsValid() {
				return open.TraceID.String()
			}
			return ""
		}
	}
	return ""
}

// epicsFor resolves the nearest and top-most ancestor epics of beadID through
// s.Beads.Show's Parent chain; under a focus the root is the focused epic. Any
// lookup failure or unsafe id yields ("", ""); a chain longer than
// maxEpicLevels stops silently, keeping what was found.
func (s *Scheduler) epicsFor(beadID, focusEpic string) (epic, root string) {
	if _, ok := telemetry.SafeToken(beadID); !ok {
		return "", ""
	}
	rec, err := s.Beads.Show(beadID)
	if err != nil {
		return "", ""
	}
	epic, root, ok := s.walkEpicChain(strings.TrimSpace(rec.Parent))
	if !ok {
		return "", ""
	}
	if focusEpic != "" {
		if _, ok := telemetry.SafeToken(focusEpic); !ok {
			return "", ""
		}
		root = focusEpic
	}
	return epic, root
}

// walkEpicChain follows the Parent chain from parent, up to maxEpicLevels
// levels, returning the nearest and top-most epics met. ok is false (and both
// are empty) on an unsafe id or a failed lookup.
func (s *Scheduler) walkEpicChain(parent string) (nearest, top string, ok bool) {
	for level := 0; parent != "" && level < maxEpicLevels; level++ {
		if _, safe := telemetry.SafeToken(parent); !safe {
			return "", "", false
		}
		anc, err := s.Beads.Show(parent)
		if err != nil {
			return "", "", false
		}
		if strings.EqualFold(strings.TrimSpace(anc.IssueType), "epic") {
			if nearest == "" {
				nearest = parent
			}
			top = parent
		}
		parent = strings.TrimSpace(anc.Parent)
	}
	return nearest, top, true
}

// reviveTelemetry returns the keys run.revived adds: a fresh trace id linked to
// the session the run's journal last opened, plus that opening record's
// epic/epic_root and drain_epic, copied forward (drain_epic re-validated).
func (s *Scheduler) reviveTelemetry(runID string) map[string]any {
	out := map[string]any{"trace_id": telemetry.NewTraceID().String()}
	records, err := journal.Read(s.Store.JournalPath(runID))
	if err != nil {
		return out
	}
	sess, ok := telemetry.SessionFromRecords(records)
	if !ok {
		return out
	}
	out["prev_trace_id"] = sess.TraceID.String()
	out["prev_span_id"] = sess.RunSpanID.String()
	for _, rec := range records {
		if rec.Seq != sess.OpenedSeq || (rec.Event != events.RunClaimed && rec.Event != events.RunRevived) {
			continue
		}
		for _, k := range []string{"epic", "epic_root"} {
			if v, _ := rec.Data[k].(string); v != "" {
				out[k] = v
			}
		}
		telemetry.StampDrainEpic(out, telemetry.DrainEpicFromData(rec.Data))
		break
	}
	return out
}
