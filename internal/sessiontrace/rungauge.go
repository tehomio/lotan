package sessiontrace

import (
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

// RunGaugeFor derives the live state of one run for the observable gauges.
//
// State is the first condition that holds, in this precedence order:
// exhausted, blocked, waiting_input (a pending question), memory_wedged,
// stalled, throttled (the caller says the run is in the throttle's pending
// handoffs), else working.
//
// Workflow, Step, Round and StepAge describe the current step of the latest
// session, scoped as the folds scope it: records from the last
// run.claimed/run.revived carrying a trace id (an untraced revive stays inside
// that session), else from the last opening of any kind. After an end report
// the current step is the invoking step, never "end". Idle is the seconds since
// the run's last worker event, 0 when that time is unparseable. Epic and
// EpicRoot and DrainEpic come from the opening record. No trace id is needed. Once the tree cap
// has dropped a step report, no position is reported rather than a stale one;
// that includes a step report for a workflow the workflow cap dropped, whose
// step would have become current. A workflow-cap drop without such a step
// report leaves the position exact.
func RunGaugeFor(run model.RunState, records []events.Event, now time.Time, throttled bool) RunGauge {
	scope := records
	_, _, i := sessionScope(records)
	if i >= 0 {
		scope = records[i:]
	}

	g := RunGauge{Bead: run.BeadID, Domain: run.Domain, State: gaugeState(run, throttled)}

	// The tree is read without close(): a live run's open steps stay open.
	t := treeBuild(treeReportsOf(scope, recordTimes(scope, now)))
	if n := len(t.Current); n > 0 {
		if cur := t.Current[n-1]; cur >= 0 {
			s := t.Steps[cur]
			g.Workflow, g.Step, g.Round = s.Workflow, s.Step, s.Round
			g.StepAge = seconds(s.Start, now)
		}
	}

	if ts, ok := events.ParseTS(run.LastWorkerEventTS); ok {
		g.Idle = seconds(ts, now)
	}
	if i >= 0 {
		g.Epic = dataToken(scope[0].Data, "epic")
		g.EpicRoot = dataToken(scope[0].Data, "epic_root")
		g.DrainEpic = telemetry.DrainEpicFromData(scope[0].Data)
	}
	return g
}

func gaugeState(run model.RunState, throttled bool) string {
	switch {
	case run.Exhausted:
		return StateExhausted
	case run.Blocked:
		return StateBlocked
	case run.NeedsInput():
		return StateWaitingInput
	case run.MemoryWedged:
		return StateMemoryWedged
	case run.Stalled:
		return StateStalled
	case throttled:
		return StateThrottled
	}
	return StateWorking
}
