// Package health is the durable record of a failing tick.
//
// The conductor's own reconcile loop keeps the whole fleet ticking; this
// package is what makes a tick that throws SURVIVABLE and LEGIBLE rather than
// merely survivable. It is deliberately not a fifth pane marker alongside
// NEEDS INPUT / BLOCKED / EXHAUSTED / STALLED: those are all facts about a
// RUN, each stamped on that run's own pane and tab at retitle. A failing tick
// has no run and no pane — it is the phase machinery itself throwing, before
// any run-shaped work happens — so it belongs to the family of facts about
// the SUPERVISING PROCESS: scheduler.started / scheduler.reloaded /
// scheduler.reload_refused, recorded against the never-archived "_scheduler"
// run. events.SchedulerTickFailed and events.SchedulerTickRecovered are two
// more members of that family, and model.SchedulerHealth / Board.HealthFor
// are how they surface on the board.
//
// THE PAIR IS WRITTEN ONCE PER FAILURE EPISODE, NOT ONCE PER FAILING TICK.
// journal.Append re-reads the whole file under its lock to compute the next
// seq, and the "_scheduler" journal is never archived — an event every
// 30-second tick would make every later append to that journal progressively
// more expensive, and would bloat the one journal Store.LoadBoard replays on
// every phase of every tick. Two events per episode is bounded; one per tick
// is not. The accepted cost: if the error text CHANGES mid-episode, the
// journal keeps the first one it managed to write — the live error is still
// on stdout every tick and lands in the recovery event's "last_error".
//
// An episode is not over at the first tick that gets through; it is over
// after RecoveryTickLimit ticks in a row get through. One good tick was too
// weak a demonstration: under a tick that alternates fail, succeed, fail,
// succeed, one good tick per cycle closed the episode and the very next
// failure opened a new one, so the pair was written about once every two
// ticks — the exact per-tick growth this rule exists to prevent, MEASURED AT
// 100 EVENTS FOR 50 CYCLES before this rule existed. The bound this buys,
// stated as a bound: a tick_failed cannot be written while an episode is
// open, and an episode cannot close without RecoveryTickLimit clean ticks in
// a row, so successive tick_failed events are at least RecoveryTickLimit+1
// ticks apart for any failure pattern within a single, uninterrupted loop
// process. Under strict alternation the whole flapping stretch is one
// episode.
//
// There is exactly one way an episode ends without being a recovery or a
// failure pattern, and it does not threaten the bound: an operator ends it. A
// new loop starting and a hand-run tick both close one early (see
// CloseStaleEpisode), and both happen at HUMAN frequency — a relaunch, a
// one-shot reconcile — so neither can produce the per-tick growth the rule
// exists to prevent. The failing loop re-opens on its next failing tick and
// the bound runs again from there.
//
// AN UNREADABLE BOARD IS DELIBERATELY NOT A SECOND EXCEPTION, because it is
// the one that could run at tick frequency. A caller that cannot distinguish
// "no episode" from "cannot read" must report the board as still-open rather
// than a false CLOSED, and RecordFailure's suppression treats an unknown
// board as still-open for exactly that reason. Answering "closed" there costs
// one tick_failed per failing tick for as long as the board stays unreadable.
// Staying quiet still costs nothing an operator can use: the episode's FIRST
// failure is journalled before Since is set, so it is on record either way,
// and the live error is on stdout every tick regardless.
//
// The two emitters of scheduler.tick_recovered — RecordRecovery and
// CloseStaleEpisode — carry DISTINCT payloads, and that asymmetry is load
// bearing, not an oversight to "fix". RecordRecovery's payload carries
// "failures" out of "ticks", so a cold reader can tell a loop that was down
// solid from one that flapped; CloseStaleEpisode's carries neither "ticks"
// nor a real "failures" count (always 0, because the process closing the
// episode never counted its ticks). The MISSING "ticks" key is what
// distinguishes the two emitters to a cold reader, and it must stay missing.
//
// This package adds no caller of its own: a sibling package holds one
// TickHealth per domain and wires RecordFailure / RecordRecovery around each
// domain's own tick, and a one-shot reconcile command wires CloseStaleEpisode
// around itself, for the domains that rotation actually got a tick through.
package health

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// UnhealedTickLimit is how many failures in a row a loop that has NEVER
// completed a tick may survive before it is treated as unable to start at
// all.
//
// The loop must survive a TRANSIENT failure on its first tick — an operator
// relaunching after a crash meets a lock file and must not thereby abandon
// the live panes they came back to reconcile. But a first tick that fails
// and keeps failing is not transient: started outside the pane multiplexer,
// pointed at an unusable state dir, a required binary missing from PATH —
// conditions that cannot heal in-process, where surviving forever is an
// infinite loop that reconciles nothing and never says why.
//
// A COUNT, deliberately, and not a reading of the board. model.Board's
// notion of an active run is journal-derived lifecycle: a fleet killed with
// the machine leaves unreaped run.claimed records, so a stale board reads as
// a live fleet — which would defeat exactly the never-reconciling loop this
// bound exists to stop. What IS observable from inside the loop, without
// trusting anything, is whether it has ever once worked — so that is what is
// asked.
//
// Three: two retries is enough for a lock or a hiccup, and at the default
// 30-second interval it bounds a doomed start to about a minute.
const UnhealedTickLimit = 3

