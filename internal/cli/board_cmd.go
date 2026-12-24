// The read-only `status` and `questions` subcommands.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	statusSubcommand    = "status"
	questionsSubcommand = "questions"
)

// runStatusSubcommand reads a freshly reconstructed, whole-session board.
func runStatusSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if code, ok := parseNoPositional(newSubcommandFlags(statusSubcommand), argv, statusUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	board, err := store.New(cfg, nil).LoadBoard()
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	regs, _ := fleets.Scan(cfg.StateDir)
	fleet := statusFleetOf(cfg, regs)
	global := selection.GlobalCutoff(cfg.Selection).Level
	tp := buildTiersReportFrom(tierOptionsFor(cfg), cfg.TopTier)
	if tp != nil && tp.Error != "" {
		// A ladder the configuration load accepted but the binding table refuses,
		// such as a persona with no tier, fails status like any configuration error.
		if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, term.ScrubTerminalText(tp.Error)); err != nil {
			return exitUsage
		}
		return exitError
	}
	lifecycle, err := repoLifecycle(cfg.RepoRoot)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: lifecycle: %s\n", config.Program, term.ScrubName(err.Error())); err != nil {
			return exitUsage
		}
		return exitError
	}
	auth := statusDeployAuth(cfg, board)
	payload := newStatusPayloadWithTiers(newStatusPayloadWithDeployAuth(board, fleet, global, auth), tp)
	payload.Lifecycle = lifecycle
	payload.BillingMode = billingMode(cfg.Usage)
	diskInfo := statusDiskProbe(cfg)
	payload.Disk = &diskInfo
	head := billingLine(cfg.Usage)
	if payload.BillingMode == config.UsageModeSubscription {
		role := usageRoleOf(cfg.RepoRoot)
		payload.UsageRole = &role
		head += "\n" + usageRoleLine(role)
		if fb := statusAgyFallback(cfg); fb != nil {
			payload.AgyFallback = fb
			head += "\n" + term.ScrubTerminalText(agyFallbackLine(*fb))
		}
	}
	head += "\n" + term.ScrubTerminalText(diskLine(diskInfo))
	emitTo(stdout, stderr, payload, head+"\n"+renderStatusWithTiers(board, auth, fleet, global, tp)+term.ScrubTerminalText(renderLifecycle(lifecycle)), opts.json)
	return exitOK
}

// runQuestionsSubcommand lists unanswered questions in Board.PendingQuestions order.
func runQuestionsSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if code, ok := parseNoPositional(newSubcommandFlags(questionsSubcommand), argv, questionsUsage, stdout, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	board, err := store.New(cfg, nil).LoadBoard()
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	payload := questionPayloads(board.PendingQuestions())
	lines := make([]string, 0, len(payload))
	for _, question := range payload {
		lines = append(lines, fmt.Sprintf("[%s] %s: %s", question.Run, question.QuestionID, question.Question))
	}
	text := "no pending questions"
	if len(lines) != 0 {
		text = strings.Join(lines, "\n")
	}
	// Question.Text is journal-backed, operator-supplied and untrusted — the
	// same string the `status` command scrubs before it reaches a terminal.
	// Scrub the completed document once, for the same reason:
	// an escape sequence split across two independently-built lines must not
	// become active at the join. The JSON payload stays raw.
	emitTo(stdout, stderr, payload, term.ScrubTerminalText(text), opts.json)
	return exitOK
}

func statusUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] status\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Show the scheduler board without changing it."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "status also prints the tier binding table (persona, tier, per-provider model / effort, top tier marked) when the checkout defines personas."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "\nThis subcommand takes no options of its own; the global ones go"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "BEFORE it, e.g. `%s --repo /path --json status`.\n", config.Program); err != nil {
		return
	}
}

func questionsUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] questions\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "List unanswered scheduler questions without changing them."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "\nThis subcommand takes no options of its own; the global ones go"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "BEFORE it, e.g. `%s --repo /path --json questions`.\n", config.Program); err != nil {
		return
	}
}

