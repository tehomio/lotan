// Package compact resets the supervisor's own pane, and briefs whatever
// comes up in its place.
//
// Everything else in the scheduler reaches DOWN: the tick spawns worker panes,
// reads them, culls them. This package reaches UP, into the home pane the
// loop was started from — the pane holding the agent that is supposed to be
// supervising the fleet. That agent is the one part of the fleet whose
// context is never recycled: a worker pane lives for one bead and is reaped,
// while the supervisor reads every tick report for as long as the loop runs
// and needed exactly one of them — the last. The loop is a separate process
// that survives a reset, so it does to the pane what the pane cannot do to
// itself: type the reset verb, wait for the terminal to come back, and type
// one line naming what a fresh context cannot re-derive — what finished
// since the last reset, and that the loop is still running.
//
// THREE TRIGGERS. A closed bead is a checkpoint: the exact moment a whole
// run's context — its pull request, its journal, its diff — stops being
// worth anything. The token ceiling is the backstop for a stretch of ticks
// where nothing closes, measured by a configured probe (MeasureTokens). An
// edited runbook is not about size at all: a supervisor that read its
// instructions once, at the start of a session that then ran for hours,
// keeps working from what it read, and only a reset makes it read the new
// text (see internal/prompts for how the change is detected).
//
// THIS IS NOT COMPACTION. Nothing here summarises a context or asks an
// agent to; it resets and re-briefs.
package compact

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

// NonceEnv is the env var the token probe reads to tell the session it
// should be measuring from any other the same agent has open on the same
// repository: it holds the marker the most recent brief typed into the
// pane, so a probe can look for a session containing it. Empty before the
// first reset — a probe that finds it empty has nothing to disambiguate
// with and must fall back on its own.
const NonceEnv = "TEVEL_SCHEDULER_COMPACT_NONCE"

// NoncePrefix is how the marker is written into the brief. It has to
// survive being typed as one line of prose into an agent's prompt and read
// back out of whatever the agent persists, so it is deliberately plain text
// with no shell or markup significance.
const NoncePrefix = "reset-marker"

// beadClosedKind is the scheduler.Action.Kind a bead close is reported
// under — the "bead-closed" literal, which internal/scheduler
// itself writes bare rather than through a shared exported constant (see
// internal/scheduler/shared.go).
const beadClosedKind = "bead-closed"

// Trigger is why a reset is due. Tokens is 0 unless a probe measured it.
type Trigger struct {
	Reason string
	Tokens int
	// Prompts is the supervisor-prompt fingerprint this reset would settle,
	// when that is what triggered it. Carried on the trigger rather than
	// re-read afterwards because the file may be edited again between the
	// two, and adopting a reading nobody acted on is how the second edit
	// goes unnoticed.
	Prompts string
}

// Settle is what watching a pane's viewport for a while established.
//
// Two answers rather than one, because "it never stopped moving" and "it
// could not be read" mean opposite things to the caller — see
// Compactor.sampleUntilStable.
type Settle struct {
	// Stable is true when two consecutive reads were byte-identical.
	Stable bool
	// Readable is true when at least one read succeeded, so Stable is a
	// statement about the pane rather than about our ability to look at it.
	Readable bool
}

// Outcome is what one reset attempt did, for the loop's stderr and the
// journal.
type Outcome struct {
	Reason  string
	Tokens  int
	Nonce   string
	Closed  []string
	Settled bool
	Sent    bool
	Errors  []string
}

