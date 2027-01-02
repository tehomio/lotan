package hubdispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// The epic acceptance gate on the dispatcher (design §4): a finished epic
// drain whose epic carries an OpenSpec change is leased, as the epic bead
// itself, to a worker running the read-only "acceptance" workflow pinned to
// the exact tip of origin/epic/<id>. The worker never writes acceptance_json:
// its LeaseReport carries the acceptance manifest, which the hub validates
// and evaluates (internal/acceptance), recording the verdict in the epic's
// metadata, filing remediation child beads or escalating, and giving the
// epic bead back.

// NoteAcceptance marks the release note an acceptance report leaves on the
// epic bead.
const NoteAcceptance = "[hub-acceptance]"

// AcceptanceHooks are the environment the acceptance gate needs. Dispatch
// runs only when EpicBranchTip and ResolveAcceptance are both set.
type AcceptanceHooks struct {
	// EpicBranchTip is the 40-hex commit origin/epic/<epicID> points at, or ""
	// when the branch does not exist or is not known. It is called with the
	// dispatcher's lock held, so it must answer quickly (a cached read); while
	// a read of the tip is still in flight it returns ErrEpicTipPending, and
	// the dispatcher holds a free slot back from ready beads for that epic.
	EpicBranchTip func(ctx context.Context, repo hubstore.Repo, epicID string) (string, error)
	// ResolveAcceptance is the repository's [acceptance] policy; only mode
	// "required" dispatches acceptance.
	ResolveAcceptance func(repo hubstore.Repo) (lifecycleconfig.Acceptance, error)
	// NeverUnattended is the repository's guardrail tokens: a blocking gap
	// carrying one escalates rather than filing a remediation bead. Nil is
	// none (needs-human always escalates).
	NeverUnattended func(repo hubstore.Repo) []string
	// EmitWake delivers the epic-acceptance-escalated wake; nil drops it. It
	// is called without the dispatcher's lock.
	EmitWake func(ctx context.Context, e supervisorflows.WakeException)
}

// ErrEpicTipPending is EpicBranchTip's answer while the tip is being read: the
// epic may need an acceptance run, so a free slot is kept for it rather than
// leased to a ready bead (otherwise the first slot freed after a busy spell
// would always go to a bead).
var ErrEpicTipPending = errors.New("epic branch tip read in flight")

func (h *AcceptanceHooks) dispatches() bool {
	return h != nil && h.EpicBranchTip != nil && h.ResolveAcceptance != nil
}

