package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// StaleReconcileName names the stale-escalation reconciler's run slot and its
// log lines.
const StaleReconcileName = "stale-reconcile"

// DefaultStaleReconcileInterval is the reconciler's cadence.
const DefaultStaleReconcileInterval = time.Minute

// Reasons the reconciler records. autoParkPrefix marks a park it made, so it
// alone undoes it; an operator's or the supervisor's own park is never
// touched.
const (
	autoParkPrefix       = "auto: superseded by active fix bead "
	staleReconcileActor  = "lotan-server:reconcile"
	staleCallTimeout     = 10 * time.Second
	escalationDispParked = "parked"

	// obsoleteFixAuditAction is the audit action of an obsolete renovate-fix
	// bead's auto-close.
	obsoleteFixAuditAction = "bead.close"
	obsoleteFixRule        = "obsolete-renovate-fix"
)

// prTargetFlows are the flows whose numeric escalation target is a pull
// request number ("" is an escalation the supervisor recorded itself).
var prTargetFlows = map[string]bool{
	supervisorflows.CloseoutFlowName: true,
	supervisorflows.RenovateFlowName: true,
	BranchSyncFlowName:               true,
	"":                               true,
}

var prTargetPattern = regexp.MustCompile(`^#?([1-9][0-9]*)$`)