// Describe renders Outcome as one line for the loop's stderr and the
// conductor's notify seam — and ONLY there: this rendered line is not what
// the journal records. On the sent branch the compactor journals the same
// fields separately, unchanged by this method; on the not-sent branch it
// journals nothing, so this line is the only record of what happened.
//
// The reason, the joined error list and the joined finished list are
// rendered with %q. Most of what reaches those three did not originate
// here — tracker bead ids, an operator-supplied reset reason, pane ids, and
// error text surfaced by the multiplexer or by a failed subprocess — so all
// three interpolations are quoted at this site, unconditionally.
// Deliberately not at the sites that build the reason or append to Errors: a
// field escaped only where it is constructed stays escaped only for as long
// as every later contributor knows that it must be, whereas escaping here
// covers whatever they add without their knowing. That rule holds with no
// per-value exception, so the compile-time "nothing" this substitutes for
// an empty finished list is quoted too — not because that literal is
// untrusted, but because a site that decided per value would be a site a
// contributor could be wrong about.
//
// Quoted but NOT capped, which is half of the convention
// process.CommandResult.Describe follows — that method caps each operand to
// a fixed number of code points first, and then quotes. The asymmetry is
// deliberate. These three operands grow with the number of things that
// happened, not with the length of any one captured stream: beads closed
// since the last reset, and steps of a single reset that failed. A cap
// would spend that growth by dropping whole entries off the end of the
// joined error list, on the branch an operator reads precisely because
// something went wrong. A long line on this seam is tedious to read; a line
// silently missing its last error is misleading to act on.
//
// An error entry may already hold a quoted process.CommandResult.Describe
// line, and the join is then quoted a second time here. That costs
// legibility rather than safety: the second pass cannot undo the first, but
// it does escape the first pass's escapes, so an ESC already rendered as
// \x1b reaches the seam as \\x1b — on the not-sent branch, where the text
// is what the operator is trying to read. Accepted at that price, because
// the alternative is for this site to decide which entries were escaped
// already, which is the per-value judgement the paragraph above avoids.
func (o Outcome) Describe() string {
	if !o.Sent {
		return fmt.Sprintf("home pane NOT reset (%q): %q", o.Reason, strings.Join(o.Errors, "; "))
	}
	finished := "nothing"
	if len(o.Closed) > 0 {
		finished = strings.Join(o.Closed, ", ")
	}
	settled := ""
	if !o.Settled {
		settled = " (pane never settled; briefed anyway)"
	}
	return fmt.Sprintf(
		"home pane reset and briefed (%q) — finished since the last reset: %q%s",
		o.Reason, finished, settled,
	)
}

// Compactor decides when the home pane is reset, and performs the reset.
//
// One instance per ATTACHED fleet, not per loop process: a headless fleet —
// one a conductor serves with no tab attached to it — has no supervisor
// pane to reset and no Compactor at all. A conductor serving several
// attached fleets holds one instance per domain, each pinned to that
// domain's own home pane and keeping its own cooldown/nonce/prompts-reading
// under Domain (see loadOnce).
//
// Deliberately stateful in memory: closed accumulates the beads seen
// closing across ticks, so a bead that closes during a cooldown is named by
// the next brief instead of being dropped. That state is not durable — a
// reload re-exec starts a fresh accumulator and forgets the closes it had
// not yet reported; accepted, because the beads themselves stay closed in
// `bd` either way. What IS journalled is the reset itself — the cooldown
// clock and the nonce have to survive a re-exec, or a loop that reloads
// mid-cooldown resets the pane again the moment it comes up.
type Compactor struct {
	config config.Config
	mux    multiplexer.Client
	store  *store.Store

	// homePaneID is the pane this instance resets — supplied by the caller
	// rather than read from the multiplexer, because there is no longer
	// exactly one home pane to discover: a conductor serving several attached
	// fleets holds one Compactor per domain, each pointed at its own.
	homePaneID string
	// domain is the fleet this instance serves. "" is the legacy,
	// single-fleet reading — see loadOnce and model.Compaction.
	domain string

	runner process.Runner
	clock  func() time.Time
	sleep  func(seconds float64)

	nonceSource func() string
	pid         int
	// env is the EXPLICIT, CALLER-SUPPLIED environment the token probe is
	// run with — REQUIRED, never an os.Environ() fallback.
	//
	// Defaulting to the process environment would drag the scheduler's
	// entire environment — Vault and AWS credentials included — through the
	// probe's Runner seam (bead tevel-fmq0o). That is the defect this
	// field's requiredness exists to close: New refuses a nil Env outright rather than resolving it
	// to the process environment. internal/process/
	// options_env_guard_test.go holds this rule (and its sibling on never
	// formatting a whole process.Options) module-wide.
	env map[string]string
	// notify is where a probe or journal failure goes — the loop passes its
	// stderr writer. A seam rather than an import of the CLI's writer: this package is
	// called BY the CLI, and reaching back into it for an output helper
	// would be a cycle.
	notify func(string)

	// closed holds the beads observed closing since the last reset, in
	// first-seen order, each once.
	closed []string

	// loaded, lastAt/hasLastAt, nonce and promptsSupervisor are the cooldown
	// clock and last marker, read from the journal on first use so a
	// re-exec inherits them, then kept current in memory. See loadOnce.
	loaded            bool
	lastAt            time.Time
	hasLastAt         bool
	nonce             string
	promptsSupervisor string

	// probeFailureReported is the last probe-failure detail reported to
	// notify, so a probe that cannot answer is reported once per loop
	// rather than once per tick.
	probeFailureReported string
}