type statusPayload struct {
	Lifecycle   *lifecycleconfig.Effective `json:"lifecycle,omitempty"`
	BillingMode string                     `json:"billing_mode"`
	// UsageRole is the usage role read from the usage-writer record; nil (omitted) in API mode.
	UsageRole *usageRolePayload  `json:"usage_role,omitempty"`
	Runs      []runPayload       `json:"runs"`
	Scheduler schedulerPayload   `json:"scheduler"`
	Questions []statusQuestion   `json:"questions"`
	Blocked   []blockedPayload   `json:"blocked"`
	Exhausted []exhaustedPayload `json:"exhausted"`
	// HumanGated lists active runs parked waiting on a person whose episode is not yet alerted; always a list (scheduler.HumanGatedParks).
	HumanGated []map[string]any `json:"human_gated"`
	Stalled    []stalledPayload `json:"stalled"`
	// StuckHandoffs lists active runs whose handoff the scheduler cannot finish.
	StuckHandoffs []stuckHandoffPayload `json:"stuck_handoffs"`
	// Fleet is the repository's one fleet, null when no registration exists.
	Fleet *statusFleet `json:"fleet"`
	// Drains lists every active drain entry in journal order; always a list.
	Drains []statusDrain `json:"drains"`
	// Pauses lists every operator pause on admission; always a list.
	Pauses []pausePayload `json:"pauses"`
	// DeployAuth is the blanket deploy authorization; nil (omitted) when inactive and unheld.
	DeployAuth *drainstatus.DeployAuth `json:"deploy_auth,omitempty"`
	// Tiers is the tier binding table; nil (omitted) when the checkout defines no persona.
	Tiers *tiersPayload `json:"tiers,omitempty"`
	// AgyFallback is the google-ai-ultra -> agy fallback; nil (omitted) unless it is active or forced in subscription mode.
	AgyFallback *agyFallbackPayload `json:"agy_fallback,omitempty"`
	// Disk is the host disk pressure picture from fast statfs probes and the
	// persisted <stateDir>/disk-state.json; it walks no directory. The status
	// command always sets it; a payload built without the command omits it.
	Disk *statusDisk `json:"disk,omitempty"`
}

// statusDisk is the `disk` object of `lotan status --json`. HoldActive and
// HoldReason are what the scheduler last persisted; the pressure flags and
// Mounts are measured now. Error is set when the probe itself failed, and
// then Mounts is empty.
type statusDisk struct {
	Enabled          bool              `json:"enabled"`
	Tier             string            `json:"tier"`
	HoldActive       bool              `json:"hold_active"`
	HoldReason       string            `json:"hold_reason"`
	SoftPressure     bool              `json:"soft_pressure"`
	HardPressure     bool              `json:"hard_pressure"`
	Mounts           []statusDiskMount `json:"mounts"`
	LastCheckedAt    string            `json:"last_checked_at"`
	LastReclaimAt    string            `json:"last_reclaim_at"`
	LastReclaimBytes int64             `json:"last_reclaim_bytes"`
	Error            string            `json:"error"`
}

// statusDiskMount is one deduplicated monitored filesystem.
type statusDiskMount struct {
	Roles          []string `json:"roles"`
	Path           string   `json:"path"`
	TotalBytes     uint64   `json:"total_bytes"`
	AvailBytes     uint64   `json:"avail_bytes"`
	FreePercent    float64  `json:"free_percent"`
	InodesMeasured bool     `json:"inodes_measured"`
	FreeInodes     uint64   `json:"free_inodes"`
	TotalInodes    uint64   `json:"total_inodes"`
}

// statusDiskProbe measures the disk for `status`: statfs probes plus the
// persisted disk-state.json, never a recursive walk. It is a package-level
// seam so the golden status tests stay deterministic across hosts.
var statusDiskProbe = func(cfg config.Config) statusDisk {
	out := statusDisk{Enabled: cfg.Disk.Enabled, Tier: string(disk.TierOK), Mounts: []statusDiskMount{}}
	rep, err := disk.NewManager(diskManagerConfig(cfg)).Status()
	if err != nil {
		out.Error = err.Error()
		// The persisted hold is still the best evidence of a hold.
		if st, loadErr := disk.LoadState(cfg.StateDir); loadErr == nil {
			out.HoldActive, out.HoldReason, out.Tier = st.HoldActive, st.HoldReason, string(st.Tier)
		}
		return out
	}
	st := rep.State
	out.Tier = string(rep.Decision.Tier)
	out.HoldActive, out.HoldReason = st.HoldActive, st.HoldReason
	out.SoftPressure, out.HardPressure = rep.Decision.SoftPressure, rep.Decision.HardPressure
	out.LastCheckedAt = formatStatusTime(st.LastCheckedAt)
	out.LastReclaimAt = formatStatusTime(st.LastReclaimAt)
	out.LastReclaimBytes = st.LastReclaimBytes
	for _, m := range rep.Mounts {
		roles := m.Roles
		if len(roles) == 0 {
			roles = []string{m.Role}
		}
		out.Mounts = append(out.Mounts, statusDiskMount{
			Roles: roles, Path: m.Path, TotalBytes: m.TotalBytes, AvailBytes: m.AvailBytes,
			FreePercent: m.FreePercent(), InodesMeasured: m.InodesMeasured, FreeInodes: m.FreeInodes, TotalInodes: m.TotalInodes,
		})
	}
	return out
}

func formatStatusTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// diskLine is the one `disk:` line of `status`: free space per monitored
// filesystem, led by a soft warning or the active hard-floor hold.
func diskLine(d statusDisk) string {
	parts := make([]string, 0, len(d.Mounts))
	for _, m := range d.Mounts {
		part := fmt.Sprintf("%s %s free (%.0f%%)", strings.Join(m.Roles, "+"), diskBytes(int64(m.AvailBytes)), m.FreePercent) //nolint:gosec // capacities fit int64
		if m.InodesMeasured && m.TotalInodes > 0 {
			part += fmt.Sprintf(", inodes %.0f%% free", float64(m.FreeInodes)/float64(m.TotalInodes)*100)
		}
		parts = append(parts, part)
	}
	var line string
	switch {
	case d.HoldActive:
		reason := d.HoldReason
		if reason == "" {
			reason = "a monitored mount is below the hard floor"
		}
		line = "disk: HOLD — hard floor, new spawns held until free space recovers: " + reason
		if len(parts) > 0 {
			line += " (" + strings.Join(parts, "; ") + ")"
		}
	case d.Error != "":
		line = "disk: unavailable — " + d.Error
	case d.HardPressure:
		line = "disk: HARD FLOOR breached, the next tick reclaims then holds — " + strings.Join(parts, "; ")
	case d.SoftPressure:
		line = "disk: SOFT WARNING, free space below the soft floor — " + strings.Join(parts, "; ")
	default:
		line = "disk: ok — " + strings.Join(parts, "; ")
	}
	if !d.Enabled {
		line += " [hygiene disabled]"
	}
	return line
}

type statusFleet struct {
	TabBase              string  `json:"tab_base"`
	HomePaneID           *string `json:"home_pane_id"`
	Source               string  `json:"source"`
	MaxPriority          *int    `json:"max_priority"`
	EffectiveMaxPriority int     `json:"effective_max_priority"`
}

// statusDrain is one drain entry as status reports it.
type statusDrain struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	MaxPriority *int     `json:"max_priority"`
	Note        string   `json:"note"`
	SetBy       string   `json:"set_by"`
	SetAt       string   `json:"set_at"`
	Allowed     []string `json:"allowed"`
	// Closeout is the epic's closeout in flight; absent when none.
	Closeout *model.EpicCloseout `json:"closeout,omitempty"`
}

type schedulerPayload struct {
	Failing      bool   `json:"failing"`
	FailingSince string `json:"failing_since"`
	Error        string `json:"error"`
}

type runPayload struct {
	Run                string   `json:"run"`
	Stage              string   `json:"stage"`
	Lifecycle          string   `json:"lifecycle"`
	Pane               *string  `json:"pane"`
	Branch             string   `json:"branch"`
	Domain             string   `json:"domain"`
	Worktree           string   `json:"worktree"`
	PR                 int64    `json:"pr"`
	NeedsInput         bool     `json:"needs_input"`
	Blocked            bool     `json:"blocked"`
	BlockedBy          []string `json:"blocked_by"`
	BlockedReason      string   `json:"blocked_reason"`
	Exhausted          bool     `json:"exhausted"`
	ExhaustedReason    string   `json:"exhausted_reason"`
	ExhaustedNode      string   `json:"exhausted_node"`
	Stalled            bool     `json:"stalled"`
	StalledReason      string   `json:"stalled_reason"`
	HandoffStuck       bool     `json:"handoff_stuck"`
	HandoffStuckKind   string   `json:"handoff_stuck_kind"`
	HandoffStuckReason string   `json:"handoff_stuck_reason"`
	RefreshHeld        bool     `json:"refresh_held"`
	Title              string   `json:"title"`
}

