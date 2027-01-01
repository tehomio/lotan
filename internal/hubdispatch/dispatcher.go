// Package hubdispatch is lotan-server's bead dispatcher and lease broker for
// repositories whose tracker is a shared remote Dolt database.
//
// Worker-mode loops register with the hub (internal/hubserver), which
// resolves each one's repository to a canonical cross-host hub_repo_id
// (repos.go: worker-advertised mapping, overridden or restricted by the
// static --repos-config) and attaches its Connect stream here. Every tick the
// Dispatcher:
//
//  1. sweeps leases: a pending_ack lease not acknowledged within AckTimeout
//     is released, and an active lease not renewed before expires_at is
//     expired, its bead released in Dolt with a [hub-lease-expired] handoff
//     note (leases.go);
//  2. for each repository with an available worker, runs drain-ordered
//     internal/selection over the repository's tracker (internal/doltbeads),
//     excluding beads with a live lease;
//  3. routes each candidate to the eligible worker with the most free slots
//     whose capabilities satisfy the bead's capability labels (router.go);
//  4. leases it: a pending_ack row in internal/hubstore (whose partial
//     unique index allows one live lease per bead and whose fencing token is
//     one above the bead's last), then the Dolt claim, then a DispatchLease
//     pushed over the worker's Connect stream. A failed claim deletes the
//     row; a failed push releases both.
//
// Lease messages from workers (LeaseAck, LeaseRenew, LeaseReport,
// WorkerCapacity) are handled in leases.go. A worker that reports or renews
// a lease that expired, was reassigned or never existed receives AbortLease
// (and LeaseRenewed{valid:false}); the hub never mutates Dolt on its behalf.
//
// When a VaultBroker is configured, leasing mints a short-lived Vault token
// for each lease whose repository and workflow have a worker policy: only its
// accessor is stored (hub_vault_leases), the token rides the DispatchLease to
// the worker, and the accessor is revoked when the lease ends by report,
// abort, refusal, ack timeout or expiry (vault.go); a sweep each tick retries
// revocations that failed.
//
// Every store and tracker operation runs under one mutex: V1 assumes a single
// active lotan-server per store (design §12), and serializing keeps the lease
// state machine free of interleavings.
package hubdispatch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Defaults for zero Options fields.
const (
	DefaultLeaseTTL = 5 * time.Minute
	DefaultInterval = 5 * time.Second
	// DefaultAckTimeout leaves a worker room to finish an in-progress tick
	// and create the lease's worktree before it acks: a worker acks only
	// once the pane is up, and a too-short timeout aborted leases whose pane
	// had just spawned, then re-leased the bead (lotan-831q).
	DefaultAckTimeout      = 2 * time.Minute
	DefaultRefusalCooldown = time.Minute
	// defaultWorkflow is the workflow a lease runs when selection names none.
	defaultWorkflow = "build"
)

// Lease outcomes a LeaseReport carries.
const (
	OutcomeCompleted = "completed"
	OutcomeParked    = "parked"
	OutcomeFailed    = "failed"
)

// Note markers written to a bead when the hub closes or takes back a lease.
const (
	NoteLeaseCompleted  = "[hub-lease-completed]"
	NoteLeaseExpired    = "[hub-lease-expired]"
	NoteLeaseAckTimeout = "[hub-lease-ack-timeout]"
	NoteLeaseFailed     = "[hub-lease-failed]"
	NoteLeaseParked     = "[hub-lease-parked]"
	NoteLeaseAborted    = "[hub-lease-aborted]"
)

// Options configures a Dispatcher.
type Options struct {
	// Store persists repos, drains and leases. Required.
	Store hubstore.Store
	// Trackers opens a repository's tracker. Required (DoltTrackers in serve).
	Trackers TrackerFunc
	// Repos is the parsed --repos-config; the zero value admits no
	// worker-advertised repository, so callers start from DefaultReposConfig.
	Repos ReposConfig
	// LeaseTTL is how long an active lease lives unrenewed.
	LeaseTTL time.Duration
	// RenewInterval is announced to workers; zero means LeaseTTL/5.
	RenewInterval time.Duration
	// AckTimeout bounds how long a pushed lease waits for its LeaseAck.
	AckTimeout time.Duration
	// Interval is Run's tick period.
	Interval time.Duration
	// RefusalCooldown is how long a worker that refused a bead is not offered
	// it again.
	RefusalCooldown time.Duration
	// VaultBroker, when set, mints per-lease Vault tokens. Nil disables
	// Vault brokering.
	VaultBroker VaultBroker
	// Acceptance, when set, dispatches the epic acceptance gate: a finished
	// epic drain carrying an OpenSpec change is leased as Workflow
	// "acceptance" pinned to its epic/<id> tip, and the lease's report is
	// evaluated server-side (acceptance.go). Nil dispatches no acceptance.
	Acceptance *AcceptanceHooks
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Log receives dispatch events; nil discards them.
	Log *slog.Logger
}

