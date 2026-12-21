// The wording of a park: the reason, the stopped-at node, the resume clauses and the bd comment
// that tells a person what parked the run.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

// parkReason is why the run is parked: its exhaustion and/or its block, "; "-joined. Worker text is
// scrubbed with term.ScrubName: it lands in a bd comment and the tick report, where a newline
// could forge a line and an escape would reach a terminal.
func parkReason(run model.RunState) string {
	var parts []string
	if run.Exhausted {
		parts = append(parts, "exhausted: "+orUnnamed(run.ExhaustedReason))
	}
	if run.Blocked {
		if len(run.BlockedBy) > 0 {
			parts = append(parts, BlockedByPhrase(run.BlockedBy))
		} else {
			parts = append(parts, "blocked: "+orUnnamed(run.BlockedReason))
		}
	}
	return term.ScrubName(strings.Join(parts, "; "))
}

func orUnnamed(reason string) string {
	if reason == "" {
		return UnnamedReason
	}
	return reason
}

// parkNode is where the run stopped, scrubbed like parkReason.
func parkNode(run model.RunState) string {
	for _, v := range []string{run.ExhaustedNode, run.Phase} {
		if s := term.ScrubName(v); s != "" {
			return s
		}
	}
	return "(not reported)"
}

// isStrand reports whether the run is the dead-worker breaker's strand: blocked by the scheduler
// itself with no named blocker. An off-workflow block has that same shape but is not a strand
// ("Off-workflow Build run is parked when its pull request is first seen"): its remedy is a person
// clearing the block, never release, so neither the park comment nor the human gate calls it one.
// Nor is the block refreshBlockers derives from bd status=blocked (statusDerivedBlock): it
// retracts itself once the bead is workable in bd again, and release would archive a run that
// merely awaits that.
func isStrand(run model.RunState) bool {
	return run.Blocked && len(run.BlockedBy) == 0 && run.BlockedSource == events.ActorScheduler &&
		!run.OffWorkflowParked && !statusDerivedBlock(run)
}

// parkLeavesBeadAsIs reports whether the park must not claim the bead stays in_progress: the run
// was parked off-workflow (its pane may already have closed the bead in bd, unseen until the
// completion phase), or its pull request is merged, or its bead closed ("Off-workflow parked run is
// not accepted as done"). Nothing undoes the merge or reopens the bead.
func parkLeavesBeadAsIs(run model.RunState) bool {
	return run.OffWorkflowParked || run.Merged() || run.BeadClosed
}

// blockedResume is the resume clause for a blocked run. A named blocker clears itself (this clause applies only to
// an ungated park: a gated park with named blockers — exhausted and drainable included — takes
// gatedResume, which never says so); an
// unnamed block the scheduler itself recorded is the dead-worker breaker's strand, whose
// remedy is release (clearing it would respawn onto a bead that already died repeatedly);
// any other unnamed block is the agent's and is cleared with `blocked --clear`. The block derived
// from bd status=blocked is neither: clearing it would be re-derived at once, so the remedy is
// making the bead workable in bd, which the scheduler then notices and retracts.
func blockedResume(run model.RunState) string {
	switch {
	case statusDerivedBlock(run):
		return fmt.Sprintf("make the bead workable in bd (e.g. `bd update %s --status in_progress`) and the scheduler retracts the block",
			term.ScrubName(run.BeadID))
	case len(run.BlockedBy) > 0:
		return fmt.Sprintf("it unblocks by itself once %s close in bd", term.ScrubName(strings.Join(run.BlockedBy, ", ")))
	case isStrand(run):
		return fmt.Sprintf("fix the cause, then run `%s release --run %s` to hand the bead back",
			config.Program, run.RunID)
	}
	return fmt.Sprintf("run `%s blocked --run %s --clear`", config.Program, run.RunID)
}

