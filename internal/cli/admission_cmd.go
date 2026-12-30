package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/term"
)

const focusSubcommand = "focus"

// newAdmissionBeads is a narrow construction seam: the epic drain add and
// drain allow are the admission command paths which contact the tracker.
var newAdmissionBeads = func(cfg config.Config) beads.Client {
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

// recordFocusAllowance journals one focus.bead_allowed — a seam so a test
// can fail the write partway through a multi-bead --allow.
var recordFocusAllowance = func(st *store.Store, data map[string]any) (events.Event, error) {
	return st.Record(config.SchedulerRunID, events.FocusBeadAllowed, data, events.ActorScheduler)
}

// focusLockedHook runs while focus admission is locked, after the checks
// passed and before focus.set is appended — a test seam for interleaving a
// concurrent focus inside the critical section.
var focusLockedHook = func() {}

// scrubbedPrintf formats one complete line and writes it through
// term.ScrubTerminalText, the repo's terminal-escaping convention. Focus
// lines interpolate tracker-supplied ids and errors, journal values and
// operands, so a control sequence in any of them must not reach the
// operator's terminal live. The scrub sees the whole formatted line once, and
// every line ends in LF, so no escape state can carry into the next write.
func scrubbedPrintf(w io.Writer, format string, args ...any) {
	_, _ = io.WriteString(w, term.ScrubTerminalText(fmt.Sprintf(format, args...)))
}

func admissionError(stderr io.Writer, err error) int {
	scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
	return exitError
}

// focusContext is the collaborator set every drain operation shares: the
// resolved config, the store and board it acts on, whether output is JSON, and
// the two streams it goes to. It is assembled ONCE, in drainContext, so
// each operation below declares only what actually varies between them.
//
// The point is the call sites, not the parameter count: (epic, note) and
// (stdout, stderr) are adjacent same-typed parameters, and nothing but
// argument order kept a caller from swapping either pair. Bundling them makes
// that mistake unspellable.
type focusContext struct {
	cfg    config.Config
	store  *store.Store
	board  model.Board
	asJSON bool
	stdout io.Writer
	stderr io.Writer
}

// runFocusSubcommand is what is left of the retired focus command: it ignores
// argv, says where the operations went and fails as a usage error. dispatch.go
// still routes the name here until the follow-up removes it, and its wrapper
// prints nothing on exitUsage.
func runFocusSubcommand(_ []string, _ options, _, stderr io.Writer) int {
	scrubbedPrintf(stderr, "%s: focus was removed; use %s drain (add|remove|list|status|allow)\n", config.Program, config.Program)
	return exitUsage
}

func (c focusContext) clear(epic, note string) int {
	drains := focusEpics(c.board.Focuses)
	if len(drains) == 0 {
		if _, err := fmt.Fprintln(c.stdout, "no drain is active"); err != nil {
			return exitUsage
		}
		return exitOK
	}
	reason := note
	if reason == "" {
		reason = "cleared by hand"
	}
	if epic == "" {
		rec, err := c.store.Record(config.SchedulerRunID, events.FocusCleared, map[string]any{"reason": reason, "kind": "cleared"}, events.ActorScheduler)
		if err != nil {
			return admissionError(c.stderr, err)
		}
		c.emitFocusClosed(rec.Seq)
		scrubbedPrintf(c.stdout, "cleared %d drain(s) (%s)\n", len(drains), strings.Join(drains, ", "))
		return exitOK
	}
	if _, ok := focusDrain(c.board.Focuses, epic); !ok {
		scrubbedPrintf(c.stderr, "%s is not a drain (active: %s)\n", epic, strings.Join(drains, ", "))
		return exitError
	}
	rec, err := c.store.Record(config.SchedulerRunID, events.FocusCleared, map[string]any{"epic": epic, "reason": reason, "kind": "cleared"}, events.ActorScheduler)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	c.emitFocusClosed(rec.Seq)
	var remaining []string
	for _, d := range drains {
		if d != epic {
			remaining = append(remaining, d)
		}
	}
	if len(remaining) > 0 {
		scrubbedPrintf(c.stdout, "cleared the drain on %s; %d drain(s) remain (%s)\n", epic, len(remaining), strings.Join(remaining, ", "))
		return exitOK
	}
	scrubbedPrintf(c.stdout, "cleared the drain on %s\n", epic)
	return exitOK
}

// emitFocusClosed emits the span of every drain the just-appended record seq
// closed and flushes it within the command's budget. It is called only after
// a clear (named or bare); a bare clear closes and emits every drain. A record
// that closed nothing emits nothing.
func (c focusContext) emitFocusClosed(seq int64) {
	if p := telemetry.Current(); scheduler.EmitFocusClosed(p, c.store, seq, events.Utcnow()) {
		_ = p.ForceFlush(context.Background())
	}
}

// maxFocusParentLevels bounds how many ancestors an overlap walk fetches.
const maxFocusParentLevels = 16

// errFocusWalkTooDeep reports that an overlap walk ran past its bound
// without a hit, so it could not decide; callers fall back to unfinished-
// subtree membership.
var errFocusWalkTooDeep = errors.New("parent chain deeper than the overlap walk's bound")

// focusEpics returns each drain's epic id in journal order.
func focusEpics(focuses []model.Focus) []string {
	epics := make([]string, 0, len(focuses))
	for _, f := range focuses {
		epics = append(epics, f.Epic)
	}
	return epics
}

// focusDrain finds the drain whose epic is epic.
func focusDrain(focuses []model.Focus, epic string) (model.Focus, bool) {
	for _, f := range focuses {
		if f.Epic == epic {
			return f, true
		}
	}
	return model.Focus{}, false
}

// focusesAddedSince returns the drains in now whose epic is not a drain in
// before, in now's order.
func focusesAddedSince(before, now []model.Focus) []model.Focus {
	var added []model.Focus
	for _, f := range now {
		if _, ok := focusDrain(before, f.Epic); !ok {
			added = append(added, f)
		}
	}
	return added
}

// walkFocusParents hit-checks from's ancestors nearest first and returns the
// first one hit accepts. It Shows at most maxFocusParentLevels ancestors and
// never one twice: a parent cycle ends the walk with no hit. When the chain
// continues past the bound and the next ancestor is not a hit, it returns
// errFocusWalkTooDeep with failedID that ancestor. On a Show failure it
// returns the id whose Show failed.
func walkFocusParents(client beads.Client, from beads.Record, hit func(string) bool) (found string, failedID string, err error) {
	seen := map[string]bool{}
	if from.ID != "" {
		seen[from.ID] = true
	}
	cur := from.Parent
	for level := 0; cur != ""; level++ {
		if seen[cur] {
			return "", "", nil
		}
		if hit(cur) {
			return cur, "", nil
		}
		if level == maxFocusParentLevels {
			return "", cur, errFocusWalkTooDeep
		}
		seen[cur] = true
		rec, err := client.Show(cur)
		if err != nil {
			return "", cur, err
		}
		cur = rec.Parent
	}
	return "", "", nil
}

// refuseOverlap refuses a new focus whose epic sits beneath, or contains, an
// active drain. It writes the refusal to stderr and returns exitError, or
// exitOK when the epic overlaps nothing. The walks consult listing only when a
// parent walk runs past its bound; listing is the caller's, shared with every
// other consumer in the command, so the tracker is listed at most once.
func (c focusContext) refuseOverlap(client beads.Client, epic string, record beads.Record, active []model.Focus, listing *beads.Listing) int {
	if code := c.refuseBeneath(client, epic, record, active, listing); code != exitOK {
		return code
	}
	return c.refuseContains(client, epic, active, listing)
}

// refuseBeneath refuses epic when one of its ancestors is an active drain.
// Within the walk's bound the parent chain decides, whatever the beads'
// status. Past the bound the decision is unfinished-subtree membership, so a
// relation through a closed intermediate bead beyond that depth is not seen.
func (c focusContext) refuseBeneath(client beads.Client, epic string, record beads.Record, active []model.Focus, listing *beads.Listing) int {
	epics := focusEpics(active)
	found, failed, err := walkFocusParents(client, record, func(id string) bool { return slices.Contains(epics, id) })
	if errors.Is(err, errFocusWalkTooDeep) {
		if len(active) == 0 {
			return exitOK
		}
		unfinished, lerr := listing.Get()
		if lerr != nil {
			scrubbedPrintf(c.stderr, "%s: %v\n", epic, lerr)
			return exitError
		}
		found = drainOwner(unfinished, active, map[string]map[string]bool{}, epic)
		err = nil
	}
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", failed, err)
		return exitError
	}
	if found != "" {
		scrubbedPrintf(c.stderr, "%s is beneath drain %s — a bead belongs to exactly one drain, so overlapping drains are refused\n", epic, found)
		return exitError
	}
	return exitOK
}

