package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// DefaultActor is the decided_by / updated_by / audit actor of what the
// server-hosted flows do on their own.
const DefaultActor = "hubsupervisor"

// storeTimeout bounds one store call made behind an interface that carries no
// context (supervisorflows.Counters).
const storeTimeout = 10 * time.Second

// RepoStore reads hub_repos rows.
type RepoStore interface {
	GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error)
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
}

// FlowStateStore persists durable key-value flow state in hub_flow_state.
type FlowStateStore interface {
	GetFlowState(ctx context.Context, flowName, stateKey string) (hubstore.FlowState, error)
	PutFlowState(ctx context.Context, fs hubstore.FlowState) error
	ListFlowStates(ctx context.Context, flowName string) ([]hubstore.FlowState, error)
	DeleteFlowState(ctx context.Context, flowName, stateKey string) error
}

var _ FlowStateStore = hubstore.Store(nil)

// DispatcherWaker wakes the hub dispatcher after a drain is admitted;
// *hubdispatch.Dispatcher implements it.
type DispatcherWaker interface {
	Wake()
}

// Store is the part of hubstore.Store the server-hosted flows use.
type Store interface {
	RepoStore
	ApprovalStore
	ReleaseTrainReader
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
	CounterStore
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ Store = hubstore.Store(nil)

// resolveRepo matches ref against hub_repos by exact HubRepoID first, then
// case-insensitive RepoName ("owner/repo").
func resolveRepo(ctx context.Context, repos RepoStore, ref string) (hubstore.Repo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return hubstore.Repo{}, hubstore.ErrNotFound
	}
	if repos == nil {
		return hubstore.Repo{}, fmt.Errorf("repo %q: no repo store configured", ref)
	}
	if repo, err := repos.GetRepo(ctx, ref); err == nil {
		return repo, nil
	} else if !errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.Repo{}, err
	}
	all, err := repos.ListRepos(ctx)
	if err != nil {
		return hubstore.Repo{}, err
	}
	for _, r := range all {
		if strings.EqualFold(r.RepoName, ref) {
			return r, nil
		}
	}
	return hubstore.Repo{}, fmt.Errorf("repo %q: %w", ref, hubstore.ErrNotFound)
}

// neverUnattendedTokens lowercases and deduplicates never_unattended tokens.
func neverUnattendedTokens(lists ...[]string) []string {
	var out []string
	for _, list := range lists {
		for _, item := range list {
			tok := strings.ToLower(strings.TrimSpace(item))
			if tok != "" && !slices.Contains(out, tok) {
				out = append(out, tok)
			}
		}
	}
	return out
}

// carriesToken reports whether any label carries one of the lowered tokens,
// matched via selection.LabelTokens.
func carriesToken(labels, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	for _, l := range labels {
		for tok := range selection.LabelTokens(l) {
			if slices.Contains(tokens, tok) {
				return true
			}
		}
	}
	return false
}

// ReleaseTrainReader reads a repo's hub_release_train row.
type ReleaseTrainReader interface {
	GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error)
}

// DeployAuthReader reads a repo's hub_deploy_auth row.
type DeployAuthReader interface {
	GetDeployAuth(ctx context.Context, hubRepoID string) (hubstore.DeployAuth, error)
}

// releaseTrain is hubRepoID's release-train row; a repo without one is in the
// default patch-only mode.
func releaseTrain(ctx context.Context, r ReleaseTrainReader, hubRepoID string) (hubstore.ReleaseTrain, error) {
	rt, err := r.GetReleaseTrain(ctx, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.ReleaseTrain{HubRepoID: hubRepoID, Mode: hubstore.ModePatchOnly}, nil
	}
	return rt, err
}

// ---- reset counters ----

// CounterStore is the hub_reset_counters side of the store.
type CounterStore interface {
	GetCounter(ctx context.Context, scopeKey string) (int, error)
	IncrementCounter(ctx context.Context, scopeKey string, now time.Time) (int, error)
}

// counterFailClosed is what Get reports when the store cannot be read: every
// flow treats a large count as a spent budget or an action already taken, so
// an unreadable counter never licenses a repeat reset, clear or deploy.
const counterFailClosed = math.MaxInt32

// Counters is the supervisorflows.Counters of the server-hosted flows, backed
// by hub_reset_counters so the budgets survive a restart and are shared with
// the Hub's own action routes: the unblock flow's branch-reset budget
// ("branch:<repo>:<branch>") is stored under the key POST
// /api/v1/clients/{clientId}/reset-branch caps ("reset:<repo>:<branch>").
//
// hub_reset_counters only increments, so an Add of a delta other than 1 (the
// closeout flow's Release Please first-seen timestamp) is kept in memory: a
// restart restarts that clock, which only delays a CI nudge.
type Counters struct {
	Store CounterStore
	// Now stamps updated_at; nil is time.Now.
	Now func() time.Time

	mu    sync.Mutex
	local map[string]int
}

var _ supervisorflows.Counters = (*Counters)(nil)

// Get implements supervisorflows.Counters; a store failure reads as a spent
// budget.
func (c *Counters) Get(key string) int {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	n, _ := c.get(ctx, key)
	return n
}

// Add implements supervisorflows.Counters.
func (c *Counters) Add(key string, delta int) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	return c.add(ctx, key, delta)
}

func (c *Counters) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Counters) get(ctx context.Context, key string) (int, error) {
	c.mu.Lock()
	n, ok := c.local[key]
	c.mu.Unlock()
	if ok {
		return n, nil
	}
	n, err := c.Store.GetCounter(ctx, counterKey(key))
	if err != nil {
		return counterFailClosed, fmt.Errorf("reading counter %s: %w", key, err)
	}
	return n, nil
}

func (c *Counters) add(ctx context.Context, key string, delta int) (int, error) {
	switch delta {
	case 0:
		return c.get(ctx, key)
	case 1:
		c.mu.Lock()
		_, local := c.local[key]
		c.mu.Unlock()
		if !local {
			return c.Store.IncrementCounter(ctx, counterKey(key), c.now())
		}
	}
	cur, err := c.get(ctx, key)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.local == nil {
		c.local = map[string]int{}
	}
	// A concurrent Add may have set the key since get read it.
	if v, ok := c.local[key]; ok {
		cur = v
	}
	c.local[key] = cur + delta
	return c.local[key], nil
}

// counterKey maps a flow's counter key to its hub_reset_counters scope key.
func counterKey(key string) string {
	rest, ok := strings.CutPrefix(key, "branch:")
	if !ok {
		return key
	}
	// A git branch name never contains ':', so the last one ends the repo.
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return key
	}
	return "reset:" + strings.ToLower(rest[:i]) + ":" + rest[i+1:]
}

// tickCounters is Counters bound to one flow run's context; it remembers the
// first store failure so the host can report the run as degraded.
type tickCounters struct {
	c   *Counters
	ctx context.Context

	mu  sync.Mutex
	err error
}

func (t *tickCounters) note(err error) {
	if err == nil {
		return
	}
	t.mu.Lock()
	if t.err == nil {
		t.err = err
	}
	t.mu.Unlock()
}

func (t *tickCounters) Get(key string) int {
	n, err := t.c.get(t.ctx, key)
	t.note(err)
	return n
}

func (t *tickCounters) Add(key string, delta int) (int, error) {
	n, err := t.c.add(t.ctx, key, delta)
	t.note(err)
	return n, err
}

// ---- approvals ----

// ApprovalStore is the hub_approvals side of the store.
type ApprovalStore interface {
	PutApproval(ctx context.Context, a hubstore.Approval) (hubstore.Approval, error)
	GetApproval(ctx context.Context, approvalID string) (hubstore.Approval, error)
	ListApprovals(ctx context.Context, f hubstore.ApprovalFilter) ([]hubstore.Approval, error)
	ResolveApproval(ctx context.Context, d hubstore.ApprovalDecision) error
	WithdrawApproval(ctx context.Context, approvalID, by, note string, now time.Time) error
}

