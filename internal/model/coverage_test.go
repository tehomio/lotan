// Every event declared a no-op really folds nothing.
package model

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// TestKnownEventsFoldPartition verifies that foldHandlers and deliberateNoOps
// partition events.KnownEvents() exactly, every foldHandlers key is a known
// event, and every deliberateNoOps entry has a non-empty reason.
func TestKnownEventsFoldPartition(t *testing.T) {
	known := make(map[string]bool)
	for _, name := range events.KnownEvents() {
		known[name] = true
		_, inHandlers := foldHandlers[name]
		_, inNoOps := deliberateNoOps[name]
		if inHandlers == inNoOps {
			t.Errorf("event %q: inHandlers=%v, inNoOps=%v (must be in exactly one)", name, inHandlers, inNoOps)
		}
	}

	for name := range foldHandlers {
		if !known[name] {
			t.Errorf("foldHandlers key %q is not in events.KnownEvents()", name)
		}
	}

	for name, reason := range deliberateNoOps {
		if !known[name] {
			t.Errorf("deliberateNoOps key %q is not in events.KnownEvents()", name)
		}
		if strings.TrimSpace(reason) == "" {
			t.Errorf("deliberateNoOps[%q] has empty reason", name)
		}
	}
}

// TestDeclaredNoOpsReallyFoldNothing is what stops deliberateNoOps being a way to
// silence the coverage test above. It DIFFERENCES TWO REPLAYS per declared no-op, so an
// event that quietly folds a field cannot be declared a no-op and get away with
// it.
//
// The payload is deliberately wide: it carries a plausible value under every key
// any branch in the fold reads, so a no-op that secretly read one would show up
// as a difference. The three fields a no-op event legitimately moves are
// normalised away first:
//
//   - LastEventTS  — replay's own journal clock, moved by every stamped record.
//   - LastWorkerEventTS — the preamble's actor-driven clock. These records are
//     built with ActorWorker on purpose: it is the most permissive actor, so
//     nothing is hidden by the record being ignorable.
//   - WorkerStarted — the preamble's name-driven flag, which worker.limits
//     legitimately sets.
//
// @spec-ref: openspec/specs/lotan/journal/spec.md#Worker sandbox event
func TestDeclaredNoOpsReallyFoldNothing(t *testing.T) {
	if len(deliberateNoOps) == 0 {
		t.Fatal("deliberateNoOps is empty: this test would pass vacuously")
	}

	// A live run with a pane, a wrapper, a PR, a question, a molecule, a tally, a
	// focus and an open failure episode — so a no-op that touched ANY of the
	// fold's collections has something to disturb.
	baseline := []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "t", "domain": "rust"}),
		evt(events.RunWorktreeReady, d{"path": "/wt/a1", "branch": "sched/a1"}),
		evt(events.RunSpawned, d{
			"pane_id": "terminal_11", "tab_id": 5, "spawn": "wrapper1",
			"source_fingerprint": "src-1", "prompt_fingerprint": "prompt-1",
		}),
		workerEvt(events.WorkerStarted, d{"pid": 42, "spawn": "wrapper1", "phase": "implementing"}),
		evt(events.RunPRState, d{"number": 531, "state": "open", "ci": "pending"}),
		workerEvt(events.InputRequested, d{"question_id": "q1", "question": "which env?"}),
		evt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"mol-a.1"}}),
		evt(events.BeadAttemptFailed, d{"bead": "tevel-x", "reason": "dead worker", "archive": "/a/1"}),
		evt(events.FocusSet, d{"epic": "tevel-e1", "set_by": "aaron"}),
		evt(events.FocusBeadAllowed, d{"bead": "tevel-e1.1"}),
		evt(events.SchedulerTickFailed, d{"domain": "rust", "error": "boom"}),
		evt(events.SchedulerCompacted, d{"domain": "rust", "nonce": "n1"}),
		evt(events.SchedulerPromptsSeen, d{"domain": "rust", "supervisor": "sup-1"}),
		evt(events.WorktreesFetched, d{"domain": "rust"}),
		// Every retractable marker SET, last, so a no-op claim on one of the
		// retraction events (run.unblocked and friends) has something to clear
		// and is therefore caught here rather than only by the pair tests.
		workerEvt(events.RunBlocked, d{"reason": "blocked", "blocked_by": []any{"tevel-7brd"}}),
		workerEvt(events.RunExhausted, d{"reason": "out of rounds", "node": "verify"}),
		evt(events.RunStalled, d{"reason": "frozen"}),
		evt(events.RunRebaseConflicted, d{"base": "origin/main"}),
		evt(events.RunRefreshHoldReleased, d{"reason": "operator"}),
		evt(events.RunRefreshHeld, nil),
		evt(events.RunBeadClosed, d{}),
	}
	without := Replay("tevel-a1", baseline)
	names := make([]string, 0, len(deliberateNoOps))
	for name := range deliberateNoOps {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			with := Replay("tevel-a1", append(append([]events.Event{}, baseline...),
				tsEvt(name, events.ActorWorker, "2026-07-28T13:00:00Z", widePayload)))

			with.LastEventTS = without.LastEventTS
			with.LastWorkerEventTS = without.LastWorkerEventTS
			with.WorkerStarted = without.WorkerStarted

			if diverged := runStateDiff(without, with); len(diverged) > 0 {
				t.Errorf("%s is declared a no-op but folded %v.\n reason given: %s",
					name, diverged, deliberateNoOps[name])
			}
		})
	}
}

