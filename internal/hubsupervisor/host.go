// Package hubsupervisor hosts the deterministic supervisor flows
// (internal/supervisorflows: closeout, renovate, alerts, unblock, deploy, plus
// the server's own Vault renewal) inside lotan-server, wired to server-native
// adapters: hub_reset_counters for the flow budgets (Counters),
// hub_approvals for deploy cards (Approvals), the release-train gate on every
// merge (ServerForge), the Hub's Connect streams for loop actions
// (ServiceRelay) and the trusted deploy executor for approved deploys
// (DeployRunner). A ReleaseTrainWatcher moves a repository to patch-only when
// it cuts a .0 release, a BranchSyncer watches held pull requests for
// merge conflicts without updating branches, and a ReleasePRManager drives
// Release Please PRs from discovery through merge to a verified release. A
// ReleasePipelineManager, when configured, drives release plans through RC
// qualification, Ring 0b staging and the Ring 1 production soak, gates the
// ReleasePRManager on a head_sha-pinned attestation (AttestationGate), freezes
// the train on a soak failure (HandleSoakFailure), and applies the
// release-plan-approve and release-promote approval decisions. A
// ReleaseController, when configured, runs the steps of approved release
// plans of the repositories with release control as persisted release runs.
//
// A flow's happy path stays on the server. Every exception a flow raises is
// delivered to the connected thin supervisors as a SupervisorWake through a
// WakeSink (*hubserver.Service); a wake no supervisor received is kept, the
// latest per dedup key, for Replay when one reconnects.
package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Defaults of a Host.
const (
	// DefaultTick is how often Run looks for due flows.
	DefaultTick = 15 * time.Second
	// DefaultWatchInterval is the release-train watcher's cadence.
	DefaultWatchInterval = time.Minute
	// ReleaseOwnerFlowName is the flow name of the release-owner idle check's
	// wakes and the Host's run slot.
	ReleaseOwnerFlowName = hubstore.ReleaseOwnerFlowName
	// WakeReleaseOwnerIdle escalates a release owner record that has seen no
	// owner action for DefaultReleaseOwnerIdleAfter.
	WakeReleaseOwnerIdle = "release-owner-idle"
	// DefaultReleaseOwnerCheckInterval is how often Host checks release owners
	// for idleness.
	DefaultReleaseOwnerCheckInterval = time.Minute
	// DefaultReleaseOwnerIdleAfter is how long an admin release owner may be
	// inactive before Host raises one release-owner-idle escalation.
	DefaultReleaseOwnerIdleAfter = 12 * time.Hour
	// DefaultRunTimeout bounds one flow run that declares no bound of its own.
	DefaultRunTimeout = 10 * time.Minute
	// minTick floors a Tick derived from short watcher or syncer intervals.
	minTick = 50 * time.Millisecond
	// maxUndelivered bounds the wakes kept for Replay.
	maxUndelivered = 64
	// approvalQueueCap bounds queued approval decisions before falling back to
	// the next periodic deploy tick.
	approvalQueueCap = 64
	// wakeSendTimeout bounds one wake delivery.
	wakeSendTimeout = 5 * time.Second
)

// WakeSink delivers a wake to the connected thin supervisors and reports how
// many received it; *hubserver.Service implements it.
type WakeSink interface {
	SendSupervisorWake(ctx context.Context, wake *hubpb.SupervisorWake) (int, error)
}

var _ WakeSink = (*hubserver.Service)(nil)

// ReleaseOwnerReader reads a repository's release owner record from
// hub_flow_state.
type ReleaseOwnerReader interface {
	GetReleaseOwner(ctx context.Context, hubRepoID string) (hubstore.ReleaseOwner, error)
}

// ReleaseOwnerStore lists repositories and reads their release owner records.
type ReleaseOwnerStore interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ReleaseOwnerReader
}

var _ ReleaseOwnerStore = hubstore.Store(nil)

// Options configures a Host. Flows are built by the caller with their
// server-side sources; a flow's nil dependency degrades as the flow defines.
type Options struct {
	// Config is the server's [supervisor] configuration (--supervisor-config).
	Config     config.Supervisor
	Guardrails config.Guardrails
	Flows      []supervisorflows.Flow
	// Forge is Env.Forge, normally a ServerForge.
	Forge supervisorforge.Client
	// Relay is Env.Relay, normally a ServiceRelay.
	Relay supervisorflows.ActionRelay
	// Counters is Env.Counters; nil leaves flows that need it failing.
	Counters *Counters
	Sink     WakeSink
	// Watcher, when set, runs every WatchInterval.
	Watcher       *ReleaseTrainWatcher
	WatchInterval time.Duration
	// BranchSync, when set, runs every BranchSyncInterval.
	BranchSync         *BranchSyncer
	BranchSyncInterval time.Duration
	// ReleasePRs, when set, runs every ReleasePRsInterval.
	ReleasePRs         *ReleasePRManager
	ReleasePRsInterval time.Duration
	// ReleasePipeline, when set, runs every ReleasePipelineInterval and
	// receives the release-plan-approve and release-promote decisions; nil
	// (the default) leaves the release pipeline off.
	ReleasePipeline         *ReleasePipelineManager
	ReleasePipelineInterval time.Duration
	// ReleaseControl, when set, runs every ReleaseControlInterval and after
	// every release approval decision; nil (the default) leaves release
	// control off.
	ReleaseControl         *ReleaseController
	ReleaseControlInterval time.Duration
	// Deploy, when set, executes approved deploys instead of waking the LLM.
	Deploy *DeployRunner
	// Webhooks, when set, configures push alert webhooks ingested via
	// Host.IngestAlertWebhook.
	Webhooks *WebhookRegistry
	// Defects, when set, runs the escaped-defect flow's ingest, resume and
	// breaker bookkeeping. When the defects flow is hosted it subscribes to
	// the push alert incidents of every repository (an IncidentSubscriber)
	// and owns their beads (see IngestAlertWebhook).
	Defects *HubDefectsAdapter
	// Incidents, when set, is the incident engine: every push alert batch is
	// recorded in hub_incidents first, Run ticks it (patrols, deadlines,
	// self-monitoring, notification flushes), and incident-remediate
	// approval decisions go to it.
	Incidents *WatcherCoordinator
	// IncidentSubscribers are told of every push alert incident; the defects
	// flow's subscriber is added automatically when it is hosted.
	IncidentSubscribers []IncidentSubscriber
	// Stale, when set, runs its Tick every StaleInterval, and after every
	// successful run of a level flow closes the escalations of that flow's
	// level kinds the run stopped reporting (StaleReconciler.PruneLevel).
	// After every run, and every alert webhook batch, it closes the
	// escalations whose cause the run reported gone
	// (StaleReconciler.PruneCleared).
	Stale         *StaleReconciler
	StaleInterval time.Duration
	// ReleaseOwners, when set, is polled every ReleaseOwnerInterval to raise
	// one release-owner-idle escalation after ReleaseOwnerIdleAfter without an
	// owner action. When nil, Host reuses a ReleaseOwnerStore from Stale,
	// Watcher, ReleasePRs, BranchSync or Counters if one implements it.
	ReleaseOwners         ReleaseOwnerStore
	ReleaseOwnerInterval  time.Duration
	ReleaseOwnerIdleAfter time.Duration
	// DevOps, when set, resolves the DevOps flow's targets and stores the
	// reports Host.IngestDevOpsReport receives; after every DevOps run it
	// tells OnChange which repositories the run evaluated.
	DevOps *ServerDevOpsTargets
	// SecurityWebhooks, when set, configures push security-ingest webhooks
	// ingested via Host.IngestSecurityFindings.
	SecurityWebhooks *SecurityWebhookRegistry
	Tick             time.Duration
	Now              func() time.Time
	Log              *slog.Logger
}