// republishSep separates a deploy card id from the republish counter of the
// hub_approvals row that carries it: hub_approvals is insert-only, so a card
// withdrawn and published again gets a fresh row "<card id>~<n>".
const republishSep = "~"

// Approvals is the supervisorflows.DeployApprovals of the server-hosted deploy
// flow, backed by hub_approvals: a card is a kind=deploy approval whose
// hub_repo_id is the card's Repo, so DeployBead.Repo must be a hub_repo_id. A
// decision a person makes on the card in the Hub (anyone but Actor) reads as
// supervisorflows.DeployDecidedByOperator.
type Approvals struct {
	Store ApprovalStore
	// OnChange, when set, is called after a deploy approval card is created,
	// resolved, or withdrawn (the Hub's SSE ChangeApprovals update).
	OnChange func(hubRepoID string)
	// Actor is decided_by of the flow's own decisions; "" is DefaultActor.
	Actor string
	// Now stamps created_at and resolved_at; nil is time.Now.
	Now func() time.Time
	// BlanketGuard, when set, is the check the deploy flow runs before it
	// settles a card under a blanket grant or dispatches one settled earlier
	// (NewBlanketGuard): the deploy route's bead binding and cross-bead card
	// rule. nil leaves those checks to the DeployRunner and the route.
	BlanketGuard func(ctx context.Context, hubRepoID, bead, commit string) (string, error)
}

var _ supervisorflows.DeployBlanketGuard = (*Approvals)(nil)

// BlanketRefusal implements supervisorflows.DeployBlanketGuard through
// BlanketGuard; without one it never refuses.
func (a *Approvals) BlanketRefusal(ctx context.Context, d supervisorflows.DeployBead, commit string) (string, error) {
	if a.BlanketGuard == nil {
		return "", nil
	}
	return a.BlanketGuard(ctx, d.Repo, d.Bead, commit)
}

func (a *Approvals) notify(hubRepoID string) {
	if a.OnChange != nil && hubRepoID != "" {
		a.OnChange(hubRepoID)
	}
}

var _ supervisorflows.DeployApprovals = (*Approvals)(nil)

func (a *Approvals) actor() string {
	if a.Actor != "" {
		return a.Actor
	}
	return DefaultActor
}

func (a *Approvals) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// flowCardPrefix starts every deploy card id the deploy flow mints
// (supervisorflows.DeployCardID). Other kind=deploy rows, such as the cards
// POST /api/v1/repos/{repoId}/deploy opens under a random id, are not the
// flow's: Approvals neither lists nor withdraws them.
const flowCardPrefix = "deploy-"

func flowOwned(r hubstore.Approval) bool { return strings.HasPrefix(r.ApprovalID, flowCardPrefix) }

// rows returns every hub_approvals row of card id, oldest first.
func (a *Approvals) rows(ctx context.Context, id string) ([]hubstore.Approval, error) {
	all, err := a.Store.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: supervisorflows.DeployCardKind})
	if err != nil {
		return nil, err
	}
	var out []hubstore.Approval
	for _, r := range all {
		if flowOwned(r) && cardIDOf(r.ApprovalID) == id {
			out = append(out, r)
		}
	}
	return out, nil
}

// active is card id's current row; ok is false when it has none, or only
// withdrawn ones.
func (a *Approvals) active(ctx context.Context, id string) (row hubstore.Approval, n int, ok bool, err error) {
	rows, err := a.rows(ctx, id)
	if err != nil || len(rows) == 0 {
		return hubstore.Approval{}, len(rows), false, err
	}
	last := rows[len(rows)-1]
	return last, len(rows), last.Status != hubstore.ApprovalWithdrawn, nil
}

func cardIDOf(approvalID string) string {
	id, _, _ := strings.Cut(approvalID, republishSep)
	return id
}

func (a *Approvals) card(r hubstore.Approval) supervisorflows.DeployCard {
	c := supervisorflows.DeployCard{
		ID: cardIDOf(r.ApprovalID), Kind: r.Kind, Repo: r.HubRepoID, Summary: r.Summary, Details: r.DetailsJSON,
		Note: r.DecisionNote,
	}
	if r.DecidedBy != "" {
		c.DecidedBy = r.DecidedBy
		if r.DecidedBy != a.actor() {
			c.DecidedBy = supervisorflows.DeployDecidedByOperator
		}
	}
	if r.ResolvedAt != nil {
		c.ResolvedAt = *r.ResolvedAt
	}
	return c
}

// Get implements supervisorflows.DeployApprovals.
func (a *Approvals) Get(ctx context.Context, id string) (supervisorflows.DeployCard, supervisorflows.DeployDecision, error) {
	r, _, ok, err := a.active(ctx, id)
	if err != nil || !ok {
		return supervisorflows.DeployCard{}, supervisorflows.DeployNone, err
	}
	switch r.Status {
	case hubstore.ApprovalPending:
		return a.card(r), supervisorflows.DeployPending, nil
	case hubstore.ApprovalApproved:
		return a.card(r), supervisorflows.DeployApproved, nil
	case hubstore.ApprovalRejected:
		return a.card(r), supervisorflows.DeployRejected, nil
	}
	return supervisorflows.DeployCard{}, supervisorflows.DeployNone, fmt.Errorf("approval %s has unknown status %q", r.ApprovalID, r.Status)
}

// Publish implements supervisorflows.DeployApprovals.
func (a *Approvals) Publish(ctx context.Context, c supervisorflows.DeployCard) error {
	if strings.Contains(c.ID, republishSep) {
		return fmt.Errorf("deploy card id %q contains %q", c.ID, republishSep)
	}
	_, n, ok, err := a.active(ctx, c.ID)
	if err != nil || ok {
		return err
	}
	id := c.ID
	if n > 0 {
		id += republishSep + strconv.Itoa(n)
	}
	kind := c.Kind
	if kind == "" {
		kind = supervisorflows.DeployCardKind
	}
	details, _ := supervisorflows.ParseDeployCardDetails(c.Details)
	_, err = a.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: c.Repo, Kind: kind, TargetRef: details.Bead, Summary: c.Summary,
		DetailsJSON: c.Details, CreatedAt: a.now(),
	})
	if errors.Is(err, hubstore.ErrApprovalExists) {
		return nil
	}
	if err == nil {
		a.notify(c.Repo)
	}
	return err
}

// Resolve implements supervisorflows.DeployApprovals. The first decision
// wins: when a person decided the card first, Resolve fails unless that
// decision is the same one.
func (a *Approvals) Resolve(ctx context.Context, id string, d supervisorflows.DeployDecision, note string) error {
	var status string
	switch d {
	case supervisorflows.DeployApproved:
		status = hubstore.ApprovalApproved
	case supervisorflows.DeployRejected:
		status = hubstore.ApprovalRejected
	default:
		return fmt.Errorf("cannot resolve deploy card %s as %q", id, d)
	}
	r, _, ok, err := a.active(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("deploy card %s: %w", id, hubstore.ErrApprovalNotFound)
	}
	err = a.Store.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: r.ApprovalID, Status: status, DecidedBy: a.actor(), Note: note, Now: a.now(),
	})
	if errors.Is(err, hubstore.ErrApprovalNotPending) {
		cur, gerr := a.Store.GetApproval(ctx, r.ApprovalID)
		if gerr == nil && cur.Status == status {
			return nil
		}
	}
	if err == nil {
		a.notify(r.HubRepoID)
	}
	return err
}

// Pending implements supervisorflows.DeployApprovals; it lists only the
// flow's own cards.
func (a *Approvals) Pending(ctx context.Context) ([]supervisorflows.DeployCard, error) {
	rows, err := a.Store.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: supervisorflows.DeployCardKind, Status: hubstore.ApprovalPending})
	if err != nil {
		return nil, err
	}
	out := make([]supervisorflows.DeployCard, 0, len(rows))
	for _, r := range rows {
		if flowOwned(r) {
			out = append(out, a.card(r))
		}
	}
	return out, nil
}

