package health

// Tests for the health package, over a real
// store.Store rooted at t.TempDir() rather than any store double — the
// acceptance tests for this package call for exactly that, and this
// package's own doc comment is a claim about what the JOURNAL holds, which
// only a real Store proves.
//
// THE RULE: a fixture is written by RecordFailure / RecordRecovery /
// CloseStaleEpisode and read back through journalEvents / s.LoadBoard,
// mirroring store_test.go's own convention — never a hand-built model.Board
// or events.Event literal.
//
// TWO CLASSES OF TEST DELIBERATELY BREAK A REAL STORE ON PURPOSE, and
// neither is a slip: the "unreadable board" fixture gives store.Config a
// StateDir with a 300-byte path component (ENAMETOOLONG on stat — a kernel
// path-length limit, not a permission check, so it fails identically whether
// this runs as an ordinary user or as CI's uid 0); the "failed write"
// fixture puts a DIRECTORY at the journal file's own path (EISDIR on open),
// removable mid-test to let a retry land. Both are structural conflicts a
// privileged user cannot bypass, unlike a chmod.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// newHealthStore builds a Store over a fresh temporary state directory, with
// a clock that ticks one second per call. A ticking fake — not events.Utcnow
// — is what guarantees two Since values recorded moments apart in the same
// test are provably distinct, rather than relying on wall-clock resolution.
func newHealthStore(t *testing.T) *store.Store {
	t.Helper()
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	n := 0
	clock := func() time.Time {
		n++
		return base.Add(time.Duration(n) * time.Second)
	}
	return store.New(config.DefaultConfig(t.TempDir()), clock)
}

