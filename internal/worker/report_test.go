package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// -- Ask / Answer -----------------------------------------------------------

func TestAsk_RecordsTheQuestionAndReturnsItsID(t *testing.T) {
	path := journalPath(t)
	questionID, err := Ask(path, "tevel-a1", "which env?", "", []string{"dev", "prod"}, frozen)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}

	record := recordNamed(t, readJournal(t, path), events.InputRequested)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q (default)", record.Actor, events.ActorWorker)
	}
	want := map[string]any{
		"question_id": questionID,
		"question":    "which env?",
		"options":     []any{"dev", "prod"},
	}
	assertDataEqual(t, record, want)
}

func TestAsk_ActorOverride(t *testing.T) {
	path := journalPath(t)
	_, err := Ask(path, "tevel-a1", "which env?", events.ActorHuman, nil, frozen)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.InputRequested)
	if record.Actor != events.ActorHuman {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorHuman)
	}
}

func TestAnswer_RecordsTheAnswer(t *testing.T) {
	path := journalPath(t)
	if err := Answer(path, "tevel-a1", "q1", "dev", "", frozen); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.InputAnswered)
	if record.Actor != events.ActorHuman {
		t.Errorf("actor = %q, want %q (default)", record.Actor, events.ActorHuman)
	}
	assertDataEqual(t, record, map[string]any{
		"question_id": "q1",
		"answer":      "dev",
	})
}

// -- FindAnswer / WaitForAnswer ----------------------------------------------

func TestFindAnswer_UnansweredIsNotFound(t *testing.T) {
	path := journalPath(t)
	if _, err := Ask(path, "tevel-a1", "which env?", "", nil, frozen); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	answer, found, err := FindAnswer(path, "no-such-question")
	if err != nil {
		t.Fatalf("FindAnswer: %v", err)
	}
	if found {
		t.Fatalf("found = true for an unanswered question, want false (got answer %q)", answer)
	}
}

// TestFindAnswer_FoundButEmptyDiffersFromNotFound is the (string,bool) row:
// not found and "" (found, empty answer) are different
// states, and a FindAnswer that collapsed them would treat an explicit empty
// answer as no answer at all.
func TestFindAnswer_FoundButEmptyDiffersFromNotFound(t *testing.T) {
	path := journalPath(t)
	if err := Answer(path, "tevel-a1", "q1", "", "", frozen); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	answer, found, err := FindAnswer(path, "q1")
	if err != nil {
		t.Fatalf("FindAnswer: %v", err)
	}
	if !found {
		t.Fatal("found = false for a question answered with \"\", want true")
	}
	if answer != "" {
		t.Errorf("answer = %q, want \"\"", answer)
	}
}