// Withdraw implements supervisorflows.DeployApprovals.
func (a *Approvals) Withdraw(ctx context.Context, id string) error {
	r, _, ok, err := a.active(ctx, id)
	if err != nil || !ok || r.Status != hubstore.ApprovalPending {
		return err
	}
	err = a.Store.WithdrawApproval(ctx, r.ApprovalID, a.actor(), "deploy bead closed or out of scope", a.now())
	if errors.Is(err, hubstore.ErrApprovalNotPending) {
		return nil
	}
	if err == nil {
		a.notify(r.HubRepoID)
	}
	return err
}

// ---- forge ----

// ForgeOpener gives a server-held forge client for a hub repository.
type ForgeOpener interface {
	// WithForge runs fn with hubRepoID's forge client and the directory that
	// client runs gh in.
	WithForge(ctx context.Context, hubRepoID string, fn func(f supervisorforge.Client, repoRoot string) error) error
}

// MirrorForges is the production ForgeOpener: gh runs from the repository's
// bare mirror with the server's forge credentials.
type MirrorForges struct {
	Repos interface {
		GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error)
	}
	Mirrors *hubcloseout.Mirrors
	Forge   func(repo hubstore.Repo) (supervisorforge.Client, error)
}

var _ ForgeOpener = MirrorForges{}

// WithForge implements ForgeOpener.
func (m MirrorForges) WithForge(ctx context.Context, hubRepoID string, fn func(supervisorforge.Client, string) error) error {
	repo, err := m.Repos.GetRepo(ctx, hubRepoID)
	if err != nil {
		return fmt.Errorf("repo %s: %w", hubRepoID, err)
	}
	f, err := m.Forge(repo)
	if err != nil {
		return err
	}
	return m.Mirrors.WithContext(ctx, repo, func(path string, _ process.Runner) error { return fn(f, path) })
}

// DirectForges is a ForgeOpener that opens no bare mirror: it hands fn an
// empty repoRoot, so Forge must return a client that does not depend on a
// local checkout (an API-backed client such as hubforge's SupervisorClient),
// never the gh-CLI supervisorforge client.
type DirectForges struct {
	Repos interface {
		GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error)
	}
	Forge func(repo hubstore.Repo) (supervisorforge.Client, error)
}

var _ ForgeOpener = DirectForges{}

// WithForge implements ForgeOpener.
func (d DirectForges) WithForge(ctx context.Context, hubRepoID string, fn func(supervisorforge.Client, string) error) error {
	repo, err := d.Repos.GetRepo(ctx, hubRepoID)
	if err != nil {
		return fmt.Errorf("repo %s: %w", hubRepoID, err)
	}
	f, err := d.Forge(repo)
	if err != nil {
		return err
	}
	return fn(f, "")
}

// ServerForge is the supervisorflows Env.Forge of the server-hosted flows.
// Its repoRoot argument is a hub_repo_id (the server has no checkouts, so a
// server-side flow source names repositories by hub_repo_id), resolved
// through Forges. MergePR applies the release-train gate before gh runs: a
// release_hold blocks every merge except the run-scoped exception of a hold
// the hub set for a release run's failed soak, and patch-only holds a
// capability or unclassifiable pull request (hubcloseout.ErrMergeBlocked).
type ServerForge struct {
	Forges ForgeOpener
	Trains ReleaseTrainReader
	// Holds, when set, reads the hold's hold_run_id, so a hold the hub set
	// for a release run's failed soak still admits that run's own fix and
	// release pull requests (releasetrain.CheckHold); nil admits nothing
	// through a hold.
	Holds ReleaseHoldReader
	// Plans, when set, is the approved release plan authorization of the
	// repository (the one the hub server's merge route applies), resolved
	// through Repos; nil, or nil Repos, applies none.
	Plans ReleasePlanSource
	Repos interface {
		GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error)
	}
}

var _ supervisorforge.Client = ServerForge{}

func (s ServerForge) with(ctx context.Context, hubRepoID string, fn func(supervisorforge.Client, string) error) error {
	return s.Forges.WithForge(ctx, hubRepoID, fn)
}

// ListOpenPRs implements supervisorforge.Client.
func (s ServerForge) ListOpenPRs(ctx context.Context, hubRepoID string, authors, labels []string) (out []supervisorforge.PRSummary, err error) {
	err = s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		out, err = f.ListOpenPRs(ctx, root, authors, labels)
		return err
	})
	return out, err
}

// PRFiles implements supervisorforge.Client.
func (s ServerForge) PRFiles(ctx context.Context, hubRepoID string, number int) (out []string, err error) {
	err = s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		out, err = f.PRFiles(ctx, root, number)
		return err
	})
	return out, err
}

// EditPRTitle implements supervisorforge.Client.
func (s ServerForge) EditPRTitle(ctx context.Context, hubRepoID string, number int, title string) error {
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		return f.EditPRTitle(ctx, root, number, title)
	})
}

// EditPRBody implements supervisorforge.Client.
func (s ServerForge) EditPRBody(ctx context.Context, hubRepoID string, number int, body string) error {
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		return f.EditPRBody(ctx, root, number, body)
	})
}

// MergePR implements supervisorforge.Client behind the release-train gate.
// The pull request is classified by its current title and labels; one that
// is not open is refused.
func (s ServerForge) MergePR(ctx context.Context, hubRepoID string, number int, headSHA string, method supervisorforge.MergeMethod) error {
	rt, err := releaseTrain(ctx, s.Trains, hubRepoID)
	if err != nil {
		return fmt.Errorf("reading the release train of %s: %w", hubRepoID, err)
	}
	hold, plan, err := s.releaseControl(ctx, hubRepoID, rt)
	if err != nil {
		return err
	}
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		prs, err := f.ListOpenPRs(ctx, root, nil, nil)
		if err != nil {
			return err
		}
		var pr *supervisorforge.PRSummary
		for i := range prs {
			if prs[i].Number == number {
				pr = &prs[i]
			}
		}
		if pr == nil {
			return fmt.Errorf("pull request #%d of %s is not open", number, hubRepoID)
		}
		if err := hubcloseout.CheckMerge(hubcloseout.MergeRequest{
			Number: number, HeadSHA: headSHA, Method: method, Title: pr.Title, PRLabels: pr.Labels, HeadRef: pr.HeadRef,
			Mode: releasetrain.Mode(rt.Mode), ReleaseHold: rt.ReleaseHold,
			HoldRunID: hold.RunID, HoldSetByHub: hold.SetByHub, Plan: plan, ChecksState: pr.ChecksState,
		}); err != nil {
			return fmt.Errorf("pull request #%d of %s: %w", number, hubRepoID, err)
		}
		return f.MergePR(ctx, root, number, headSHA, method)
	})
}

// releaseControl is the run-scoped exception of rt's hold and the approved
// plan authorization of hubRepoID, the release control inputs the hub
// server's merge route gives hubcloseout.CheckMerge. An unreadable input fails
// the merge closed.
func (s ServerForge) releaseControl(ctx context.Context, hubRepoID string, rt hubstore.ReleaseTrain) (releasetrain.Hold, *releasetrain.PlanAuthorization, error) {
	hold := releasetrain.Hold{Active: rt.ReleaseHold}
	if s.Holds != nil {
		h, err := trainHold(ctx, s.Holds, rt, "")
		if err != nil {
			return hold, nil, fmt.Errorf("release hold of %s: %w", hubRepoID, err)
		}
		hold = h
	}
	if s.Plans == nil || s.Repos == nil {
		return hold, nil, nil
	}
	repo, err := s.Repos.GetRepo(ctx, hubRepoID)
	if err != nil {
		return hold, nil, fmt.Errorf("repo %s: %w", hubRepoID, err)
	}
	plan, err := releasePlan(ctx, s.Plans, repo)
	if err != nil {
		return hold, nil, fmt.Errorf("%s: %w", hubRepoID, err)
	}
	return hold, plan, nil
}

// ClosePR implements supervisorforge.Client.
func (s ServerForge) ClosePR(ctx context.Context, hubRepoID string, number int, comment string) error {
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		return f.ClosePR(ctx, root, number, comment)
	})
}

// ReopenPR implements supervisorforge.Client.
func (s ServerForge) ReopenPR(ctx context.Context, hubRepoID string, number int) error {
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		return f.ReopenPR(ctx, root, number)
	})
}