// prTarget is the pull request number target names ("123" or "#123"), else 0.
func prTarget(target string) int {
	m := prTargetPattern.FindStringSubmatch(strings.TrimSpace(target))
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// EscalationRelay reads the open escalations the managed supervisors last
// pushed and sends them escalation commands; *hubserver.Server implements it.
type EscalationRelay interface {
	OpenEscalations() []hubserver.SupervisorEscalations
	SupervisorCall(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error)
}

var _ EscalationRelay = (*hubserver.Server)(nil)

// StaleApprovalStore is the part of hub_approvals the reconciler reads and
// withdraws.
type StaleApprovalStore interface {
	ListApprovals(ctx context.Context, f hubstore.ApprovalFilter) ([]hubstore.Approval, error)
	WithdrawApproval(ctx context.Context, approvalID, by, note string, now time.Time) error
}

// ObsoleteFixStore is the part of the hub store the obsolete-fix rule drains
// and audits through; hubstore.Store implements it.
type ObsoleteFixStore interface {
	ActiveLease(ctx context.Context, hubRepoID, beadID string) (hubstore.Lease, error)
	RemoveDrain(ctx context.Context, hubRepoID, beadID string) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ ObsoleteFixStore = hubstore.Store(nil)

// WorkflowRunLister lists a repository's completed GitHub Actions runs,
// newest first; *hubforge.Client implements it. The workflow cause rule reads
// it and nothing else of the forge.
type WorkflowRunLister interface {
	ListWorkflowRuns(ctx context.Context, repo hubstore.Repo, opts forge.WorkflowRunsOptions) (forge.WorkflowRunsResult, error)
}

var _ WorkflowRunLister = (*hubforge.Client)(nil)

// EscalationChecker records that the hub confirmed an open escalation's cause
// still holds; *hubserver.Registry implements it, stamping checked_at and
// releasing a sev1 waiting on its check to the needs-you count.
type EscalationChecker interface {
	MarkEscalationChecked(supervisorID, escalationID string, at time.Time)
}

var _ EscalationChecker = (*hubserver.Registry)(nil)

// LeaseAborter aborts a live lease; *hubdispatch.Dispatcher implements it.
type LeaseAborter interface {
	AbortLease(ctx context.Context, leaseID, reason string) error
}

// StaleReconciler keeps operator-facing state honest: it closes the open
// supervisor escalations and withdraws the pending hub_approvals cards whose
// subject has moved on, so the operator is paged only for work that still
// needs a human. Each Tick, for every escalation or pending card of a hub
// repository:
//
//   - its bead is closed: the escalation is resolved, the card withdrawn;
//   - its pull request is merged or closed (no longer open): resolved or
//     withdrawn; a card whose pinned head SHA is no longer the PR's head is
//     withdrawn as superseded;
//   - an open or in_progress fix bead names its pull request ("PR #n"), or,
//     for a closeout escalation, its epic (a child or a title naming it): the
//     escalation is parked as auto-remediating, and returned to the
//     operator's queue once no such bead is active.
//
// An escalation's pull request is its numeric target (for the flows whose
// target is one), its "pr:#N" cause or its "<repo>|pr|#N" subject; its bead is
// its bead id or its "bead:<id>" cause. Two more rules close an escalation:
//
//   - a pending hub approval card targets the same repository and pull
//     request: the card already asks the operator, so the escalation is a
//     duplicate and is resolved ("approval <id> pending");
//   - its cause is "workflow:<name>" and the latest completed run of that
//     workflow on the default branch succeeded (Workflows).
//
// Every escalation a pass evaluates and does not close is stamped checked
// (Checks), so a new sev1 counts as needs-you once its cause is confirmed.
// CheckOne runs the same rules for one escalation at once, before it is
// shown. Closing because the cause is gone (a closed bead, a merged pull
// request, a passed workflow, a cleared cause) is a cause_gone resolve.
//
// Before those rules, a "renovate-fix" bead that is open, in_progress or
// blocked and names a Renovate pull request that is no longer open (merged or
// closed) is closed as obsolete, its hub drain removed, its live lease aborted
// and the close audited. It acts only on a complete open-PR list.
//
// PruneLevel closes the escalations of a server flow's level kinds that the
// flow's latest successful run no longer emitted, the server-side twin of
// the runner's own pruning for local flows. Every read that fails leaves the
// affected items untouched until the next tick. A nil dependency disables the
// rules that need it.
type StaleReconciler struct {
	Repos RepoStore
	// Approvals, when set, has its pending cards reconciled.
	Approvals StaleApprovalStore
	// Escalations, when set, has the supervisors' open escalations
	// reconciled.
	Escalations EscalationRelay
	// Trackers opens a repository's beads; nil skips the bead rules.
	Trackers func(repo hubstore.Repo) (beads.Client, error)
	// Forge lists a repository's open pull requests from the forge's list
	// endpoint alone (*hubforge.Client); nil skips the pull request rules.
	Forge hubserver.OpenPRSummaryLister
	// Fixes, when set, enables closing renovate-fix beads whose pull request
	// is no longer open; nil disables the rule.
	Fixes ObsoleteFixStore
	// Leases aborts the live lease of a bead the rule closes; nil skips it.
	Leases LeaseAborter
	// Wake, when set, is called once per tick that closed an obsolete fix.
	Wake DispatcherWaker
	// Workflows, when set, enables the workflow cause rule; nil disables it.
	Workflows WorkflowRunLister
	// Checks, when set, is told of every escalation a pass confirmed still
	// open; nil stamps nothing (needs-you then waits for the check grace).
	Checks EscalationChecker
	// OnApprovalsChange is called once per repository whose cards changed.
	OnApprovalsChange func(hubRepoID string)
	Now               func() time.Time
	Log               *slog.Logger

	// runsMu guards runs, the last completed workflow runs read per hub
	// repository: a conditional poll answered "not modified" reuses them.
	runsMu sync.Mutex
	runs   map[string][]forge.ActionsRun
}

func (r *StaleReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *StaleReconciler) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// repoIndex resolves an escalation's or card's repository: a hub repo id, or
// a case-insensitive repo name.
type repoIndex map[string]hubstore.Repo

func newRepoIndex(repos []hubstore.Repo) repoIndex {
	idx := repoIndex{}
	for _, repo := range repos {
		if repo.RepoName != "" {
			idx["name:"+strings.ToLower(repo.RepoName)] = repo
		}
	}
	for _, repo := range repos {
		idx["id:"+repo.HubRepoID] = repo
	}
	return idx
}

func (x repoIndex) lookup(ref string) (hubstore.Repo, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return hubstore.Repo{}, false
	}
	if repo, ok := x["id:"+ref]; ok {
		return repo, true
	}
	repo, ok := x["name:"+strings.ToLower(ref)]
	return repo, ok
}

// Tick runs one reconcile pass.
func (r *StaleReconciler) Tick(ctx context.Context) error {
	if r.Repos == nil {
		return errors.New("stale reconcile: a repo store is required")
	}
	repos, err := r.Repos.ListRepos(ctx)
	if err != nil {
		return fmt.Errorf("stale reconcile: listing repos: %w", err)
	}
	idx := newRepoIndex(repos)
	facts := map[string]*repoFacts{}
	factsOf := func(repo hubstore.Repo) *repoFacts {
		f := facts[repo.HubRepoID]
		if f == nil {
			f = &repoFacts{r: r, repo: repo}
			facts[repo.HubRepoID] = f
		}
		return f
	}
	var errs []error
	if r.Fixes != nil {
		errs = append(errs, r.closeObsoleteFixes(ctx, repos, factsOf)...)
	}
	p := &reconcilePass{withdrawn: map[string]bool{}, cards: map[string]map[int]string{}}
	if r.Approvals != nil {
		ws, cards, err := r.reconcileApprovals(ctx, idx, factsOf)
		if err != nil {
			errs = append(errs, err)
		}
		p.withdrawn, p.cards = ws, cards
	}
	if r.Escalations != nil {
		for _, sup := range r.Escalations.OpenEscalations() {
			for _, e := range sup.Escalations {
				r.checkEscalation(ctx, sup.SupervisorID, e, idx, factsOf, p)
			}
		}
	}
	return errors.Join(errs...)
}

// reconcilePass is what one pass knows beyond each repository's facts: the
// cards it withdrew, and the pending cards about a pull request, by hub repo
// id and PR number.
type reconcilePass struct {
	withdrawn map[string]bool
	cards     map[string]map[int]string
}

// checkEscalation runs the rules on one open escalation of a hub repository
// and stamps it checked when it stays open. An escalation of no hub
// repository is beyond the hub's rules: nothing says its cause is gone, so it
// is stamped checked as it is.
func (r *StaleReconciler) checkEscalation(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, idx repoIndex, factsOf func(hubstore.Repo) *repoFacts, p *reconcilePass) {
	if repo, ok := idx.lookup(e.GetRepo()); ok && r.reconcileEscalation(ctx, supervisorID, e, factsOf(repo), p) {
		return
	}
	if r.Checks != nil {
		r.Checks.MarkEscalationChecked(supervisorID, e.GetId(), r.now().UTC())
	}
}

// CheckOne checks one open escalation at once, the pre-show check of a new or
// worsened sev1 (the hub Registry's OnNewSev1 hook): it runs every escalation
// rule of Tick on it alone, then stamps it checked when it stays open, so it
// reaches the needs-you count without waiting for the check grace. A read
// that fails leaves it open and stamped, so the check never hides a sev1.
func (r *StaleReconciler) CheckOne(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation) {
	if r == nil || e == nil || r.Escalations == nil || r.Repos == nil {
		return
	}
	repos, err := r.Repos.ListRepos(ctx)
	if err != nil {
		r.log().Debug("stale reconcile: listing repos for an escalation check", "escalation", e.GetId(), "err", err)
	}
	idx := newRepoIndex(repos)
	facts := map[string]*repoFacts{}
	factsOf := func(repo hubstore.Repo) *repoFacts {
		f := facts[repo.HubRepoID]
		if f == nil {
			f = &repoFacts{r: r, repo: repo}
			facts[repo.HubRepoID] = f
		}
		return f
	}
	p := &reconcilePass{withdrawn: map[string]bool{}, cards: map[string]map[int]string{}}
	if r.Approvals != nil {
		pending, err := r.Approvals.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending})
		if err != nil {
			r.log().Debug("stale reconcile: listing pending approvals for an escalation check", "escalation", e.GetId(), "err", err)
		}
		for _, a := range pending {
			if repo, ok := idx.lookup(a.HubRepoID); ok {
				p.addCard(repo.HubRepoID, a)
			}
		}
	}
	r.checkEscalation(ctx, supervisorID, e, idx, factsOf, p)
}

