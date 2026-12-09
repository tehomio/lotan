// The `pause` subcommand: an operator pause on admission.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

const pauseSubcommand = "pause"

// pauseEveryFleet is how a pause with an empty Domain is named on every
// operator-facing line.
const pauseEveryFleet = "every fleet"

// The scope values of a pausePayload.
const (
	pauseScopeGlobal = "global"
	pauseScopeDomain = "domain"
)

type pauseFlags struct {
	clear   bool
	status  bool
	note    string
	hasNote bool
}

// pauseContext is the collaborator set every pause operation shares, shaped
// after focusContext and for the same reason: it is assembled once, in
// runPauseSubcommand, so no call site can swap the adjacent same-typed
// streams.
type pauseContext struct {
	store  *store.Store
	board  model.Board
	asJSON bool
	stdout io.Writer
	stderr io.Writer
}

// pausePayload is one pause in the --json output of `pause` and in the
// `pauses` list of `status --json`. Active is the number of runs in the
// pause's scope that hold a pane.
type pausePayload struct {
	Scope  string `json:"scope"`
	Domain string `json:"domain"`
	SetBy  string `json:"set_by"`
	SetAt  string `json:"set_at"`
	Note   string `json:"note"`
	Active int    `json:"active"`
}

func runPauseSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	values, code, parsed := parsePauseFlags(argv, stdout, stderr)
	if !parsed {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	st := store.New(cfg, nil)
	board, err := st.LoadBoard()
	if err != nil {
		return admissionError(stderr, err)
	}
	pause := pauseContext{store: st, board: board, asJSON: opts.json, stdout: stdout, stderr: stderr}
	return pause.execute(values)
}

func parsePauseFlags(argv []string, stdout, stderr io.Writer) (pauseFlags, int, bool) {
	var values pauseFlags
	fs := newSubcommandFlags(pauseSubcommand)
	fs.BoolVar(&values.clear, "clear", false, "lift every pause")
	fs.BoolVar(&values.status, "status", false, "show the pauses without changing them")
	fs.StringVar(&values.note, "note", "", "why")
	if code, ok := parseRootReported(fs, pauseSubcommand, argv, pauseUsage, pauseParserUsage, stdout, stderr); !ok {
		return values, code, false
	}
	if code, ok := refuseRootExtras(fs, 0, stderr); !ok {
		return values, code, false
	}
	values.hasNote = fs.Changed("note")
	if values.status && (values.clear || values.hasNote) {
		scrubbedPrintf(stderr, "%s: --status is read-only and takes no other option\n", config.Program)
		pauseParserUsage(stderr)
		return values, exitUsage, false
	}
	return values, exitOK, true
}

func (c pauseContext) execute(values pauseFlags) int {
	if values.clear {
		return c.clear(values.note)
	}
	if values.status {
		return c.status()
	}
	return c.setGlobal(values.note)
}

// setGlobal pauses every fleet, or reports the pause already standing.
func (c pauseContext) setGlobal(note string) int {
	if existing, ok := pauseFor(c.board.Pauses, ""); ok {
		if c.asJSON {
			return c.emitPauses(c.board, c.board.Pauses)
		}
		scrubbedPrintf(c.stdout, "already paused every fleet (set by %s at %s)\n", existing.SetBy, existing.SetAt)
		c.globalStateLines()
		return exitOK
	}
	if code := c.record(events.PauseSet, map[string]any{"set_by": admissionActor(), "note": note}); code != exitOK {
		return code
	}
	if c.asJSON {
		return c.emitAfter()
	}
	scrubbedPrintf(c.stdout, "paused every fleet: no new work will be admitted; runs in flight keep draining and lost runs are still revived\n")
	c.globalStateLines()
	return exitOK
}

func (c pauseContext) globalStateLines() {
	if held := len(c.board.SlotHolders()); held > 0 {
		scrubbedPrintf(c.stdout, "  %d run(s) currently hold a pane\n", held)
	} else {
		scrubbedPrintf(c.stdout, "  drained — no run holds a pane\n")
	}
	for _, p := range c.board.Pauses {
		if p.Domain != "" {
			scrubbedPrintf(c.stdout, "  %s (set by %s at %s)\n", legacyPauseLine(p), p.SetBy, p.SetAt)
		}
	}
	scrubbedPrintf(c.stdout, "  %s pause --clear resumes admission\n", config.Program)
}

// clear lifts every pause, the fleet-wide one and any domain-scoped pause an
// earlier binary recorded. Its output is text even under --json, as focus
// --clear's was.
func (c pauseContext) clear(note string) int {
	reason := note
	if reason == "" {
		reason = "cleared by hand"
	}
	return c.clearAll(reason)
}