type statusQuestion struct {
	Run        string `json:"run"`
	QuestionID string `json:"question_id"`
	Question   string `json:"question"`
	AskedBy    string `json:"asked_by"`
}

type questionPayload struct {
	Run        string   `json:"run"`
	QuestionID string   `json:"question_id"`
	Question   string   `json:"question"`
	AskedBy    string   `json:"asked_by"`
	Options    []string `json:"options"`
	AskedAt    string   `json:"asked_at"`
}

type blockedPayload struct {
	Run       string   `json:"run"`
	Bead      string   `json:"bead"`
	BlockedBy []string `json:"blocked_by"`
	Reason    string   `json:"reason"`
	Source    string   `json:"source"`
	Since     string   `json:"since"`
	Title     string   `json:"title"`
}

type exhaustedPayload struct {
	Run    string `json:"run"`
	Bead   string `json:"bead"`
	Reason string `json:"reason"`
	Node   string `json:"node"`
	Source string `json:"source"`
	Since  string `json:"since"`
	Title  string `json:"title"`
}

type stalledPayload struct {
	Run    string `json:"run"`
	Bead   string `json:"bead"`
	Pane   string `json:"pane"`
	Reason string `json:"reason"`
	Since  string `json:"since"`
	Title  string `json:"title"`
}