// RecoveryTickLimit is how many ticks in a row must get through before a
// failure episode is over.
//
// The package doc comment has why an episode does not end at the first clean
// tick and states the bound this buys; K is the rate knob inside it, and
// what choosing K trades is this. Quietness: the worst case is a failure
// every K+1 ticks, which keeps one episode open forever and writes 2 events
// per K+1 ticks — against one per tick before this rule existed. Latency: a
// genuinely recovered loop is reported recovered K ticks late, and a status
// read keeps showing the episode for that span. Raising K buys the first and
// pays the second; there is no third effect.
//
// That this happens to equal UnhealedTickLimit is COINCIDENCE — that limit
// answers when to DIE, this one when to stop WRITING, and nothing
// recommends moving them together. A constant and not a config key,
// deliberately, for the same reason UnhealedTickLimit is one.
const RecoveryTickLimit = 3

// TickHealth is how the loop's own ticks are going, for the life of this
// process.
//
// Deliberately MUTABLE — a pointer receiver on the recorders below — unlike
// every frozen type in internal/model, because this is per-process scratch
// state the loop carries tick to tick, not a durable fact: the durable facts
// are the two journal events this package writes. Losing this to a restart
// is fine; the journal is what a revived process reads instead. That
// per-process lifetime is also why RecordRecovery cannot be the only thing
// that closes an episode — a loop that dies while failing never reaches it,
// so model's own fold closes an open episode on scheduler.started too.
type TickHealth struct {
	Consecutive int
	Since       string
	LastError   string
	// EverSucceeded latches: a loop that got going once is a supervisor for
	// as long as it lives, however badly a later tick goes.
	EverSucceeded bool
	// Failures counts failing ticks in the CURRENT episode — the successes
	// of a flapping loop included, unlike Consecutive, which resets on every
	// success.
	Failures int
	// Healthy counts ticks in a row that have got through since the last
	// failing one, counted only while an episode is open. Reaching
	// RecoveryTickLimit closes it.
	Healthy int
	// Ticks counts every tick the current episode has spanned, failing and
	// successful alike — Failures out of Ticks is what tells a cold reader a
	// flapping loop from one that was down solid.
	Ticks int
}

// Failing reports whether the current run of ticks is failing right now.
func (h TickHealth) Failing() bool { return h.Consecutive > 0 }

// InEpisode reports whether a scheduler.tick_failed this process wrote is
// still open.
//
// NOT the same thing as Failing. Failing is about the current run of ticks —
// "the last tick threw". InEpisode is about the JOURNAL — between two
// failures of a flapping loop the loop is not failing right now, but its
// episode is still open, and that gap is the whole point of the
// once-per-episode rule (package doc comment).
func (h TickHealth) InEpisode() bool { return h.Failures > 0 }