// addCard records pending card a of hub repository hubRepoID when it targets
// a pull request; the first card (by id) of a PR wins.
func (p *reconcilePass) addCard(hubRepoID string, a hubstore.Approval) {
	n := prTarget(a.TargetRef)
	if n == 0 {
		return
	}
	if p.cards[hubRepoID] == nil {
		p.cards[hubRepoID] = map[int]string{}
	}
	if cur, ok := p.cards[hubRepoID][n]; !ok || a.ApprovalID < cur {
		p.cards[hubRepoID][n] = a.ApprovalID
	}
}

// PruneCleared resolves, as cause_gone, every open escalation whose cause is
// one of causes: a hub flow's run (or an alert webhook batch) reported it
// gone (FlowReport.Cleared, AlertsIngestResult.Cleared). A cause names no
// repository, so it matches the escalations of every repository; flows clear
// only causes they positively observed, today the alert causes
// "alert:<source>|<key>" that name their source. A quiet clear
// (supervisorflows.QuietCleared) closes no sev1: silence is not a fix.
func (r *StaleReconciler) PruneCleared(ctx context.Context, causes []string) {
	if r == nil || r.Escalations == nil || len(causes) == 0 {
		return
	}
	for _, sup := range r.Escalations.OpenEscalations() {
		for _, e := range sup.Escalations {
			c, sev := e.GetCause(), supervisorflows.Severity(e.GetSeverity())
			if slices.ContainsFunc(causes, func(entry string) bool { return supervisorflows.ClosesOnClear(entry, c, sev) }) {
				r.resolve(ctx, sup.SupervisorID, e, "cause cleared: "+c, true)
			}
		}
	}
}

var (
	fixTitlePRPattern = regexp.MustCompile(`Renovate PR #([1-9][0-9]*)`)
	fixBodyPRPattern  = regexp.MustCompile(`^PR:.*/pull/([1-9][0-9]*)`)
)