// Worker is an attached worker-mode client's Connect stream.
type Worker struct {
	ClientID  string
	SessionID string
	// HubRepoID is the repository the worker registered for.
	HubRepoID    string
	Capabilities *hubpb.WorkerCapabilities
	// Host is the worker's hostname, matched case-insensitively against a
	// bead's host:<hostname> labels; empty matches no host: label.
	Host string
	// ClientVersion is the lotan release the worker runs; a repository with
	// a minimum client version (SetMinClientVersion) leases only to workers
	// at or above it.
	ClientVersion string
	// Send queues a message on the worker's Connect stream. It must not
	// block for long: the dispatcher calls it holding its lock.
	Send func(*hubpb.ConnectResponse) error
}

// errVaultMint marks a failed Vault token mint during dispatch.
var errVaultMint = errors.New("minting vault token")

type refusalKey struct{ hubRepoID, beadID, clientID string }

// Dispatcher leases ready drained beads to capable workers. Its methods are
// safe for concurrent use.
type Dispatcher struct {
	store    hubstore.Store
	trackers TrackerFunc
	repos    ReposConfig
	opts     Options
	now      func() time.Time
	log      *slog.Logger
	wake     chan struct{}

	mu       sync.Mutex
	workers  map[string]*workerState // by client id
	refusals map[refusalKey]time.Time
	// revokeQueue holds ended leases whose Vault accessor still has to be
	// revoked; flushVaultRevokes drains it outside mu.
	revokeQueue []string
	// refreshing holds lease IDs with an in-flight lock-free Vault token
	// refresh during LeaseRenew so concurrent renewals do not double-mint.
	refreshing map[string]bool
	// pendingElevation records deploy leases whose ElevateDeployLease arrived
	// while a LeaseRenew Vault refresh was already in flight; the in-flight
	// refresh drains it on completion.
	pendingElevation map[string]bool
	// wakeQueue holds acceptance escalation wakes; flushAcceptanceWakes
	// emits them outside mu.
	wakeQueue []supervisorflows.WakeException
	// minVersions is the minimum client version per hub repository
	// (SetMinClientVersion).
	minVersions map[string]string
}

