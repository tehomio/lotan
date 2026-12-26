// The reporting half of the wrapper: what an agent running INSIDE a worker
// pane calls, through the LOTAN_* environment worker.go exports, to
// tell the scheduler something about itself — a phase, a PR, a question, a
// block, giving up, a molecule it poured. worker.go journals the pane's own
// lifetime (worker.started/worker.finished); this file is everything the
// agent inside that pane can say on top of it.
//
// No package doc comment here — that belongs to worker.go, which merged first.

package worker

import (
	"context"
	"os"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

// AnswerPollSeconds is how often WaitForAnswer re-checks the journal when a
// caller passes poll = 0.
const AnswerPollSeconds = 2.0

// NewQuestionID mints a fresh identifier for one Ask call.
//
// A question id has the exact same shape as NewSpawnToken's four bytes of
// crypto/rand rendered as lower hex — so this delegates to NewSpawnToken
// directly rather than opening a second crypto/rand call site for what is,
// byte for byte, the same generation. The two names exist
// because a question id and a spawn token are different CONCEPTS (one
// identifies a question, the other a wrapper process) even though nothing
// distinguishes how either is minted.
func NewQuestionID() string {
	return NewSpawnToken()
}

// appendReport writes one report event and returns the error rather than
// swallowing it. Unlike worker.go's own appendEvent — whose caller, Run, has
// no error return to hand a journal failure to — every function in this file
// DOES have one, so a journal append failure propagates straight out.
func appendReport(journalFile, runID, actor, event string, data map[string]any, clock func() time.Time) error {
	_, err := journal.Append(journalFile, journal.Entry{
		Run:   runID,
		Actor: actor,
		Event: event,
		Data:  data,
	}, clock)
	return err
}

// Ask records a request for human input and returns its question id.
//
// actor defaults to events.ActorWorker when "".
func Ask(journalFile, runID, question, actor string, options []string, clock func() time.Time) (string, error) {
	return ask(journalFile, runID, question, actor, options, false, clock)
}

// AskAdminOnly is Ask for a question only an admin may answer: the request
// carries events.InputRequestedAdminOnlyKey, the hub refuses a non-admin
// answer to it, and FindAnswer skips one.
func AskAdminOnly(journalFile, runID, question, actor string, options []string, clock func() time.Time) (string, error) {
	return ask(journalFile, runID, question, actor, options, true, clock)
}

func ask(journalFile, runID, question, actor string, options []string, adminOnly bool, clock func() time.Time) (string, error) {
	if actor == "" {
		actor = events.ActorWorker
	}
	questionID := NewQuestionID()
	// Copied into a non-nil slice even when options is nil or empty: a nil Go
	// slice would marshal as JSON null where the journal wants [].
	opts := make([]string, len(options))
	copy(opts, options)
	data := map[string]any{
		"question_id": questionID,
		"question":    question,
		"options":     opts,
	}
	if adminOnly {
		data[events.InputRequestedAdminOnlyKey] = true
	}
	err := appendReport(journalFile, runID, actor, events.InputRequested, data, clock)
	return questionID, err
}

// Answer records that questionID was answered with text.
//
// actor defaults to events.ActorHuman when "".
func Answer(journalFile, runID, questionID, text, actor string, clock func() time.Time) error {
	return AnswerBy(journalFile, runID, questionID, text, actor, "", "", clock)
}

// AnswerBy is Answer naming who answered through the hub: answeredBy (the hub
// actor name) and role (admin, supervisor, operator or viewer) are written as
// the events.InputAnsweredByKey and events.InputAnsweredRoleKey data keys, each
// omitted when "".
func AnswerBy(journalFile, runID, questionID, text, actor, answeredBy, role string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorHuman
	}
	data := map[string]any{
		"question_id": questionID,
		"answer":      text,
	}
	if answeredBy != "" {
		data[events.InputAnsweredByKey] = answeredBy
	}
	if role != "" {
		data[events.InputAnsweredRoleKey] = role
	}
	return appendReport(journalFile, runID, actor, events.InputAnswered, data, clock)
}

