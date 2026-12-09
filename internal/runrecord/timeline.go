// The record clock and the time-class partition: where a run's wall clock
// opens and closes, which worker is live when, how every instant between the
// two boundaries falls in exactly one time class, and how those seconds land
// on invocation-keyed step rows and their phase rollups.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"cmp"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// phaseShip is the only phase whose time can be ci_merge_wait.
const phaseShip = "ship"

// timelineInput holds the caller values the timeline needs beside the events.
// Asset is set for a backfill (Derived true): it returns the spawn-time asset
// hash for path from the latest run.spawned or run.revived before seq that
// carries asset_hashes.
type timelineInput struct {
	Phases  PhaseMap
	Origin  string
	Derived bool
	Asset   func(seq int64, path string) (sha string, ok bool)
}

// timelineResult is the clock, the time classes and the step and phase rows
// of one run.
type timelineResult struct {
	StartedAt   time.Time
	EndedAt     time.Time
	WallSeconds float64
	Time        TimeClasses
	TimeDetail  TimeDetail
	Steps       []StepRow
	Phases      []PhaseRow
	Gaps        []string
}

// class indexes the five time classes in contract order.
type class int

const (
	humanWait class = iota
	ciMergeWait
	schedulerOverhead
	agentActive
	unattributed
	classCount
)

// durations holds time per class.
type durations [classCount]time.Duration

// classes converts d to TimeClasses; agent_active is nil when agentNull.
func (d durations) classes(agentNull bool) TimeClasses {
	sec := func(c class) *float64 {
		v := d[c].Seconds()
		return &v
	}
	t := TimeClasses{
		HumanWait:         sec(humanWait),
		CIMergeWait:       sec(ciMergeWait),
		SchedulerOverhead: sec(schedulerOverhead),
		AgentActive:       sec(agentActive),
		Unattributed:      sec(unattributed),
	}
	if agentNull {
		t.AgentActive = nil
	}
	return t
}

// stepKey keys a step row.
type stepKey struct{ molecule, workflow, step, arm string }

// stepAcc accumulates one step row.
type stepAcc struct {
	phase  string
	rounds int64
	time   durations
}

// openStep is a step a report opened and no later report has closed.
type openStep struct {
	key     stepKey
	stepTok string
}

// clock returns the indexes of the events that open and close the run's clock
// and the gaps of a missing boundary.
func clock(evs []events.Event, origin string) (open, closeAt int, gaps []string) {
	if origin == OriginManual {
		return manualClock(evs)
	}
	return schedulerClock(evs)
}

// manualClock opens a manual run's clock at its first worker.started and
// closes it at its last worker.finished, falling back to the first and last
// events with their gaps.
func manualClock(evs []events.Event) (open, closeAt int, gaps []string) {
	open, closeAt = -1, -1
	for i, e := range evs {
		switch e.Event {
		case events.WorkerStarted:
			if open < 0 {
				open = i
			}
		case events.WorkerFinished:
			closeAt = i
		}
	}
	if open < 0 {
		open, gaps = 0, append(gaps, GapStartedAt)
	}
	if closeAt < open {
		closeAt, gaps = len(evs)-1, append(gaps, GapEndedAt)
	}
	return open, closeAt, gaps
}

// schedulerClock opens a scheduler run's clock at its run.claimed and closes
// it at the first terminal event after its last spawn, revive or worker
// start, falling back to the first and last events with their gaps.
func schedulerClock(evs []events.Event) (open, closeAt int, gaps []string) {
	open = slices.IndexFunc(evs, func(e events.Event) bool { return e.Event == events.RunClaimed })
	if open < 0 {
		open, gaps = 0, append(gaps, GapStartedAt)
	}
	closeAt = firstTerminal(evs, max(lastRestart(evs)+1, open))
	if closeAt < 0 {
		closeAt, gaps = len(evs)-1, append(gaps, GapEndedAt)
	}
	return open, closeAt, gaps
}

// lastRestart is the index of the last run.spawned, run.revived or
// worker.started, or -1.
func lastRestart(evs []events.Event) int {
	restart := -1
	for i, e := range evs {
		switch e.Event {
		case events.RunSpawned, events.RunRevived, events.WorkerStarted:
			restart = i
		}
	}
	return restart
}