// obsoleteFixPR is the pull request number a renovate-fix bead names: the
// "Renovate PR #N" of its title, else the "/pull/N" of its "PR:" description
// line; 0 when it names none.
func obsoleteFixPR(b beads.Record) int {
	m := fixTitlePRPattern.FindStringSubmatch(b.Title)
	if m == nil {
		for _, line := range strings.Split(b.Description, "\n") {
			if m = fixBodyPRPattern.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				break
			}
		}
	}
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// closeObsoleteFixes closes every renovate-fix bead whose pull request is
// gone from a complete open list. Per bead: close it (a failure is audited and
// leaves the drain and lease for the next tick), remove its drain, abort its
// live lease, audit the close, then record it closed in f so this tick's
// escalation pass resolves what named it. Wake is called once when any closed.
func (r *StaleReconciler) closeObsoleteFixes(ctx context.Context, repos []hubstore.Repo, factsOf func(hubstore.Repo) *repoFacts) []error {
	var errs []error
	closed := false
	for _, repo := range repos {
		f := factsOf(repo)
		if !f.readBeads() {
			continue
		}
		var cands []beads.Record
		for _, b := range f.unfinished {
			if !slices.Contains(b.Labels, renovateFixLabel) {
				continue
			}
			switch strings.ToLower(b.Status) {
			case beads.StatusOpen, beads.StatusInProgress, beads.StatusBlocked:
				cands = append(cands, b)
			}
		}
		slices.SortFunc(cands, func(a, b beads.Record) int { return strings.Compare(a.ID, b.ID) })
		for _, b := range cands {
			n := obsoleteFixPR(b)
			if n == 0 || !f.prGone(ctx, n) {
				continue
			}
			why := fmt.Sprintf("obsolete: Renovate PR #%d is no longer open (merged or closed)", n)
			if err := f.tracker.Close(b.ID, why); err != nil {
				r.log().Warn("stale reconcile: closing obsolete fix bead", "bead", b.ID, "repo", repo.HubRepoID, "err", err)
				if aerr := r.auditObsoleteFix(ctx, repo, b.ID, n, hubstore.AuditFailed, err.Error()); aerr != nil {
					errs = append(errs, aerr)
				}
				continue
			}
			closed = true
			if err := r.Fixes.RemoveDrain(ctx, repo.HubRepoID, b.ID); err != nil && !errors.Is(err, hubstore.ErrNotFound) {
				r.log().Warn("stale reconcile: removing drain of obsolete fix bead", "bead", b.ID, "repo", repo.HubRepoID, "err", err)
				errs = append(errs, fmt.Errorf("stale reconcile: removing drain of %s: %w", b.ID, err))
			}
			if err := r.abortFixLease(ctx, repo, b.ID, why); err != nil {
				r.log().Warn("stale reconcile: aborting lease of obsolete fix bead", "bead", b.ID, "repo", repo.HubRepoID, "err", err)
				errs = append(errs, fmt.Errorf("stale reconcile: aborting lease of %s: %w", b.ID, err))
			}
			if err := r.auditObsoleteFix(ctx, repo, b.ID, n, hubstore.AuditOK, why); err != nil {
				errs = append(errs, err)
			}
			f.markClosed(b.ID)
			r.log().Info("stale reconcile: obsolete fix bead closed", "bead", b.ID, "repo", repo.HubRepoID, "pr", n)
		}
	}
	if closed && r.Wake != nil {
		r.Wake.Wake()
	}
	return errs
}

// abortFixLease aborts bead's live lease, if it has one.
func (r *StaleReconciler) abortFixLease(ctx context.Context, repo hubstore.Repo, bead, why string) error {
	if r.Leases == nil {
		return nil
	}
	l, err := r.Fixes.ActiveLease(ctx, repo.HubRepoID, bead)
	if errors.Is(err, hubstore.ErrLeaseNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	err = r.Leases.AbortLease(ctx, l.LeaseID, why)
	if errors.Is(err, hubstore.ErrLeaseNotFound) || errors.Is(err, hubdispatch.ErrLeaseNotLive) {
		return nil
	}
	return err
}

func (r *StaleReconciler) auditObsoleteFix(ctx context.Context, repo hubstore.Repo, bead string, pr int, outcome, reason string) error {
	detail, _ := json.Marshal(map[string]any{"rule": obsoleteFixRule, "pr": pr})
	_, err := r.Fixes.AppendAudit(ctx, hubstore.AuditEntry{
		At: r.now().UTC(), ActorRole: hubstore.RoleSupervisor, ActorName: staleReconcileActor,
		HubRepoID: repo.HubRepoID, Action: obsoleteFixAuditAction, Target: bead,
		Outcome: outcome, Reason: reason, DetailJSON: string(detail),
	})
	if err != nil {
		return fmt.Errorf("stale reconcile: auditing %s of %s: %w", obsoleteFixAuditAction, bead, err)
	}
	return nil
}

// reconcileApprovals withdraws every stale pending card and returns the ids it
// withdrew, and the cards still pending about a pull request (by hub repo id
// and PR number).
func (r *StaleReconciler) reconcileApprovals(ctx context.Context, idx repoIndex, factsOf func(hubstore.Repo) *repoFacts) (map[string]bool, map[string]map[int]string, error) {
	p := &reconcilePass{withdrawn: map[string]bool{}, cards: map[string]map[int]string{}}
	pending, err := r.Approvals.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending})
	if err != nil {
		return p.withdrawn, p.cards, fmt.Errorf("stale reconcile: listing pending approvals: %w", err)
	}
	withdrawn := p.withdrawn
	changed := map[string]bool{}
	for _, a := range pending {
		repo, ok := idx.lookup(a.HubRepoID)
		if !ok {
			continue
		}
		why := factsOf(repo).staleApproval(ctx, a)
		if why == "" {
			p.addCard(repo.HubRepoID, a)
			continue
		}
		err := r.Approvals.WithdrawApproval(ctx, a.ApprovalID, staleReconcileActor, why, r.now())
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotPending):
			continue
		case err != nil:
			r.log().Warn("stale reconcile: withdrawing approval", "approval", a.ApprovalID, "repo", a.HubRepoID, "err", err)
			p.addCard(repo.HubRepoID, a)
			continue
		}
		r.log().Info("stale reconcile: approval withdrawn", "approval", a.ApprovalID, "repo", a.HubRepoID, "reason", why)
		withdrawn[a.ApprovalID] = true
		changed[a.HubRepoID] = true
	}
	if r.OnApprovalsChange != nil {
		ids := make([]string, 0, len(changed))
		for id := range changed {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			r.OnApprovalsChange(id)
		}
	}
	return withdrawn, p.cards, nil
}

