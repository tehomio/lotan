package cli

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

// maxDrainHoldReasonBytes is the longest closeout-hold reason the hub takes.
const maxDrainHoldReasonBytes = 256

const (
	drainHoldVerb   = "hold"
	drainUnholdVerb = "unhold"
)

// runDrainSubcommand is the drain family: add, remove, list, status and allow
// manage the drain list; hold and unhold park or release a hub drain's closeout; start, stop, restart and logs control the detached
// drain daemon (drain_daemon_cmd.go).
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
	case drainHoldVerb, drainUnholdVerb:
		return runDrainHold(verb == drainHoldVerb, rest, opts, stdout, stderr)
	case drainStartVerb, drainStopVerb, drainRestartVerb:
		return runDrainDaemon(verb, rest, opts, stdout, stderr)
	case drainLogsVerb:
		return runDrainLogs(rest, opts, stdout, stderr)
	case drainDeployAuthVerb:
		return runDrainDeployAuth(rest, opts, stdout, stderr)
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
	return drainContextWith(cfg, opts, stdout, stderr)
}

// drainRoute loads the config once and routes a drain verb: to lotan-server
// (hub non-nil) in a worker-mode repository, else to the local drain list
// (focus). A false third result means the returned code is final.
func drainRoute(opts options, hubTokenFile string, stdout, stderr io.Writer) (*hubDrains, focusContext, int, bool) {
	cfg, err := buildConfig(opts)
	if err != nil {
		return nil, focusContext{}, admissionError(stderr, err), false
	}
	if hub, code, handled := hubDrainsFor(cfg, opts, hubTokenFile, stdout, stderr); handled {
		return hub, focusContext{}, code, hub != nil
	}
	focus, code, ok := drainContextWith(cfg, opts, stdout, stderr)
	return nil, focus, code, ok
}

// drainContextWith is drainContext over an already loaded config.
func drainContextWith(cfg config.Config, opts options, stdout, stderr io.Writer) (focusContext, int, bool) {
	st := store.New(cfg, nil)
	board, err := st.LoadBoard()
	if err != nil {
		return focusContext{}, admissionError(stderr, err), false
	}
	return focusContext{cfg: cfg, store: st, board: board, asJSON: opts.json, stdout: stdout, stderr: stderr}, exitOK, true
}

func runDrainAdd(argv []string, opts options, stdout, stderr io.Writer) int {
	var note string
	var ifAbsent bool
	var ceiling priorityCeilingFlag
	fs := newSubcommandFlags(drainSubcommand + " add")
	fs.StringVar(&note, "note", "", "why")
	fs.BoolVar(&ifAbsent, "if-absent", false, "skip, exit 0, when the target is already drained or covered by an active drain")
	fs.Var(&ceiling, "max-priority", "the epic drain's priority ceiling, an integer 0-4")
	var hold bool
	var holdReason string
	fs.BoolVar(&hold, "hold", false, "hub drain: hold the epic's closeout from the start (admin only)")
	fs.StringVar(&holdReason, "hold-reason", "", "why the closeout is held (needs --hold; at most 256 bytes)")
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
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
	if !hold && strings.TrimSpace(holdReason) != "" {
		return drainFlagError(stderr, drainAddUsage, "argument --hold-reason: needs --hold")
	}
	if err := checkHoldReason("--hold-reason", holdReason); err != nil {
		return drainFlagError(stderr, drainAddUsage, err.Error())
	}
	var maxPriority *int
	if ceiling.set {
		value := ceiling.value
		maxPriority = &value
	}
	hub, focus, code, ok := drainRoute(opts, hubTokenFile, stdout, stderr)
	if !ok {
		return code
	}
	if hub != nil {
		return hub.add(fs.Args()[0], note, maxPriority, ifAbsent, hold, strings.TrimSpace(holdReason))
	}
	if hold {
		return refuseStandaloneHold(stderr, "drain add --hold")
	}
	return focus.drainAdd(fs.Args()[0], note, maxPriority, ifAbsent)
}

// drainFlagError prints a verb's usage and the refused flag, returning the
// usage exit code.
func drainFlagError(stderr io.Writer, usage func(io.Writer), detail string) int {
	usage(stderr)
	scrubbedPrintf(stderr, "%s: error: %s\n", config.Program, detail)
	return exitUsage
}

