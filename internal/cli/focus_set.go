package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/term"
)

func (c focusContext) set(epic, note string, ceiling *int) int {
	client := newAdmissionBeads(c.cfg)
	record, err := client.Show(epic)
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", epic, err)
		return exitError
	}
	// bd show resolves a short id (26o2o1 -> tevel-26o2o1). Every check and
	// write below compares and journals ids, so it must use the id the
	// tracker resolved: the raw operand would open a second drain on the same
	// epic and blind the overlap walks, which compare canonical parent ids.
	if record.ID != "" {
		epic = record.ID
	}
	if code := validateFocusRecord(epic, record, c.stderr); code != exitOK {
		return code
	}
	// ONE tracker listing for the whole command, shared by both overlap
	// checks, the preview, and the re-checks: client.Subtree is a full
	// `bd list` per call, so calling it here would list again after a
	// past-the-bound walk already had.
	listing := beads.NewListing(client)
	checked, code := c.preAdmit(client, epic, record, ceiling, listing)
	if code != exitOK {
		return code
	}
	unfinished, err := listing.Get()
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", epic, err)
		return exitError
	}
	preview := previewFocus(epic, ceiling, unfinished, c.board.Focuses)
	admitted, code := c.admitAndRecord(client, focusRequest{epic: epic, record: record, note: note, ceiling: ceiling}, listing, checked)
	if code != exitOK {
		return code
	}
	if admitted.updated {
		c.emitUpdate(epic, preview, admitted)
		return exitOK
	}
	c.emitSet(epic, record, preview, append(admitted.active, epic))
	return exitOK
}

// preAdmit runs the checks before the admission lock on the board this
// command first read, and returns the drains the overlap checks cleared. A
// ceiling-less drain re-focused without a ceiling is refused. Any other
// re-focus of an active drain skips the overlap checks (the drain already
// passed them), so it returns none cleared: should the drain end before the
// lock, the add path then checks every drain it finds.
func (c focusContext) preAdmit(client beads.Client, epic string, record beads.Record, ceiling *int, listing *beads.Listing) ([]model.Focus, int) {
	if d, ok := focusDrain(c.board.Focuses, epic); ok {
		if d.MaxPriority == nil && ceiling == nil {
			return nil, c.refuseAlreadyFocused(epic, d)
		}
		return nil, exitOK
	}
	if code := c.refuseOverlap(client, epic, record, c.board.Focuses, listing); code != exitOK {
		return nil, code
	}
	return c.board.Focuses, exitOK
}

// focusRequest is what one `focus EPIC` asks the admission rounds to write.
type focusRequest struct {
	epic    string
	record  beads.Record
	note    string
	ceiling *int
}

// focusAdmitted is what the admission rounds wrote. active is the focus epics
// on the board the write was decided from. When updated is true the write was a
// re-focus update of drain, the drain as it stood before the update.
type focusAdmitted struct {
	active  []string
	updated bool
	drain   model.Focus
}

// focusAdmissionRounds bounds admitAndRecord's rounds. Every round but the
// last re-checks newly added drains outside the focus lock; the last
// re-checks them under it, so admission always ends in a write or a refusal.
const focusAdmissionRounds = 3

// admitAndRecord journals the request under the focus admission lock, so
// no other `focus <epic>` can append between the final board re-read and
// this append. It works in rounds: each round locks, re-reads the board and,
// when no drain was added since the drains already checked, appends. When
// drains were added it releases the lock without writing, checks only those
// drains for overlap with no lock held — the check calls the tracker, and
// queued `focus` commands must not wait on it — and tries again. The last of
// focusAdmissionRounds rounds checks under the lock instead, so a stream of
// concurrent admissions cannot starve this one. A board on which the epic is
// already a drain decides the round as a re-focus instead (see writeUpdate),
// whatever the board read before the lock showed.
func (c focusContext) admitAndRecord(client beads.Client, req focusRequest, listing *beads.Listing, checked []model.Focus) (focusAdmitted, int) {
	for round := 1; ; round++ {
		admitted, added, fresh, code := c.admitRound(client, req, listing, checked, round == focusAdmissionRounds)
		if code != exitOK || added == nil {
			return admitted, code
		}
		if code := c.refuseOverlap(client, req.epic, req.record, added, listing); code != exitOK {
			return focusAdmitted{}, code
		}
		checked = fresh
	}
}

