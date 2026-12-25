package hubsupervisor

import (
	"context"
	"encoding/hex"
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
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/webview"
)

const (
	// hubClientPrefix identifies a synthetic hub-dispatched target for
	// HubActionRelay.DrainAdd ("hub:<hub_repo_id>").
	hubClientPrefix = "hub:"
	// defaultPaneDigestTimeout bounds one PaneDigest relay call.
	defaultPaneDigestTimeout = 5 * time.Second
	// UnblockSuppressFlowName is the hub_flow_state flow_name storing
	// operator-removed drain suppressions keyed by hub_repo_id.
	UnblockSuppressFlowName      = "unblock-suppress"
	unblockSuppressSchemaVersion = 1
)

// UnblockSuppression records that a RoleAdmin explicitly removed a drain so
// automatic unblock admission (HubActionRelay.admitHubDrain) will not re-admit
// it until the bead closes or a RoleAdmin explicitly re-drains it.
type UnblockSuppression struct {
	RemovedBy string    `json:"removed_by"`
	RemovedAt time.Time `json:"removed_at"`
}

// LoadUnblockSuppressions reads the operator-removal suppression map for
// hubRepoID from hub_flow_state. An absent row returns an empty map and nil.
func LoadUnblockSuppressions(ctx context.Context, store FlowStateStore, hubRepoID string) (map[string]UnblockSuppression, error) {
	if store == nil || strings.TrimSpace(hubRepoID) == "" {
		return map[string]UnblockSuppression{}, nil
	}
	fs, err := store.GetFlowState(ctx, UnblockSuppressFlowName, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return map[string]UnblockSuppression{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]UnblockSuppression{}
	if strings.TrimSpace(fs.StateJSON) == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(fs.StateJSON), &out); err != nil {
		return nil, fmt.Errorf("hubsupervisor: decode unblock-suppress state for %s: %w", hubRepoID, err)
	}
	return out, nil
}

// RecordUnblockSuppression records that removedBy explicitly removed beadID
// from hubRepoID's drains so automatic unblock admission refuses to re-admit it.
func RecordUnblockSuppression(ctx context.Context, store FlowStateStore, hubRepoID, beadID, removedBy string, now time.Time) error {
	if store == nil || strings.TrimSpace(hubRepoID) == "" || strings.TrimSpace(beadID) == "" {
		return nil
	}
	m, err := LoadUnblockSuppressions(ctx, store, hubRepoID)
	if err != nil {
		return err
	}
	m[beadID] = UnblockSuppression{
		RemovedBy: supervisorflows.Scrub(removedBy, 128),
		RemovedAt: now.UTC(),
	}
	return saveUnblockSuppressions(ctx, store, hubRepoID, m, now.UTC())
}

// ClearUnblockSuppression removes beadID from hubRepoID's operator-removal
// suppression memory (e.g. when a RoleAdmin explicitly re-drains it).
func ClearUnblockSuppression(ctx context.Context, store FlowStateStore, hubRepoID, beadID string, now time.Time) error {
	if store == nil || strings.TrimSpace(hubRepoID) == "" || strings.TrimSpace(beadID) == "" {
		return nil
	}
	m, err := LoadUnblockSuppressions(ctx, store, hubRepoID)
	if err != nil {
		return err
	}
	if _, ok := m[beadID]; !ok {
		return nil
	}
	delete(m, beadID)
	return saveUnblockSuppressions(ctx, store, hubRepoID, m, now.UTC())
}

func saveUnblockSuppressions(ctx context.Context, store FlowStateStore, hubRepoID string, m map[string]UnblockSuppression, now time.Time) error {
	if len(m) == 0 {
		return store.DeleteFlowState(ctx, UnblockSuppressFlowName, hubRepoID)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("hubsupervisor: encode unblock-suppress state for %s: %w", hubRepoID, err)
	}
	return store.PutFlowState(ctx, hubstore.FlowState{
		FlowName:      UnblockSuppressFlowName,
		StateKey:      hubRepoID,
		SchemaVersion: unblockSuppressSchemaVersion,
		StateJSON:     string(raw),
		UpdatedAt:     now.UTC(),
	})
}

