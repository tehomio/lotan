// Fold stages over a run's position reports and lifecycle events: the
// workflow invocations, the event-observed counts, and the record's workflow
// and lane. Every function here is pure over the journal events it is given.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// endStep is the step name of an end report (<workflow>.end), which closes
// its workflow's time instead of entering a step.
const endStep = "end"

// Position-report workflow prefixes the record's workflow and lane read.
const (
	reportResearch    = "research"
	reportBuild       = "build"
	reportBuildDirect = "build-direct"
	reportDeploy      = "deploy"
)

// positionGrammar is the position grammar a worker.phase must match to name a
// workflow step: <workflow>.<step>, both lower-case kebab tokens.
var positionGrammar = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`)

// report is one worker.phase position report whose phase matches the
// position grammar.
type report struct {
	index    int // index into the event slice
	seq      int64
	phase    string // the raw <workflow>.<step> value
	workflow string
	step     string
	mol      string
	parent   string
	stepTok  string // the step= token: the step bead
	arm      string
	hasArm   bool
	lane     string
	outcome  string
}

// isEnd reports whether r is an end report.
func (r report) isEnd() bool { return r.step == endStep }

// parseReport reads e as a position report. ok is false for any other event
// and for a phase outside the position grammar. The detail is space-separated
// key=value tokens; a token without "=" or with an unknown key is ignored and
// a repeated key keeps its last value.
func parseReport(index int, e events.Event) (report, bool) {
	if e.Event != events.WorkerPhase {
		return report{}, false
	}
	phase, _ := e.Data["phase"].(string)
	if !positionGrammar.MatchString(phase) {
		return report{}, false
	}
	r := report{index: index, seq: e.Seq, phase: phase}
	r.workflow, r.step, _ = strings.Cut(phase, ".")
	detail, _ := e.Data["detail"].(string)
	for _, field := range strings.Fields(detail) {
		key, value, found := strings.Cut(field, "=")
		if !found {
			continue
		}
		switch key {
		case "mol":
			r.mol = value
		case "parent":
			r.parent = value
		case "step":
			r.stepTok = value
		case "arm":
			r.arm, r.hasArm = value, true
		case "lane":
			r.lane = value
		case "outcome":
			r.outcome = value
		}
	}
	return r, true
}

// reportsOf returns every position report of evs in journal order.
func reportsOf(evs []events.Event) []report {
	var out []report
	for i, e := range evs {
		if r, ok := parseReport(i, e); ok {
			out = append(out, r)
		}
	}
	return out
}

// eventTimes returns one time per event, monotone non-decreasing: a stamp
// that is unreadable or earlier than the one before it is clamped to the
// previous event's time (zero length). clamped reports whether any stamp was
// clamped. Events before the first readable stamp take that stamp.
func eventTimes(evs []events.Event) (times []time.Time, clamped bool) {
	times = make([]time.Time, len(evs))
	var prev time.Time
	have := false
	for i, e := range evs {
		t, ok := events.ParseTS(e.TS)
		switch {
		case !ok:
			clamped = true
			t = prev
		case have && t.Before(prev):
			clamped = true
			t = prev
		}
		if ok && !have {
			have = true
			for j := range i {
				times[j] = t
			}
		}
		times[i] = t
		if have {
			prev = t
		}
	}
	return times, clamped
}

// addGap appends path to gaps unless it is already there.
func addGap(gaps []string, path string) []string {
	for _, g := range gaps {
		if g == path {
			return gaps
		}
	}
	return append(gaps, path)
}

// invocations returns one workflow row per distinct mol= value among the
// position reports, in first-report order, the top-level molecule (the first
// molecule whose reports carry an empty parent token) and the gaps.
func invocations(evs []events.Event, origin string) ([]WorkflowRow, string, []string) {
	reports := reportsOf(evs)
	times, _ := eventTimes(evs)
	set := invocationSet{origin: origin, byMol: map[string]int{}, first: map[string]report{}, ended: map[string]bool{}}
	for _, r := range reports {
		set.add(r, times[r.index])
	}
	set.resolve(reports)
	return set.rows, set.top, set.gaps
}

// invocationSet accumulates the workflow rows of one run's position reports.
type invocationSet struct {
	origin string
	rows   []WorkflowRow
	gaps   []string
	top    string
	byMol  map[string]int
	first  map[string]report
	ended  map[string]bool
}

// add folds the report r, made at at, into its molecule's row, opening the
// row on the molecule's first report.
func (v *invocationSet) add(r report, at time.Time) {
	if r.mol == "" {
		v.gaps = addGap(v.gaps, GapStepsMolecule)
		return
	}
	i, seen := v.byMol[r.mol]
	if !seen {
		i = v.open(r, at)
	}
	row := &v.rows[i]
	if r.isEnd() && r.workflow == row.Workflow {
		v.ended[r.mol] = true
		row.EndedAt, row.Outcome = at, r.outcome
		return
	}
	if !v.ended[r.mol] {
		row.EndedAt = at
	}
}

// open appends the row of the molecule first reported by r at at and
// returns its index.
func (v *invocationSet) open(r report, at time.Time) int {
	i := len(v.rows)
	v.byMol[r.mol] = i
	v.first[r.mol] = r
	v.rows = append(v.rows, WorkflowRow{
		Molecule:   r.mol,
		Workflow:   r.workflow,
		ParentStep: r.parent,
		StartedAt:  at,
		EndedAt:    at,
		Origin:     v.origin,
	})
	if r.parent == "" && v.top == "" {
		v.top = r.mol
	}
	return i
}

// resolve records each row's missing outcome gap and resolves its parent
// molecule from reports.
func (v *invocationSet) resolve(reports []report) {
	for i := range v.rows {
		row := &v.rows[i]
		if !v.ended[row.Molecule] || row.Outcome == "" {
			v.gaps = addGap(v.gaps, GapWorkflowsOutcome)
		}
		if row.ParentStep == "" {
			empty := ""
			row.ParentMolecule = &empty
			continue
		}
		if mol, ok := parentMolecule(reports, v.first[row.Molecule]); ok {
			row.ParentMolecule = &mol
		} else {
			v.gaps = addGap(v.gaps, GapWorkflowsParentMolecule)
		}
	}
}

// parentMolecule resolves the molecule of the step that invoked child's
// molecule: the mol= of a report of another molecule whose step= token equals
// child's parent token, preferring the latest such report at or before child,
// else the first one after it.
func parentMolecule(reports []report, child report) (string, bool) {
	found, after := "", ""
	for _, r := range reports {
		if r.mol == "" || r.mol == child.mol || r.stepTok != child.parent {
			continue
		}
		if r.index <= child.index {
			found = r.mol
		} else if after == "" {
			after = r.mol
		}
	}
	if found == "" {
		found = after
	}
	return found, found != ""
}

// countEvents counts the run's lifecycle events. respawns, stalls, lost and
// revives are scheduler-only events: for a manual run they are null with
// their gaps. subagent_spawns and review_rounds are left null without a gap;
// the caller derives them from sources this stage does not read.
func countEvents(evs []events.Event, origin string) (Counts, []string) {
	n := map[string]int64{}
	for _, e := range evs {
		n[e.Event]++
	}
	count := func(name string) *int64 {
		v := n[name]
		return &v
	}
	c := Counts{
		Spawns:    count(events.RunSpawned),
		Questions: count(events.InputRequested),
	}
	if origin == OriginManual {
		return c, []string{GapCountRespawns, GapCountStalls, GapCountLost, GapCountRevives}
	}
	c.Respawns = count(events.RunRespawned)
	c.Stalls = count(events.RunStalled)
	c.Lost = count(events.RunLost)
	c.Revives = count(events.RunRevived)
	return c, nil
}

// topWorkflow is the workflow prefix of the top-level molecule's first report,
// or "" when top is empty or has no report.
func topWorkflow(evs []events.Event, top string) string {
	if top == "" {
		return ""
	}
	for _, r := range reportsOf(evs) {
		if r.mol == top {
			return r.workflow
		}
	}
	return ""
}

// deriveWorkflow returns the record workflow and its gap ("" for none). A
// scheduler run (one carrying run.claimed) is research or deploy when its
// claim's workflow key says so, deploy when its top-level invocation is a
// deploy workflow, and build otherwise. A manual run takes its top-level
// workflow; an unrecognized or missing one is recorded as build with the gap
// workflow, the schema having no unknown workflow.
func deriveWorkflow(evs []events.Event, top string) (string, string) {
	topWF := topWorkflow(evs, top)
	for _, e := range evs {
		if e.Event != events.RunClaimed {
			continue
		}
		switch wf, _ := e.Data[events.RunClaimedWorkflowKey].(string); wf {
		case events.WorkflowResearch:
			return WorkflowResearch, ""
		case events.WorkflowDeploy:
			return WorkflowDeploy, ""
		}
		if topWF == reportDeploy {
			return WorkflowDeploy, ""
		}
		return WorkflowBuild, ""
	}
	switch topWF {
	case reportResearch:
		return WorkflowResearch, ""
	case reportDeploy:
		return WorkflowDeploy, ""
	case reportBuild, reportBuildDirect:
		return WorkflowBuild, ""
	}
	return WorkflowBuild, GapWorkflow
}

// deriveLane returns the Build lane and its gap ("" for none); a non-build
// workflow has the empty lane. Any build-direct report makes the lane direct.
// Otherwise the lane is the lane= token of any report of the top-level Build
// invocation (a build report of molecule top without an arm= token), the
// build.merge entry report included; conflicting values keep the last. No
// such token gives unknown with the gap lane.
func deriveLane(evs []events.Event, workflow, top string) (string, string) {
	if workflow != WorkflowBuild {
		return LaneNone, ""
	}
	reports := reportsOf(evs)
	for _, r := range reports {
		if r.workflow == reportBuildDirect {
			return LaneDirect, ""
		}
	}
	lane := lastBuildLane(reports, top)
	if lane == "" {
		return LaneUnknown, GapLane
	}
	return lane, ""
}

func lastBuildLane(reports []report, top string) string {
	lane := ""
	for _, r := range reports {
		if top == "" || r.workflow != reportBuild || r.mol != top || r.hasArm {
			continue
		}
		switch r.lane {
		case LaneDirect, LaneSingle, LaneMulti:
			lane = r.lane
		}
	}
	return lane
}