// escalationPR is the pull request an escalation is about: its numeric
// target for a flow whose target is a PR, else its "pr:#N" cause, else its
// "<repo>|pr|#N" subject; 0 when none.
func escalationPR(e *hubpb.SupervisorEscalation) int {
	if prTargetFlows[e.GetFlow()] {
		if n := prTarget(e.GetTarget()); n > 0 {
			return n
		}
	}
	if c, ok := strings.CutPrefix(e.GetCause(), "pr:"); ok {
		if n := prTarget(c); n > 0 {
			return n
		}
	}
	if parts := strings.Split(e.GetSubject(), "|"); len(parts) == 3 && parts[1] == "pr" {
		return prTarget(parts[2])
	}
	return 0
}

// escalationSev1 reports whether e is a sev1; an empty or unknown severity
// (an older supervisor) counts as one, so the reconciler never hides it.
func escalationSev1(e *hubpb.SupervisorEscalation) bool {
	sev := supervisorflows.Severity(e.GetSeverity())
	return sev == supervisorflows.Sev1 || sev.Rank() == 0
}

// escalationProtected reports whether e is protected from auto-parking on an
// active fix bead and duplicate-closing against a pending PR approval card:
// sev1 alerts (including legacy empty severity) and owner-only decisions.
func escalationProtected(e *hubpb.SupervisorEscalation) bool {
	return escalationSev1(e) || supervisorflows.IsOwnerDecisionKind(e.GetFlow(), e.GetKind(), e.GetSuggestedAction())
}

// escalationBead is the bead an escalation is about: its bead id, else its
// "bead:<id>" cause; "" when none.
func escalationBead(e *hubpb.SupervisorEscalation) string {
	if b := strings.TrimSpace(e.GetBeadId()); b != "" {
		return b
	}
	if b, ok := strings.CutPrefix(e.GetCause(), "bead:"); ok {
		return strings.TrimSpace(b)
	}
	return ""
}

// reconcileEscalation resolves, parks or unparks one open escalation and
// reports whether it asked to resolve it.
func (r *StaleReconciler) reconcileEscalation(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, f *repoFacts, p *reconcilePass) (resolved bool) {
	bead := escalationBead(e)
	pr := escalationPR(e)
	switch {
	case p.withdrawn[e.GetTarget()]:
		r.resolve(ctx, supervisorID, e, "its approval card was withdrawn as stale", true)
		return true
	case bead != "" && f.beadClosed(bead):
		r.resolve(ctx, supervisorID, e, "bead "+bead+" is closed", true)
		return true
	case pr > 0:
		if _, open, known := f.openPR(ctx, pr); known && !open {
			r.resolve(ctx, supervisorID, e, fmt.Sprintf("PR #%d is merged or closed", pr), true)
			return true
		}
		// A pending card on the PR covers a duplicate escalation, never a
		// sev1 or an owner-only decision: the card does not say what they are about.
		if id, ok := p.cards[f.repo.HubRepoID][pr]; ok && !escalationProtected(e) {
			r.resolve(ctx, supervisorID, e, "approval "+id+" pending", false)
			return true
		}
	}
	if name, ok := strings.CutPrefix(e.GetCause(), "workflow:"); ok && name != "" {
		if branch, passed := f.workflowPassed(ctx, name, escalationCreated(e)); passed {
			r.resolve(ctx, supervisorID, e, "workflow "+name+" passed on "+branch, true)
			return true
		}
	}
	fix := ""
	switch {
	case pr > 0 && !escalationProtected(e):
		// An open bead that only mentions the PR never parks a sev1 or owner decision.
		re := regexp.MustCompile(`PR #` + strconv.Itoa(pr) + `(?:\D|$)`)
		fix = f.activeFix(func(b beads.Record) bool {
			return b.ID != bead && re.MatchString(b.Title+"\n"+b.Description)
		})
	case closeoutBeadRule(e, bead) && !escalationProtected(e):
		// A fix bead never parks a sev1 or owner decision: an open child may be
		// undrained or itself wait for a person, so the hub is not sure the
		// condition is being fixed.
		postMerge := f.postMerge(bead)
		fix = f.activeFix(func(b beads.Record) bool {
			// An epic container is no fix, nor is a post-merge child: it
			// cannot run until the release the escalation is about succeeds.
			if b.ID == bead || strings.EqualFold(b.IssueType, "epic") {
				return false
			}
			if _, pm := postMerge[b.ID]; pm {
				return false
			}
			return b.Parent == bead || strings.Contains(b.Title, bead)
		})
	}
	parked := e.GetDisposition() == escalationDispParked
	switch {
	case fix != "" && !parked:
		r.call(ctx, supervisorID, e, "parked: fix bead "+fix+" is active", &hubpb.SupervisorCommand{
			Kind: &hubpb.SupervisorCommand_EscalationPark{EscalationPark: &hubpb.SupervisorEscalationPark{
				EscalationId: e.GetId(), Reason: autoParkPrefix + fix, ResumeCondition: "fix bead " + fix + " closes",
			}},
		})
	case fix == "" && parked && strings.HasPrefix(e.GetParkedReason(), autoParkPrefix) && f.fixKnown(e, pr, bead):
		r.call(ctx, supervisorID, e, "unparked: no fix bead is active any more", &hubpb.SupervisorCommand{
			Kind: &hubpb.SupervisorCommand_EscalationUnpark{EscalationUnpark: &hubpb.SupervisorEscalationUnpark{EscalationId: e.GetId()}},
		})
	}
	return false
}

