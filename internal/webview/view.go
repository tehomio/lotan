// Package webview is the pure mapping from the board, fleet registrations and
// tracker listings to the View a shachar loop pushes to the shachar-server hub
// (internal/hubclient maps it one to one onto hubpb.BoardView). Compose
// never calls bd, reads a clock or touches the filesystem: every input,
// including Now and the tracker listings, arrives in Inputs.
//
// Every string in the View is journal or tracker text passed through
// unescaped, by design: the renderer escapes it for its own context.
package webview

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// The attention kinds, in the order attentionOf tries them for a run.
const (
	KindBlocked      = "blocked"
	KindExhausted    = "exhausted"
	KindStalled      = "stalled"
	KindHandoffStuck = "handoff-stuck"
)

// Inputs is everything Compose reads. It is not serialized.
type Inputs struct {
	Board        model.Board
	Registration *fleets.Registration
	Selection    config.Selection
	Mode         config.SelectionMode
	// Drains is the CLI drain status measurement. When the tracker cannot
	// be read, Compose instead shows the folded drain identities without progress.
	Drains        []drainstatus.Entry
	Unfinished    []beads.Record
	ResearchGoals map[string]string
	// ResearchFindings is every tracker record filed as a Research finding (FindingRoot non-empty);
	// Collect fills it from Unfinished through FindingRecords. Compose lists, per approval run, the
	// ones for the run's Research root whose status is not closed. Ignored when TrackerErr is non-nil.
	ResearchFindings []beads.Record
	// TrackerErr is non-nil when a tracker read failed. No partial tracker
	// data is shown, but folded journal state remains visible.
	TrackerErr     error
	Now            time.Time
	RefreshSeconds float64
	// Terminals is the addresses of the live hc terminals on the local core.
	// A run whose recorded pane id equals one of them gets a RunView.Terminal
	// on machine LocalMachine; nil joins nothing.
	Terminals []string
}

// LocalMachine is the machine id the hub uses for the client's own hc core.
const LocalMachine = "local"

// TerminalRef locates a run's terminal for the hub's attach.
type TerminalRef struct {
	Machine  string `json:"machine"`
	Terminal string `json:"terminal"`
}

// View is the board as the hub dashboard shows it.
type View struct {
	GeneratedAt    string               `json:"generated_at"`
	Mode           config.SelectionMode `json:"mode"`
	RefreshSeconds float64              `json:"refresh_seconds"`
	Scheduler      SchedulerView        `json:"scheduler"`
	Tracker        TrackerView          `json:"tracker"`
	Drains         []DrainView          `json:"drains"`
	Fleet          FleetView            `json:"fleet"`
}

// SchedulerView is whether the scheduler's own ticks are getting through.
// Error is the failing tick's error text verbatim, and TrackerView.Error is
// the tracker error's: the hub has no authentication (a trusted LAN), so both
// are visible to anyone who can reach it.
type SchedulerView struct {
	Failing      bool   `json:"failing"`
	FailingSince string `json:"failing_since"`
	Error        string `json:"error"`
}

// TrackerView is whether the tracker listings were readable.
type TrackerView struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// DrainView adds journal provenance to the shared drain measurement.
type DrainView struct {
	drainstatus.Entry
	SetBy string `json:"set_by"`
	SetAt string `json:"set_at"`
}

// MarshalJSON omits drainstatus.Entry fields that hubpb.DrainView does not
// carry; hub.proto stays untouched per openspec/changes/epic-post-merge-deadlock/design.md §4.
func (d DrainView) MarshalJSON() ([]byte, error) {
	type drainViewJSON DrainView
	d.PostMerge = nil
	d.Wedged = false
	d.WedgedReason = ""
	return json.Marshal(drainViewJSON(d))
}

// FleetView is the repository's fleet, even before a fleet registers.
type FleetView struct {
	TabBase           string         `json:"tab_base"`
	Source            string         `json:"source"`
	Cutoff            int            `json:"cutoff"`
	InProgress        []RunView      `json:"in_progress"`
	Attention         []RunView      `json:"attention"`
	Questions         []QuestionView `json:"questions"`
	ResearchPending   []RequestView  `json:"research_pending"`
	ResearchApprovals []ApprovalView `json:"research_approvals"`
	ResearchEligible  []BeadView     `json:"research_eligible"`
}

