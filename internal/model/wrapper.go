// Wrapper identity, and the one payload rich enough to need its own builder:
// the worker-exit, current-wrapper and pull-request builders.
//
// The first two are why an exit in this journal is attributed to a PROCESS
// rather than to a position in the file.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import "github.com/tehomio/lotan/internal/events"

// workerExit reports whether this record is an exit the run's own wrapper
// wrote.
//
// Two independent questions, and an exit has to answer both before it culls a
// pane and moves a bead in `bd`: WHO wrote it (here) and WHICH WRAPPER it came
// from (fromCurrentWrapper).
//
// The actor test is cheap and narrow, AND IT IS NOT A CLAIM THAT THE JOURNAL IS
// UNFORGEABLE — the spawn token is not a secret, and anything that can append
// to the journal at all can stamp `worker`. What it does close is the ACTOR
// CONFUSION: a scheduler- or human-actored worker.finished — a hand-written
// line, a replayed record, a future scheduler-side write that reuses the name —
// no longer reads as a pane's death.
//
// STRICT EQUALITY, matching the LastWorkerEventTS clock in apply's preamble: an
// unstamped actor is not read as a worker's, because the direction that errs
// safely here is the one that leaves the run alone.
func workerExit(record events.Event, state RunState, wrappers map[string]string) bool {
	if record.Actor != events.ActorWorker {
		return false
	}
	return fromCurrentWrapper(record.NormalizedData(), state, wrappers)
}

// fromCurrentWrapper reports whether this exit was written by the wrapper the
// run's pane is running NOW.
//
// An exit is the one worker report that must never be attributed to the wrong
// process: it is what RunState.WorkerExited reads, and acting on it culls a pane
// and hands a bead back. A wrapper outlives the pane it was dragged out of, so
// "the newest exit in this journal" is not the same question as "this pane's
// wrapper exited".
//
// Two facts are gated on this, and they are the two a stale wrapper would make
// actively harmful: THE EXIT, and THE PID on worker.started — the pid this run
// would hand a terminate call, which has to be the wrapper the pane is running
// now and not one it replaced. Everything else a stale wrapper writes is
// ungated, worker.started's own liveness clocks included, along with
// phase/pr/completed: those only mean "something really did write", which is
// honest and errs toward leaving a run alone.
//
// A NAMED RUN ANSWERS BY EQUALITY: the wrapper it holds is the only one whose
// exit is its own.
//
// AN UNNAMED RUN — empty token — is one whose wrapper this journal cannot
// identify: a pre-stamp journal, or a pane adopted having never been launched
// from here. EMPTY IS STILL NOT A WILDCARD. It accepts any exit EXCEPT one
// carrying a token this journal MINTED, because a token we minted and are no
// longer wearing belongs to a wrapper we replaced, and that is precisely the
// process whose exit must not cull the pane that replaced it.
//
// THIS DIRECTION MUST NOT BE FLIPPED for safety's sake: refusing an unnamed
// run's exits outright would strand it — pane culled by nobody, bead claimed
// forever — which is the failure the dead-worker phase exists to end, and a
// strictly worse outcome than the one it is guarding against.
//
// A pre-stamp journal mints nothing, so it has "" and an empty
// wrapper table, and replays byte for byte as it always did.
func fromCurrentWrapper(data map[string]any, state RunState, wrappers map[string]string) bool {
	stamp := stringField(data, "spawn", "")
	if state.SpawnToken != "" {
		return stamp == state.SpawnToken
	}
	// `stamp not in wrappers.values()` — membership by VALUE, not by key: the
	// question is whether this journal ever minted that token for any pane, not
	// whether the run's current pane wears it.
	for _, minted := range wrappers {
		if minted == stamp {
			return false
		}
	}
	return true
}

// pullRequestFrom builds the pull request a run.pr_state event describes, on top
// of whatever the run already knew.
//
// Every field keeps the previous value when the payload does not carry it, which
// is why the base is the previous PR rather than a fresh one: a state refresh
// that only learned the CI result must not blank the url and the head sha.
//
// TWO FIELDS HAVE NON-OBVIOUS RULES:
//
//   - NUMBER FALLS BACK ON ZERO AS WELL AS ON ABSENCE: a payload of
//     `{"number": 0}` keeps the number the run already had. This is the
//     OPPOSITE of worker.pr, which accepts 0 — there the number is the whole of
//     what the event says, while here it is one field of a refresh that may
//     have been rendered by something with no number to hand.
//   - IsDraft is true only for a JSON bool true; any other present shape is
//     false; an absent key keeps the base.
func pullRequestFrom(data map[string]any, previous *PullRequest) PullRequest {
	base := NewPullRequest(0)
	if previous != nil {
		base = *previous
	}

	number := base.Number
	if reported := integerField(data, "number", &base.Number); reported != nil && *reported != 0 {
		number = *reported
	}

	isDraft := base.IsDraft
	if raw, present := data["is_draft"]; present {
		isDraft = journalBool(raw)
	}

	// The quality keys keep the previous value when absent, like every other
	// field: the scheduler always journals the two counts and copies the proven
	// first-push facts forward, so a legacy journal that never carried them
	// folds to zero.
	foreignCommits := *integerField(data, events.RunPRStateForeignCommitsKey, &base.ForeignCommits)
	changesRequested := *integerField(data, events.RunPRStateChangesRequestedKey, &base.ChangesRequested)

	// CreatedAt and Commits are poll-only and never journaled, so they are
	// carried from the base untouched.
	return PullRequest{
		CreatedAt:        base.CreatedAt,
		Commits:          base.Commits,
		FirstHeadSHA:     stringField(data, events.RunPRStateFirstHeadSHAKey, base.FirstHeadSHA),
		FirstPushCI:      enumField(data[events.RunPRStateFirstPushCIKey], ciStates, base.FirstPushCI),
		ForeignCommits:   foreignCommits,
		ChangesRequested: changesRequested,
		MergeSHA:         stringField(data, events.RunPRStateMergeSHAKey, base.MergeSHA),
		Number:           number,
		URL:              stringField(data, "url", base.URL),
		State:            enumField(data["state"], prStates, base.State),
		CI:               enumField(data["ci"], ciStates, base.CI),
		HeadSHA:          stringField(data, "head_sha", base.HeadSHA),
		ReviewDecision:   stringField(data, "review_decision", base.ReviewDecision),
		IsDraft:          isDraft,
	}
}