// refuseContains refuses epic when it is an ancestor of an active drain.
// As in refuseBeneath, a drain whose chain runs past the bound is decided by
// unfinished-subtree membership: it is contained when it is in epic's subtree.
func (c focusContext) refuseContains(client beads.Client, epic string, active []model.Focus, listing *beads.Listing) int {
	cache := map[string]map[string]bool{}
	for _, d := range active {
		dr, err := client.Show(d.Epic)
		if err != nil {
			scrubbedPrintf(c.stderr, "%s: %v\n", d.Epic, err)
			return exitError
		}
		found, failed, err := walkFocusParents(client, dr, func(id string) bool { return id == epic })
		if errors.Is(err, errFocusWalkTooDeep) {
			unfinished, lerr := listing.Get()
			if lerr != nil {
				scrubbedPrintf(c.stderr, "%s: %v\n", epic, lerr)
				return exitError
			}
			if drainOwner(unfinished, []model.Focus{{Epic: epic}}, cache, d.Epic) != "" {
				found = d.Epic
			}
			err = nil
		}
		if err != nil {
			scrubbedPrintf(c.stderr, "%s: %v\n", failed, err)
			return exitError
		}
		if found != "" {
			scrubbedPrintf(c.stderr, "%s contains drain %s — a bead belongs to exactly one drain, so overlapping drains are refused\n", epic, d.Epic)
			return exitError
		}
	}
	return exitOK
}