// firstTerminal is the index of the first run.reaped, run.released or
// run.archived at or after from, or -1.
func firstTerminal(evs []events.Event, from int) int {
	for i := from; i < len(evs); i++ {
		switch evs[i].Event {
		case events.RunReaped, events.RunReleased, events.RunArchived:
			return i
		}
	}
	return -1
}

// workerSpans returns, per event index, +1 where a worker starts and -1 where
// one ends, for events up to closeAt; a worker still live at closeAt ends
// there. A worker ends at the worker.finished carrying its spawn token, else
// at the next worker.finished no other worker's token claims; a worker with
// neither stays live until the next run.lost, run.stalled, run.spawned,
// run.revived or run.respawned, or the close, with the gap time.worker_end.
func workerSpans(evs []events.Event, closeAt int) (delta []int, gaps []string) {
	delta = make([]int, closeAt+2)
	used := make([]bool, len(evs))
	tokens := map[string]bool{}
	for _, e := range evs[:closeAt+1] {
		if e.Event == events.WorkerStarted {
			if tok := spawnToken(e); tok != "" {
				tokens[tok] = true
			}
		}
	}
	for i, e := range evs[:closeAt+1] {
		if e.Event != events.WorkerStarted {
			continue
		}
		delta[i]++
		end, finish := matchFinish(evs, i, closeAt, used, tokens)
		if !finish {
			gaps = addGap(gaps, GapTimeWorkerEnd)
		}
		if end < 0 {
			end = closeAt + 1
		}
		delta[end]--
	}
	return delta, gaps
}

// matchFinish returns the index of the event ending the worker started at
// start, or -1 for no end at or before closeAt, and whether that end is a
// worker.finished, which it marks used.
func matchFinish(evs []events.Event, start, closeAt int, used []bool, tokens map[string]bool) (int, bool) {
	if j := matchToken(evs, start, closeAt, used); j >= 0 {
		return j, true
	}
	return matchFallback(evs, start, closeAt, used, tokens)
}

// matchToken returns the index of the first unused worker.finished after
// start, at or before closeAt, carrying the spawn token of the worker started
// at start, marking it used; or -1, also for a worker without a token.
func matchToken(evs []events.Event, start, closeAt int, used []bool) int {
	tok := spawnToken(evs[start])
	if tok == "" {
		return -1
	}
	for j := start + 1; j <= closeAt; j++ {
		if !used[j] && evs[j].Event == events.WorkerFinished && spawnToken(evs[j]) == tok {
			used[j] = true
			return j
		}
	}
	return -1
}

// matchFallback returns the index of the next unused worker.finished after
// start that no other worker's token claims, marking it used, with true; else
// of the next event that ends a worker without a finish, with false; else -1.
func matchFallback(evs []events.Event, start, closeAt int, used []bool, tokens map[string]bool) (int, bool) {
	for j := start + 1; j <= closeAt; j++ {
		switch evs[j].Event {
		case events.WorkerFinished:
			if other := spawnToken(evs[j]); !used[j] && (other == "" || !tokens[other]) {
				used[j] = true
				return j, true
			}
		case events.RunLost, events.RunStalled, events.RunSpawned, events.RunRevived, events.RunRespawned:
			return j, false
		}
	}
	return -1, false
}

// spawnToken is the spawn token an event carries, or "".
func spawnToken(e events.Event) string {
	tok, _ := e.Data["spawn"].(string)
	return tok
}

// hasHumanGate reports whether data carries a human_gate object.
func hasHumanGate(data map[string]any) bool {
	_, ok := data["human_gate"].(map[string]any)
	return ok
}

// listsBlockers reports whether data carries a non-empty blocked_by list.
func listsBlockers(data map[string]any) bool {
	switch v := data["blocked_by"].(type) {
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	}
	return false
}

// blockKind is the kind of the run's current block.
type blockKind int

const (
	notBlocked blockKind = iota
	humanBlock
	dependencyBlock
	otherBlock
)