// ViewRelease implements supervisorforge.Client.
func (s ServerForge) ViewRelease(ctx context.Context, hubRepoID, tag string) (out *supervisorforge.ReleaseView, err error) {
	err = s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		out, err = f.ViewRelease(ctx, root, tag)
		return err
	})
	return out, err
}

// DownloadReleaseAsset implements supervisorforge.Client.
func (s ServerForge) DownloadReleaseAsset(ctx context.Context, hubRepoID, tag, pattern, destDir string) error {
	return s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		return f.DownloadReleaseAsset(ctx, root, tag, pattern, destDir)
	})
}

// ---- in-process relay ----

// Caller sends one request to a connected client and waits for its reply;
// *hubserver.Service implements it.
type Caller interface {
	Call(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error)
}

var _ Caller = (*hubserver.Service)(nil)

// DefaultRelayTimeout bounds one relayed action.
const DefaultRelayTimeout = 30 * time.Second

// ServiceRelay is the in-process supervisorflows.ActionRelay: it calls the
// Hub's Connect streams directly (no HTTP hop, no token) and maps a client's
// typed refusal onto the relay errors the flows branch on.
type ServiceRelay struct {
	Caller Caller
	// Timeout bounds one call; zero is DefaultRelayTimeout.
	Timeout time.Duration
}

var _ supervisorflows.ActionRelay = ServiceRelay{}

var errUnexpectedReply = errors.New("hubsupervisor: unexpected relay reply")