// drainOwner returns the epic of the first drain, in journal order, whose
// subtree contains bead, or "" when none does. Each drain's subtree is
// walked in memory from the one tracker listing unfinished (beads.SubtreeOf),
// and cache holds each epic's member set so it is walked once per epic.
func drainOwner(unfinished []beads.Record, focuses []model.Focus, cache map[string]map[string]bool, bead string) string {
	for _, d := range focuses {
		set, cached := cache[d.Epic]
		if !cached {
			records := beads.SubtreeOf(unfinished, d.Epic)
			set = make(map[string]bool, len(records))
			for _, r := range records {
				set[r.ID] = true
			}
			cache[d.Epic] = set
		}
		if set[bead] {
			return d.Epic
		}
	}
	return ""
}

func (c focusContext) allow(allowed []string, note string) int {
	if len(c.board.Focuses) == 0 {
		if _, err := fmt.Fprintln(c.stderr, "no drain is active — there is nothing for an allowance to apply to"); err != nil {
			return exitUsage
		}
		return exitError
	}
	client := newAdmissionBeads(c.cfg)
	// ONE tracker listing for the whole command: beads.CLI.Subtree is a full
	// `bd list` per call, so per-drain Subtree calls would list N times.
	unfinished, err := client.Unfinished()
	if err != nil {
		// The listing serves every drain, so the error names the first one in
		// journal order rather than the drain any operand turns out to be under.
		scrubbedPrintf(c.stderr, "%s: %v\n", c.board.Focuses[0].Epic, err)
		return exitError
	}
	members := make(map[string]map[string]bool, len(c.board.Focuses))
	pulls := ceilingPulls{unfinished: unfinished, focuses: c.board.Focuses}
	owners := make([]string, 0, len(allowed))
	for _, bead := range allowed {
		owner := drainOwner(unfinished, c.board.Focuses, members, bead)
		if owner == "" {
			pullers := pulls.drainsPulling(bead)
			if len(pullers) > 1 {
				scrubbedPrintf(c.stderr, "%s is pulled in by more than one drain (%s) — an allowance attaches to exactly one drain\n", bead, strings.Join(pullers, ", "))
				return exitError
			}
			if len(pullers) == 1 {
				owner = pullers[0]
			}
		}
		if owner == "" {
			scrubbedPrintf(c.stderr, "%s is not inside any active drain (%s)\n", bead, strings.Join(focusEpics(c.board.Focuses), ", "))
			return exitError
		}
		owners = append(owners, owner)
	}
	for i, bead := range allowed {
		data := map[string]any{"bead": bead, events.FocusAllowedEpicKey: owners[i], "set_by": admissionActor(), "note": note}
		if _, err := recordFocusAllowance(c.store, data); err != nil {
			c.printAllowed(allowed[:i], owners[:i])
			code := admissionError(c.stderr, err)
			scrubbedPrintf(c.stderr, "%s: %d of %d allowance(s) journaled before the failure; not journaled: %s — re-run `%s drain allow` for those\n", config.Program, i, len(allowed), strings.Join(allowed[i:], ", "), config.Program)
			return code
		}
	}
	c.printAllowed(allowed, owners)
	return exitOK
}

// printAllowed prints the success line for each journaled allowance.
func (c focusContext) printAllowed(landed, owners []string) {
	for i, bead := range landed {
		scrubbedPrintf(c.stdout, "cleared %s for unattended work under %s; the allowance ends with that drain\n", bead, owners[i])
	}
}

type stringSlice []string

func (s *stringSlice) String() string         { return strings.Join(*s, ",") }
func (s *stringSlice) Set(value string) error { *s = append(*s, value); return nil }
func (s *stringSlice) Type() string           { return "stringArray" }

func admissionActor() string {
	if actor := os.Getenv("BEADS_ACTOR"); actor != "" {
		return actor
	}
	if user := os.Getenv("USER"); user != "" {
		return user
	}
	return "unknown"
}

const admissionRootUsage = "usage: " + config.Program + ` [-h] [--repo REPO] [--config CONFIG]
               [--state-dir STATE_DIR] [--json] [--session SESSION]
               [--multiplexer MULTIPLEXER]
               {tick,loop,serve,attach,status,compact,worker,vault,report,pr,done,blocked,exhausted,refresh-hold,brief,molecule,focus,drain,pause,fallback,tiers,subagent,ask,answer,questions,adopt,release,archive,config,init,verify,doctor,update,tracker,adherence,baseline,devops,worktrees,disk,activate,skill,persona,context,standards,supervisor,security,bench,spec,import,repo,service,up,down,defect,rollback,watcher}
               ...
`

func admissionUsageError(w io.Writer, detail string) {
	scrubbedPrintf(w, "%s%s: error: %s\n", admissionRootUsage, config.Program, detail)
}