// RunView is one run; Kind, Reason and Since are set for attention entries.
type RunView struct {
	Run        string `json:"run"`
	Bead       string `json:"bead"`
	Title      string `json:"title"`
	Stage      string `json:"stage"`
	Lifecycle  string `json:"lifecycle"`
	Workflow   string `json:"workflow"`
	Pane       string `json:"pane"`
	Branch     string `json:"branch"`
	PR         string `json:"pr"`
	NeedsInput bool   `json:"needs_input"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason"`
	Since      string `json:"since"`
	// Terminal is the run's hc terminal when its pane id is a live local
	// terminal; omitted otherwise.
	Terminal *TerminalRef `json:"terminal,omitempty"`
}

// QuestionView is one unanswered question.
type QuestionView struct {
	Run        string   `json:"run"`
	QuestionID string   `json:"question_id"`
	Question   string   `json:"question"`
	AskedBy    string   `json:"asked_by"`
	Options    []string `json:"options"`
	AskedAt    string   `json:"asked_at"`
}

// RequestView is one pending research request.
type RequestView struct {
	Bead        string `json:"bead"`
	Title       string `json:"title"`
	RequestedAt string `json:"requested_at"`
}

// BeadView is one bead Research could be requested for.
type BeadView struct {
	Bead     string `json:"bead"`
	Title    string `json:"title"`
	Priority int    `json:"priority"`
}

