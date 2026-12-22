package hubsupervisor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/webview"
)

const (
	// hubClientPrefix identifies a synthetic hub-dispatched target for
	// HubActionRelay.DrainAdd ("hub:<hub_repo_id>").
	hubClientPrefix = "hub:"
	// defaultPaneDigestTimeout bounds one PaneDigest relay call.
	defaultPaneDigestTimeout = 5 * time.Second
)

var heldDrainLabels = []string{"needs-spec", "needs-human"}

// HubDrainStore is the part of hubstore.Store used by HubActionRelay.
type HubDrainStore interface {
	RepoStore
	PutDrain(ctx context.Context, d hubstore.Drain) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ HubDrainStore = hubstore.Store(nil)

// ClientRegistry is the subset of *hubserver.Registry used by HubActionRelay
// and ServerUnblockSource.
type ClientRegistry interface {
	List() *hubpb.ClientList
	State(clientID string) (*hubpb.RepoState, error)
	Dispatched(clientID string) (hubRepoID, host string, caps *hubpb.WorkerCapabilities, err error)
}

var _ ClientRegistry = (*hubserver.Registry)(nil)

// HubActionRelay is the server-side supervisorflows.ActionRelay. It routes
// DrainAdd for hub-dispatched repositories ("hub:<id>" or clients registered
// in worker/dispatched mode) directly into hub_drains — enforcing needs-spec,
// needs-human, and never_unattended guardrails, recording hub_action_audit,
// and waking hubdispatch — while relaying standalone clients and all
// ClearExhausted / KillPane actions over Relay.
type HubActionRelay struct {
	Relay             supervisorflows.ActionRelay
	Store             HubDrainStore
	Registry          ClientRegistry
	Trackers          func(repo hubstore.Repo) (beads.Client, error)
	Wake              DispatcherWaker
	Guardrails        config.Guardrails
	GuardrailsForRepo func(repo hubstore.Repo) config.Guardrails
	// BudgetStore, when set, holds ClearExhausted and KillPane to the
	// rolling 24h hub_supervisor_budgets caps they share with the governed
	// HTTP routes (per run, scoped to the client's hub repository or
	// "client:<id>"); nil leaves them uncapped.
	BudgetStore SupervisorBudgetStore
	// Budgets are the caps BudgetStore enforces; nil means
	// hubserver.DefaultBudgets.
	Budgets *hubserver.Budgets
	Actor   string
	Now     func() time.Time
}

// SupervisorBudgetStore is the part of hubstore.Store HubActionRelay spends
// supervisor budgets through.
type SupervisorBudgetStore interface {
	RecordSupervisorBudget(ctx context.Context, e hubstore.BudgetEntry) (hubstore.BudgetEntry, error)
	CountSupervisorBudgetSince(ctx context.Context, scopeKey, action, targetKey string, since time.Time) (int, error)
}

var _ SupervisorBudgetStore = hubstore.Store(nil)

var _ supervisorflows.ActionRelay = (*HubActionRelay)(nil)

func (r *HubActionRelay) actor() string {
	if r.Actor != "" {
		return r.Actor
	}
	return DefaultActor
}

func (r *HubActionRelay) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ClearExhausted implements supervisorflows.ActionRelay, within the shared
// clear_exhausted budget.
func (r *HubActionRelay) ClearExhausted(ctx context.Context, clientID, runID, reason string) error {
	if r.Relay == nil {
		return errors.New("hubsupervisor: action relay is not configured")
	}
	return r.withinBudget(ctx, hubstore.BudgetActionClearExhausted, clientID, runID, func() error {
		return r.Relay.ClearExhausted(ctx, clientID, runID, reason)
	})
}

// KillPane implements supervisorflows.ActionRelay, within the shared
// kill_pane budget.
func (r *HubActionRelay) KillPane(ctx context.Context, clientID, runID, paneID, reason string) error {
	if r.Relay == nil {
		return errors.New("hubsupervisor: action relay is not configured")
	}
	return r.withinBudget(ctx, hubstore.BudgetActionKillPane, clientID, runID, func() error {
		return r.Relay.KillPane(ctx, clientID, runID, paneID, reason)
	})
}

// withinBudget runs act unless the rolling 24h budget of action for runID
// is spent (supervisorflows.ErrRelayRefused), and spends one unit after act
// succeeds. Without a BudgetStore it just runs act.
func (r *HubActionRelay) withinBudget(ctx context.Context, action, clientID, runID string, act func() error) error {
	if r.BudgetStore == nil {
		return act()
	}
	var hubRepoID string
	if r.Registry != nil {
		hubRepoID, _, _, _ = r.Registry.Dispatched(clientID)
	}
	scope, repoID := hubserver.BudgetScope(hubRepoID, clientID)
	budgets := hubserver.DefaultBudgets()
	if r.Budgets != nil {
		budgets = *r.Budgets
	}
	limit := budgets.Limit(action)
	now := r.now().UTC()
	used, err := r.BudgetStore.CountSupervisorBudgetSince(ctx, scope, action, runID, now.Add(-hubserver.BudgetWindow))
	if err != nil {
		return fmt.Errorf("hubsupervisor: read the %s budget: %w", action, err)
	}
	if used >= limit {
		return fmt.Errorf("%w: budget-exceeded: the %s budget for run %s is spent (%d of %d in the last 24h)",
			supervisorflows.ErrRelayRefused, action, supervisorflows.Scrub(runID, 64), used, limit)
	}
	if err := act(); err != nil {
		return err
	}
	_, err = r.BudgetStore.RecordSupervisorBudget(context.WithoutCancel(ctx), hubstore.BudgetEntry{
		ScopeKey: scope, HubRepoID: repoID, Action: action, TargetKey: runID,
		ActorRole: hubstore.RoleSupervisor, ActorName: r.actor(), CreatedAt: now,
	})
	if err != nil {
		slog.Default().Warn("supervisor budget entry not recorded", "action", action, "run", runID, "err", err)
	}
	return nil
}

// DrainAdd implements supervisorflows.ActionRelay.
func (r *HubActionRelay) DrainAdd(ctx context.Context, clientID, beadID, reason string) error {
	hubRepoID, isHub := r.hubRepoFor(clientID)
	if !isHub {
		if r.Relay == nil {
			return errors.New("hubsupervisor: action relay is not configured")
		}
		return r.Relay.DrainAdd(ctx, clientID, beadID, reason)
	}
	return r.admitHubDrain(ctx, hubRepoID, beadID, reason)
}

func (r *HubActionRelay) hubRepoFor(clientID string) (string, bool) {
	if id, ok := strings.CutPrefix(clientID, hubClientPrefix); ok && id != "" {
		return id, true
	}
	if r.Registry != nil && clientID != "" {
		if id, _, _, err := r.Registry.Dispatched(clientID); err == nil && id != "" {
			return id, true
		}
	}
	return "", false
}

func (r *HubActionRelay) admitHubDrain(ctx context.Context, hubRepoID, beadID, reason string) error {
	reason = redact.Secrets(reason)
	if !beads.ValidID(beadID) {
		return fmt.Errorf("%w: %q is not a valid bead id", supervisorflows.ErrRelayRefused, supervisorflows.Scrub(beadID, 64))
	}
	if r.Store == nil || r.Trackers == nil {
		return errors.New("hubsupervisor: hub drain admission requires store and trackers")
	}
	repo, err := resolveRepo(ctx, r.Store, hubRepoID)
	if err != nil {
		return fmt.Errorf("hubsupervisor: drain add: %w", err)
	}
	cli, err := r.Trackers(repo)
	if err != nil {
		return fmt.Errorf("hubsupervisor: drain add: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	rec, err := cli.Show(beadID)
	if err != nil {
		return fmt.Errorf("hubsupervisor: drain add: reading bead %s: %w", beadID, err)
	}
	for _, label := range heldDrainLabels {
		if slices.Contains(rec.Labels, label) {
			msg := fmt.Sprintf("bead %s carries %s", beadID, label)
			r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditDenied, msg, reason)
			return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, msg)
		}
	}
	var repoGuard config.Guardrails
	if r.GuardrailsForRepo != nil {
		repoGuard = r.GuardrailsForRepo(repo)
	}
	never := neverUnattendedTokens(r.Guardrails.NeverUnattended, repoGuard.NeverUnattended)
	if carriesToken(rec.Labels, never) {
		msg := fmt.Sprintf("bead %s matches never_unattended guardrail", beadID)
		r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditDenied, msg, reason)
		return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, msg)
	}

	kind := string(drains.KindBead)
	if strings.EqualFold(rec.IssueType, "epic") {
		kind = string(drains.KindEpic)
	}
	err = r.Store.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repo.HubRepoID,
		BeadID:    beadID,
		Kind:      kind,
		Note:      reason,
		SetBy:     r.actor(),
		SetAt:     r.now().UTC(),
	})
	if err != nil {
		r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditFailed, err.Error(), reason)
		return fmt.Errorf("hubsupervisor: drain add %s: %w", beadID, err)
	}
	r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditOK, "", reason)
	if r.Wake != nil {
		r.Wake.Wake()
	}
	return nil
}