// Unhealed reports that this loop never started working, and has stopped
// being given the benefit of the doubt.
//
// See UnhealedTickLimit for why this — and not the board, and not the tick
// ordinal — is what makes a failure fatal.
func (h TickHealth) Unhealed() bool {
	return !h.EverSucceeded && h.Consecutive >= UnhealedTickLimit
}

// Describe renders one line: the error's type and the first line of its
// message, falling back to the bare type name when the message strips to
// empty.
//
// The message is trimmed with strings.TrimSpace, cut at its first line break
// of any kind (term.IsLineBreak: "\n", a lone "\r", NEL, U+2028 and the
// rest of the line-break set), and scrubbed with
// term.ScrubTerminalText, because it reaches the operator's terminal and a
// line break or escape left inside it would not stay one line
// (tevel-m9zu6.178).
//
// A NIL ERROR RENDERS AS THE EMPTY STRING, exactly as its sibling Detail(nil)
// does, and the agreement between the two is the point: they are the two
// halves of one scheduler.tick_failed record (RecordFailure files Describe
// under "error" and Detail under "traceback"), so a nil that renders one way
// here and another way there would put two different readings of the same
// error into one event. Before this guard existed, err.Error() below was
// reached unconditionally and Describe(nil) PANICKED with a nil pointer
// dereference while Detail(nil) returned "" — inside the one package whose
// whole contract is never to be the reason the loop dies. No caller passes a
// nil today (internal/conductor's recordFailure, the only caller, is reached
// only from inside an `if err != nil`), but RecordFailure is exported, takes
// a plain nil-able error, and applies no nil check of its own before calling
// this and Detail on it, so nothing but the guard below stands between the
// next ordinary `if err := tick(); ...; RecordFailure(s, h, err, ...)`
// wrapper and a dead loop.
//
// A nil interface has no type and no message — %T prints "<nil>" and there is
// nothing to strip — so there is no type name worth reporting and "<nil>"
// would only be a spelling of "nothing was passed". The empty string says that
// without inventing a type. It is not operator-observable (a nil error is a
// caller bug, not a tick outcome).
//
// Only a nil interface is covered. A non-nil interface holding a typed nil
// pointer still calls that type's Error(), and panics if it dereferences —
// that is the caller's bug at the THROW site and cannot be distinguished here.
func Describe(err error) string {
	if err == nil {
		return ""
	}
	first := term.ScrubTerminalText(term.FirstLine(strings.TrimSpace(err.Error())))
	name := strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
	if first == "" {
		return name
	}
	return name + ": " + first
}

// Detail renders the full chain behind a failing tick's error: one link per
// line, walked via errors.Unwrap, deepest last, with trailing whitespace (unicode.IsSpace) trimmed.
//
// Go has no traceback to capture at the point a tick's error is recorded.
// The journal KEY this is filed under is "traceback" regardless, so the fold
// that replays the journal and any reader of it agree on which field carries
// this. A caller that wants an actual stack has to capture one at the THROW site
// (e.g. by wrapping with a type that records runtime.Callers) and make it
// visible through Unwrap/Error; this function only walks whatever chain it
// is given.
//
// Nil-safe by construction — the loop below simply never runs — and Describe
// agrees with it: both render a nil error as the empty string. See Describe's
// own doc comment for why that answer.
func Detail(err error) string {
	var lines []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		lines = append(lines, e.Error())
	}
	return strings.TrimRightFunc(strings.Join(lines, "\n"), unicode.IsSpace)
}

