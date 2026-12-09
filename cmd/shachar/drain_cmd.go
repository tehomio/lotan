package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

const drainSubcommand = "drain"

// runDrainSubcommand is the drain family: add, remove, list, status and allow.
// It works in both modes. Epic drains ride the focus admission path, which
// keeps journalling the focus events that fold as epic drains; one-bead drains
// go through the drains API. It adds no admission API and no journal event kind.
func runDrainSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		drainUsage(stdout)
		return exitOK
	}
	if len(argv) == 0 {
		drainUsage(stderr)
		return exitUsage
	}
	verb, rest := argv[0], argv[1:]
	switch verb {
	case "add":
		return runDrainAdd(rest, opts, stdout, stderr)
	case "remove":
		return runDrainRemove(rest, opts, stdout, stderr)
	case "list":
		return runDrainList(rest, opts, stdout, stderr)
	case "status":
		return runDrainStatus(rest, opts, stdout, stderr)
	case "allow":
		return runDrainAllow(rest, opts, stdout, stderr)
	}
	drainUsage(stderr)
	return exitUsage
}

// drainContext loads the config, store and board the way runFocusSubcommand
// does. A false second result means the returned code is final.
func drainContext(opts options, stdout, stderr io.Writer) (focusContext, int, bool) {
	cfg, err := buildConfig(opts)
	if err != nil {
		return focusContext{}, admissionError(stderr, err), false
	}
	st := store.New(cfg, nil)
	board, err := st.LoadBoard()
	if err != nil {
		return focusContext{}, admissionError(stderr, err), false
	}
	return focusContext{cfg: cfg, store: st, board: board, asJSON: opts.json, stdout: stdout, stderr: stderr}, exitOK, true
}

func runDrainAdd(argv []string, opts options, stdout, stderr io.Writer) int {
	var note string
	var ceiling priorityCeilingFlag
	fs := newSubcommandFlags(drainSubcommand + " add")
	fs.StringVar(&note, "note", "", "why")
	fs.Var(&ceiling, "max-priority", "the epic drain's priority ceiling, an integer 0-4")
	if code, ok := parseRootReported(fs, drainSubcommand+" add", argv, drainAddUsage, drainAddUsage, stdout, stderr); !ok {
		return code
	}
	if len(fs.Args()) == 0 {
		drainAddUsage(stderr)
		return exitUsage
	}
	if code, ok := refuseRootExtras(fs, 1, stderr); !ok {
		return code
	}
	var maxPriority *int
	if ceiling.set {
		value := ceiling.value
		maxPriority = &value
	}
	focus, code, ok := drainContext(opts, stdout, stderr)
	if !ok {
		return code
	}
	return focus.drainAdd(fs.Args()[0], note, maxPriority)
}

func (c focusContext) drainAdd(id, note string, ceiling *int) int {
	client := newAdmissionBeads(c.cfg)
	record, err := client.Show(id)
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", id, err)
		return exitError
	}
	// bd show resolves a short id; every check and write below uses the id the
	// tracker resolved, as focus set does.
	if record.ID != "" {
		id = record.ID
	}
	if selection.IsEpic(selection.ParseBead(record)) {
		return c.set(id, note, ceiling)
	}
	if ceiling != nil {
		admissionUsageError(c.stderr, "argument --max-priority: a one-bead drain takes no ceiling")
		return exitUsage
	}
	if !c.cfg.DrainsMode() {
		scrubbedPrintf(c.stderr, "%s: one-bead drains need [selection] mode = \"drains\"\n", id)
		return exitError
	}
	status := strings.ToLower(strings.TrimSpace(record.Status))
	if _, refused := selection.UnfocusableStatuses[status]; refused {
		scrubbedPrintf(c.stderr, "%s is %s — there is nothing left to drain\n", id, status)
		return exitError
	}
	if code := c.refuseUnderActiveDrain(client, id, record); code != exitOK {
		return code
	}
	entry, err := drains.Add(c.store, client, c.cfg, drains.AddRequest{ID: id, Note: note, SetBy: admissionActor()})
	if err != nil {
		return c.refuseDrainAdd(id, err)
	}
	priority := 0
	if record.Priority != nil {
		priority = *record.Priority
	}
	scrubbedPrintf(c.stdout, "added one-bead drain %s (P%d)\n", entry.ID, priority)
	return exitOK
}

// refuseUnderActiveDrain refuses a one-bead drain whose ancestors include an
// active epic drain. The parent chain decides within the walk's bound; past it
// the decision is unfinished-subtree membership, as refuseBeneath does.
func (c focusContext) refuseUnderActiveDrain(client beads.Client, id string, record beads.Record) int {
	var epics []model.Focus
	for _, f := range c.board.Focuses {
		if !f.Bead {
			epics = append(epics, f)
		}
	}
	if len(epics) == 0 {
		return exitOK
	}
	ids := focusEpics(epics)
	found, failed, err := walkFocusParents(client, record, func(parent string) bool {
		for _, epic := range ids {
			if epic == parent {
				return true
			}
		}
		return false
	})
	if errors.Is(err, errFocusWalkTooDeep) {
		unfinished, lerr := beads.NewListing(client).Get()
		if lerr != nil {
			scrubbedPrintf(c.stderr, "%s: %v\n", id, lerr)
			return exitError
		}
		found, err = drainOwner(unfinished, epics, map[string]map[string]bool{}, id), nil
	}
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", failed, err)
		return exitError
	}
	if found != "" {
		scrubbedPrintf(c.stderr, "%s already sits under active drain %s\n", id, found)
		return exitError
	}
	return exitOK
}

