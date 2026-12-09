// Package corpus holds the SCRIPTED JOURNAL the Go golden tests replay: the
// event sequence itself, the run ids and the domains it covers.
//
// WHY IT IS NOT IN internal/testutil. internal/testutil is dependency-free BY
// FORCE rather than by taste: internal/events' own tests are `package events`
// and import testutil, so anything testutil imports that reaches events is an
// import cycle. The corpus WANTS those imports — it names the event constants
// and the scheduler's reserved run id — and down here the cycle does not arise:
// internal/config and internal/events reach neither internal/model nor
// internal/store, so the corpus names events.* and config.SchedulerRunID
// directly. What stays in testutil is the MECHANISM — RepoRoot, Golden and the
// reflective projection — which needs no import from this module at all.
//
// It is TEST-ONLY, like its parent: the only thing it exists to feed is tests.
// The //shachar:testonly directive at the end of this comment is what
// internal/beads/fake_containment_test.go reads, and the suite fails if any
// non-test .go file imports this package in any form, a blank import included.
//
//shachar:testonly
package corpus

import (
	"encoding/json"
	"strconv"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// Step is one journal write: which run, which event, who wrote it, its
// payload, and how many seconds after Base the clock reads.
//
// THE OFFSET IS EXPLICIT rather than one-per-step, because two of the shapes
// under test need control a monotonic clock cannot give: a TIE on failing_since
// (two domains failing at the same instant, which is what tells a
// first-minimum-wins pick from a sort) and a re-failure that must land strictly
// later than the tie.
type Step struct {
	Run    string
	Event  string
	Actor  string
	Data   map[string]any
	Offset int
}

// Base is the instant offset 0 means, spelled as the journal stamps it.
const Base = "2026-07-28T12:00:00+00:00"

// num is a JSON number carried through the journal writer VERBATIM.
//
// json.Number rather than a Go int64 or float64: a Go float64 of 1e999 does
// not exist and a Go int64 of 10**30 does not either; the text does, and the
// writer marshals a json.Number verbatim.
func num(literal string) json.Number { return json.Number(literal) }

// Steps is the scripted event sequence the golden tests replay, written by Go's
// store.Record so the fixture is a real journal by construction rather than a
// hand-typed one. Every payload is expressible as JSON, which is no restriction:
// a journal payload IS JSON.
//
// TIER 1 — EVERY EVENT NAME, AND THE SUBTLE SEQUENCES. The vocabulary coverage
// is asserted, not claimed (see the corpus golden test's coverage check), because
// criterion 2's own coverage test proves the fold HANDLES a name, not that
// the corpus ever EXERCISED it. On top of that, the sequences whose fold is easy to
// get individually right and jointly wrong:
//
//	tick_failed then scheduler.started  every open episode is superseded at once
//	each marker/retraction pair         blocked/unblocked, exhausted/resumed,
//	                                    stalled/unstalled — and the reason field's
//	                                    keep-versus-clear asymmetry across them
//	refresh held/released/held        the last valid hold wins
//	rebase_conflicted, unpaired         the one marker with no retraction
//	set/allow/set                       the second focus must lose the allowance
//	mismatched spawn tokens             a stale wrapper's exit and failure are
//	                                    ignored; an adoption learns the pane's own
//	                                    token back out of the wrapper table
//	three domains failing, two tied     `min` returns the FIRST minimum, so the
//	                                    aggregate is insertion-ordered
//	recover then re-fail                a popped episode comes back at the END
//	1e999, 2**53+1, 10**30              the numeric edges: an unreadable one the
//	                                    fold absorbs, an exact one no float could
//	                                    carry, and one past int64 that takes the
//	                                    default rather than wrapping
//	1e2, 1.9 for an int field           not integer literals, so they take the
//	                                    default — never truncated
//	a bool where a string is expected   stringField admits a bool, so `true` renders
//	                                    "true"
//	a string where a number is expected takes the default ("4_2", "7" alike):
//	                                    the integer reader reads only integer
//	                                    literals
//
// The handoff_stuck/handoff_unstuck pair is exercised on tevel-mm3 (stuck,
// re-stuck keeping the reason, retracted, stuck again). The blocked, exhausted
// and stalled reasons and the tally's LastReason each have an appended step
// whose keep-previous or clear reaches the end state (see the end of Steps).
//
// TIER 2 — MULTI-RUN AND MULTI-DOMAIN, so Board is exercised and not just
// RunState. EIGHTEEN ordinary runs plus `_scheduler` (sixteen, the floor, plus
// the two off-workflow runs appended last), sixteen being a number rather
// than an aesthetic: Go's map iteration reproduces insertion order for a
// meaningful fraction of ranges at small key counts — half the time at five keys
// — so a board that ranged a plain map would pass an order-sensitive assertion
// by luck at ten runs. Sixteen is where that stops. Their ids also sort
// DIFFERENTLY from their creation order (creation starts at tevel-zz1 and ends
// at tevel-oo7), so the eighteen still prove the board reports SORTED order and
// not creation order: a fixture where the two coincide cannot tell them apart.
// Between them the eighteen put at least one run in each
// of active / lost / blocked / exhausted / stalled / reaped / archived /
// released / queued / unattributed / reapable, with questions on a run and on
// the scheduler.
//
// TIER 3 is not here: it is a genuinely live `.scheduler/`, read from an
// environment variable by the tests themselves.
func Steps() []Step {
	const (
		sched  = events.ActorScheduler
		worker = events.ActorWorker
		human  = events.ActorHuman
	)
	steps := []Step{}
	at := 0
	add := func(run, event, actor string, data map[string]any) {
		at++
		steps = append(steps, Step{Run: run, Event: event, Actor: actor, Data: data, Offset: at})
	}
	// atSame writes a step at the offset the PREVIOUS step used, which is the
	// only way to build the failing_since tie the aggregate's tie-break needs.
	atSame := func(run, event, actor string, data map[string]any) {
		steps = append(steps, Step{Run: run, Event: event, Actor: actor, Data: data, Offset: at})
	}

	// --- tevel-zz1: created first, sorts last. Ends active and blocked. ---
	add("tevel-zz1", events.RunClaimed, sched, map[string]any{
		"bead": "tevel-zz1", "title": "Add rate limiting", "domain": "Rust"})
	add("tevel-zz1", events.RunWorktreeReady, sched, map[string]any{
		"path": "/wt/zz1", "branch": "sched/zz1"})
	add("tevel-zz1", events.RunSpawned, sched, map[string]any{
		"pane_id": "terminal_11", "tab_id": "4_2", "spawn": "w1",
		"source_fingerprint": "src-1", "prompt_fingerprint": "p-1",
		"provider": "openai-codex", "cross_family": false})
	// `pid` AS AN UNDERSCORED STRING (not an int; takes the default), on the one run that is never revived: a revive
	// clears WorkerPID (a fresh wrapper has not reported one yet), so this
	// coercion only reaches the end state on a run that keeps its first pane.
	add("tevel-zz1", events.WorkerStarted, worker, map[string]any{
		"pid": "4_242", "spawn": "w1", "phase": "implementing"})
	add("tevel-zz1", events.WorkerPhase, worker, map[string]any{"phase": "reviewing"})
	add("tevel-zz1", events.WorkerLimits, worker, map[string]any{
		"applied": []any{"cpu.nice=5"}, "dropped": []any{}, "unknown": []any{}})
	// The worker's own PR number, 7: the base both run.pr_state rows below keep.
	add("tevel-zz1", events.WorkerPR, worker, map[string]any{
		"number": num("7"), "url": "https://example/7"})
	// 1e2 is an EXPONENT literal for an int field: not an integer literal, so the
	// number takes the default and stays 7.
	add("tevel-zz1", events.RunPRState, sched, map[string]any{
		"number": num("1e2"), "url": "https://example/100", "state": "open",
		"ci": "pending", "is_draft": "false", "review_decision": "CHANGES_REQUESTED"})
	// `number` 0 falls back to the previous number here; the empty
	// review_decision CLEARS rather than being ignored.
	add("tevel-zz1", events.RunPRState, sched, map[string]any{
		"number": num("0"), "ci": "success", "review_decision": ""})
	add("tevel-zz1", events.RunBriefed, sched, map[string]any{"fingerprint": "src-2"})
	add("tevel-zz1", events.RunBriefed, sched, map[string]any{"prompt_fingerprint": "p-2"})
	add("tevel-zz1", events.RunRebased, sched, map[string]any{
		"base": "origin/main", "commits": num("3"), "head": "deadbeef"})
	// A BARE STRING for blocked_by is dropped WHOLE by the list-type check —
	// not shattered into one blocker per character. It carries no `reason`
	// either, which is the marker family's keep-versus-reset asymmetry: the
	// reason would be kept and the id list is reset regardless.
	add("tevel-zz1", events.RunBlocked, worker, map[string]any{"blocked_by": "tevel-7brd"})
	add("tevel-zz1", events.RunUnblocked, sched, nil)
	// EVERY PER-ELEMENT RENDERING EDGE IN ONE LIST, and it is deliberately the LAST
	// writer of blocked_by: 2**53+1 must survive as an exact integer (it cannot
	// if the projection went through a float), null is "" and true is "true".
	// Put earlier, the bare-string step above would reset the list and the
	// comparison would never see any of them — which is the masking class this
	// corpus's own guard test exists for.
	//
	// A NON-FINITE VALUE IS NOT IN THIS LIST, AND NOT BY THIS FILE'S CHOICE
	// ALONE: the script is defined in Go, and `json.Marshal` refuses
	// `json.Number("Infinity")` with "invalid number literal". Go's journal
	// writer likewise refuses a non-finite payload outright (internal/journal's
	// encodeLine, tevel-tw4of), because encoding/json has no spelling for one, so
	// no step in this file can carry the value. A hand-written LINE in
	// internal/model's tests pins that shape instead of a corpus step. The
	// non-finite value below, on an `_int` field, is the half of the shape a
	// JSON number literal can carry.
	add("tevel-zz1", events.RunBlocked, worker, map[string]any{
		"reason": "needs the account",
		"blocked_by": []any{"tevel-7brd", num("7"), nil, true,
			num("9007199254740993")}})
	add("tevel-zz1", events.RunAttributed, sched, map[string]any{"domain": "Rust"})

	// --- tevel-aa2: mismatched spawn tokens, an adoption, ends lost. ---
	// The domain carries surrounding whitespace, which `attributed` strips and
	// `owned_by` strips and lower-cases — and `_str` does NOT.
	add("tevel-aa2", events.RunClaimed, sched, map[string]any{
		"bead": "tevel-aa2", "title": "Fix the reader", "domain": " rust "})
	add("tevel-aa2", events.RunSpawned, sched, map[string]any{
		"pane_id": "terminal_21", "tab_id": num("9007199254740993"), "spawn": "w1"})
	add("tevel-aa2", events.WorkerStarted, worker, map[string]any{"pid": "4_3", "spawn": "w1"})
	// A STALE wrapper's exit: ignored, or a SIGHUP'd predecessor's 129 would
	// follow the run forever.
	add("tevel-aa2", events.WorkerFinished, worker, map[string]any{"exit_code": "129", "spawn": "w9"})
	add("tevel-aa2", events.RunLost, sched, map[string]any{"reason": "pane moved"})
	add("tevel-aa2", events.RunRevived, sched, map[string]any{
		"pane_id": "terminal_22", "tab_id": "1_000", "spawn": "w2",
		"provider": "anthropic", "cross_family": true})
	// Also stale: the failure half of the same identity gate.
	add("tevel-aa2", events.WorkerFailed, worker, map[string]any{"error": "agent died", "spawn": "w1"})
	// AN ADOPTION OF A PANE THIS JOURNAL MINTED w1 FOR: the token is learned
	// back out of the wrapper table, and the payload's own fingerprints are
	// ignored. NO tab_id ON PURPOSE — "1_000" above is this fixture's underscored-string
	// row and a tab_id here would overwrite it.
	add("tevel-aa2", events.RunAdopted, sched, map[string]any{
		"pane_id": "terminal_21", "spawn": "w9",
		"source_fingerprint": "ignored", "prompt_fingerprint": "ignored"})
	// Now current, so it lands.
	add("tevel-aa2", events.WorkerFinished, worker, map[string]any{"exit_code": num("7"), "spawn": "w1"})
	add("tevel-aa2", events.RunLost, sched, map[string]any{"reason": "pane no longer exists"})

	// --- tevel-mm3: exhausted, stalled, rebase-conflicted, one question. ---
	add("tevel-mm3", events.RunClaimed, sched, map[string]any{
		"bead": "tevel-mm3", "title": "Port the fold", "domain": "agentic"})
	// A BOOL for an int field takes the default — `_int` excludes bool BEFORE
	// the numeric arms, the exact opposite of `_str`.
	add("tevel-mm3", events.RunSpawned, sched, map[string]any{
		"pane_id": "terminal_31", "tab_id": true, "spawn": "w1"})
	add("tevel-mm3", events.RunExhausted, worker, map[string]any{
		"reason": "out of rounds", "node": "review"})
	add("tevel-mm3", events.RunResumed, sched, nil)
	// An INT where a string is expected folds to "7": stringField renders a
	// number as its literal text.
	add("tevel-mm3", events.RunExhausted, worker, map[string]any{"reason": num("7")})
	add("tevel-mm3", events.RunStalled, sched, map[string]any{"reason": "pane not repainting"})
	add("tevel-mm3", events.RunUnstalled, sched, nil)
	// No reason: the previous one is KEPT, unlike run.lost's.
	add("tevel-mm3", events.RunStalled, sched, nil)
	// The measured sibling of the pair above, and it folds the same way: a
	// detail is kept when the next one omits it, and the recovery clears it.
	add("tevel-mm3", events.RunMemoryWedged, sched, map[string]any{
		"detail": "unreclaimable 8550 MB (anon 557 + shmem 7993) >= MemoryHigh 8192 MB"})
	add("tevel-mm3", events.RunMemoryRecovered, sched, nil)
	add("tevel-mm3", events.RunMemoryWedged, sched, nil)
	add("tevel-mm3", events.RunRebaseConflicted, sched, map[string]any{
		"base": "origin/main", "reason": "CONFLICT"})
	add("tevel-mm3", events.InputRequested, worker, map[string]any{
		"question_id": "m1", "question": "which env?", "options": []any{"dev", "prod"}})

	// --- tevel-b4: reaped. ---
	add("tevel-b4", events.RunClaimed, sched, map[string]any{"bead": "tevel-b4"})
	add("tevel-b4", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_41", "spawn": "w1"})
	add("tevel-b4", events.WorkerCompleted, worker, map[string]any{
		"bead_status": "closed", "number": num("531")})
	add("tevel-b4", events.RunBeadClosed, sched, nil)
	add("tevel-b4", events.RunReaped, sched, map[string]any{"reason": "bead closed by its pane"})

	// --- tevel-cc5: reapable — active and its bead closed. ---
	add("tevel-cc5", events.RunClaimed, sched, map[string]any{"bead": "tevel-cc5", "domain": "Rust"})
	add("tevel-cc5", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_51", "spawn": "w1"})
	add("tevel-cc5", events.RunPRState, sched, map[string]any{
		"number": num("531"), "state": "merged", "ci": "success"})
	add("tevel-cc5", events.RunBeadClosed, sched, nil)

	// --- tevel-dd6: archived. ---
	add("tevel-dd6", events.RunClaimed, sched, map[string]any{"bead": "tevel-dd6", "domain": "agentic"})
	add("tevel-dd6", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_61", "spawn": "w1"})
	add("tevel-dd6", events.RunBeadClosed, sched, nil)
	add("tevel-dd6", events.RunReaped, sched, nil)
	add("tevel-dd6", events.RunArchived, sched, map[string]any{"path": "/archive/dd6"})

	// --- tevel-ee7: active and UNATTRIBUTED — a whitespace-only domain. ---
	// `title` IS A BOOL here: stringField admits a bool and renders it "true" —
	// not the default. Nothing later writes
	// ee7's title, which is the point: on a field a later step overwrote, the
	// comparison would never see it.
	add("tevel-ee7", events.RunClaimed, sched, map[string]any{
		"bead": "tevel-ee7", "domain": "   ", "title": true})
	add("tevel-ee7", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_71", "spawn": "w1"})

	// --- tevel-ff8: released. ---
	add("tevel-ff8", events.RunClaimed, sched, map[string]any{"bead": "tevel-ff8", "domain": "infra"})
	add("tevel-ff8", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_81", "spawn": "w1"})
	add("tevel-ff8", events.WorkerFailed, worker, map[string]any{"error": "agent died", "spawn": "w1"})
	add("tevel-ff8", events.RunReleased, sched, map[string]any{"reason": "worker dead, bead open"})

	// --- tevel-gg9: QUEUED, with a question asked before it was ever spawned.
	// This is why Board.pending_questions reads `unfinished` and not `active`.
	// Its options carry a CONTAINER.
	add("tevel-gg9", events.Note, sched, map[string]any{"text": "queued for later"})
	add("tevel-gg9", events.InputRequested, worker, map[string]any{
		"question_id": "g1", "question": "container option",
		"options": []any{"ok", []any{num("1"), "a"}}})

	// --- tevel-hh0: options as a MAP. This read is guarded with a list
	// check since bead tevel-m9zu6.11, so the step proves a map
	// payload is dropped, through a real writer. ---
	add("tevel-hh0", events.Note, sched, map[string]any{"text": "map options"})
	add("tevel-hh0", events.InputRequested, worker, map[string]any{
		"question_id": "h1", "question": "map option",
		"options": map[string]any{"z": num("1"), "a": num("2")}})

	// --- six more ordinary runs, to take the board to sixteen. ---
	for i, run := range []string{"tevel-tt1", "tevel-jj2", "tevel-ss3",
		"tevel-kk4", "tevel-rr5", "tevel-ll6"} {
		domain := []string{"Rust", "agentic", "", "infra", "Rust", "agentic"}[i]
		add(run, events.RunClaimed, sched, map[string]any{"bead": run, "domain": domain})
		spawn := map[string]any{"pane_id": "terminal_9" + strconv.Itoa(i), "spawn": "w1"}
		if run == "tevel-ss3" {
			// 2**53+1 ON AN `_int` FIELD, on a run that is never revived so it
			// survives to the end state. zz1's blocked_by carries the same value
			// through str(), which is a DIFFERENT coercion — without this row, an
			// `_int` that went through float64 would round to ...992 and the golden would show it.
			spawn["tab_id"] = num("9007199254740993")
		}
		add(run, events.RunSpawned, sched, spawn)
	}

	// --- tevel-kk4 ends on a REVIVE WITH NO WORKER EVENT AFTER IT, which is the
	// only shape that observes foldRunAttached's fresh_process CLEARING half.
	// A fresh wrapper has not said worker.started yet, has not reported a pid and
	// has not exited — so WorkerStarted, WorkerPID and ExitCode all go back to
	// their zero values. Every other run in this corpus has a worker event after
	// its last attach, which sets them again, so an implementation that simply
	// did not clear them would agree everywhere else.
	add("tevel-kk4", events.WorkerStarted, worker, map[string]any{"pid": num("77"), "spawn": "w1"})
	add("tevel-kk4", events.WorkerFinished, worker, map[string]any{
		"exit_code": num("5"), "spawn": "w1"})
	add("tevel-kk4", events.RunLost, sched, map[string]any{"reason": "pane closed"})
	add("tevel-kk4", events.RunRevived, sched, map[string]any{
		"pane_id": "terminal_94", "spawn": "w2"})

	// --- tevel-jj2 carries the marker family's KEEP-VERSUS-RESET ASYMMETRY as
	// its own end state: a second run.blocked with no `blocked_by` RESETS the id
	// list (the reporter's knowledge at the moment it reported, not a claim that
	// the old ids still hold) while its `reason` is the one that was named. zz1
	// cannot carry this — its last run.blocked has to be the one holding the
	// str()-per-element discriminators — and without a run that does, an
	// implementation that KEPT the previous list agrees on the whole corpus.
	add("tevel-jj2", events.RunBlocked, worker, map[string]any{
		"reason": "first report", "blocked_by": []any{"tevel-b1", "tevel-b2"}})
	add("tevel-jj2", events.RunBlocked, worker, map[string]any{"reason": "second report"})

	// --- _scheduler: everything that outlives the run it describes. ---
	add(config.SchedulerRunID, events.Note, sched, map[string]any{"text": "corpus start"})
	add(config.SchedulerRunID, events.SchedulerStarted, sched, map[string]any{"pid": num("1234")})
	add(config.SchedulerRunID, events.FleetLimits, sched, map[string]any{
		"unit": "tevel.slice", "applied": []any{"memory.high"},
		"dropped": []any{}, "unknown": []any{}})
	add(config.SchedulerRunID, events.SchedulerReloaded, sched, map[string]any{"reason": "code changed"})
	add(config.SchedulerRunID, events.SchedulerReloadRefused, sched, map[string]any{
		"reason": "would not have started"})
	add(config.SchedulerRunID, events.WorktreesFetched, sched, map[string]any{"domain": "rust"})
	add(config.SchedulerRunID, events.WorktreesFetched, sched, map[string]any{"domain": "agentic"})
	// A REASSIGNMENT: rust keeps its FIRST slot while holding the newer clock,
	// which is what tells insertion order from a sort.
	add(config.SchedulerRunID, events.WorktreesFetched, sched, map[string]any{"domain": "rust"})
	// A number for `nonce`, which reaches str(): 42 and not 42.0.
	add(config.SchedulerRunID, events.SchedulerCompacted, sched, map[string]any{
		"domain": "rust", "nonce": num("42")})
	add(config.SchedulerRunID, events.SchedulerCompacted, sched, map[string]any{"nonce": "legacy"})
	// A float for `supervisor`: str(1.5) is "1.5" through repr, not "1.500000".
	add(config.SchedulerRunID, events.SchedulerPromptsSeen, sched, map[string]any{
		"domain": "rust", "supervisor": num("1.5")})
	add(config.SchedulerRunID, events.SchedulerPromptsSeen, sched, map[string]any{"supervisor": "hash-legacy"})
	// molecule.poured: the root is a member of itself, a second report for the
	// same root ACCUMULATES, and the flattening keeps the first sighting's
	// position for a bead two molecules share.
	add(config.SchedulerRunID, events.MoleculePoured, sched, map[string]any{
		"root": "mol-b", "beads": []any{"shared", num("5"), nil}})
	add(config.SchedulerRunID, events.MoleculePoured, sched, map[string]any{
		"root": "mol-a", "beads": []any{"shared", "a1"}})
	add(config.SchedulerRunID, events.MoleculePoured, sched, map[string]any{
		"root": "mol-b", "beads": []any{"b2", true}})
	add(config.SchedulerRunID, events.MoleculeForgotten, sched, map[string]any{"root": "mol-a"})
	// exit_code 5 is an integer literal and lands — the positive control the
	// 10**30 row below keeps; a bool `reason` renders "true".
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-x", "reason": "dead", "exit_code": num("5"), "archive": "/a/1"})
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-y", "reason": true, "exit_code": "7", "archive": ""})
	// 10**30 IS PAST int64, so it takes the default — tevel-x keeps the 5 above
	// rather than wrapping. It sits
	// on a tally rather than on a run's exit_code on purpose: BeadAttempts has no
	// derived view, so the default cannot cascade into one.
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-x", "reason": "dead again",
		"exit_code": num("1000000000000000000000000000000"), "archive": "/a/2"})
	// 1e999 REACHING AN INTEGER FIELD: not an integer literal, so the field takes
	// the default. This is the self-sustaining shape: the next-seq
	// scan inspects only `seq`, so appends keep succeeding while the fold is the
	// only place the value can be absorbed — and the corpus carries it so that
	// absorption is pinned rather than assumed.
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-inf", "reason": "unreadable exit", "exit_code": num("1e999")})
	// 1.9 IS NOT TRUNCATED, and this tally is where that is PINNED: a fraction
	// literal takes the default, so the fresh tally's last_exit_code stays nil.
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-trunc", "reason": "dead", "exit_code": num("1.9")})
	add(config.SchedulerRunID, events.BeadAttemptsCleared, sched, map[string]any{"bead": "tevel-y"})
	// Popped then re-inserted: tevel-y comes back at the END, behind tevel-x.
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{
		"bead": "tevel-y", "reason": "back"})
	add(config.SchedulerRunID, events.FocusSet, human, map[string]any{
		"epic": "tevel-e1", "set_by": "aaron", "note": "drain it"})
	add(config.SchedulerRunID, events.FocusBeadAllowed, human, map[string]any{"bead": "tevel-e1.1"})
	// A STALE clear naming the PREVIOUS epic changes nothing.
	add(config.SchedulerRunID, events.FocusCleared, human, map[string]any{
		"epic": "tevel-e0", "reason": "stale"})
	// THE SECOND focus.set: the allowance above must be gone.
	add(config.SchedulerRunID, events.FocusSet, human, map[string]any{"epic": "tevel-e2", "set_by": "aaron"})
	add(config.SchedulerRunID, events.FocusBeadAllowed, human, map[string]any{"bead": "tevel-e2.1"})
	// A duplicate allowance keeps the list a set.
	add(config.SchedulerRunID, events.FocusBeadAllowed, human, map[string]any{"bead": "tevel-e2.1"})
	// tick_failed THEN scheduler.started: a fresh supervisor supersedes every
	// open episode at once, not just the one it names.
	add(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "rust", "error": "r1"})
	add(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "agentic", "error": "a1"})
	add(config.SchedulerRunID, events.SchedulerStarted, sched, map[string]any{"pid": num("1235")})
	// Three domains failing, TWO OF THEM AT THE SAME INSTANT: the pick is the
	// FIRST minimum, so the board-level aggregate must be rust's
	// episode — the one journalled first — and not infra's.
	add(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "rust", "error": "r2"})
	atSame(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "infra", "error": "i1"})
	add(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "agentic", "error": "a2"})
	add(config.SchedulerRunID, events.SchedulerTickRecovered, sched, map[string]any{
		"domain": "agentic", "ticks": num("10"), "failures": num("1")})
	// Re-failing after a recovery APPENDS: the pop released agentic's slot.
	add(config.SchedulerRunID, events.SchedulerTickFailed, sched, map[string]any{
		"domain": "agentic", "error": "a3"})
	add(config.SchedulerRunID, events.InputRequested, human, map[string]any{
		"question_id": "sq1", "question": "proceed?", "options": []any{"yes", "no"}})
	// A STRING for options. Since bead tevel-m9zu6.11 the guard drops it rather than
	// shattering it into one option per character; this step pins that.
	add(config.SchedulerRunID, events.InputRequested, worker, map[string]any{
		"question_id": "sq2", "question": "which?", "options": "ab"})
	// AN EMPTY ANSWER STILL ANSWERS: `pending` is `answer is None`.
	add(config.SchedulerRunID, events.InputAnswered, human, map[string]any{
		"question_id": "sq2", "answer": ""})
	// An answer to a question nobody asked is dropped.
	add(config.SchedulerRunID, events.InputAnswered, human, map[string]any{
		"question_id": "nope", "answer": "x"})
	// Re-asking REPLACES the question and keeps its slot.
	add(config.SchedulerRunID, events.InputRequested, human, map[string]any{
		"question_id": "sq1", "question": "proceed, really?"})
	// run.handoff_stuck / run.handoff_unstuck on tevel-mm3: stuck, re-stuck on a
	// new kind without a reason (reason KEPT), retracted, then stuck again.
	add("tevel-mm3", events.RunHandoffStuck, sched, map[string]any{
		"kind": "not-worker-pane", "reason": "it is not a worker pane in this fleet",
		"pane_id": "terminal_31", "tab": "other-tab"})
	add("tevel-mm3", events.RunHandoffStuck, sched, map[string]any{"kind": "home-pane"})
	add("tevel-mm3", events.RunHandoffUnstuck, sched, map[string]any{"reason": "its pane is gone"})
	add("tevel-mm3", events.RunHandoffStuck, sched, map[string]any{
		"kind": "home-pane", "reason": "it is the supervisor's home pane"})

	// --- THE REASON FIELDS, EACH SET AND CLEARED WHERE THE END STATE SEES IT. ---
	// Everything above lets a reason be overwritten by a later report before
	// the end state, so deleting a keep-previous or a clear in the fold agreed
	// with the whole corpus (tevel-m9zu6.166). APPENDED rather than threaded
	// into each run's block, so no earlier step's offset moves.
	//
	// KEEP: a reasonless report on a marker that already holds a reason keeps
	// it. jj2 ends blocked on "second report" with its id list still reset;
	// mm3 ends exhausted on "7" and stalled on "still not repainting".
	add("tevel-jj2", events.RunBlocked, worker, nil)
	add("tevel-mm3", events.RunExhausted, worker, nil)
	add("tevel-mm3", events.RunStalled, sched, map[string]any{"reason": "still not repainting"})
	add("tevel-mm3", events.RunStalled, sched, nil)
	// CLEAR: each retraction empties its reason, and tt1 ends on the
	// retraction, so a retraction that left the reason behind shows a stale
	// reason on a run that is neither blocked, exhausted nor stalled.
	add("tevel-tt1", events.RunBlocked, worker, map[string]any{"reason": "tt1 waits on a review"})
	add("tevel-tt1", events.RunUnblocked, sched, nil)
	add("tevel-tt1", events.RunExhausted, worker, map[string]any{"reason": "tt1 out of rounds"})
	add("tevel-tt1", events.RunResumed, sched, nil)
	add("tevel-tt1", events.RunStalled, sched, map[string]any{"reason": "tt1 not repainting"})
	add("tevel-tt1", events.RunUnstalled, sched, nil)
	// A NEW PANE, OR NO PANE, CLEARS A STALL TOO: rr5 is stalled then adopted
	// onto a fresh pane (and stays active); aa2 is stalled then lost again
	// (and stays lost). Neither has an unstall after it.
	add("tevel-rr5", events.RunStalled, sched, map[string]any{"reason": "rr5 not repainting"})
	add("tevel-rr5", events.RunAdopted, sched, map[string]any{"pane_id": "terminal_96", "spawn": "w1"})
	add("tevel-aa2", events.RunStalled, sched, map[string]any{"reason": "aa2 not repainting"})
	add("tevel-aa2", events.RunLost, sched, map[string]any{"reason": "pane gone again"})
	// LastReason KEEP: a reasonless attempt failure keeps the tally's previous
	// reason ("dead again") while still counting the death.
	add(config.SchedulerRunID, events.BeadAttemptFailed, sched, map[string]any{"bead": "tevel-x"})

	// --- THE OFF-WORKFLOW SIGNS AND THE PARK FLAG ("Off-workflow detection
	// reads the whole run"). APPENDED, like the block above, so no earlier
	// step's offset moves.
	//
	// tevel-pp8 FOLLOWED ITS WORKFLOW: it reports a Build position, is lost
	// and revived into a fresh wrapper that reports a non-Build phase, and its
	// molecule is declared on the scheduler's journal and then forgotten. It
	// ends with BuildPositionReported still true across the revive, and the
	// board still answers that it declared a molecule although the ignore list
	// released the molecule's beads.
	add("tevel-pp8", events.RunClaimed, sched, map[string]any{"bead": "tevel-pp8", "domain": "agentic"})
	add("tevel-pp8", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_101", "spawn": "w1"})
	add("tevel-pp8", events.WorkerStarted, worker, map[string]any{"spawn": "w1"})
	add("tevel-pp8", events.WorkerPhase, worker, map[string]any{"phase": "build.implement"})
	add(config.SchedulerRunID, events.MoleculePoured, worker, map[string]any{
		"root": "tevel-mol-pp8", "beads": []any{"tevel-mol-pp8.1"}, "poured_by": "tevel-pp8"})
	add("tevel-pp8", events.RunLost, sched, map[string]any{"reason": "pane closed"})
	add("tevel-pp8", events.RunRevived, sched, map[string]any{"pane_id": "terminal_102", "spawn": "w2"})
	add("tevel-pp8", events.WorkerStarted, worker, map[string]any{"spawn": "w2"})
	add("tevel-pp8", events.WorkerPhase, worker, map[string]any{"phase": "reviewing"})
	add(config.SchedulerRunID, events.MoleculeForgotten, human, map[string]any{"root": "tevel-mol-pp8"})
	// tevel-oo7 LEFT ITS WORKFLOW: no Build position and no molecule, so the
	// scheduler parks it with off_workflow true, and a human unblocks it. It
	// ends unblocked with OffWorkflowParked still true, so the rule that parked
	// it does not fire a second time.
	add("tevel-oo7", events.RunClaimed, sched, map[string]any{"bead": "tevel-oo7", "domain": "infra"})
	add("tevel-oo7", events.RunSpawned, sched, map[string]any{"pane_id": "terminal_103", "spawn": "w1"})
	add("tevel-oo7", events.WorkerStarted, worker, map[string]any{"spawn": "w1"})
	add("tevel-oo7", events.WorkerPhase, worker, map[string]any{"phase": "implementing"})
	add("tevel-oo7", events.RunBlocked, sched, map[string]any{
		"reason": "left its workflow", "off_workflow": true})
	add("tevel-oo7", events.RunUnblocked, human, nil)
	// Exercise hold, release and a later hold on the same run.
	add("tevel-mm3", events.RunRefreshHeld, sched, nil)
	add("tevel-mm3", events.RunRefreshHoldReleased, sched, map[string]any{"reason": "operator"})
	add("tevel-mm3", events.RunRefreshHeld, sched, nil)
	return steps
}

// RunIDs returns every run id the corpus writes to, in CREATION order.
//
// Creation order, not sorted order, because the difference is the point: a
// board's Runs come back in journal.DiscoverRunIDs' SORTED order, so a test that
// walked this list would be checking the same order twice.
func RunIDs() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, step := range Steps() {
		if !seen[step.Run] {
			seen[step.Run] = true
			out = append(out, step.Run)
		}
	}
	return out
}

// Domains returns the domains the corpus attributes runs to, plus the two
// a for_domain sweep must also ask about: "" (the un-scoped fleet, which is a
// real key and not a missing one) and a domain no run carries.
func Domains() []string {
	return []string{"Rust", "rust", "RUST", "agentic", "infra", "", "   ", "nobody-owns-this"}
}
