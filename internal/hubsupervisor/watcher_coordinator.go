package hubsupervisor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/watcher"
)

// The WatcherCoordinator is the hub's incident engine. It schedules the
// configured patrol checks as WatchJobs, folds their results and every push
// alert into hub_incidents, and runs the SRE controls around them:
// maintenance silences, blast-radius correlation over [watcher.topology],
// Tier 0 recent-change correlation, approval-gated Tier 1 remediation with
// cooldown, backoff, attempt window and circuit breaker, deduplicated Tier 2
// beads, the [watcher.postmortem] toil loop and the [watcher.self_monitor]
// self-incidents. Outbound notifications go through a NotifierHub.

// Names the coordinator uses.
const (
	// IncidentRemediateKind is the hub_approvals kind of a Tier 1 card.
	IncidentRemediateKind = "incident-remediate"
	// WatcherFlowName is the coordinator's wake flow and Host run slot.
	WatcherFlowName = "watcher"
	// WakeIncidentEscalated tells the supervisor an incident reached Tier 2.
	WakeIncidentEscalated = "incident-escalated"
	// WakeIncidentPostmortem asks the supervisor to enrich a postmortem bead.
	WakeIncidentPostmortem = "incident-postmortem"
	// WakeIncidentResolvedRecheck asks the supervisor to recheck a needs-human
	// bead linked to a resolved incident and close it if recovered.
	WakeIncidentResolvedRecheck = "incident-resolved-recheck"
	// IncidentActor is the actor of the coordinator's own events.
	IncidentActor = "lotan-watcher"
	// DefaultWatcherTick is how often Host runs the coordinator.
	DefaultWatcherTick = 15 * time.Second
	// AuditIncidentRemediate is the hub_action_audit action of a Tier 1
	// dispatch or refusal.
	AuditIncidentRemediate = "incident.remediate"
)

// Incident statuses (hub_incidents.status).
const (
	incidentOpen             = "open"
	incidentAwaitingApproval = "awaiting_approval"
	incidentRemediating      = "remediating"
	incidentResolved         = "resolved"
	incidentSuppressed       = "suppressed"
	incidentEscalated        = "escalated"
)

// Incident action statuses (hub_incident_actions.status).
const (
	actionPendingApproval = "pending_approval"
	actionApproved        = "approved"
	actionRejected        = "rejected"
	actionDispatched      = "dispatched"
	actionSucceeded       = "succeeded"
	actionFailed          = "failed"
	actionSuppressed      = "suppressed"
	actionCooldownBlocked = "cooldown_blocked"
	actionCircuitOpen     = "circuit_open"
)

// Bounds of what the coordinator stores.
const (
	maxRecentChanges   = 50
	maxEvidenceBytes   = watcher.MaxEvidenceBytes
	maxBeadDescription = 8 << 10
)

// hubChangeActions are the hub_action_audit actions that count as recent
// changes (deploys and merges), read with zero new egress.
var hubChangeActions = []string{"deploy.exec", "deploy.rollback", "pr.merge", "pr.closeout", "release_pr.merge", "release_plan.promote"}

// WatcherSettings is the coordinator's [watcher] configuration.
type WatcherSettings struct {
	// Enabled turns on patrols and self-monitoring; the incident ledger, alert
	// ingest, approvals and notifications work either way.
	Enabled              bool
	DefaultCheckInterval time.Duration
	JobTimeout           time.Duration
	ChangeLookback       time.Duration
	ChangeProviders      []string
	SilenceProvider      string
	SelfMonitor          WatcherSelfMonitor
	Postmortem           WatcherPostmortem
	Topology             WatcherTopology
	Providers            map[string]WatchProvider
	Checks               map[string]WatchCheck
	Remediations         map[string]WatchRemediation
}

// WatcherSelfMonitor is [watcher.self_monitor].
type WatcherSelfMonitor struct {
	Enabled              bool
	RunnerOfflineAfter   time.Duration
	CheckStaleMultiplier int
}

// WatcherPostmortem is [watcher.postmortem].
type WatcherPostmortem struct {
	Enabled             bool
	OnSeverities        []string
	RecurrenceThreshold int
	RecurrenceWindow    time.Duration
	AutoFileBead        bool
	BeadLabels          []string
}

// WatcherTopology is [watcher.topology]: each service's direct dependencies.
type WatcherTopology struct {
	StormWindow time.Duration
	Services    map[string][]string
}

// WatchProvider is one [watcher.providers.<name>].
type WatchProvider struct {
	Plugin     string
	RunnerTags []string
	Endpoint   string
	SecretRef  string
	TagPrefix  string
	Timeout    time.Duration
	Params     map[string]any
}

// WatchCheck is one [watcher.checks.<name>].
type WatchCheck struct {
	Enabled          bool
	Repo             string
	Service          string
	Plugin           string
	Provider         string
	RunnerTags       []string
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold int
	Severity         string
	RunbookRef       string
	Remediation      string
	Params           map[string]any
}

// WatchRemediation is one [watcher.remediations.<name>] Tier 1 playbook.
type WatchRemediation struct {
	Enabled    bool
	Repo       string
	Plugin     string
	Provider   string
	Action     string
	RunnerTags []string
	// Unattended is true only for an explicit require_approval = false: the
	// zero value keeps every playbook approval-gated.
	Unattended             bool
	Cooldown               time.Duration
	BackoffMultiplier      int
	MaxAttemptsPerWindow   int
	AttemptWindow          time.Duration
	CircuitBreakerDuration time.Duration
	Timeout                time.Duration
	RunbookRef             string
	FixedParams            map[string]any
	AllowedParams          watcher.ParamSchema
}

// WatcherStore is the hub store the coordinator needs.
type WatcherStore interface {
	hubstore.IncidentStore
	RepoStore
	PutApproval(ctx context.Context, a hubstore.Approval) (hubstore.Approval, error)
	GetApproval(ctx context.Context, approvalID string) (hubstore.Approval, error)
	ListApprovals(ctx context.Context, f hubstore.ApprovalFilter) ([]hubstore.Approval, error)
	WithdrawApproval(ctx context.Context, approvalID, by, note string, now time.Time) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
	ListAudit(ctx context.Context, f hubstore.AuditFilter) ([]hubstore.AuditEntry, error)
	ListDeploySoaks(ctx context.Context, hubRepoID string, limit int) ([]hubstore.DeploySoak, error)
}

var _ WatcherStore = hubstore.Store(nil)

// WatchJobDispatcher is the dispatcher the coordinator sends jobs through;
// *WatchDispatcher implements it.
type WatchJobDispatcher interface {
	Dispatch(ctx context.Context, req WatchRequest) (WatchJobRef, error)
	MatchingRunners(repoName, plugin string, tags []string) int
	AvailableRunners(repoName, plugin string, tags []string) int
	Sweep(ctx context.Context)
	SetOutcomeHandler(fn func(ctx context.Context, o WatchOutcome))
}

var _ WatchJobDispatcher = (*WatchDispatcher)(nil)

// IncidentBeadSpec is a Tier 2 or postmortem bead to file, or to update when
// an unfinished bead already carries DedupLabel.
type IncidentBeadSpec struct {
	Title       string
	Description string
	Priority    int
	Labels      []string
	// DedupLabel identifies the one bead of this incident (or postmortem).
	DedupLabel string
	// Update is the comment added to the existing bead instead of filing.
	Update string
}

// IncidentBeads files the coordinator's deduplicated beads.
type IncidentBeads interface {
	// FileIncidentBead returns the unfinished bead carrying spec.DedupLabel
	// (commenting spec.Update on it) or files a new one.
	FileIncidentBead(ctx context.Context, hubRepoID string, spec IncidentBeadSpec) (id string, created bool, err error)
}

// IncidentBeadReconciliation summarizes how a resolved incident's linked bead
// was reconciled.
type IncidentBeadReconciliation struct {
	// Found is true when the linked bead was still open in the tracker.
	Found bool
	// Closed is true when an auto-filed non-needs-human bead was auto-closed.
	Closed bool
	// NeedsHuman is true when the bead carries needs-human (kept open with a
	// resolution comment so a recheck can be triggered).
	NeedsHuman bool
}

// IncidentBeadReconciler is optionally implemented by IncidentBeads backends
// that reconcile a linked bead when its incident resolves.
type IncidentBeadReconciler interface {
	ReconcileResolvedBead(ctx context.Context, hubRepoID, beadID, note, closeReason string) (IncidentBeadReconciliation, error)
}

// IncidentBeadTracker is the Dolt tracker subset DoltIncidentBeads uses;
// *doltbeads.Client implements it.
type IncidentBeadTracker interface {
	Unfinished() ([]beads.Record, error)
	Create(req doltbeads.CreateBeadRequest) (beads.Record, error)
	Comment(beadID, text string) error
}

var _ IncidentBeadTracker = (*doltbeads.Client)(nil)

// DoltIncidentBeads files incident beads in each repository's Dolt tracker.
type DoltIncidentBeads struct {
	Repos    RepoStore
	Trackers func(repo hubstore.Repo) (IncidentBeadTracker, error)
}