type stuckHandoffPayload struct {
	Run    string `json:"run"`
	Bead   string `json:"bead"`
	Pane   string `json:"pane"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	Since  string `json:"since"`
	Title  string `json:"title"`
}

func newStatusPayload(board model.Board, fleet *fleets.Registration, global int) statusPayload {
	return newStatusPayloadWithDeployAuth(board, fleet, global, standaloneDeployAuth(board))
}

// newStatusPayloadWithDeployAuth is newStatusPayload carrying auth as the
// payload's deploy authorization, which the caller read for the repository's
// mode (see statusDeployAuth).
func newStatusPayloadWithDeployAuth(board model.Board, fleet *fleets.Registration, global int, auth *drainstatus.DeployAuth) statusPayload {
	runs := make([]runPayload, 0, len(board.Runs))
	for _, run := range board.AllRuns() {
		runs = append(runs, runPayloadFor(run))
	}
	blockedRuns := board.BlockedRuns()
	blocked := make([]blockedPayload, 0, len(blockedRuns))
	for _, run := range blockedRuns {
		blocked = append(blocked, blockedPayloadFor(run))
	}
	parks := scheduler.HumanGatedParks(board)
	humanGated := make([]map[string]any, 0, len(parks))
	for _, p := range parks {
		humanGated = append(humanGated, scheduler.HumanGatedSummary(p))
	}
	exhaustedRuns := board.ExhaustedRuns()
	exhausted := make([]exhaustedPayload, 0, len(exhaustedRuns))
	for _, run := range exhaustedRuns {
		exhausted = append(exhausted, exhaustedPayloadFor(run))
	}
	stalledRuns := board.StalledRuns()
	stalled := make([]stalledPayload, 0, len(stalledRuns))
	for _, run := range stalledRuns {
		stalled = append(stalled, stalledPayloadFor(run))
	}
	stuckRuns := board.HandoffStuckRuns()
	stuckHandoffs := make([]stuckHandoffPayload, 0, len(stuckRuns))
	for _, run := range stuckRuns {
		stuckHandoffs = append(stuckHandoffs, stuckHandoffPayloadFor(run))
	}
	var fleetPayload *statusFleet
	if fleet != nil {
		effective, _ := statusEffectiveCutoff(*fleet, global)
		fleetPayload = &statusFleet{TabBase: fleet.TabBase, HomePaneID: fleet.HomePaneID, Source: fleet.Source, MaxPriority: fleet.MaxPriority, EffectiveMaxPriority: effective}
	}
	return statusPayload{
		Runs: runs, Scheduler: schedulerPayload{Failing: board.SchedulerHealth.Failing(), FailingSince: board.SchedulerHealth.FailingSince, Error: board.SchedulerHealth.Error},
		Questions: statusQuestions(board.PendingQuestions()), Blocked: blocked, Exhausted: exhausted, HumanGated: humanGated, Stalled: stalled, StuckHandoffs: stuckHandoffs, Fleet: fleetPayload, Drains: statusDrains(board),
		Pauses:     pausePayloads(board, board.Pauses),
		DeployAuth: auth,
	}
}

// standaloneDeployAuth is the local _scheduler journal's grant as status
// surfaces it; nil when inactive and unheld.
func standaloneDeployAuth(board model.Board) *drainstatus.DeployAuth {
	return drainstatus.NewDeployAuth(board.DeployAuth, deployAuthNow(), false, "")
}

// statusDeployAuth is the deploy authorization lotan status surfaces. In a
// hub-worker repository, or a hub-dispatched worker pane ($LOTAN_HUB_LEASE),
// the grant lives on lotan-server, not in the local _scheduler journal, so it
// is read from the host's hub deploy-auth mirror (offline, no hub call) with
// the same fail-closed evaluation as `drain deploy-auth`. Otherwise it is the
// folded journal grant. nil when inactive and unheld.
func statusDeployAuth(cfg config.Config, board model.Board) *drainstatus.DeployAuth {
	if os.Getenv(worker.EnvHubLease) == "" && serverFor(cfg).Mode != config.ServerModeWorker {
		return standaloneDeployAuth(board)
	}
	doc := deployAuthFromMirror(cfg, deployAuthNow())
	if !doc.Active && !doc.DeployHold {
		return nil
	}
	out := &drainstatus.DeployAuth{
		Active: doc.Active, Effective: doc.Effective, Status: doc.Status,
		DeployHold: doc.DeployHold, HoldReason: doc.HoldReason,
	}
	if g := doc.Grant; g != nil && doc.Active {
		out.GrantID, out.GrantedBy, out.GrantedAt, out.ExpiresAt, out.NoExpiry, out.Note = g.GrantID, g.GrantedBy, g.GrantedAt, g.ExpiresAt, g.NoExpiry, g.Note
	}
	return out
}

// statusDrains is the folded drain list as status reports it, read through
// drains.Entries; never nil.
func statusDrains(board model.Board) []statusDrain {
	entries := drains.Entries(board)
	out := make([]statusDrain, 0, len(entries))
	for _, entry := range entries {
		out = append(out, statusDrain{ID: entry.ID, Kind: string(entry.Kind), MaxPriority: entry.MaxPriority, Note: entry.Note, SetBy: entry.SetBy, SetAt: entry.SetAt, Allowed: nonNilStrings(entry.Allowed), Closeout: entry.Closeout})
	}
	return out
}

func runPayloadFor(run model.RunState) runPayload {
	pr := int64(0)
	if run.PR != nil {
		pr = run.PR.Number
	}
	return runPayload{Run: run.RunID, Stage: run.Stage(), Lifecycle: string(run.Lifecycle), Pane: run.PaneID, Branch: run.Branch, Domain: run.Domain, Worktree: run.Worktree, PR: pr, NeedsInput: run.NeedsInput(), Blocked: run.Blocked, BlockedBy: nonNilStrings(run.BlockedBy), BlockedReason: run.BlockedReason, Exhausted: run.Exhausted, ExhaustedReason: run.ExhaustedReason, ExhaustedNode: run.ExhaustedNode, Stalled: run.Stalled, StalledReason: run.StalledReason, HandoffStuck: run.HandoffStuck, HandoffStuckKind: run.HandoffStuckKind, HandoffStuckReason: run.HandoffStuckReason, RefreshHeld: run.RefreshHeld, Title: run.Title}
}

func statusQuestions(pending []model.PendingQuestion) []statusQuestion {
	out := make([]statusQuestion, 0, len(pending))
	for _, pair := range pending {
		out = append(out, statusQuestion{Run: pair.RunID, QuestionID: pair.Question.ID, Question: pair.Question.Text, AskedBy: pair.Question.Actor})
	}
	return out
}

func questionPayloads(pending []model.PendingQuestion) []questionPayload {
	out := make([]questionPayload, 0, len(pending))
	for _, pair := range pending {
		out = append(out, questionPayload{Run: pair.RunID, QuestionID: pair.Question.ID, Question: pair.Question.Text, AskedBy: pair.Question.Actor, Options: nonNilStrings(pair.Question.Options), AskedAt: pair.Question.AskedAt})
	}
	return out
}

func blockedPayloadFor(run model.RunState) blockedPayload {
	return blockedPayload{Run: run.RunID, Bead: run.BeadID, BlockedBy: nonNilStrings(run.BlockedBy), Reason: run.BlockedReason, Source: run.BlockedSource, Since: run.BlockedAt, Title: run.Title}
}

func exhaustedPayloadFor(run model.RunState) exhaustedPayload {
	return exhaustedPayload{Run: run.RunID, Bead: run.BeadID, Reason: run.ExhaustedReason, Node: run.ExhaustedNode, Source: run.ExhaustedSource, Since: run.ExhaustedAt, Title: run.Title}
}

func stalledPayloadFor(run model.RunState) stalledPayload {
	pane := ""
	if run.PaneID != nil {
		pane = *run.PaneID
	}
	return stalledPayload{Run: run.RunID, Bead: run.BeadID, Pane: pane, Reason: run.StalledReason, Since: run.StalledAt, Title: run.Title}
}

func stuckHandoffPayloadFor(run model.RunState) stuckHandoffPayload {
	pane := ""
	if run.PaneID != nil {
		pane = *run.PaneID
	}
	return stuckHandoffPayload{Run: run.RunID, Bead: run.BeadID, Pane: pane, Kind: run.HandoffStuckKind, Reason: run.HandoffStuckReason, Since: run.HandoffStuckAt, Title: run.Title}
}

// renderBoard is the board's plain-text rendering, and it has exactly ONE
// return on purpose. The status command ships through renderStatus, its own
// single scrubbed exit, not through renderBoard; renderBoard is kept unchanged
// so its tests keep pinning the board-only rendering and the scrub rule below.
//
// Journal-backed titles, health text and questions are untrusted terminal
// input, so the completed document is scrubbed once here — once, so that an
// escape sequence split across two independently-built lines cannot become
// active at the join boundary. THE SINGLE EXIT IS THE CONTROL. An earlier
// shape returned early for the no-runs board, BEFORE the scrub, and that
// board is not empty: it still carries SchedulerHealth.Error (which
// interpolates `bd` output), the PAUSED lines (Domain, SetBy, Note) and the
// per-drain lines (Epic, SetBy, Note). Every
// line-building decision therefore lives in boardLines, which returns lines
// and cannot emit, and the only way out of here runs the scrub. Do not add a
// second return; add a branch to boardLines instead.
func renderBoard(board model.Board) string {
	return term.ScrubTerminalText(strings.Join(boardLines(board), "\n"))
}

// renderStatus is the status command's plain-text rendering and its single
// scrubbed exit: the board's lines plus the repository's one fleet, joined and
// scrubbed once, for the reason renderBoard documents. Do not add a second return.
func renderStatus(board model.Board, fleet *fleets.Registration, global int) string {
	return term.ScrubTerminalText(strings.Join(append(boardLines(board), statusFleetLines(fleet, global)...), "\n"))
}

// newStatusPayloadWithTiers returns base carrying the binding table tp; a nil
// tp leaves the payload, and so its JSON, exactly as newStatusPayload built it.
func newStatusPayloadWithTiers(base statusPayload, tp *tiersPayload) statusPayload {
	base.Tiers = tp
	return base
}

// renderStatusWithTiers is renderStatus with the binding table appended after
// the fleet lines. It is the status command's single scrubbed exit, for the
// reason renderBoard documents. Do not add a second return.
func renderStatusWithTiers(board model.Board, auth *drainstatus.DeployAuth, fleet *fleets.Registration, global int, tp *tiersPayload) string {
	lines := append(boardLinesWithDeployAuth(board, auth), statusFleetLines(fleet, global)...)
	return term.ScrubTerminalText(strings.Join(append(lines, renderTiersReport(tp)...), "\n"))
}

// statusFleetOf is the repository's one fleet as status shows it: the
// registration of the fleet cfg resolves to (config.SingleFleet), nil when no
// registration exists. The registry is still keyed by the domain its earlier
// binaries stamped, so when it holds several the first in domain order stands
// for the fleet.
func statusFleetOf(cfg config.Config, regs []fleets.Registration) *fleets.Registration {
	if _, ok := cfg.SingleFleet(); !ok || len(regs) == 0 {
		return nil
	}
	return &regs[0]
}

func statusFleetLines(fleet *fleets.Registration, global int) []string {
	if fleet == nil {
		return nil
	}
	// home_pane_id is only type-checked on read, and the document scrub
	// keeps LF/TAB and bidi controls, so it is rendered as the name it is.
	pane := "-"
	if fleet.HomePaneID != nil {
		if scrubbed := term.ScrubName(*fleet.HomePaneID); scrubbed != "" {
			pane = scrubbed
		}
	}
	effective, origin := statusEffectiveCutoff(*fleet, global)
	return []string{fmt.Sprintf("fleet: tab=%s pane=%s source=%s cutoff=p%d (%s)", fleet.TabBase, pane, fleet.Source, effective, origin)}
}

// statusEffectiveCutoff is the cutoff the scheduler applies to reg's fleet
// and whose it is, read from selection.EffectiveCutoff so status reports
// exactly the rule Select enforces.
func statusEffectiveCutoff(reg fleets.Registration, global int) (int, string) {
	k := selection.EffectiveCutoff(selection.Cutoff{Level: global}, reg.Domain, reg.MaxPriority)
	if k.Own() {
		return k.Level, "attach"
	}
	return k.Level, "global"
}

// boardLines builds the board's lines; its callers scrub the joined document.
// It returns rather than joins so that no branch here can reach a terminal
// without passing a caller's scrub.
func boardLines(board model.Board) []string {
	return boardLinesWithDeployAuth(board, standaloneDeployAuth(board))
}

// boardLinesWithDeployAuth is boardLines with auth as the deploy-auth line's
// source (see statusDeployAuth); nil omits the line.
func boardLinesWithDeployAuth(board model.Board, auth *drainstatus.DeployAuth) []string {
	lines := schedulerHealthLines(board.SchedulerHealth)
	lines = append(lines, boardPauseLines(board)...)
	lines = append(lines, boardDrainLines(board.Focuses, board.EpicCloseouts)...)
	lines = append(lines, boardDeployAuthLines(auth)...)
	if len(board.Runs) == 0 && len(board.SchedulerQuestions) == 0 {
		return append(lines, "no runs on record")
	}
	lines = append(lines, "runs:")
	runs := board.AllRuns()
	sort.SliceStable(runs, func(i, j int) bool {
		if runs[i].Active() != runs[j].Active() {
			return runs[i].Active()
		}
		return runs[i].RunID < runs[j].RunID
	})
	for _, run := range runs {
		lines = append(lines, renderRunLine(run))
	}
	lines = appendRunSection(lines, "exhausted:", board.ExhaustedRuns(), renderExhaustedLine)
	lines = appendRunSection(lines, "blocked:", board.BlockedRuns(), renderBlockedLine)
	lines = appendRunSection(lines, "stalled:", board.StalledRuns(), renderStalledLine)
	lines = appendRunSection(lines, "handoff stuck:", board.HandoffStuckRuns(), renderHandoffStuckLine)
	if pending := board.PendingQuestions(); len(pending) != 0 {
		lines = append(lines, "pending questions:")
		for _, pair := range pending {
			lines = append(lines, fmt.Sprintf("  [%s] %s: %s", pair.RunID, pair.Question.ID, pair.Question.Text))
		}
	}
	return lines
}

func appendRunSection(lines []string, heading string, runs []model.RunState, render func(model.RunState) string) []string {
	if len(runs) == 0 {
		return lines
	}
	lines = append(lines, heading)
	for _, run := range runs {
		lines = append(lines, render(run))
	}
	return lines
}

func renderRunLine(run model.RunState) string {
	line := fmt.Sprintf("  %s %s pane=%s owner=%s branch=%s  %s", renderPad(run.RunID, 18), renderPad(run.Stage(), 14), renderPad(renderPane(run), 12), renderPad(renderOr(run.Domain, "-"), 10), renderOr(run.Branch, "-"), run.Title)
	if run.RefreshHeld {
		line += " [REFRESH HOLD]"
	}
	return line
}

func renderExhaustedLine(run model.RunState) string {
	reason := renderOr(run.ExhaustedReason, renderUnnamedExhaustion)
	at := ""
	if run.ExhaustedNode != "" {
		at = " (at " + run.ExhaustedNode + ")"
	}
	return fmt.Sprintf("  %s %s%s", renderPad(run.RunID, 18), reason, at)
}

func renderBlockedLine(run model.RunState) string {
	reason := ""
	if run.BlockedReason != "" {
		reason = ": " + run.BlockedReason
	}
	return fmt.Sprintf("  %s %s%s", renderPad(run.RunID, 18), boardBlockedByPhrase(run.BlockedBy), reason)
}

func renderHandoffStuckLine(run model.RunState) string {
	return fmt.Sprintf("  %s pane=%s kind=%s: %s \u2014 %s",
		renderPad(run.RunID, 18), renderPane(run), renderOr(run.HandoffStuckKind, "-"),
		run.HandoffStuckReason, stuckHandoffRemedyFor(run.HandoffStuckKind))
}

func renderStalledLine(run model.RunState) string {
	return fmt.Sprintf("  %s pane=%s: %s", renderPad(run.RunID, 18), renderPane(run), run.StalledReason)
}

func renderPane(run model.RunState) string {
	if run.PaneID == nil || *run.PaneID == "" {
		return "-"
	}
	return *run.PaneID
}

func boardBlockedByPhrase(blockedBy []string) string {
	if len(blockedBy) == 0 {
		return renderNoNamedBlocker
	}
	return "blocked by " + strings.Join(blockedBy, ", ")
}

func schedulerHealthLines(health model.SchedulerHealth) []string {
	if !health.Failing() {
		return nil
	}
	return []string{"SCHEDULER FAILING — a tick threw and no run of clean ticks has closed the episode since; reconciles are being missed:", fmt.Sprintf("  failing since %s — first error: %s", health.FailingSince, health.Error)}
}

// boardPauseLines renders one PAUSED block per pause, in journal order. A
// pause whose scope has no slot holder reads PAUSED, DRAINED.
func boardPauseLines(board model.Board) []string {
	var lines []string
	for _, pause := range board.Pauses {
		scope := pauseEveryFleet
		if pause.Domain != "" {
			scope = "fleet " + pause.Domain
		}
		if held := pauseActive(board, pause); held > 0 {
			lines = append(lines, fmt.Sprintf("PAUSED — %s: no new work is admitted; %d run(s) in flight", scope, held))
		} else {
			lines = append(lines, fmt.Sprintf("PAUSED, DRAINED — %s: no new work is admitted; no run holds a pane", scope))
		}
		lines = append(lines, fmt.Sprintf("  set by %s at %s", renderOr(pause.SetBy, "unknown"), renderOr(pause.SetAt, "unknown")))
		if pause.Note != "" {
			lines = append(lines, "  note: "+pause.Note)
		}
	}
	return lines
}

// boardDrainLines renders one `drains:` block: a line per entry in journal
// order, the one sentence saying only drained work is admitted, and, per
// entry, its ceiling, note and released beads. A ceiling drain's ceiling is
// read from the folded board alone. An entry whose epic has a closeout in
// closeouts gets one line for it.
func boardDrainLines(entries []model.Focus, closeouts map[string]model.EpicCloseout) []string {
	if len(entries) == 0 {
		return nil
	}
	lines := []string{"drains:"}
	for _, entry := range entries {
		kind := "epic"
		if entry.Bead {
			kind = "bead"
		}
		lines = append(lines, fmt.Sprintf("  %s %s: set by %s at %s", kind, entry.Epic, renderOr(entry.SetBy, "unknown"), renderOr(entry.SetAt, "unknown")))
		if entry.MaxPriority != nil {
			lines = append(lines, fmt.Sprintf("    ceiling: P%d (only P0-P%d plus their blockers are worked)", *entry.MaxPriority, *entry.MaxPriority))
		}
		if entry.Note != "" {
			lines = append(lines, "    note: "+entry.Note)
		}
		if len(entry.Allowed) != 0 {
			lines = append(lines, "    released with "+config.Program+" drain allow: "+strings.Join(entry.Allowed, ", "))
		}
		if closeout, ok := closeouts[entry.Epic]; ok {
			lines = append(lines, "    "+drainstatus.NewCloseout(closeout).Line())
		}
	}
	return append(lines, "  only drained work is admitted; "+config.Program+" drain remove <id> ends one")
}

// boardDeployAuthLines is the one deploy-auth line of an active blanket
// deploy authorization or a deploy hold; none when inactive and unheld.
func boardDeployAuthLines(auth *drainstatus.DeployAuth) []string {
	if auth == nil {
		return nil
	}
	return []string{strings.TrimRight(auth.Line(), "\n")}
}