// dispatchAcceptanceLocked leases, in drains order, every finished epic
// drain of repo whose acceptance needs a run at its epic/<id> tip, and
// returns the epic ids it leased and how many finished epics wait on a tip
// read (ErrEpicTipPending): bead dispatch keeps that many free slots back. It
// runs before bead dispatch, so a pending acceptance run takes the next free
// slot ahead of every ready bead. The epic's acceptance_json is stamped
// running at the tip before the lease is pushed. Only a Vault mint failure is
// returned (errVaultMint).
func (d *Dispatcher) dispatchAcceptanceLocked(
	ctx context.Context, tr beads.Client, repo hubstore.Repo, drains []hubstore.Drain, unfinished []beads.Record,
	leased []string, workers []*workerState, active map[string]int, now time.Time,
) (accepted []string, tipPending int, err error) {
	h := d.opts.Acceptance
	if !h.dispatches() {
		return nil, 0, nil
	}
	index := make(map[string]beads.Record, len(unfinished))
	for _, rec := range unfinished {
		if _, seen := index[rec.ID]; !seen && rec.ID != "" {
			index[rec.ID] = rec
		}
	}
	children := beads.IndexChildren(unfinished)
	var policy *lifecycleconfig.Acceptance
	for _, dr := range drains {
		if dr.Kind != "epic" || slices.Contains(leased, dr.BeadID) {
			continue
		}
		if integrationLanded(dr.Closeout) {
			continue // integration already landed
		}
		rec, listed := index[dr.BeadID]
		if !listed {
			continue
		}
		if _, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(rec.Status))]; refused {
			continue
		}
		if _, has := closeout.OpenSpecChangeOf(rec); !has {
			continue
		}
		if !finishedForAcceptance(dr.BeadID, children.Subtree(dr.BeadID), unfinished) {
			continue
		}
		if policy == nil {
			p, err := h.ResolveAcceptance(repo)
			if err != nil {
				d.log.Warn("hub dispatch: resolving [acceptance]; no acceptance dispatched", "repo", repo.HubRepoID, "err", err)
				return accepted, tipPending, nil
			}
			policy = &p
		}
		if policy.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
			return accepted, tipPending, nil
		}
		refused := func(clientID string) bool {
			_, refused := d.refusals[refusalKey{repo.HubRepoID, dr.BeadID, clientID}]
			return refused
		}
		tip, err := h.EpicBranchTip(ctx, repo, dr.BeadID)
		if errors.Is(err, ErrEpicTipPending) {
			// Hold a slot back only for a run some connected worker could take.
			if pickWorker(workers, RequirementsOf(rec.Labels), active, refused) != nil {
				tipPending++
			}
			continue
		}
		if err != nil {
			d.log.Warn("hub dispatch: reading epic branch tip", "repo", repo.HubRepoID, "epic", dr.BeadID, "err", err)
			continue
		}
		if !acceptance.IsValidSHA(tip) {
			continue
		}
		fresh, err := tr.Show(dr.BeadID)
		if err != nil {
			d.log.Warn("hub dispatch: reading epic for acceptance", "repo", repo.HubRepoID, "epic", dr.BeadID, "err", err)
			continue
		}
		prev, err := acceptance.ReadState(fresh)
		if err != nil {
			// Fail closed: a corrupt acceptance_json waits for a person (the
			// closeout projects it as escalated) rather than being overwritten.
			d.log.Warn("hub dispatch: corrupt acceptance state; not dispatching", "repo", repo.HubRepoID, "epic", dr.BeadID, "err", err)
			continue
		}
		if !prev.NeedsRun(tip) {
			continue
		}
		w := pickWorker(workers, RequirementsOf(fresh.Labels), active, refused)
		if w == nil {
			continue
		}
		next := runningState(prev, tip, policy.MaxRemediationRounds.Value, now)
		epicID, meta := dr.BeadID, fresh.Metadata
		spec := leaseSpec{
			BeadID: epicID, Title: fresh.Title, Labels: fresh.Labels, Workflow: events.WorkflowAcceptance,
			TargetBranch: "epic/" + epicID, DrainEpic: epicID,
			BeforePush: func() error { return writeState(tr, epicID, meta, next) },
		}
		ok, err := d.leaseLocked(ctx, tr, repo.HubRepoID, spec, w, now)
		if ok {
			w.freeSlots--
			active[w.ClientID]++
			accepted = append(accepted, epicID)
		}
		if err != nil {
			return accepted, tipPending, err
		}
	}
	return accepted, tipPending, nil
}

// integrationLanded reports whether closeout already records a merged
// integration PR (a non-empty MergeSHA or a post-integration closeout stage).
func integrationLanded(c *model.EpicCloseout) bool {
	if c == nil {
		return false
	}
	if strings.TrimSpace(c.MergeSHA) != "" {
		return true
	}
	switch c.Stage {
	case model.CloseoutAwaitingReleasePR,
		model.CloseoutAwaitingRelease,
		model.CloseoutReleaseFailed,
		model.CloseoutPostMerge:
		return true
	default:
		return false
	}
}

// finishedForAcceptance reports whether epic has nothing unfinished under it
// but post-merge work, which lands after the integration PR the gate guards.
func finishedForAcceptance(epic string, subtree, unfinished []beads.Record) bool {
	if len(subtree) == 0 {
		return true
	}
	postMerge := selection.PostMergeSet(epic, unfinished)
	for _, rec := range subtree {
		if _, ok := postMerge[rec.ID]; !ok {
			return false
		}
	}
	return true
}