// New returns a Dispatcher. It does no I/O; Run starts it.
func New(opts Options) (*Dispatcher, error) {
	if opts.Store == nil || opts.Trackers == nil {
		return nil, errors.New("hubdispatch: Store and Trackers are required")
	}
	if opts.LeaseTTL <= 0 {
		opts.LeaseTTL = DefaultLeaseTTL
	}
	if opts.RenewInterval <= 0 {
		opts.RenewInterval = opts.LeaseTTL / 5
	}
	if opts.AckTimeout <= 0 {
		opts.AckTimeout = DefaultAckTimeout
	}
	if opts.Interval <= 0 {
		opts.Interval = DefaultInterval
	}
	if opts.RefusalCooldown <= 0 {
		opts.RefusalCooldown = DefaultRefusalCooldown
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Dispatcher{
		store: opts.Store, trackers: opts.Trackers, repos: opts.Repos, opts: opts, now: opts.Now, log: log,
		wake: make(chan struct{}, 1), workers: map[string]*workerState{}, refusals: map[refusalKey]time.Time{},
		refreshing: map[string]bool{}, pendingElevation: map[string]bool{},
	}, nil
}

// LeaseTTL is the lease lifetime announced to workers.
func (d *Dispatcher) LeaseTTL() time.Duration { return d.opts.LeaseTTL }

// RenewInterval is the renewal period announced to workers.
func (d *Dispatcher) RenewInterval() time.Duration { return d.opts.RenewInterval }

// SetMinClientVersion makes the dispatcher lease hubRepoID's beads and
// acceptance runs only to workers whose client version is version or later
// (supervisor-release-control design §7: a plan item's minClientVersion for
// a new asset format). A release run's own fix, conflict and combined-change
// review beads are exempt so a release can always resolve its own failures.
// A worker whose version does not parse (a dev build) is held back too. An
// empty version clears the minimum. The release controller
// (hubsupervisor.ReleaseController) sets it once the rollout is verified live
// on the hub, applies it again on every pass after a restart, and clears it
// when the run rolls back or ends; it is not persisted.
func (d *Dispatcher) SetMinClientVersion(hubRepoID, version string) error {
	version = strings.TrimSpace(version)
	if version != "" {
		if _, ok := hubversion.Compare(version, version); !ok {
			return fmt.Errorf("hubdispatch: minimum client version %q is not a release version", version)
		}
	}
	d.mu.Lock()
	if version == "" {
		delete(d.minVersions, hubRepoID)
	} else {
		if d.minVersions == nil {
			d.minVersions = map[string]string{}
		}
		d.minVersions[hubRepoID] = version
	}
	d.mu.Unlock()
	d.Wake()
	return nil
}

// MinClientVersion returns hubRepoID's minimum client version, "" for none.
func (d *Dispatcher) MinClientVersion(hubRepoID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.minVersions[hubRepoID]
}

// meetsMinVersionLocked reports whether w may take hubRepoID's work.
func (d *Dispatcher) meetsMinVersionLocked(hubRepoID string, w *workerState) bool {
	minimum := d.minVersions[hubRepoID]
	if minimum == "" {
		return true
	}
	order, ok := hubversion.Compare(w.ClientVersion, minimum)
	return ok && order >= 0
}

// exemptFromMinVersion reports whether labels mark a release run's own fix,
// conflict or combined-change review bead, which is never held back by a
// repository's minimum client version.
func exemptFromMinVersion(labels []string) bool {
	for _, raw := range labels {
		l := strings.TrimSpace(raw)
		switch {
		case l == "release-conflict", l == "release-combined-review":
			return true
		case strings.HasPrefix(l, "release-run:") && len(l) > len("release-run:"):
			return true
		}
	}
	return false
}

// Wake asks Run for an immediate tick.
func (d *Dispatcher) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run syncs the static repositories, then ticks every Interval (and on
// Wake) until ctx ends. Tick errors are logged, never fatal.
func (d *Dispatcher) Run(ctx context.Context) error {
	if err := d.SyncRepos(ctx); err != nil {
		d.log.Warn("hub dispatch: syncing static repos", "err", err)
	}
	t := time.NewTicker(d.opts.Interval)
	defer t.Stop()
	for {
		if err := d.Tick(ctx); err != nil {
			d.log.Warn("hub dispatch tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-d.wake:
		}
	}
}

// Attach registers a worker's Connect stream, replacing an older stream of
// the same client, and returns the func that detaches this stream (a no-op
// once a newer stream replaced it). The worker receives no lease until its
// first WorkerCapacity; its leases outlive a detach until they are reported
// or expire.
func (d *Dispatcher) Attach(w Worker) (detach func()) {
	st := &workerState{Worker: w}
	d.mu.Lock()
	d.workers[w.ClientID] = st
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.workers[w.ClientID] == st {
			delete(d.workers, w.ClientID)
		}
	}
}

// worker returns the attached worker of clientID on sessionID, or nil.
func (d *Dispatcher) worker(clientID, sessionID string) *workerState {
	if w := d.workers[clientID]; w != nil && w.SessionID == sessionID {
		return w
	}
	return nil
}

// Tick sweeps expired leases and dispatches every repository that has an
// available worker. Per-repository failures are joined, not fatal.
func (d *Dispatcher) Tick(ctx context.Context) error {
	errsOut := d.tickDispatch(ctx)
	// Vault revocation and the orphan sweep are HTTP calls: they run after
	// d.mu is released so a Vault outage cannot stall the workers' streams.
	d.flushVaultRevokes(ctx)
	d.flushAcceptanceWakes(ctx)
	return errors.Join(append(errsOut, d.sweepVault(ctx))...)
}

// tickDispatch is the part of Tick that needs d.mu: ack/expiry sweep and
// dispatch.
func (d *Dispatcher) tickDispatch(ctx context.Context) []error {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for k, at := range d.refusals {
		if now.Sub(at) >= d.opts.RefusalCooldown {
			delete(d.refusals, k)
		}
	}
	errsOut := []error{d.sweepLocked(ctx, now)}
	var repos []string
	for _, w := range d.workers {
		if w.available() && !slices.Contains(repos, w.HubRepoID) {
			repos = append(repos, w.HubRepoID)
		}
	}
	slices.Sort(repos)
	dispatched := make(map[string]bool, len(repos))
	for _, id := range repos {
		dispatched[id] = true
		err := d.dispatchRepoLocked(ctx, id, now)
		if errors.Is(err, errVaultMint) {
			break // already logged; Vault is shared: one failed mint per tick, not one per repo
		}
		if err != nil {
			errsOut = append(errsOut, fmt.Errorf("repo %s: %w", id, err))
		}
	}
	d.reconcileIdleBeadDrainsLocked(ctx, dispatched)
	return errsOut
}

// trackerFor opens the tracker of hubRepoID.
func (d *Dispatcher) trackerFor(ctx context.Context, hubRepoID string) (beads.Client, error) {
	repo, err := d.store.GetRepo(ctx, hubRepoID)
	if err != nil {
		return nil, err
	}
	return d.trackers(repo)
}

// dispatchRepoLocked leases one repository's work: first every finished
// epic drain's pending acceptance run, then the ready drained beads in drain
// priority order (see drainPriorities).
func (d *Dispatcher) dispatchRepoLocked(ctx context.Context, hubRepoID string, now time.Time) error {
	var allWorkers, minWorkers []*workerState
	for _, w := range d.workers {
		if w.HubRepoID != hubRepoID {
			continue
		}
		allWorkers = append(allWorkers, w)
		if d.meetsMinVersionLocked(hubRepoID, w) {
			minWorkers = append(minWorkers, w)
		}
	}
	drains, err := d.store.ListDrains(ctx, hubRepoID)
	if err != nil || len(drains) == 0 {
		return err
	}
	repo, err := d.store.GetRepo(ctx, hubRepoID)
	if err != nil {
		return err
	}
	tr, err := d.trackers(repo)
	if err != nil {
		return err
	}
	defaultBranch := repo.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	unfinished, err := tr.Unfinished()
	if err != nil {
		return err
	}
	drains = d.pruneClosedBeadDrainsLocked(ctx, hubRepoID, tr, drains, unfinished)
	if len(drains) == 0 {
		return nil
	}
	ready, err := tr.Ready()
	if err != nil {
		return err
	}
	// Defence in depth: bd ready already withholds a child of a blocked epic
	// (blocks on the epic, at any depth through parent-child), but the
	// dispatcher must not depend on the tracker version for that rule. The
	// guard reads only the unfinished listing already held this tick, so it
	// costs no tracker call. An edge counts only while its blocker is still
	// unfinished (BlockingEdges), so a closed blocker lifts the gate.
	edges := beads.BlockingEdges(unfinished)
	gated := selection.GatedByAncestor(unfinished, func(id string) bool { return len(edges[id]) > 0 })
	ready = slices.DeleteFunc(ready, func(r beads.Record) bool {
		_, g := gated[r.ID]
		return g
	})
	live, err := d.store.ListLeases(ctx, hubstore.LeaseFilter{HubRepoID: hubRepoID, States: liveStates})
	if err != nil {
		return err
	}
	leased := make([]string, 0, len(live))
	active := map[string]int{}
	for _, l := range live {
		leased = append(leased, l.BeadID)
		active[l.WorkerClientID]++
	}
	ranks := drainPriorities(drains, unfinished, ready)
	// A finished epic's acceptance run is leased before any bead: it is all
	// that stands between the epic and its merge, so it must not wait for the
	// ready beads to run out (they rarely do while the fleet is busy).
	accepted, held, err := d.dispatchAcceptanceLocked(ctx, tr, repo, byPriority(drains, ranks), unfinished, leased, minWorkers, active, now)
	if err != nil {
		return err
	}
	leased = append(leased, accepted...)
	scopes, epicDrains := drainScopes(drains, ranks, unfinished, leased)
	postMerge := make(map[string]struct{})
	for _, sc := range scopes {
		for id := range sc.Scope.PostMerge {
			postMerge[id] = struct{}{}
		}
	}
	sel := selection.SelectDrains(ready, scopes, selection.Options{
		ExcludeIDs:    leased,
		ProseBlockers: beads.ProseBlockers(ready, unfinished),
	})
	for _, c := range sel.Candidates {
		if held > 0 && freeSlots(minWorkers) <= held {
			break // the rest wait for the acceptance runs whose tips are being read
		}
		pool := minWorkers
		if exemptFromMinVersion(c.Labels) {
			pool = allWorkers
		}
		req := RequirementsOf(c.Labels)
		w := pickWorker(pool, req, active, func(clientID string) bool {
			_, refused := d.refusals[refusalKey{hubRepoID, c.BeadID, clientID}]
			return refused
		})
		if w == nil {
			continue
		}
		drainEpic := ""
		if epicDrains[c.FocusEpic] {
			drainEpic = c.FocusEpic
		}
		targetBranch := ""
		if c.TargetDefaultBranch {
			targetBranch = defaultBranch
		}
		spec := leaseSpec{
			BeadID: c.BeadID, Title: c.Title, Labels: c.Labels, Workflow: candidateWorkflow(c, postMerge),
			TargetBranch: targetBranch, DrainEpic: drainEpic,
		}
		ok, err := d.leaseLocked(ctx, tr, hubRepoID, spec, w, now)
		if ok {
			w.freeSlots--
			active[w.ClientID]++
		}
		if err != nil {
			return err // Vault mint failed: stop rather than retry every candidate
		}
	}
	return nil
}

// candidateWorkflow chooses the lease workflow for c. An explicit selection
// workflow wins; otherwise deploy-labelled, post-merge-labelled, and
// PostMergeSet beads run under events.WorkflowDeploy, and all others default
// to defaultWorkflow.
func candidateWorkflow(c selection.Candidate, postMerge map[string]struct{}) string {
	if c.Workflow != "" {
		return c.Workflow
	}
	if selection.IsDeployBead(c) || selection.IsPostMerge(c) {
		return events.WorkflowDeploy
	}
	if _, ok := postMerge[c.BeadID]; ok {
		return events.WorkflowDeploy
	}
	return defaultWorkflow
}

// freeSlots is the free slots of workers that take leases now.
func freeSlots(workers []*workerState) int {
	n := 0
	for _, w := range workers {
		if w.available() {
			n += w.freeSlots
		}
	}
	return n
}

// noPriority is the tier of a drain whose bead reports no priority: last.
const noPriority = 99

// drainPriorities is each drain's tier, keyed by drain bead id: the drain
// bead's own tracker priority read fresh this tick (an epic's priority for an
// epic drain), noPriority when it has none, as the standalone scheduler ranks
// its drains. A lower tier is served first; drains of one tier share the
// fleet (selection.SelectDrains), ties keeping rank order. A bead's priority
// orders it only within its own drain, so raising a drain's bead priority
// (`bd update <id> --priority N`) is how a drain is moved ahead of others.
func drainPriorities(drains []hubstore.Drain, unfinished, ready []beads.Record) map[string]int {
	byID := make(map[string]*int, len(unfinished)+len(ready))
	for _, list := range [][]beads.Record{unfinished, ready} {
		for _, rec := range list {
			if _, seen := byID[rec.ID]; !seen && rec.ID != "" {
				byID[rec.ID] = rec.Priority
			}
		}
	}
	out := make(map[string]int, len(drains))
	for _, dr := range drains {
		out[dr.BeadID] = noPriority
		if p := byID[dr.BeadID]; p != nil {
			out[dr.BeadID] = *p
		}
	}
	return out
}

// byPriority is drains stable-sorted by tier, so ties keep rank order.
func byPriority(drains []hubstore.Drain, tiers map[string]int) []hubstore.Drain {
	out := slices.Clone(drains)
	slices.SortStableFunc(out, func(a, b hubstore.Drain) int { return cmp.Compare(tiers[a.BeadID], tiers[b.BeadID]) })
	return out
}

// drainScopes resolves drains, in rank order, into selection scopes tiered by
// tiers (drainPriorities): an epic drain is the epic and its unfinished
// subtree (or, with max_priority, selection's ceiling plan over it), a bead
// drain the bead alone. A bead under several drains belongs to the first in
// rank order. It also returns which scope epics are epic drains.
//
// A ceiling drain never pulls in a bead another drain holds (its natural
// subtree, or a bead drain's own bead), as the standalone scheduler's
// ceilingContext: otherwise an earlier-ranked, lower-priority ceiling drain
// could claim a higher-priority bead drain's bead and serve it at its own
// tier.
func drainScopes(drains []hubstore.Drain, tiers map[string]int, unfinished []beads.Record, leased []string) ([]selection.DrainScope, map[string]bool) {
	children := beads.IndexChildren(unfinished)
	subtrees := map[string][]beads.Record{}
	natural := map[string]map[string]struct{}{}
	for _, dr := range drains {
		if dr.Kind == "epic" {
			sub := children.Subtree(dr.BeadID)
			subtrees[dr.BeadID] = sub
			natural[dr.BeadID] = memberSet(dr.BeadID, sub)
		} else {
			natural[dr.BeadID] = map[string]struct{}{dr.BeadID: {}}
		}
	}
	var edges map[string][]string
	claimed := map[string]struct{}{}
	epics := map[string]bool{}
	out := make([]selection.DrainScope, 0, len(drains))
	for _, dr := range drains {
		allowed := map[string]struct{}{}
		for _, id := range dr.Allowed {
			allowed[id] = struct{}{}
		}
		var scope selection.FocusScope
		switch {
		case dr.Kind != "epic":
			scope = selection.BeadScope(dr.BeadID)
			for id := range allowed {
				scope.Allowed[id] = struct{}{}
			}
		case dr.MaxPriority != nil:
			if edges == nil {
				edges = beads.BlockingEdges(unfinished)
			}
			elsewhere := map[string]struct{}{}
			for epic, set := range natural {
				if epic == dr.BeadID {
					continue
				}
				for id := range set {
					elsewhere[id] = struct{}{}
				}
			}
			sub := subtrees[dr.BeadID]
			plan := selection.PlanCeiling(dr.BeadID, *dr.MaxPriority, sub, unfinished, edges, elsewhere)
			scope = selection.CeilingScope(dr.BeadID, *dr.MaxPriority, plan, sub, allowed)
		default:
			scope = selection.FocusScope{Epic: dr.BeadID, Members: natural[dr.BeadID], Allowed: allowed}
		}
		if dr.Kind == "epic" {
			epics[dr.BeadID] = true
			scope.PostMerge = selection.PostMergeSet(dr.BeadID, unfinished)
			scope.Integrated = dr.Closeout != nil && dr.Closeout.Stage == model.CloseoutPostMerge
		}
		own := map[string]struct{}{}
		running := 0
		for id := range scope.Members {
			if _, taken := claimed[id]; taken {
				continue
			}
			own[id] = struct{}{}
			claimed[id] = struct{}{}
			if slices.Contains(leased, id) {
				running++
			}
		}
		scope.Members = own
		out = append(out, selection.DrainScope{Scope: scope, Priority: tiers[dr.BeadID], Active: running})
	}
	return out, epics
}

func memberSet(epic string, sub []beads.Record) map[string]struct{} {
	set := map[string]struct{}{epic: {}}
	for _, r := range sub {
		set[r.ID] = struct{}{}
	}
	return set
}

// leaseSpec is what one lease dispatches: the bead, the workflow it runs and
// where. BeforePush, when set, runs after the Dolt claim and before the
// DispatchLease is pushed; its failure gives the lease back.
type leaseSpec struct {
	BeadID, Title string
	Labels        []string
	Workflow      string
	TargetBranch  string
	DrainEpic     string
	BeforePush    func() error
}

// leaseLocked leases spec to w: store row, Dolt claim, DispatchLease push. It
// reports whether the worker now holds the lease. The error is non-nil
// (errVaultMint) only when minting the lease's Vault token failed and the
// lease was given back: the caller stops dispatching for the tick.
func (d *Dispatcher) leaseLocked(
	ctx context.Context, tr beads.Client, hubRepoID string, spec leaseSpec, w *workerState, now time.Time,
) (bool, error) {
	workflow := spec.Workflow
	l, err := d.store.CreateLease(ctx, hubstore.NewLease{
		HubRepoID: hubRepoID, BeadID: spec.BeadID, WorkerClientID: w.ClientID, WorkerSessionID: w.SessionID,
		Workflow: workflow, TargetBranch: spec.TargetBranch, DrainEpic: spec.DrainEpic, Now: now, ExpiresAt: now.Add(d.opts.LeaseTTL),
	})
	if err != nil {
		if !errors.Is(err, hubstore.ErrActiveLeaseExists) {
			d.log.Warn("hub dispatch: creating lease", "repo", hubRepoID, "bead", spec.BeadID, "err", err)
		}
		return false, nil
	}
	if err := tr.Claim(spec.BeadID); err != nil && !errors.Is(err, beads.ErrClaimAdopted) {
		d.log.Info("hub dispatch: claim lost", "repo", hubRepoID, "bead", spec.BeadID, "err", err)
		if derr := d.store.DeleteLease(ctx, l.LeaseID); derr != nil {
			d.log.Warn("hub dispatch: rolling back lease", "lease", l.LeaseID, "err", derr)
		}
		return false, nil
	}
	if spec.BeforePush != nil {
		if err := spec.BeforePush(); err != nil {
			d.log.Warn("hub dispatch: preparing lease; releasing", "lease", l.LeaseID, "bead", spec.BeadID, "err", err)
			d.releaseUnpushedLocked(ctx, tr, l, "lease preparation failed", now)
			return false, nil
		}
	}
	vaultToken, err := d.mintVaultTokenLocked(ctx, l, hubRepoID, workflow)
	if err != nil {
		d.log.Warn("hub dispatch: minting lease vault token; releasing", "lease", l.LeaseID, "err", err)
		d.releaseUnpushedLocked(ctx, tr, l, "vault token mint failed", now)
		return false, fmt.Errorf("%w: %w", errVaultMint, err)
	}
	dl := &hubpb.DispatchLease{
		LeaseId: l.LeaseID, FencingToken: l.FencingToken, HubRepoId: hubRepoID, BeadId: spec.BeadID,
		Workflow: workflow, TargetBranch: l.TargetBranch, DrainEpic: spec.DrainEpic,
		ExpiresAt: wireTime(l.ExpiresAt), BeadTitle: spec.Title, BeadLabels: slices.Clone(spec.Labels),
		VaultToken: vaultToken,
	}
	msg := &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DispatchLease{DispatchLease: dl}}
	if err := w.Send(msg); err != nil {
		d.log.Info("hub dispatch: push failed; releasing", "lease", l.LeaseID, "client", w.ClientID, "err", err)
		d.releaseUnpushedLocked(ctx, tr, l, "dispatch push failed", now)
		return false, nil
	}
	d.log.Info("hub dispatch: leased", "repo", hubRepoID, "bead", spec.BeadID, "client", w.ClientID,
		"lease", l.LeaseID, "fencing", l.FencingToken, "workflow", workflow)
	return true, nil
}

// releaseUnpushedLocked gives back a lease whose DispatchLease never reached
// the worker: the bead is released in Dolt, the lease released, and any minted
// Vault token revoked.
func (d *Dispatcher) releaseUnpushedLocked(ctx context.Context, tr beads.Client, l hubstore.Lease, reason string, now time.Time) {
	if rerr := tr.Release(l.BeadID, ""); rerr != nil {
		// The row stays pending_ack; the ack-timeout sweep retries.
		d.log.Warn("hub dispatch: releasing unpushed bead", "bead", l.BeadID, "err", rerr)
		return
	}
	_ = d.store.TransitionLease(ctx, hubstore.LeaseTransition{
		LeaseID: l.LeaseID, Fencing: l.FencingToken, From: []hubstore.LeaseState{hubstore.LeasePendingAck},
		To: hubstore.LeaseReleased, Reason: reason, Now: now,
	})
	d.queueVaultRevokeLocked(l.LeaseID)
	if l.Workflow == events.WorkflowAcceptance {
		d.resetAcceptanceLocked(tr, l.BeadID, now)
	}
}

// wireTime formats t as RFC 3339 UTC, the lotan.hub.v1 timestamp form.
func wireTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// pruneClosedBeadDrainsLocked removes standalone kind="bead" drains whose
// tracker status is closed and returns the remaining drains. Epic drains are
// left untouched (internal/hubcloseout owns them).
func (d *Dispatcher) pruneClosedBeadDrainsLocked(
	ctx context.Context, hubRepoID string, tr beads.Client, drains []hubstore.Drain, unfinished []beads.Record,
) []hubstore.Drain {
	if !hasBeadDrain(drains) {
		return drains
	}
	openIDs := make(map[string]struct{}, len(unfinished))
	for _, r := range unfinished {
		openIDs[r.ID] = struct{}{}
	}
	kept := make([]hubstore.Drain, 0, len(drains))
	for _, dr := range drains {
		if dr.Kind != "bead" {
			kept = append(kept, dr)
			continue
		}
		if _, open := openIDs[dr.BeadID]; open {
			kept = append(kept, dr)
			continue
		}
		if !d.isBeadClosed(tr, hubRepoID, dr.BeadID) {
			kept = append(kept, dr)
			continue
		}
		if !d.removeBeadDrainLocked(ctx, hubRepoID, dr.BeadID) {
			kept = append(kept, dr)
		}
	}
	return kept
}

// reconcileIdleBeadDrainsLocked prunes closed standalone kind="bead" drains on
// repositories that had no available worker during this tick.
func (d *Dispatcher) reconcileIdleBeadDrainsLocked(ctx context.Context, dispatched map[string]bool) {
	repos, err := d.store.ListRepos(ctx)
	if err != nil {
		d.log.Warn("hub dispatch: listing repos for bead drain reconciliation", "err", err)
		return
	}
	for _, repo := range repos {
		if dispatched[repo.HubRepoID] {
			continue
		}
		drains, err := d.store.ListDrains(ctx, repo.HubRepoID)
		if err != nil {
			d.log.Warn("hub dispatch: listing drains for reconciliation", "repo", repo.HubRepoID, "err", err)
			continue
		}
		if !hasBeadDrain(drains) {
			continue
		}
		tr, err := d.trackers(repo)
		if err != nil {
			d.log.Debug("hub dispatch: opening tracker for bead drain reconciliation", "repo", repo.HubRepoID, "err", err)
			continue
		}
		unfinished, err := tr.Unfinished()
		if err != nil {
			// Deliberately skip this repo on Unfinished() failure (fail-safe; retried next tick).
			d.log.Debug("hub dispatch: listing unfinished beads for bead drain reconciliation", "repo", repo.HubRepoID, "err", err)
			continue
		}
		_ = d.pruneClosedBeadDrainsLocked(ctx, repo.HubRepoID, tr, drains, unfinished)
	}
}

func hasBeadDrain(drains []hubstore.Drain) bool {
	for _, dr := range drains {
		if dr.Kind == "bead" {
			return true
		}
	}
	return false
}

func (d *Dispatcher) isBeadClosed(tr beads.Client, hubRepoID, beadID string) bool {
	status, err := tr.StatusOf(beadID)
	if err != nil {
		d.log.Warn("hub dispatch: checking bead drain status", "repo", hubRepoID, "bead", beadID, "err", err)
		return false
	}
	_, closed := beads.SatisfiedStatuses[strings.ToLower(status)]
	return closed
}

// removeBeadDrainLocked removes a closed standalone bead drain from the store
// and logs the outcome. It reports whether the drain is gone (removed or
// already absent).
func (d *Dispatcher) removeBeadDrainLocked(ctx context.Context, hubRepoID, beadID string) bool {
	err := d.store.RemoveDrain(ctx, hubRepoID, beadID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		d.log.Warn("hub dispatch: removing closed bead drain", "repo", hubRepoID, "bead", beadID, "err", err)
		return false
	}
	if err == nil {
		d.log.Info("hub dispatch: removed closed bead drain", "repo", hubRepoID, "bead", beadID)
	}
	return true
}

// removeClosedBeadDrainLocked idempotently removes a standalone kind="bead"
// drain after its bead reached a terminal closed status.
func (d *Dispatcher) removeClosedBeadDrainLocked(ctx context.Context, hubRepoID, beadID string) {
	drains, err := d.store.ListDrains(ctx, hubRepoID)
	if err != nil {
		d.log.Warn("hub dispatch: listing drains after close", "repo", hubRepoID, "bead", beadID, "err", err)
		return
	}
	for _, dr := range drains {
		if dr.BeadID == beadID && dr.Kind == "bead" {
			d.removeBeadDrainLocked(ctx, hubRepoID, beadID)
			return
		}
	}
}