// Host runs the flows and routes their wakes.
type Host struct {
	o   Options
	reg *supervisorflows.Registry

	// sems holds one 1-buffered semaphore per flow (and the release-train
	// watcher): at most one run of a flow at a time, whatever started it.
	sems map[string]chan struct{}

	// subs are the incident subscribers, the defects flow's last.
	subs []IncidentSubscriber

	// approvalDecided carries decided deploy approvals queued by
	// QueueApprovalDecided and drained asynchronously inside Run.
	approvalDecided chan hubstore.Approval
	// mirrorReady wakes Run when MirrorReady re-armed the periodic runs.
	mirrorReady chan struct{}

	mu        sync.Mutex
	last      map[string]time.Time
	pending   []pendingWake
	watchedAt time.Time
	syncedAt  time.Time
	releaseAt time.Time
	staleAt   time.Time
	// pipelineAt is the release pipeline manager's last run; controlAt the
	// release controller's.
	pipelineAt        time.Time
	controlAt         time.Time
	incidentsAt       time.Time
	ownerCheckedAt    time.Time
	ownerIdleNotified map[string]string
}

type pendingWake struct {
	key  string
	wake *hubpb.SupervisorWake
}

// New builds a Host; a nil flow or a duplicate flow name is an error.
func New(o Options) (*Host, error) {
	reg, err := supervisorflows.NewRegistry(o.Flows...)
	if err != nil {
		return nil, err
	}
	if o.Webhooks != nil {
		if f, ok := reg.Get(supervisorflows.AlertsFlowName); ok {
			if af, ok := f.(*supervisorflows.AlertsFlow); ok && af.WebhookSource == nil {
				af.WebhookSource = o.Webhooks.Source
			}
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.WatchInterval <= 0 {
		o.WatchInterval = DefaultWatchInterval
	}
	if o.BranchSyncInterval <= 0 {
		o.BranchSyncInterval = DefaultBranchSyncInterval
	}
	if o.ReleasePRsInterval <= 0 {
		o.ReleasePRsInterval = DefaultReleasePRsInterval
	}
	if o.StaleInterval <= 0 {
		o.StaleInterval = DefaultStaleReconcileInterval
	}
	if o.ReleasePipelineInterval <= 0 {
		o.ReleasePipelineInterval = DefaultReleasePipelineInterval
	}
	if o.ReleaseControlInterval <= 0 {
		o.ReleaseControlInterval = DefaultReleaseControlInterval
	}
	if o.ReleaseOwners == nil {
		o.ReleaseOwners = releaseOwnerStoreFrom(o)
	}
	if o.ReleaseOwnerInterval <= 0 {
		o.ReleaseOwnerInterval = DefaultReleaseOwnerCheckInterval
	}
	if o.ReleaseOwnerIdleAfter <= 0 {
		o.ReleaseOwnerIdleAfter = DefaultReleaseOwnerIdleAfter
	}
	if o.Tick <= 0 {
		// A short configured interval must fire promptly, not a Tick late.
		o.Tick = DefaultTick
		if o.Watcher != nil {
			o.Tick = min(o.Tick, o.WatchInterval)
		}
		if o.BranchSync != nil {
			o.Tick = min(o.Tick, o.BranchSyncInterval)
		}
		if o.ReleasePRs != nil {
			o.Tick = min(o.Tick, o.ReleasePRsInterval)
		}
		if o.Stale != nil {
			o.Tick = min(o.Tick, o.StaleInterval)
		}
		if o.ReleasePipeline != nil {
			o.Tick = min(o.Tick, o.ReleasePipelineInterval)
		}
		if o.ReleaseControl != nil {
			o.Tick = min(o.Tick, o.ReleaseControlInterval)
		}
		if o.ReleaseOwners != nil {
			o.Tick = min(o.Tick, o.ReleaseOwnerInterval)
		}
		if o.Incidents != nil {
			o.Tick = min(o.Tick, o.Incidents.TickInterval())
		}
		o.Tick = max(o.Tick, minTick)
	}
	sems := map[string]chan struct{}{
		ReleaseTrainFlowName: make(chan struct{}, 1), BranchSyncFlowName: make(chan struct{}, 1), StaleReconcileName: make(chan struct{}, 1),
		ReleasePRsFlowName: make(chan struct{}, 1), ReleasePipelineFlowName: make(chan struct{}, 1), ReleaseOwnerFlowName: make(chan struct{}, 1),
		ReleaseRunFlowName: make(chan struct{}, 1), WatcherFlowName: make(chan struct{}, 1),
	}
	for _, name := range reg.Names() {
		sems[name] = make(chan struct{}, 1)
	}
	// The syncer's, the release PR manager's and the release pipeline's
	// first run waits one interval, so startup does not race the
	// registration of repositories.
	h := &Host{
		o:                 o,
		reg:               reg,
		sems:              sems,
		approvalDecided:   make(chan hubstore.Approval, approvalQueueCap),
		mirrorReady:       make(chan struct{}, 1),
		last:              map[string]time.Time{},
		ownerIdleNotified: map[string]string{},
		syncedAt:          o.Now(),
		releaseAt:         o.Now(),
		pipelineAt:        o.Now(),
		controlAt:         o.Now(),
	}
	h.subs = append(h.subs, o.IncidentSubscribers...)
	if h.defectsManaged() {
		h.subs = append(h.subs, defectsSubscriber{h})
	}
	if o.Incidents != nil && o.Incidents.o.Wake == nil {
		o.Incidents.o.Wake = h.EmitWake
	}
	return h, nil
}

// tryAcquire takes name's run slot without waiting; false when a run of name
// is in flight.
func (h *Host) tryAcquire(name string) bool {
	select {
	case h.sems[name] <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquire waits for name's run slot until ctx ends.
func (h *Host) acquire(ctx context.Context, name string) error {
	select {
	case h.sems[name] <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("flow %s: waiting for the run in flight: %w", name, ctx.Err())
	}
}

func (h *Host) release(name string) { <-h.sems[name] }

// Run runs every enabled periodic flow on its interval, and the release-train
// watcher, until ctx ends; it waits for the runs it started.
func (h *Host) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(h.o.Tick)
	defer t.Stop()
	// A periodic run walks repositories in turn, so it never waits for a
	// mirror's first clone: that repository is skipped until it is ready.
	// An explicit trigger (an approval, an operator) still waits for it.
	periodic := hubcloseout.NoCloneWait(ctx)
	for {
		h.startDue(periodic, &wg)
		select {
		case <-ctx.Done():
			return
		case a := <-h.approvalDecided:
			wg.Go(func() { h.ApprovalDecided(ctx, a) })
		case <-h.mirrorReady:
		case <-t.C:
		}
	}
}

// MirrorReady is told that a repository's mirror finished its first clone.
// A periodic run never waits for one and skips that repository, so every
// periodic flow and the release-train watcher are made due again and Run is
// woken to start them at once, not an interval later. A run still in flight
// runs again as soon as it ends.
func (h *Host) MirrorReady() {
	h.mu.Lock()
	clear(h.last)
	h.watchedAt = time.Time{}
	h.mu.Unlock()
	h.wake()
}

func (h *Host) wake() {
	select {
	case h.mirrorReady <- struct{}{}:
	default:
	}
}

// wakeIfRearmed wakes Run when MirrorReady made a periodic run due again
// while it was in flight (rearmed reads that, under h.mu).
func (h *Host) wakeIfRearmed(rearmed func() bool) {
	h.mu.Lock()
	due := rearmed()
	h.mu.Unlock()
	if due {
		h.wake()
	}
}

func (h *Host) startDue(ctx context.Context, wg *sync.WaitGroup) {
	now := h.o.Now()
	h.mu.Lock()
	var due []string
	for _, p := range h.reg.Periodic(h.o.Config) {
		if now.Sub(h.last[p.Name]) < p.Interval || !h.tryAcquire(p.Name) {
			continue
		}
		h.last[p.Name] = now
		due = append(due, p.Name)
	}
	watch := h.o.Watcher != nil && now.Sub(h.watchedAt) >= h.o.WatchInterval && h.tryAcquire(ReleaseTrainFlowName)
	if watch {
		h.watchedAt = now
	}
	syncDue := h.o.BranchSync != nil && now.Sub(h.syncedAt) >= h.o.BranchSyncInterval && h.tryAcquire(BranchSyncFlowName)
	if syncDue {
		h.syncedAt = now
	}
	releaseDue := h.o.ReleasePRs != nil && now.Sub(h.releaseAt) >= h.o.ReleasePRsInterval && h.tryAcquire(ReleasePRsFlowName)
	if releaseDue {
		h.releaseAt = now
	}
	staleDue := h.o.Stale != nil && now.Sub(h.staleAt) >= h.o.StaleInterval && h.tryAcquire(StaleReconcileName)
	if staleDue {
		h.staleAt = now
	}
	pipelineDue := h.o.ReleasePipeline != nil && now.Sub(h.pipelineAt) >= h.o.ReleasePipelineInterval && h.tryAcquire(ReleasePipelineFlowName)
	if pipelineDue {
		h.pipelineAt = now
	}
	controlDue := h.o.ReleaseControl != nil && now.Sub(h.controlAt) >= h.o.ReleaseControlInterval && h.tryAcquire(ReleaseRunFlowName)
	if controlDue {
		h.controlAt = now
	}
	ownerDue := h.o.ReleaseOwners != nil && now.Sub(h.ownerCheckedAt) >= h.o.ReleaseOwnerInterval && h.tryAcquire(ReleaseOwnerFlowName)
	if ownerDue {
		h.ownerCheckedAt = now
	}
	incidentsDue := h.o.Incidents != nil && now.Sub(h.incidentsAt) >= h.o.Incidents.TickInterval() && h.tryAcquire(WatcherFlowName)
	if incidentsDue {
		h.incidentsAt = now
	}
	h.mu.Unlock()
	if incidentsDue {
		wg.Go(func() {
			defer h.release(WatcherFlowName)
			h.logRun(WatcherFlowName, h.o.Incidents.Tick(ctx))
		})
	}
	for _, name := range due {
		wg.Go(func() {
			defer func() {
				h.release(name)
				h.wakeIfRearmed(func() bool { return h.last[name].IsZero() })
			}()
			h.logRun(name, h.run(ctx, name, supervisorflows.TriggerPeriodic))
		})
	}
	if watch {
		wg.Go(func() {
			defer func() {
				h.release(ReleaseTrainFlowName)
				h.wakeIfRearmed(func() bool { return h.watchedAt.IsZero() })
			}()
			h.logRun(ReleaseTrainFlowName, h.watchReleases(ctx))
		})
	}
	if syncDue {
		wg.Go(func() {
			defer h.release(BranchSyncFlowName)
			h.logRun(BranchSyncFlowName, h.syncBranches(ctx))
		})
	}
	if releaseDue {
		wg.Go(func() {
			defer h.release(ReleasePRsFlowName)
			h.logRun(ReleasePRsFlowName, h.syncReleasePRs(ctx))
		})
	}
	if staleDue {
		wg.Go(func() {
			defer h.release(StaleReconcileName)
			h.logRun(StaleReconcileName, h.reconcileStale(ctx))
		})
	}
	if pipelineDue {
		wg.Go(func() {
			defer h.release(ReleasePipelineFlowName)
			h.logRun(ReleasePipelineFlowName, h.syncReleasePipeline(ctx))
		})
	}
	if controlDue {
		wg.Go(func() {
			defer h.release(ReleaseRunFlowName)
			h.logRun(ReleaseRunFlowName, h.syncReleaseControl(ctx))
		})
	}
	if ownerDue {
		wg.Go(func() {
			defer h.release(ReleaseOwnerFlowName)
			h.logRun(ReleaseOwnerFlowName, h.checkReleaseOwners(ctx))
		})
	}
}

func (h *Host) reconcileStale(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	return h.o.Stale.Tick(ctx)
}

func (h *Host) logRun(name string, err error) {
	switch {
	case err == nil:
	case errors.Is(err, hubcloseout.ErrMergeBlocked):
		h.o.Log.Info("supervisor flow held a merge for the release train", "flow", name, "detail", err)
	case hubcloseout.OnlyMirrorNotReady(err):
		// The mirror logs its own first-clone failures once per episode.
		h.o.Log.Debug("supervisor flow skipped repositories whose mirror is not cloned yet", "flow", name, "detail", err)
	default:
		h.o.Log.Warn("supervisor flow failed", "flow", name, "err", err)
	}
}

// RunFlow runs the named flow once on an explicit trigger (an operator, the
// Hub or an approval decision) and routes its wakes. A held merge is
// reported as an error wrapping hubcloseout.ErrMergeBlocked. It waits, until
// ctx ends, for a run of the same flow already in flight.
func (h *Host) RunFlow(ctx context.Context, name string) error {
	if _, ok := h.reg.Get(name); !ok {
		return fmt.Errorf("%w: %s", supervisorflows.ErrUnknownFlow, name)
	}
	if err := h.acquire(ctx, name); err != nil {
		return err
	}
	defer h.release(name)
	return h.run(ctx, name, supervisorflows.TriggerExplicit)
}

// QueueApprovalDecided enqueues a decided approval for asynchronous execution
// inside Host.Run without blocking the caller (e.g. an HTTP /decide handler).
// Deploy approvals, release-plan-approve and release-promote approvals when
// the release pipeline is hosted, and incident-remediate approvals (approved
// or rejected) when the incident engine is hosted, are queued; others are
// ignored. If the
// buffer is full, the decision is dropped with a warning and settled on the
// next periodic deploy, release pipeline or incident engine tick.
func (h *Host) QueueApprovalDecided(a hubstore.Approval) {
	if a.Kind != supervisorflows.DeployCardKind && !h.releaseApproval(a) && !h.incidentApproval(a) {
		return
	}
	select {
	case h.approvalDecided <- a:
	default:
		h.o.Log.Warn("supervisor host approval queue full; deploy will settle on next tick",
			"approval_id", a.ApprovalID, "repo", a.HubRepoID)
	}
}

// IncidentUpdate is one push alert as an IncidentSubscriber sees it.
type IncidentUpdate struct {
	Source string
	// RepoRef is the repository the alert routes to (hub repo id or
	// owner/repo).
	RepoRef string
	Message supervisorflows.AlertsFeedMessage
	// Incident is the hub_incidents row the alert folded into; zero when no
	// incident engine is hosted.
	Incident hubstore.Incident
	// Opened is a new incident episode; Resolved is set when the alert
	// resolved its incident.
	Opened, Resolved bool
}

// IncidentSubscriber is told of the push alerts AlertsFlow records in the
// incident ledger. A subscriber that claims a repository's alerts owns their
// beads: claimed alerts never raise AlertsFlow's new-alert wakes, so one
// alert never gets two beads.
type IncidentSubscriber interface {
	// ClaimsAlerts reports whether the subscriber owns the alerts of repoRef.
	ClaimsAlerts(ctx context.Context, repoRef string) bool
	// IncidentObserved handles one claimed alert and returns the normalized
	// wakes it raises (Host routes them). handled is false when the alert
	// could not be taken at all (it then counts as unprocessed).
	IncidentObserved(ctx context.Context, u IncidentUpdate) (wakes []supervisorflows.WakeException, handled bool, err error)
}

// IngestAlertWebhook feeds one push webhook batch through AlertsFlow's
// incident ledger and on to its owner. Every routed message is first recorded
// in hub_incidents (when the incident engine is hosted): a firing alert opens
// or recurs on its incident, with blast-radius and recent-change correlation
// and notifications, and a resolve resolves it. A message whose repository an
// IncidentSubscriber claims (the defects flow claims every repository when
// hosted) then goes to that subscriber; every other message goes through
// AlertsFlow.IngestMessages under stateKey "webhook:<source>" as before. A
// firing alert correlated under an open root incident is suppressed: it
// reaches neither, so it files no bead and raises no wake. All wakes are
// normalized and routed through Host.route.
func (h *Host) IngestAlertWebhook(ctx context.Context, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error) {
	res := supervisorflows.AlertsIngestResult{Received: len(msgs)}
	if h.o.Webhooks == nil {
		return res, errors.New("hubsupervisor: alert webhooks are not configured")
	}
	src, ok := h.o.Webhooks.Source(source)
	if !ok {
		return res, fmt.Errorf("hubsupervisor: unknown alert webhook %q", source)
	}
	type claimedMsg struct {
		u    IncidentUpdate
		subs []IncidentSubscriber
	}
	var (
		errs      []error
		claimed   []claimedMsg
		unclaimed []supervisorflows.AlertsFeedMessage
	)
	for _, m := range msgs {
		repoRef, routed := supervisorflows.AlertRoute(src, m)
		if !routed {
			if _, hosted := h.reg.Get(supervisorflows.AlertsFlowName); !hosted && len(h.subs) > 0 {
				res.Processed++ // filtered, as AlertsFlow counts it
				continue
			}
			// AlertsFlow counts a filtered message and escalates an
			// unroutable channel.
			unclaimed = append(unclaimed, m)
			continue
		}
		u := IncidentUpdate{Source: source, RepoRef: repoRef, Message: m}
		suppressed := false
		if h.o.Incidents != nil {
			ch, err := h.o.Incidents.RecordAlert(ctx, h.alertObservation(source, repoRef, m))
			if err != nil {
				errs = append(errs, fmt.Errorf("alert %s: recording the incident: %w", m.ID, err))
			}
			u.Incident, u.Opened, u.Resolved = ch.Incident, ch.Opened, ch.Resolved
			suppressed = ch.Correlated && !supervisorflows.AlertResolved(m)
		}
		if suppressed {
			res.Processed++
			continue
		}
		var subs []IncidentSubscriber
		for _, s := range h.subs {
			if s.ClaimsAlerts(ctx, repoRef) {
				subs = append(subs, s)
			}
		}
		if len(subs) == 0 {
			unclaimed = append(unclaimed, m)
			continue
		}
		claimed = append(claimed, claimedMsg{u: u, subs: subs})
	}
	if len(claimed) > 0 {
		// A resolved alert in the batch closes its escalations before the
		// batch's wakes go out (see Host.run): a wake merged into a card the
		// clear then closed would be lost.
		var cleared []string
		for _, cm := range claimed {
			if c, ok := supervisorflows.AlertResolvedCause(source, cm.u.Message); ok && !slices.Contains(cleared, c) {
				cleared = append(cleared, c)
			}
		}
		slices.Sort(cleared)
		h.o.Stale.PruneCleared(ctx, cleared)
		res.Cleared = cleared
		for _, cm := range claimed {
			handled := false
			for _, sub := range cm.subs {
				wakes, ok, err := sub.IncidentObserved(ctx, cm.u)
				h.route(ctx, wakes)
				res.Wakes = append(res.Wakes, wakes...)
				handled = handled || ok
				if err != nil {
					errs = append(errs, err)
				}
			}
			if handled {
				res.Processed++
			}
		}
	}
	if len(unclaimed) > 0 {
		r, err := h.ingestAlertsFlow(ctx, source, src, unclaimed)
		res.Processed += r.Processed
		res.Wakes = append(res.Wakes, r.Wakes...)
		for _, c := range r.Cleared {
			if !slices.Contains(res.Cleared, c) {
				res.Cleared = append(res.Cleared, c)
			}
		}
		slices.Sort(res.Cleared)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return res, errors.Join(errs...)
}

// alertObservation is the incident-ledger view of push alert m: the alert's
// AlertsFlow key as fingerprint, its severity on the incident ladder, and the
// service the Alertmanager normalization finds in its labels.
func (h *Host) alertObservation(source, repoRef string, m supervisorflows.AlertsFeedMessage) AlertObservation {
	now := h.o.Now()
	ob := AlertObservation{
		HubRepoID: repoRef, Source: source, Fingerprint: supervisorflows.AlertIncidentFingerprint(source, m),
		Severity: supervisorflows.AlertIncidentSeverity(m), Title: cmp.Or(m.Title, "alert from "+source),
		Summary: supervisorflows.Scrub(m.Body, 512), Resolved: supervisorflows.AlertResolved(m), At: now,
	}
	if t, err := time.Parse(time.RFC3339, m.Timestamp); err == nil {
		ob.At = t
	}
	if events, err := alertEvents(source, m, now); err == nil && len(events) > 0 {
		ob.Service = events[0].Service
	}
	return ob
}

// ingestAlertsFlow runs msgs through the registered AlertsFlow.
func (h *Host) ingestAlertsFlow(ctx context.Context, source string, src config.AlertSource, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error) {
	f, ok := h.reg.Get(supervisorflows.AlertsFlowName)
	if !ok {
		return supervisorflows.AlertsIngestResult{Received: len(msgs)}, errors.New("hubsupervisor: alerts flow is not registered")
	}
	af, ok := f.(*supervisorflows.AlertsFlow)
	if !ok {
		return supervisorflows.AlertsIngestResult{Received: len(msgs)}, errors.New("hubsupervisor: registered alerts flow is not *supervisorflows.AlertsFlow")
	}
	env := supervisorflows.Env{
		Config: h.o.Config, Now: h.o.Now(), Trigger: supervisorflows.TriggerExplicit,
		Forge: h.o.Forge, Guardrails: h.o.Guardrails, Relay: h.o.Relay,
		Logf: func(format string, args ...any) {
			h.o.Log.Info(fmt.Sprintf(format, args...), "flow", supervisorflows.AlertsFlowName)
		},
	}
	res, err := af.IngestMessages(ctx, env, source, "webhook:"+source, src, msgs)
	now := h.o.Now()
	for i := range res.Wakes {
		res.Wakes[i] = res.Wakes[i].Normalize(supervisorflows.AlertsFlowName, now)
	}
	// A resolved alert in the batch closes its escalations now, before the
	// batch's wakes go out (see run).
	h.o.Stale.PruneCleared(ctx, res.Cleared)
	h.route(ctx, res.Wakes)
	return res, err
}

// IngestSecurityFindings persists a batch of scrubbed security findings for
// hubRepoID into the registered SecurityFlow's store and runs an immediate
// security triage pass so P0 secret leaks and high+ CVEs are contained/triaged
// without waiting for the next periodic tick.
func (h *Host) IngestSecurityFindings(ctx context.Context, hubRepoID, source string, findings []security.Finding) (SecurityIngestResult, error) {
	if len(findings) > security.MaxFindingsPerBatch {
		return SecurityIngestResult{Received: len(findings)}, security.ErrTooManyFindings
	}
	f, ok := h.reg.Get(supervisorflows.SecurityFlowName)
	if !ok {
		return SecurityIngestResult{Received: len(findings)}, errors.New("hubsupervisor: security flow is not registered")
	}
	sf, ok := f.(*supervisorflows.SecurityFlow)
	if !ok {
		return SecurityIngestResult{Received: len(findings)}, errors.New("hubsupervisor: registered security flow is not *supervisorflows.SecurityFlow")
	}
	if sf.Store == nil {
		return SecurityIngestResult{Received: len(findings)}, errors.New("hubsupervisor: security flow store is not configured")
	}
	now := h.o.Now().UTC()
	p, hasPrincipal := hubserver.PrincipalFrom(ctx)
	isAdmin := hasPrincipal && p.Role == hubserver.RoleAdmin
	res := SecurityIngestResult{
		Received:   len(findings),
		FindingIDs: make([]string, 0, len(findings)),
	}
	for _, item := range findings {
		if (!isAdmin || item.Source == "") && source != "" {
			item.Source = source
		}
		if item.Repo == "" {
			item.Repo = hubRepoID
		}
		saved, err := hubserver.UpsertIngestedSecurityFinding(ctx, sf.Store, hubRepoID, item, now, isAdmin)
		if err != nil {
			return res, err
		}
		res.Stored++
		res.FindingIDs = append(res.FindingIDs, saved.FindingID)
	}
	if err := h.RunFlow(ctx, supervisorflows.SecurityFlowName); err != nil {
		h.o.Log.Warn("security triage after ingest failed",
			"repo", hubRepoID, "source", source, "err", security.ScrubText(err.Error(), 256))
	}
	return res, nil
}

// ApprovalDecided runs the flow waiting on a decided approval; it is the
// Hub's ApprovalDecided hook. A deploy decision runs the deploy flow now
// rather than on its next tick. A release-plan-approve or release-promote
// decision is applied by the release pipeline manager; an incident-remediate
// decision, approved or rejected, by the incident engine (WatcherCoordinator).
// An approved promotion then runs the release PR manager at once, so the
// Release Please PR of the promoted head is no longer held. It runs synchronously, the whole deploy
// included, so a caller on a request path should dispatch it asynchronously.
func (h *Host) ApprovalDecided(ctx context.Context, a hubstore.Approval) {
	if h.incidentApproval(a) {
		h.o.Incidents.ApprovalDecided(ctx, a)
		return
	}
	if h.releaseApproval(a) {
		h.logRun(ReleasePipelineFlowName, h.releaseApprovalDecided(ctx, a))
		return
	}
	if a.Kind != supervisorflows.DeployCardKind {
		return
	}
	if _, ok := h.reg.Get(supervisorflows.DeployFlowName); ok {
		h.logRun(supervisorflows.DeployFlowName, h.RunFlow(ctx, supervisorflows.DeployFlowName))
	}
}

func (h *Host) run(ctx context.Context, name, trigger string) error {
	f, ok := h.reg.Get(name)
	if !ok {
		return fmt.Errorf("%w: %s", supervisorflows.ErrUnknownFlow, name)
	}
	timeout := DefaultRunTimeout
	if tf, ok := f.(supervisorflows.TimeoutFlow); ok && tf.RunTimeout() > 0 {
		timeout = tf.RunTimeout()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := h.env(name, trigger)
	var tc *tickCounters
	if h.o.Counters != nil {
		// A store that cannot be read skips the run rather than letting
		// every budget read as spent.
		if _, err := h.o.Counters.Store.GetCounter(ctx, "hubsupervisor:probe"); err != nil {
			return fmt.Errorf("flow %s: reset counters unavailable: %w", name, err)
		}
		tc = &tickCounters{c: h.o.Counters, ctx: ctx}
		env.Counters = tc
	}
	rep, err := h.reg.RunReport(ctx, name, env)
	if tc != nil && tc.err != nil {
		h.o.Log.Warn("supervisor flow read a reset counter it could not load; budgets read as spent", "flow", name, "err", tc.err)
	}
	// The run settles the open escalations before its wakes go out, as the
	// runner does for its local flows: the supervisor merges a wake into an
	// open card at once, but the hub sees the merged key only on the
	// supervisor's next state push, so a prune after the route would close
	// the card that just took the wake. Pruned first, the old card closes
	// and the wake opens a fresh one.
	//
	// The causes the run reported gone (an alert resolved or quiet past its
	// window) close their escalations.
	h.o.Stale.PruneCleared(ctx, rep.Cleared)
	if lf, ok := f.(supervisorflows.LevelFlow); ok && err == nil {
		// A successful run that no longer reports a level condition closes
		// its escalation, except where the run could not look
		// (rep.Unobserved).
		h.o.Stale.PruneLevel(ctx, name, lf.LevelKinds(), rep)
	}
	h.route(ctx, rep.Wakes)
	if name == supervisorflows.DevOpsFlowName {
		h.o.DevOps.changed()
	}
	return err
}

// env is the Env of one run of flow name.
func (h *Host) env(name, trigger string) supervisorflows.Env {
	return supervisorflows.Env{
		Config: h.o.Config, Now: h.o.Now(), Trigger: trigger, Forge: h.o.Forge, Guardrails: h.o.Guardrails,
		Relay: h.o.Relay,
		Logf:  func(format string, args ...any) { h.o.Log.Info(fmt.Sprintf(format, args...), "flow", name) },
	}
}

// WatchReleases runs the release-train watcher once and routes its wakes. It
// waits, until ctx ends, for a watcher run already in flight.
func (h *Host) WatchReleases(ctx context.Context) error {
	if h.o.Watcher == nil {
		return nil
	}
	if err := h.acquire(ctx, ReleaseTrainFlowName); err != nil {
		return err
	}
	defer h.release(ReleaseTrainFlowName)
	return h.watchReleases(ctx)
}

func (h *Host) watchReleases(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	wakes, err := h.o.Watcher.Tick(ctx)
	now := h.o.Now()
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(ReleaseTrainFlowName, now)
	}
	h.route(ctx, wakes)
	return err
}

// SyncBranches runs the branch syncer once and routes its wakes. It waits,
// until ctx ends, for a syncer run already in flight.
func (h *Host) SyncBranches(ctx context.Context) error {
	if h.o.BranchSync == nil {
		return nil
	}
	if err := h.acquire(ctx, BranchSyncFlowName); err != nil {
		return err
	}
	defer h.release(BranchSyncFlowName)
	return h.syncBranches(ctx)
}

func (h *Host) syncBranches(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	wakes, err := h.o.BranchSync.Tick(ctx)
	now := h.o.Now()
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(BranchSyncFlowName, now)
	}
	h.route(ctx, wakes)
	return err
}

// incidentApproval reports whether a is an incident-remediate card the hosted
// incident engine decides.
func (h *Host) incidentApproval(a hubstore.Approval) bool {
	return h.o.Incidents != nil && a.Kind == IncidentRemediateKind
}

// releaseApproval reports whether a is a release approval a hosted manager
// handles: a release pipeline card, or a release control card.
func (h *Host) releaseApproval(a hubstore.Approval) bool {
	return (h.o.ReleasePipeline != nil && (a.Kind == releaseplan.PlanApproveKind || a.Kind == releaseplan.PromoteKind)) ||
		(h.o.ReleaseControl != nil && a.Kind == ReleaseControlApproveKind)
}

func (h *Host) releaseApprovalDecided(ctx context.Context, a hubstore.Approval) error {
	var err error
	if h.o.ReleasePipeline != nil && a.Kind != ReleaseControlApproveKind {
		if err = h.acquire(ctx, ReleasePipelineFlowName); err != nil {
			return err
		}
		var (
			promoted bool
			wakes    []supervisorflows.WakeException
		)
		promoted, wakes, err = h.o.ReleasePipeline.ApprovalDecided(ctx, a)
		h.release(ReleasePipelineFlowName)
		h.routeNormalized(ctx, ReleasePipelineFlowName, wakes)
		if promoted {
			err = errors.Join(err, h.SyncReleasePRs(ctx))
		}
	}
	// A decided plan, promote or contents card can move a release run.
	return errors.Join(err, h.SyncReleaseControl(ctx))
}

// SyncReleaseControl runs the release controller once and routes its wakes.
// It waits, until ctx ends, for a controller run already in flight.
func (h *Host) SyncReleaseControl(ctx context.Context) error {
	if h.o.ReleaseControl == nil {
		return nil
	}
	if err := h.acquire(ctx, ReleaseRunFlowName); err != nil {
		return err
	}
	defer h.release(ReleaseRunFlowName)
	return h.syncReleaseControl(ctx)
}

func (h *Host) syncReleaseControl(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	rep, err := h.o.ReleaseControl.TickReport(ctx)
	// The pass closes, before its wakes go out (as Host.run does), the run
	// escalations no run stands behind any more: a released, cancelled or
	// resumed run's sev1 is cause_gone. A repository whose pass failed is
	// unobserved and keeps its escalations.
	h.o.Stale.PruneLevel(ctx, ReleaseRunFlowName, ReleaseRunLevelKinds, rep)
	h.routeNormalized(ctx, ReleaseRunFlowName, rep.Wakes)
	return err
}

// SyncReleasePipeline runs the release pipeline manager once and routes its
// wakes. It waits, until ctx ends, for a manager run already in flight.
func (h *Host) SyncReleasePipeline(ctx context.Context) error {
	if h.o.ReleasePipeline == nil {
		return nil
	}
	if err := h.acquire(ctx, ReleasePipelineFlowName); err != nil {
		return err
	}
	defer h.release(ReleasePipelineFlowName)
	return h.syncReleasePipeline(ctx)
}

func (h *Host) syncReleasePipeline(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	wakes, err := h.o.ReleasePipeline.Tick(ctx)
	h.routeNormalized(ctx, ReleasePipelineFlowName, wakes)
	return err
}

// ReconcileReleaseQualification applies a newly synced qualification to planID
// under the ReleasePipelineFlowName run slot and routes any wakes it produces.
// When a release pipeline run already holds the slot it returns nil without
// waiting; the in-flight run or next periodic tick reconciles the plan.
func (h *Host) ReconcileReleaseQualification(ctx context.Context, repo hubstore.Repo, planID string) error {
	if h.o.ReleasePipeline == nil {
		return nil
	}
	if !h.tryAcquire(ReleasePipelineFlowName) {
		return nil
	}
	defer h.release(ReleasePipelineFlowName)
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	wakes, err := h.o.ReleasePipeline.ReconcilePlanQualification(ctx, repo, planID)
	h.routeNormalized(ctx, ReleasePipelineFlowName, wakes)
	return err
}

// errNoReleasePipeline is returned by the soak handlers when no release
// pipeline is hosted.
var errNoReleasePipeline = errors.New("hubsupervisor: the release pipeline is not hosted")

// HandleSoakFailure handles a failed Ring 1 production soak (the Hub's
// soak-result route): rollback via lgw5, release_hold and patch-only, the
// queued plans frozen, a repro-first fix bead drained, and the urgent
// release-soak-freeze wake routed. It waits for a manager run in flight.
func (h *Host) HandleSoakFailure(ctx context.Context, hubRepoID, promoID, reason string) (SoakFailureOutcome, error) {
	if h.o.ReleasePipeline == nil {
		return SoakFailureOutcome{PromoID: promoID}, errNoReleasePipeline
	}
	if err := h.acquire(ctx, ReleasePipelineFlowName); err != nil {
		return SoakFailureOutcome{PromoID: promoID}, err
	}
	out, wakes, err := h.o.ReleasePipeline.HandleSoakFailure(ctx, hubRepoID, promoID, reason)
	h.release(ReleasePipelineFlowName)
	h.routeNormalized(ctx, ReleasePipelineFlowName, wakes)
	return out, err
}

// HandleSoakHealthy records a healthy Ring 1 soak: Ring 2 opens and the plan
// is released. It waits for a manager run in flight.
func (h *Host) HandleSoakHealthy(ctx context.Context, hubRepoID, promoID string) error {
	if h.o.ReleasePipeline == nil {
		return errNoReleasePipeline
	}
	if err := h.acquire(ctx, ReleasePipelineFlowName); err != nil {
		return err
	}
	wakes, err := h.o.ReleasePipeline.HandleSoakHealthy(ctx, hubRepoID, promoID)
	h.release(ReleasePipelineFlowName)
	h.routeNormalized(ctx, ReleasePipelineFlowName, wakes)
	return err
}

// routeNormalized normalizes wakes with flow and routes them.
func (h *Host) routeNormalized(ctx context.Context, flow string, wakes []supervisorflows.WakeException) {
	now := h.o.Now()
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(flow, now)
	}
	h.route(ctx, wakes)
}

// SyncReleasePRs runs the release PR manager once and routes its wakes. It
// waits, until ctx ends, for a manager run already in flight.
func (h *Host) SyncReleasePRs(ctx context.Context) error {
	if h.o.ReleasePRs == nil {
		return nil
	}
	if err := h.acquire(ctx, ReleasePRsFlowName); err != nil {
		return err
	}
	defer h.release(ReleasePRsFlowName)
	return h.syncReleasePRs(ctx)
}

func (h *Host) syncReleasePRs(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	wakes, err := h.o.ReleasePRs.Tick(ctx)
	now := h.o.Now()
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(ReleasePRsFlowName, now)
	}
	h.route(ctx, wakes)
	return err
}

func releaseOwnerStoreFrom(o Options) ReleaseOwnerStore {
	if o.Stale != nil {
		if s, ok := o.Stale.Repos.(ReleaseOwnerStore); ok {
			return s
		}
	}
	if o.Watcher != nil {
		if s, ok := o.Watcher.Store.(ReleaseOwnerStore); ok {
			return s
		}
	}
	if o.ReleasePRs != nil {
		if s, ok := o.ReleasePRs.Store.(ReleaseOwnerStore); ok {
			return s
		}
	}
	if o.BranchSync != nil {
		if s, ok := o.BranchSync.Store.(ReleaseOwnerStore); ok {
			return s
		}
	}
	if o.Counters != nil {
		if s, ok := o.Counters.Store.(ReleaseOwnerStore); ok {
			return s
		}
	}
	return nil
}

// CheckReleaseOwners checks every repository's release owner record once and
// raises one release-owner-idle escalation for any admin owner that has been
// inactive for at least ReleaseOwnerIdleAfter.
func (h *Host) CheckReleaseOwners(ctx context.Context) error {
	if h.o.ReleaseOwners == nil {
		return nil
	}
	if err := h.acquire(ctx, ReleaseOwnerFlowName); err != nil {
		return err
	}
	defer h.release(ReleaseOwnerFlowName)
	return h.checkReleaseOwners(ctx)
}

func (h *Host) checkReleaseOwners(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, DefaultRunTimeout)
	defer cancel()
	repos, err := h.o.ReleaseOwners.ListRepos(ctx)
	if err != nil {
		return err
	}
	now := h.o.Now()
	var (
		wakes []supervisorflows.WakeException
		errs  []error
	)
	for _, repo := range repos {
		owner, err := h.o.ReleaseOwners.GetReleaseOwner(ctx, repo.HubRepoID)
		switch {
		case errors.Is(err, hubstore.ErrNotFound):
			h.clearOwnerIdle(repo.HubRepoID)
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("release owner %s: %w", repo.HubRepoID, err))
			continue
		case owner.OwnerRole != hubserver.RoleAdmin:
			h.clearOwnerIdle(repo.HubRepoID)
			continue
		}
		lastActive := owner.LastActiveAt
		if lastActive.IsZero() {
			lastActive = owner.TakenAt
		}
		if lastActive.IsZero() {
			continue
		}
		idleFor := now.Sub(lastActive)
		if idleFor < h.o.ReleaseOwnerIdleAfter {
			h.clearOwnerIdle(repo.HubRepoID)
			continue
		}
		idleKey := fmt.Sprintf("%s|%d|%d", owner.OwnerName, owner.Generation, lastActive.UnixNano())
		if !h.markOwnerIdle(repo.HubRepoID, idleKey) {
			continue
		}
		w := supervisorflows.WakeException{
			Flow:     ReleaseOwnerFlowName,
			Kind:     WakeReleaseOwnerIdle,
			Severity: supervisorflows.WakeEscalate,
			Repo:     repo.HubRepoID,
			Target:   repo.HubRepoID,
			Summary: supervisorflows.Scrub(
				fmt.Sprintf("release ownership for %s held by %s has been idle for %s", repo.HubRepoID, owner.OwnerName, idleFor.Truncate(time.Minute)),
				400,
			),
			Facts: map[string]any{
				"owner_name":     owner.OwnerName,
				"owner_role":     owner.OwnerRole,
				"taken_at":       owner.TakenAt.UTC().Format(time.RFC3339),
				"last_active_at": lastActive.UTC().Format(time.RFC3339),
				"idle_hours":     int(idleFor / time.Hour),
				"generation":     owner.Generation,
				"prs":            owner.PRs,
				"epics":          owner.Epics,
				"note":           owner.Note,
			},
			DedupKey: strings.Join([]string{
				ReleaseOwnerFlowName,
				WakeReleaseOwnerIdle,
				repo.HubRepoID,
				strconv.FormatInt(owner.Generation, 10),
				strconv.FormatInt(lastActive.Unix(), 10),
			}, "|"),
		}
		wakes = append(wakes, w.Normalize(ReleaseOwnerFlowName, now))
	}
	h.route(ctx, wakes)
	return errors.Join(errs...)
}