// heldDrainLabels keep a bead out of an automatic hub drain admission. The
// consent label no-auto (selection.ConsentLabels) is among them: draining a
// bead counts as consent to work it, which only a person may give. They are
// matched as label tokens (selection.LabelTokens), as the scheduler and the
// unblock flow match them, so "No-Auto" or "consent:no-auto" hold a bead too.
var heldDrainLabels = []string{"needs-spec", "needs-human", "no-auto"}

// heldDrainLabel returns the first label whose tokens include a held drain
// label or a consent label, or else the first label carrying a control
// character (selection.ControlBearingLabels), which hubclient.Actions.DrainAdd
// refuses too.
func heldDrainLabel(labels []string) (string, bool) {
	for _, l := range labels {
		for tok := range selection.LabelTokens(l) {
			if _, consent := selection.ConsentLabels[tok]; consent || slices.Contains(heldDrainLabels, tok) {
				return l, true
			}
		}
	}
	if bad := selection.ControlBearingLabels(labels); len(bad) > 0 {
		return bad[0], true
	}
	return "", false
}

// HubDrainStore is the part of hubstore.Store used by HubActionRelay.
type HubDrainStore interface {
	RepoStore
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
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
	Relay supervisorflows.ActionRelay
	Store HubDrainStore
	// FlowState, when set, reads and prunes operator-removal suppression memory
	// (hub_flow_state "unblock-suppress"). When nil, HubActionRelay uses Store
	// if it implements FlowStateStore.
	FlowState         FlowStateStore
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

func (r *HubActionRelay) flowState() FlowStateStore {
	if r.FlowState != nil {
		return r.FlowState
	}
	if fs, ok := r.Store.(FlowStateStore); ok {
		return fs
	}
	return nil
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
	if label, held := heldDrainLabel(rec.Labels); held {
		msg := fmt.Sprintf("bead %s carries %s", beadID, supervisorflows.Scrub(label, 64))
		r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditDenied, msg, reason)
		return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, msg)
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

	if fs := r.flowState(); fs != nil {
		suppressed, err := LoadUnblockSuppressions(ctx, fs, repo.HubRepoID)
		if err != nil {
			r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditFailed, err.Error(), reason)
			return fmt.Errorf("hubsupervisor: drain add %s: reading operator suppressions: %w", beadID, err)
		}
		if len(suppressed) > 0 {
			pruned := false
			for id := range suppressed {
				if id == beadID {
					if strings.EqualFold(rec.Status, beads.StatusClosed) {
						delete(suppressed, id)
						pruned = true
					}
					continue
				}
				if other, serr := cli.Show(id); serr == nil && strings.EqualFold(other.Status, beads.StatusClosed) {
					delete(suppressed, id)
					pruned = true
				}
			}
			if pruned {
				_ = saveUnblockSuppressions(ctx, fs, repo.HubRepoID, suppressed, r.now().UTC())
			}
			if entry, ok := suppressed[beadID]; ok {
				msg := fmt.Sprintf("operator-suppressed: bead %s was removed by %s", beadID, supervisorflows.Scrub(entry.RemovedBy, 64))
				r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditDenied, msg, reason)
				return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, msg)
			}
		}
	}

	kind := string(drains.KindBead)
	if strings.EqualFold(rec.IssueType, "epic") {
		kind = string(drains.KindEpic)
	}
	existing, err := r.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil {
		r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditFailed, err.Error(), reason)
		return fmt.Errorf("hubsupervisor: drain add %s: %w", beadID, err)
	}
	for _, d := range existing {
		if d.BeadID == beadID && d.HoldCloseout {
			msg := fmt.Sprintf("operator-suppressed: bead %s is currently a held drain", beadID)
			r.auditDrain(ctx, repo.HubRepoID, beadID, hubstore.AuditDenied, msg, reason)
			return fmt.Errorf("%w: %s", supervisorflows.ErrRelayRefused, msg)
		}
	}
	err = r.Store.PutDrain(ctx, hubstore.Drain{
		HubRepoID: repo.HubRepoID,
		BeadID:    beadID,
		Kind:      kind,
		Rank:      hubstore.NextDrainRank(existing),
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
// under ClientID = "hub:<hub_repo_id>", surfaces parked runs and beads with
// their resolved and unresolved prerequisites, and delegates ResetBranch to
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
	// Forge lists a repository's open pull requests, which tells whether a
	// pull request a parked bead names is still open. Nil leaves every such
	// reference of unknown state.
	Forge hubserver.OpenPRSummaryLister
	Log   *slog.Logger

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
	// liveHub holds, per live client in out, the hub repo it resolves to
	// ("" when none).
	var liveHub []string
	if s.Registry != nil {
		if list := s.Registry.List(); list != nil {
			for _, ci := range list.GetClients() {
				if ci.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || ci.GetClientId() == "" {
					continue
				}
				c, hubRepoID, err := s.liveClient(ctx, ci)
				// A client naming no repository has no level escalation to keep.
				if err != nil && c.Repo != "" {
					failures = append(failures, fmt.Errorf("client %s: %w", c.ClientID, err))
					failed = append(failed, c.Repo)
				}
				out = append(out, c)
				liveHub = append(liveHub, hubRepoID)
			}
		}
	}
	// A bead parked on a live client wins over the same bead surfaced from
	// the hub's drains, and over a second live client reporting it.
	seen := map[string]bool{}
	for i := range out {
		out[i].Parked = slices.DeleteFunc(out[i].Parked, func(p supervisorflows.UnblockParked) bool {
			key := out[i].Repo + "\x00" + p.Bead
			if seen[key] {
				return true
			}
			seen[key] = true
			return false
		})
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
				v := &unblockRepoView{s: s, repo: repo}
				// Only the live-client prefix of out has a liveHub entry;
				// synthetic hub clients are appended below.
				for i, id := range liveHub {
					if id != repo.HubRepoID {
						continue
					}
					for j := range out[i].Parked {
						v.enrich(ctx, &out[i].Parked[j])
					}
				}
				blocked, parked, wedged, err := v.drained(ctx)
				// An unreadable open-PR list leaves PR states unknown; the
				// repo still counts as unobserved, like an unreadable drain.
				if v.prsErr != nil {
					err = errors.Join(err, fmt.Errorf("listing open PRs: %w", v.prsErr))
				}
				if err != nil {
					s.log().Warn("unblock: reading hub drains failed", "repo", repo.HubRepoID, "err", err)
					failures = append(failures, fmt.Errorf("%s: %w", repo.HubRepoID, err))
					failed = append(failed, repo.HubRepoID)
				}
				parked = slices.DeleteFunc(parked, func(p supervisorflows.UnblockParked) bool {
					return seen[repo.HubRepoID+"\x00"+p.Bead]
				})
				if len(blocked) > 0 || len(parked) > 0 || len(wedged) > 0 {
					out = append(out, supervisorflows.UnblockClient{
						ClientID:    hubClientPrefix + repo.HubRepoID,
						Repo:        repo.HubRepoID,
						Blocked:     blocked,
						Parked:      parked,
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

// liveClient reads one live client's attention, drains and panes. It also
// returns the hub repo the client resolves to, "" when none. An error means
// its board could not be read, so the returned client carries only its panes.
func (s *ServerUnblockSource) liveClient(ctx context.Context, ci *hubpb.ClientInfo) (supervisorflows.UnblockClient, string, error) {
	clientID := ci.GetClientId()
	repoRef := ci.GetRepoName()
	hubRepoID := ""
	dispatched := false
	if id, _, _, err := s.Registry.Dispatched(clientID); err == nil && id != "" {
		repoRef, hubRepoID = id, id
		dispatched = true
	} else if s.Store != nil && repoRef != "" {
		if repo, err := resolveRepo(ctx, s.Store, repoRef); err == nil {
			repoRef, hubRepoID = repo.HubRepoID, repo.HubRepoID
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
			switch r.GetKind() {
			case webview.KindExhausted:
				c.Exhausted = append(c.Exhausted, supervisorflows.UnblockExhaustion{
					RunID:  r.GetRun(),
					Bead:   r.GetBead(),
					Reason: r.GetReason(),
				})
			case webview.KindBlocked:
				if r.GetBead() == "" {
					continue
				}
				c.Parked = append(c.Parked, supervisorflows.UnblockParked{
					RunID:  r.GetRun(),
					Bead:   r.GetBead(),
					Reason: r.GetReason(),
				})
			}
		}
		if !dispatched {
			// Every drain entry counts as admitted, done or not: a person
			// has not removed it.
			admitted := map[string]bool{}
			for _, d := range board.GetDrains() {
				admitted[d.GetId()] = true
			}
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
						Bead:            bead,
						Blocker:         b.GetId(),
						BlockerOpen:     b.GetStatus() != beads.StatusClosed,
						BlockerAdmitted: admitted[b.GetId()],
					})
				}
			}
		}
	}
	c.Panes = s.clientPanes(ctx, clientID)
	return c, hubRepoID, stateErr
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

// ResetBranch implements supervisorflows.UnblockSource by delegating to
// RelayUnblockSource.
func (s *ServerUnblockSource) ResetBranch(ctx context.Context, c supervisorflows.UnblockClient, branch, reason string) error {
	return RelayUnblockSource{Relay: s.Relay, Repos: s.Store}.ResetBranch(ctx, c, branch, reason)
}

// maxParkedPRRefs bounds the pull requests read from one parked bead.
const maxParkedPRRefs = 5

// parkedHeldLabels are the labels that keep a bead parked until someone
// clears them: such a bead does not re-dispatch by itself.
var parkedHeldLabels = []string{"needs-human", "claim-replication-halted"}

// unblockRepoView lazily reads one hub repository's tracker and open pull
// requests, at most once per Clients call.
type unblockRepoView struct {
	s    *ServerUnblockSource
	repo hubstore.Repo

	trackerRead bool
	tracker     beads.Client
	unfinished  []beads.Record
	byID        map[string]beads.Record
	trackerErr  error

	prsRead     bool
	prs         map[int]bool // nil when unreadable
	prsComplete bool
	prsErr      error

	refRes []*regexp.Regexp
}

func (v *unblockRepoView) readTracker() error {
	if v.trackerRead {
		return v.trackerErr
	}
	v.trackerRead = true
	cli, err := v.s.Trackers(v.repo)
	if err != nil {
		v.trackerErr = err
		return err
	}
	// The client stays usable for drain measurement even when listing the
	// unfinished beads fails.
	v.tracker = cli
	unfinished, err := cli.Unfinished()
	if err != nil {
		v.trackerErr = fmt.Errorf("listing unfinished beads: %w", err)
		return v.trackerErr
	}
	v.unfinished = unfinished
	v.byID = make(map[string]beads.Record, len(unfinished))
	for _, r := range unfinished {
		v.byID[r.ID] = r
	}
	return nil
}

// prState is the state of pull request n: listed is open, absent from a
// list short of the forge's cap is gone, anything else is unknown.
func (v *unblockRepoView) prState(ctx context.Context, n int) string {
	if !v.prsRead {
		v.prsRead = true
		if v.s.Forge != nil {
			list, err := v.s.Forge.ListOpenPRSummaries(ctx, v.repo)
			if err != nil {
				v.prsErr = err
			} else {
				v.prsComplete = len(list) < hubforge.OpenPRListCap
				v.prs = make(map[int]bool, len(list))
				for _, p := range list {
					v.prs[p.Number] = true
				}
			}
		}
	}
	switch {
	case v.prs == nil:
		return ""
	case v.prs[n]:
		return supervisorflows.PRRefOpen
	case v.prsComplete:
		return supervisorflows.PRRefGone
	}
	return ""
}

// prRefs reads the pull requests texts name — "PR #N", "<owner/repo>#N" or
// "<repo>#N" of this repository, and ".../pull/N" — at most maxParkedPRRefs,
// in text order, each with its state.
func (v *unblockRepoView) prRefs(ctx context.Context, texts ...string) []supervisorflows.UnblockPRRef {
	if v.refRes == nil {
		v.refRes = prRefPatterns(v.repo.RepoName)
	}
	full := strings.ToLower(v.repo.RepoName)
	type hit struct{ pos, n int }
	var hits []hit
	text := strings.Join(texts, "\n")
	for _, re := range v.refRes {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			// The last group is the number; the pull URL pattern's first
			// group, when matched, is its owner/repo, which must be this
			// repository.
			if len(m) == 6 && m[2] >= 0 {
				owner := strings.ToLower(text[m[2]:m[3]])
				if full != "" && owner != full && !strings.HasSuffix(full, "/"+owner) {
					continue
				}
			}
			n, err := strconv.Atoi(text[m[len(m)-2]:m[len(m)-1]])
			if err != nil || n <= 0 {
				continue
			}
			hits = append(hits, hit{pos: m[0], n: n})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return a.pos - b.pos })
	var out []supervisorflows.UnblockPRRef
	seen := map[int]bool{}
	for _, h := range hits {
		if seen[h.n] || len(out) >= maxParkedPRRefs {
			continue
		}
		seen[h.n] = true
		out = append(out, supervisorflows.UnblockPRRef{Number: h.n, State: v.prState(ctx, h.n)})
	}
	return out
}

// prRefPatterns builds the pull request reference patterns for repoName
// (stored as owner/repo). A repository reference needs a non-identifier left
// boundary, so "othertevel#1" and "fork/tevel#1" do not count as "tevel#1".
func prRefPatterns(repoName string) []*regexp.Regexp {
	res := []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bPR\s*#(\d+)`),
		// The owner/repo group, when present, is checked against repoName.
		regexp.MustCompile(`(?i)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)?/pull/(\d+)`),
	}
	name := strings.TrimSpace(repoName)
	if name == "" {
		return res
	}
	alts := []string{regexp.QuoteMeta(name)}
	if i := strings.LastIndex(name, "/"); i >= 0 && i < len(name)-1 {
		alts = append(alts, regexp.QuoteMeta(name[i+1:]))
	}
	return append(res, regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.\-/])(?:`+strings.Join(alts, "|")+`)#(\d+)`))
}