// runningState is the acceptance_json a dispatched run starts from: running
// at tip. Remediation rounds carry over while the epic is still being
// remediated automatically; a passed, waived or escalated verdict starts a
// fresh count.
func runningState(prev *acceptance.State, tip string, maxRounds int, now time.Time) acceptance.State {
	next := acceptance.State{
		SchemaVersion: acceptance.StateSchemaV1,
		Status:        acceptance.StatusRunning,
		HeadSHA:       strings.ToLower(tip),
		MaxRounds:     maxRounds,
		UpdatedAt:     now.UTC().Format(time.RFC3339),
	}
	if prev != nil {
		next.LastReportSummary = prev.LastReportSummary
		switch prev.Status {
		case acceptance.StatusPassed, acceptance.StatusWaived, acceptance.StatusEscalated:
		default:
			next.RoundsUsed = prev.RoundsUsed
			next.RemediationBeads = slices.Clone(prev.RemediationBeads)
		}
	}
	return next
}

// writeState merges st into the epic's metadata (sibling keys kept) and
// writes it.
func writeState(tr beads.Client, epicID string, metadata []byte, st acceptance.State) error {
	merged, err := acceptance.MergeMetadata(metadata, st)
	if err != nil {
		return err
	}
	return tr.SetMetadata(epicID, merged)
}

// resetAcceptanceLocked turns a dropped acceptance lease's running state back
// to pending, so the epic is re-dispatched rather than left looking busy.
// Failures are logged: NeedsRun re-dispatches a running state with no live
// lease anyway.
func (d *Dispatcher) resetAcceptanceLocked(tr beads.Client, epicID string, now time.Time) {
	rec, err := tr.Show(epicID)
	if err != nil {
		d.log.Warn("hub dispatch: reading epic to reset acceptance", "epic", epicID, "err", err)
		return
	}
	st, err := acceptance.ReadState(rec)
	if err != nil || st == nil || st.Status != acceptance.StatusRunning {
		return
	}
	st.Status = acceptance.StatusPending
	st.UpdatedAt = now.UTC().Format(time.RFC3339)
	if err := writeState(tr, epicID, rec.Metadata, *st); err != nil {
		d.log.Warn("hub dispatch: resetting acceptance to pending", "epic", epicID, "err", err)
	}
}