// clearAll records one pause.cleared per scope in journal order: no domain key
// for the fleet-wide pause, the scope's domain for a leftover scoped one.
func (c pauseContext) clearAll(reason string) int {
	if len(c.board.Pauses) == 0 {
		if _, err := fmt.Fprintln(c.stdout, "no pause is set"); err != nil {
			return exitUsage
		}
		return exitOK
	}
	for _, p := range c.board.Pauses {
		data := map[string]any{"reason": reason}
		if p.Domain != "" {
			data[events.PauseDomainKey] = p.Domain
		}
		if code := c.record(events.PauseCleared, data); code != exitOK {
			return code
		}
	}
	scrubbedPrintf(c.stdout, "cleared %d pause(s) (%s); every fleet admits new work from its next tick\n", len(c.board.Pauses), strings.Join(pauseScopes(c.board.Pauses), ", "))
	return exitOK
}

// status lists every pause and writes nothing.
func (c pauseContext) status() int {
	pauses := c.board.Pauses
	if c.asJSON {
		return c.emitPauses(c.board, pauses)
	}
	if len(pauses) == 0 {
		if _, err := fmt.Fprintln(c.stdout, "no pause is set — every fleet admits new work"); err != nil {
			return exitUsage
		}
		return exitOK
	}
	for _, p := range pauses {
		if p.Domain == "" {
			scrubbedPrintf(c.stdout, "paused: every fleet\n")
		} else {
			scrubbedPrintf(c.stdout, "%s\n", legacyPauseLine(p))
		}
		scrubbedPrintf(c.stdout, "  set by %s at %s\n", p.SetBy, p.SetAt)
		if p.Note != "" {
			scrubbedPrintf(c.stdout, "  %s\n", p.Note)
		}
		if held := pauseActive(c.board, p); held > 0 {
			scrubbedPrintf(c.stdout, "  %d run(s) hold a pane\n", held)
		} else {
			scrubbedPrintf(c.stdout, "  drained — no run holds a pane\n")
		}
	}
	return exitOK
}

// record appends one pause record to the scheduler journal.
func (c pauseContext) record(event string, data map[string]any) int {
	if _, err := c.store.Record(config.SchedulerRunID, event, data, events.ActorScheduler); err != nil {
		return admissionError(c.stderr, err)
	}
	return exitOK
}

// emitAfter prints, under --json, every pause in effect after the command.
func (c pauseContext) emitAfter() int {
	board, err := c.store.LoadBoard()
	if err != nil {
		return admissionError(c.stderr, err)
	}
	return c.emitPauses(board, board.Pauses)
}

func (c pauseContext) emitPauses(board model.Board, pauses []model.Pause) int {
	emitTo(c.stdout, c.stderr, pausePayloads(board, pauses), "", true)
	return exitOK
}

// pausePayloads renders pauses as their JSON list, [] when there are none.
func pausePayloads(board model.Board, pauses []model.Pause) []pausePayload {
	out := make([]pausePayload, 0, len(pauses))
	for _, p := range pauses {
		scope := pauseScopeDomain
		if p.Domain == "" {
			scope = pauseScopeGlobal
		}
		out = append(out, pausePayload{Scope: scope, Domain: p.Domain, SetBy: p.SetBy, SetAt: p.SetAt, Note: p.Note, Active: pauseActive(board, p)})
	}
	return out
}

// pauseActive counts the runs in p's scope that hold a pane: every slot
// holder for a pause on every fleet, the domain's own for a fleet pause.
func pauseActive(board model.Board, p model.Pause) int {
	if p.Domain == "" {
		return len(board.SlotHolders())
	}
	return len(board.ForDomain(p.Domain).SlotHolders())
}

// pauseFor finds the pause whose Domain is domain ("" is every fleet).
func pauseFor(pauses []model.Pause, domain string) (model.Pause, bool) {
	for _, p := range pauses {
		if p.Domain == domain {
			return p, true
		}
	}
	return model.Pause{}, false
}

// pauseScopes names each pause in journal order: every fleet, or its domain.
func pauseScopes(pauses []model.Pause) []string {
	names := make([]string, 0, len(pauses))
	for _, p := range pauses {
		if p.Domain == "" {
			names = append(names, pauseEveryFleet)
		} else {
			names = append(names, p.Domain)
		}
	}
	return names
}

// legacyPauseLine names a domain-scoped pause an earlier binary recorded.
func legacyPauseLine(p model.Pause) string {
	return "legacy scoped pause " + p.Domain + " (cleared by pause --clear)"
}

func pauseParserUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` pause [-h] [--clear] [--status] [--note NOTE]
`); err != nil {
		return
	}
}

func pauseUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` pause [-h] [--clear] [--status] [--note NOTE]

Stop admitting new work while the runs in flight drain. The pause covers the
whole fleet.

options:
  -h, --help   show this help message and exit
  --clear      lift every pause, including a domain-scoped pause an earlier
               binary recorded
  --status     show the pauses without changing them
  --note NOTE  why — recorded in the journal
`); err != nil {
		return
	}
}