// resolve closes e with reason why; causeGone says its cause is gone, which
// also forgets the operator's answer for its subject.
func (r *StaleReconciler) resolve(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, why string, causeGone bool) {
	r.call(ctx, supervisorID, e, "resolved: "+why, &hubpb.SupervisorCommand{
		Kind: &hubpb.SupervisorCommand_Escalation{Escalation: &hubpb.SupervisorEscalationResolve{
			EscalationId: e.GetId(), Reason: why, CauseGone: causeGone,
		}},
	})
}

// call relays one escalation command; a failure (offline supervisor, an
// escalation already gone) is logged and retried by the next tick.
func (r *StaleReconciler) call(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, what string, cmd *hubpb.SupervisorCommand) {
	cctx, cancel := context.WithTimeout(ctx, staleCallTimeout)
	defer cancel()
	if _, err := r.Escalations.SupervisorCall(cctx, supervisorID, cmd); err != nil {
		r.log().Debug("stale reconcile: escalation command failed", "supervisor", supervisorID, "escalation", e.GetId(), "err", err)
		return
	}
	r.log().Info("stale reconcile: escalation "+what, "supervisor", supervisorID, "escalation", e.GetId(), "repo", e.GetRepo())
}

// hubWideFlows are the server flows whose escalations name no repository
// (Repo ""); only lotan-server runs them, so PruneLevel may close those.
var hubWideFlows = map[string]bool{
	VaultFlowName: true,
}

// isHubAlertsEscalation reports whether an open alerts escalation was emitted
// by the hub's own AlertsFlow (marked by AlertsHubDedupPrefix) rather than a
// local supervisor's AlertsFlow.
func isHubAlertsEscalation(flow, dedupKey string) bool {
	return flow == supervisorflows.AlertsFlowName && strings.HasPrefix(dedupKey, supervisorflows.AlertsHubDedupPrefix)
}

// PruneLevel resolves every open escalation of flow whose kind is one of
// kinds (the flow's level kinds) and whose dedup key, and every key merged
// into it, the flow's latest successful run, rep, no longer emitted: the
// condition no longer holds. One holding a key merged from another flow is
// kept (FlowReport.Keeps): only that flow's run can tell it is gone. An
// escalation of a repository the run could not observe (rep.Unobserved) is
// kept, as is every one when the run observed nothing. Only escalations of a
// hub repository, or of a hub-wide flow with no repository, are touched, so a
// local flow of the same name keeps pruning its own.
func (r *StaleReconciler) PruneLevel(ctx context.Context, flow string, kinds []string, rep supervisorflows.FlowReport) {
	if r == nil || r.Escalations == nil || r.Repos == nil || len(kinds) == 0 || !rep.Observed("") {
		return
	}
	sups := r.Escalations.OpenEscalations()
	if len(sups) == 0 {
		return
	}
	repos, err := r.Repos.ListRepos(ctx)
	if err != nil {
		r.log().Debug("stale reconcile: listing repos for level pruning", "flow", flow, "err", err)
		return
	}
	idx := newRepoIndex(repos)
	unseen := map[string]bool{}
	for ref := range rep.Unobserved {
		if repo, ok := idx.lookup(ref); ok {
			unseen[repo.HubRepoID] = true
		}
	}
	for _, sup := range sups {
		for _, e := range sup.Escalations {
			if e.GetFlow() != flow || !slices.Contains(kinds, e.GetKind()) || rep.Keeps(flow, e.GetDedupKey(), e.GetMergedKeys()) {
				continue
			}
			if flow == supervisorflows.AlertsFlowName && !isHubAlertsEscalation(flow, e.GetDedupKey()) {
				continue
			}
			if strings.TrimSpace(e.GetRepo()) == "" {
				if !hubWideFlows[flow] && !isHubAlertsEscalation(flow, e.GetDedupKey()) {
					continue
				}
			} else if repo, ok := idx.lookup(e.GetRepo()); !ok || unseen[repo.HubRepoID] || !rep.Observed(e.GetRepo()) {
				continue
			}
			r.resolve(ctx, sup.SupervisorID, e, "flow "+flow+" no longer reports it", true)
		}
	}
}

