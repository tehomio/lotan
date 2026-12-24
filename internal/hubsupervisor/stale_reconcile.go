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
	"time"

	"github.com/tehomio/lotan/internal/beads"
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
	// OnApprovalsChange is called once per repository whose cards changed.
	OnApprovalsChange func(hubRepoID string)
	Now               func() time.Time
	Log               *slog.Logger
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
	withdrawn := map[string]bool{}
	if r.Approvals != nil {
		ws, err := r.reconcileApprovals(ctx, idx, factsOf)
		if err != nil {
			errs = append(errs, err)
		}
		withdrawn = ws
	}
	if r.Escalations != nil {
		for _, sup := range r.Escalations.OpenEscalations() {
			for _, e := range sup.Escalations {
				repo, ok := idx.lookup(e.GetRepo())
				if !ok {
					continue
				}
				r.reconcileEscalation(ctx, sup.SupervisorID, e, factsOf(repo), withdrawn)
			}
		}
	}
	return errors.Join(errs...)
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
// withdrew.
func (r *StaleReconciler) reconcileApprovals(ctx context.Context, idx repoIndex, factsOf func(hubstore.Repo) *repoFacts) (map[string]bool, error) {
	pending, err := r.Approvals.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending})
	if err != nil {
		return nil, fmt.Errorf("stale reconcile: listing pending approvals: %w", err)
	}
	withdrawn := map[string]bool{}
	changed := map[string]bool{}
	for _, a := range pending {
		repo, ok := idx.lookup(a.HubRepoID)
		if !ok {
			continue
		}
		why := factsOf(repo).staleApproval(ctx, a)
		if why == "" {
			continue
		}
		err := r.Approvals.WithdrawApproval(ctx, a.ApprovalID, staleReconcileActor, why, r.now())
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotPending):
			continue
		case err != nil:
			r.log().Warn("stale reconcile: withdrawing approval", "approval", a.ApprovalID, "repo", a.HubRepoID, "err", err)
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
	return withdrawn, nil
}

// reconcileEscalation resolves, parks or unparks one open escalation.
func (r *StaleReconciler) reconcileEscalation(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, f *repoFacts, withdrawn map[string]bool) {
	bead := e.GetBeadId()
	pr := 0
	if prTargetFlows[e.GetFlow()] {
		pr = prTarget(e.GetTarget())
	}
	switch {
	case withdrawn[e.GetTarget()]:
		r.resolve(ctx, supervisorID, e, "its approval card was withdrawn as stale")
		return
	case bead != "" && f.beadClosed(bead):
		r.resolve(ctx, supervisorID, e, "bead "+bead+" is closed")
		return
	case pr > 0:
		if _, open, known := f.openPR(ctx, pr); known && !open {
			r.resolve(ctx, supervisorID, e, fmt.Sprintf("PR #%d is merged or closed", pr))
			return
		}
	}
	fix := ""
	switch {
	case pr > 0:
		re := regexp.MustCompile(`PR #` + strconv.Itoa(pr) + `(?:\D|$)`)
		fix = f.activeFix(func(b beads.Record) bool {
			return b.ID != bead && re.MatchString(b.Title+"\n"+b.Description)
		})
	case closeoutBeadRule(e, bead):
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
}

func (r *StaleReconciler) resolve(ctx context.Context, supervisorID string, e *hubpb.SupervisorEscalation, why string) {
	r.call(ctx, supervisorID, e, "resolved: "+why, &hubpb.SupervisorCommand{
		Kind: &hubpb.SupervisorCommand_Escalation{Escalation: &hubpb.SupervisorEscalationResolve{EscalationId: e.GetId()}},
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
// kinds (the flow's level kinds) and whose dedup key the flow's latest
// successful run, rep, no longer emitted: the condition no longer holds. An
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
			if e.GetFlow() != flow || !slices.Contains(kinds, e.GetKind()) || rep.Emitted[e.GetDedupKey()] {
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
			r.resolve(ctx, sup.SupervisorID, e, "flow "+flow+" no longer reports it")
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