// Options is everything New can be given beyond its three required
// collaborators (config, the multiplexer, store, which New carries
// positionally, matching the New(opts Options) convention elsewhere — e.g.
// internal/scheduler.New).
//
// Every field left at its zero value resolves, in New, to a documented
// default — EXCEPT Env, which has no default at all. See Env's own doc
// comment for why.
type Options struct {
	HomePaneID string
	Domain     string
	// Runner nil resolves to process.Default.
	Runner process.Runner
	// Clock nil resolves to events.Utcnow.
	Clock func() time.Time
	// Sleep nil resolves to a real time.Sleep.
	Sleep func(seconds float64)
	// NonceSource nil resolves to worker.NewSpawnToken — four bytes
	// of crypto/rand as lower hex, which is the shape a nonce needs;
	// reused rather than re-derived.
	NonceSource func() string
	// PID nil resolves to os.Getpid().
	PID *int
	// Env is the token probe's environment — REQUIRED. A nil Env is a
	// constructor error, not an os.Environ() fallback: see the Compactor.env
	// field's own doc comment for why. A per-call addition on top of this
	// (the nonce) is what measureTokens layers on, which the rule permits.
	Env map[string]string
	// Notify nil resolves to a no-op.
	Notify func(string)
}

// New builds a Compactor, resolving every nil seam in opts to the default
// its documented default — except Env, which New refuses rather
// than defaults. See Options.Env.
func New(cfg config.Config, client multiplexer.Client, runStore *store.Store, opts Options) (*Compactor, error) {
	if opts.Env == nil {
		return nil, errs.Schedulerf(
			"compact: New: Env is required — an explicit, caller-supplied environment map, " +
				"never an os.Environ() fallback (bead tevel-fmq0o; see " +
				"internal/process/options_env_guard_test.go)",
		)
	}
	runner := opts.Runner
	if runner == nil {
		runner = process.Default
	}
	clock := opts.Clock
	if clock == nil {
		clock = events.Utcnow
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = realSleep
	}
	nonceSource := opts.NonceSource
	if nonceSource == nil {
		nonceSource = worker.NewSpawnToken
	}
	pid := os.Getpid()
	if opts.PID != nil {
		pid = *opts.PID
	}
	notify := opts.Notify
	if notify == nil {
		notify = func(string) {}
	}
	return &Compactor{
		config:      cfg,
		mux:         client,
		store:       runStore,
		homePaneID:  opts.HomePaneID,
		domain:      opts.Domain,
		runner:      runner,
		clock:       clock,
		sleep:       sleep,
		nonceSource: nonceSource,
		pid:         pid,
		env:         opts.Env,
		notify:      notify,
	}, nil
}

// realSleep is the default Sleep seam: time.Sleep over a seconds count.
func realSleep(seconds float64) {
	time.Sleep(time.Duration(seconds * float64(time.Second)))
}

// -- the loop's entry point -------------------------------------------------