// repoFacts lazily reads one repository's open pull requests and unfinished
// beads, at most once per tick.
type repoFacts struct {
	r    *StaleReconciler
	repo hubstore.Repo

	prsRead bool
	prs     map[int]supervisorforge.PRSummary // nil when unreadable
	// prsComplete is whether the open list is short of the forge's cap, so a
	// missing pull request is really not open.
	prsComplete bool

	beadsRead  bool
	tracker    beads.Client // nil when unreadable
	unfinished map[string]beads.Record
	statuses   map[string]string // StatusOf answers, "" when unreadable
	postMerges map[string]map[string]struct{}

	runsRead bool
	runs     []forge.ActionsRun // completed default-branch runs; nil when unreadable
}

// openPR reports the open pull request n; known is false when the forge
// could not be read.
func (f *repoFacts) openPR(ctx context.Context, n int) (pr supervisorforge.PRSummary, open, known bool) {
	if !f.prsRead {
		f.prsRead = true
		if f.r.Forge != nil {
			list, err := f.r.Forge.ListOpenPRSummaries(ctx, f.repo)
			if err != nil {
				f.r.log().Debug("stale reconcile: listing open PRs", "repo", f.repo.HubRepoID, "err", err)
			} else {
				f.prsComplete = len(list) < hubforge.OpenPRListCap
				f.prs = make(map[int]supervisorforge.PRSummary, len(list))
				for _, p := range list {
					f.prs[p.Number] = p
				}
			}
		}
	}
	if f.prs == nil {
		return supervisorforge.PRSummary{}, false, false
	}
	pr, open = f.prs[n]
	return pr, open, true
}

// prGone reports whether pull request n is known to be no longer open: the
// forge list was read in full and omits it.
func (f *repoFacts) prGone(ctx context.Context, n int) bool {
	_, open, known := f.openPR(ctx, n)
	return known && !open && f.prsComplete
}

// workflowPassed reports whether the latest completed run of workflow name on
// the repository's default branch succeeded and started after since (the
// escalation's creation), and that branch. A run list that cannot be read,
// holds no run of name, holds a run of name with no workflow id, or holds
// runs of two workflows sharing that name is not a pass, nor is any run when since is unknown (zero): an older success
// says nothing about the failure the escalation is about. A conditional poll
// answered "not modified" reuses the runs read last time.
func (f *repoFacts) workflowPassed(ctx context.Context, name string, since time.Time) (branch string, passed bool) {
	branch = cmpOr(f.repo.DefaultBranch, "main")
	if !f.runsRead {
		f.runsRead = true
		f.runs = f.r.workflowRuns(ctx, f.repo, branch)
	}
	var latest *forge.ActionsRun
	for i, run := range f.runs {
		if !strings.EqualFold(strings.TrimSpace(run.Workflow), strings.TrimSpace(name)) || !strings.EqualFold(run.Branch, branch) {
			continue
		}
		if run.WorkflowID == 0 {
			return branch, false // an unknown workflow: not sure it is the one that failed
		}
		if latest == nil {
			latest = &f.runs[i]
		} else if run.WorkflowID != latest.WorkflowID {
			return branch, false // two workflows share the name: not sure which one failed
		}
	}
	if latest == nil || since.IsZero() {
		return branch, false
	}
	started := latest.StartedAt
	if started.IsZero() {
		started = latest.CreatedAt
	}
	return branch, strings.EqualFold(latest.Conclusion, "success") && started.After(since)
}

// escalationCreated is e's creation time; zero when missing or unreadable.
func escalationCreated(e *hubpb.SupervisorEscalation) time.Time {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(e.GetCreatedAt()))
	if err != nil {
		return time.Time{}
	}
	return t
}

// workflowRuns reads repo's completed runs on branch, newest first; nil when
// unreadable or when Workflows is unset.
func (r *StaleReconciler) workflowRuns(ctx context.Context, repo hubstore.Repo, branch string) []forge.ActionsRun {
	if r.Workflows == nil {
		return nil
	}
	res, err := r.Workflows.ListWorkflowRuns(ctx, repo, forge.WorkflowRunsOptions{Branch: branch, MaxPages: 1})
	r.runsMu.Lock()
	defer r.runsMu.Unlock()
	switch {
	case err != nil:
		r.log().Debug("stale reconcile: listing workflow runs", "repo", repo.HubRepoID, "err", err)
		return nil
	case res.NotModified:
		return r.runs[repo.HubRepoID]
	}
	if r.runs == nil {
		r.runs = map[string][]forge.ActionsRun{}
	}
	r.runs[repo.HubRepoID] = res.Runs
	return res.Runs
}