// RecordFailure counts the failing tick, journals the EPISODE it belongs to,
// and reports whether it did.
//
// domain stamps the episode this failure belongs to — see model.Health for
// why one board-level episode stops being enough once a conductor
// round-robins several domains through one loop. The empty string is the
// un-scoped fleet, so every caller that predates per-domain health keeps
// writing exactly what it always did. TickHealth itself stays per-process
// scratch state; a conductor serving several domains holds one instance PER
// domain and passes that domain's own name here, the same way it would pass
// that domain's own episodeOpen reading (model.Board.HealthFor) for it.
//
// Only the first failure of an episode is journalled — see the package doc
// comment for why a per-tick event is unbounded. Every failure still counts
// toward Consecutive and updates LastError, so the loop's own stdout report
// always has the current number and the current one-line error to print.
//
// episodeOpen is the caller's reading of the BOARD, and it is THREE-VALUED:
// a non-nil true means the journal still shows the episode this process
// opened, a non-nil false means it does not, and nil means
// the board could not be read at all. Suppression needs both Since and
// episodeOpen. Since alone is not enough because another process's
// scheduler.started closes the episode out from under a still-failing loop
// (package doc comment). The board alone is not enough either, because the
// journal write below swallows its own error: a first failure whose write
// did not land leaves Since empty AND the board closed, and the retry must
// happen. Retrying until one write lands costs nothing in journal size,
// because the writes that are retried are exactly the ones that appended
// nothing.
//
// nil SUPPRESSES EXACTLY AS true DOES: an unknown board is not evidence that
// the episode closed, and treating it as one is the only route by which this
// event's frequency could reach one per tick. The package doc comment has
// why that is the safe answer for legibility too.
//
// A re-open on a false board starts a NEW episode, so it starts new
// counters: Since is about to become the new episode's opening timestamp,
// and Failures/Ticks describe the same episode Since does or they describe
// nothing. The failed-write retry path deliberately does NOT reset —
// a write that never landed leaves Since empty and is still the same episode
// continuing. Consecutive never resets here either: it counts failing ticks
// in a row, and neither a foreign close nor a failed write interrupts that
// run.
//
// The return value is what makes the loop's own stderr report
// episode-bounded the same way this event is: true exactly when a
// scheduler.tick_failed was attempted for this failure.
func RecordFailure(
	s *store.Store, h *TickHealth, err error, episodeOpen *bool, domain string,
) bool {
	h.Consecutive++
	h.Healthy = 0
	h.LastError = Describe(err)
	suppressed := h.Since != "" && (episodeOpen == nil || *episodeOpen)
	if h.Since != "" && !suppressed {
		h.Failures, h.Ticks = 0, 0
	}
	h.Failures++
	h.Ticks++
	if suppressed {
		return false
	}
	rec, ok := record(s, events.SchedulerTickFailed, map[string]any{
		"error":     h.LastError,
		"traceback": Detail(err),
		"domain":    domain,
	})
	if ok {
		h.Since = rec.TS
	} else {
		h.Since = ""
	}
	return true
}

// RecordRecovery counts a clean tick, and closes the episode once
// RecoveryTickLimit of them run in a row.
//
// The return value is how many of the episode's ticks failed — 0 BOTH when
// nothing was open AND when the episode is not over yet. That is what keeps
// a conductor's "recovered after N failed tick(s)" line firing exactly once,
// at close, rather than on every intervening good tick.
//
// One good tick is too weak a demonstration that the loop is actually
// working again — see the package doc comment for why the episode instead
// ends only after a run of RecoveryTickLimit clean ticks in a row.
//
// domain names the episode being closed, the same way it names the one
// RecordFailure opens — see that function for why it defaults to "".
func RecordRecovery(s *store.Store, h *TickHealth, domain string) int {
	h.Consecutive = 0
	if !h.InEpisode() {
		return 0
	}
	h.Ticks++
	h.Healthy++
	if h.Healthy < RecoveryTickLimit {
		return 0
	}
	failures, ticks := h.Failures, h.Ticks
	record(s, events.SchedulerTickRecovered, map[string]any{
		"failures":   failures,
		"ticks":      ticks,
		"last_error": h.LastError,
		"domain":     domain,
	})
	h.Consecutive, h.Failures, h.Healthy, h.Ticks = 0, 0, 0, 0
	h.Since, h.LastError = "", ""
	return failures
}