// checkHoldReason refuses a closeout-hold reason the hub would refuse.
func checkHoldReason(flag, reason string) error {
	if len(reason) > maxDrainHoldReasonBytes {
		return fmt.Errorf("argument %s: over %d bytes", flag, maxDrainHoldReasonBytes)
	}
	return nil
}

// refuseStandaloneHold reports that a closeout hold is lotan-server state a
// standalone repository has no drain list of.
func refuseStandaloneHold(stderr io.Writer, verb string) int {
	scrubbedPrintf(stderr, "%s: %s: closeout holds are lotan-server state; this repository is not a hub worker ([server] mode = \"worker\")\n", config.Program, verb)
	return exitError
}

// runDrainHold is `drain hold ID [--reason R]` (hold true) and `drain unhold
// ID`: it toggles a hub drain's closeout hold, which only the hub's admin may
// do.
func runDrainHold(hold bool, argv []string, opts options, stdout, stderr io.Writer) int {
	verb, usage := drainUnholdVerb, drainUnholdUsage
	if hold {
		verb, usage = drainHoldVerb, drainHoldUsage
	}
	asJSON := opts.json
	var reason string
	fs := newSubcommandFlags(drainSubcommand + " " + verb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the hub's JSON document")
	if hold {
		fs.StringVar(&reason, "reason", "", "why the closeout is held (at most 256 bytes)")
	}
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
	if code, ok := parseRootReported(fs, drainSubcommand+" "+verb, argv, usage, usage, stdout, stderr); !ok {
		return code
	}
	if len(fs.Args()) == 0 {
		usage(stderr)
		return exitUsage
	}
	if code, ok := refuseRootExtras(fs, 1, stderr); !ok {
		return code
	}
	if err := checkHoldReason("--reason", reason); err != nil {
		return drainFlagError(stderr, usage, err.Error())
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	hub, code, handled := hubDrainsFor(cfg, opts, hubTokenFile, stdout, stderr)
	if !handled {
		return refuseStandaloneHold(stderr, "drain "+verb)
	}
	if hub == nil {
		return code
	}
	hub.asJSON = asJSON
	return hub.setHold(fs.Args()[0], hold, strings.TrimSpace(reason))
}

func (c focusContext) drainAdd(id, note string, ceiling *int, ifAbsent bool) int {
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
		if ifAbsent {
			return c.ensureEpic(client, id, record, note, ceiling)
		}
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
	owner, code := c.activeDrainOwner(client, id, record)
	if code != exitOK {
		return code
	}
	if owner != "" {
		if ifAbsent {
			c.emitSkip(id, drains.EnsureBeneathActiveDrain, fmt.Sprintf("skipped drain %s: already covered by active drain %s", id, owner))
			return exitOK
		}
		scrubbedPrintf(c.stderr, "%s already sits under active drain %s\n", id, owner)
		return exitError
	}
	entry, err := drains.Add(c.store, client, c.cfg, drains.AddRequest{ID: id, Note: note, SetBy: admissionActor()})
	if err != nil {
		if ifAbsent {
			switch {
			case errors.Is(err, drains.ErrAlreadyDrained):
				c.emitSkip(id, drains.EnsureAlreadyDrained, fmt.Sprintf("skipped drain %s: already an active drain", id))
				return exitOK
			case errors.Is(err, drains.ErrUnderActiveDrain):
				c.emitSkip(id, drains.EnsureBeneathActiveDrain, fmt.Sprintf("skipped drain %s: already covered by an active drain", id))
				return exitOK
			}
		}
		return c.refuseDrainAdd(id, err)
	}
	priority := 0
	if record.Priority != nil {
		priority = *record.Priority
	}
	scrubbedPrintf(c.stdout, "added one-bead drain %s (P%d)\n", entry.ID, priority)
	return exitOK
}

// ensureEpic is `drain add --if-absent` on an epic: drains.EnsureEpic decides,
// and every skip outcome exits 0 having written nothing. A warning skip
// (contains-active-drain, no-unfinished-children) goes to stderr.
func (c focusContext) ensureEpic(client beads.Client, id string, record beads.Record, note string, ceiling *int) int {
	if code := validateFocusRecord(id, record, c.stderr); code != exitOK {
		return code
	}
	res, err := drains.EnsureEpic(c.store, client, drains.EnsureEpicRequest{ID: id, MaxPriority: ceiling, Note: note, SetBy: admissionActor()})
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", id, err)
		return exitError
	}
	switch res.Outcome {
	case drains.EnsureAdded:
		preview := previewFocus(id, ceiling, res.Unfinished, c.board.Focuses)
		c.emitSet(id, res.Record, preview, res.Focuses)
	case drains.EnsureAlreadyDrained:
		c.emitSkipFor(res, fmt.Sprintf("skipped drain %s: already an active drain (existing ceiling and allowances preserved)", id), false)
	case drains.EnsureBeneathActiveDrain:
		c.emitSkipFor(res, fmt.Sprintf("skipped drain %s: already covered by active parent drain %s", id, res.ConflictingID), false)
	case drains.EnsureContainsActiveDrain:
		c.emitSkipFor(res, fmt.Sprintf("warning: skipped drain %s: contains active drain %s — run `%s drain add %s` manually once %s finishes", id, res.ConflictingID, config.Program, id, res.ConflictingID), true)
	case drains.EnsureNoUnfinishedChildren:
		c.emitSkipFor(res, fmt.Sprintf("warning: skipped drain %s: no unfinished child beads", id), true)
	default:
		scrubbedPrintf(c.stderr, "%s: unknown ensure outcome %q\n", id, res.Outcome)
		return exitError
	}
	return exitOK
}

// emitSkipFor reports an EnsureEpic skip: text to stdout (stderr for a
// warning), or with --json the skipped payload to stdout and any warning to
// stderr.
func (c focusContext) emitSkipFor(res drains.EnsureEpicResult, text string, warning bool) {
	payload := focusSetPayload{
		Epic: res.Record.ID, AwaitingConsent: []string{}, Focuses: res.Focuses, MaxPriority: clonePriority(res.Entry.MaxPriority),
		PulledIn: []focusPulledIn{}, Skipped: true, SkipReason: string(res.Outcome),
	}
	c.writeSkip(payload, text, warning)
}

// emitSkip reports a one-bead --if-absent skip the same way.
func (c focusContext) emitSkip(id string, reason drains.EnsureEpicOutcome, text string) {
	payload := focusSetPayload{
		Epic: id, AwaitingConsent: []string{}, Focuses: focusEpics(c.board.Focuses), PulledIn: []focusPulledIn{},
		Skipped: true, SkipReason: string(reason),
	}
	c.writeSkip(payload, text, false)
}

func (c focusContext) writeSkip(payload focusSetPayload, text string, warning bool) {
	if warning {
		scrubbedPrintf(c.stderr, "%s\n", text)
		if c.asJSON {
			emitTo(c.stdout, c.stderr, payload, "", true)
		}
		return
	}
	emitTo(c.stdout, c.stderr, payload, term.ScrubTerminalText(text), c.asJSON)
}

// activeDrainOwner returns the active epic drain whose subtree holds the
// bead, or "". The parent chain decides within the walk's bound; past it the
// decision is unfinished-subtree membership, as refuseBeneath does. A non-OK
// code is a tracker failure already reported.
func (c focusContext) activeDrainOwner(client beads.Client, id string, record beads.Record) (string, int) {
	var epics []model.Focus
	for _, f := range c.board.Focuses {
		if !f.Bead {
			epics = append(epics, f)
		}
	}
	if len(epics) == 0 {
		return "", exitOK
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
			return "", exitError
		}
		found, err = drainOwner(unfinished, epics, map[string]map[string]bool{}, id), nil
	}
	if err != nil {
		scrubbedPrintf(c.stderr, "%s: %v\n", failed, err)
		return "", exitError
	}
	return found, exitOK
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
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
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
	hub, focus, code, ok := drainRoute(opts, hubTokenFile, stdout, stderr)
	if !ok {
		return code
	}
	if hub != nil {
		return hub.remove(fs.Args()[0], note)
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
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
	if code, ok := parseRootReported(fs, drainSubcommand+" list", argv, drainListUsage, drainListUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseRootExtras(fs, 0, stderr); !ok {
		return code
	}
	hub, focus, code, ok := drainRoute(opts, hubTokenFile, stdout, stderr)
	if !ok {
		return code
	}
	if hub != nil {
		return hub.list("", false)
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
	var hubTokenFile string
	registerHubTokenFile(fs, &hubTokenFile)
	if code, ok := parseRootReported(fs, drainSubcommand+" allow", argv, drainAllowUsage, drainAllowUsage, stdout, stderr); !ok {
		return code
	}
	beadIDs := fs.Args()
	if len(beadIDs) == 0 {
		drainAllowUsage(stderr)
		return exitUsage
	}
	hub, focus, code, ok := drainRoute(opts, hubTokenFile, stdout, stderr)
	if !ok {
		return code
	}
	if hub != nil {
		return hub.allow(beadIDs, note)
	}
	return focus.allow(beadIDs, note)
}

func drainUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain [-h] {add,remove,list,status,allow,hold,unhold,start,stop,restart,logs,deploy-auth} ...

commands:
  add ID [--if-absent] [--max-priority N] [--note NOTE]
         [--hold [--hold-reason REASON]]
                add an epic (optionally with a priority ceiling) or one bead to
                the drain list; a bead takes no ceiling and may not sit under
                an active drain; --if-absent skips, exit 0, what is already
                drained or covered; --hold (hub only, admin) admits the drain
                with its closeout held
  remove ID [--note NOTE]
                end one drain
  list          list the active drains
  status [ID] [--json]
                measure how far each drain has got and what stops it (a hub
                drain also shows an active closeout hold)
  hold ID [--reason REASON] [--json]
                hub only, admin: hold a drain's closeout; its children keep
                building but acceptance, merge and closeout wait
  unhold ID [--json]
                hub only, admin: release a drain's closeout hold
  allow BEAD [BEAD ...] [--note NOTE]
                clear no-auto beads inside an active epic drain for
                unattended work
  start [TARGET | --all] [--json]
                start the detached drain daemon (lotan serve); idempotent,
                through the OS service when one is installed
  stop [TARGET | --all] [--force] [--json]
                stop the drain daemon; workers keep running
  restart [TARGET | --all] [--force] [--json]
                restart the drain daemon
  logs [TARGET] [--lines N] [-f|--follow]
                print or follow the daemon log (<state dir>/drain.log)
  deploy-auth [REPO] [--for DUR | --expires TIME | --no-expiry | --revoke]
              [--note NOTE] [--json]
                inspect, grant or revoke the repository's blanket deploy
                authorization (operator only; a grant needs a lifetime)

In a hub-worker repository ([server] mode = "worker") add, remove, list,
status, allow, hold, unhold and deploy-auth manage lotan-server's shared state instead, with
the hub's admin token: --hub-token-file PATH, else $LOTAN_HUB_ADMIN_TOKEN_FILE,
else [server] admin_token_file, else [server] token_file.
`); err != nil {
		return
	}
}

func drainAddUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain add [-h] [--hub-token-file PATH] [--if-absent] [--max-priority N] [--note NOTE] [--hold [--hold-reason REASON]] id
`); err != nil {
		return
	}
}

func drainHoldUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain hold [-h] [--json] [--hub-token-file PATH] [--reason REASON] id
`); err != nil {
		return
	}
}

func drainUnholdUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain unhold [-h] [--json] [--hub-token-file PATH] id
`); err != nil {
		return
	}
}

func drainRemoveUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain remove [-h] [--hub-token-file PATH] [--note NOTE] id
`); err != nil {
		return
	}
}

func drainListUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain list [-h] [--hub-token-file PATH]
`); err != nil {
		return
	}
}

func drainAllowUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain allow [-h] [--hub-token-file PATH] [--note NOTE] bead [bead ...]
`); err != nil {
		return
	}
}

func drainStatusUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain status [-h] [--json] [--hub-token-file PATH] [id]
`); err != nil {
		return
	}
}
