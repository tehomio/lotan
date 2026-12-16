// Serving the fleet: the reconcile, its failure episode, the fan-out to its
// followers, and the supervisor-pane reset.
//
// Everything here is survivable. A tick that throws costs its own episode and
// nothing else; the only thing that stops the process is the fail-fast in
// recordFailure, and that one is about the SUPERVISOR rather than about the
// fleet it serves.
//
// The blank line below keeps this header out of package-doc position:
// conductor.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package conductor

import (
	"fmt"

	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/health"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/term"
)

// serve reconciles the one fleet and reports it.
//
// Survivable unless NO tick has ever worked: a tick that throws costs its own
// episode and nothing else, and the process-level fail-fast keeps meaning "this
// supervisor never started", not "the fleet is broken". The returned error is
// that fail-fast and nothing else — a caller that sees a nil error here has NOT
// been told the service succeeded, only that the process may keep going.
// Whether the tick threw is c.lastFailed[reg.Domain].
//
// The ownership domain is resolved through scheduler.OwningDomain directly
// rather than through the conductor's own one-line delegation, so this file
// compiles independently of the arm that declares that method.
func (c *Conductor) serve(reg fleets.Registration, homePaneID *string, budget *int) error {
	domain := reg.Domain
	owns := scheduler.OwningDomain(c.Config, reg.Domain)
	c.owners[domain] = owns

	// Held as a POINTER because health.RecordFailure and
	// health.RecordRecovery mutate it, and the episode has to survive from one
	// service to the next.
	tickHealth, ok := c.healths[domain]
	if !ok {
		tickHealth = &health.TickHealth{}
		c.healths[domain] = tickHealth
	}

	context := scheduler.FleetContext{
		Domain:     domain,
		TabBase:    reg.TabBase,
		HomePaneID: homePaneID,
		// The fleet's own cutoff, stated by attach; nil is the global one.
		MaxPriority: reg.MaxPriority,
		Throttle:    c.orders,
	}

	report, err := c.fleet.Tick(&context, budget)
	if err != nil {
		// On the FATAL service too: recordFailure returns the fail-fast
		// error rather than panicking, so lastFailed is still set and the
		// fan-out document still written, and a follower sees a final TICK
		// FAILED document. That is the one-document-per-service invariant
		// publishFailure exists to hold — the outage's last service is the
		// one its watchers most need written down, and a bounded --max-ticks
		// follower is counting documents.
		fatal := c.recordFailure(tickHealth, err, owns)
		c.lastFailed[domain] = true
		c.publishFailure(domain, *tickHealth)
		return fatal
	}

	c.lastFailed[domain] = false
	c.kept[domain] = report.KeptRunIDs
	tickHealth.EverSucceeded = true
	c.anySuccess = true
	if failures := health.RecordRecovery(c.Store, tickHealth, owns); failures > 0 {
		// stderr, not stdout: a recovering tick is a SUCCESSFUL tick and must
		// look exactly like any other on the stream that carries one document
		// per service.
		c.Seams.Notify(fmt.Sprintf("ticks recovered after %d failed tick(s)", failures))
	}

	// Order kept deliberately. No state depends on it — swapping the
	// two changes only whether a compactor's stderr note lands before or after
	// this tick's stdout document — so nothing here will fail if it is
	// "tidied", and an operator reading two interleaved streams would notice
	// before any test did.
	c.publish(domain, report)
	c.compact(domain, owns, homePaneID, &report)
	c.syncSupervisorSkill(report.PromptsSupervisorSkill)
	return nil
}