func (r ServiceRelay) call(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error) {
	if clientID == "" {
		return nil, errors.New("hubsupervisor: relay needs a client id")
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultRelayTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := r.Caller.Call(ctx, clientID, req)
	if err != nil {
		return nil, relayErr(err)
	}
	return reply, nil
}

// relayErr maps a hubserver error to the supervisorflows relay errors.
func relayErr(err error) error {
	var re *hubserver.ReplyErr
	switch {
	case errors.Is(err, hubserver.ErrClientNotFound):
		return fmt.Errorf("%w: %v", supervisorflows.ErrRelayNotFound, err)
	case errors.As(err, &re):
		switch re.Code {
		case hubpb.ErrorCode_ERROR_CODE_NOT_FOUND:
			return fmt.Errorf("%w: %s", supervisorflows.ErrRelayNotFound, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_REFUSED:
			return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, re.Message)
		case hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED:
			return fmt.Errorf("%w: %s", supervisorflows.ErrRelayUnsupported, re.Message)
		}
	}
	return fmt.Errorf("hubsupervisor: relay: %w", err)
}

// ClearExhausted implements supervisorflows.ActionRelay.
func (r ServiceRelay) ClearExhausted(ctx context.Context, clientID, runID, reason string) error {
	reply, err := r.call(ctx, clientID, &hubpb.Request{Kind: &hubpb.Request_ClearExhausted{ClearExhausted: &hubpb.ClearExhausted{RunId: runID, Reason: reason}}})
	if err == nil && reply.GetClearExhausted() == nil {
		err = errUnexpectedReply
	}
	return err
}

// DrainAdd implements supervisorflows.ActionRelay.
func (r ServiceRelay) DrainAdd(ctx context.Context, clientID, beadID, reason string) error {
	reply, err := r.call(ctx, clientID, &hubpb.Request{Kind: &hubpb.Request_DrainAdd{DrainAdd: &hubpb.DrainAdd{BeadId: beadID, Reason: reason}}})
	if err == nil && reply.GetDrainAdd() == nil {
		err = errUnexpectedReply
	}
	return err
}

// KillPane implements supervisorflows.ActionRelay.
func (r ServiceRelay) KillPane(ctx context.Context, clientID, runID, paneID, reason string) error {
	reply, err := r.call(ctx, clientID, &hubpb.Request{Kind: &hubpb.Request_KillPane{KillPane: &hubpb.KillPane{RunId: runID, PaneId: paneID, Reason: reason}}})
	if err == nil && reply.GetKillPane() == nil {
		err = errUnexpectedReply
	}
	return err
}

// ResetBranch resets branch to baseRef on the client's loop.
func (r ServiceRelay) ResetBranch(ctx context.Context, clientID, branch, baseRef, reason string) (*hubpb.ResetBranchResult, error) {
	reply, err := r.call(ctx, clientID, &hubpb.Request{Kind: &hubpb.Request_ResetBranch{ResetBranch: &hubpb.ResetBranch{Branch: branch, BaseRef: baseRef, Reason: reason}}})
	if err != nil {
		return nil, err
	}
	if reply.GetResetBranch() == nil {
		return nil, errUnexpectedReply
	}
	return reply.GetResetBranch(), nil
}

// RelayUnblockSource is a server-side supervisorflows.UnblockSource: List
// reports the connected loops (UnblockClient.Repo is a hub_repo_id) and a
// wedged branch is reset over the relay onto origin/<default branch>. The
// flow spends the reset budget in hub_reset_counters before it calls
// ResetBranch.
type RelayUnblockSource struct {
	List  func(ctx context.Context) ([]supervisorflows.UnblockClient, error)
	Relay ServiceRelay
	Repos interface {
		GetRepo(ctx context.Context, hubRepoID string) (hubstore.Repo, error)
	}
}

var _ supervisorflows.UnblockSource = RelayUnblockSource{}

// Clients implements supervisorflows.UnblockSource.
func (s RelayUnblockSource) Clients(ctx context.Context) ([]supervisorflows.UnblockClient, error) {
	if s.List == nil {
		return nil, nil
	}
	return s.List(ctx)
}

// ResetBranch implements supervisorflows.UnblockSource.
func (s RelayUnblockSource) ResetBranch(ctx context.Context, c supervisorflows.UnblockClient, branch, reason string) error {
	base := "origin/main"
	if s.Repos != nil && c.Repo != "" {
		if repo, err := s.Repos.GetRepo(ctx, c.Repo); err == nil && repo.DefaultBranch != "" {
			base = "origin/" + repo.DefaultBranch
		}
	}
	_, err := s.Relay.ResetBranch(ctx, c.ClientID, branch, base, reason)
	return err
}

// ---- vault ----

// VaultFlowName is the registry name of the server's Vault renewal flow.
const VaultFlowName = "vault"

// WakeVaultReauth is the vault flow's one wake kind.
const WakeVaultReauth = "reauth-required"

// defaultVaultInterval is the renewal cadence when [supervisor.vault] sets
// none.
const defaultVaultInterval = 10 * time.Minute

// Renewer renews lotan-server's own Vault token; *hubvault.Client implements
// it and returns hubvault.ErrReauth when only a person can fix the token.
type Renewer interface {
	Renew(ctx context.Context) error
}

var _ Renewer = (*hubvault.Client)(nil)

// VaultFlow renews the server's Vault token on the [supervisor.vault]
// cadence. A token that needs re-authentication wakes the supervisors once
// per episode; any other failure is a transient error, retried next tick.
type VaultFlow struct {
	Renewer Renewer
}

var (
	_ supervisorflows.Flow      = (*VaultFlow)(nil)
	_ supervisorflows.LevelFlow = (*VaultFlow)(nil)
)

// Name implements supervisorflows.Flow.
func (*VaultFlow) Name() string { return VaultFlowName }

// Enabled implements supervisorflows.Flow: the flow runs whenever the server
// holds a Vault token to renew.
func (f *VaultFlow) Enabled(config.Supervisor) bool { return f.Renewer != nil }

// Interval implements supervisorflows.Flow.
func (*VaultFlow) Interval(cfg config.Supervisor) time.Duration {
	if m := cfg.Vault.RenewIntervalMinutes; m > 0 {
		return time.Duration(m) * time.Minute
	}
	return defaultVaultInterval
}

// LevelKinds implements supervisorflows.LevelFlow.
func (*VaultFlow) LevelKinds() []string { return []string{WakeVaultReauth} }

// Tick implements supervisorflows.Flow.
func (f *VaultFlow) Tick(ctx context.Context, _ supervisorflows.Env) ([]supervisorflows.WakeException, error) {
	err := f.Renewer.Renew(ctx)
	switch {
	case err == nil:
		return nil, nil
	case errors.Is(err, hubvault.ErrReauth):
		return []supervisorflows.WakeException{{
			Kind: WakeVaultReauth, Severity: supervisorflows.WakeEscalate, Target: "lotan-server",
			Summary: "lotan-server's Vault token cannot be renewed; a person must re-authenticate it",
			// Only a person can sign the server in again, and until then
			// every secret read fails: a sev1.
			Facts: map[string]any{
				supervisorflows.FactAtRisk: []string{supervisorflows.AtRiskProduction},
				supervisorflows.FactImpact: "lotan-server cannot read its Vault secrets once the token expires; a person must sign it in again",
			},
		}}, nil
	}
	return nil, fmt.Errorf("vault: renewing the server token: %w", err)
}

// ---- deploy ----

// WakeDeployFailed is the wake a server-executed deploy raises when it was
// refused or failed.
const WakeDeployFailed = "deploy-failed"

// DeployExecutor runs one trusted deploy adapter; *hubdeploy.Executor
// implements it.
type DeployExecutor interface {
	Execute(ctx context.Context, req hubdeploy.Request) (hubdeploy.Result, error)
}

var _ DeployExecutor = (*hubdeploy.Executor)(nil)

// DeployBeads closes a deploy bead once its deploy succeeded;
// *doltbeads.Client implements it.
type DeployBeads interface {
	Close(beadID, reason string) error
}

// DeployRunner executes an approved deploy on the server instead of waking
// the supervisor LLM to dispatch a deploy subagent: the host hands it every
// deploy-exec wake of the deploy flow. The executor itself refuses while
// deploy_hold is set and, when the adapter requires approval or the files are
// high-blast-radius, unless a person approved the card in hub_approvals (a
// card the flow auto-approved is no person's approval) or a live repo-level
// blanket deploy authorization grant is active. The runner itself refuses a
// card whose details cannot be read, a card the flow's blast-radius check
// marked dangerous without an operator approval or live blanket grant, a
// blanket-settled card whose grant was revoked or expired before execution,
// a blanket-settled card a newer card of the same bead, adapter and commit
// supersedes (as on the deploy route; rejected, pending or approved by a person),
// and a blanket grant on a bead carrying needs-spec, needs-human or a
// never_unattended token (or whose labels or guardrail tokens cannot be read).
// A deploy that is not held first has its commit verified (VerifyCommit), and
// only then are the hold, the grant, the release owner and the bead's labels
// read for the decision, so a hold or revocation set while the server waits
// on git is never missed.
type DeployRunner struct {
	Executor   DeployExecutor
	Approvals  *Approvals
	Trains     ReleaseTrainReader
	DeployAuth DeployAuthReader
	// Audit records each execution in hub_action_audit; nil records nothing.
	Audit interface {
		AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
	}
	// Adapter names the trusted adapter that deploys bead in hubRepoID; ""
	// leaves that deploy to the supervisor LLM (the wake is forwarded).
	Adapter func(hubRepoID, bead string) string
	// Beads opens hubRepoID's tracker to close the bead after a successful
	// deploy; nil leaves the bead open. Its tracker also supplies the bead's
	// labels for the blanket guardrail when it can Show a record; without
	// that no blanket grant applies (fail closed).
	Beads func(hubRepoID string) (DeployBeads, error)
	// NeverUnattended returns hubRepoID's never_unattended guardrail tokens
	// (server and repository); a bead matching one never deploys under a
	// blanket grant. An error refuses the grant (fail closed). nil checks only
	// needs-spec and needs-human.
	NeverUnattended func(hubRepoID string) ([]string, error)
	// VerifyCommit, when set, verifies that a deploy's commit is on
	// hubRepoID's default branch (a mirror fetch, or a first clone). It runs
	// before the live hold, grant, owner and label reads that decide the
	// deploy, so no git wait comes between those reads and the command; a
	// held deploy skips it. A refusal wraps
	// hubdeploy.ErrCommitNotOnDefaultBranch.
	VerifyCommit func(ctx context.Context, hubRepoID, commit string) error
	// PostDeploy, when set, verifies each deploy that succeeded with its
	// adapter's verify_command, opens its soak window and, on a failed smoke
	// check, rolls it back and sets the holds: the same runner as the Hub's
	// deploy route. nil skips post-deploy verification.
	PostDeploy *hubserver.PostDeploy
	// OnRegression, when set, hands a failed post-deploy verification to the
	// defects flow, which files the forward-fix bead.
	OnRegression func(ctx context.Context, hubRepoID string, soak hubstore.DeploySoak, reason string)
	// Preflight, when set, returns repo-level Vault pre-flight specs to merge
	// additively with the adapter's declarative preflight_vault checks.
	Preflight func(hubRepoID string) []hubdeploy.VaultPreflightSpec
	Now       func() time.Time
}

func (d *DeployRunner) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// run executes the deploy of one deploy-exec wake. handled is false when no
// adapter deploys it; follow are the wakes a refusal or failure raises.
func (d *DeployRunner) run(ctx context.Context, e supervisorflows.WakeException) (handled bool, follow []supervisorflows.WakeException) {
	// A periodic run reaches here under NoCloneWait; an approved deploy is
	// committed once it runs, so its commit check waits for a mirror that is
	// still being cloned rather than failing on it.
	ctx = hubcloseout.WaitForClone(ctx)
	repo, bead := e.Repo, e.Target
	adapter := ""
	if d.Adapter != nil {
		adapter = d.Adapter(repo, bead)
	}
	if adapter == "" {
		return false, nil
	}
	cardID, _ := e.Facts["card_id"].(string)
	// failAt raises deploy-failed with what is at risk: a deploy that ran
	// and failed, or failed its post-deploy check, puts production at risk
	// (sev1); one refused before it ran only holds up the release (sev2).
	failAt := func(atRisk, why string) []supervisorflows.WakeException {
		return []supervisorflows.WakeException{{
			Kind: WakeDeployFailed, Severity: supervisorflows.WakeEscalate, Repo: repo, Target: bead,
			Summary: fmt.Sprintf("server deploy of %s with adapter %s did not complete: %s", bead, adapter, why),
			Facts: map[string]any{
				"adapter": adapter, "card_id": cardID, "bead": bead,
				supervisorflows.FactAtRisk: []string{atRisk},
			},
			DedupKey: strings.Join([]string{supervisorflows.DeployFlowName, WakeDeployFailed, repo, cardID}, "|"),
		}}
	}
	fail := func(why string) []supervisorflows.WakeException { return failAt(supervisorflows.AtRiskRelease, why) }
	failProd := func(why string) []supervisorflows.WakeException { return failAt(supervisorflows.AtRiskProduction, why) }
	card, decision, err := d.Approvals.Get(ctx, cardID)
	if err != nil {
		return true, fail("reading the approval card: " + err.Error())
	}
	state := hubdeploy.ApprovalNone
	if decision == supervisorflows.DeployApproved && card.DecidedBy == supervisorflows.DeployDecidedByOperator {
		state = hubdeploy.ApprovalApproved
	}
	details, ok := supervisorflows.ParseDeployCardDetails(card.Details)
	if !ok {
		return true, fail("the approval card's details cannot be read")
	}
	rt, err := releaseTrain(ctx, d.Trains, repo)
	if err != nil {
		return true, fail("reading the release train: " + err.Error())
	}
	// held records a hold on the first read: the commit check and the
	// guardrail reads below are skipped under it, so the deploy stays
	// refused with ErrDeployHold even if the hold is lifted before the last
	// read (fail closed: never run a commit nobody verified).
	held := rt.DeployHold
	if !held && d.VerifyCommit != nil {
		// Verify the commit before the reads that decide the deploy: the
		// check may wait on a mirror fetch or clone, and a hold, revocation
		// or label set meanwhile must still stop the command. A held deploy
		// skips it and is refused with ErrDeployHold below.
		if err := d.verifyCommit(ctx, repo, details.Commit); err != nil {
			d.audit(ctx, repo, bead, adapter, cardID, "", "", hubdeploy.Result{}, err)
			return true, fail(err.Error())
		}
	}
	// The tracker and approval-store reads come next, and the hold and the
	// grant are read last, right before the command (as on the deploy
	// route): a hold or a revocation set while the tracker is slow is never
	// missed. A person-approved card needs no blanket check at all.
	var (
		blanketChecked bool
		guardWhy       string
	)
	if !rt.DeployHold && state != hubdeploy.ApprovalApproved && d.DeployAuth != nil {
		if auth, err := d.DeployAuth.GetDeployAuth(ctx, repo); err == nil && auth.ActiveAt(d.now()) {
			// A blanket grant never stands in for a person on a guarded
			// bead, nor for a deploy another bead's rejected or guarded
			// card of the same adapter and commit holds back. A refused
			// grant only drops out: the deploy is then decided exactly as
			// with no grant, so a grant never adds a gate (matching
			// handleDeploy).
			why, err := d.blanketGuardrail(ctx, repo, bead, adapter, details.Commit)
			if err != nil {
				return true, fail("reading deploy cards for the blanket guardrail: " + err.Error())
			}
			blanketChecked, guardWhy = true, why
		}
	}
	if !rt.DeployHold && state != hubdeploy.ApprovalApproved && isBlanketSettled(card, e.Facts) {
		// As on the deploy route, a newer card of the same target, adapter
		// and commit (one a refused POST /deploy opened for a person)
		// governs instead of the settled card: a person's rejection is
		// never overridden by a grant, and a pending or approved one is that
		// person's to decide and the route's to run, so the settled card
		// never deploys the same commit on its own.
		successor, ok, err := d.successor(ctx, repo, cmp.Or(bead, adapter), adapter, details.Commit, cardID)
		if err != nil {
			return true, fail("reading newer deploy cards: " + err.Error())
		}
		if ok {
			err := fmt.Errorf("%w: the card settled under blanket deploy authorization is superseded by deploy card %s (%s)",
				hubdeploy.ErrApprovalRequired, successor.ApprovalID, successor.Status)
			if successor.Status == hubstore.ApprovalRejected {
				err = fmt.Errorf("%w: a person rejected deploy card %s, which supersedes the card settled under blanket deploy authorization",
					hubdeploy.ErrApprovalRequired, successor.ApprovalID)
			}
			d.audit(ctx, repo, bead, adapter, cardID, "", "", hubdeploy.Result{}, err)
			return true, fail(err.Error())
		}
	}
	// Live reads last: the hold, then the grant and the release owner.
	if rt, err = releaseTrain(ctx, d.Trains, repo); err != nil {
		return true, fail("reading the release train: " + err.Error())
	}
	rt.DeployHold = rt.DeployHold || held
	var (
		blanketActive  bool
		blanketGrantID string
		blanketRefused string
		// blanketReleaseHeld: an otherwise active grant is disabled by
		// release_hold.
		blanketReleaseHeld bool
	)
	if d.DeployAuth != nil {
		auth, err := d.DeployAuth.GetDeployAuth(ctx, repo)
		if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
			return true, fail("reading deploy authorization: " + err.Error())
		}
		// Like an admin release owner, a release hold (a person's, or a
		// release run's freeze) keeps the unattended grant from deploying.
		if err == nil && auth.ActiveAt(d.now()) {
			switch {
			case rt.ReleaseHold:
				blanketReleaseHeld = true
			case !releaseOwnerHeld(ctx, d.DeployAuth, repo):
				blanketActive = true
				blanketGrantID = auth.GrantID
			}
		}
	}
	if blanketActive && !rt.DeployHold && state != hubdeploy.ApprovalApproved {
		switch {
		case !blanketChecked:
			// The grant became active after the guardrail reads were
			// skipped: it is not vetted, so it does not apply (fail closed).
			blanketRefused = "was not checked against the guardrail before the grant became active"
			blanketActive = false
		case guardWhy != "":
			blanketRefused = guardWhy
			blanketActive = false
		}
	}
	// withRefusal names why the grant did not apply on an approval refusal.
	withRefusal := func(err error) error {
		if blanketRefused == "" || !errors.Is(err, hubdeploy.ErrApprovalRequired) {
			return err
		}
		return fmt.Errorf("%w (blanket deploy authorization does not apply: the bead %s)", err, blanketRefused)
	}
	if !rt.DeployHold && state != hubdeploy.ApprovalApproved && !blanketActive {
		switch {
		case details.Dangerous:
			// The flow auto-approves a dangerous blast radius when
			// require_approval is false; only a person or an active blanket
			// grant may approve one.
			err := withRefusal(fmt.Errorf("%w: the card's blast radius is dangerous and no person or active blanket grant approved it", hubdeploy.ErrApprovalRequired))
			d.audit(ctx, repo, bead, adapter, cardID, "", "", hubdeploy.Result{}, err)
			return true, fail(err.Error())
		case isBlanketSettled(card, e.Facts):
			why := "is no longer active"
			switch {
			case blanketRefused != "":
				why = "does not apply: the bead " + blanketRefused
			case blanketReleaseHeld:
				why = "does not apply: release_hold is set"
			}
			err := fmt.Errorf("%w: blanket deploy authorization %s", hubdeploy.ErrApprovalRequired, why)
			d.audit(ctx, repo, bead, adapter, cardID, "", "", hubdeploy.Result{}, err)
			return true, fail(err.Error())
		}
	}
	useBlanket := !rt.DeployHold && state != hubdeploy.ApprovalApproved && blanketActive
	decidedBy, grantID := "", ""
	if useBlanket {
		decidedBy = supervisorflows.DeployDecidedByBlanket
		grantID = blanketGrantID
	}
	// details.Files is capped; the blast matches cover every file.
	changed := append(slices.Clone(details.Files), details.Matches...)
	var preflight []hubdeploy.VaultPreflightSpec
	if d.Preflight != nil {
		preflight = d.Preflight(repo)
	}
	res, err := d.Executor.Execute(ctx, hubdeploy.Request{
		Adapter: adapter, HubRepoID: repo, Bead: bead, ChangedFiles: changed,
		DeployHold: rt.DeployHold, Approval: state,
		BlanketAuth: useBlanket, BlanketGrantID: grantID,
		DeploySHA: details.Commit, PreflightVault: preflight,
		RecheckAuth: func(rctx context.Context) (bool, bool, error) {
			freshRT, rerr := releaseTrain(rctx, d.Trains, repo)
			if rerr != nil {
				decidedBy, grantID = "", ""
				return false, false, fmt.Errorf("reading the release train: %w", rerr)
			}
			if freshRT.DeployHold || held {
				decidedBy, grantID = "", ""
				return true, false, nil
			}
			if !useBlanket {
				return false, false, nil
			}
			stillActive := false
			releaseHeld := false
			if d.DeployAuth != nil {
				auth, aerr := d.DeployAuth.GetDeployAuth(rctx, repo)
				if aerr != nil && !errors.Is(aerr, hubstore.ErrNotFound) {
					decidedBy, grantID = "", ""
					return false, false, fmt.Errorf("reading deploy authorization: %w", aerr)
				}
				if aerr == nil && auth.ActiveAt(d.now()) {
					switch {
					case freshRT.ReleaseHold:
						releaseHeld = true
					case !releaseOwnerHeld(rctx, d.DeployAuth, repo):
						stillActive = true
						grantID = auth.GrantID
					}
				}
			}
			if !stillActive {
				decidedBy, grantID = "", ""
				if state != hubdeploy.ApprovalApproved {
					switch {
					case details.Dangerous:
						return false, false, fmt.Errorf("%w: the card's blast radius is dangerous and no person or active blanket grant approved it", hubdeploy.ErrApprovalRequired)
					case isBlanketSettled(card, e.Facts):
						why := "is no longer active"
						if releaseHeld {
							why = "does not apply: release_hold is set"
						}
						return false, false, fmt.Errorf("%w: blanket deploy authorization %s", hubdeploy.ErrApprovalRequired, why)
					}
				}
			}
			return false, stillActive, nil
		},
	})
	err = withRefusal(err)
	d.audit(ctx, repo, bead, adapter, cardID, decidedBy, grantID, res, err)
	if err != nil {
		var wakes []supervisorflows.WakeException
		if deployRefused(err) {
			wakes = fail(err.Error())
		} else {
			wakes = failProd(err.Error())
		}
		var pfErr *hubdeploy.VaultPreflightError
		if errors.As(err, &pfErr) && len(pfErr.Results) > 0 {
			wakes[0].Facts["preflight"] = pfErr.Results
		} else if len(res.Preflight) > 0 {
			wakes[0].Facts["preflight"] = res.Preflight
		}
		return true, wakes
	}
	if d.PostDeploy != nil {
		post, perr := d.PostDeploy.Run(ctx, hubserver.PostDeployRequest{
			Adapter: adapter, HubRepoID: repo, Bead: bead, DeploySHA: details.Commit,
		})
		d.auditPostDeploy(ctx, repo, bead, adapter, post, perr)
		if post.VerifyFailed && d.OnRegression != nil {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), regressionTimeout)
			d.OnRegression(rctx, repo, post.Soak, post.Reason)
			cancel()
		}
		switch {
		case perr != nil:
			return true, failProd("deployed, but the post-deploy bookkeeping failed: " + perr.Error())
		case post.RollbackFailed:
			return true, failProd("deployed, but " + post.Reason + " and the rollback did not leave a verified runtime; deploy_hold and release_hold are set")
		case post.VerifyFailed:
			return true, failProd("deployed, but " + post.Reason + "; the deploy was rolled back and deploy_hold and release_hold are set")
		}
	}
	if d.Beads != nil {
		reason := fmt.Sprintf("deployed by lotan-server adapter %s (%s)", adapter, res.Duration.Round(time.Second))
		bc, err := d.Beads(repo)
		if err == nil {
			err = bc.Close(bead, reason)
		}
		if err != nil {
			return true, fail("deployed, but closing the deploy bead failed: " + err.Error())
		}
	}
	return true, nil
}