// AfterTick notes what the tick did, then resets the home pane if one is
// due.
//
// Called by the loop rather than from inside a tick, and that placement is
// the safeguard: a hand-run tick — which an operator may well run from an
// ordinary shell, or from a pane that is not an agent at all — never types
// anything into anybody's terminal. Only the loop that a supervisor started
// for itself does.
func (c *Compactor) AfterTick(report *scheduler.TickReport) *Outcome {
	if !c.config.Compact.Enabled {
		return nil
	}
	c.noteClosed(report)
	trigger := c.trigger(report.PromptsSupervisor)
	if trigger == nil {
		return nil
	}
	outcome := c.reset(report, *trigger, true)
	if outcome.Sent && trigger.Prompts != "" {
		// Only once the reset actually landed. Adopting the reading on a
		// deferral (a busy pane, a failed write) would mark an edit dealt
		// with by a session that never re-read it — the one way this
		// trigger can silently miss the change it exists for.
		c.adoptPrompts(trigger.Prompts)
	}
	return &outcome
}

// ResetNow resets the home pane on somebody's explicit say-so.
//
// The hand-driven path behind `shachar compact`, and the reason it
// exists is that this is the one mechanism in the package whose effect an
// operator cannot see coming: the triggers fire between ticks, in a
// detached process, into a pane. Being able to make it happen once, on
// purpose, is how you find out whether the reset line and skill command are
// bound to something the agent in there actually understands.
//
// Neither the cooldown nor a trigger applies — the operator IS the
// trigger — and check_busy is false: on this path the pane is busy BY
// CONSTRUCTION (an agent that runs this command is mid-turn while it runs
// it), so a deferral would make the hand-driven path the one case that
// never works. The reset still lands, because the caller asked for it with
// the pane in front of them.
//
// supervisorPrompts settles the runbook reading too, when the caller has
// one to hand — a hand reset re-reads the runbook exactly as an automatic
// one does, so leaving it pending would reset the pane again on the next
// tick for a change this reset already resolved.
func (c *Compactor) ResetNow(reason string, report *scheduler.TickReport, supervisorPrompts string) Outcome {
	outcome := c.reset(report, Trigger{Reason: reason}, false)
	if outcome.Sent && supervisorPrompts != "" {
		c.loadOnce()
		c.adoptPrompts(supervisorPrompts)
	}
	return outcome
}

// noteClosed accumulates the beads this tick saw close.
//
// Read off the report's own actions rather than off the board, because by
// the time anything here looks the runs are reaped and archived: the tick
// that reports a close is the last one that can name it.
func (c *Compactor) noteClosed(report *scheduler.TickReport) {
	for _, action := range report.Actions {
		if action.Kind == beadClosedKind && action.RunID != "" {
			if !slices.Contains(c.closed, action.RunID) {
				c.closed = append(c.closed, action.RunID)
			}
		}
	}
}

// -- deciding -----------------------------------------------------------

// trigger is the reason to reset, or nil. Ordered cheapest and most certain
// first: a closed bead is free to check and beyond argument; an edited
// runbook is a few small file hashes the tick has already done; the token
// probe is a subprocess, and it runs only when neither of the others has
// already settled it.
func (c *Compactor) trigger(supervisorPrompts string) *Trigger {
	c.loadOnce()
	if c.inCooldown() {
		return nil
	}
	if len(c.closed) > 0 && c.config.Compact.OnBeadClosed {
		beads := strings.Join(c.closed, ", ")
		return &Trigger{
			Reason:  fmt.Sprintf("%d bead(s) closed: %s", len(c.closed), beads),
			Prompts: c.pendingPrompts(supervisorPrompts),
		}
	}
	pendingPrompts := c.pendingPrompts(supervisorPrompts)
	if pendingPrompts != "" {
		return &Trigger{
			Reason:  "the supervisor's runbook was edited since this fleet last read it",
			Prompts: pendingPrompts,
		}
	}
	tokens := c.MeasureTokens()
	threshold := c.config.Compact.TokenThreshold
	if tokens != nil && *tokens >= threshold {
		return &Trigger{
			Reason: fmt.Sprintf("context is %d tokens, at or past %d", *tokens, threshold),
			Tokens: *tokens,
		}
	}
	return nil
}

