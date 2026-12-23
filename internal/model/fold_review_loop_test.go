package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// @spec-ref: openspec/specs/lotan/journal/spec.md#PR review feedback loop events
func TestReviewLoopEventsFoldCursorRoundsAndPendingQuestion(t *testing.T) {
	claimed := evt(events.RunClaimed, d{"bead": "tevel-a1"})
	seen := func(cursor, question string) events.Event {
		data := d{events.RunPRFeedbackCursorKey: cursor}
		if question != "" {
			data[events.RunPRFeedbackQuestionKey] = question
		}
		return evt(events.RunPRFeedbackSeen, data)
	}
	dispatched := func(cursor string) events.Event {
		return evt(events.RunPRFeedbackDispatched, d{events.RunPRFeedbackCursorKey: cursor})
	}

	state := Replay("tevel-a1", []events.Event{
		claimed, dispatched("2026-07-28T10:00:00Z"), dispatched("2026-07-28T11:00:00Z"),
	})
	if state.ReviewLoopRounds != 2 || state.ReviewFeedbackCursor != "2026-07-28T11:00:00Z" {
		t.Errorf("rounds = %d, cursor = %q; want 2 and the latest cursor", state.ReviewLoopRounds, state.ReviewFeedbackCursor)
	}

	state = Replay("tevel-a1", []events.Event{claimed, seen("2026-07-28T10:00:00Z", "q1")})
	if state.ReviewQuestionID != "q1" || state.ReviewLoopRounds != 0 || state.ReviewFeedbackCursor != "2026-07-28T10:00:00Z" {
		t.Errorf("seen folded %+v; want question q1, no round, the cursor", state)
	}
	state = Replay("tevel-a1", []events.Event{claimed, seen("2026-07-28T10:00:00Z", "q1"), dispatched("2026-07-28T10:00:00Z")})
	if state.ReviewQuestionID != "" || state.ReviewLoopRounds != 1 {
		t.Errorf("dispatch after a question folded question %q rounds %d; want settled and 1", state.ReviewQuestionID, state.ReviewLoopRounds)
	}
	state = Replay("tevel-a1", []events.Event{claimed, seen("2026-07-28T10:00:00Z", "q1"), seen("2026-07-28T10:00:00Z", "")})
	if state.ReviewQuestionID != "" || state.ReviewLoopRounds != 0 {
		t.Errorf("an ignored question folded question %q rounds %d; want settled and 0", state.ReviewQuestionID, state.ReviewLoopRounds)
	}
}