// refuseDrainAdd words a refusal the drains API raised under its own lock,
// after this command's checks passed on the board it first read.
func (c focusContext) refuseDrainAdd(id string, err error) int {
	switch {
	case errors.Is(err, drains.ErrAlreadyDrained):
		scrubbedPrintf(c.stderr, "%s is already a drain; `%s drain remove %s` ends it\n", id, config.Program, id)
	case errors.Is(err, drains.ErrUnderActiveDrain):
		scrubbedPrintf(c.stderr, "%s already sits under an active drain\n", id)
	case errors.Is(err, drains.ErrClosed):
		scrubbedPrintf(c.stderr, "%s is closed — there is nothing left to drain\n", id)
	case errors.Is(err, drains.ErrBeadNeedsDrainsMode):
		scrubbedPrintf(c.stderr, "%s: one-bead drains need [selection] mode = \"drains\"\n", id)
	default:
		return admissionError(c.stderr, err)
	}
	return exitError
}

func runDrainRemove(argv []string, opts options, stdout, stderr io.Writer) int {
	var note string
	fs := newSubcommandFlags(drainSubcommand + " remove")
	fs.StringVar(&note, "note", "", "why")
	if code, ok := parseRootReported(fs, drainSubcommand+" remove", argv, drainRemoveUsage, drainRemoveUsage, stdout, stderr); !ok {
		return code
	}
	if len(fs.Args()) == 0 {
		drainRemoveUsage(stderr)
		return exitUsage
	}
	if code, ok := refuseRootExtras(fs, 1, stderr); !ok {
		return code
	}
	focus, code, ok := drainContext(opts, stdout, stderr)
	if !ok {
		return code
	}
	return focus.drainRemove(fs.Args()[0], note)
}

func (c focusContext) drainRemove(id, note string) int {
	all := drains.Entries(c.board)
	matched, ok := drainEntriesFor(id, all)
	if !ok {
		return c.refuseNotDrain(id, all, true)
	}
	if matched[0].Kind == drains.KindEpic {
		return c.clear(id, note)
	}
	reason := note
	if reason == "" {
		reason = "cleared by hand"
	}
	if err := drains.Remove(c.store, id, admissionActor(), reason); err != nil {
		return admissionError(c.stderr, err)
	}
	scrubbedPrintf(c.stdout, "removed one-bead drain %s\n", id)
	return exitOK
}

// drainListPayload is one entry of `drain list --json`. MaxPriority is null
// when the entry has no ceiling.
type drainListPayload struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	MaxPriority *int   `json:"max_priority"`
	Note        string `json:"note"`
	SetAt       string `json:"set_at"`
}

func runDrainList(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(drainSubcommand + " list")
	if code, ok := parseRootReported(fs, drainSubcommand+" list", argv, drainListUsage, drainListUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseRootExtras(fs, 0, stderr); !ok {
		return code
	}
	focus, code, ok := drainContext(opts, stdout, stderr)
	if !ok {
		return code
	}
	focus.drainList()
	return exitOK
}

func (c focusContext) drainList() {
	entries := drains.Entries(c.board)
	if len(entries) == 0 {
		var payload any
		if c.asJSON {
			payload = []drainListPayload{}
		}
		emitTo(c.stdout, c.stderr, payload, "no drain is active", c.asJSON)
		return
	}
	payload := make([]drainListPayload, 0, len(entries))
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		payload = append(payload, drainListPayload{ID: entry.ID, Kind: string(entry.Kind), MaxPriority: clonePriority(entry.MaxPriority), Note: entry.Note, SetAt: entry.SetAt})
		ceiling := "none"
		if entry.MaxPriority != nil {
			ceiling = fmt.Sprintf("P%d", *entry.MaxPriority)
		}
		lines = append(lines, strings.TrimRight(fmt.Sprintf("%s [%s] ceiling %s %s", entry.ID, entry.Kind, ceiling, entry.Note), " "))
	}
	emitTo(c.stdout, c.stderr, payload, term.ScrubTerminalText(strings.Join(lines, "\n")), c.asJSON)
}

func runDrainAllow(argv []string, opts options, stdout, stderr io.Writer) int {
	var note string
	fs := newSubcommandFlags(drainSubcommand + " allow")
	fs.StringVar(&note, "note", "", "why")
	if code, ok := parseRootReported(fs, drainSubcommand+" allow", argv, drainAllowUsage, drainAllowUsage, stdout, stderr); !ok {
		return code
	}
	beadIDs := fs.Args()
	if len(beadIDs) == 0 {
		drainAllowUsage(stderr)
		return exitUsage
	}
	focus, code, ok := drainContext(opts, stdout, stderr)
	if !ok {
		return code
	}
	return focus.allow(beadIDs, note)
}

func drainUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain [-h] {add,remove,list,status,allow} ...

commands:
  add ID [--max-priority N] [--note NOTE]
                add an epic (optionally with a priority ceiling) or one bead to
                the drain list; a bead takes no ceiling and may not sit under
                an active drain
  remove ID [--note NOTE]
                end one drain
  list          list the active drains
  status [ID] [--json]
                measure how far each drain has got and what stops it
  allow BEAD [BEAD ...] [--note NOTE]
                clear no-auto beads inside an active epic drain for
                unattended work
`); err != nil {
		return
	}
}

func drainAddUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain add [-h] [--max-priority N] [--note NOTE] id
`); err != nil {
		return
	}
}

func drainRemoveUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain remove [-h] [--note NOTE] id
`); err != nil {
		return
	}
}

func drainListUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain list [-h]
`); err != nil {
		return
	}
}

func drainAllowUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain allow [-h] [--note NOTE] bead [bead ...]
`); err != nil {
		return
	}
}

func drainStatusUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain status [-h] [--json] [id]
`); err != nil {
		return
	}
}