func (h *Host) clearOwnerIdle(hubRepoID string) {
	h.mu.Lock()
	delete(h.ownerIdleNotified, hubRepoID)
	h.mu.Unlock()
}

func (h *Host) markOwnerIdle(hubRepoID, idleKey string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ownerIdleNotified[hubRepoID] == idleKey {
		return false
	}
	h.ownerIdleNotified[hubRepoID] = idleKey
	return true
}

// route delivers normalized wakes, handing approved deploys to the deploy
// runner first.
func (h *Host) route(ctx context.Context, wakes []supervisorflows.WakeException) {
	now := h.o.Now()
	for _, e := range wakes {
		if h.o.Deploy != nil && e.Flow == supervisorflows.DeployFlowName && e.Kind == supervisorflows.WakeDeployExec {
			handled, follow := h.o.Deploy.run(ctx, e)
			if handled {
				for _, f := range follow {
					h.send(ctx, f.Normalize(supervisorflows.DeployFlowName, now))
				}
				continue
			}
		}
		h.send(ctx, e)
	}
}

// WakeOf is the SupervisorWake of a normalized exception: its details_json is
// the whole bounded exception (schema, severity, facts, dedup key).
func WakeOf(e supervisorflows.WakeException) *hubpb.SupervisorWake {
	details, err := json.Marshal(e)
	if err != nil {
		details = []byte("{}")
	}
	return &hubpb.SupervisorWake{
		Flow: e.Flow, Kind: e.Kind, HubRepoId: e.Repo, Target: e.Target, Summary: e.Summary, DetailsJson: string(details),
	}
}