// parkComment is the bd comment that tells a person what parked the run and how to resume it. A
// non-nil gate with named blockers swaps the blocked clause for gatedResume; gate.Action is never
// appended otherwise (its run-level form repeats this comment's own clauses).
func parkComment(run model.RunState, label string, gate *model.HumanGate) string {
	orNone := func(v string) string {
		if v == "" {
			return "(none)"
		}
		return v
	}
	var states, resume []string
	if run.Exhausted {
		states = append(states, "exhausted")
		resume = append(resume, exhaustedResume(run))
	}
	if run.Blocked {
		states = append(states, "blocked")
		if gate != nil && len(run.BlockedBy) > 0 {
			resume = append(resume, gatedResume(run, gate))
		} else {
			resume = append(resume, blockedResume(run))
		}
	}
	blockers := term.ScrubName(strings.Join(run.BlockedBy, ", "))
	if blockers == "" {
		blockers = "(none named)"
	}
	bead, tail, last := parkCommentTail(run, label)
	lines := []string{
		fmt.Sprintf("%s: parked run %s — its pane is closed to free the slot, unless it is the supervisor's home pane or outside this fleet's worker tabs. %s; branch %s and worktree %s are kept for review.",
			config.Program, run.RunID, bead, orNone(run.Branch), orNone(run.Worktree)),
		"state: " + strings.Join(states, ", "),
		"reason: " + parkReason(run),
		"stopped at: " + parkNode(run),
		"blockers: " + blockers,
		"resume: " + strings.Join(resume, "; ") + tail,
		last,
	}
	return strings.Join(lines, "\n")
}

// parkCommentTail describes what parking preserves and what happens to the run and label afterward.
func parkCommentTail(run model.RunState, label string) (bead, tail, last string) {
	// A dead-worker strand is resumed by release, which archives the run and hands the bead back
	// rather than reviving it; ending the episode that way removes the label parking added too.
	tail = ". The next tick that may revive (revive enabled, fleet not usage-halted) then respawns it into a fresh pane from the kept worktree."
	last = fmt.Sprintf("The %s label was already on this bead, so the scheduler will leave it in place.", ParkLabel)
	if label != "" {
		last = fmt.Sprintf("The %s label is removed when it resumes.", label)
	}
	bead = "The bead stays in_progress"
	switch {
	case isStrand(run):
		tail = "."
		last = fmt.Sprintf("The %s label was already on this bead, and release leaves it in place: selection skips the bead until a person removes the label.", ParkLabel)
		if label != "" {
			last = fmt.Sprintf("The %s label is removed when it is released (unless released with --keep-bead).", label)
		}
	case statusDerivedBlock(run) && !parkLeavesBeadAsIs(run):
		// bd already reports the bead blocked; the park changes nothing about its status.
		bead = "The bead keeps its current bd status (blocked)"
	case parkLeavesBeadAsIs(run):
		// True whether the pull request is open or merged and the bead open or closed: the run
		// is held, not counted as done, and nothing it did is undone.
		bead = "The bead is left as its pane left it (it may already be closed, and its pull request merged); nothing is undone, and it is not counted as done while it is parked"
		tail = ". Once cleared, a run whose bead is closed is reaped as done, and one whose pull request is still open is respawned into a fresh pane from the kept worktree by the next tick that may revive."
		if run.Merged() && !run.BeadClosed && run.Exhausted {
			tail = "."
		} else if run.Merged() && !run.BeadClosed && !run.OffWorkflowParked && run.Blocked {
			tail = ". A merged run is not automatically revived; close the goal bead in bd once resolved."
		}
		if label != "" {
			last = fmt.Sprintf("The %s label is removed when it resumes or is reaped.", label)
		}
	}
	return bead, tail, last
}

// gatedResume is the blocked resume clause of a gated run with named blockers: the gated blockers
// await a person, any other named blocker still has to close in bd. It never says a blocker
// unblocks by itself. The caller guarantees len(run.BlockedBy) > 0.
func gatedResume(run model.RunState, gate *model.HumanGate) string {
	var rest []string
	for _, id := range run.BlockedBy {
		if !slices.Contains(gate.Blockers, id) && !slices.Contains(rest, id) {
			rest = append(rest, id)
		}
	}
	var parts []string
	if len(gate.Blockers) > 0 {
		parts = append(parts, term.ScrubName(strings.Join(gate.Blockers, ", "))+" await a person: "+gate.Action)
	}
	if len(rest) > 0 {
		parts = append(parts, term.ScrubName(strings.Join(rest, ", "))+" must also close in bd")
	}
	return strings.Join(parts, "; ")
}