// waitState is the journal state the classification reads at an instant.
type waitState struct {
	inputs     int // input.requested not yet answered
	humanPark  bool
	block      blockKind
	prOpen     bool
	ciWaiting  bool
	live       int
	started    bool // a worker has started
	laterStart bool // a worker.started follows, at or before the close
}

// classify returns the class of an instant in st during a step of the given
// phase, and whether it is dependency wait. noStartOverhead marks the time
// before any worker start as scheduler overhead.
func (st waitState) classify(phase string, noStartOverhead bool) (class, bool) {
	humanWaiting := st.humanWaiting()
	shipCIWait := st.shipCIWait(phase)
	idleOverhead := st.idleOverhead(noStartOverhead)
	switch {
	case humanWaiting:
		return humanWait, false
	case shipCIWait:
		return ciMergeWait, false
	case st.block == dependencyBlock:
		return schedulerOverhead, true
	case idleOverhead:
		return schedulerOverhead, false
	case st.live > 0:
		return agentActive, false
	}
	return unattributed, false
}

// humanWaiting reports an unanswered input, a human-gated park or a
// human-gated block.
func (st waitState) humanWaiting() bool {
	return st.inputs > 0 || st.humanPark || st.block == humanBlock
}

// shipCIWait reports an open PR waiting on CI or merge during a ship step.
func (st waitState) shipCIWait(phase string) bool {
	return phase == phaseShip && st.prOpen && st.ciWaiting
}

// idleOverhead reports no live worker while one is still to start, or, with
// noStartOverhead, before any worker has started.
func (st waitState) idleOverhead(noStartOverhead bool) bool {
	noWorkerYet := !st.started && noStartOverhead
	return st.live == 0 && (st.laterStart || noWorkerYet)
}

// apply folds the state-changing event e into st.
func (st *waitState) apply(e events.Event) {
	data := e.Data
	switch e.Event {
	case events.InputRequested:
		st.inputs++
	case events.InputAnswered:
		st.inputs = max(st.inputs-1, 0)
	case events.RunParked:
		st.humanPark = hasHumanGate(data)
	case events.RunUnparked:
		st.humanPark = false
	case events.RunBlocked:
		st.applyBlock(data)
	case events.RunUnblocked:
		st.block = notBlocked
	case events.RunPRState:
		st.applyPRState(data)
	case events.WorkerStarted:
		st.started = true
	}
}

// applyBlock folds a run.blocked carrying data into st.
func (st *waitState) applyBlock(data map[string]any) {
	switch {
	case hasHumanGate(data):
		st.block = humanBlock
	case listsBlockers(data):
		st.block = dependencyBlock
	default:
		st.block = otherBlock
	}
}

// applyPRState folds a run.pr_state carrying data into st.
func (st *waitState) applyPRState(data map[string]any) {
	state, _ := data["state"].(string)
	ci, _ := data["ci"].(string)
	st.prOpen = state == string(model.PrOpen)
	st.ciWaiting = ci == string(model.CiPending) || ci == string(model.CiSuccess)
}

// stepTracker opens and closes step rows from position reports.
type stepTracker struct {
	in      timelineInput
	rows    map[stepKey]*stepAcc
	open    []openStep
	parents map[string]string // molecule -> its parent= token
	current *stepKey
	last    *report
	gaps    []string
}

// phaseOf resolves the phase of r, with its gap.
func (s *stepTracker) phaseOf(r report) string {
	d, ok := s.in.Phases.Resolve(r.phase)
	if !ok {
		s.gaps = addGap(s.gaps, GapStepsPhase)
		return PhaseUnknown
	}
	if s.in.Derived {
		if s.in.Asset == nil {
			s.gaps = addGap(s.gaps, GapStepsPhaseUnverified)
			return PhaseUnknown
		}
		if sha, ok := s.in.Asset(r.seq, d.Path); !ok || sha != d.SHA256 {
			s.gaps = addGap(s.gaps, GapStepsPhaseUnverified)
			return PhaseUnknown
		}
	}
	return d.Phase
}