// recordFailure books one failing tick against this domain's episode, and
// returns the error the PROCESS should die on — nil in every other case.
//
// The fail-fast is about the PROCESS, and a conductor that has reconciled any
// fleet at all is a supervisor. Only a conductor that has never got a single
// fleet through dies on this, which is why it is checked against c.anySuccess
// and not against this domain's own health alone.
//
// The board is read here rather than trusted: episodeOpen is nil — NOT false —
// when the board will not load, because "cannot read" is not evidence that the
// episode closed, and health.RecordFailure's suppression treats an unknown
// board as still-open for exactly that reason. Any error from LoadBoard is
// "cannot read": LoadBoard returns one error type for every failure.
func (c *Conductor) recordFailure(tickHealth *health.TickHealth, err error, domain string) error {
	var episodeOpen *bool
	if board, boardErr := c.Store.LoadBoard(); boardErr == nil {
		failing := board.HealthFor(domain).Failing()
		episodeOpen = &failing
	}
	opened := health.RecordFailure(c.Store, tickHealth, err, episodeOpen, domain)
	if tickHealth.Unhealed() && !c.anySuccess {
		return err
	}
	if opened {
		c.Seams.Notify(health.Detail(err))
	}
	return nil
}

// publish fans a SUCCESSFUL service out to this domain's followers, and prints
// it here.
func (c *Conductor) publish(domain string, report scheduler.TickReport) {
	// One typed Document feeds both halves: its struct order IS the --json
	// order, and the stream record carries the same value.
	fanOut(c, domain, c.Seams.Render(report, c.Verbose), report.Document())
}

// publishFailure fans a FAILED service out the same way a successful one is
// fanned out.
//
// A tick that threw is still a service, and it still owes its watchers a
// document — otherwise the one-document-per-service invariant holds only for
// the process that happens to be conducting. In the deployment this module
// exists for, that process is headless: its stdout goes nowhere, and a tab
// attached as a FOLLOWER would simply stop updating for the whole outage,
// which is the one moment its reader most needs to be told something. Two
// further things ride on it: a follower counts the payloads it prints, so a
// bounded --max-ticks follower could never finish while its domain was
// failing, and a follower cannot observe a failure that was never written
// down.
//
// This ADDS a stream append; it does not move the render. The conductor's own
// stdout is unchanged — same payload, same text, same order — so a
// single-fleet loop's stream stays byte-identical to what it has always
// printed.
func (c *Conductor) publishFailure(domain string, tickHealth health.TickHealth) {
	fanOut(c, domain, RenderFailure(tickHealth), NewFailureDocument(tickHealth))
}

// reportDocument is the closed set of typed --json documents a service fans
// out: a successful tick's [scheduler.TickReportDocument] or a failed one's
// [FailureDocument]. Each is a struct whose declaration order IS the --json
// key order. Constraining [fanOut]'s document to this union is what refuses a
// Go map at compile time — a map's keys would print sorted, silently losing
// that order — where a parameter typed `any` was guarded only by a comment.
type reportDocument interface {
	scheduler.TickReportDocument | FailureDocument
}

// fanOut appends one document to this domain's stream, and prints it here.
//
// Both, always: this process's own stdout stays exactly what a
// single-fleet loop has always printed — same payload, same text, same
// order. A follower's pane shows text re-rendered from the stream, not a
// copy of what this wrote; see Seams.Emit for the --json key-order
// asymmetry. Neither half may cost the fleet a reconcile — the append's
// error becomes a note and nothing more.
//
// Seams.Emit returns nothing, so a failing emit cannot be suppressed here (a
// loop that survived every reconcile failure only to die because its stdout
// closed would be the worse outcome): a binder that can fail owes its own
// handling, and this seam's contract is that it does not report failure back
// here.
//
// Both halves take the SAME typed document, so there is no second shape to keep
// in step with it. Seams.Emit observes key order, and the document's struct
// declaration order is the --json order. The stream record nests the same value
// under "report": election.AppendReport sorts the record's own top-level keys
// (ts, domain, report, text), while the nested document keeps its struct order.
// No reader depends on the nested order: Follow decodes a line generically and
// re-emits the decoded value, whose keys then print sorted, and the stream has
// no other in-repo consumer. A Go map must never be passed as document: its
// keys would print sorted, not in --json order, so document is constrained to
// [reportDocument], the closed set of typed documents, and a map does not
// compile there. That is why fanOut is a function rather than a method: Go
// methods cannot take type parameters.
//
// The text is scrubbed HERE, once, before either half sees it — the leader's
// counterpart of the follower's scrub in Conductor.Follow. The seam owns it
// rather than trusting each renderer: a Render binder is not obliged to
// scrub, and RenderFailure interpolates the tick's error text, which can carry
// tracker or worker text verbatim. Scrubbing before the append means the
// stream never holds a sequence this build would have refused to print;
// ScrubTerminalText is a fixed point, so the follower's second pass over it
// is a no-op.
func fanOut[D reportDocument](c *Conductor, domain, text string, document D) {
	text = term.ScrubTerminalText(text)
	record := map[string]any{
		"ts":     events.FormatTS(events.Utcnow()),
		"domain": domain,
		"text":   text,
		"report": document,
	}
	if err := election.AppendReport(
		ReportsStreamPath(c.StateDir, domain), record, election.DefaultMaxBytes,
	); err != nil {
		// The fan-out is for watchers; losing it must never cost the fleet a
		// reconcile.
		c.Seams.Notify(fmt.Sprintf("could not append %s report: %v", domain, err))
	}
	c.Seams.Emit(document, text, c.AsJSON)
}