func (r *HubActionRelay) auditDrain(ctx context.Context, hubRepoID, beadID, outcome, errReason, note string) {
	if r.Store == nil {
		return
	}
	detail, _ := json.Marshal(map[string]string{"note": note})
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, _ = r.Store.AppendAudit(actx, hubstore.AuditEntry{
		At:         r.now().UTC(),
		ActorRole:  hubstore.RoleSupervisor,
		ActorName:  r.actor(),
		HubRepoID:  hubRepoID,
		Action:     "drain.add",
		Target:     beadID,
		Outcome:    outcome,
		Reason:     errReason,
		DetailJSON: string(detail),
	})
}

// HubUnblockStore is the part of hubstore.Store used by ServerUnblockSource.
type HubUnblockStore interface {
	RepoStore
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
}

var _ HubUnblockStore = hubstore.Store(nil)

// ServerUnblockSource implements supervisorflows.UnblockSource on lotan-server:
// it reads live clients from Registry, queries Request_PaneDigest over Caller
// (ignoring ErrRelayUnsupported once-logged), computes per-repo blocked drained
// beads and wedged epic drains once per hub_repo_id from hub_drains + doltbeads
// under ClientID = "hub:<hub_repo_id>", and delegates ResetBranch to
// RelayUnblockSource. Standalone clients report their own wedged drains from
// their pushed BoardView; dispatched (worker-mode) clients' local drains are
// ignored so the hub-managed drains wake exactly once.
type ServerUnblockSource struct {
	Store             HubUnblockStore
	Registry          ClientRegistry
	Caller            Caller
	Relay             ServiceRelay
	Trackers          func(repo hubstore.Repo) (beads.Client, error)
	Guardrails        config.Guardrails
	GuardrailsForRepo func(repo hubstore.Repo) config.Guardrails
	PaneTimeout       time.Duration
	Log               *slog.Logger

	warnMu sync.Mutex
	warned map[string]bool
}