// report folds one position report.
func (s *stepTracker) report(r report) {
	prev := s.last
	s.last = &r
	if prev != nil && prev.phase == r.phase && prev.stepTok == r.stepTok && prev.arm == r.arm {
		return
	}
	if _, seen := s.parents[r.mol]; !seen && r.mol != "" {
		s.parents[r.mol] = r.parent
	}
	if r.isEnd() {
		s.end(r)
		return
	}
	key := stepKey{molecule: r.mol, workflow: r.workflow, step: r.step, arm: r.arm}
	phase := s.phaseOf(r)
	acc, ok := s.rows[key]
	if !ok {
		acc = &stepAcc{phase: phase}
		s.rows[key] = acc
	} else if phase == PhaseUnknown {
		acc.phase = PhaseUnknown
	}
	acc.rounds++
	s.open = slices.DeleteFunc(s.open, func(o openStep) bool {
		return o.key.molecule == r.mol && o.key.arm == r.arm
	})
	s.open = append(s.open, openStep{key: key, stepTok: r.stepTok})
	s.current = &key
}

// end folds an end report: it closes the open step of its molecule and arm,
// or every open step of its molecule without an arm; when that closed the
// current step, the invoking step becomes current if still open. A mol-less
// end report closes nothing.
func (s *stepTracker) end(r report) {
	if r.mol == "" || !s.closeOpen(r) {
		return
	}
	s.current = s.invokingStep(s.parents[r.mol], r.mol)
}

// closeOpen closes the open steps the end report r closes and reports whether
// one of them was the current step.
func (s *stepTracker) closeOpen(r report) bool {
	closedCurrent := false
	s.open = slices.DeleteFunc(s.open, func(o openStep) bool {
		if o.key.molecule != r.mol || (r.hasArm && o.key.arm != r.arm) {
			return false
		}
		if s.current != nil && *s.current == o.key {
			closedCurrent = true
		}
		return true
	})
	return closedCurrent
}

// invokingStep is the latest open step of a molecule other than mol whose
// step token is parent, or nil, also for an empty parent.
func (s *stepTracker) invokingStep(parent, mol string) *stepKey {
	if parent == "" {
		return nil
	}
	for i := len(s.open) - 1; i >= 0; i-- {
		if o := s.open[i]; o.stepTok == parent && o.key.molecule != mol {
			key := o.key
			return &key
		}
	}
	return nil
}

// currentPhase is the phase of the current step, or "".
func (s *stepTracker) currentPhase() string {
	if s.current == nil {
		return ""
	}
	return s.rows[*s.current].phase
}

// timeline folds the run's events, sorted by seq, into its clock, time
// classes, step rows and phase rows. Every instant of [open, close] falls in
// exactly one class by precedence human_wait, ci_merge_wait,
// scheduler_overhead, agent_active, unattributed, so the classes sum to wall
// seconds exactly; dependency-block seconds are also summed into
// time_detail.dependency_wait.
func timeline(evs []events.Event, in timelineInput) timelineResult {
	var res timelineResult
	if len(evs) == 0 {
		res.Gaps = []string{GapStartedAt, GapEndedAt}
		res.Time = durations{}.classes(false)
		return res
	}
	cs := setupClock(evs, in.Origin)
	tracker := &stepTracker{in: in, rows: map[stepKey]*stepAcc{}, parents: map[string]string{}}
	var (
		acc classAcc
		st  waitState
	)
	for i := 0; i <= cs.closeAt; i++ {
		e := evs[i]
		st.apply(e)
		st.live += cs.delta[i]
		st.laterStart = i < cs.lastStart
		if r, ok := parseReport(i, e); ok {
			tracker.report(r)
		}
		if i >= cs.open && i < cs.closeAt {
			acc.add(tracker, st, cs.times[i+1].Sub(cs.times[i]), in.Origin != OriginManual)
		}
	}
	gaps := cs.gaps
	for _, g := range tracker.gaps {
		gaps = addGap(gaps, g)
	}

	res.StartedAt, res.EndedAt = cs.times[cs.open], cs.times[cs.closeAt]
	res.WallSeconds = cs.times[cs.closeAt].Sub(cs.times[cs.open]).Seconds()
	res.Time = acc.total.classes(cs.agentNull)
	res.TimeDetail = TimeDetail{DependencyWait: acc.dep.Seconds()}
	res.Steps, res.Phases = stepRows(tracker.rows, cs.agentNull)
	res.Gaps = gaps
	return res
}