// FileIncidentBead implements IncidentBeads.
func (b *DoltIncidentBeads) FileIncidentBead(ctx context.Context, hubRepoID string, spec IncidentBeadSpec) (string, bool, error) {
	if b == nil || b.Trackers == nil {
		return "", false, errors.New("incident beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, hubRepoID)
	if err != nil {
		return "", false, fmt.Errorf("incident beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return "", false, fmt.Errorf("incident beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	open, err := cli.Unfinished()
	if err != nil {
		return "", false, fmt.Errorf("incident beads: %w", err)
	}
	for _, r := range open {
		if spec.DedupLabel != "" && slices.Contains(r.Labels, spec.DedupLabel) {
			if spec.Update != "" {
				if err := cli.Comment(r.ID, spec.Update); err != nil {
					return r.ID, false, fmt.Errorf("incident beads: updating %s: %w", r.ID, err)
				}
			}
			return r.ID, false, nil
		}
	}
	labels := slices.Clone(spec.Labels)
	if spec.DedupLabel != "" && !slices.Contains(labels, spec.DedupLabel) {
		labels = append(labels, spec.DedupLabel)
	}
	prio := spec.Priority
	rec, err := cli.Create(doltbeads.CreateBeadRequest{Title: spec.Title, Description: spec.Description, IssueType: "bug", Priority: &prio, Labels: labels})
	if err != nil {
		return "", false, fmt.Errorf("incident beads: creating bead: %w", err)
	}
	return rec.ID, true, nil
}

var _ IncidentBeadReconciler = (*DoltIncidentBeads)(nil)

// ReconcileResolvedBead implements IncidentBeadReconciler: comments note on an
// open linked bead, auto-closes auto-filed beads that do not carry needs-human,
// and reports needs-human beads so the coordinator can trigger a recheck wake.
func (b *DoltIncidentBeads) ReconcileResolvedBead(ctx context.Context, hubRepoID, beadID, note, closeReason string) (IncidentBeadReconciliation, error) {
	if b == nil || b.Trackers == nil {
		return IncidentBeadReconciliation{}, errors.New("incident beads: no tracker opener configured")
	}
	if !beads.ValidID(beadID) {
		return IncidentBeadReconciliation{}, fmt.Errorf("incident beads: %q is not a bead id", supervisorflows.Scrub(beadID, 64))
	}
	repo, err := resolveRepo(ctx, b.Repos, hubRepoID)
	if err != nil {
		return IncidentBeadReconciliation{}, fmt.Errorf("incident beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return IncidentBeadReconciliation{}, fmt.Errorf("incident beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	open, err := cli.Unfinished()
	if err != nil {
		return IncidentBeadReconciliation{}, fmt.Errorf("incident beads: %w", err)
	}
	idx := slices.IndexFunc(open, func(r beads.Record) bool { return r.ID == beadID })
	if idx < 0 {
		return IncidentBeadReconciliation{}, nil
	}
	rec := open[idx]
	if note != "" {
		if err := cli.Comment(beadID, note); err != nil {
			return IncidentBeadReconciliation{Found: true}, fmt.Errorf("incident beads: commenting resolution on %s: %w", beadID, err)
		}
	}
	if supervisorflows.NeverUnattendedLabelToken(rec.Labels, []string{"needs-human"}) != "" {
		return IncidentBeadReconciliation{Found: true, NeedsHuman: true}, nil
	}
	if isAutoFiledIncidentBead(rec.Labels) {
		if closer, ok := cli.(interface {
			Close(beadID, reason string) error
		}); ok {
			if err := closer.Close(beadID, closeReason); err != nil {
				return IncidentBeadReconciliation{Found: true}, fmt.Errorf("incident beads: closing %s: %w", beadID, err)
			}
			return IncidentBeadReconciliation{Found: true, Closed: true}, nil
		}
	}
	return IncidentBeadReconciliation{Found: true}, nil
}

func isAutoFiledIncidentBead(labels []string) bool {
	for _, l := range labels {
		if l == "incident" || l == "source:watcher" || l == "alert" ||
			strings.HasPrefix(l, "incident-fp:") || strings.HasPrefix(l, "alert-fp:") || strings.HasPrefix(l, "source:") {
			return true
		}
	}
	return false
}

// WatcherCoordinatorOptions configures a WatcherCoordinator.
type WatcherCoordinatorOptions struct {
	Settings WatcherSettings
	Store    WatcherStore
	// Dispatcher sends WatchJobs; nil runs no patrol (every runner reads as
	// offline). The coordinator registers itself as its outcome handler.
	Dispatcher WatchJobDispatcher
	// Notifier delivers notifications; nil sends none.
	Notifier *NotifierHub
	// Beads files Tier 2 and postmortem beads; nil files none.
	Beads IncidentBeads
	// Wake delivers a supervisor wake; Host sets it to its EmitWake when nil.
	Wake    func(ctx context.Context, e supervisorflows.WakeException)
	Metrics *telemetry.IncidentRecorder
	// OnApprovalsChange is called with the repository after the coordinator
	// opens or withdraws an incident-remediate card (the Hub's `approvals`
	// SSE update); nil publishes nothing.
	OnApprovalsChange func(hubRepoID string)
	// Tick is Host's cadence for the coordinator; zero is DefaultWatcherTick.
	Tick time.Duration
	Now  func() time.Time
	Log  *slog.Logger
}

// WatcherCoordinator runs the incident engine; its methods are safe for
// concurrent use (one operation at a time).
type WatcherCoordinator struct {
	o       WatcherCoordinatorOptions
	started time.Time

	mu sync.Mutex
	// patrols is each check's scheduling state.
	patrols map[string]*patrolState
	// offlineSince is when a runner-tag group was first seen without a
	// connected runner.
	offlineSince map[string]time.Time
	// connected marks the runner-tag groups that have had a connected
	// runner since the coordinator started.
	connected map[string]bool
	// reevaluate holds the children unlinked from a resolved root: their next
	// observation is treated as a new episode.
	reevaluate map[string]bool
	// openGauge holds the (repo, severity, status) tuples last emitted on
	// the open-incident gauge, so a tuple that disappears is set back to 0.
	openGauge map[openKey]bool
}

type openKey struct{ repo, sev, status string }

type patrolState struct {
	last     time.Time
	inFlight bool
	// fresh is when the check last produced a real probe outcome (ok,
	// degraded, failing or suppressed); a synthesized timeout, refusal or
	// error never counts as fresh for self-monitoring.
	fresh time.Time
}

// Errors of the operator seams (the run-check and remediate routes).
var (
	// ErrCheckInFlight is returned by RunCheck while the check's previous
	// job has not finished.
	ErrCheckInFlight = errors.New("hubsupervisor: the check already has a job in flight")
	// ErrRemediationParams marks a Remediate refusal: the parameters failed
	// the playbook's allowlist.
	ErrRemediationParams = errors.New("hubsupervisor: remediation parameters refused")
	// ErrRemediationUnavailable marks a Remediate refusal: the incident has
	// no enabled Tier 1 playbook or is no longer active.
	ErrRemediationUnavailable = errors.New("hubsupervisor: incident is not remediable")
	// ErrWatcherDisabled marks an operator-seam refusal while `[watcher]
	// enabled = false`: the kill switch dispatches no WatchJob.
	ErrWatcherDisabled = errors.New("hubsupervisor: the watcher is disabled")
	// ErrIncidentResolved marks a suppress refusal: the incident is resolved.
	ErrIncidentResolved = errors.New("hubsupervisor: incident is already resolved")
)

// taggedError keeps err's text and matches the sentinel tag under errors.Is.
type taggedError struct {
	err error
	tag error
}

func (e taggedError) Error() string        { return e.err.Error() }
func (e taggedError) Unwrap() error        { return e.err }
func (e taggedError) Is(target error) bool { return target == e.tag }

func tagged(tag, err error) error { return taggedError{err: err, tag: tag} }

// AlertObservation is one push alert as the incident ledger records it.
type AlertObservation struct {
	HubRepoID   string
	Source      string
	Fingerprint string
	Service     string
	Severity    string
	Title       string
	Summary     string
	Resolved    bool
	At          time.Time
}

// IncidentChange is what one observation did to the ledger.
type IncidentChange struct {
	Incident hubstore.Incident
	// Opened is a new episode (created, reopened or re-evaluated).
	Opened   bool
	Resolved bool
	// Correlated marks a blast-radius child of an open root: its cards, beads
	// and outbound alerts are suppressed.
	Correlated bool
}

// NewWatcherCoordinator builds a coordinator and registers it as the
// dispatcher's outcome handler.
func NewWatcherCoordinator(o WatcherCoordinatorOptions) (*WatcherCoordinator, error) {
	if o.Store == nil {
		return nil, errors.New("hubsupervisor: watcher coordinator needs a store")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Tick <= 0 {
		o.Tick = DefaultWatcherTick
	}
	s := &o.Settings
	s.DefaultCheckInterval = cmp.Or(s.DefaultCheckInterval, 5*time.Minute)
	s.JobTimeout = cmp.Or(s.JobTimeout, DefaultWatchJobTimeout)
	s.ChangeLookback = cmp.Or(s.ChangeLookback, time.Hour)
	s.SelfMonitor.RunnerOfflineAfter = cmp.Or(s.SelfMonitor.RunnerOfflineAfter, 5*time.Minute)
	s.SelfMonitor.CheckStaleMultiplier = cmp.Or(s.SelfMonitor.CheckStaleMultiplier, 3)
	s.Postmortem.RecurrenceWindow = cmp.Or(s.Postmortem.RecurrenceWindow, 336*time.Hour)
	s.Topology.StormWindow = cmp.Or(s.Topology.StormWindow, 5*time.Minute)
	c := &WatcherCoordinator{
		o: o, started: o.Now(), patrols: map[string]*patrolState{}, offlineSince: map[string]time.Time{}, connected: map[string]bool{}, reevaluate: map[string]bool{},
		openGauge: map[openKey]bool{},
	}
	if o.Dispatcher != nil {
		o.Dispatcher.SetOutcomeHandler(c.HandleOutcome)
	}
	return c, nil
}

// TickInterval is Host's cadence for Tick.
func (c *WatcherCoordinator) TickInterval() time.Duration { return c.o.Tick }

// Notifier is the coordinator's NotifierHub (nil when none).
func (c *WatcherCoordinator) Notifier() *NotifierHub { return c.o.Notifier }

func (c *WatcherCoordinator) now() time.Time { return c.o.Now().UTC() }

func (c *WatcherCoordinator) wake(ctx context.Context, e supervisorflows.WakeException) {
	if c.o.Wake != nil {
		c.o.Wake(ctx, e)
	}
}

func (c *WatcherCoordinator) notify(ctx context.Context, ev NotifyEvent) {
	if c.o.Notifier == nil {
		return
	}
	if _, err := c.o.Notifier.Notify(ctx, ev); err != nil {
		c.o.Log.Warn("watcher: notification failed", "kind", ev.Kind, "err", err)
	}
}

func (c *WatcherCoordinator) event(ctx context.Context, inc hubstore.Incident, kind, summary string, detail any) {
	raw := "{}"
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil {
			raw = string(b)
		}
	}
	if err := c.o.Store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
		IncidentID: inc.IncidentID, HubRepoID: inc.HubRepoID, Kind: kind, Actor: IncidentActor,
		Summary: watcher.ScrubSummary(summary), DetailJSON: raw, OccurredAt: c.now(),
	}); err != nil {
		c.o.Log.Warn("watcher: appending an incident event failed", "incident", inc.IncidentID, "kind", kind, "err", err)
	}
}

// Tick runs one coordinator pass: watch job deadlines, restart reconciliation
// of expired remediations and of incident cards decided while their decision
// event was lost (a full Host queue or a restart), due patrols, self-monitoring, the notification
// flush and the open-incident gauge.
func (c *WatcherCoordinator) Tick(ctx context.Context) error {
	if c.o.Dispatcher != nil {
		// Outside the lock: timeouts are reported to HandleOutcome.
		c.o.Dispatcher.Sweep(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	var errs []error
	aborted, err := c.o.Store.ReconcileExpiredActions(ctx, "", now)
	errs = append(errs, err)
	for _, a := range aborted {
		c.remediationFailed(ctx, a, "remediation passed its deadline without a result; aborted, not retried")
	}
	errs = append(errs, c.reconcileDecided(ctx))
	if c.o.Settings.Enabled {
		for _, name := range slices.Sorted(maps.Keys(c.o.Settings.Checks)) {
			if chk := c.o.Settings.Checks[name]; chk.Enabled {
				errs = append(errs, c.patrol(ctx, name, chk, now))
			}
		}
		if c.o.Settings.SelfMonitor.Enabled {
			errs = append(errs, c.selfMonitor(ctx, now))
		}
	}
	errs = append(errs, c.o.Notifier.Flush(ctx), c.recordOpen(ctx))
	return errors.Join(errs...)
}

func (c *WatcherCoordinator) recordOpen(ctx context.Context) error {
	if c.o.Metrics == nil {
		return nil
	}
	open, err := c.o.Store.ListIncidents(ctx, hubstore.IncidentFilter{ActiveOnly: true})
	if err != nil {
		return err
	}
	counts := map[openKey]int64{}
	for _, in := range open {
		counts[openKey{in.HubRepoID, in.Severity, in.Status}]++
	}
	for k, n := range counts {
		c.o.Metrics.SetOpenIncidents(ctx, k.repo, k.sev, k.status, n)
	}
	// A tuple with no active incident left drops back to 0 instead of
	// reporting its last count forever.
	for k := range c.openGauge {
		if _, ok := counts[k]; !ok {
			c.o.Metrics.SetOpenIncidents(ctx, k.repo, k.sev, k.status, 0)
			delete(c.openGauge, k)
		}
	}
	for k := range counts {
		c.openGauge[k] = true
	}
	return nil
}

// reconcileDecided applies every pending_approval action whose card was
// already decided (or withdrawn, or no longer exists) through the same logic
// as ApprovalDecided; an action no longer pending is skipped there, so a late
// or repeated decision event is harmless.
func (c *WatcherCoordinator) reconcileDecided(ctx context.Context) error {
	acts, err := c.o.Store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{Status: actionPendingApproval})
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range acts {
		if a.ApprovalID == "" {
			continue
		}
		card, err := c.o.Store.GetApproval(ctx, a.ApprovalID)
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotFound):
			card = hubstore.Approval{ApprovalID: a.ApprovalID, HubRepoID: a.HubRepoID, Kind: IncidentRemediateKind,
				Status: hubstore.ApprovalWithdrawn, DecidedBy: IncidentActor, DecisionNote: "approval card no longer exists"}
		case err != nil:
			errs = append(errs, err)
			continue
		case card.Status == hubstore.ApprovalPending || card.Kind != IncidentRemediateKind:
			continue
		}
		c.applyDecision(ctx, card)
	}
	return errors.Join(errs...)
}

// repoOf resolves a configured repository ref to its hub row; an unknown ref
// keeps the ref as both id and name.
func (c *WatcherCoordinator) repoOf(ctx context.Context, ref string) hubstore.Repo {
	if repo, err := resolveRepo(ctx, c.o.Store, ref); err == nil {
		return repo
	}
	return hubstore.Repo{HubRepoID: ref, RepoName: ref}
}

func (c *WatcherCoordinator) checkTags(chk WatchCheck) []string {
	if len(chk.RunnerTags) > 0 {
		return chk.RunnerTags
	}
	return c.o.Settings.Providers[chk.Provider].RunnerTags
}

// silenceSpec is the maintenance silence query a runner makes for a job.
func (c *WatcherCoordinator) silenceSpec(repoName, service, check string) *watcher.JobSilence {
	name := c.o.Settings.SilenceProvider
	p, ok := c.o.Settings.Providers[name]
	if name == "" || !ok {
		return nil
	}
	labels := map[string]string{"repo": repoName}
	if service != "" {
		labels["service"] = service
	}
	if check != "" {
		labels["check"] = check
	}
	return &watcher.JobSilence{Provider: name, Plugin: p.Plugin, Endpoint: p.Endpoint, SecretRef: p.SecretRef, TagPrefix: p.TagPrefix, Labels: labels}
}

// patrol dispatches check name when it is due and not in flight.
func (c *WatcherCoordinator) patrol(ctx context.Context, name string, chk WatchCheck, now time.Time) error {
	st := c.patrols[name]
	if st == nil {
		st = &patrolState{}
		c.patrols[name] = st
	}
	interval := cmp.Or(chk.Interval, c.o.Settings.DefaultCheckInterval)
	if st.inFlight || (!st.last.IsZero() && now.Sub(st.last) < interval) || c.o.Dispatcher == nil {
		return nil
	}
	err := c.dispatchCheck(ctx, name, chk, st, now)
	if errors.Is(err, ErrNoWatchRunner) {
		// Self-monitoring reports the missing runners; the check stays due so
		// it runs as soon as a runner connects.
		return nil
	}
	return err
}

// dispatchCheck sends check name's probe job; ErrNoWatchRunner (wrapped)
// leaves the check due, any other failure waits an interval.
func (c *WatcherCoordinator) dispatchCheck(ctx context.Context, name string, chk WatchCheck, st *patrolState, now time.Time) error {
	repo := c.repoOf(ctx, chk.Repo)
	prov := c.o.Settings.Providers[chk.Provider]
	params := maps.Clone(prov.Params)
	if params == nil {
		params = map[string]any{}
	}
	maps.Copy(params, chk.Params)
	_, err := c.o.Dispatcher.Dispatch(ctx, WatchRequest{
		HubRepoID: repo.HubRepoID, RepoName: repo.RepoName, Kind: watcher.JobKindProbe, Plugin: chk.Plugin, Target: chk.Service,
		Tags: c.checkTags(chk), Timeout: cmp.Or(chk.Timeout, c.o.Settings.JobTimeout), Purpose: WatchPurposeProbe, Ref: name,
		Spec: watcher.JobSpec{
			Check: name, Service: chk.Service, Provider: chk.Provider, Endpoint: prov.Endpoint, SecretRef: prov.SecretRef,
			Params: params, Silence: c.silenceSpec(repo.RepoName, chk.Service, name),
		},
	})
	switch {
	case errors.Is(err, ErrNoWatchRunner):
		return fmt.Errorf("watcher: dispatching check %s: %w", name, err)
	case err != nil:
		st.last = now
		return fmt.Errorf("watcher: dispatching check %s: %w", name, err)
	}
	st.last, st.inFlight = now, true
	return nil
}

// HandleOutcome applies one watch job outcome; the dispatcher calls it.
func (c *WatcherCoordinator) HandleOutcome(ctx context.Context, o WatchOutcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var err error
	switch o.Request.Purpose {
	case WatchPurposeProbe:
		err = c.probeResult(ctx, o)
	case WatchPurposeChange:
		err = c.changeResult(ctx, o)
	case WatchPurposeDiagnose:
		err = c.diagnoseResult(ctx, o)
	case WatchPurposeRemediate:
		err = c.remediationResult(ctx, o)
	}
	if err != nil {
		c.o.Log.Warn("watcher: applying a watch job outcome failed", "purpose", o.Request.Purpose, "ref", o.Request.Ref, "err", err)
	}
}

// checkStatus maps a result status onto hub_incident_checks.status.
func checkStatus(s string) string {
	switch s {
	case "ok", "degraded", "failing", "suppressed", "error", "timeout":
		return s
	}
	return "error"
}

func incidentSeverity(s, fallback string) string {
	if severityRank(s) > 0 {
		return s
	}
	if severityRank(fallback) > 0 {
		return fallback
	}
	return "sev3"
}

func (c *WatcherCoordinator) probeResult(ctx context.Context, o WatchOutcome) error {
	name := o.Request.Ref
	st := c.patrols[name]
	if st == nil {
		st = &patrolState{}
		c.patrols[name] = st
	}
	st.inFlight = false
	chk, ok := c.o.Settings.Checks[name]
	if !ok {
		return nil
	}
	r := o.Result
	now := c.now()
	repo := hubstore.Repo{HubRepoID: o.Request.HubRepoID, RepoName: o.Request.RepoName}
	prev, _, err := c.o.Store.LatestIncidentCheck(ctx, repo.HubRepoID, name)
	if err != nil {
		return err
	}
	status := checkStatus(r.GetStatus())
	streak := prev.ConsecutiveFailures
	failing := false
	switch {
	case r.GetSilenced():
		status = "suppressed"
	case status == "failing" || status == "degraded":
		streak++
		failing = true
	case status == "ok":
		streak = 0
	}
	sev := incidentSeverity(r.GetSeverity(), chk.Severity)
	row := hubstore.IncidentCheck{
		HubRepoID: repo.HubRepoID, CheckName: name, Plugin: chk.Plugin, RunnerClientID: o.Job.ClientID, Status: status,
		Severity: sev, ConsecutiveFailures: streak, DurationMS: int64(r.GetDurationMs()),
		Summary: r.GetSummary(), EvidenceJSON: cmp.Or(r.GetEvidenceJson(), "{}"), CheckedAt: now,
	}
	if r.GetSilenced() {
		row.SuppressedBy = cmp.Or(r.GetSilenceReason(), "maintenance silence")
	}
	if realOutcome(status) {
		st.fresh = now
	}
	fp := "check:" + name
	switch {
	case status == "ok":
		if inc, err := c.o.Store.GetIncidentByFingerprint(ctx, repo.HubRepoID, fp); err == nil && active(inc) {
			row.IncidentID = inc.IncidentID
			_, _ = c.resolve(ctx, inc, "check "+name+" recovered") // logged; the check row still records
		}
	case failing && streak >= max(chk.FailureThreshold, 1):
		ch, err := c.open(ctx, hubstore.Incident{
			HubRepoID: repo.HubRepoID, Fingerprint: fp, Source: name, SourceKind: "probe", Service: chk.Service,
			CheckName: name, Severity: sev, Title: fmt.Sprintf("Check %s is %s", name, status), Summary: r.GetSummary(),
			RunbookRef: chk.RunbookRef, LastSeenAt: now,
		}, repo.RepoName)
		if err != nil {
			return err
		}
		row.IncidentID = ch.Incident.IncidentID
		switch {
		case ch.Correlated:
		case ch.Opened:
			c.diagnose(ctx, ch.Incident, repo, chk)
			if chk.Remediation != "" {
				c.evaluateRemediation(ctx, ch.Incident, repo, chk.Remediation, evidenceParams(r.GetEvidenceJson()))
			}
		case ch.Incident.Status == incidentOpen && chk.Remediation != "":
			// A still-failing open incident (Tier 1 held by cooldown, attempt
			// window or a maintenance silence) re-runs the gate, so Tier 1
			// resumes once the hold expires.
			c.evaluateRemediation(ctx, ch.Incident, repo, chk.Remediation, evidenceParams(r.GetEvidenceJson()))
		}
	}
	c.o.Metrics.RecordCheck(ctx, repo.HubRepoID, name, status, float64(r.GetDurationMs())/1000)
	return c.o.Store.AppendIncidentCheck(ctx, row)
}

// realOutcome reports whether a check status is a probe's real outcome, as
// opposed to a timeout, refusal or error the job ended with.
func realOutcome(status string) bool {
	switch status {
	case "ok", "degraded", "failing", "suppressed":
		return true
	}
	return false
}

func active(in hubstore.Incident) bool {
	return in.IncidentID != "" && in.Status != incidentResolved && in.Status != incidentSuppressed
}

// evidenceParams reads the remediation parameters a probe proposes
// (evidence.remediation_params); the playbook's ParamSchema validates them.
func evidenceParams(raw string) map[string]any {
	var ev struct {
		Params map[string]any `json:"remediation_params"`
	}
	_ = json.Unmarshal([]byte(raw), &ev)
	return ev.Params
}

// RecordAlert folds one push alert into the ledger: a firing alert opens (or
// recurs on) its incident with blast-radius and change correlation and an
// incident_opened notification; a resolved one resolves it.
func (c *WatcherCoordinator) RecordAlert(ctx context.Context, ob AlertObservation) (IncidentChange, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := ob.At
	if at.IsZero() {
		at = c.now()
	}
	repo := c.repoOf(ctx, ob.HubRepoID)
	if ob.Resolved {
		inc, err := c.o.Store.GetIncidentByFingerprint(ctx, repo.HubRepoID, ob.Fingerprint)
		if errors.Is(err, hubstore.ErrNotFound) {
			return IncidentChange{}, nil
		}
		if err != nil || !active(inc) {
			return IncidentChange{Incident: inc}, err
		}
		inc, err = c.resolve(ctx, inc, "alert "+ob.Source+" resolved")
		if err != nil {
			return IncidentChange{Incident: inc}, err
		}
		return IncidentChange{Incident: inc, Resolved: true, Correlated: inc.ParentIncidentID != ""}, nil
	}
	return c.open(ctx, hubstore.Incident{
		HubRepoID: repo.HubRepoID, Fingerprint: ob.Fingerprint, Source: ob.Source, SourceKind: "webhook",
		Service: ob.Service, Severity: incidentSeverity(ob.Severity, "sev3"), Title: watcher.ScrubSummary(ob.Title),
		Summary: watcher.ScrubSummary(ob.Summary), LastSeenAt: at.UTC(),
	}, repo.RepoName)
}

// open upserts an observation. A new episode (created, reopened, or a child
// re-evaluated after its root resolved) is correlated: under an open root it
// becomes a suppressed child; as a root it adopts recent child incidents,
// collects recent changes and notifies incident_opened.
func (c *WatcherCoordinator) open(ctx context.Context, in hubstore.Incident, repoName string) (IncidentChange, error) {
	up, err := c.o.Store.UpsertIncident(ctx, in)
	if err != nil {
		return IncidentChange{}, err
	}
	inc := up.Incident
	ch := IncidentChange{Incident: inc, Opened: up.Created || up.Reopened || c.reevaluate[inc.IncidentID]}
	delete(c.reevaluate, inc.IncidentID)
	if !ch.Opened {
		ch.Correlated = c.underOpenRoot(ctx, inc)
		return ch, nil
	}
	if root, ok := c.findRoot(ctx, inc); ok {
		if err := c.o.Store.LinkIncidentParent(ctx, inc.IncidentID, root.IncidentID, IncidentActor,
			"correlated under root incident "+root.IncidentID+" ("+root.Service+")", c.now()); err == nil {
			inc.ParentIncidentID = root.IncidentID
			ch.Incident, ch.Correlated = inc, true
			return ch, nil
		}
	}
	c.adoptChildren(ctx, inc)
	inc = c.correlateChanges(ctx, inc, repoName)
	ch.Incident = inc
	c.notify(ctx, c.incidentEvent(inc, repoName, NotifyIncidentOpened))
	return ch, nil
}

// underOpenRoot reports whether inc is linked under an active root.
func (c *WatcherCoordinator) underOpenRoot(ctx context.Context, inc hubstore.Incident) bool {
	if inc.ParentIncidentID == "" {
		return false
	}
	p, err := c.o.Store.GetIncident(ctx, inc.ParentIncidentID)
	return err == nil && active(p)
}

// dependsOn returns the transitive dependencies of service.
func (c *WatcherCoordinator) dependsOn(service string) map[string]bool {
	seen := map[string]bool{}
	stack := slices.Clone(c.o.Settings.Topology.Services[service])
	for len(stack) > 0 {
		s := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[s] {
			continue
		}
		seen[s] = true
		stack = append(stack, c.o.Settings.Topology.Services[s]...)
	}
	return seen
}

// findRoot finds the earliest active root incident of the same repository on
// one of inc's transitive dependencies.
func (c *WatcherCoordinator) findRoot(ctx context.Context, inc hubstore.Incident) (hubstore.Incident, bool) {
	if inc.Service == "" || len(c.o.Settings.Topology.Services) == 0 {
		return hubstore.Incident{}, false
	}
	deps := c.dependsOn(inc.Service)
	if len(deps) == 0 {
		return hubstore.Incident{}, false
	}
	roots, err := c.o.Store.ListIncidents(ctx, hubstore.IncidentFilter{HubRepoID: inc.HubRepoID, ActiveOnly: true, RootsOnly: true})
	if err != nil {
		return hubstore.Incident{}, false
	}
	var best hubstore.Incident
	for _, r := range roots {
		if r.IncidentID == inc.IncidentID || !deps[r.Service] {
			continue
		}
		if best.IncidentID == "" || r.FirstSeenAt.Before(best.FirstSeenAt) {
			best = r
		}
	}
	return best, best.IncidentID != ""
}

// adoptChildren links, retroactively, the active roots of services that
// depend on root's service and opened within the storm window, and withdraws
// their pending approval cards.
func (c *WatcherCoordinator) adoptChildren(ctx context.Context, root hubstore.Incident) {
	if root.Service == "" || len(c.o.Settings.Topology.Services) == 0 {
		return
	}
	since := c.now().Add(-c.o.Settings.Topology.StormWindow)
	others, err := c.o.Store.ListIncidents(ctx, hubstore.IncidentFilter{HubRepoID: root.HubRepoID, ActiveOnly: true, RootsOnly: true})
	if err != nil {
		return
	}
	for _, o := range others {
		if o.IncidentID == root.IncidentID || o.Service == "" || !c.dependsOn(o.Service)[root.Service] || !c.episodeSince(ctx, o, since) {
			continue
		}
		if err := c.o.Store.LinkIncidentParent(ctx, o.IncidentID, root.IncidentID, IncidentActor,
			"adopted under root incident "+root.IncidentID+" ("+root.Service+") within the storm window", c.now()); err != nil {
			continue
		}
		c.withdrawPending(ctx, o, "suppressed under root incident "+root.IncidentID)
	}
}

// episodeSince reports whether inc's current episode started at or after
// since: first detected then, or reopened then (first_seen_at is immutable
// across reopens).
func (c *WatcherCoordinator) episodeSince(ctx context.Context, inc hubstore.Incident, since time.Time) bool {
	if !inc.FirstSeenAt.Before(since) {
		return true
	}
	if inc.ResolvedCount == 0 {
		return false
	}
	n, err := c.o.Store.CountIncidentEventsSince(ctx, inc.IncidentID, []string{"reopened"}, since)
	return err == nil && n > 0
}

// approvalsChanged publishes the approvals change of an incident card.
func (c *WatcherCoordinator) approvalsChanged(hubRepoID string) {
	if c.o.OnApprovalsChange != nil {
		c.o.OnApprovalsChange(hubRepoID)
	}
}

// withdrawPending withdraws inc's pending Tier 1 card and suppresses its
// action, returning an awaiting incident to open.
func (c *WatcherCoordinator) withdrawPending(ctx context.Context, inc hubstore.Incident, why string) {
	acts, err := c.o.Store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{IncidentID: inc.IncidentID, Status: actionPendingApproval})
	if err != nil {
		return
	}
	now := c.now()
	for _, a := range acts {
		if a.ApprovalID != "" {
			if err := c.o.Store.WithdrawApproval(ctx, a.ApprovalID, IncidentActor, why, now); err != nil {
				if !errors.Is(err, hubstore.ErrApprovalNotPending) {
					c.o.Log.Warn("watcher: withdrawing an incident card failed", "approval", a.ApprovalID, "err", err)
				}
			} else {
				c.approvalsChanged(inc.HubRepoID)
			}
		}
		a.Status, a.ErrorMessage, a.CompletedAt = actionSuppressed, why, &now
		_ = c.o.Store.UpsertIncidentAction(ctx, a)
	}
	if len(acts) == 0 {
		return
	}
	if cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID); err == nil && cur.Status == incidentAwaitingApproval {
		cur.Status, cur.UpdatedAt = incidentOpen, now
		_ = c.o.Store.UpdateIncident(ctx, cur)
	}
}

// RecentChange is one change correlated with an incident
// (evidence_json.recent_changes).
type RecentChange struct {
	Source    string    `json:"source"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	Namespace string    `json:"namespace,omitempty"`
	Revision  string    `json:"revision,omitempty"`
	Summary   string    `json:"summary"`
	Timestamp time.Time `json:"timestamp"`
}

// correlateChanges attaches the hub's own recent deploys and merges to a new
// root incident and asks each configured ChangeProvider for its changes.
func (c *WatcherCoordinator) correlateChanges(ctx context.Context, inc hubstore.Incident, repoName string) hubstore.Incident {
	now := c.now()
	since := now.Add(-c.o.Settings.ChangeLookback)
	var changes []RecentChange
	if audit, err := c.o.Store.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: inc.HubRepoID, Since: since, Limit: 200}); err == nil {
		for _, e := range audit {
			if e.Outcome != hubstore.AuditOK || !slices.Contains(hubChangeActions, e.Action) {
				continue
			}
			changes = append(changes, RecentChange{Source: "hub", Kind: e.Action, Name: e.Target, Summary: cmp.Or(e.Reason, e.Action+" "+e.Target), Timestamp: e.At})
		}
	}
	if soaks, err := c.o.Store.ListDeploySoaks(ctx, inc.HubRepoID, 20); err == nil {
		for _, s := range soaks {
			if s.StartedAt.Before(since) {
				continue
			}
			changes = append(changes, RecentChange{Source: "hub", Kind: "deploy", Name: s.Adapter, Revision: s.DeploySHA, Summary: "deploy soak " + s.Status, Timestamp: s.StartedAt})
		}
	}
	if len(changes) > 0 {
		inc = c.mergeChanges(ctx, inc, changes, "hub")
	}
	if c.o.Dispatcher == nil {
		return inc
	}
	for _, name := range c.o.Settings.ChangeProviders {
		p, ok := c.o.Settings.Providers[name]
		if !ok {
			continue
		}
		if _, err := c.o.Dispatcher.Dispatch(ctx, WatchRequest{
			HubRepoID: inc.HubRepoID, RepoName: repoName, IncidentID: inc.IncidentID, Kind: watcher.JobKindChangeQuery,
			Plugin: p.Plugin, Target: inc.Service, Tags: p.RunnerTags, Timeout: cmp.Or(p.Timeout, c.o.Settings.JobTimeout),
			Purpose: WatchPurposeChange, Ref: inc.IncidentID,
			Spec: watcher.JobSpec{Provider: name, Service: inc.Service, Endpoint: p.Endpoint, SecretRef: p.SecretRef, Params: p.Params,
				Since: since.Format(time.RFC3339), Until: now.Format(time.RFC3339)},
		}); err != nil {
			c.o.Log.Debug("watcher: change query not dispatched", "provider", name, "incident", inc.IncidentID, "err", err)
		}
	}
	return inc
}

// mergeChanges adds changes to evidence_json.recent_changes (newest first,
// deduplicated, bounded) and logs change_correlated.
func (c *WatcherCoordinator) mergeChanges(ctx context.Context, inc hubstore.Incident, add []RecentChange, source string) hubstore.Incident {
	cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID)
	if err != nil {
		return inc
	}
	ev := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(cur.EvidenceJSON), &ev)
	var list []RecentChange
	_ = json.Unmarshal(ev["recent_changes"], &list)
	seen := map[string]bool{}
	for _, ch := range list {
		seen[ch.Source+"|"+ch.Kind+"|"+ch.Name+"|"+ch.Revision+"|"+ch.Timestamp.String()] = true
	}
	n := 0
	for _, ch := range add {
		ch.Summary = watcher.ScrubSummary(ch.Summary)
		ch.Name, ch.Revision = watcher.TruncateUTF8(ch.Name, 256), watcher.TruncateUTF8(ch.Revision, 128)
		k := ch.Source + "|" + ch.Kind + "|" + ch.Name + "|" + ch.Revision + "|" + ch.Timestamp.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		list = append(list, ch)
		n++
	}
	if n == 0 {
		return cur
	}
	slices.SortStableFunc(list, func(a, b RecentChange) int { return b.Timestamp.Compare(a.Timestamp) })
	if len(list) > maxRecentChanges {
		list = list[:maxRecentChanges]
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return cur
	}
	ev["recent_changes"] = raw
	full, err := json.Marshal(ev)
	if err != nil || len(full) > maxEvidenceBytes {
		return cur
	}
	cur.EvidenceJSON, cur.UpdatedAt = string(full), c.now()
	if err := c.o.Store.UpdateIncident(ctx, cur); err != nil {
		return inc
	}
	c.event(ctx, cur, "change_correlated", fmt.Sprintf("%d recent change(s) correlated from %s", n, source), map[string]any{"source": source, "count": n})
	return cur
}

// changeResult merges a ChangeProvider's changes into the incident.
func (c *WatcherCoordinator) changeResult(ctx context.Context, o WatchOutcome) error {
	if o.Result.GetStatus() != "ok" {
		return nil
	}
	var res watcher.ChangeQueryResult
	if err := json.Unmarshal([]byte(o.Result.GetEvidenceJson()), &res); err != nil {
		return fmt.Errorf("change query evidence: %w", err)
	}
	provider := o.Request.Spec.Provider
	add := make([]RecentChange, 0, len(res.Changes))
	for _, ch := range res.Changes {
		add = append(add, RecentChange{Source: provider, Kind: ch.Kind, Name: ch.Name, Namespace: ch.Namespace, Revision: ch.Revision, Summary: ch.Summary, Timestamp: ch.Timestamp})
	}
	if len(add) > 0 {
		c.mergeChanges(ctx, hubstore.Incident{IncidentID: o.Request.Ref}, add, provider)
	}
	return nil
}

// diagnose dispatches a check's Tier 0 diagnosis query: a Loki log query
// (params.diagnose_loki_query) through the first loki provider.
func (c *WatcherCoordinator) diagnose(ctx context.Context, inc hubstore.Incident, repo hubstore.Repo, chk WatchCheck) {
	q, _ := chk.Params["diagnose_loki_query"].(string)
	if q == "" || c.o.Dispatcher == nil {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(c.o.Settings.Providers)) {
		p := c.o.Settings.Providers[name]
		if p.Plugin != "loki" {
			continue
		}
		now := c.now()
		if _, err := c.o.Dispatcher.Dispatch(ctx, WatchRequest{
			HubRepoID: repo.HubRepoID, RepoName: repo.RepoName, IncidentID: inc.IncidentID, Kind: watcher.JobKindLogQuery,
			Plugin: p.Plugin, Target: chk.Service, Tags: p.RunnerTags, Timeout: cmp.Or(p.Timeout, c.o.Settings.JobTimeout),
			Purpose: WatchPurposeDiagnose, Ref: inc.IncidentID,
			Spec: watcher.JobSpec{Provider: name, Service: chk.Service, Endpoint: p.Endpoint, SecretRef: p.SecretRef, Query: q,
				Since: now.Add(-c.o.Settings.ChangeLookback).Format(time.RFC3339), Until: now.Format(time.RFC3339)},
		}); err != nil {
			c.o.Log.Debug("watcher: diagnosis query not dispatched", "incident", inc.IncidentID, "err", err)
		}
		return
	}
}

// diagnoseResult records a diagnosis query's scrubbed summary.
func (c *WatcherCoordinator) diagnoseResult(ctx context.Context, o WatchOutcome) error {
	inc, err := c.o.Store.GetIncident(ctx, o.Request.Ref)
	if err != nil || o.Result.GetStatus() != "ok" {
		return err
	}
	inc.Diagnosis, inc.UpdatedAt = watcher.ScrubSummary(o.Result.GetSummary()), c.now()
	if err := c.o.Store.UpdateIncident(ctx, inc); err != nil {
		return err
	}
	c.event(ctx, inc, "triaged", "Tier 0 diagnosis collected", map[string]any{"evidence_truncated": o.Result.GetTruncated()})
	return nil
}

func (c *WatcherCoordinator) incidentEvent(inc hubstore.Incident, repoName, kind string) NotifyEvent {
	fields := map[string]string{}
	if inc.CheckName != "" {
		fields["check"] = inc.CheckName
	}
	if n := changeCount(inc.EvidenceJSON); n > 0 {
		fields["recent_changes"] = strconv.Itoa(n)
	}
	if inc.BeadID != "" {
		fields["bead"] = inc.BeadID
	}
	return NotifyEvent{
		Kind: kind, Severity: inc.Severity, HubRepoID: inc.HubRepoID, RepoName: repoName, IncidentID: inc.IncidentID,
		Service: inc.Service, Title: inc.Title, Summary: inc.Summary, RunbookRef: inc.RunbookRef, Fields: fields,
		DedupKey: fmt.Sprintf("%s|%s|%d", kind, inc.IncidentID, inc.ResolvedCount),
	}
}

func changeCount(evidence string) int {
	var ev struct {
		Changes []json.RawMessage `json:"recent_changes"`
	}
	_ = json.Unmarshal([]byte(evidence), &ev)
	return len(ev.Changes)
}

// evaluateRemediation runs the Tier 1 gate of playbook for inc: parameters,
// circuit, cooldown with backoff, attempt window; then either opens one
// incident-remediate approval card (the default) or dispatches unattended.
func (c *WatcherCoordinator) evaluateRemediation(ctx context.Context, inc hubstore.Incident, repo hubstore.Repo, playbook string, proposed map[string]any) {
	pb, ok := c.o.Settings.Remediations[playbook]
	if !ok || !pb.Enabled || !c.o.Settings.Enabled {
		return
	}
	err := c.gateRemediation(ctx, inc, repo, playbook, pb, proposed, IncidentActor)
	if errors.Is(err, errTier1Circuit) {
		now := c.now()
		_ = c.o.Store.UpsertIncidentAction(ctx, hubstore.IncidentAction{
			ActionID: newWatchID(), IncidentID: inc.IncidentID, HubRepoID: inc.HubRepoID, Playbook: playbook, Plugin: pb.Plugin,
			TargetRef: cmp.Or(inc.CheckName, inc.Service, inc.Fingerprint), Tier: 1, Actor: IncidentActor, StartedAt: now,
			Status: actionCircuitOpen, ErrorMessage: "circuit open until " + inc.CircuitOpenUntil.UTC().Format(time.RFC3339), CompletedAt: &now, ParamsJSON: "{}",
		})
		c.escalate(ctx, inc, "Tier 1 "+playbook+" not attempted: its circuit is open until "+inc.CircuitOpenUntil.UTC().Format(time.RFC3339))
		return
	}
	if err != nil {
		c.o.Log.Debug("watcher: Tier 1 not started", "incident", inc.IncidentID, "playbook", playbook, "err", err)
	}
}

// errTier1Busy and errTier1Circuit explain a Tier 1 gate refusal.
var (
	errTier1Busy    = errors.New("watcher: a Tier 1 remediation is already pending or running")
	errTier1Circuit = errors.New("watcher: the incident's circuit breaker is open")
	errTier1Blocked = errors.New("watcher: Tier 1 blocked by cooldown or attempt window")
)

// gateRemediation is the Tier 1 gate shared by patrols and the manual route.
func (c *WatcherCoordinator) gateRemediation(ctx context.Context, inc hubstore.Incident, repo hubstore.Repo, playbook string, pb WatchRemediation, proposed map[string]any, actor string) error {
	now := c.now()
	if inc.Status == incidentAwaitingApproval || inc.Status == incidentRemediating {
		return errTier1Busy
	}
	if inc.CircuitOpenUntil != nil && now.Before(*inc.CircuitOpenUntil) {
		return errTier1Circuit
	}
	targetRef := cmp.Or(inc.CheckName, inc.Service, inc.Fingerprint)
	params, err := pb.AllowedParams.Validate(proposed)
	if err != nil {
		c.audit(ctx, inc.HubRepoID, actor, inc.IncidentID+":"+playbook, hubstore.AuditDenied, watcher.ScrubError(err))
		c.event(ctx, inc, "comment", "Tier 1 "+playbook+" refused: parameters failed the allowlist", map[string]any{"error": watcher.ScrubError(err)})
		return tagged(ErrRemediationParams, err)
	}
	act := hubstore.IncidentAction{
		ActionID: newWatchID(), IncidentID: inc.IncidentID, HubRepoID: inc.HubRepoID, Playbook: playbook, Plugin: pb.Plugin,
		TargetRef: targetRef, Tier: 1, Actor: actor, StartedAt: now, ParamsJSON: jsonText(params),
	}
	if latest, ok, err := c.o.Store.LatestIncidentAction(ctx, inc.HubRepoID, playbook, targetRef); err == nil && ok {
		fails, _ := c.o.Store.ConsecutiveIncidentActionFailures(ctx, inc.HubRepoID, playbook, targetRef)
		wait := backoffWait(pb.Cooldown, pb.BackoffMultiplier, fails)
		if now.Before(latest.StartedAt.Add(wait)) {
			act.Status, act.ErrorMessage, act.CompletedAt = actionCooldownBlocked, "cooldown until "+latest.StartedAt.Add(wait).Format(time.RFC3339), &now
			_ = c.o.Store.UpsertIncidentAction(ctx, act)
			return errTier1Blocked
		}
	}
	if pb.MaxAttemptsPerWindow > 0 {
		n, err := c.o.Store.CountIncidentActionsSince(ctx, inc.HubRepoID, playbook, targetRef, now.Add(-pb.AttemptWindow))
		if err == nil && n >= pb.MaxAttemptsPerWindow {
			act.Status, act.ErrorMessage, act.CompletedAt = actionCircuitOpen, "attempt window exhausted", &now
			_ = c.o.Store.UpsertIncidentAction(ctx, act)
			c.tripAndEscalate(ctx, inc, pb, fmt.Sprintf("Tier 1 %s reached %d attempt(s) in %s", playbook, n, pb.AttemptWindow))
			return errTier1Blocked
		}
	}
	if pb.Unattended {
		err := c.dispatchRemediation(ctx, inc, repo, pb, act)
		if errors.Is(err, ErrNoWatchRunner) {
			if actor == IncidentActor {
				c.failAction(ctx, inc, pb, act, "remediation not dispatched: "+err.Error())
				return nil
			}
			// An admin's request that nothing can run is refused, not
			// recorded: no action row (so no cooldown), no circuit, no
			// escalation.
			return err
		}
		return nil
	}
	c.requestApproval(ctx, inc, repo, pb, act)
	return nil
}

// tier1Held reports, without recording anything, whether the circuit,
// cooldown or attempt window would hold a Tier 1 attempt of playbook now.
func (c *WatcherCoordinator) tier1Held(ctx context.Context, inc hubstore.Incident, playbook string, pb WatchRemediation) error {
	now := c.now()
	if inc.CircuitOpenUntil != nil && now.Before(*inc.CircuitOpenUntil) {
		return errTier1Circuit
	}
	targetRef := cmp.Or(inc.CheckName, inc.Service, inc.Fingerprint)
	if latest, ok, err := c.o.Store.LatestIncidentAction(ctx, inc.HubRepoID, playbook, targetRef); err == nil && ok {
		fails, _ := c.o.Store.ConsecutiveIncidentActionFailures(ctx, inc.HubRepoID, playbook, targetRef)
		if now.Before(latest.StartedAt.Add(backoffWait(pb.Cooldown, pb.BackoffMultiplier, fails))) {
			return errTier1Blocked
		}
	}
	if pb.MaxAttemptsPerWindow > 0 {
		if n, err := c.o.Store.CountIncidentActionsSince(ctx, inc.HubRepoID, playbook, targetRef, now.Add(-pb.AttemptWindow)); err == nil && n >= pb.MaxAttemptsPerWindow {
			return errTier1Blocked
		}
	}
	return nil
}

// maxRemediationBackoff caps the backed-off Tier 1 cooldown.
const maxRemediationBackoff = 7 * 24 * time.Hour

// backoffWait is cooldown * multiplier^fails, clamped to
// [cooldown, max(cooldown, maxRemediationBackoff)] so a long failure streak
// never overflows into a negative (bypassed) wait.
func backoffWait(cooldown time.Duration, multiplier, fails int) time.Duration {
	ceiling := max(cooldown, maxRemediationBackoff)
	w := float64(cooldown) * math.Pow(float64(max(multiplier, 1)), float64(max(fails, 0)))
	if math.IsNaN(w) || w >= float64(ceiling) {
		return ceiling
	}
	return max(time.Duration(w), cooldown)
}

func jsonText(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func (c *WatcherCoordinator) audit(ctx context.Context, hubRepoID, actor, target, outcome, reason string) {
	if _, err := c.o.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: c.now(), ActorRole: "hub", ActorName: actor, HubRepoID: hubRepoID, Action: AuditIncidentRemediate,
		Target: target, Outcome: outcome, Reason: watcher.ScrubSummary(reason),
	}); err != nil {
		c.o.Log.Warn("watcher: audit failed", "target", target, "err", err)
	}
}

// requestApproval opens (once) the incident-remediate card of this attempt;
// target_ref "<incident_id>:<playbook>:<attempt>" makes a restart reuse it.
func (c *WatcherCoordinator) requestApproval(ctx context.Context, inc hubstore.Incident, repo hubstore.Repo, pb WatchRemediation, act hubstore.IncidentAction) {
	attempt := inc.RemediationAttempts + 1
	cardRef := fmt.Sprintf("%s:%s:%d", inc.IncidentID, act.Playbook, attempt)
	var card hubstore.Approval
	if pending, err := c.o.Store.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: inc.HubRepoID, Kind: IncidentRemediateKind, Status: hubstore.ApprovalPending}); err == nil {
		for _, a := range pending {
			if a.TargetRef == cardRef {
				card = a
			}
		}
	}
	if card.ApprovalID == "" {
		details := map[string]any{
			"incident_id": inc.IncidentID, "playbook": act.Playbook, "attempt": attempt, "action": pb.Action, "plugin": pb.Plugin,
			"params": json.RawMessage(act.ParamsJSON), "runbook_ref": cmp.Or(pb.RunbookRef, inc.RunbookRef), "severity": inc.Severity,
			"service": inc.Service, "recent_changes": changeCount(inc.EvidenceJSON),
		}
		var err error
		card, err = c.o.Store.PutApproval(ctx, hubstore.Approval{
			HubRepoID: inc.HubRepoID, Kind: IncidentRemediateKind, TargetRef: cardRef, CreatedAt: c.now(),
			Summary:     watcher.ScrubSummary(fmt.Sprintf("Run Tier 1 %s for %s: %s", act.Playbook, cmp.Or(inc.Service, inc.CheckName), inc.Title)),
			DetailsJSON: jsonText(details),
		})
		if err != nil {
			c.o.Log.Warn("watcher: opening an incident-remediate card failed", "incident", inc.IncidentID, "err", err)
			return
		}
		c.approvalsChanged(inc.HubRepoID)
	}
	if existing, err := c.o.Store.GetIncidentActionByApproval(ctx, card.ApprovalID); err == nil {
		act = existing
	} else {
		act.Status, act.ApprovalID = actionPendingApproval, card.ApprovalID
		if err := c.o.Store.UpsertIncidentAction(ctx, act); err != nil {
			c.o.Log.Warn("watcher: recording a pending remediation failed", "incident", inc.IncidentID, "err", err)
			return
		}
	}
	cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID)
	if err != nil {
		return
	}
	cur.Status, cur.ApprovalID, cur.UpdatedAt = incidentAwaitingApproval, card.ApprovalID, c.now()
	if err := c.o.Store.UpdateIncident(ctx, cur); err != nil {
		return
	}
	c.event(ctx, cur, "approval_requested", "Tier 1 "+act.Playbook+" awaits approval", map[string]any{"approval_id": card.ApprovalID, "playbook": act.Playbook})
	ev := c.incidentEvent(cur, repo.RepoName, NotifyApprovalPending)
	ev.ApprovalID, ev.Title = card.ApprovalID, card.Summary
	ev.DedupKey = NotifyApprovalPending + "|" + card.ApprovalID
	c.notify(ctx, ev)
}

// remediationTags are the runner tags a Tier 1 job of pb must match.
func (c *WatcherCoordinator) remediationTags(pb WatchRemediation) []string {
	if len(pb.RunnerTags) > 0 {
		return pb.RunnerTags
	}
	return c.o.Settings.Providers[pb.Provider].RunnerTags
}

// runnerFor reports whether a connected runner could take a job of playbook pb
// for repo now: it matches, is not held and has a free slot, exactly what
// Dispatch requires.
func (c *WatcherCoordinator) runnerFor(repo hubstore.Repo, pb WatchRemediation) bool {
	return c.o.Dispatcher != nil && c.o.Dispatcher.AvailableRunners(repo.RepoName, pb.Plugin, c.remediationTags(pb)) > 0
}

// dispatchRemediation sends the Tier 1 job; a send failure fails the action.
// A missing dispatcher or matching runner records nothing and returns an
// error wrapping ErrNoWatchRunner for the caller to settle.
func (c *WatcherCoordinator) dispatchRemediation(ctx context.Context, inc hubstore.Incident, repo hubstore.Repo, pb WatchRemediation, act hubstore.IncidentAction) error {
	prov := c.o.Settings.Providers[pb.Provider]
	var params map[string]any
	_ = json.Unmarshal([]byte(act.ParamsJSON), &params)
	tags := c.remediationTags(pb)
	if c.o.Dispatcher == nil {
		return fmt.Errorf("watcher: no watch dispatcher is configured: %w", ErrNoWatchRunner)
	}
	if act.Status == actionApproved {
		dispatched := act
		dispatched.Status = actionDispatched
		claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionApproved, dispatched)
		if err != nil {
			c.o.Log.Warn("watcher: claiming approved remediation for dispatch failed", "action", act.ActionID, "err", err)
			return nil
		}
		if !claimed {
			return nil
		}
		act = dispatched
	}
	ref, err := c.o.Dispatcher.Dispatch(ctx, WatchRequest{
		HubRepoID: inc.HubRepoID, RepoName: repo.RepoName, IncidentID: inc.IncidentID, Kind: watcher.JobKindRemediate,
		Plugin: pb.Plugin, Target: act.TargetRef, Tags: tags, Timeout: cmp.Or(pb.Timeout, c.o.Settings.JobTimeout),
		ApprovalID: act.ApprovalID, Purpose: WatchPurposeRemediate, Ref: act.ActionID,
		Spec: watcher.JobSpec{
			Service: inc.Service, Provider: pb.Provider, Endpoint: prov.Endpoint, SecretRef: prov.SecretRef, Action: pb.Action,
			FixedParams: pb.FixedParams, Params: params, AllowedParams: pb.AllowedParams,
			Silence: c.silenceSpec(repo.RepoName, inc.Service, inc.CheckName),
		},
	})
	if errors.Is(err, ErrNoWatchRunner) {
		return fmt.Errorf("watcher: remediation not dispatched: %w", err)
	}
	if err != nil {
		c.failAction(ctx, inc, pb, act, "remediation not dispatched: "+err.Error())
		return nil
	}
	deadline := ref.DeadlineAt
	act.Status, act.JobID, act.RunnerClientID, act.DeadlineAt = actionDispatched, ref.JobID, ref.ClientID, &deadline
	if err := c.o.Store.UpsertIncidentAction(ctx, act); err != nil {
		c.o.Log.Warn("watcher: recording a dispatched remediation failed", "action", act.ActionID, "err", err)
	}
	if cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID); err == nil {
		cur.Status, cur.RemediationAttempts, cur.UpdatedAt = incidentRemediating, cur.RemediationAttempts+1, c.now()
		_ = c.o.Store.UpdateIncident(ctx, cur)
		c.event(ctx, cur, "remediation_dispatched", "Tier 1 "+act.Playbook+" dispatched", map[string]any{"job_id": ref.JobID, "approval_id": act.ApprovalID})
	}
	c.audit(ctx, inc.HubRepoID, cmp.Or(act.Actor, IncidentActor), inc.IncidentID+":"+act.Playbook, hubstore.AuditOK, "dispatched job "+ref.JobID)
	c.o.Metrics.RecordRemediation(ctx, inc.HubRepoID, act.Playbook, actionDispatched)
	return nil
}

// failAction records a failed Tier 1 action, trips the circuit and escalates.
func (c *WatcherCoordinator) failAction(ctx context.Context, inc hubstore.Incident, pb WatchRemediation, act hubstore.IncidentAction, why string) {
	now := c.now()
	act.Status, act.ErrorMessage, act.CompletedAt = actionFailed, watcher.ScrubSummary(why), &now
	_ = c.o.Store.UpsertIncidentAction(ctx, act)
	c.event(ctx, inc, "remediation_failed", why, map[string]any{"action_id": act.ActionID})
	c.o.Metrics.RecordRemediation(ctx, inc.HubRepoID, act.Playbook, actionFailed)
	c.tripAndEscalate(ctx, inc, pb, why)
}

// tripAndEscalate opens inc's circuit for the playbook's breaker duration and
// escalates it to Tier 2.
func (c *WatcherCoordinator) tripAndEscalate(ctx context.Context, inc hubstore.Incident, pb WatchRemediation, why string) {
	now := c.now()
	if d := pb.CircuitBreakerDuration; d > 0 {
		if err := c.o.Store.TripIncidentCircuit(ctx, inc.IncidentID, now.Add(d), IncidentActor, why, now); err != nil {
			c.o.Log.Warn("watcher: tripping a circuit failed", "incident", inc.IncidentID, "err", err)
		}
	}
	c.escalate(ctx, inc, why)
}

// remediationResult applies a Tier 1 job's outcome: PreCheck, Execute and
// PostVerify all passing resolves the incident; anything else trips the
// circuit and escalates. An action no longer dispatched (aborted at its
// deadline) ignores a late result.
func (c *WatcherCoordinator) remediationResult(ctx context.Context, o WatchOutcome) error {
	act, err := c.o.Store.GetIncidentAction(ctx, o.Request.Ref)
	if err != nil {
		return err
	}
	if act.Status != actionDispatched {
		return nil
	}
	inc, err := c.o.Store.GetIncident(ctx, act.IncidentID)
	if err != nil {
		return err
	}
	r := o.Result
	now := c.now()
	pre, post := r.GetPreCheckPassed(), r.GetPostVerifyPassed()
	act.PreCheckOK, act.PostVerifyOK, act.CompletedAt = &pre, &post, &now
	act.ResultJSON = jsonText(map[string]any{"status": r.GetStatus(), "summary": r.GetSummary(), "error": r.GetError()})
	pb := c.o.Settings.Remediations[act.Playbook]
	switch {
	case r.GetSilenced() || r.GetStatus() == "suppressed":
		act.Status, act.ErrorMessage = actionSuppressed, cmp.Or(r.GetSilenceReason(), "maintenance silence")
		if err := c.o.Store.UpsertIncidentAction(ctx, act); err != nil {
			return err
		}
		inc.Status, inc.SuppressedBy, inc.UpdatedAt = incidentOpen, act.ErrorMessage, now
		return c.o.Store.UpdateIncident(ctx, inc)
	case r.GetStatus() == "ok" && pre && post:
		act.Status = actionSucceeded
		if err := c.o.Store.UpsertIncidentAction(ctx, act); err != nil {
			return err
		}
		c.event(ctx, inc, "remediation_succeeded", "Tier 1 "+act.Playbook+" passed PreCheck, Execute and PostVerify", map[string]any{"action_id": act.ActionID})
		c.o.Metrics.RecordRemediation(ctx, inc.HubRepoID, act.Playbook, actionSucceeded)
		_, err := c.resolve(ctx, inc, "Tier 1 "+act.Playbook+" remediated the incident")
		return err
	}
	why := fmt.Sprintf("Tier 1 %s failed (status %s, pre_check %t, post_verify %t): %s", act.Playbook, r.GetStatus(), pre, post, cmp.Or(r.GetError(), r.GetSummary()))
	c.failAction(ctx, inc, pb, act, why)
	return nil
}

// remediationFailed handles an action the store aborted at its deadline.
func (c *WatcherCoordinator) remediationFailed(ctx context.Context, a hubstore.IncidentAction, why string) {
	inc, err := c.o.Store.GetIncident(ctx, a.IncidentID)
	if err != nil {
		return
	}
	c.o.Metrics.RecordRemediation(ctx, a.HubRepoID, a.Playbook, "aborted")
	c.tripAndEscalate(ctx, inc, c.o.Settings.Remediations[a.Playbook], why)
}

// ApprovalDecided applies a decided incident-remediate card: an approval
// dispatches the Tier 1 job (unless the circuit opened meanwhile), a
// rejection records it and escalates to Tier 2 with zero jobs. A card whose
// action is no longer pending is ignored, so a repeat is harmless.
func (c *WatcherCoordinator) ApprovalDecided(ctx context.Context, a hubstore.Approval) {
	if a.Kind != IncidentRemediateKind {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.applyDecision(ctx, a)
}

// applyDecision is ApprovalDecided under the coordinator's lock; Tick's
// reconciliation shares it. Any status but approved (rejected, withdrawn)
// rejects the Tier 1 attempt.
func (c *WatcherCoordinator) applyDecision(ctx context.Context, a hubstore.Approval) {
	act, err := c.o.Store.GetIncidentActionByApproval(ctx, a.ApprovalID)
	if err != nil {
		c.o.Log.Warn("watcher: no action for a decided incident card", "approval", a.ApprovalID, "err", err)
		return
	}
	if act.Status != actionPendingApproval {
		return
	}
	inc, err := c.o.Store.GetIncident(ctx, act.IncidentID)
	if err != nil {
		return
	}
	now := c.now()
	recordDecision := func() {
		c.event(ctx, inc, "approval_decided", "incident card "+a.Status+" by "+cmp.Or(a.DecidedBy, "unknown"),
			map[string]any{"approval_id": a.ApprovalID, "status": a.Status, "decided_by": a.DecidedBy})
	}
	pb, pbOK := c.o.Settings.Remediations[act.Playbook]
	act.Actor = cmp.Or(a.DecidedBy, act.Actor)
	if a.Status == hubstore.ApprovalApproved && !c.o.Settings.Enabled {
		// The kill switch is off: an approval dispatches nothing.
		why := "Tier 1 " + act.Playbook + " approved but the watcher is disabled"
		act.Status, act.CompletedAt, act.ErrorMessage = actionFailed, &now, "watcher disabled"
		claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionPendingApproval, act)
		if err != nil || !claimed {
			return
		}
		recordDecision()
		c.audit(ctx, inc.HubRepoID, act.Actor, inc.IncidentID+":"+act.Playbook, hubstore.AuditDenied, why)
		c.escalate(ctx, inc, why)
		return
	}
	if a.Status == hubstore.ApprovalApproved && (!pbOK || !pb.Enabled) {
		// The playbook was removed or disabled after the card opened: fail
		// closed, no job.
		why := "Tier 1 " + act.Playbook + " approved but the playbook is no longer configured or enabled"
		act.Status, act.CompletedAt, act.ErrorMessage = actionFailed, &now, "playbook missing or disabled"
		claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionPendingApproval, act)
		if err != nil || !claimed {
			return
		}
		recordDecision()
		c.audit(ctx, inc.HubRepoID, act.Actor, inc.IncidentID+":"+act.Playbook, hubstore.AuditDenied, why)
		c.escalate(ctx, inc, why)
		return
	}
	if a.Status != hubstore.ApprovalApproved {
		act.Status, act.CompletedAt, act.ErrorMessage = actionRejected, &now, watcher.ScrubSummary(cmp.Or(a.DecisionNote, "rejected"))
		claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionPendingApproval, act)
		if err != nil || !claimed {
			return
		}
		recordDecision()
		c.escalate(ctx, inc, "Tier 1 "+act.Playbook+" card "+cmp.Or(a.Status, "rejected")+" by "+cmp.Or(a.DecidedBy, "an operator"))
		return
	}
	if inc.CircuitOpenUntil != nil && now.Before(*inc.CircuitOpenUntil) {
		act.Status, act.CompletedAt, act.ErrorMessage = actionCircuitOpen, &now, "circuit open"
		claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionPendingApproval, act)
		if err != nil || !claimed {
			return
		}
		recordDecision()
		c.escalate(ctx, inc, "Tier 1 "+act.Playbook+" approved while its circuit is open")
		return
	}
	act.Status = actionApproved
	claimed, err := c.o.Store.TransitionIncidentAction(ctx, actionPendingApproval, act)
	if err != nil || !claimed {
		return
	}
	recordDecision()
	if err := c.dispatchRemediation(ctx, inc, c.repoOf(ctx, inc.HubRepoID), pb, act); err != nil {
		// The decided card cannot be retried: record the failure, audit it
		// and escalate so a human takes over.
		c.audit(ctx, inc.HubRepoID, act.Actor, inc.IncidentID+":"+act.Playbook, hubstore.AuditFailed, err.Error())
		c.failAction(ctx, inc, pb, act, err.Error())
	}
}

// escalate moves inc to Tier 2: one deduplicated bead (filed or updated) with
// the forensic evidence, an incident_escalated notification and a supervisor
// wake. A suppressed blast-radius child escalates nothing.
func (c *WatcherCoordinator) escalate(ctx context.Context, inc hubstore.Incident, why string) {
	cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID)
	if err != nil {
		return
	}
	if c.underOpenRoot(ctx, cur) {
		return
	}
	repo := c.repoOf(ctx, cur.HubRepoID)
	key := incidentKey(cur.HubRepoID, cur.Fingerprint)
	cur.EscalationKey = "incident:" + key
	linked, newBead := false, false
	if c.o.Beads != nil {
		id, created, err := c.o.Beads.FileIncidentBead(ctx, cur.HubRepoID, IncidentBeadSpec{
			Title:       watcher.TruncateUTF8("Incident: "+cur.Title, 200),
			Description: c.forensics(ctx, cur, why),
			Priority:    beadPriority(cur.Severity),
			Labels:      []string{"incident", "source:watcher"},
			DedupLabel:  "incident-fp:" + key,
			Update:      watcher.ScrubSummary("[watcher] escalated again: " + why),
		})
		switch {
		case err != nil:
			c.o.Log.Warn("watcher: filing a Tier 2 bead failed", "incident", cur.IncidentID, "err", err)
		case cur.BeadID != id:
			cur.BeadID, linked, newBead = id, true, created
		}
	}
	cur.Status, cur.UpdatedAt = incidentEscalated, c.now()
	if err := c.o.Store.UpdateIncident(ctx, cur); err != nil {
		c.o.Log.Warn("watcher: escalating an incident failed", "incident", cur.IncidentID, "err", err)
		return
	}
	if linked {
		c.event(ctx, cur, "bead_linked", "Tier 2 bead "+cur.BeadID, map[string]any{"bead_id": cur.BeadID, "created": newBead})
	}
	c.event(ctx, cur, "escalated", why, map[string]any{"bead_id": cur.BeadID})
	ev := c.incidentEvent(cur, repo.RepoName, NotifyIncidentEscalated)
	ev.Summary = watcher.ScrubSummary(why)
	ev.DedupKey = fmt.Sprintf("%s|%s|%s", NotifyIncidentEscalated, cur.IncidentID, cur.BeadID)
	c.notify(ctx, ev)
	c.wake(ctx, supervisorflows.WakeException{
		Flow: WatcherFlowName, Kind: WakeIncidentEscalated, Severity: supervisorflows.WakeEscalate, Repo: cur.HubRepoID,
		Target: cur.IncidentID, Summary: "Incident escalated to Tier 2: " + cur.Title + " (" + why + ")",
		Facts:    map[string]any{"incident_id": cur.IncidentID, "bead_id": cur.BeadID, "severity": cur.Severity, "service": cur.Service, "reason": why},
		DedupKey: strings.Join([]string{WatcherFlowName, WakeIncidentEscalated, cur.IncidentID}, "|"),
	})
}

func incidentKey(hubRepoID, fingerprint string) string {
	sum := sha256.Sum256([]byte(hubRepoID + "\x00" + fingerprint))
	return hex.EncodeToString(sum[:])[:16]
}

func beadPriority(sev string) int {
	switch sev {
	case "sev1":
		return 0
	case "sev2":
		return 1
	case "sev3":
		return 2
	}
	return 3
}

// forensics is the bounded, scrubbed bead description of an incident.
func (c *WatcherCoordinator) forensics(ctx context.Context, inc hubstore.Incident, why string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Incident %s (%s, %s) in %s\n", inc.IncidentID, inc.Severity, inc.Status, inc.HubRepoID)
	fmt.Fprintf(&b, "Service: %s  Check: %s  Source: %s\n", inc.Service, inc.CheckName, inc.Source)
	fmt.Fprintf(&b, "First seen %s, last seen %s, %d occurrence(s), %d resolution(s)\n",
		inc.FirstSeenAt.Format(time.RFC3339), inc.LastSeenAt.Format(time.RFC3339), inc.OccurrenceCount, inc.ResolvedCount)
	fmt.Fprintf(&b, "Reason: %s\n", why)
	if inc.RunbookRef != "" {
		fmt.Fprintf(&b, "Runbook: %s\n", inc.RunbookRef)
	}
	if acts, err := c.o.Store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{IncidentID: inc.IncidentID, Limit: 10}); err == nil && len(acts) > 0 {
		b.WriteString("Tier 1 actions:\n")
		for _, a := range acts {
			fmt.Fprintf(&b, "- %s %s at %s: %s\n", a.Playbook, a.Status, a.StartedAt.Format(time.RFC3339), watcher.TruncateUTF8(a.ErrorMessage, 256))
		}
	}
	if n := changeCount(inc.EvidenceJSON); n > 0 {
		fmt.Fprintf(&b, "Recent changes correlated: %d (see evidence_json.recent_changes)\n", n)
	}
	// The summary and diagnosis come from monitored systems: they are framed
	// as untrusted data, never inlined as prose.
	if inc.Summary != "" || inc.Diagnosis != "" {
		data := map[string]string{"summary": watcher.TruncateUTF8(inc.Summary, 2<<10), "diagnosis": watcher.TruncateUTF8(inc.Diagnosis, 2<<10)}
		if framed, _, err := watcher.FrameUntrustedData("Incident summary and diagnosis", data); err == nil {
			b.WriteString("\n" + framed + "\n")
		}
	}
	return watcher.TruncateUTF8(watcher.ScrubText(b.String()), maxBeadDescription)
}

// resolve resolves inc: its pending card is withdrawn, an incident_resolved
// notification goes out (not for a suppressed child), its active children
// move up under its open parent or are unlinked to be re-evaluated on their
// next observation, and a root's postmortem trigger is evaluated with the
// pre-unlink child count as its blast radius.
func (c *WatcherCoordinator) resolve(ctx context.Context, inc hubstore.Incident, why string) (hubstore.Incident, error) {
	child := c.underOpenRoot(ctx, inc)
	c.withdrawPending(ctx, inc, "incident resolved: "+why)
	out, err := c.o.Store.ResolveIncident(ctx, inc.IncidentID, IncidentActor, watcher.ScrubSummary(why), c.now())
	if err != nil {
		c.o.Log.Warn("watcher: resolving an incident failed", "incident", inc.IncidentID, "err", err)
		return inc, fmt.Errorf("watcher: resolving incident %s: %w", inc.IncidentID, err)
	}
	repo := c.repoOf(ctx, out.HubRepoID)
	if !child {
		c.notify(ctx, c.incidentEvent(out, repo.RepoName, NotifyIncidentResolved))
	}
	// Children of a resolved incident move up to its still-open parent, or
	// are unlinked to be re-evaluated on their next observation.
	kids, _ := c.o.Store.ListChildIncidents(ctx, out.IncidentID)
	for _, k := range kids {
		if child && active(k) && c.o.Store.LinkIncidentParent(ctx, k.IncidentID, out.ParentIncidentID, IncidentActor,
			"re-parented under "+out.ParentIncidentID+" after "+out.IncidentID+" resolved", c.now()) == nil {
			continue
		}
		if err := c.o.Store.UnlinkIncidentParent(ctx, k.IncidentID, IncidentActor, c.now()); err == nil && active(k) {
			c.reevaluate[k.IncidentID] = true
		}
	}
	if out.BeadID != "" {
		c.reconcileResolvedBead(ctx, out, why)
	}
	if out.ParentIncidentID == "" {
		c.postmortem(ctx, out, repo.RepoName, len(kids))
	}
	return out, nil
}

// reconcileResolvedBead reconciles an incident's linked bead on resolution:
// auto-filed non-needs-human beads are auto-closed with a resolution note;
// needs-human beads get a resolution note and an actionable recheck wake so
// recovered faults do not linger open.
func (c *WatcherCoordinator) reconcileResolvedBead(ctx context.Context, inc hubstore.Incident, why string) {
	if c.o.Beads == nil || inc.BeadID == "" {
		return
	}
	rec, ok := c.o.Beads.(IncidentBeadReconciler)
	if !ok {
		return
	}
	note := watcher.ScrubSummary(fmt.Sprintf("[watcher] Incident %s resolved: %s", inc.IncidentID, why))
	closeReason := watcher.ScrubSummary(fmt.Sprintf("incident %s resolved: %s", inc.IncidentID, why))
	res, err := rec.ReconcileResolvedBead(ctx, inc.HubRepoID, inc.BeadID, note, closeReason)
	if err != nil {
		c.o.Log.Warn("watcher: reconciling resolved incident bead failed", "incident", inc.IncidentID, "bead", inc.BeadID, "err", err)
		return
	}
	if !res.Found {
		return
	}
	switch {
	case res.Closed:
		c.event(ctx, inc, "comment", "Tier 2 bead "+inc.BeadID+" auto-closed on resolution", map[string]any{"action": "bead_closed", "bead_id": inc.BeadID})
	case res.NeedsHuman:
		c.event(ctx, inc, "comment", "needs-human bead "+inc.BeadID+" noted resolved; recheck triggered", map[string]any{"action": "bead_recheck", "bead_id": inc.BeadID})
		c.wake(ctx, supervisorflows.WakeException{
			Flow: WatcherFlowName, Kind: WakeIncidentResolvedRecheck, Severity: supervisorflows.WakeActionable, Repo: inc.HubRepoID,
			Target:  inc.BeadID,
			Summary: fmt.Sprintf("Incident %s resolved on needs-human bead %s; recheck and close if recovered", inc.IncidentID, inc.BeadID),
			Facts: map[string]any{
				"incident_id":                  inc.IncidentID,
				supervisorflows.FactBead:       inc.BeadID,
				supervisorflows.FactAlertState: "resolved",
				"severity":                     inc.Severity,
				"service":                      inc.Service,
				"reason":                       why,
			},
			DedupKey: strings.Join([]string{WatcherFlowName, WakeIncidentResolvedRecheck, inc.IncidentID, inc.BeadID, strconv.Itoa(inc.ResolvedCount)}, "|"),
		})
	}
}

// postmortem files or updates one deduplicated toil-reduction bead, logs
// postmortem_requested, wakes the supervisor and notifies postmortem_due when
// a resolved root's severity is in on_severities or its resolutions in the
// recurrence window reach the threshold.
func (c *WatcherCoordinator) postmortem(ctx context.Context, inc hubstore.Incident, repoName string, blastRadius int) {
	pm := c.o.Settings.Postmortem
	if !pm.Enabled {
		return
	}
	now := c.now()
	n, err := c.o.Store.CountIncidentEventsSince(ctx, inc.IncidentID, []string{"resolved"}, now.Add(-pm.RecurrenceWindow))
	if err != nil {
		return
	}
	bySeverity := slices.Contains(pm.OnSeverities, inc.Severity)
	recurring := pm.RecurrenceThreshold > 0 && n >= pm.RecurrenceThreshold
	if !bySeverity && !recurring {
		return
	}
	why := "resolved " + inc.Severity + " incident"
	if recurring {
		why = fmt.Sprintf("incident resolved %d time(s) within %s", n, pm.RecurrenceWindow)
	}
	key := incidentKey(inc.HubRepoID, inc.Fingerprint)
	if pm.AutoFileBead && c.o.Beads != nil {
		var mttr time.Duration
		if inc.ResolvedAt != nil {
			mttr = inc.ResolvedAt.Sub(inc.FirstSeenAt)
		}
		desc := c.forensics(ctx, inc, why) + fmt.Sprintf("\nPostmortem: MTTR %s; blast radius %d child incident(s). File the preventative fix that removes this toil.\n", mttr.Truncate(time.Second), blastRadius)
		id, _, err := c.o.Beads.FileIncidentBead(ctx, inc.HubRepoID, IncidentBeadSpec{
			Title:       watcher.TruncateUTF8("Postmortem: "+inc.Title, 200),
			Description: watcher.TruncateUTF8(desc, maxBeadDescription),
			Priority:    max(beadPriority(inc.Severity), 1),
			Labels:      slices.Clone(pm.BeadLabels),
			DedupLabel:  "postmortem-fp:" + key,
			Update:      watcher.ScrubSummary(fmt.Sprintf("[watcher] recurred and resolved again (%s, MTTR %s)", why, mttr.Truncate(time.Second))),
		})
		if err != nil {
			c.o.Log.Warn("watcher: filing a postmortem bead failed", "incident", inc.IncidentID, "err", err)
		} else if cur, err := c.o.Store.GetIncident(ctx, inc.IncidentID); err == nil {
			cur.PostmortemBeadID, cur.UpdatedAt = id, now
			if err := c.o.Store.UpdateIncident(ctx, cur); err == nil {
				inc = cur
			}
		}
	}
	c.event(ctx, inc, "postmortem_requested", why, map[string]any{"postmortem_bead_id": inc.PostmortemBeadID, "resolutions": n})
	c.wake(ctx, supervisorflows.WakeException{
		Flow: WatcherFlowName, Kind: WakeIncidentPostmortem, Severity: supervisorflows.WakeActionable, Repo: inc.HubRepoID,
		Target: inc.IncidentID, Summary: "Postmortem due for " + inc.Title + ": " + why,
		Facts:    map[string]any{"incident_id": inc.IncidentID, "postmortem_bead_id": inc.PostmortemBeadID, "severity": inc.Severity, "resolutions": n},
		DedupKey: strings.Join([]string{WatcherFlowName, WakeIncidentPostmortem, inc.IncidentID, strconv.Itoa(inc.ResolvedCount)}, "|"),
	})
	ev := c.incidentEvent(inc, repoName, NotifyPostmortemDue)
	ev.Summary = why
	ev.Fields["postmortem_bead"] = inc.PostmortemBeadID
	ev.DedupKey = fmt.Sprintf("%s|%s|%s", NotifyPostmortemDue, inc.IncidentID, inc.PostmortemBeadID)
	c.notify(ctx, ev)
}

// selfMonitor opens (and auto-resolves) the hub's own incidents: a sev1 when
// no runner carrying an enabled check's runner tags has been connected for
// runner_offline_after, a sev2 when an enabled check produced no result for
// check_stale_multiplier intervals.
func (c *WatcherCoordinator) selfMonitor(ctx context.Context, now time.Time) error {
	sm := c.o.Settings.SelfMonitor
	type group struct {
		repo   hubstore.Repo
		tags   []string
		checks []string
	}
	groups := map[string]*group{}
	offline := map[string]bool{}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(c.o.Settings.Checks)) {
		chk := c.o.Settings.Checks[name]
		if !chk.Enabled {
			continue
		}
		repo := c.repoOf(ctx, chk.Repo)
		tags := slices.Sorted(slices.Values(c.checkTags(chk)))
		gk := repo.HubRepoID + "|" + strings.Join(tags, ",")
		g := groups[gk]
		if g == nil {
			g = &group{repo: repo, tags: tags}
			groups[gk] = g
		}
		g.checks = append(g.checks, name)
	}
	for _, gk := range slices.Sorted(maps.Keys(groups)) {
		g := groups[gk]
		n := 0
		if c.o.Dispatcher != nil {
			n = c.o.Dispatcher.MatchingRunners(g.repo.RepoName, "", g.tags)
		}
		fp := "self:runner-offline:" + cmp.Or(strings.Join(g.tags, ","), "any")
		if n > 0 {
			delete(c.offlineSince, gk)
			c.connected[gk] = true
			errs = append(errs, c.resolveSelf(ctx, g.repo.HubRepoID, fp, "a matching watcher runner reconnected"))
			continue
		}
		since, ok := c.offlineSince[gk]
		if !ok {
			// A group never connected since startup counts from startup; one
			// that was connected counts from the tick it went offline.
			since = c.started
			if c.connected[gk] {
				since = now
			}
			c.offlineSince[gk] = since
		}
		if now.Sub(since) < sm.RunnerOfflineAfter {
			continue
		}
		offline[gk] = true
		if cur, err := c.o.Store.GetIncidentByFingerprint(ctx, g.repo.HubRepoID, fp); err == nil && active(cur) {
			continue // already open: no recurrence per tick
		}
		_, err := c.open(ctx, hubstore.Incident{
			HubRepoID: g.repo.HubRepoID, Fingerprint: fp, Source: "self_monitor", SourceKind: "self", Service: "watcher",
			Severity: "sev1", Title: fmt.Sprintf("No watcher runner with tags [%s] connected for %s", strings.Join(g.tags, ", "), now.Sub(since).Truncate(time.Second)),
			Summary: "checks without a runner: " + strings.Join(g.checks, ", "), LastSeenAt: now,
		}, g.repo.RepoName)
		errs = append(errs, err)
	}
	for _, name := range slices.Sorted(maps.Keys(c.o.Settings.Checks)) {
		chk := c.o.Settings.Checks[name]
		if !chk.Enabled {
			continue
		}
		repo := c.repoOf(ctx, chk.Repo)
		gk := repo.HubRepoID + "|" + strings.Join(slices.Sorted(slices.Values(c.checkTags(chk))), ",")
		fp := "self:check-stale:" + name
		stale := time.Duration(sm.CheckStaleMultiplier) * cmp.Or(chk.Interval, c.o.Settings.DefaultCheckInterval)
		// Only a real probe outcome is fresh: a check whose jobs keep timing
		// out, being refused or erroring is as stale as a silent one.
		last := c.started
		if st := c.patrols[name]; st != nil && st.fresh.After(last) {
			last = st.fresh
		}
		if now.Sub(last) < stale {
			errs = append(errs, c.resolveSelf(ctx, repo.HubRepoID, fp, "check "+name+" reports again"))
			continue
		}
		if offline[gk] {
			// The runner-offline sev1 already explains the silence.
			continue
		}
		if cur, err := c.o.Store.GetIncidentByFingerprint(ctx, repo.HubRepoID, fp); err == nil && active(cur) {
			continue // already open: no recurrence per tick
		}
		_, err := c.open(ctx, hubstore.Incident{
			HubRepoID: repo.HubRepoID, Fingerprint: fp, Source: "self_monitor", SourceKind: "self", Service: "watcher", CheckName: name,
			Severity: "sev2", Title: fmt.Sprintf("Check %s has reported no probe result for %s", name, now.Sub(last).Truncate(time.Second)),
			Summary: fmt.Sprintf("expected a result every %s", cmp.Or(chk.Interval, c.o.Settings.DefaultCheckInterval)), LastSeenAt: now,
		}, repo.RepoName)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (c *WatcherCoordinator) resolveSelf(ctx context.Context, hubRepoID, fp, why string) error {
	inc, err := c.o.Store.GetIncidentByFingerprint(ctx, hubRepoID, fp)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if active(inc) {
		_, err = c.resolve(ctx, inc, why)
	}
	return err
}

// RunnerStatuses lists the runners the coordinator's dispatcher has attached
// (empty when it has none, or it is not a *WatchDispatcher).
func (c *WatcherCoordinator) RunnerStatuses() []WatchRunnerStatus {
	if d, ok := c.o.Dispatcher.(*WatchDispatcher); ok {
		return d.Runners()
	}
	return nil
}

// ResolveIncident resolves an incident on an operator's request (the resolve
// route); resolving a resolved incident is a no-op.
func (c *WatcherCoordinator) ResolveIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inc, err := c.o.Store.GetIncident(ctx, incidentID)
	if err != nil || inc.Status == incidentResolved {
		return inc, err
	}
	return c.resolve(ctx, inc, "resolved by "+cmp.Or(actor, "an operator")+optNote(note))
}

// SuppressIncident marks an incident suppressed on an operator's request
// (the suppress route), withdrawing its pending card.
func (c *WatcherCoordinator) SuppressIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	inc, err := c.o.Store.GetIncident(ctx, incidentID)
	if err != nil {
		return inc, err
	}
	if inc.Status == incidentResolved {
		return inc, tagged(ErrIncidentResolved, fmt.Errorf("watcher: incident %s is resolved", incidentID))
	}
	c.withdrawPending(ctx, inc, "incident suppressed")
	if inc, err = c.o.Store.GetIncident(ctx, incidentID); err != nil {
		return inc, err
	}
	inc.Status, inc.SuppressedBy, inc.UpdatedAt = incidentSuppressed, watcher.TruncateUTF8(watcher.ScrubSummary(cmp.Or(actor, "operator")+optNote(note)), 256), c.now()
	if err := c.o.Store.UpdateIncident(ctx, inc); err != nil {
		return inc, err
	}
	c.event(ctx, inc, "suppressed", "suppressed by "+cmp.Or(actor, "an operator")+optNote(note), nil)
	return inc, nil
}

func optNote(note string) string {
	if note = strings.TrimSpace(note); note != "" {
		return ": " + note
	}
	return ""
}

// Remediate runs an incident's Tier 1 playbook on an admin's explicit
// request (the remediate route): the admin's call is the approval, so no card
// opens, but the parameter allowlist, circuit, cooldown and attempt window
// still gate it.
func (c *WatcherCoordinator) Remediate(ctx context.Context, incidentID, actor string, params map[string]any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.o.Settings.Enabled {
		return ErrWatcherDisabled
	}
	inc, err := c.o.Store.GetIncident(ctx, incidentID)
	if err != nil {
		return err
	}
	chk, ok := c.o.Settings.Checks[inc.CheckName]
	if !ok || chk.Remediation == "" {
		return tagged(ErrRemediationUnavailable, fmt.Errorf("watcher: incident %s has no Tier 1 playbook", incidentID))
	}
	pb, ok := c.o.Settings.Remediations[chk.Remediation]
	if !ok || !pb.Enabled {
		return tagged(ErrRemediationUnavailable, fmt.Errorf("watcher: playbook %q is not enabled", chk.Remediation))
	}
	if !active(inc) {
		return tagged(ErrRemediationUnavailable, fmt.Errorf("watcher: incident %s is %s", incidentID, inc.Status))
	}
	if _, err := pb.AllowedParams.Validate(params); err != nil {
		c.audit(ctx, inc.HubRepoID, actor, inc.IncidentID+":"+chk.Remediation, hubstore.AuditDenied, watcher.ScrubError(err))
		return tagged(ErrRemediationParams, err)
	}
	pb.Unattended = true
	// Refuse before anything is withdrawn or recorded when no runner can take
	// the job (a held or full runner cannot): it must not set a cooldown, trip
	// the circuit or touch the pending card. A runner lost between this check
	// and the dispatch leaves the card withdrawn and the incident open, which
	// a repeat request settles.
	if repo := c.repoOf(ctx, inc.HubRepoID); !c.runnerFor(repo, pb) {
		return fmt.Errorf("watcher: no connected runner matches playbook %q: %w", chk.Remediation, ErrNoWatchRunner)
	}
	if inc.Status == incidentAwaitingApproval {
		// A held request leaves the pending card in place: only a request the
		// gate would let through replaces it.
		if err := c.tier1Held(ctx, inc, chk.Remediation, pb); err != nil {
			c.audit(ctx, inc.HubRepoID, actor, inc.IncidentID+":"+chk.Remediation, hubstore.AuditDenied, err.Error())
			return err
		}
		c.withdrawPending(ctx, inc, "remediated on request of "+actor)
		inc.Status = incidentOpen
	}
	return c.gateRemediation(ctx, inc, c.repoOf(ctx, inc.HubRepoID), chk.Remediation, pb, params, actor)
}

// CheckRepo returns the hub repository of the configured check name, for the
// run-check route's repository scope check.
func (c *WatcherCoordinator) CheckRepo(ctx context.Context, name string) (string, bool) {
	chk, ok := c.o.Settings.Checks[name]
	if !ok || !chk.Enabled {
		return "", false
	}
	return c.repoOf(ctx, chk.Repo).HubRepoID, true
}

// RunCheck dispatches check name now, whatever its schedule (the run-check
// route). It returns ErrCheckInFlight while the check's previous job runs and
// an error wrapping ErrNoWatchRunner when no dispatcher or matching runner
// can take the job.
func (c *WatcherCoordinator) RunCheck(ctx context.Context, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.o.Settings.Enabled {
		return ErrWatcherDisabled
	}
	chk, ok := c.o.Settings.Checks[name]
	if !ok || !chk.Enabled {
		return fmt.Errorf("watcher: unknown or disabled check %q", name)
	}
	st := c.patrols[name]
	if st == nil {
		st = &patrolState{}
		c.patrols[name] = st
	}
	if st.inFlight {
		return fmt.Errorf("watcher: check %s: %w", name, ErrCheckInFlight)
	}
	if c.o.Dispatcher == nil {
		return fmt.Errorf("watcher: check %s: no watch dispatcher is configured: %w", name, ErrNoWatchRunner)
	}
	return c.dispatchCheck(ctx, name, chk, st, c.now())
}