var _ supervisorflows.UnblockSource = (*ServerUnblockSource)(nil)

func (s *ServerUnblockSource) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *ServerUnblockSource) warnOnce(key, msg string, args ...any) {
	s.warnMu.Lock()
	if s.warned == nil {
		s.warned = map[string]bool{}
	}
	if s.warned[key] {
		s.warnMu.Unlock()
		return
	}
	s.warned[key] = true
	s.warnMu.Unlock()
	s.log().Warn(msg, args...)
}

// Clients implements supervisorflows.UnblockSource. A repository that cannot
// be read is named in a *supervisorflows.UnblockListError returned alongside
// the clients that were read ("" when the repositories could not be listed).
func (s *ServerUnblockSource) Clients(ctx context.Context) ([]supervisorflows.UnblockClient, error) {
	var (
		out      []supervisorflows.UnblockClient
		failures []error
		failed   []string
	)
	if s.Registry != nil {
		if list := s.Registry.List(); list != nil {
			for _, ci := range list.GetClients() {
				if ci.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || ci.GetClientId() == "" {
					continue
				}
				c, err := s.liveClient(ctx, ci)
				// A client naming no repository has no level escalation to keep.
				if err != nil && c.Repo != "" {
					failures = append(failures, fmt.Errorf("client %s: %w", c.ClientID, err))
					failed = append(failed, c.Repo)
				}
				out = append(out, c)
			}
		}
	}
	if s.Store != nil && s.Trackers != nil {
		repos, err := s.Store.ListRepos(ctx)
		if err != nil {
			if len(out) == 0 {
				return nil, fmt.Errorf("unblock: listing repos: %w", err)
			}
			s.log().Warn("unblock: listing repos failed", "err", err)
			failures = append(failures, fmt.Errorf("listing repos: %w", err))
			failed = append(failed, "")
		} else {
			for _, repo := range repos {
				blocked, wedged, err := s.repoDrains(ctx, repo)
				if err != nil {
					s.log().Warn("unblock: reading hub drains failed", "repo", repo.HubRepoID, "err", err)
					failures = append(failures, fmt.Errorf("%s: %w", repo.HubRepoID, err))
					failed = append(failed, repo.HubRepoID)
				}
				if len(blocked) > 0 || len(wedged) > 0 {
					out = append(out, supervisorflows.UnblockClient{
						ClientID:    hubClientPrefix + repo.HubRepoID,
						Repo:        repo.HubRepoID,
						Blocked:     blocked,
						WedgedEpics: wedged,
					})
				}
			}
		}
	}
	if len(failures) > 0 {
		return out, &supervisorflows.UnblockListError{Repos: failed, Err: errors.Join(failures...)}
	}
	return out, nil
}