// admitRound is one locked round of admitAndRecord. Under the lock it
// re-reads the board; an epic that is already a drain there is updated or
// refused (writeUpdate). Otherwise it finds the drains added since checked.
// With none added — or on the last round, once those pass the overlap check
// under the lock — it appends focus.set and returns the active focus epics
// before the append, with added nil. Otherwise it releases the lock without
// writing and returns the added drains and the fresh board's drains for the
// caller to check and retry against.
func (c focusContext) admitRound(client beads.Client, req focusRequest, listing *beads.Listing, checked []model.Focus, last bool) (admitted focusAdmitted, added, fresh []model.Focus, code int) {
	release, err := c.store.LockFocusAdmission()
	if err != nil {
		return focusAdmitted{}, nil, nil, admissionError(c.stderr, err)
	}
	defer release()
	board, err := c.store.LoadBoard()
	if err != nil {
		return focusAdmitted{}, nil, nil, admissionError(c.stderr, err)
	}
	if d, ok := focusDrain(board.Focuses, req.epic); ok {
		code := c.writeUpdate(req, d)
		return focusAdmitted{active: focusEpics(board.Focuses), updated: true, drain: d}, nil, nil, code
	}
	if added := focusesAddedSince(checked, board.Focuses); len(added) > 0 {
		if !last {
			return focusAdmitted{}, added, board.Focuses, exitOK
		}
		if code := c.refuseOverlap(client, req.epic, req.record, added, listing); code != exitOK {
			return focusAdmitted{}, nil, nil, code
		}
	}
	focusLockedHook()
	data := map[string]any{"epic": req.epic, "set_by": admissionActor(), "note": req.note, "trace_id": telemetry.NewTraceID().String(), events.FocusSetModeKey: events.FocusSetModeAdd}
	if req.ceiling != nil {
		data[events.FocusSetMaxPriorityKey] = *req.ceiling
	}
	if _, err := c.store.Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
		return focusAdmitted{}, nil, nil, admissionError(c.stderr, err)
	}
	return focusAdmitted{active: focusEpics(board.Focuses)}, nil, nil, exitOK
}

// writeUpdate decides a re-focus of drain d from the board re-read under the
// focus admission lock, which the caller holds. A ceiling-less drain
// re-focused without --max-priority is refused exactly as before; otherwise a
// note is a usage error (an update never changes the note), and the update —
// focus.set{epic, set_by, mode:add, update:true, max_priority?} — replaces
// only the drain's ceiling, keeping its place, setter, note and allowances.
//
// RESIDUAL WINDOW (design D2): the re-read narrows but cannot close the
// rollback window. The focus.cleared writers (the tick's drain retirement and
// `drain remove`) do not take the admission lock, so a focus.cleared{epic}
// can land between that re-read and this append. This binary's fold ignores an
// update for an epic that is not a drain, but a pre-ceiling binary replaying
// the journal folds it as a plain add and revives a ceiling-less drain. That
// is accepted, not closed: closing it would put tick retirement under this
// lock, so the clear paths deliberately stay unlocked.
func (c focusContext) writeUpdate(req focusRequest, d model.Focus) int {
	if d.MaxPriority == nil && req.ceiling == nil {
		return c.refuseAlreadyFocused(req.epic, d)
	}
	if req.note != "" {
		admissionUsageError(c.stderr, "--note applies only when adding a drain")
		return exitUsage
	}
	focusLockedHook()
	data := map[string]any{"epic": req.epic, "set_by": admissionActor(), events.FocusSetModeKey: events.FocusSetModeAdd, events.FocusSetUpdateKey: true}
	if req.ceiling != nil {
		data[events.FocusSetMaxPriorityKey] = *req.ceiling
	}
	if _, err := c.store.Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
		return admissionError(c.stderr, err)
	}
	return exitOK
}

