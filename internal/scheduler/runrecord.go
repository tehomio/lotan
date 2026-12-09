// Run-end finalization: the one fold of a finished run's journal into its
// record.json, run.record header and run-end metrics. Every caller that
// archives a run calls FinalizeRun, so the fold is defined once.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
)

// FinalizeDeps is what FinalizeRun needs from its caller.
type FinalizeDeps struct {
	// Store reads and appends the run's journal.
	Store *store.Store
	// RunDir is the run's directory: the Research findings capture is read
	// from it and record.json is written into it.
	RunDir string
	// Meter receives the run-end metrics; nil records none.
	Meter metric.Meter
	// Now is the caller's clock. The fold takes every instant from the
	// journal, so finalization itself reads no clock.
	Now func() time.Time
}

// FinalizeRun folds runID's journal into its run record once: it writes
// record.json into d.RunDir, journals one run.record header and records the
// run-end metrics on d.Meter. A journal that already holds a run.record (an
// archive retry) is left alone.
//
// The record's configuration fingerprint comes from the spawn-time provenance
// the journal carries, never from the binary that archives the run. Every
// failure is returned and never stops a step that does not depend on it: a
// fold that cannot be encoded skips the file and the header but still records
// the metrics, a record.json that cannot be written skips the header (the
// header names a file this fold wrote) but still records the metrics. It
// never panics.
func FinalizeRun(d FinalizeDeps, runID string) (errs []error) {
	defer func() {
		if r := recover(); r != nil {
			errs = append(errs, fmt.Errorf("finalize panicked: %v", r))
		}
	}()
	records, err := journal.Read(d.Store.JournalPath(runID))
	if err != nil {
		return []error{err}
	}
	for _, rec := range records {
		if rec.Event == events.RunRecord {
			return nil
		}
	}

	rec := runrecord.Fold(records, d.foldInputs(&errs))
	body, err := runrecord.Marshal(rec)
	if err != nil {
		errs = append(errs, err)
	} else if _, err := archive.WriteRecord(d.RunDir, body); err != nil {
		errs = append(errs, err)
	} else if _, err := d.Store.Record(runID, events.RunRecord, recordHeader(rec), events.ActorScheduler); err != nil {
		errs = append(errs, err)
	}
	if d.Meter != nil {
		telemetry.RecordRunEnd(context.Background(), d.Meter, runEndOf(rec))
	}
	return errs
}

// foldInputs gathers the caller-supplied fold inputs: the bundled phase map
// and the Research review counts the run-end capture left in the run
// directory. A failure is appended to errs and leaves that input absent, so
// the fold records the gap.
func (d FinalizeDeps) foldInputs(errs *[]error) runrecord.Inputs {
	in := runrecord.Inputs{Origin: runrecord.OriginScheduler}
	phases, err := runrecord.BundledPhases()
	if err != nil {
		*errs = append(*errs, fmt.Errorf("phase map: %w", err))
	} else {
		in.Phases = phases
	}
	if counts, rounds, ok := readResearchFindings(d.RunDir); ok {
		in.Review = &runrecord.ReviewSource{Counts: counts, Rounds: rounds}
	}
	return in
}

// recordHeader is the run.record data of rec: the header keys only, a null
// time class omitted.
func recordHeader(rec runrecord.Record) map[string]any {
	header := map[string]any{
		events.RunRecordSchemaVersionKey: rec.SchemaVersion,
		events.RunRecordWorkflowKey:      rec.Workflow,
		events.RunRecordLaneKey:          rec.Lane,
		events.RunRecordOutcomeKey:       rec.Outcome,
		events.RunRecordWallSecondsKey:   rec.WallSeconds,
		events.RunRecordFingerprintKey:   rec.Fingerprint.Composite12,
		events.RunRecordFileKey:          events.RunRecordFileName,
	}
	for key, seconds := range map[string]*float64{
		events.RunRecordHumanWaitSecondsKey:         rec.Time.HumanWait,
		events.RunRecordCIMergeWaitSecondsKey:       rec.Time.CIMergeWait,
		events.RunRecordSchedulerOverheadSecondsKey: rec.Time.SchedulerOverhead,
		events.RunRecordAgentActiveSecondsKey:       rec.Time.AgentActive,
		events.RunRecordUnattributedSecondsKey:      rec.Time.Unattributed,
	} {
		if seconds != nil {
			header[key] = *seconds
		}
	}
	return header
}