// liveClient reads one live client; an error means its board could not be
// read, so the returned client carries only its panes.
func (s *ServerUnblockSource) liveClient(ctx context.Context, ci *hubpb.ClientInfo) (supervisorflows.UnblockClient, error) {
	clientID := ci.GetClientId()
	repoRef := ci.GetRepoName()
	dispatched := false
	if hubRepoID, _, _, err := s.Registry.Dispatched(clientID); err == nil && hubRepoID != "" {
		repoRef = hubRepoID
		dispatched = true
	} else if s.Store != nil && repoRef != "" {
		if repo, err := resolveRepo(ctx, s.Store, repoRef); err == nil {
			repoRef = repo.HubRepoID
		}
	}
	c := supervisorflows.UnblockClient{ClientID: clientID, Repo: repoRef}
	state, stateErr := s.Registry.State(clientID)
	if stateErr == nil && state == nil {
		stateErr = errors.New("no state")
	}
	if stateErr == nil {
		board := state.GetBoard()
		for _, r := range board.GetFleet().GetAttention() {
			if r.GetKind() != webview.KindExhausted {
				continue
			}
			c.Exhausted = append(c.Exhausted, supervisorflows.UnblockExhaustion{
				RunID:  r.GetRun(),
				Bead:   r.GetBead(),
				Reason: r.GetReason(),
			})
		}
		if !dispatched {
			for _, d := range board.GetDrains() {
				if d.GetDone() {
					continue
				}
				if d.GetWedged() && d.GetId() != "" {
					c.WedgedEpics = append(c.WedgedEpics, supervisorflows.UnblockWedgedEpic{
						Epic:       d.GetId(),
						Reason:     d.GetWedgedReason(),
						Blocked:    slices.Clone(d.GetBlocked()),
						NeedsHuman: slices.Clone(d.GetNeedsHuman()),
					})
				}
				if len(d.GetOutside()) == 0 {
					continue
				}
				bead := d.GetId()
				if len(d.GetBlocked()) > 0 {
					bead = d.GetBlocked()[0]
				}
				for _, b := range d.GetOutside() {
					c.Blocked = append(c.Blocked, supervisorflows.UnblockBlocked{
						Bead:        bead,
						Blocker:     b.GetId(),
						BlockerOpen: b.GetStatus() != beads.StatusClosed,
					})
				}
			}
		}
	}
	c.Panes = s.clientPanes(ctx, clientID)
	return c, stateErr
}