// FindAnswer returns the FIRST recorded answer to questionID, and whether one
// was found at all. Once questionID was asked admin-only, an answer whose
// role is not admin (events.AdminAnswerRole) is skipped, so a journal line
// written past the hub cannot release an admin gate.
//
// The (string, bool) pair separates "no answer" (found=false) from a
// found-but-empty answer ("", true) is NOT the same state — a
// caller that collapsed the two would treat an explicit empty answer as no
// answer at all.
func FindAnswer(journalFile, questionID string) (string, bool, error) {
	var answer string
	found, adminOnly := false, false
	err := journal.IterEvents(journalFile, func(record events.Event) bool {
		if record.Event != events.InputAnswered && record.Event != events.InputRequested {
			return true
		}
		// A non-string question_id never matches: the type assertion fails.
		id, ok := record.Data["question_id"].(string)
		if !ok || id != questionID {
			return true
		}
		if record.Event == events.InputRequested {
			// Sticky: a later re-request never lifts the admin gate.
			adminOnly = adminOnly || record.Data[events.InputRequestedAdminOnlyKey] == true
			return true
		}
		if role, _ := record.Data[events.InputAnsweredRoleKey].(string); adminOnly && !events.AdminAnswerRole(role) {
			return true
		}
		// An absent, null or non-string answer reads as "".
		answer, _ = record.Data["answer"].(string)
		found = true
		return false
	})
	if err != nil {
		return "", false, err
	}
	return answer, found, nil
}

// monotonicStart anchors the default monotonic clock WaitForAnswer uses when
// its caller passes nil. Only ever compared against later reads of the same
// clock, so the epoch it starts from carries no meaning of its own.
var monotonicStart = time.Now()

// defaultMonotonic is WaitForAnswer's monotonic seam when its caller passes
// nil: an always-increasing Duration since this process started.
func defaultMonotonic() time.Duration { return time.Since(monotonicStart) }

// WaitForAnswer blocks until questionID is answered, or until timeout
// elapses.
//
// Polling a file rather than holding a socket is the point: the answer can
// arrive from a different process, on a later scheduler, after a reboot.
//
// nil timeout means wait forever. poll = 0 means
// AnswerPollSeconds. nil sleep means time.Sleep; nil monotonic means a
// monotonic clock. The deadline is computed ONCE, before the loop, as
// monotonic() + *timeout — not recomputed on every iteration, which would
// let the wait drift past its stated timeout under a slow poll.
func WaitForAnswer(
	journalFile, questionID string,
	timeout *time.Duration,
	poll time.Duration,
	sleep func(time.Duration),
	monotonic func() time.Duration,
) (string, bool, error) {
	if poll == 0 {
		poll = time.Duration(float64(time.Second) * AnswerPollSeconds)
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	if monotonic == nil {
		monotonic = defaultMonotonic
	}

	var deadline time.Duration
	hasDeadline := timeout != nil
	if hasDeadline {
		deadline = monotonic() + *timeout
	}

	for {
		answer, found, err := FindAnswer(journalFile, questionID)
		if err != nil {
			return "", false, err
		}
		if found {
			return answer, true, nil
		}
		if hasDeadline && monotonic() >= deadline {
			return "", false, nil
		}
		sleep(poll)
	}
}

// WaitForAnswerContext blocks until questionID is answered in journalFile or
// ctx is cancelled. A non-positive poll defaults to AnswerPollSeconds.
// When ctx is cancelled before an answer arrives, it returns ("", false, ctx.Err()).
func WaitForAnswerContext(ctx context.Context, journalFile, questionID string, poll time.Duration) (string, bool, error) {
	if poll <= 0 {
		poll = time.Duration(float64(time.Second) * AnswerPollSeconds)
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		answer, found, err := FindAnswer(journalFile, questionID)
		if err != nil {
			return "", false, err
		}
		if found {
			return answer, true, nil
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false, ctx.Err()
		case <-timer.C:
		}
	}
}

// DefaultRunID reads the run id a worker's own environment was started with —
// the same EnvRun key worker.go's Env exports.
func DefaultRunID() string { return os.Getenv(EnvRun) }

// DefaultSpawnToken reads the per-spawn token a scheduler-launched wrapper
// exported as EnvSpawn ("" when absent). The token is an identifier any
// same-OS-user process can read (journal, ps argv, /proc environ); the own-run
// guard built on it is a guardrail, NOT authentication.
func DefaultSpawnToken() string { return os.Getenv(EnvSpawn) }

// ReportPhase records that the agent has entered phase, with an optional
// detail string.
func ReportPhase(journalFile, runID, phase, detail string, clock func() time.Time) error {
	return appendReport(journalFile, runID, events.ActorWorker, events.WorkerPhase, map[string]any{
		"phase":  phase,
		"detail": detail,
	}, clock)
}

// ReportPullRequest records the PR number (and, optionally, its URL) the
// agent opened.
func ReportPullRequest(journalFile, runID string, number int64, url string, clock func() time.Time) error {
	return appendReport(journalFile, runID, events.ActorWorker, events.WorkerPR, map[string]any{
		"number": number,
		"url":    url,
	}, clock)
}

// ReportCompleted records the pane's last act: "I landed the PR and closed my
// bead."
//
// The scheduler still confirms with `bd` before culling — this only saves it
// a polling round, and leaves the claim in the journal if `bd` disagrees.
//
// beadStatus defaults to "closed" when "".
func ReportCompleted(journalFile, runID, beadStatus string, number int64, clock func() time.Time) error {
	if beadStatus == "" {
		beadStatus = "closed"
	}
	return appendReport(journalFile, runID, events.ActorWorker, events.WorkerCompleted, map[string]any{
		"bead_status": beadStatus,
		"number":      number,
	}, clock)
}

// ReportBlocked records "I cannot proceed: another bead has to land first."
//
// Distinct from Ask on purpose. A question has an answer somebody can type;
// a block has a BEAD, and no answer moves it. The scheduler marks the pane
// and both tabs, stops reviving the run, and puts it in front of whoever is
// driving the fleet to investigate.
//
// actor defaults to events.ActorWorker when "".
func ReportBlocked(journalFile, runID, reason string, blockedBy []string, actor string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorWorker
	}
	by := make([]string, len(blockedBy))
	copy(by, blockedBy)
	return appendReport(journalFile, runID, actor, events.RunBlocked, map[string]any{
		"reason":     reason,
		"blocked_by": by,
	}, clock)
}