// deployRefused reports whether the executor refused a deploy before it ran,
// so production was never touched.
func deployRefused(err error) bool {
	return errors.Is(err, hubdeploy.ErrDeployHold) || errors.Is(err, hubdeploy.ErrApprovalRequired) ||
		errors.Is(err, hubdeploy.ErrUnknownAdapter) || errors.Is(err, hubdeploy.ErrCommitNotOnDefaultBranch) ||
		errors.Is(err, hubdeploy.ErrVaultPreflightFailed)
}

// StagingRequest names one release candidate to deploy to Ring 0b staging.
type StagingRequest struct {
	// Adapter is the trusted staging adapter ([deploy.adapters.<name>]).
	Adapter   string
	HubRepoID string
	// PlanID is the release plan; it identifies the deploy in the token's
	// display name.
	PlanID string
	RCTag  string
	// HeadSHA is the RC commit (LOTAN_DEPLOY_SHA).
	HeadSHA string
	// Approved records that a person approved the plan, satisfying an
	// adapter that requires approval.
	Approved bool
}

// RunStaging deploys a release candidate with the trusted Ring 0b staging
// adapter (the RC sandbox's staging deploy, e.g. lotan-server-staging in a
// dev namespace). It runs the adapter like any deploy: refused while
// deploy_hold is set, and, when the adapter requires approval, unless a
// person approved the release plan, and, with VerifyCommit set, unless
// HeadSHA is on the default branch (checked before the hold is read again).
// The adapter verifies the staged RC itself; a non-zero exit is a failed
// staging. It never opens a production soak or touches the holds. The run,
// or its refusal, is audited as release_plan.staging.exec.
func (d *DeployRunner) RunStaging(ctx context.Context, req StagingRequest) (hubdeploy.Result, error) {
	// The release pipeline's periodic tick reaches here under NoCloneWait;
	// a staging run's commit check waits for a mirror still being cloned
	// rather than failing the qualification on it.
	ctx = hubcloseout.WaitForClone(ctx)
	if d == nil || d.Executor == nil {
		return hubdeploy.Result{}, errors.New("staging: no deploy executor is configured")
	}
	if strings.TrimSpace(req.Adapter) == "" {
		return hubdeploy.Result{}, fmt.Errorf("%w: no staging adapter named", hubdeploy.ErrUnknownAdapter)
	}
	if d.Trains == nil {
		return hubdeploy.Result{}, errors.New("staging: no release train reader is configured")
	}
	rt, err := releaseTrain(ctx, d.Trains, req.HubRepoID)
	if err != nil {
		return hubdeploy.Result{}, fmt.Errorf("staging: reading the release train: %w", err)
	}
	held := rt.DeployHold
	bead := "release-plan:" + req.PlanID
	if !held && d.VerifyCommit != nil {
		// As in run: the commit check may wait on git, so the hold is read
		// again after it, right before the command.
		if err := d.verifyCommit(ctx, req.HubRepoID, req.HeadSHA); err != nil {
			d.auditStaging(ctx, req, bead, hubdeploy.Result{}, err)
			return hubdeploy.Result{}, err
		}
		if rt, err = releaseTrain(ctx, d.Trains, req.HubRepoID); err != nil {
			return hubdeploy.Result{}, fmt.Errorf("staging: reading the release train: %w", err)
		}
		rt.DeployHold = rt.DeployHold || held
	}
	state := hubdeploy.ApprovalNone
	if req.Approved {
		state = hubdeploy.ApprovalApproved
	}
	var preflight []hubdeploy.VaultPreflightSpec
	if d.Preflight != nil {
		preflight = d.Preflight(req.HubRepoID)
	}
	res, err := d.Executor.Execute(ctx, hubdeploy.Request{
		Adapter: req.Adapter, HubRepoID: req.HubRepoID, Bead: bead,
		DeployHold: rt.DeployHold, Approval: state, DeploySHA: req.HeadSHA,
		PreflightVault: preflight,
		RecheckAuth: func(rctx context.Context) (bool, bool, error) {
			freshRT, rerr := releaseTrain(rctx, d.Trains, req.HubRepoID)
			if rerr != nil {
				return false, false, fmt.Errorf("staging: reading the release train: %w", rerr)
			}
			return freshRT.DeployHold || held, false, nil
		},
	})
	d.auditStaging(ctx, req, bead, res, err)
	return res, err
}