// journalEvents reads back every event on runID's journal.
func journalEvents(t *testing.T, s *store.Store, runID string) []events.Event {
	t.Helper()
	evs, err := journal.Read(s.JournalPath(runID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	return evs
}

func countEvent(evs []events.Event, name string) int {
	n := 0
	for _, e := range evs {
		if e.Event == name {
			n++
		}
	}
	return n
}

func boolPtr(b bool) *bool { return &b }

// simpleErr is a minimal error whose message is fully under the test's
// control, used to exercise Describe's stripping and fallback behavior
// without depending on any particular stdlib error's Error() spelling.
type simpleErr struct{ msg string }

func (e *simpleErr) Error() string { return e.msg }

// -- the bound that makes a never-starting loop fatal -----------------------

func TestUnhealedBelowTheLimitIsNotUnhealed(t *testing.T) {
	h := TickHealth{Consecutive: UnhealedTickLimit - 1}
	if h.Unhealed() {
		t.Fatalf("Consecutive=%d (below UnhealedTickLimit=%d) must not be unhealed", h.Consecutive, UnhealedTickLimit)
	}
}

func TestALoopThatNeverWorkedIsUnhealedAtTheLimit(t *testing.T) {
	h := TickHealth{Consecutive: UnhealedTickLimit}
	if !h.Unhealed() {
		t.Fatalf("Consecutive=%d (at UnhealedTickLimit) must be unhealed", h.Consecutive)
	}
}

func TestALoopThatWorkedOnceIsNeverUnhealed(t *testing.T) {
	h := TickHealth{Consecutive: UnhealedTickLimit * 100, EverSucceeded: true}
	if h.Unhealed() {
		t.Fatalf("EverSucceeded latches: an ever-succeeded loop must ride out any run of failures")
	}
}

// -- Describe / Detail -------------------------------------------------------

func TestDescribeCollapsesAMultilineMessageToItsFirstLine(t *testing.T) {
	err := &simpleErr{msg: "first line\nsecond line\nthird line"}
	want := "health.simpleErr: first line"
	if got := Describe(err); got != want {
		t.Fatalf("Describe() = %q, want %q", got, want)
	}
}

func TestDescribeFallsBackToTheBareTypeNameWhenTheMessageIsEmpty(t *testing.T) {
	err := &simpleErr{msg: ""}
	want := "health.simpleErr"
	if got := Describe(err); got != want {
		t.Fatalf("Describe() = %q, want %q", got, want)
	}
}

// TestDescribeReportsTheFirstLineOnlyAcrossCRLF pins the line cut: the "\r"
// of a "\r\n" ending does not leak into the answer.
func TestDescribeReportsTheFirstLineOnlyAcrossCRLF(t *testing.T) {
	err := &simpleErr{msg: "\n first\r\nsecond"}
	if got, want := Describe(err), "health.simpleErr: first"; got != want {
		t.Fatalf("Describe() = %q, want %q", got, want)
	}
}

// Every line break ends the first line, not just "\n", and what is left is
// scrubbed of terminal controls (tevel-m9zu6.178).
func TestDescribeCutsAtEveryLineBreakAndScrubsControls(t *testing.T) {
	for _, tc := range []struct{ msg, want string }{
		{"first\rforged", "health.simpleErr: first"},
		{"first\u0085forged", "health.simpleErr: first"},
		{"first\u2028forged", "health.simpleErr: first"},
		{"first\u2029forged", "health.simpleErr: first"},
		{"fi\x1b[2Jrst\nforged", "health.simpleErr: fi[2Jrst"},
	} {
		if got := Describe(&simpleErr{msg: tc.msg}); got != tc.want {
			t.Errorf("Describe(%q) = %q, want %q", tc.msg, got, tc.want)
		}
	}
}

func TestDetailRendersAThreeDeepChainDeepestLast(t *testing.T) {
	root := errors.New("root cause")
	mid := fmt.Errorf("mid: %w", root)
	top := fmt.Errorf("top: %w", mid)

	want := strings.Join([]string{top.Error(), mid.Error(), root.Error()}, "\n")
	if got := Detail(top); got != want {
		t.Fatalf("Detail() = %q, want %q", got, want)
	}
}

// TestRecordFailureSurvivesANilErrorAndJournalsItEmpty exercises the shape a
// nil would arrive through: the ordinary wrapper `if err := tick(); ...;
// RecordFailure(s, h, err, ...)` over a nil-able error. No caller passes a nil
// today — internal/conductor's recordFailure takes the same nil-able error and
// applies no nil check of its own, but its one call site sits inside an `if
// err != nil` — so this row guards the exported entry point rather than a live
// caller. RecordFailure calls BOTH Describe and Detail on the error it is
// handed, so a nil that panics in either one takes the scheduler loop down
// from inside the package whose contract is never to be the reason it dies.
// The counters and the journal write must still behave as they do for any
// other first failure of an episode.
func TestRecordFailureSurvivesANilErrorAndJournalsItEmpty(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true

	if !RecordFailure(s, h, nil, &open, "") {
		t.Fatalf("the first failure of an episode must journal, nil error or not")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 {
		t.Fatalf("want exactly one event, got %d: %+v", len(evs), evs)
	}
	if evs[0].Data["error"] != "" {
		t.Fatalf("data[error] = %v, want the empty string Describe(nil) renders", evs[0].Data["error"])
	}
	if evs[0].Data["traceback"] != "" {
		t.Fatalf("data[traceback] = %v, want the empty string Detail(nil) renders", evs[0].Data["traceback"])
	}
	if h.LastError != "" {
		t.Fatalf("LastError = %q, want %q", h.LastError, "")
	}
	if h.Consecutive != 1 {
		t.Fatalf("Consecutive = %d, want 1", h.Consecutive)
	}
}

// -- record_failure: the basic journalling behaviour -------------------------

func TestRecordFailureSingleFailureJournalsExactlyOneTickFailed(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true

	if !RecordFailure(s, h, errors.New("boom"), &open, "") {
		t.Fatalf("the first failure of an episode must journal")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 {
		t.Fatalf("want exactly one event, got %d: %+v", len(evs), evs)
	}
	rec := evs[0]
	if rec.Event != events.SchedulerTickFailed {
		t.Fatalf("event = %q, want %q", rec.Event, events.SchedulerTickFailed)
	}
	if rec.Data["error"] != h.LastError {
		t.Fatalf("data[error] = %v, want %v", rec.Data["error"], h.LastError)
	}
	if rec.Data["traceback"] == "" || rec.Data["traceback"] == nil {
		t.Fatalf("data[traceback] must be non-empty")
	}
	if h.Consecutive != 1 {
		t.Fatalf("Consecutive = %d, want 1", h.Consecutive)
	}
	if h.Since != rec.TS {
		t.Fatalf("Since = %q, want the record's own TS %q", h.Since, rec.TS)
	}
}

func TestFiveConsecutiveFailuresJournalOnlyTheFirst(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	errs := []error{
		errors.New("a"), errors.New("b"), errors.New("c"), errors.New("d"), errors.New("e"),
	}

	for _, e := range errs {
		RecordFailure(s, h, e, &open, "")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 {
		t.Fatalf("want exactly one journalled event across five failures, got %d", len(evs))
	}
	// The accepted cost the package doc comment names: the journal keeps
	// the episode's FIRST error even though the text changed on later
	// ticks — LastError is the one place the latest error is visible.
	if evs[0].Data["error"] != Describe(errs[0]) {
		t.Fatalf("data[error] = %v, want the FIRST error's Describe()", evs[0].Data["error"])
	}
	if h.Consecutive != 5 {
		t.Fatalf("Consecutive = %d, want 5", h.Consecutive)
	}
	if h.LastError != Describe(errs[len(errs)-1]) {
		t.Fatalf("LastError = %q, want the LAST error's Describe()", h.LastError)
	}
}

// -- criterion 5: once per EPISODE, not once per failing tick ---------------

// TestFiftyAlternatingCyclesStayOneEpisode pins THE MEASUREMENT the
// once-per-episode rule exists to fix. Before that rule, 50 fail/succeed
// cycles journalled 100 events — roughly one per tick, because one good
// tick was enough to close the episode and the very next failure opened a
// new one. They now journal exactly one.
func TestFiftyAlternatingCyclesStayOneEpisode(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}

	for i := 0; i < 50; i++ {
		board, err := s.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		open := board.SchedulerHealth.Failing()
		RecordFailure(s, h, errors.New("boom"), &open, "")
		RecordRecovery(s, h, "")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 || evs[0].Event != events.SchedulerTickFailed {
		t.Fatalf("50 alternating fail/succeed cycles must journal exactly one scheduler.tick_failed, got %d events: %+v", len(evs), evs)
	}
}

// TestTheTwoEmittersKeySetsDiffer is criterion 5's third row: RecordRecovery
// and CloseStaleEpisode both write scheduler.tick_recovered, and a cold
// reader tells them apart ONLY by whether "ticks" is present.
func TestTheTwoEmittersKeySetsDiffer(t *testing.T) {
	// RecordRecovery's line: a loop's own episode, closed by three clean
	// ticks in a row.
	s1 := newHealthStore(t)
	h := &TickHealth{}
	open := true
	RecordFailure(s1, h, errors.New("boom"), &open, "")
	for i := 0; i < RecoveryTickLimit; i++ {
		RecordRecovery(s1, h, "")
	}
	evs1 := journalEvents(t, s1, config.SchedulerRunID)
	if countEvent(evs1, events.SchedulerTickRecovered) != 1 {
		t.Fatalf("want exactly one recovery on s1")
	}
	var recoveryLine events.Event
	for _, e := range evs1 {
		if e.Event == events.SchedulerTickRecovered {
			recoveryLine = e
		}
	}
	if _, ok := recoveryLine.Data["ticks"]; !ok {
		t.Fatalf("RecordRecovery's line must carry a \"ticks\" key")
	}
	if got, ok := dataInt(recoveryLine.Data, "failures"); !ok || got != 1 {
		t.Fatalf("RecordRecovery's failures must be the episode's real count (1), got %v (ok=%v)", recoveryLine.Data["failures"], ok)
	}

	// CloseStaleEpisode's line: a one-shot reconcile closing a dead loop's
	// episode, which counted nothing itself.
	s2 := newHealthStore(t)
	RecordFailure(s2, &TickHealth{}, errors.New("boom"), &open, "")
	if !CloseStaleEpisode(s2, "") {
		t.Fatalf("CloseStaleEpisode must close the open episode")
	}
	evs2 := journalEvents(t, s2, config.SchedulerRunID)
	closeLine := evs2[len(evs2)-1]
	if closeLine.Event != events.SchedulerTickRecovered {
		t.Fatalf("last event = %q, want %q", closeLine.Event, events.SchedulerTickRecovered)
	}
	// CloseStaleEpisode(s2, "") is called with an EXPLICIT empty domain, as
	// distinct from the omitted-argument case: CloseStaleEpisode is specced
	// to close up to two episodes (domain's own, plus a lingering ""-domain
	// one when domain != ""). Calling it with domain == "" itself must not
	// double-close that same "" episode. Asserting only the last event (as
	// this test did before) would not catch a regression that journalled a
	// second recovery for the same episode, since the LAST event would still
	// look identical either way — only a count catches it.
	if got := countEvent(evs2, events.SchedulerTickRecovered); got != 1 {
		t.Fatalf("CloseStaleEpisode(s2, \"\") must close its one open episode exactly once, got %d recoveries", got)
	}
	// *** THE MISSING "ticks" KEY IS THE DISCRIMINATOR (criterion 5). ***
	// A cold reader tells RecordRecovery's line from CloseStaleEpisode's
	// line by this key's PRESENCE, not by anything else in the payload —
	// "failures: 0" alone cannot say which emitter wrote a line, since a
	// hand-run reconcile's 0 (nothing counted) is not distinguishable from
	// a loop's own 0 by value. Do not "fix" this asymmetry by adding
	// "ticks": 0 to CloseStaleEpisode's payload.
	if _, ok := closeLine.Data["ticks"]; ok {
		t.Fatalf("CloseStaleEpisode's line must NOT carry a \"ticks\" key")
	}
	if got, ok := dataInt(closeLine.Data, "failures"); !ok || got != 0 {
		t.Fatalf("CloseStaleEpisode's failures must be 0, got %v (ok=%v)", closeLine.Data["failures"], ok)
	}
}

// -- per-domain scoping -------------------------------------------------------
//
// RecordFailure/RecordRecovery/CloseStaleEpisode take a domain, so one
// board-level episode is not enough; the rows below pin the per-domain
// behaviour.

// TestRecordFailureStampsTheDomainItWasGiven pins that a failure's event carries
// the domain it was given.
func TestRecordFailureStampsTheDomainItWasGiven(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true

	RecordFailure(s, h, errors.New("boom"), &open, "rust")

	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 {
		t.Fatalf("want exactly one event, got %d", len(evs))
	}
	if got := evs[0].Data["domain"]; got != "rust" {
		t.Fatalf("data[domain] = %v, want %q", got, "rust")
	}
}

// TestRecordRecoveryStampsTheDomainItWasGiven pins that a recovery's event
// carries the domain it was given.
func TestRecordRecoveryStampsTheDomainItWasGiven(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	RecordFailure(s, h, errors.New("boom"), &open, "rust")

	for i := 0; i < RecoveryTickLimit; i++ {
		RecordRecovery(s, h, "rust")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	var recovery events.Event
	for _, e := range evs {
		if e.Event == events.SchedulerTickRecovered {
			recovery = e
		}
	}
	if recovery.Event != events.SchedulerTickRecovered {
		t.Fatalf("want a scheduler.tick_recovered event, got none among %+v", evs)
	}
	if got := recovery.Data["domain"]; got != "rust" {
		t.Fatalf("data[domain] = %v, want %q", got, "rust")
	}
}

// TestTwoDomainsEpisodesAreIndependentOnTheBoard pins the whole point
// of the domain parameter: two domains' episodes must not be able to affect
// each other, and the board-level aggregate must keep reporting the fleet
// unwell off whichever domain is still open.
func TestTwoDomainsEpisodesAreIndependentOnTheBoard(t *testing.T) {
	s := newHealthStore(t)
	rust := &TickHealth{}
	agentic := &TickHealth{}
	open := true
	agenticErr := errors.New("b")

	RecordFailure(s, rust, errors.New("a"), &open, "rust")
	RecordFailure(s, agentic, agenticErr, &open, "agentic")

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if !board.HealthFor("rust").Failing() {
		t.Fatalf("rust's episode must be open")
	}
	if !board.HealthFor("agentic").Failing() {
		t.Fatalf("agentic's episode must be open")
	}
	if board.HealthFor("infra").Failing() {
		t.Fatalf("infra never failed and must not be reported failing")
	}

	for i := 0; i < RecoveryTickLimit; i++ {
		RecordRecovery(s, rust, "rust")
	}

	board, err = s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.HealthFor("rust").Failing() {
		t.Fatalf("rust's episode must now be closed")
	}
	// Recovering one domain must not touch the other's still-open episode.
	if !board.HealthFor("agentic").Failing() {
		t.Fatalf("recovering rust must not close agentic's still-open episode")
	}
	// The shared aggregate is what a status line actually reads — it must
	// keep reporting the fleet unwell off the domain that is still open, not
	// silently follow "rust" back to the always-cleared scalar fields.
	if !board.SchedulerHealth.Failing() {
		t.Fatalf("the board-level aggregate must still report the fleet unwell")
	}
	if want := Describe(agenticErr); board.SchedulerHealth.Error != want {
		t.Fatalf("SchedulerHealth.Error = %q, want agentic's own error %q", board.SchedulerHealth.Error, want)
	}
}

// -- the three-valued suppression --------------------------------------------

func TestAnEmptySinceAlwaysWritesRegardlessOfEpisodeOpen(t *testing.T) {
	for _, tc := range []struct {
		name        string
		episodeOpen *bool
	}{
		{"true", boolPtr(true)},
		{"false", boolPtr(false)},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHealthStore(t)
			h := &TickHealth{}
			if !RecordFailure(s, h, errors.New("boom"), tc.episodeOpen, "") {
				t.Fatalf("an empty Since must always write, regardless of episodeOpen=%s", tc.name)
			}
		})
	}
}

func TestANonEmptySinceWithEpisodeOpenTrueSuppresses(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	RecordFailure(s, h, errors.New("a"), &open, "")

	if RecordFailure(s, h, errors.New("b"), &open, "") {
		t.Fatalf("episodeOpen=true with a non-empty Since must suppress")
	}
}

func TestANonEmptySinceWithEpisodeOpenNilSuppressesExactlyAsTrue(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	RecordFailure(s, h, errors.New("a"), &open, "")

	if RecordFailure(s, h, errors.New("b"), nil, "") {
		t.Fatalf("episodeOpen=nil (an unreadable board) must suppress exactly as true does")
	}
}

// TestANonEmptySinceWithEpisodeOpenFalseReopens is the other suppression
// row, and also the "a foreign close is followed by a fresh tick_failed"
// acceptance row: a false board means SOMETHING (another process's
// scheduler.started) closed the episode this process opened, so its next
// failure must re-open a NEW one — resetting Failures/Ticks, but never
// Consecutive, which counts the current run of failing ticks regardless of
// who closed what on the board.
func TestANonEmptySinceWithEpisodeOpenFalseReopens(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	for i := 0; i < 4; i++ {
		RecordFailure(s, h, errors.New("a"), &open, "")
	}
	openedAt := h.Since

	closedOpen := false
	if !RecordFailure(s, h, errors.New("b"), &closedOpen, "") {
		t.Fatalf("a re-open on a false board must journal")
	}

	if h.Since == openedAt || h.Since == "" {
		t.Fatalf("a re-open must stamp a NEW Since, got %q (was %q)", h.Since, openedAt)
	}
	if h.Failures != 1 || h.Ticks != 1 {
		t.Fatalf("a re-open must reset Failures/Ticks to (1, 1), got (%d, %d)", h.Failures, h.Ticks)
	}
	if h.Consecutive != 5 {
		t.Fatalf("Consecutive must NOT reset on a re-open, got %d, want 5", h.Consecutive)
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if got := countEvent(evs, events.SchedulerTickFailed); got != 2 {
		t.Fatalf("want two scheduler.tick_failed (the original episode plus the re-open), got %d", got)
	}
}

// -- the failed-write retry --------------------------------------------------

// TestAFailedWriteRetriesWithoutResettingFailuresAndTicks puts a DIRECTORY
// at the journal file's own path, so the real Store's write fails with
// EISDIR — a structural conflict, not a permission check, so it fails the
// same way for any user including CI's uid 0. Removing the directory lets
// the retry land.
func TestAFailedWriteRetriesWithoutResettingFailuresAndTicks(t *testing.T) {
	s := newHealthStore(t)
	path := s.JournalPath(config.SchedulerRunID)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	h := &TickHealth{}
	open := false

	if !RecordFailure(s, h, errors.New("a"), &open, "") {
		t.Fatalf("RecordFailure must report true even though the write failed")
	}
	if h.Since != "" {
		t.Fatalf("a failed write must leave Since empty, got %q", h.Since)
	}
	if h.Failures != 1 || h.Ticks != 1 {
		t.Fatalf("got Failures=%d Ticks=%d, want (1, 1)", h.Failures, h.Ticks)
	}

	if !RecordFailure(s, h, errors.New("b"), &open, "") {
		t.Fatalf("the retry must also report true")
	}
	if h.Since != "" {
		t.Fatalf("Since must still be empty while the write keeps failing")
	}
	if h.Failures != 2 || h.Ticks != 2 {
		t.Fatalf("the retry must NOT reset Failures/Ticks (same episode continuing), got (%d, %d)", h.Failures, h.Ticks)
	}

	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if !RecordFailure(s, h, errors.New("c"), &open, "") {
		t.Fatalf("the third attempt must also report true")
	}
	evs := journalEvents(t, s, config.SchedulerRunID)
	if len(evs) != 1 {
		t.Fatalf("once the journal became writable, want exactly one write on record, got %d", len(evs))
	}
	if h.Since != evs[0].TS {
		t.Fatalf("Since must be stamped from the record once it lands, got %q want %q", h.Since, evs[0].TS)
	}
	if h.Failures != 3 || h.Ticks != 3 {
		t.Fatalf("the landed write is still the SAME episode continuing, got (%d, %d), want (3, 3)", h.Failures, h.Ticks)
	}
}

// TestAFailedWriteFromANonEmptySinceClearsSinceOnFailure closes the one row
// the failed-write path above never exercises: every existing failed-write
// test enters record() with Since ALREADY empty. This one enters it with a
// non-empty Since, which is the only way the `else { h.Since = "" }` branch
// in RecordFailure (health.go) is provably reachable — deleting that branch
// survives every other test in this file, but diverges from the live
// interpreter on exactly this program:
//
//	fail(open=true) -> break journal -> fail(open=false) -> fail(open=true)
//	-> heal -> fail(open=true)
//
// Trace against the CORRECT code: step 1 writes and stamps a real Since.
// Step 3 (open=false) is a re-open, so suppression is bypassed regardless of
// Since; the write fails (EISDIR) and the else branch clears Since back to
// "". Step 4 (open=true) sees an EMPTY Since, so it is NOT suppressed either
// — it must attempt (and fail) another write, returning true.
//
// Delete the else branch and Since is left stuck at step 1's STALE value
// through the failed write in step 3. Step 4 then reads that stale
// non-empty Since with open=true and wrongly suppresses, returning false
// where the interpreter returns true, and the write it should have
// attempted (and which would have landed once healed) never happens:
// journalling one scheduler.tick_failed for the whole run instead of two.
func TestAFailedWriteFromANonEmptySinceClearsSinceOnFailure(t *testing.T) {
	s := newHealthStore(t)
	path := s.JournalPath(config.SchedulerRunID)
	h := &TickHealth{}
	open := true

	// 1. fail(open=true): the journal is healthy, so this write lands and
	// stamps a real, non-empty Since.
	if !RecordFailure(s, h, errors.New("a"), &open, "") {
		t.Fatalf("the first failure must journal")
	}
	if h.Since == "" {
		t.Fatalf("the first failure must have stamped a non-empty Since")
	}

	// 2. break the journal: a directory at the journal file's own path makes
	// the next write fail with EISDIR. Step 1's write already created a real
	// journal.jsonl FILE at this path (unlike the other failed-write tests,
	// which break the journal before any write ever lands), so it is set
	// aside by rename rather than deleted — its one event must still be on
	// record for the final count below — and a directory takes its place.
	backup := path + ".bak"
	if err := os.Rename(path, backup); err != nil {
		t.Fatalf("Rename (setting step 1's file aside): %v", err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	// 3. fail(open=false): a re-open on a false board bypasses suppression
	// regardless of Since, so this is the failed-write path entered with
	// Since NON-EMPTY — the row the rest of the suite never reaches.
	closedOpen := false
	if !RecordFailure(s, h, errors.New("b"), &closedOpen, "") {
		t.Fatalf("a re-open on a false board must journal (attempt), even though the write itself fails")
	}
	if h.Since != "" {
		t.Fatalf("a failed write must clear Since even when it started non-empty, got %q", h.Since)
	}

	// 4. fail(open=true): with Since correctly cleared by step 3, this must
	// NOT suppress — the mutant's stale Since instead suppresses it here and
	// returns false.
	if !RecordFailure(s, h, errors.New("c"), &open, "") {
		t.Fatalf("with Since correctly cleared by the prior failed write, this call must not suppress")
	}
	if h.Since != "" {
		t.Fatalf("Since must still be empty while the write keeps failing, got %q", h.Since)
	}

	// 5. heal: remove the directory and restore step 1's original file, so
	// the next write lands as an APPEND to the episode's first event rather
	// than starting a fresh journal that would lose it.
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove (the directory): %v", err)
	}
	if err := os.Rename(backup, path); err != nil {
		t.Fatalf("Rename (restoring step 1's file): %v", err)
	}

	// 6. fail(open=true): the write finally lands and stamps a fresh Since.
	if !RecordFailure(s, h, errors.New("d"), &open, "") {
		t.Fatalf("the healed write must journal")
	}
	if h.Since == "" {
		t.Fatalf("the healed write must have stamped a new, non-empty Since")
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if got := countEvent(evs, events.SchedulerTickFailed); got != 2 {
		t.Fatalf("want exactly two scheduler.tick_failed (step 1's landed write and step 6's healed retry), got %d", got)
	}
}

// -- recovery needs a RUN of clean ticks -------------------------------------

func TestRecoveryNeedsARunOfCleanTicks(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true
	for _, e := range []error{
		errors.New("a"), errors.New("b"), errors.New("c"), errors.New("d"), errors.New("e"),
	} {
		RecordFailure(s, h, e, &open, "")
	}
	lastError := h.LastError

	for i := 0; i < RecoveryTickLimit-1; i++ {
		if got := RecordRecovery(s, h, ""); got != 0 {
			t.Fatalf("clean tick %d (before the limit) must return 0, got %d", i, got)
		}
		if got := countEvent(journalEvents(t, s, config.SchedulerRunID), events.SchedulerTickRecovered); got != 0 {
			t.Fatalf("clean tick %d must write nothing, found %d recoveries", i, got)
		}
	}

	swallowed := RecordRecovery(s, h, "")
	if swallowed != 5 {
		t.Fatalf("the limit-th clean tick must return the episode's failure count (5), got %d", swallowed)
	}

	evs := journalEvents(t, s, config.SchedulerRunID)
	if countEvent(evs, events.SchedulerTickRecovered) != 1 {
		t.Fatalf("the limit-th clean tick must write exactly one recovery")
	}
	rec := evs[len(evs)-1]
	if got, ok := dataInt(rec.Data, "failures"); !ok || got != 5 {
		t.Fatalf("data[failures] = %v, want 5", rec.Data["failures"])
	}
	if got, _ := rec.Data["last_error"].(string); got != lastError {
		t.Fatalf("data[last_error] = %q, want %q", got, lastError)
	}
	if h.Consecutive != 0 || h.Failures != 0 || h.Healthy != 0 || h.Ticks != 0 || h.Since != "" || h.LastError != "" {
		t.Fatalf("recovery must reset every counter, got %+v", h)
	}
}

func TestAFailureBetweenCleanTicksResetsHealthyToZero(t *testing.T) {
	s := newHealthStore(t)
	h := &TickHealth{}
	open := true

	RecordFailure(s, h, errors.New("a"), &open, "")
	RecordRecovery(s, h, "")
	if h.Healthy != 1 {
		t.Fatalf("after one clean tick, Healthy = %d, want 1", h.Healthy)
	}

	RecordFailure(s, h, errors.New("b"), &open, "")
	if h.Healthy != 0 {
		t.Fatalf("a failing tick between clean ticks must reset Healthy, got %d", h.Healthy)
	}
}

// -- CloseStaleEpisode --------------------------------------------------------

func TestCloseStaleEpisodeClosesBothTheDomainAndALingeringUnscopedEpisode(t *testing.T) {
	s := newHealthStore(t)
	open := true
	RecordFailure(s, &TickHealth{}, errors.New("legacy"), &open, "") // pre-domain, un-scoped
	RecordFailure(s, &TickHealth{}, errors.New("rust broke"), &open, "rust")

	if !CloseStaleEpisode(s, "rust") {
		t.Fatalf("must report true: at least one episode was open")
	}

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if board.HealthFor("rust").Failing() {
		t.Fatalf("rust's own episode must be closed")
	}
	if board.HealthFor("").Failing() {
		t.Fatalf("the lingering un-scoped episode must also be closed")
	}
	if got := countEvent(journalEvents(t, s, config.SchedulerRunID), events.SchedulerTickRecovered); got != 2 {
		t.Fatalf("closing two episodes must write two recoveries, got %d", got)
	}
}

func TestCloseStaleEpisodeClosesOnlyTheDomainWhenNoUnscopedEpisodeLingers(t *testing.T) {
	s := newHealthStore(t)
	open := true
	RecordFailure(s, &TickHealth{}, errors.New("rust broke"), &open, "rust")

	if !CloseStaleEpisode(s, "rust") {
		t.Fatalf("must report true")
	}
	if got := countEvent(journalEvents(t, s, config.SchedulerRunID), events.SchedulerTickRecovered); got != 1 {
		t.Fatalf("only one open episode must write only one recovery, got %d", got)
	}
}

func TestCloseStaleEpisodeReportsFalseAndWritesNothingWhenNoneIsOpen(t *testing.T) {
	s := newHealthStore(t)

	if CloseStaleEpisode(s, "rust") {
		t.Fatalf("must report false when nothing is open")
	}
	if evs := journalEvents(t, s, config.SchedulerRunID); len(evs) != 0 {
		t.Fatalf("must write nothing, got %d events", len(evs))
	}
}

// TestCloseStaleEpisodeUnreadableBoardReturnsFalse gives store.Config a
// StateDir with an over-long path component (ENAMETOOLONG on stat), which
// is a kernel path-length limit rather than a permission check — the same
// call fails identically for an ordinary user and for CI's uid 0, where a
// chmod-based fixture would silently pass under root. Because the SAME
// failure that makes the board unreadable also makes the journal itself
// unreadable, there is no read-back to assert past the boolean: the false
// return, reached before CloseStaleEpisode's body ever calls record, is the
// whole proof that nothing was written.
func TestCloseStaleEpisodeUnreadableBoardReturnsFalse(t *testing.T) {
	base := t.TempDir()
	cfg := config.DefaultConfig(base)
	cfg.StateDir = base + "/" + strings.Repeat("a", 300)
	s := store.New(cfg, nil)

	if CloseStaleEpisode(s, "") {
		t.Fatalf("an unreadable board must return false")
	}
}

// -- scripted tick program ---------------------------------------------------
//
// ONE scripted tick program, rather than a battery of narrow scripts, exercises
// every behaviour this package's doc comment calls load-bearing and pins the
// resulting journal:
//
//   - one journalled record per EPISODE, not per failing tick (build's 20
//     consecutive failures, mirroring TestTwentyConsecutiveFailingTicksWrite
//     ExactlyOneTickFailed's own count);
//   - the flapping case — alternating fail/recover — collapsing to one open
//     episode rather than one event roughly every two ticks (infra's 50
//     cycles, mirroring TestFiftyAlternatingCyclesStayOneEpisode);
//   - the two tick_recovered emitters distinguished ONLY by the presence of
//     the "ticks" key: RecordRecovery's line (build, closed by
//     RecoveryTickLimit clean ticks) carries it, CloseStaleEpisode's two
//     lines (docs' own episode, and the lingering unscoped "" episode it
//     closes alongside it) do not;
//   - per-domain episode independence — "", build, infra and docs each keep
//     their own episode without one's activity opening, closing, or
//     suppressing another's.
//
// Two fields are checked loosely in the semantic assertions: "traceback" (Go
// has no traceback to capture at the point a tick's error is recorded, so only
// presence is asserted) and the type-name half of "error"/"last_error" (only
// the message SUFFIX after the first ": " is compared). The golden pins the
// error strings in full.

// dataInt reads an integer field of an event's Data: json.Number, int, int64
// or an integral float64.
func dataInt(d map[string]any, k string) (int64, bool) {
	switch t := d[k].(type) {
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		if t == float64(int64(t)) {
			return int64(t), true
		}
	}
	return 0, false
}