// pendingPrompts is the runbook reading this fleet has not acted on yet, or
// "".
//
// Also called on the bead-close path, and that is not incidental: a reset
// is a reset whatever prompted it, and the new session reads the new
// runbook either way. Not recording that would leave the fingerprint
// pending and reset the pane a second time on the next tick for a change
// the previous reset had already resolved.
//
// Seeding is prompts.Prompts.SupervisorChangedFrom's responsibility, and it
// is why this cannot be a bare inequality — a fleet with no reading on
// record has nothing to have changed from.
func (c *Compactor) pendingPrompts(supervisorPrompts string) string {
	if supervisorPrompts == "" {
		return ""
	}
	current := prompts.Prompts{Supervisor: supervisorPrompts}
	if !current.SupervisorChangedFrom(c.promptsSupervisor) {
		c.seedPrompts(supervisorPrompts)
		return ""
	}
	return supervisorPrompts
}

// seedPrompts records a first reading, which is a baseline rather than a
// change.
//
// Without it the first tick after this feature ships resets a supervisor
// that has just started the loop, for an edit nobody made. Journalled
// rather than kept in memory so a re-exec inherits it — the process that
// notices an edit is often not the one that was running when it landed.
func (c *Compactor) seedPrompts(supervisorPrompts string) {
	if c.promptsSupervisor != "" || supervisorPrompts == "" {
		return
	}
	c.adoptPrompts(supervisorPrompts)
}

// adoptPrompts records the reading this fleet has now acted on.
//
// A store.Record failure here cannot be returned: AfterTick's declared
// signature has no error return. A failed journal write here is not a
// plausible-but-wrong domain value a caller could mistake for a real one,
// so it degrades — notified, matching loadOnce's own failure handling
// below — rather than taking the process down. The in-memory reading is
// still adopted regardless: this process is authoritative for its own
// lifetime (see loadOnce), and only a re-exec would lose an unwritten
// journal entry, at which point loadOnce's own failure-tolerant read
// defaults to the safe "cooling down" answer anyway.
func (c *Compactor) adoptPrompts(supervisorPrompts string) {
	if _, err := c.store.Record(config.SchedulerRunID, events.SchedulerPromptsSeen, map[string]any{
		"supervisor": supervisorPrompts,
		"domain":     c.domain,
	}, events.ActorScheduler); err != nil {
		c.notify(fmt.Sprintf("could not journal the runbook reading: %v", err))
	}
	c.promptsSupervisor = supervisorPrompts
}

// inCooldown reports whether the last reset is still within
// config.Compact.CooldownSeconds.
func (c *Compactor) inCooldown() bool {
	cooldown := c.config.Compact.CooldownSeconds
	if cooldown <= 0 || !c.hasLastAt {
		return false
	}
	return c.clock().Sub(c.lastAt).Seconds() < cooldown
}

// MeasureTokens is the supervisor's context size per the configured probe,
// or nil.
//
// nil covers every way the answer is unknown — no probe configured, the
// probe failed, the probe printed something that is not a count — and they
// are all the same policy: an unknown size is never evidence of a large
// one, so nothing is reset on the strength of it. A probe that cannot
// answer is reported once per loop, not once per tick (see
// reportProbeFailure).
//
// It runs from the REPO ROOT, and a probe named by a relative path is
// resolved against that root rather than left to the process's own cwd —
// which is not the root when the loop was launched through a task runner
// that chose a working directory of its own.
func (c *Compactor) MeasureTokens() *int {
	argv := c.config.Compact.TokensCommand
	if len(argv) == 0 {
		return nil
	}
	program := argv[0]
	if !filepath.IsAbs(program) {
		candidate := filepath.Join(c.config.RepoRoot, program)
		if _, err := os.Stat(candidate); err == nil {
			resolved := make([]string, len(argv))
			resolved[0] = candidate
			copy(resolved[1:], argv[1:])
			argv = resolved
		}
	}

	// RULE 1: merged is built from c.env — the EXPLICIT, CALLER-SUPPLIED
	// environment New required — with the nonce added on top. No
	// whole-environment source reaches this Options.Env, only c.env itself
	// and a per-call addition, which is exactly what the charter permits.
	merged := make(map[string]string, len(c.env)+1)
	maps.Copy(merged, c.env)
	merged[NonceEnv] = c.nonce

	result, err := c.runner.Run(argv, process.Options{Cwd: c.config.RepoRoot, Env: merged})
	if err != nil {
		c.reportProbeFailure(err.Error())
		return nil
	}
	return c.parseTokens(result.Stdout)
}