// verifyCommit runs d.VerifyCommit on commit; an empty commit is refused as
// not on the default branch.
func (d *DeployRunner) verifyCommit(ctx context.Context, hubRepoID, commit string) error {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return fmt.Errorf("%w: deploy request names no commit", hubdeploy.ErrCommitNotOnDefaultBranch)
	}
	return d.VerifyCommit(ctx, hubRepoID, commit)
}

// auditStaging records one staging run (or its refusal) as
// release_plan.staging.exec.
func (d *DeployRunner) auditStaging(ctx context.Context, req StagingRequest, bead string, res hubdeploy.Result, err error) {
	if d.Audit == nil {
		return
	}
	outcome, reason := hubstore.AuditOK, ""
	switch {
	case errors.Is(err, hubdeploy.ErrDeployHold), errors.Is(err, hubdeploy.ErrApprovalRequired),
		errors.Is(err, hubdeploy.ErrUnknownAdapter), errors.Is(err, hubdeploy.ErrCommitNotOnDefaultBranch),
		errors.Is(err, hubdeploy.ErrVaultPreflightFailed):
		outcome, reason = hubstore.AuditDenied, err.Error()
	case err != nil:
		outcome, reason = hubstore.AuditFailed, err.Error()
	}
	detail, _ := json.Marshal(map[string]any{
		"adapter": req.Adapter, "planId": req.PlanID, "rcTag": req.RCTag, "headSha": req.HeadSHA,
		"exitCode": res.ExitCode, "timedOut": res.TimedOut,
	})
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, _ = d.Audit.AppendAudit(actx, hubstore.AuditEntry{
		At: d.now(), ActorRole: "supervisor", ActorName: DefaultActor, HubRepoID: req.HubRepoID,
		Action: "release_plan.staging.exec", Target: bead, Outcome: outcome, Reason: reason, DetailJSON: string(detail),
	})
}