// splitBlockers splits rec's blocks dependencies into open and closed ones.
// A `bd show` dependency carries its status; a `bd list` one is open while
// its target is still unfinished.
func (v *unblockRepoView) splitBlockers(rec beads.Record) (open, closed []string) {
	seen := map[string]bool{}
	for _, d := range rec.Dependencies {
		var id string
		var isOpen bool
		switch {
		case strings.EqualFold(d.DependencyType, beads.BlockingDependency) && d.ID != "":
			id = d.ID
			_, satisfied := beads.SatisfiedStatuses[strings.ToLower(d.Status)]
			isOpen = !satisfied
		case strings.EqualFold(d.Type, beads.BlockingDependency) && d.DependsOnID != "":
			id = d.DependsOnID
			_, isOpen = v.byID[id]
		default:
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if isOpen {
			open = append(open, id)
		} else {
			closed = append(closed, id)
		}
	}
	return open, closed
}

// enrich fills a live client's parked run from the tracker: labels,
// blockers and the pull requests its reason and notes name. An unreadable
// bead, or one closed or no longer parked (the unblock verb refuses both),
// is left without prerequisites, which never wakes.
func (v *unblockRepoView) enrich(ctx context.Context, p *supervisorflows.UnblockParked) {
	if v.readTracker() != nil {
		return
	}
	rec, err := v.tracker.Show(p.Bead)
	if err != nil {
		v.s.log().Debug("unblock: reading parked bead", "repo", v.repo.HubRepoID, "bead", p.Bead, "err", err)
		return
	}
	p.Labels = slices.Clone(rec.Labels)
	if !parkedRecord(rec) {
		return
	}
	p.OpenBlockers, p.ClosedBlockers = v.splitBlockers(rec)
	p.PRs = v.prRefs(ctx, p.Reason, rec.Notes)
}

// parkedRecord reports whether rec will not re-dispatch by itself: status
// blocked, or a held label. A bead parked open on a blocks dependency
// (`--release`) re-dispatches once the dependency closes, so it is not one,
// and neither is a closed bead. Statuses compare case-insensitively, as the
// hub's bead unblock verb does.
func parkedRecord(rec beads.Record) bool {
	if strings.EqualFold(rec.Status, beads.StatusClosed) {
		return false
	}
	if strings.EqualFold(rec.Status, beads.StatusBlocked) {
		return true
	}
	return slices.ContainsFunc(rec.Labels, func(l string) bool { return slices.Contains(parkedHeldLabels, l) })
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

// drained reads the repository's drains: the drained beads held back by an
// upstream blocker outside their drain, those parked, and the epic drains
// that are wedged (measured with drainstatus.Measure, exactly as
// GET .../drains does). A failure of one read still returns what the other
// reads found, joined with the error.
func (v *unblockRepoView) drained(ctx context.Context) ([]supervisorflows.UnblockBlocked, []supervisorflows.UnblockParked, []supervisorflows.UnblockWedgedEpic, error) {
	s, repo := v.s, v.repo
	drainRows, err := s.Store.ListDrains(ctx, repo.HubRepoID)
	if err != nil || len(drainRows) == 0 {
		return nil, nil, nil, err
	}
	terr := v.readTracker()
	if v.tracker == nil {
		return nil, nil, nil, terr
	}
	wedged, werr := hubWedgedEpics(drainRows, v.tracker)
	if terr != nil {
		return nil, nil, wedged, errors.Join(werr, terr)
	}
	byID := v.byID
	edges := beads.BlockingEdges(v.unfinished)
	children := beads.IndexChildren(v.unfinished)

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
	var parked []supervisorflows.UnblockParked
	parkedSeen := map[string]bool{}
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
			rec, ok := byID[bead]
			if !ok {
				continue
			}
			if parkedRecord(rec) && !parkedSeen[bead] {
				parkedSeen[bead] = true
				p := supervisorflows.UnblockParked{Bead: bead, Labels: slices.Clone(rec.Labels)}
				p.OpenBlockers, p.ClosedBlockers = v.splitBlockers(rec)
				p.PRs = v.prRefs(ctx, rec.Notes)
				parked = append(parked, p)
			}
			for _, blocker := range edges[bead] {
				if inside[blocker] {
					continue
				}
				brec, known := byID[blocker]
				out = append(out, supervisorflows.UnblockBlocked{
					Bead:                   bead,
					Blocker:                blocker,
					BlockerOpen:            known && brec.Status != beads.StatusClosed,
					BlockerAdmitted:        admitted[blocker],
					BlockerLabels:          slices.Clone(brec.Labels),
					BlockerLabelsKnown:     known,
					BlockerNeverUnattended: carriesToken(brec.Labels, never),
				})
			}
		}
	}
	return out, parked, wedged, werr
}