// compact sends the tick's human-gate notice, then lets this fleet's
// compactor act on the tick, and never lets either stop the loop.
//
// The notices come FIRST and for EVERY fleet: report.HumanGateNotice and then
// report.CloseoutNotice (each independent of the other), when non-empty, go
// out through Seams.Notify exactly once per tick (the CLI's notify is also
// logged at WARN), before the headless early return, the
// compactor build and the reset/alert step. A headless fleet, a fleet whose
// pane was dropped, and a fleet with [compact] disabled have no home pane to
// alert, and the notice is how their new human-gated parks still reach a
// person; an attached fleet gets it in addition to the home-pane alert.
//
// Only for an ATTACHED fleet, and built HERE — during a service, from the pane
// this rotation's snapshot just confirmed — rather than at startup, which is
// why a fleet that attaches later gets a compactor without a restart. A
// headless fleet has no supervisor terminal to reset and never reaches the
// builder at all; its questions surface through status and questions instead,
// which is where an unattended fleet's are read anyway.
//
// The build is never fatal. Seams.MakeCompactor can fail — a pane that went
// between the snapshot and this call, a builder that cannot reach zellij — and
// that becomes one notify line and a fleet served without a home-pane reset,
// because a supervisor terminal that will not clear is not a reason to stop
// reconciling. Compactor.AfterTick returns no error at all
// (compact.Compactor.AfterTick collects its own failures into the Outcome it
// describes), so there is nothing to catch around it.
//
// The home-pane alert follows the reset, through the same compactor — the one
// keyed by this registration's domain and bound to its pane, so a park is
// announced in the home pane of the fleet that owns it — and ONLY when
// AfterTick returned nil. A tick that attempted a reset (sent or refused) is
// never alerted: the line would be typed mid-reset or into a just-briefed
// pane. The park is not lost; it stays in the next tick's report.HumanGated
// until an alert is journaled for it.
func (c *Conductor) compact(domain, owns string, homePaneID *string, report *scheduler.TickReport) {
	if report.HumanGateNotice != "" {
		c.Seams.Notify(report.HumanGateNotice)
	}
	if report.CloseoutNotice != "" {
		c.Seams.Notify(report.CloseoutNotice)
	}
	if homePaneID == nil {
		return
	}
	existing, held := c.compactors[domain]
	compactor := existing.compactor
	if !held || existing.paneID != *homePaneID {
		built, err := c.Seams.MakeCompactor(c.Config, c.Store, *homePaneID, owns)
		if err != nil {
			c.Seams.Notify(fmt.Sprintf("%s: home-pane reset unavailable: %v", domain, err))
			return
		}
		c.compactors[domain] = compactorEntry{paneID: *homePaneID, compactor: built}
		compactor = built
	}
	if outcome := compactor.AfterTick(report); outcome != nil {
		c.Seams.Notify(outcome.Describe())
		return
	}
	if alert := compactor.AlertHumanGated(report); alert != nil {
		c.Seams.Notify(alert.Describe())
	}
}
