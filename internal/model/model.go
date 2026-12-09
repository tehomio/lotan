// Package model is run state, folded out of a journal.
//
// The lifecycle the scheduler drives, per bead:
//
//	QUEUED -> CLAIMED -> RUNNING -> (pr opens) -> (CI green) -> (merged)
//	       -> REAPED -> ARCHIVED
//
// LOST is not a stage but a fact about the pane: the run is still live, its
// pane is not. NEEDS INPUT is likewise orthogonal — a run can want a human at
// any stage, and that is what decorates the pane and both tab names. BLOCKED
// is the third such fact: another bead has to land first, so the run holds a
// pane and a claim while having nothing it may legally do next. EXHAUSTED is
// the fourth: the agent gave up short of its goal — a bounded loop ran out of
// rounds — and unlike a block, no bead landing and no answer will ever clear
// it. STALLED is the fifth, and different in kind from the other four: each of
// those is something a party REPORTED, with a reason attached. A stall is the
// one fact nobody reports — the scheduler works it out for itself, from
// outside the pane, precisely because the agent it describes has, by
// definition, stopped running and so cannot say anything about its own
// condition.
//
// SchedulerHealth is deliberately NOT a sixth member of that family. All five
// facts above are about a RUN: the four that describe a live pane each become
// a pane marker and a tab marker at retitle, and LOST is the one whose whole
// content is that there is no pane left to decorate. A failing tick is not a
// fact about a run at all — it is the phase machinery itself throwing, before
// any run-shaped work happens. It is folded instead out of the never-archived
// "_scheduler" run, alongside the ignored beads, the scheduler's own
// questions, the per-bead attempt tallies and the focus drains. See SchedulerHealth and
// Board.SchedulerHealth for how it reaches the board.
//
// NOTHING HERE DOES I/O. The fold takes events and returns state, so the whole
// state machine is testable without zellij, git or `bd`.
//
// Go's identifiers are idiomatic
// CamelCase; the fidelity that matters is behaviour and wire format, not
// spelling.
package model

// Lifecycle is where a run is in the scheduler's own progression.
//
// The zero value is the empty string, which is NOT LifecycleQueued. Build a run through NewRunState rather than a bare
// RunState{}.
type Lifecycle string

// The six lifecycles and their wire values.
const (
	LifecycleQueued   Lifecycle = "queued"
	LifecycleClaimed  Lifecycle = "claimed"
	LifecycleRunning  Lifecycle = "running"
	LifecycleReaped   Lifecycle = "reaped"
	LifecycleArchived Lifecycle = "archived"
	LifecycleReleased Lifecycle = "released"
)

// CiState is what the checks on a run's pull request last said.
//
// The zero value is the empty string, which is NOT CiUnknown — see
// NewPullRequest.
type CiState string

// The four CI states and their wire values.
const (
	CiUnknown CiState = "unknown"
	CiPending CiState = "pending"
	CiSuccess CiState = "success"
	CiFailure CiState = "failure"
)

// PrState is a pull request's own state.
//
// The zero value is the empty string, which is NOT PrOpen — see
// NewPullRequest.
type PrState string

// The three pull-request states and their wire values.
const (
	PrOpen   PrState = "open"
	PrMerged PrState = "merged"
	PrClosed PrState = "closed"
)

// activeLifecycles holds the lifecycles that still occupy a pane slot, and
// terminalLifecycles those past which a run is over and nothing about it is
// actionable.
//
// Both are sets, following events.workerEvents' idiom in this tree: an UNEXPORTED map behind an
// EXPORTED predicate, because an exported map would let any caller add or
// remove a membership the whole board's arithmetic depends on.
var (
	activeLifecycles = map[Lifecycle]struct{}{
		LifecycleClaimed: {},
		LifecycleRunning: {},
	}
	terminalLifecycles = map[Lifecycle]struct{}{
		LifecycleReaped:   {},
		LifecycleArchived: {},
		LifecycleReleased: {},
	}
)

// IsActiveLifecycle reports whether l still occupies a pane slot.
func IsActiveLifecycle(l Lifecycle) bool {
	_, ok := activeLifecycles[l]
	return ok
}

// IsTerminalLifecycle reports whether l is past the point where anything about
// the run is actionable: reaped, archived, or handed back.
func IsTerminalLifecycle(l Lifecycle) bool {
	_, ok := terminalLifecycles[l]
	return ok
}