// parseTokens is the count a probe printed — its last non-empty line, as an
// integer.
//
// The LAST line, so a probe is free to be chatty on the way to its answer,
// and a strict base-10 integer (strconv.ParseInt), because "not a
// number" and "zero" are different facts: a probe that prints a diagnostic
// where a count was expected must not read as an empty context.
func (c *Compactor) parseTokens(stdout string) *int {
	var lines []string
	for line := range strings.Lines(stdout) {
		if s := strings.TrimSpace(line); s != "" {
			lines = append(lines, s)
		}
	}
	if len(lines) == 0 {
		c.reportProbeFailure("printed nothing")
		return nil
	}
	last := lines[len(lines)-1]
	n, err := strconv.ParseInt(last, 10, 64)
	if err != nil {
		c.reportProbeFailure(fmt.Sprintf("printed %q, which is not a token count", last))
		return nil
	}
	tokens := int(n)
	return &tokens
}

// reportProbeFailure notifies detail, once per distinct detail — a probe
// that is not installed would otherwise write the same line to stderr every
// tick for as long as the fleet runs.
func (c *Compactor) reportProbeFailure(detail string) {
	if c.probeFailureReported == detail {
		return
	}
	c.probeFailureReported = detail
	c.notify(fmt.Sprintf("context probe %s: %s", strings.Join(c.config.Compact.TokensCommand, " "), detail))
}

// -- performing ---------------------------------------------------------

// reset waits for a quiet pane, types the reset, waits again, types the
// brief.
//
// ORDER MATTERS and the failure policy differs at every step.
//
// Before anything is typed, the pane has to be quiet (when checkBusy is
// set): a reset verb typed into an agent that is mid-turn is not a reset,
// it is queued and arrives as a prompt, so the context is not dropped and
// the brief behind it then explains a reset that never happened to an agent
// that still remembers everything. Positive evidence of activity — a
// viewport that is still changing — therefore defers the whole thing to
// the next tick, which costs nothing: the accumulated closes are still
// accumulated and no cooldown has started. Note the asymmetry with
// unreadable: a dump that fails is not evidence of a busy pane, so it
// proceeds. Only something we actually saw moving holds the reset back.
//
// If the reset line does not go in, nothing else may, for the same reason
// and with the same consequence: the next tick tries again against a pane
// whose context was never touched.
//
// Once it HAS gone in, the brief is sent whatever the second settle said —
// a supervisor whose context just went blank with no explanation is worse
// off than one briefed a second early.
//
// checkBusy=false skips the first wait entirely — see ResetNow, whose
// caller is necessarily mid-turn.
func (c *Compactor) reset(report *scheduler.TickReport, trigger Trigger, checkBusy bool) Outcome {
	outcome := Outcome{Reason: trigger.Reason, Tokens: trigger.Tokens}
	paneID := c.homePaneID

	if checkBusy {
		before := c.sampleUntilStable(paneID, &outcome, "before the reset")
		if before.Readable && !before.Stable {
			outcome.Errors = append(outcome.Errors, fmt.Sprintf(
				"%s is still repainting, so its agent is mid-turn — a reset typed now would "+
					"arrive as a prompt; deferring to a later tick", paneID,
			))
			return outcome
		}
	}

	if err := c.mux.WriteChars(paneID, c.config.Compact.ResetLine); err != nil {
		outcome.Errors = append(outcome.Errors, fmt.Sprintf("could not type the reset line into %s: %v", paneID, err))
		return outcome
	}

	outcome.Settled = c.sampleUntilStable(paneID, &outcome, "while it reset").Stable
	outcome.Nonce = c.nonceSource()
	outcome.Closed = append([]string{}, c.closed...)
	brief := c.ComposeBrief(report, outcome.Closed, outcome.Nonce)
	if err := c.mux.WriteChars(paneID, brief); err != nil {
		// The reset has already landed, so the context is gone either way.
		// Recorded rather than retried: the pane is a fresh agent with no
		// brief, which is a state the report has to name.
		outcome.Errors = append(outcome.Errors, fmt.Sprintf("reset %s but could not brief it: %v", paneID, err))
	}

	outcome.Sent = true
	if _, err := c.store.Record(config.SchedulerRunID, events.SchedulerCompacted, map[string]any{
		"reason":  outcome.Reason,
		"tokens":  outcome.Tokens,
		"nonce":   outcome.Nonce,
		"closed":  outcome.Closed,
		"settled": outcome.Settled,
		"pane_id": paneID,
		"errors":  nonNil(outcome.Errors),
		"domain":  c.domain,
	}, events.ActorScheduler); err != nil {
		// See adoptPrompts' doc comment for why this degrades (notify) rather
		// than taking the process down: the reset already landed either way,
		// so this is a durability failure, not a decision any caller could
		// read as a domain answer.
		c.notify(fmt.Sprintf("reset %s but could not journal it: %v", paneID, err))
	}
	c.closed = nil
	c.nonce = outcome.Nonce
	c.lastAt = c.clock()
	c.hasLastAt = true
	return outcome
}

