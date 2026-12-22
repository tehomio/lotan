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
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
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
	// Forge lists a repository's open pull requests by hub repo id
	// (ServerForge); nil skips the pull request rules.
	Forge supervisorforge.Client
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
	case bead != "" && e.GetFlow() == supervisorflows.CloseoutFlowName:
		fix = f.activeFix(func(b beads.Record) bool {
			return b.ID != bead && (b.Parent == bead || strings.Contains(b.Title, bead))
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

// PruneLevel resolves every open escalation of flow whose kind is one of
// kinds (the flow's level kinds) and whose dedup key the flow's latest
// successful run, emitted, no longer produced: the condition no longer holds.
// Only escalations of a hub repository are touched, so a local flow of the
// same name keeps pruning its own.
func (r *StaleReconciler) PruneLevel(ctx context.Context, flow string, kinds []string, emitted map[string]bool) {
	if r == nil || r.Escalations == nil || r.Repos == nil || len(kinds) == 0 {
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
	for _, sup := range sups {
		for _, e := range sup.Escalations {
			if e.GetFlow() != flow || !slices.Contains(kinds, e.GetKind()) || emitted[e.GetDedupKey()] {
				continue
			}
			if _, ok := idx.lookup(e.GetRepo()); !ok {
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

	beadsRead  bool
	tracker    beads.Client // nil when unreadable
	unfinished map[string]beads.Record
}

// openPR reports the open pull request n; known is false when the forge
// could not be read.
func (f *repoFacts) openPR(ctx context.Context, n int) (pr supervisorforge.PRSummary, open, known bool) {
	if !f.prsRead {
		f.prsRead = true
		if f.r.Forge != nil {
			list, err := f.r.Forge.ListOpenPRs(ctx, f.repo.HubRepoID, nil, nil)
			if err != nil {
				f.r.log().Debug("stale reconcile: listing open PRs", "repo", f.repo.HubRepoID, "err", err)
			} else {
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
	status, err := f.tracker.StatusOf(bead)
	if err != nil {
		return false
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

// fixKnown reports whether the beads needed to decide e's fix-bead rule were
// read, so an unreadable tracker never unparks.
func (f *repoFacts) fixKnown(e *hubpb.SupervisorEscalation, pr int, bead string) bool {
	if pr == 0 && (bead == "" || e.GetFlow() != supervisorflows.CloseoutFlowName) {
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
		case pinned != "" && pr.HeadSHA != "" && pinned != pr.HeadSHA:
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