// acceptanceReportLocked evaluates an acceptance lease's report against the
// epic's running state and applies the verdict: acceptance_json is written,
// remediation child beads are filed (deduplicated) or an escalation wake is
// queued, and the epic bead is released back to open. Whatever the outcome,
// a missing, malformed or wrongly pinned manifest escalates. It returns a
// short summary for the lease's end reason; an error leaves the lease
// completing and the saved report is retried (remediation beads already filed
// are found again by their dedup line, and a verdict already written is only
// given back).
func (d *Dispatcher) acceptanceReportLocked(
	ctx context.Context, tr beads.Client, l hubstore.Lease, who, outcome, detail string, now time.Time,
) (string, error) {
	epicID := l.BeadID
	rec, err := tr.Show(epicID)
	if err != nil {
		return "", fmt.Errorf("reading epic %s: %w", epicID, err)
	}
	prev, err := acceptance.ReadState(rec)
	if err != nil {
		d.log.Warn("hub dispatch: corrupt acceptance state at report; escalating", "epic", epicID, "err", err)
		prev = nil
	}
	if prev != nil && prev.Status != acceptance.StatusRunning {
		// The verdict was settled meanwhile (an admin waiver): the report
		// is stale. The epic is only given back.
		summary := fmt.Sprintf("acceptance report ignored: state is %s", prev.Status)
		if err := tr.Release(epicID, fmt.Sprintf("%s %s %s", NoteAcceptance, who, summary)); err != nil {
			return "", err
		}
		if prev.Status == acceptance.StatusEscalated {
			// A retry after the verdict was written but the release failed
			// must not lose the escalation; the wake dedups by head SHA.
			d.wakeQueue = append(d.wakeQueue, escalationWake(l.HubRepoID, epicID, prev.HeadSHA, prev.EscalationReason))
		}
		return summary, nil
	}
	sha, maxRounds := "", 0
	if prev != nil {
		sha, maxRounds = prev.HeadSHA, prev.MaxRounds
	}
	var never []string
	if h := d.opts.Acceptance; h != nil && h.NeverUnattended != nil {
		if repo, rerr := d.store.GetRepo(ctx, l.HubRepoID); rerr == nil {
			never = h.NeverUnattended(repo)
		}
	}
	raw, _ := acceptance.ParseLeaseReason(detail)
	dec := acceptance.Evaluate(prev, sha, maxRounds, never, raw, now)
	if dec.Action != acceptance.ActionEscalate {
		if _, perr := acceptance.ParseReport(raw, epicID, sha); perr != nil {
			dec = escalateDecision(prev, sha, maxRounds, "invalid acceptance report: "+perr.Error(), now)
		}
	}
	if dec.Action == acceptance.ActionRemediate {
		ids, ferr := fileRemediations(tr, epicID, prev, dec.Remediations)
		switch {
		case errors.Is(ferr, errNoCreator):
			dec = escalateDecision(prev, sha, maxRounds, "the tracker cannot file remediation beads", now)
		case ferr != nil:
			return "", ferr
		default:
			for _, id := range ids {
				if !slices.Contains(dec.NextState.RemediationBeads, id) {
					dec.NextState.RemediationBeads = append(dec.NextState.RemediationBeads, id)
				}
			}
		}
	}
	if err := writeState(tr, epicID, rec.Metadata, dec.NextState); err != nil {
		return "", fmt.Errorf("writing epic %s acceptance: %w", epicID, err)
	}
	summary := fmt.Sprintf("acceptance %s at %s (outcome %s)", dec.Action, shortSHA(dec.NextState.HeadSHA), outcome)
	if dec.Reason != "" {
		summary += ": " + truncate(dec.Reason, 200)
	}
	if err := tr.Release(epicID, fmt.Sprintf("%s %s %s", NoteAcceptance, who, summary)); err != nil {
		return "", err
	}
	if dec.Action == acceptance.ActionEscalate {
		d.wakeQueue = append(d.wakeQueue, escalationWake(l.HubRepoID, epicID, dec.NextState.HeadSHA, dec.Reason))
	}
	d.log.Info("hub dispatch: acceptance evaluated", "repo", l.HubRepoID, "epic", epicID, "action", dec.Action,
		"head_sha", dec.NextState.HeadSHA, "rounds", dec.NextState.RoundsUsed, "remediations", len(dec.NextState.RemediationBeads))
	return summary, nil
}

// escalateDecision is an escalation of prev at sha for reason, as
// acceptance.Evaluate builds one.
func escalateDecision(prev *acceptance.State, sha string, maxRounds int, reason string, now time.Time) acceptance.Decision {
	next := acceptance.State{
		SchemaVersion:    acceptance.StateSchemaV1,
		Status:           acceptance.StatusEscalated,
		HeadSHA:          strings.ToLower(strings.TrimSpace(sha)),
		MaxRounds:        maxRounds,
		UpdatedAt:        now.UTC().Format(time.RFC3339),
		EscalationReason: reason,
	}
	if prev != nil {
		next.RoundsUsed = prev.RoundsUsed
		next.RemediationBeads = slices.Clone(prev.RemediationBeads)
		next.LastReportSummary = prev.LastReportSummary
	}
	return acceptance.Decision{Action: acceptance.ActionEscalate, NextState: next, Reason: reason}
}

// errNoCreator is fileRemediations' answer for a tracker that cannot create
// beads.
var errNoCreator = errors.New("tracker cannot create beads")