// sampleUntilStable samples the pane's viewport until two consecutive reads
// match.
//
// The same two-identical-reads test the stall check makes, and it rests on
// the same observation about agent TUIs: one that is working repaints its
// own footer, and one that is waiting does not. Both callers here want that
// signal, for opposite purposes — "is it busy, so leave it alone" before
// the reset, and "has it finished coming back" after it.
//
// Stable and Readable are two separate answers because the callers need
// them apart. A pane that never stops moving and a pane that cannot be
// read are both "not stable", but only the first is evidence about the
// agent; conflating them would let a broken dump-screen masquerade as a
// permanently busy supervisor, which is the reading that would silently
// stop this mechanism from ever firing.
//
// Bounded by settle_timeout_seconds, and a timeout is not an error in
// itself: what it means is decided by the caller. With either duration at
// zero this does not look at all — Readable is false and Stable is false,
// which is the documented "send immediately, without looking".
func (c *Compactor) sampleUntilStable(paneID string, outcome *Outcome, phase string) Settle {
	poll := c.config.Compact.SettlePollSeconds
	timeout := c.config.Compact.SettleTimeoutSeconds
	if poll <= 0 || timeout <= 0 {
		return Settle{Stable: false, Readable: false}
	}
	waited := 0.0
	var previous string
	havePrevious := false
	for waited < timeout {
		c.sleep(poll)
		waited += poll
		screen, err := c.mux.DumpScreen(paneID)
		if err != nil {
			outcome.Errors = append(outcome.Errors, fmt.Sprintf("could not read %s %s: %v", paneID, phase, err))
			return Settle{Stable: false, Readable: false}
		}
		if havePrevious && screen == previous {
			return Settle{Stable: true, Readable: true}
		}
		previous = screen
		havePrevious = true
	}
	return Settle{Stable: false, Readable: true}
}

// -- the brief ----------------------------------------------------------