// EmitWake normalizes e (keeping its flow, or "hub" when unset) and delivers
// it to the connected supervisor, or buffers it for Replay when none is
// attached.
func (h *Host) EmitWake(ctx context.Context, e supervisorflows.WakeException) {
	flow := e.Flow
	if flow == "" {
		flow = "hub"
	}
	h.send(ctx, e.Normalize(flow, h.o.Now()))
}

func (h *Host) send(ctx context.Context, e supervisorflows.WakeException) {
	w := WakeOf(e)
	if h.deliver(ctx, w) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, p := range h.pending {
		if p.key == e.DedupKey {
			h.pending = append(h.pending[:i], h.pending[i+1:]...)
			break
		}
	}
	h.pending = append(h.pending, pendingWake{key: e.DedupKey, wake: w})
	if len(h.pending) > maxUndelivered {
		h.pending = h.pending[len(h.pending)-maxUndelivered:]
	}
}

func (h *Host) deliver(ctx context.Context, w *hubpb.SupervisorWake) bool {
	if h.o.Sink == nil {
		return false
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wakeSendTimeout)
	defer cancel()
	n, err := h.o.Sink.SendSupervisorWake(sctx, w)
	if err != nil {
		h.o.Log.Debug("supervisor wake not delivered", "flow", w.GetFlow(), "kind", w.GetKind(), "err", err)
	}
	return err == nil && n > 0
}

// Replay re-sends the wakes no supervisor received, oldest first, and keeps
// those still undelivered; call it when a supervisor connects. It returns how
// many were delivered.
func (h *Host) Replay(ctx context.Context) int {
	h.mu.Lock()
	pending := h.pending
	h.pending = nil
	h.mu.Unlock()
	sent := 0
	var keep []pendingWake
	for _, p := range pending {
		if h.deliver(ctx, p.wake) {
			sent++
			continue
		}
		keep = append(keep, p)
	}
	h.mu.Lock()
	h.pending = append(keep, h.pending...)
	if len(h.pending) > maxUndelivered {
		h.pending = h.pending[len(h.pending)-maxUndelivered:]
	}
	h.mu.Unlock()
	return sent
}

// Undelivered is the wakes kept for Replay, oldest first.
func (h *Host) Undelivered() []*hubpb.SupervisorWake {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*hubpb.SupervisorWake, 0, len(h.pending))
	for _, p := range h.pending {
		out = append(out, p.wake)
	}
	return out
}