// clockSetup is what the timeline fold needs before it walks the events: the
// event times, the clock boundaries, the worker spans, the last worker start
// at or before the close, whether agent_active is null, and the gaps so far.
type clockSetup struct {
	times     []time.Time
	open      int
	closeAt   int
	delta     []int
	lastStart int
	agentNull bool
	gaps      []string
}

// setupClock computes the clock setup of the non-empty events evs.
func setupClock(evs []events.Event, origin string) clockSetup {
	var cs clockSetup
	var clamped bool
	cs.times, clamped = eventTimes(evs)
	cs.open, cs.closeAt, cs.gaps = clock(evs, origin)
	if clamped {
		cs.gaps = addGap(cs.gaps, GapTime)
	}
	delta, workerGaps := workerSpans(evs, cs.closeAt)
	cs.delta = delta
	for _, g := range workerGaps {
		cs.gaps = addGap(cs.gaps, g)
	}
	hasWorker := slices.ContainsFunc(evs, func(e events.Event) bool { return e.Event == events.WorkerStarted })
	cs.agentNull = origin == OriginManual && !hasWorker
	if cs.agentNull {
		cs.gaps = addGap(cs.gaps, GapTimeAgentActive)
	}
	cs.lastStart = lastWorkerStart(evs[:cs.closeAt+1])
	return cs
}

// lastWorkerStart is the index of the last worker.started in evs, or -1.
func lastWorkerStart(evs []events.Event) int {
	last := -1
	for i, e := range evs {
		if e.Event == events.WorkerStarted {
			last = i
		}
	}
	return last
}

// classAcc accumulates the run's class time and dependency wait.
type classAcc struct {
	total durations
	dep   time.Duration
}

// add classifies an interval of length d in st and adds it to the run's
// classes and to the tracker's current step row. A non-positive d adds
// nothing.
func (a *classAcc) add(tracker *stepTracker, st waitState, d time.Duration, noStartOverhead bool) {
	if d <= 0 {
		return
	}
	c, isDep := st.classify(tracker.currentPhase(), noStartOverhead)
	a.total[c] += d
	if isDep {
		a.dep += d
	}
	if tracker.current != nil {
		tracker.rows[*tracker.current].time[c] += d
	}
}

// stepRows renders the accumulated step rows and rolls them up per workflow
// and phase, both sorted by key.
func stepRows(rows map[stepKey]*stepAcc, agentNull bool) ([]StepRow, []PhaseRow) {
	type phaseKey struct{ workflow, phase string }
	steps := make([]StepRow, 0, len(rows))
	rollup := map[phaseKey]*stepAcc{}
	for k, acc := range rows {
		steps = append(steps, StepRow{
			Molecule: k.molecule, Workflow: k.workflow, Step: k.step, Arm: k.arm,
			Phase: acc.phase, Rounds: acc.rounds, Time: acc.time.classes(agentNull),
		})
		pk := phaseKey{k.workflow, acc.phase}
		p, ok := rollup[pk]
		if !ok {
			p = &stepAcc{phase: acc.phase}
			rollup[pk] = p
		}
		p.rounds += acc.rounds
		for c := range classCount {
			p.time[c] += acc.time[c]
		}
	}
	slices.SortFunc(steps, func(a, b StepRow) int {
		return cmp.Or(cmp.Compare(a.Molecule, b.Molecule), cmp.Compare(a.Workflow, b.Workflow),
			cmp.Compare(a.Step, b.Step), cmp.Compare(a.Arm, b.Arm))
	})
	phases := make([]PhaseRow, 0, len(rollup))
	for k, p := range rollup {
		phases = append(phases, PhaseRow{Workflow: k.workflow, Phase: k.phase, Rounds: p.rounds, Time: p.time.classes(agentNull)})
	}
	slices.SortFunc(phases, func(a, b PhaseRow) int {
		return cmp.Or(cmp.Compare(a.Workflow, b.Workflow), cmp.Compare(a.Phase, b.Phase))
	})
	return steps, phases
}