// refuseAlreadyFocused prints the already-focused refusal for drain d.
func (c focusContext) refuseAlreadyFocused(epic string, d model.Focus) int {
	scrubbedPrintf(c.stderr, "%s is already a drain (set by %s at %s); `%s drain remove %s` ends it\n", epic, d.SetBy, d.SetAt, config.Program, epic)
	return exitError
}

func validateFocusRecord(epic string, record beads.Record, stderr io.Writer) int {
	issueType := strings.ToLower(strings.TrimSpace(record.IssueType))
	if issueType != selection.EpicIssueType {
		if issueType == "" {
			issueType = "bead with no type"
		}
		scrubbedPrintf(stderr, "%s is a %s, not an epic — a drain works an epic's children, so pointing it at a task would work nothing\n", epic, issueType)
		return exitError
	}
	status := strings.ToLower(strings.TrimSpace(record.Status))
	if _, refused := selection.UnfocusableStatuses[status]; refused {
		scrubbedPrintf(stderr, "%s is %s — there is nothing left to drain\n", epic, status)
		return exitError
	}
	return exitOK
}

func (c focusContext) emitSet(epic string, record beads.Record, preview focusPreview, after []string) {
	withheld := consentBeads(preview.members)
	text := []string{fmt.Sprintf("added drain %s: %s", epic, record.Title), fmt.Sprintf("  %d unfinished bead(s) beneath it join the queue; %d epic drain(s) are now active (%s)", len(preview.members), len(after), strings.Join(after, ", "))}
	text = append(text, preview.ceilingLines()...)
	text = append(text, consentLines(withheld)...)
	emitTo(c.stdout, c.stderr, preview.payload(epic, withheld, after, false), term.ScrubTerminalText(strings.Join(text, "\n")), c.asJSON)
}

// emitUpdate prints a re-focus update: the new ceiling's preview (none when
// the ceiling was removed), the beads it would withhold that the drain has not
// already allowed, then the old -> new ceiling line.
func (c focusContext) emitUpdate(epic string, preview focusPreview, admitted focusAdmitted) {
	withheld := withoutAllowed(consentBeads(preview.members), admitted.drain.Allowed)
	text := preview.ceilingLines()
	text = append(text, consentLines(withheld)...)
	text = append(text, fmt.Sprintf("updated %s: ceiling %s -> %s; allowances kept", epic, ceilingText(admitted.drain.MaxPriority), ceilingText(preview.ceiling)))
	emitTo(c.stdout, c.stderr, preview.payload(epic, withheld, admitted.active, true), term.ScrubTerminalText(strings.Join(text, "\n")), c.asJSON)
}

// consentLines is the add path's no-auto block for withheld, empty when none.
func consentLines(withheld []string) []string {
	if len(withheld) == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("  %d of them are labelled no-auto and will NOT be started until you clear each one:", len(withheld))}
	for _, bead := range withheld {
		lines = append(lines, "    "+config.Program+" drain allow "+bead)
	}
	return lines
}

// focusSetPayload is `drain add EPIC --json`. MaxPriority is null, AboveCeiling 0
// and PulledIn [] without a ceiling; Updated is true only for a re-focus update.
type focusSetPayload struct {
	Epic            string          `json:"epic"`
	Unfinished      int             `json:"unfinished"`
	AwaitingConsent []string        `json:"awaiting_consent"`
	Focuses         []string        `json:"focuses"`
	MaxPriority     *int            `json:"max_priority"`
	AboveCeiling    int             `json:"above_ceiling"`
	PulledIn        []focusPulledIn `json:"pulled_in"`
	Updated         bool            `json:"updated"`
	// Skipped and SkipReason are set only by `drain add --if-absent` when it
	// wrote nothing; SkipReason is the drains.EnsureEpicOutcome.
	Skipped    bool   `json:"skipped,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// focusPulledIn is one blocker a ceiling drain pulls in from outside its epic.
// Priority is the bead's own (null when it has none); Rank is the priority the
// drain works it at.
type focusPulledIn struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Priority *int   `json:"priority"`
	Rank     int    `json:"rank"`
}