func TestFindAnswer_PicksTheFirstMatchingRecord(t *testing.T) {
	path := journalPath(t)
	if err := Answer(path, "tevel-a1", "q1", "first", "", frozen); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if err := Answer(path, "tevel-a1", "q1", "second", "", frozen); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	answer, found, err := FindAnswer(path, "q1")
	if err != nil {
		t.Fatalf("FindAnswer: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if answer != "first" {
		t.Errorf("answer = %q, want %q (the first matching record)", answer, "first")
	}
}

// TestWaitForAnswer_ReturnsAsSoonAsTheAnswerLands mirrors
// test_waiting_returns_as_soon_as_the_answer_lands: the answer arrives from
// another "process" (here, the injected sleep itself) partway through
// polling. No real time.Sleep is ever called.
func TestWaitForAnswer_ReturnsAsSoonAsTheAnswerLands(t *testing.T) {
	path := journalPath(t)
	if _, err := Ask(path, "tevel-a1", "which env?", "", nil, frozen); err != nil {
		t.Fatalf("Ask: %v", err)
	}

	var polls int
	sleep := func(time.Duration) {
		polls++
		if polls == 2 {
			if err := Answer(path, "tevel-a1", "q1", "dev", "", frozen); err != nil {
				t.Fatalf("Answer: %v", err)
			}
		}
	}

	answer, found, err := WaitForAnswer(path, "q1", nil, 0, sleep, nil)
	if err != nil {
		t.Fatalf("WaitForAnswer: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if answer != "dev" {
		t.Errorf("answer = %q, want %q", answer, "dev")
	}
	if polls != 2 {
		t.Errorf("slept %d times, want 2", polls)
	}
}

// TestWaitForAnswer_TimesOutWithoutSleepingForever is the deadline row: an
// injected monotonic clock crosses the deadline on its third read, and the
// call must return found=false right there rather than looping past it.
func TestWaitForAnswer_TimesOutWithoutSleepingForever(t *testing.T) {
	path := journalPath(t)
	if _, err := Ask(path, "tevel-a1", "which env?", "", nil, frozen); err != nil {
		t.Fatalf("Ask: %v", err)
	}

	ticks := []time.Duration{0, time.Second, 99 * time.Second}
	i := 0
	monotonic := func() time.Duration {
		tick := ticks[i]
		if i < len(ticks)-1 {
			i++
		}
		return tick
	}
	var sleeps int
	timeout := 5 * time.Second

	answer, found, err := WaitForAnswer(path, "q1", &timeout, 0, func(time.Duration) { sleeps++ }, monotonic)
	if err != nil {
		t.Fatalf("WaitForAnswer: %v", err)
	}
	if found {
		t.Fatalf("found = true, want false (got answer %q)", answer)
	}
	// Two polls: deadline is 0+5s; the second monotonic read (1s) is still
	// under it, the third (99s) is past it (ticks 0.0, 1.0, 99.0 with timeout=5).
	if sleeps != 1 {
		t.Errorf("slept %d times, want 1", sleeps)
	}
}

// TestWaitForAnswer_NilTimeoutKeepsPolling proves nil timeout means "wait
// forever": the deadline branch is never taken, so nothing but the injected
// sleep can end the loop.
func TestWaitForAnswer_NilTimeoutKeepsPolling(t *testing.T) {
	path := journalPath(t)
	if _, err := Ask(path, "tevel-a1", "which env?", "", nil, frozen); err != nil {
		t.Fatalf("Ask: %v", err)
	}

	var polls int
	sleep := func(time.Duration) {
		polls++
		if polls == 5 {
			if err := Answer(path, "tevel-a1", "q1", "dev", "", frozen); err != nil {
				t.Fatalf("Answer: %v", err)
			}
		}
	}
	// monotonic is never called with a nil timeout — passing a function that
	// fails the test if invoked pins that.
	monotonic := func() time.Duration {
		t.Fatal("monotonic() called despite a nil timeout")
		return 0
	}

	answer, found, err := WaitForAnswer(path, "q1", nil, 0, sleep, monotonic)
	if err != nil {
		t.Fatalf("WaitForAnswer: %v", err)
	}
	if !found || answer != "dev" {
		t.Errorf("found=%v answer=%q, want true/\"dev\"", found, answer)
	}
	if polls != 5 {
		t.Errorf("slept %d times, want 5", polls)
	}
}

// TestWaitForAnswer_ZeroPollDefaultsToAnswerPollSeconds proves poll=0 is
// resolved to AnswerPollSeconds before it ever reaches sleep: a question that
// is only answered after one poll, with sleep spying on the duration it was
// called with.
func TestWaitForAnswer_ZeroPollDefaultsToAnswerPollSeconds(t *testing.T) {
	path := journalPath(t)
	if _, err := Ask(path, "tevel-a1", "which env?", "", nil, frozen); err != nil {
		t.Fatalf("Ask: %v", err)
	}

	var gotPoll time.Duration
	sleep := func(d time.Duration) {
		gotPoll = d
		if err := Answer(path, "tevel-a1", "q1", "dev", "", frozen); err != nil {
			t.Fatalf("Answer: %v", err)
		}
	}
	if _, found, err := WaitForAnswer(path, "q1", nil, 0, sleep, nil); err != nil || !found {
		t.Fatalf("WaitForAnswer: found=%v err=%v", found, err)
	}
	want := time.Duration(float64(time.Second) * AnswerPollSeconds)
	if gotPoll != want {
		t.Errorf("poll = %v, want %v (AnswerPollSeconds)", gotPoll, want)
	}
}

// TestWaitForAnswer_NilSleepAndNilMonotonicDefaultWithoutBlocking proves nil
// sleep/monotonic are accepted (defaulting to time.Sleep / a real monotonic
// clock) without this test ever actually invoking either: the question is
// already answered, so WaitForAnswer returns on its first FindAnswer call.
func TestWaitForAnswer_NilSleepAndNilMonotonicDefaultWithoutBlocking(t *testing.T) {
	path := journalPath(t)
	if err := Answer(path, "tevel-a1", "q1", "dev", "", frozen); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	timeout := time.Hour
	answer, found, err := WaitForAnswer(path, "q1", &timeout, 0, nil, nil)
	if err != nil {
		t.Fatalf("WaitForAnswer: %v", err)
	}
	if !found || answer != "dev" {
		t.Errorf("found=%v answer=%q, want true/\"dev\"", found, answer)
	}
}

// -- NewQuestionID ------------------------------------------------------------

func TestNewQuestionID_IsEightLowercaseHexChars(t *testing.T) {
	id := NewQuestionID()
	if len(id) != 8 {
		t.Fatalf("len(%q) = %d, want 8", id, len(id))
	}
	for _, r := range id {
		isLowerHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
		if !isLowerHex {
			t.Fatalf("NewQuestionID() = %q contains non-lowercase-hex rune %q", id, r)
		}
	}
}

// -- Individual report_* payloads --------------------------------------------

func TestReportPhase(t *testing.T) {
	path := journalPath(t)
	if err := ReportPhase(path, "tevel-a1", "implementing", "package alpha", frozen); err != nil {
		t.Fatalf("ReportPhase: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.WorkerPhase)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{"phase": "implementing", "detail": "package alpha"})
}

func TestReportPullRequest(t *testing.T) {
	path := journalPath(t)
	if err := ReportPullRequest(path, "tevel-a1", 531, "https://example/531", frozen); err != nil {
		t.Fatalf("ReportPullRequest: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.WorkerPR)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{"number": float64(531), "url": "https://example/531"})
}

func TestReportCompleted_DefaultBeadStatusIsClosed(t *testing.T) {
	path := journalPath(t)
	if err := ReportCompleted(path, "tevel-a1", "", 531, frozen); err != nil {
		t.Fatalf("ReportCompleted: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.WorkerCompleted)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{"bead_status": "closed", "number": float64(531)})
}

func TestReportCompleted_ExplicitBeadStatus(t *testing.T) {
	path := journalPath(t)
	if err := ReportCompleted(path, "tevel-a1", "abandoned", 0, frozen); err != nil {
		t.Fatalf("ReportCompleted: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.WorkerCompleted)
	assertDataEqual(t, record, map[string]any{"bead_status": "abandoned", "number": float64(0)})
}

func TestReportBlocked(t *testing.T) {
	path := journalPath(t)
	if err := ReportBlocked(path, "tevel-a1", "another bead must land", []string{"tevel-b2"}, "", frozen); err != nil {
		t.Fatalf("ReportBlocked: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.RunBlocked)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{
		"reason":     "another bead must land",
		"blocked_by": []any{"tevel-b2"},
	})
}

func TestReportUnblocked(t *testing.T) {
	path := journalPath(t)
	if err := ReportUnblocked(path, "tevel-a1", "dependency closed", "", frozen); err != nil {
		t.Fatalf("ReportUnblocked: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.RunUnblocked)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{"reason": "dependency closed"})
}

func TestReportExhausted(t *testing.T) {
	path := journalPath(t)
	if err := ReportExhausted(path, "tevel-a1", "ran out of rounds", "build.implement", "", frozen); err != nil {
		t.Fatalf("ReportExhausted: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.RunExhausted)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{"reason": "ran out of rounds", "node": "build.implement"})
}

func TestReportResumed(t *testing.T) {
	path := journalPath(t)
	if err := ReportResumed(path, "tevel-a1", "dealt with it", "", frozen); err != nil {
		t.Fatalf("ReportResumed: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.RunResumed)
	if record.Actor != events.ActorHuman {
		t.Errorf("actor = %q, want %q (default, NOT worker)", record.Actor, events.ActorHuman)
	}
	assertDataEqual(t, record, map[string]any{"reason": "dealt with it"})
}

func TestReportBriefed(t *testing.T) {
	path := journalPath(t)
	if err := ReportBriefed(path, "tevel-a1", "please retry the build", "fp-1", "", frozen); err != nil {
		t.Fatalf("ReportBriefed: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.RunBriefed)
	if record.Actor != events.ActorScheduler {
		t.Errorf("actor = %q, want %q (default, NOT worker)", record.Actor, events.ActorScheduler)
	}
	assertDataEqual(t, record, map[string]any{"text": "please retry the build", "fingerprint": "fp-1"})
}

func TestReportMolecule(t *testing.T) {
	path := journalPath(t)
	if err := ReportMolecule(path, "tevel-root", []string{"tevel-x1", "tevel-x2"}, "tevel-a1", frozen); err != nil {
		t.Fatalf("ReportMolecule: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.MoleculePoured)
	if record.Actor != events.ActorWorker {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorWorker)
	}
	assertDataEqual(t, record, map[string]any{
		"root":      "tevel-root",
		"beads":     []any{"tevel-x1", "tevel-x2"},
		"poured_by": "tevel-a1",
	})
}

// TestReportMolecule_TargetsTheSchedulersRun is the row proving ReportMolecule
// ignores whatever run the caller is in: the ignore it establishes has to
// OUTLIVE the run, so the record must land tagged with config.SchedulerRunID —
// there is no run-id parameter for a caller to have supplied anything else
// through in the first place, which is itself the point.
func TestReportMolecule_TargetsTheSchedulersRun(t *testing.T) {
	path := journalPath(t)
	if err := ReportMolecule(path, "tevel-root", nil, "tevel-a1", frozen); err != nil {
		t.Fatalf("ReportMolecule: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.MoleculePoured)
	if record.Run != config.SchedulerRunID {
		t.Errorf("run = %q, want %q (config.SchedulerRunID)", record.Run, config.SchedulerRunID)
	}
	if record.Run == "tevel-caller-run" {
		t.Fatal("record.Run unexpectedly equals a made-up caller run id")
	}
}

func TestForgetMolecule(t *testing.T) {
	path := journalPath(t)
	if err := ForgetMolecule(path, "tevel-root", frozen); err != nil {
		t.Fatalf("ForgetMolecule: %v", err)
	}
	record := recordNamed(t, readJournal(t, path), events.MoleculeForgotten)
	if record.Actor != events.ActorHuman {
		t.Errorf("actor = %q, want %q", record.Actor, events.ActorHuman)
	}
	if record.Run != config.SchedulerRunID {
		t.Errorf("run = %q, want %q (config.SchedulerRunID)", record.Run, config.SchedulerRunID)
	}
	assertDataEqual(t, record, map[string]any{"root": "tevel-root"})
}

// -- The actor table ----------------------------------------------------------

// -- Golden: the four report calls' journal bytes -----------------------------

// -- shared test helpers ------------------------------------------------------

// assertDataEqual re-reads path is not needed here: it decodes record's own
// Data through the same json round trip journal.Read used, and compares it
// against want as MAPS — never by substring-matching the raw line — so a
// record that is missing a key, carries an extra one, or has the right keys
// with the wrong values all fail, and reordered keys never falsely do.
func assertDataEqual(t *testing.T, record events.Event, want map[string]any) {
	t.Helper()
	got := record.NormalizedData()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal got data: %v", err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want data: %v", err)
	}
	// Marshal both through the same encoder (which sorts map keys) rather
	// than comparing len()/reflect.DeepEqual on the raw maps directly, so a
	// json.Number vs float64 discrepancy in a numeric field would still be
	// caught by comparing what each actually RENDERS as.
	var gotNormalized, wantNormalized map[string]any
	if err := json.Unmarshal(gotJSON, &gotNormalized); err != nil {
		t.Fatalf("unmarshal got data: %v", err)
	}
	if err := json.Unmarshal(wantJSON, &wantNormalized); err != nil {
		t.Fatalf("unmarshal want data: %v", err)
	}
	if len(gotNormalized) != len(wantNormalized) {
		t.Fatalf("%s data has %d keys, want %d\n  got:  %s\n  want: %s",
			record.Event, len(gotNormalized), len(wantNormalized), gotJSON, wantJSON)
	}
	for key, wantVal := range wantNormalized {
		gotVal, ok := gotNormalized[key]
		if !ok {
			t.Fatalf("%s data missing key %q\n  got:  %s\n  want: %s", record.Event, key, gotJSON, wantJSON)
		}
		gotValJSON, _ := json.Marshal(gotVal)
		wantValJSON, _ := json.Marshal(wantVal)
		if !bytes.Equal(gotValJSON, wantValJSON) {
			t.Errorf("%s data[%q] = %s, want %s", record.Event, key, gotValJSON, wantValJSON)
		}
	}
}

// TestWaitForAnswer_AdminOnlySkipsNonAdminAnswers pins the worker-side admin
// gate: on an admin-only question an operator-role answer line (one written
// past the hub) is ignored, and the admin answer after it is returned.
func TestWaitForAnswer_AdminOnlySkipsNonAdminAnswers(t *testing.T) {
	path := journalPath(t)
	questionID, err := AskAdminOnly(path, "tevel-a1", "Approve this deploy?", "", []string{"yes", "no"}, frozen)
	if err != nil {
		t.Fatalf("AskAdminOnly: %v", err)
	}
	if err := AnswerBy(path, "tevel-a1", questionID, "yes", "", "oidc:ada", "operator", frozen); err != nil {
		t.Fatalf("AnswerBy: %v", err)
	}
	if err := AnswerBy(path, "tevel-a1", questionID, "yes", "", "supervisor/s1", events.RoleSupervisor, frozen); err != nil {
		t.Fatalf("AnswerBy: %v", err)
	}
	if _, found, err := FindAnswer(path, questionID); err != nil || found {
		t.Fatalf("FindAnswer = found %v, err %v; want non-admin answers skipped", found, err)
	}
	sleep := func(time.Duration) {
		if err := AnswerBy(path, "tevel-a1", questionID, "no", "", "oidc:boss", "Admin", frozen); err != nil {
			t.Fatalf("AnswerBy: %v", err)
		}
	}
	answer, found, err := WaitForAnswer(path, questionID, nil, 0, sleep, nil)
	if err != nil || !found || answer != "no" {
		t.Fatalf("WaitForAnswer = %q, %v, %v; want the admin answer \"no\"", answer, found, err)
	}
}

func TestWaitForAnswerContext(t *testing.T) {
	t.Run("cancelled context stops waiting immediately", func(t *testing.T) {
		path := journalPath(t)
		qid, err := AskAdminOnly(path, "tevel-a1", "Proceed?", "", []string{"approve", "decline"}, frozen)
		if err != nil {
			t.Fatalf("AskAdminOnly: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
		}()
		ans, found, err := WaitForAnswerContext(ctx, path, qid, time.Hour)
		if !errors.Is(err, context.Canceled) || found || ans != "" {
			t.Fatalf("WaitForAnswerContext = (%q, %v, %v), want (\"\", false, context.Canceled)", ans, found, err)
		}
	})

	t.Run("returns answer when recorded", func(t *testing.T) {
		path := journalPath(t)
		qid, err := AskAdminOnly(path, "tevel-a1", "Proceed?", "", []string{"approve", "decline"}, frozen)
		if err != nil {
			t.Fatalf("AskAdminOnly: %v", err)
		}
		go func() {
			time.Sleep(10 * time.Millisecond)
			_ = Answer(path, "tevel-a1", qid, "approve", events.ActorHuman, frozen)
		}()
		ans, found, err := WaitForAnswerContext(context.Background(), path, qid, 5*time.Millisecond)
		if err != nil || !found || ans != "approve" {
			t.Fatalf("WaitForAnswerContext = (%q, %v, %v), want (\"approve\", true, nil)", ans, found, err)
		}
	})
}