// fileRemediations files each remediation as a child of epicID unless a bead
// carrying its dedup line already exists (an unfinished child, or one of the
// earlier rounds' remediation beads), and returns the ids of the beads that
// cover the specs, new or found. Each bead is created in one tracker write
// with its dedup line in its description, so a retry never files it twice.
func fileRemediations(tr beads.Client, epicID string, prev *acceptance.State, specs []acceptance.RemediationSpec) ([]string, error) {
	creator, ok := creatorOf(tr)
	if !ok {
		return nil, errNoCreator
	}
	existing, err := tr.Children(epicID)
	if err != nil {
		return nil, fmt.Errorf("listing children of %s: %w", epicID, err)
	}
	if prev != nil {
		for _, id := range prev.RemediationBeads {
			if slices.ContainsFunc(existing, func(r beads.Record) bool { return r.ID == id }) {
				continue
			}
			if r, serr := tr.Show(id); serr == nil {
				existing = append(existing, r)
			}
		}
	}
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		if i := slices.IndexFunc(existing, func(r beads.Record) bool {
			return acceptance.HasDedupKey(r.Description, spec.DedupKey)
		}); i >= 0 {
			ids = append(ids, existing[i].ID)
			continue
		}
		priority := spec.Priority
		created, cerr := creator.CreateChild(beads.CreateRequest{
			Title: spec.Title, Description: spec.Description, IssueType: "task",
			Priority: &priority, Labels: spec.Labels, Parent: epicID,
		})
		if cerr != nil {
			return nil, fmt.Errorf("filing remediation %s under %s: %w", spec.GapID, epicID, cerr)
		}
		if created.Description == "" {
			created.Description = spec.Description
		}
		existing = append(existing, created)
		ids = append(ids, created.ID)
	}
	return ids, nil
}

// creatorOf is the bead-creation surface of tr: beads.Creator itself, or the
// hub's Dolt client adapted to it.
func creatorOf(tr beads.Client) (beads.Creator, bool) {
	if c, ok := tr.(beads.Creator); ok {
		return c, true
	}
	if c, ok := tr.(*doltbeads.Client); ok {
		return doltCreator{c}, true
	}
	return nil, false
}

// doltCreator adapts *doltbeads.Client.Create to beads.Creator: one Dolt
// commit per bead, its parent-child edge included.
type doltCreator struct{ c *doltbeads.Client }

func (a doltCreator) CreateChild(req beads.CreateRequest) (beads.Record, error) {
	return a.c.Create(doltbeads.CreateBeadRequest{
		Title: req.Title, Description: req.Description, IssueType: req.IssueType, Priority: req.Priority,
		Labels: req.Labels, Parent: req.Parent, Blockers: req.Blockers,
	})
}

// escalationWake is the epic-acceptance-escalated wake, keyed as the
// closeout flow keys its own so the supervisor sees one exception per head.
func escalationWake(hubRepoID, epicID, headSHA, reason string) supervisorflows.WakeException {
	detail := supervisorflows.Scrub(reason, 256)
	return supervisorflows.WakeException{
		Flow:     supervisorflows.CloseoutFlowName,
		Kind:     supervisorflows.WakeAcceptanceEscalated,
		Severity: supervisorflows.WakeEscalate,
		Repo:     hubRepoID,
		Target:   epicID,
		Summary:  "epic " + epicID + " acceptance escalated: " + detail,
		Facts:    map[string]any{"epic": epicID, "head_sha": headSHA, "detail": detail},
		DedupKey: strings.Join([]string{supervisorflows.CloseoutFlowName, supervisorflows.WakeAcceptanceEscalated, hubRepoID, epicID, headSHA}, "|"),
	}
}

// flushAcceptanceWakes emits the queued escalation wakes outside d.mu.
func (d *Dispatcher) flushAcceptanceWakes(ctx context.Context) {
	d.mu.Lock()
	wakes := d.wakeQueue
	d.wakeQueue = nil
	d.mu.Unlock()
	h := d.opts.Acceptance
	if h == nil || h.EmitWake == nil {
		return
	}
	for _, w := range wakes {
		h.EmitWake(ctx, w)
	}
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