// widePayload carries every key any branch in the fold reads, with a value that
// would visibly change the field it feeds. Two guards replay it over a prepared
// state and depend on that completeness for opposite reasons, which is why it is
// one fixture rather than two copies:
//
//   - TestDeclaredNoOpsReallyFoldNothing, above — a no-op that secretly read one
//     of these keys shows up as a difference.
//   - TestNoVocabularyEventRetractsAConflictedRebase, in fold_test.go — a branch
//     that never reaches its body no-ops for the WRONG reason, and the guard
//     passes without having tested it at all.
//
// Add a key here when a branch starts reading one; both guards get it.
var widePayload = d{
	"generation": 2, "next_generation": 3, "policy_base": "base", "pin": "sha", "worktree": "/wt", "archived_to": "/archive",
	"answer": "an answer", "cursor": "2026-07-28T12:00:00Z", "archive": "/a/9", "base": "origin/main", "bead": "tevel-z",
	"beads": []any{"mol-z.1"}, "blocked_by": []any{"tevel-blocker"}, "branch": "other",
	"ci": "success", "domain": "agentic", "epic": "tevel-e9", "error": "different",
	"cross_family": true, "provider": "openai-codex", "tier": "frontier",
	"exit_code": 3, "fingerprint": "src-9", "head_sha": "beef", "is_draft": true, "label": "needs-human",
	"nonce": "n9", "node": "some.node", "note": "a note", "number": 999,
	// off_workflow is read by foldRunBlocked only when it is exactly the boolean
	// true, and poured_by by foldMoleculePoured only when a non-empty string.
	events.RunBlockedOffWorkflowKey: true, "poured_by": "tevel-pour-9",
	"options": []any{"a"}, "pane_id": "terminal_99", "path": "/archive/z", "phase": "other",
	"pid": 7, "prompt_fingerprint": "prompt-9", "question": "another?", "question_id": "q1",
	"reason": "a reason", "review_decision": "APPROVED", "root": "mol-z",
	// The spawn token is the CURRENT one on purpose: with a foreign token the
	// identity gate would hold worker.finished/worker.failed out, and a no-op
	// claim on either would then look honest for the wrong reason.
	"set_by": "somebody", "source_fingerprint": "src-9", "spawn": "wrapper1",
	"spawn_env": true, "state": "merged", "supervisor": "sup-9", "tab_id": 99, "title": "another title",
	"url": "https://example/999",
	// The run.pr_state quality keys, each read by pullRequestFrom.
	"first_head_sha": "f1rst", "first_push_ci": "failure", "foreign_commits": 9,
	"changes_requested": 9, "merge_sha": "m3rge",
	// The epic closeout keys, each read by foldEpicCloseoutUpdated/Alerted.
	"stage": "release-failed", "pr_number": 12, "pr_url": "https://example/pull/12", "pr_ci": "failure",
	"release_mode": "release-please", "release_pr_merge": "human", "release_pr_number": 13,
	"release_pr_url": "https://example/pull/13", "release_pr_merge_sha": "rp-sha",
	"release_run_id": "100", "release_run_url": "https://example/runs/100", "release_tag": "v9.9.9",
	"detail": "a detail", "updated_at": "2026-07-28T13:00:00Z", "channel": "home_pane",
	// The deploy_auth keys, read by foldDeployAuthGranted/Revoked.
	events.DeployAuthGrantIDKey: "grant-1", events.DeployAuthGrantedByKey: "alice",
	events.DeployAuthExpiresAtKey: "2026-07-28T14:00:00Z", events.DeployAuthNoExpiryKey: false,
	events.DeployAuthRevokedByKey: "bob",
}

// runStateDiff names the RunState fields on which two states disagree. A field
// list is what a reader of a failure needs; dumping two 56-field structs and
// asking them to spot the difference is not.
func runStateDiff(a, b RunState) []string {
	valueA, valueB := reflect.ValueOf(a), reflect.ValueOf(b)
	fields := reflect.TypeOf(a)
	diverged := []string{}
	for i := range fields.NumField() {
		if !reflect.DeepEqual(valueA.Field(i).Interface(), valueB.Field(i).Interface()) {
			diverged = append(diverged, fields.Field(i).Name)
		}
	}
	return diverged
}