// runEndOf maps rec onto the run-end metric input.
func runEndOf(rec runrecord.Record) telemetry.RunEnd {
	phaseSeconds, tokens := phaseTotals(rec)
	return telemetry.RunEnd{
		Workflow:           rec.Workflow,
		Lane:               rec.Lane,
		Outcome:            rec.Outcome,
		Fingerprint:        rec.Fingerprint.Composite12,
		TimeSeconds:        timeSecondsByClass(rec.Time),
		PhaseActiveSeconds: phaseSeconds,
		TokensByPhase:      tokens,
		Findings:           findingsBySeverity(rec.Quality.ReviewFindings),
	}
}

// timeSecondsByClass is the time classes of t that have a value, by class name.
func timeSecondsByClass(t runrecord.TimeClasses) map[string]float64 {
	out := map[string]float64{}
	for name, seconds := range map[string]*float64{
		runrecord.ClassHumanWait:         t.HumanWait,
		runrecord.ClassCIMergeWait:       t.CIMergeWait,
		runrecord.ClassSchedulerOverhead: t.SchedulerOverhead,
		runrecord.ClassAgentActive:       t.AgentActive,
		runrecord.ClassUnattributed:      t.Unattributed,
	} {
		if seconds != nil {
			out[name] = *seconds
		}
	}
	return out
}

// phaseTotals folds rec's steps and token rows by phase: the agent-active
// seconds per phase, and the token counts per phase and token type. A token
// row whose step is not in rec.Steps lands in the unknown phase.
func phaseTotals(rec runrecord.Record) (map[string]float64, map[string]map[string]int64) {
	type stepKey struct{ workflow, step string }
	stepPhase := map[stepKey]string{}
	seconds := map[string]float64{}
	for _, step := range rec.Steps {
		phase := phaseOrUnknown(step.Phase)
		if _, seen := stepPhase[stepKey{step.Workflow, step.Step}]; !seen {
			stepPhase[stepKey{step.Workflow, step.Step}] = phase
		}
		if step.Time.AgentActive != nil {
			seconds[phase] += *step.Time.AgentActive
		}
	}
	tokens := map[string]map[string]int64{}
	for _, row := range rec.Tokens {
		phase, ok := stepPhase[stepKey{row.Workflow, row.Step}]
		if !ok {
			phase = runrecord.PhaseUnknown
		}
		if tokens[phase] == nil {
			tokens[phase] = map[string]int64{}
		}
		addTokens(tokens[phase], row)
	}
	return seconds, tokens
}

// addTokens adds the token counts of row that have a value into into, by token
// type.
func addTokens(into map[string]int64, row runrecord.TokenRow) {
	for tokenType, n := range map[string]*int64{
		"input": row.Input, "output": row.Output, "cache_read": row.CacheRead,
		"cache_write": row.CacheWrite, "reasoning": row.Reasoning,
	} {
		if n != nil {
			into[tokenType] += *n
		}
	}
}

// findingsBySeverity sums review finding counts by severity: a key is either
// "reviewer:severity" or the bare severity.
func findingsBySeverity(reviewFindings map[string]int64) map[string]int64 {
	out := map[string]int64{}
	for key, n := range reviewFindings {
		_, severity, found := strings.Cut(key, ":")
		if !found {
			severity = key
		}
		out[severity] += n
	}
	return out
}

func phaseOrUnknown(phase string) string {
	if phase == "" {
		return runrecord.PhaseUnknown
	}
	return phase
}