// ReportUnblocked records that the block is gone: the markers clear and the
// run may be revived again.
//
// actor defaults to events.ActorWorker when "".
func ReportUnblocked(journalFile, runID, reason, actor string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorWorker
	}
	return appendReport(journalFile, runID, actor, events.RunUnblocked, map[string]any{
		"reason": reason,
	}, clock)
}

// ReportExhausted records "I gave up: a bounded loop ran out of rounds and I
// am exiting short."
//
// The THIRD exit shape, and the one that had no signal. Ask has an answer
// somebody can type and ReportBlocked has a bead that will eventually land;
// this has neither, so it is the only one a scheduler can never work out for
// itself — bd sees an in-progress bead and a pane that said nothing. Without
// it the run reads as quietly working, holds its slot, and gets revived onto
// the same dead end.
//
// actor defaults to events.ActorWorker when "".
func ReportExhausted(journalFile, runID, reason, node, actor string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorWorker
	}
	return appendReport(journalFile, runID, actor, events.RunExhausted, map[string]any{
		"reason": reason,
		"node":   node,
	}, clock)
}

// ReportResumed records that somebody dealt with it: the marker clears and
// the run may be revived.
//
// actor defaults to events.ActorHuman when "" — NOT events.ActorWorker: this
// is a human's act on the run, not the pane's own.
func ReportResumed(journalFile, runID, reason, actor string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorHuman
	}
	return appendReport(journalFile, runID, actor, events.RunResumed, map[string]any{
		"reason": reason,
	}, clock)
}

// ReportBriefed records that text was typed into this run's pane, and what it
// said.
//
// Written by WHOEVER SENT IT, not by the pane: the agent inside has no way to
// tell an injected line from something a human typed, so its journal is the
// only place the fact can live. Keeping the text means a briefing that turns
// out to have confused an agent is readable after the fact.
//
// actor defaults to events.ActorScheduler when "" — NOT events.ActorWorker.
func ReportBriefed(journalFile, runID, text, fingerprint, actor string, clock func() time.Time) error {
	if actor == "" {
		actor = events.ActorScheduler
	}
	return appendReport(journalFile, runID, actor, events.RunBriefed, map[string]any{
		"text":        text,
		"fingerprint": fingerprint,
	}, clock)
}

// ReportMolecule declares a poured molecule: its beads belong to a run, not
// to the queue.
//
// Written to the SCHEDULER'S run — config.SchedulerRunID, actor
// events.ActorWorker — never the pouring run's, because the ignore it
// establishes has to OUTLIVE the run: a poured molecule is persistent, and
// its steps stay open in `bd ready` after the pane is reaped. Repeatable: a
// second report for the same root adds the arms bonded since, rather than
// replacing the first.
func ReportMolecule(journalFile, root string, beads []string, pouredBy string, clock func() time.Time) error {
	b := make([]string, len(beads))
	copy(b, beads)
	return appendReport(journalFile, config.SchedulerRunID, events.ActorWorker, events.MoleculePoured, map[string]any{
		"root":      root,
		"beads":     b,
		"poured_by": pouredBy,
	}, clock)
}

// ForgetMolecule drops a molecule from the ignore list, releasing every bead
// it named.
//
// Same scheduler-run targeting as ReportMolecule, but actor events.ActorHuman:
// this is a human deciding the molecule is over, not the pane.
func ForgetMolecule(journalFile, root string, clock func() time.Time) error {
	return appendReport(journalFile, config.SchedulerRunID, events.ActorHuman, events.MoleculeForgotten, map[string]any{
		"root": root,
	}, clock)
}