// auditPostDeploy records the post-deploy verification of a deploy that ran.
func (d *DeployRunner) auditPostDeploy(ctx context.Context, repo, bead, adapter string, post hubserver.PostDeployResult, err error) {
	if d.Audit == nil || !post.Configured {
		return
	}
	outcome, reason := hubstore.AuditOK, ""
	switch {
	case err != nil:
		outcome, reason = hubstore.AuditFailed, err.Error()
	case post.VerifyFailed:
		outcome, reason = hubstore.AuditFailed, post.Reason
	}
	detail, _ := json.Marshal(map[string]any{
		"adapter": adapter, "bead": bead, "soakId": post.Soak.SoakID, "soakStatus": post.Soak.Status,
		"rolledBack": post.RolledBack, "rollbackFailed": post.RollbackFailed,
	})
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, _ = d.Audit.AppendAudit(actx, hubstore.AuditEntry{
		At: d.now(), ActorRole: "supervisor", ActorName: DefaultActor, HubRepoID: repo, Action: "deploy.verify",
		Target: bead, Outcome: outcome, Reason: reason, DetailJSON: string(detail),
	})
}

// releaseOwnerHeld reports whether an admin holds hubRepoID's release
// ownership, read through r. A blanket deploy authorization is unattended
// automation, so like a supervisor's deploy it never runs while an admin owns
// the release. An r that cannot read release owners (including nil) or an
// unreadable owner record counts as held (fail closed).
func releaseOwnerHeld(ctx context.Context, r any, hubRepoID string) bool {
	owners, ok := r.(ReleaseOwnerReader)
	if !ok {
		return true
	}
	owner, err := owners.GetReleaseOwner(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return false
	case err != nil:
		return true
	}
	return owner.OwnerRole == hubserver.RoleAdmin
}

// deployLabelReader is the tracker surface the blanket guardrail reads a
// deploy bead's labels through; *doltbeads.Client implements it.
type deployLabelReader interface {
	Show(id string) (beads.Record, error)
}

// blanketGuardrail names why a blanket grant may not stand in for a person's
// approval of bead's deploy with adapter at commit in hubRepoID, through the
// deploy route's own check (hubserver.BlanketDeployRefusal): the bead must be
// an open, unblocked, deploy-labelled bead free of needs-spec, needs-human
// and never_unattended tokens, and no other bead's rejected or guarded deploy
// card may hold the same adapter and commit. Labels, a bead or the
// repository's never_unattended tokens that cannot be read refuse the grant
// (fail closed). "" means the grant may apply; err is set only when the
// approval store cannot be listed.
func (d *DeployRunner) blanketGuardrail(ctx context.Context, hubRepoID, bead, adapter, commit string) (string, error) {
	return blanketGuard{Approvals: d.approvalStore(), Beads: d.Beads, NeverUnattended: d.NeverUnattended}.
		refusal(ctx, hubRepoID, bead, adapter, commit)
}

func (d *DeployRunner) approvalStore() ApprovalStore {
	if d.Approvals == nil {
		return nil
	}
	return d.Approvals.Store
}

// blanketGuard is the label, bead-binding and cross-card check a blanket
// deploy grant must pass on the server-hosted deploy path (DeployRunner and,
// through Approvals.BlanketGuard, the deploy flow's settle).
type blanketGuard struct {
	Approvals       ApprovalStore
	Beads           func(hubRepoID string) (DeployBeads, error)
	NeverUnattended func(hubRepoID string) ([]string, error)
}

func (g blanketGuard) refusal(ctx context.Context, hubRepoID, bead, adapter, commit string) (string, error) {
	const unreadable = "has labels that cannot be read"
	if g.Beads == nil || g.Approvals == nil || bead == "" {
		return unreadable, nil
	}
	bc, err := g.Beads(hubRepoID)
	if err != nil {
		return unreadable, nil
	}
	lr, ok := bc.(deployLabelReader)
	if !ok {
		return unreadable, nil
	}
	var never []string
	if g.NeverUnattended != nil {
		if never, err = g.NeverUnattended(hubRepoID); err != nil {
			return "has never_unattended guardrails that cannot be resolved", nil
		}
	}
	return hubserver.BlanketDeployRefusal(ctx, g.Approvals, hubRepoID, bead, adapter, commit, lr.Show,
		func(rec beads.Record) string { return supervisorflows.UnattendedLabelGuardrail(rec.Labels, never) })
}

// NewBlanketGuard returns the check the deploy flow runs before it settles a
// card under a blanket grant (Approvals.BlanketGuard): the same check the
// DeployRunner and the deploy route run before they deploy under one.
// adapter names the bead's hosted deploy adapter ("" matches every card).
func NewBlanketGuard(approvals ApprovalStore, beadsFor func(hubRepoID string) (DeployBeads, error),
	never func(hubRepoID string) ([]string, error), adapter func(hubRepoID, bead string) string,
) func(ctx context.Context, hubRepoID, bead, commit string) (string, error) {
	g := blanketGuard{Approvals: approvals, Beads: beadsFor, NeverUnattended: never}
	return func(ctx context.Context, hubRepoID, bead, commit string) (string, error) {
		a := ""
		if adapter != nil {
			a = adapter(hubRepoID, bead)
		}
		return g.refusal(ctx, hubRepoID, bead, a, commit)
	}
}

// successor returns the newer deploy card that supersedes flow card cardID,
// settled under a blanket grant (hubserver.DeploySuccessor). ok=false means
// the settled card still governs.
func (d *DeployRunner) successor(ctx context.Context, repo, target, adapter, commit, cardID string) (hubstore.Approval, bool, error) {
	row, _, found, err := d.Approvals.active(ctx, cardID)
	if err != nil || !found {
		return hubstore.Approval{}, false, err
	}
	return hubserver.DeploySuccessor(ctx, d.Approvals.Store, repo, target, adapter, commit, row)
}

func isBlanketSettled(card supervisorflows.DeployCard, facts map[string]any) bool {
	if supervisorflows.IsBlanketApprovalNote(card.Note) {
		return true
	}
	if att, ok := facts["approval_attestation"].(map[string]any); ok {
		if by, _ := att["decided_by"].(string); by == supervisorflows.DeployDecidedByBlanket {
			return true
		}
	}
	return false
}

func (d *DeployRunner) audit(ctx context.Context, repo, bead, adapter, cardID, decidedBy, grantID string, res hubdeploy.Result, err error) {
	if d.Audit == nil {
		return
	}
	outcome, reason := hubstore.AuditOK, ""
	switch {
	case errors.Is(err, hubdeploy.ErrDeployHold), errors.Is(err, hubdeploy.ErrApprovalRequired),
		errors.Is(err, hubdeploy.ErrUnknownAdapter), errors.Is(err, hubdeploy.ErrCommitNotOnDefaultBranch),
		errors.Is(err, hubdeploy.ErrVaultPreflightFailed):
		outcome, reason = hubstore.AuditDenied, err.Error()
	case err != nil:
		outcome, reason = hubstore.AuditFailed, err.Error()
	}
	detailMap := map[string]any{
		"adapter": adapter, "bead": bead, "approvalId": cardID, "exitCode": res.ExitCode,
		"dangerous": res.BlastRadius.Dangerous, "timedOut": res.TimedOut,
	}
	if decidedBy != "" {
		detailMap["decidedBy"] = decidedBy
	}
	if grantID != "" {
		detailMap["grantId"] = grantID
	}
	if len(res.Preflight) > 0 {
		detailMap["preflight"] = res.Preflight
	}
	detail, _ := json.Marshal(detailMap)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, _ = d.Audit.AppendAudit(actx, hubstore.AuditEntry{
		At: d.now(), ActorRole: "supervisor", ActorName: DefaultActor, HubRepoID: repo, Action: "deploy.exec",
		Target: bead, Outcome: outcome, Reason: reason, DetailJSON: string(detail),
	})
}