// norm is the fold the selection package uses for statuses and labels.
func norm(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// Compose maps in to the View. It is pure: it never mutates in, and two calls
// on the same Inputs return deeply equal Views.
func Compose(in Inputs) View {
	c := composer{in: in, trackerOK: in.TrackerErr == nil, activeRuns: in.Board.Active()}
	view := View{
		GeneratedAt: events.FormatTS(in.Now), Mode: in.Mode, RefreshSeconds: in.RefreshSeconds,
		Scheduler: SchedulerView{
			Failing:      in.Board.SchedulerHealth.Failing(),
			FailingSince: in.Board.SchedulerHealth.FailingSince,
			Error:        in.Board.SchedulerHealth.Error,
		},
		Tracker: TrackerView{OK: c.trackerOK},
		Drains:  c.drains(),
		Fleet:   c.fleet(),
	}
	if !c.trackerOK {
		view.Tracker.Error = in.TrackerErr.Error()
	}
	return view
}

type composer struct {
	in         Inputs
	trackerOK  bool
	activeRuns []model.RunState
}

func (c composer) drains() []DrainView {
	entries := drains.Entries(c.in.Board)
	out := make([]DrainView, 0, len(entries))
	if !c.trackerOK {
		// Keep journal identities visible on failure. Rank zero marks an
		// unmeasured entry, never first place.
		for _, e := range entries {
			entry := drainstatus.Entry{ID: e.ID, Kind: string(e.Kind), MaxPriority: e.MaxPriority, Note: e.Note,
				Blocked: []string{}, NeedsHuman: []string{}, NoAuto: []string{}, PulledIn: []string{}, Outside: []drainstatus.Blocker{}}
			if e.Closeout != nil {
				// The closeout is journal state, so it stays visible without the tracker.
				closeout := drainstatus.NewCloseout(*e.Closeout)
				entry.Closeout = &closeout
			}
			out = append(out, DrainView{Entry: entry, SetBy: e.SetBy, SetAt: e.SetAt})
		}
		return out
	}
	byID := make(map[string]drains.Entry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}
	for _, measurement := range c.in.Drains {
		e := byID[measurement.ID]
		out = append(out, DrainView{Entry: measurement, SetBy: e.SetBy, SetAt: e.SetAt})
	}
	return out
}

func (c composer) fleet() FleetView {
	global := selection.GlobalCutoff(c.in.Selection)
	fv := FleetView{
		Cutoff:     global.Level,
		InProgress: []RunView{}, Attention: []RunView{}, Questions: []QuestionView{},
		ResearchPending: []RequestView{}, ResearchApprovals: c.researchApprovals(), ResearchEligible: []BeadView{},
	}
	if reg := c.in.Registration; reg != nil {
		fv.TabBase, fv.Source = reg.TabBase, reg.Source
		fv.Cutoff = selection.EffectiveCutoff(global, reg.Domain, reg.MaxPriority).Level
	}
	for _, r := range c.activeRuns {
		if !r.Parked() {
			fv.InProgress = append(fv.InProgress, c.withTerminal(runView(r, "", "", "")))
		}
		if kind, reason, since := attentionOf(r); kind != "" {
			fv.Attention = append(fv.Attention, c.withTerminal(runView(r, kind, reason, since)))
		}
	}
	sortRuns(fv.InProgress, c.in.Board)
	sortRuns(fv.Attention, c.in.Board)
	for _, pq := range c.in.Board.PendingQuestions() {
		fv.Questions = append(fv.Questions, questionView(pq))
	}
	for _, req := range c.in.Board.ResearchRequests {
		fv.ResearchPending = append(fv.ResearchPending, RequestView{Bead: req.Bead, Title: req.Title, RequestedAt: req.RequestedAt})
	}
	if c.trackerOK && c.in.Registration != nil {
		eligibility := NewResearchEligibility(c.in.Board, c.in.ResearchGoals, c.in.Selection, c.in.Registration)
		for _, rec := range c.in.Unfinished {
			cand := selection.ParseBead(rec)
			if eligibility.Refusal(cand) == "" {
				fv.ResearchEligible = append(fv.ResearchEligible, BeadView{Bead: rec.ID, Title: rec.Title, Priority: cand.Priority})
			}
		}
	}
	return fv
}

// withTerminal joins rv to the local hc terminal whose address equals its
// pane id; labels are never used for the join.
func (c composer) withTerminal(rv RunView) RunView {
	if rv.Pane != "" && slices.Contains(c.in.Terminals, rv.Pane) {
		rv.Terminal = &TerminalRef{Machine: LocalMachine, Terminal: rv.Pane}
	}
	return rv
}

// attentionOf names the first attention state r is in, in the order blocked,
// exhausted, stalled, handoff-stuck, with its reason and since; "" if none.
func attentionOf(r model.RunState) (kind, reason, since string) {
	switch {
	case r.Blocked:
		return KindBlocked, r.BlockedReason, r.BlockedAt
	case r.Exhausted:
		return KindExhausted, r.ExhaustedReason, r.ExhaustedAt
	case r.Stalled:
		return KindStalled, r.StalledReason, r.StalledAt
	case r.HandoffStuck:
		return KindHandoffStuck, r.HandoffStuckReason, r.HandoffStuckAt
	}
	return "", "", ""
}

// runView maps one run. since "" means the run's StartedAt.
func runView(r model.RunState, kind, reason, since string) RunView {
	if kind == "" {
		since = r.StartedAt
	}
	rv := RunView{
		Run:        r.RunID,
		Bead:       r.BeadID,
		Title:      r.Title,
		Stage:      r.Stage(),
		Lifecycle:  string(r.Lifecycle),
		Workflow:   r.Workflow,
		Branch:     r.Branch,
		NeedsInput: r.NeedsInput(),
		Kind:       kind,
		Reason:     reason,
		Since:      since,
	}
	if r.PaneID != nil {
		rv.Pane = *r.PaneID
	}
	if r.PR != nil {
		rv.PR = r.PR.URL
	}
	return rv
}

// sortRuns orders views active first, then by run id ascending.
func sortRuns(views []RunView, board model.Board) {
	active := func(id string) bool { return board.Runs[id].Active() }
	slices.SortStableFunc(views, func(a, b RunView) int {
		if aa, ba := active(a.Run), active(b.Run); aa != ba {
			if aa {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Run, b.Run)
	})
}

// questionView maps one pending question, with Options never nil.
func questionView(pq model.PendingQuestion) QuestionView {
	q := pq.Question
	return QuestionView{
		Run:        pq.RunID,
		QuestionID: q.ID,
		Question:   q.Text,
		AskedBy:    q.Actor,
		Options:    append([]string{}, q.Options...),
		AskedAt:    q.AskedAt,
	}
}