func cmpOr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// markClosed records bead as closed for the rest of the tick.
func (f *repoFacts) markClosed(bead string) {
	delete(f.unfinished, bead)
	if f.statuses == nil {
		f.statuses = map[string]string{}
	}
	f.statuses[bead] = beads.StatusClosed
}

func (f *repoFacts) readBeads() bool {
	if !f.beadsRead {
		f.beadsRead = true
		if f.r.Trackers == nil {
			return false
		}
		tr, err := f.r.Trackers(f.repo)
		if err != nil {
			f.r.log().Debug("stale reconcile: opening tracker", "repo", f.repo.HubRepoID, "err", err)
			return false
		}
		recs, err := tr.Unfinished()
		if err != nil {
			f.r.log().Debug("stale reconcile: listing unfinished beads", "repo", f.repo.HubRepoID, "err", err)
			return false
		}
		f.tracker = tr
		f.unfinished = make(map[string]beads.Record, len(recs))
		for _, rec := range recs {
			f.unfinished[rec.ID] = rec
		}
	}
	return f.tracker != nil
}

// beadClosed reports whether bead is known to be closed.
func (f *repoFacts) beadClosed(bead string) bool {
	if !f.readBeads() {
		return false
	}
	if _, open := f.unfinished[bead]; open {
		return false
	}
	status, ok := f.statuses[bead]
	if !ok {
		st, err := f.tracker.StatusOf(bead)
		if err == nil {
			status = st
		}
		if f.statuses == nil {
			f.statuses = map[string]string{}
		}
		f.statuses[bead] = status
	}
	_, closed := beads.SatisfiedStatuses[strings.ToLower(status)]
	return closed
}

// activeFix is the id of the first (by id) open or in_progress bead match
// accepts, else "".
func (f *repoFacts) activeFix(match func(beads.Record) bool) string {
	if !f.readBeads() {
		return ""
	}
	var ids []string
	for id, b := range f.unfinished {
		switch strings.ToLower(b.Status) {
		case beads.StatusOpen, beads.StatusInProgress:
		default:
			continue
		}
		if match(b) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	slices.Sort(ids)
	return ids[0]
}

// closeoutBeadRule reports whether e is a closeout escalation about epic bead
// that a fix bead may supersede. A finished research epic left open is a
// decision for a person, never something a fix bead drains.
func closeoutBeadRule(e *hubpb.SupervisorEscalation, bead string) bool {
	return bead != "" && e.GetFlow() == supervisorflows.CloseoutFlowName &&
		e.GetKind() != supervisorflows.WakeResearchEpicOpen
}

// postMerge is the post-merge phase of epic's subtree, at most once per epic
// per tick; nil when the beads are unreadable.
func (f *repoFacts) postMerge(epic string) map[string]struct{} {
	if !f.readBeads() {
		return nil
	}
	if pm, ok := f.postMerges[epic]; ok {
		return pm
	}
	recs := make([]beads.Record, 0, len(f.unfinished))
	for _, rec := range f.unfinished {
		recs = append(recs, rec)
	}
	pm := selection.PostMergeSet(epic, recs)
	if f.postMerges == nil {
		f.postMerges = map[string]map[string]struct{}{}
	}
	f.postMerges[epic] = pm
	return pm
}

// fixKnown reports whether the beads needed to decide e's fix-bead rule were
// read, so an unreadable tracker never unparks.
func (f *repoFacts) fixKnown(e *hubpb.SupervisorEscalation, pr int, bead string) bool {
	if pr == 0 && !closeoutBeadRule(e, bead) {
		return false
	}
	return f.readBeads()
}

// staleApproval is why pending card a is stale, or "" while it still stands.
func (f *repoFacts) staleApproval(ctx context.Context, a hubstore.Approval) string {
	var details struct {
		Bead       string `json:"bead"`
		HeadSHA    string `json:"head_sha"`
		HeadSHACam string `json:"headSha"`
	}
	_ = json.Unmarshal([]byte(a.DetailsJSON), &details)
	if n := prTarget(a.TargetRef); n > 0 {
		pr, open, known := f.openPR(ctx, n)
		pinned := details.HeadSHA
		if pinned == "" {
			pinned = details.HeadSHACam
		}
		switch {
		case !known:
		case !open:
			return fmt.Sprintf("PR #%d is merged or closed", n)
		case pinned != "" && pr.HeadSHA != "" && !strings.EqualFold(pinned, pr.HeadSHA):
			return fmt.Sprintf("PR #%d moved past the approved head %s", n, shortHead(pinned))
		}
	}
	if details.Bead != "" && f.beadClosed(details.Bead) {
		return "bead " + details.Bead + " is closed"
	}
	return ""
}

func shortHead(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