// CloseStaleEpisode closes whatever failure episode the board shows for
// domain — the recovery path for a one-shot reconcile that got a tick
// through for a loop that is otherwise gone.
//
// RecordRecovery cannot serve here: it closes the episode THIS PROCESS
// opened, and a one-shot reconcile has no TickHealth and no episode of its
// own. The episode it is closing belongs to a loop that is gone.
//
// Without this, the operator's documented next move after a loop dies
// mid-episode — reconcile once by hand — succeeds indefinitely while the
// board keeps reporting the last tick on record as a failure with nothing
// reconciling since. This is exactly the recovery path that signal was built
// for.
//
// domain defaults to "", the un-scoped fleet, matching every caller that
// predates per-domain health. When a caller DOES pass a domain, this closes
// up to TWO episodes, not one: domain's own (the ordinary case) and, if the
// board still shows one open, a lingering ""-domain episode too. That second
// half is for exactly one scenario — a journal written before per-domain
// health existed left whatever was open under the un-scoped domain, because
// the code that wrote it had no other domain to write; a conductor now
// serving domain explicitly must still be able to close what a pre-upgrade
// loop left open, or that legacy episode is stuck forever with nothing left
// to ever journal it a recovery.
//
// An unreadable board returns false and writes nothing — see the package doc
// comment for why an unreadable board is deliberately NOT treated as a
// second, closable episode. store.Store.LoadBoard already folds in the same
// tolerant handling its own callers rely on for a transient state-dir
// failure; this is a backstop on a path whose failure would otherwise strand
// the operator, not a claim that catching more here would be free.
func CloseStaleEpisode(s *store.Store, domain string) bool {
	board, err := s.LoadBoard()
	if err != nil {
		return false
	}
	closed := closeEpisode(s, board, domain)
	if domain != "" && closeEpisode(s, board, "") {
		closed = true
	}
	return closed
}

// closeEpisode writes domain's own scheduler.tick_recovered, if it has an
// episode open, and reports whether it did.
//
// *** THIS IS ONE OF THE TWO tick_recovered EMITTERS, AND ITS PAYLOAD MUST
// STAY DISTINCT FROM RecordRecovery's (criterion 5). *** RecordRecovery's
// payload carries "failures" AND "ticks"; this one carries "failures"
// (always 0, because the process closing the episode never counted its
// ticks) and deliberately NO "ticks" KEY AT ALL. The missing "ticks" key IS
// the discriminator a cold reader uses to tell the two emitters apart — a
// loop that was down solid or flapped, reported by RecordRecovery, versus an
// operator's one-shot tick closing somebody else's episode, reported here.
// Do not add "ticks": 0 here, and do not collapse the two emitters into one
// helper with an optional field: the day they are merged the missing key
// stops being able to say anything.
func closeEpisode(s *store.Store, board model.Board, domain string) bool {
	h := board.HealthFor(domain)
	if !h.Failing() {
		return false
	}
	record(s, events.SchedulerTickRecovered, map[string]any{
		"failures":   0,
		"last_error": h.Error,
		"domain":     domain,
	})
	return true
}

// record journals event, but never becomes the reason the loop stops.
//
// This package exists on the path that must survive a throwing tick, so its
// own journal write must not become a new way to die. On an error from
// s.Record it writes "could not journal <event>: <err>" to stderr, ignoring
// any error from THAT write in turn — a failing stderr (a broken pipe when
// the loop's output is piped somewhere that went away, a full disk) would
// otherwise escape and kill the loop from inside the code whose entire job
// is to keep it alive — and returns ok=false.
func record(s *store.Store, event string, data map[string]any) (events.Event, bool) {
	rec, err := s.Record(config.SchedulerRunID, event, data, events.ActorScheduler)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "could not journal %s: %v\n", event, err)
		return events.Event{}, false
	}
	return rec, true
}