func (s *ServerUnblockSource) clientPanes(ctx context.Context, clientID string) []supervisorflows.UnblockPane {
	if s.Caller == nil {
		return nil
	}
	timeout := s.PaneTimeout
	if timeout <= 0 {
		timeout = defaultPaneDigestTimeout
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := s.Caller.Call(dctx, clientID, &hubpb.Request{
		Kind: &hubpb.Request_PaneDigest{PaneDigest: &hubpb.PaneDigestRequest{}},
	})
	if err != nil {
		rerr := relayErr(err)
		if errors.Is(rerr, supervisorflows.ErrRelayUnsupported) {
			s.warnOnce("pane-unsupported:"+clientID,
				"unblock: client does not support pane digests; skipping its stall checks",
				"client_id", clientID)
		} else {
			s.log().Debug("unblock: pane digests unavailable", "client_id", clientID, "err", rerr)
		}
		return nil
	}
	pd := reply.GetPaneDigest()
	if pd == nil {
		return nil
	}
	panes := make([]supervisorflows.UnblockPane, 0, len(pd.GetPanes()))
	for _, p := range pd.GetPanes() {
		if p.GetPaneId() == "" {
			continue
		}
		panes = append(panes, supervisorflows.UnblockPane{
			RunID:           p.GetRunId(),
			PaneID:          p.GetPaneId(),
			ScreenSHA256:    validSHA256Hex(p.GetSha256()),
			PendingQuestion: p.GetPendingQuestion(),
		})
	}
	return panes
}

func validSHA256Hex(d string) string {
	if len(d) != 64 || d != strings.ToLower(d) {
		return ""
	}
	if _, err := hex.DecodeString(d); err != nil {
		return ""
	}
	return d
}

// repoDrains reads one hub repository's drains: the epic drains that are
// wedged (measured with drainstatus.Measure, exactly as GET .../drains does)
// and the drained beads held back by an unfinished blocker outside their
// drain. A failure of one read still returns the other list, joined with the
// error.
func (s *ServerUnblockSource) repoDrains(ctx context.Context, repo hubstore.Repo) ([]supervisorflows.UnblockBlocked, []supervisorflows.UnblockWedgedEpic, error) {
	drainRows, err := s.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil || len(drainRows) == 0 {
		return nil, nil, err
	}
	cli, err := s.Trackers(repo)
	if err != nil {
		return nil, nil, err
	}
	wedged, werr := hubWedgedEpics(drainRows, cli)
	blocked, berr := s.repoBlocked(repo, drainRows, cli)
	return blocked, wedged, errors.Join(werr, berr)
}

// hubWedgedEpics measures drainRows and returns every wedged epic drain.
func hubWedgedEpics(drainRows []hubstore.Drain, cli beads.Client) ([]supervisorflows.UnblockWedgedEpic, error) {
	entries := make([]drains.Entry, 0, len(drainRows))
	for _, d := range drainRows {
		entries = append(entries, drains.Entry{
			ID: d.BeadID, Kind: drains.Kind(d.Kind), MaxPriority: d.MaxPriority,
			Note: d.Note, Allowed: d.Allowed, Closeout: d.Closeout,
		})
	}
	report, err := drainstatus.Measure(entries, "hub", cli)
	if err != nil {
		return nil, fmt.Errorf("measuring drains: %w", err)
	}
	var out []supervisorflows.UnblockWedgedEpic
	for _, e := range report.Entries {
		if !e.Wedged {
			continue
		}
		out = append(out, supervisorflows.UnblockWedgedEpic{
			Epic:       e.ID,
			Reason:     e.WedgedReason,
			Blocked:    slices.Clone(e.Blocked),
			NeedsHuman: slices.Clone(e.NeedsHuman),
		})
	}
	return out, nil
}

func (s *ServerUnblockSource) repoBlocked(repo hubstore.Repo, drainRows []hubstore.Drain, cli beads.Client) ([]supervisorflows.UnblockBlocked, error) {
	unfinished, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("listing unfinished beads: %w", err)
	}
	byID := make(map[string]beads.Record, len(unfinished))
	for _, r := range unfinished {
		byID[r.ID] = r
	}
	edges := beads.BlockingEdges(unfinished)
	children := beads.IndexChildren(unfinished)

	admitted := make(map[string]bool, len(drainRows))
	for _, d := range drainRows {
		admitted[d.BeadID] = true
		if d.Kind != string(drains.KindBead) {
			for _, sub := range children.Subtree(d.BeadID) {
				admitted[sub.ID] = true
			}
		}
	}

	var repoGuard config.Guardrails
	if s.GuardrailsForRepo != nil {
		repoGuard = s.GuardrailsForRepo(repo)
	}
	never := neverUnattendedTokens(s.Guardrails.NeverUnattended, repoGuard.NeverUnattended)

	var out []supervisorflows.UnblockBlocked
	for _, d := range drainRows {
		scope := []string{d.BeadID}
		if d.Kind != string(drains.KindBead) {
			for _, sub := range children.Subtree(d.BeadID) {
				scope = append(scope, sub.ID)
			}
		}
		inside := make(map[string]bool, len(scope))
		for _, id := range scope {
			inside[id] = true
		}
		for _, bead := range scope {
			if _, ok := byID[bead]; !ok {
				continue
			}
			for _, blocker := range edges[bead] {
				if inside[blocker] {
					continue
				}
				rec, known := byID[blocker]
				out = append(out, supervisorflows.UnblockBlocked{
					Bead:                   bead,
					Blocker:                blocker,
					BlockerOpen:            known && rec.Status != beads.StatusClosed,
					BlockerAdmitted:        admitted[blocker],
					BlockerLabels:          slices.Clone(rec.Labels),
					BlockerNeverUnattended: carriesToken(rec.Labels, never),
				})
			}
		}
	}
	return out, nil
}

// ResetBranch implements supervisorflows.UnblockSource by delegating to
// RelayUnblockSource.
func (s *ServerUnblockSource) ResetBranch(ctx context.Context, c supervisorflows.UnblockClient, branch, reason string) error {
	return RelayUnblockSource{Relay: s.Relay, Repos: s.Store}.ResetBranch(ctx, c, branch, reason)
}