// ComposeBrief is the one line typed into the pane once it has come back.
//
// ONE line, because that is what a pane can be told: WriteChars collapses
// whitespace and sends a single carriage return, since a TUI agent reads
// Enter as SUBMIT and a multi-line message would submit its first line and
// type the rest into the next prompt.
//
// It leads with the harness's own way of loading the runbook — so the
// agent reads its instructions and this brief in one turn — and then says
// only what a fresh context cannot re-derive. It deliberately does NOT
// restate the board: `status` does that, better and more recently, and a
// brief that pasted a run table would re-teach the supervisor the habit
// the reset exists to break.
//
// report is nil on the hand-driven path, where there is no tick to
// describe. The clauses that would have quoted it are then simply absent
// rather than filled with zeroes: "0 pane(s) are working" is a claim, and
// an untrue one, where saying nothing sends the reader to `status` — which
// is where the brief sends them anyway.
func (c *Compactor) ComposeBrief(report *scheduler.TickReport, closed []string, nonce string) string {
	compact := c.config.Compact
	fleet := ""
	if report != nil && report.HomeTab != "" {
		fleet = report.HomeTab + " "
	}
	parts := make([]string, 0, 6)
	if compact.SkillCommand != "" {
		parts = append(parts, compact.SkillCommand)
	}
	parts = append(parts, fmt.Sprintf("[%s %s]", NoncePrefix, nonce))
	parts = append(parts, fmt.Sprintf(
		"The scheduler loop reset this %spane on purpose: its context had served its purpose. "+
			"The loop is STILL RUNNING as pid %d — do NOT start another one, and do not run a "+
			"tick against it.",
		fleet, c.pid,
	))
	if len(closed) > 0 {
		parts = append(parts, fmt.Sprintf("Finished since the last reset: %s.", strings.Join(closed, ", ")))
	} else {
		parts = append(parts, "Nothing finished since the last reset.")
	}
	if report != nil {
		parts = append(parts, fmt.Sprintf("%d pane(s) were working as of the tick that reset you.", report.Active))
	}
	// config.Program: the supervisor reading this drives the fleet with shachar.
	parts = append(parts, "Re-derive the fleet from a fresh `"+config.Program+
		" status` rather than from anything you think you remember, report it, and go back to "+
		"watching the loop's output.")
	if report != nil && len(report.Questions) > 0 {
		parts = append(parts, fmt.Sprintf(
			"%d question(s) are waiting on you — `%s questions`.",
			len(report.Questions), config.Program,
		))
	}
	return strings.Join(parts, " ")
}

// -- durable bits -------------------------------------------------------

// loadOnce reads the cooldown clock and last marker out of the journal,
// once.
//
// Read through model.RunState.CompactedFor / model.RunState.PromptsSeenFor,
// keyed by c.domain, rather than off the scalar fields directly: domain ""
// falls back to those same scalars inside the accessor, which is what lets
// a journal written before this instance's domain existed — or by a
// single-fleet, pre-domain build — keep its cooldown instead of reading as
// never-reset.
//
// Only this process writes them, so after the first read memory is
// authoritative. Failure is tolerated in the direction that resets LATER,
// not sooner: an unreadable journal leaves the cooldown looking unstarted,
// which is the one wrong answer that can reset a pane twice, so a failure
// is reported and treated as "cooling down" for this tick.
func (c *Compactor) loadOnce() {
	if c.loaded {
		return
	}
	state, err := c.store.LoadRun(config.SchedulerRunID)
	if err != nil {
		c.notify(fmt.Sprintf("could not read the scheduler journal: %v", err))
		c.lastAt = c.clock()
		c.hasLastAt = true
		return
	}
	c.loaded = true
	compaction := state.CompactedFor(c.domain)
	if at, ok := events.ParseTS(compaction.At); ok {
		c.lastAt = at
		c.hasLastAt = true
	} else {
		c.hasLastAt = false
	}
	c.nonce = compaction.Nonce
	c.promptsSupervisor = state.PromptsSeenFor(c.domain).Supervisor
}

// nonNil returns v, or a non-nil empty slice of the same type when v is
// nil — the same idiom internal/scheduler/types.go's own nonNil uses for
// TickReport.Document's list fields, re-derived here rather than imported
// because it is unexported there. Outcome.Errors is nil whenever a reset
// never appends an error, and json.Marshal renders a nil slice as `null`
// where the journalled payload should always carry `[]` (bead run's AC 1),
// even though nothing reads this key today.
func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}
