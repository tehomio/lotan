// Hub-worker mode ([server] mode = "worker"): the lease seam a hub client
// and the scheduler share, the Beads decorator that fences tracker writes,
// and the tick's lease phases (abort, start, capacity).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/worktrees"
)

// Lease outcomes a LeaseReport carries (hubdispatch's OutcomeCompleted,
// OutcomeParked and OutcomeFailed; the hub applies a parked or failed
// outcome to the tracker itself).
const (
	LeaseOutcomeCompleted = "completed"
	LeaseOutcomeParked    = "parked"
	LeaseOutcomeFailed    = "failed"
)

// Action kinds the lease phases put in a tick report.
const (
	// LeaseRefusedKind is a DispatchLease the worker answered
	// LeaseAck{accepted: false}: subject = the bead, detail = the reason.
	LeaseRefusedKind = "lease-refused"
	// LeaseAbortedKind is a lease the hub aborted (AbortLease or
	// LeaseRenewed{valid: false}); its pane was ended without touching the
	// tracker. subject = the run, detail = the hub's reason.
	LeaseAbortedKind = "lease-aborted"
)

// maxRecentAborts bounds the aborts of unheld leases a HubWorker remembers.
const maxRecentAborts = 64

// startingHold is the hold a worker advertises before its first tick has
// measured its free slots.
const startingHold = "starting: the worker has not measured its free slots yet"

// errHubWorkerLocalSelection is what the hub-worker Beads decorator answers a
// local Ready or Claim: a worker never selects or claims a bead itself.
var errHubWorkerLocalSelection = errs.Beadsf(
	`hub worker mode ([server] mode = "worker"): beads are selected and claimed by lotan-server, never locally`)

// HubWorker is the lease seam between a worker-mode loop's hub client (the
// producer: it hands over DispatchLease, AbortLease and LeaseRenewed messages
// and sends what the outbox holds) and its Scheduler (the consumer: each tick
// starts or refuses the pending leases, ends the aborted ones and publishes
// the worker's capacity). It is safe for concurrent use. Build one with
// NewHubWorker.
type HubWorker struct {
	mu sync.Mutex
	// pending is the leases received and not yet started or refused.
	pending []*hubpb.DispatchLease
	// leases is every lease the worker holds, by lease id.
	leases map[string]*hubLease
	// aborts is the held leases the hub aborted, for the next tick to end.
	aborts []hubAbort
	// fenced is the beads whose lease was aborted: every tracker mutation for
	// them is dropped until a new lease for the bead is accepted.
	fenced map[string]struct{}
	// outbox is the LeaseAck and LeaseReport messages not yet sent. Every
	// LeaseReport in it is also journalled (lease.report_queued on the
	// scheduler run) until Sent settles it, so a restart re-sends it.
	outbox []*hubpb.ConnectRequest
	// journal is where the durable outbox is journalled; nil journals
	// nothing.
	journal *store.Store
	// reported is the leases whose LeaseReport this process queued, so a
	// re-read of the journal does not queue one twice.
	reported map[string]struct{}
	// aborted is the last few leases aborted while not held (already taken
	// from pending, not yet held), so the tick does not start them.
	aborted []string
	// errs is the journalling failures for the next tick to report.
	errs []string
	// free and hold are the last published capacity; measured is whether a
	// tick has published one at all.
	free     int
	hold     string
	measured bool
	// admit is how many leases the next tick could start, as last
	// published: the free slots capped by max_spawns_per_tick, 0 under a
	// hold. The worker advertises admit less the leases already waiting
	// (pending) and those a running tick took and has not settled
	// (inflight), so the hub never pushes more leases than the next tick
	// admits and an excess lease's refusal cannot free a slot the worker
	// never had.
	admit    int
	inflight int

	// ended runs with the Vault token file path of every lease that ends
	// (reported, refused, failed or aborted), under mu; nil does nothing. The
	// scheduler uses it to remove that lease's own token file.
	ended func(vaultFile string)

	wake   chan struct{}
	notify chan struct{}
}

// hubLease is one lease the worker holds.
type hubLease struct {
	id       string
	fencing  uint32
	beadID   string
	runID    string
	runDir   string
	workflow string
	// acked is whether LeaseAck{accepted: true} was queued; before it, an end
	// of the lease is a refusal, after it a LeaseReport.
	acked bool
	// reaped is whether reap recorded run.reaped for this lease's closed-bead
	// run before archiving it, so reconcile reports completed rather than
	// failed once the archived run leaves board.Runs.
	reaped bool
	// acceptanceReason holds the bounded "acceptance-report-v1:<json>" payload
	// (or error text) captured before archiveRun moves <runDir>.
	acceptanceReason string
	prURL            string
	branch           string
	// vaultFile is the path of this lease's own Vault token file; "" when it
	// has none.
	vaultFile string
	// vaultExpiresAt is the RFC 3339 UTC expiry of the Vault token currently
	// staged at vaultFile; "" when unknown or no token file is held.
	vaultExpiresAt string
}

// hubAbort is one abort the hub ordered.
type hubAbort struct {
	lease  hubLease
	reason string
}

// NewHubWorker builds an empty lease seam.
func NewHubWorker() *HubWorker {
	return &HubWorker{
		leases:   map[string]*hubLease{},
		fenced:   map[string]struct{}{},
		reported: map[string]struct{}{},
		hold:     startingHold,
		wake:     make(chan struct{}, 1),
		notify:   make(chan struct{}, 1),
	}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Wake fires when the scheduler has lease work: a lease arrived or an abort
// was ordered. A conductor's cadence selects on it so a lease is acked well
// within the hub's ack timeout.
func (h *HubWorker) Wake() <-chan struct{} { return h.wake }

// Changed fires when the outbox gained a message or the capacity changed;
// the hub client then sends both.
func (h *HubWorker) Changed() <-chan struct{} { return h.notify }

// Lease queues a DispatchLease for the next tick. A lease already pending or
// held is ignored.
func (h *HubWorker) Lease(l *hubpb.DispatchLease) {
	if l == nil || l.GetLeaseId() == "" {
		return
	}
	h.mu.Lock()
	_, held := h.leases[l.GetLeaseId()]
	dup := held || slices.ContainsFunc(h.pending, func(p *hubpb.DispatchLease) bool { return p.GetLeaseId() == l.GetLeaseId() })
	if !dup {
		h.pending = append(h.pending, l)
	}
	h.mu.Unlock()
	if !dup {
		signal(h.wake)
	}
}

// Renewed applies a LeaseRenewed: an invalid lease is aborted; a valid one
// with a refreshed Vault token atomically replaces the lease's staged token
// file without holding h.mu across file staging.
func (h *HubWorker) Renewed(r *hubpb.LeaseRenewed) {
	if r == nil {
		return
	}
	if !r.GetValid() {
		reason := r.GetAbortReason()
		if reason == "" {
			reason = "the hub no longer holds this lease"
		}
		h.Abort(&hubpb.AbortLease{LeaseId: r.GetLeaseId(), FencingToken: r.GetFencingToken(), Reason: reason})
		return
	}
	vt := r.GetVaultToken()
	token := vt.GetToken()
	if token == "" {
		return
	}

	h.mu.Lock()
	l, ok := h.leases[r.GetLeaseId()]
	if !ok || (r.GetFencingToken() != 0 && r.GetFencingToken() != l.fencing) || l.vaultFile == "" {
		h.mu.Unlock()
		return
	}
	leaseID := l.id
	targetPath := l.vaultFile
	expectedFencing := l.fencing
	h.mu.Unlock()

	tmpPath, err := writeVaultRefreshTemp(filepath.Dir(targetPath), token)
	if err != nil {
		h.mu.Lock()
		if cur, ok := h.leases[leaseID]; ok && cur.fencing == expectedFencing && cur.vaultFile == targetPath {
			if errors.Is(err, os.ErrNotExist) {
				cur.vaultFile = ""
				cur.vaultExpiresAt = ""
			}
			h.errs = append(h.errs, sanitizeVaultRefreshErr(leaseID, "stage", err, token))
		}
		h.mu.Unlock()
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	cur, ok := h.leases[leaseID]
	if !ok || cur.fencing != expectedFencing || cur.vaultFile != targetPath {
		_ = os.Remove(tmpPath)
		return
	}
	info, err := os.Lstat(targetPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		if errors.Is(err, os.ErrNotExist) {
			cur.vaultFile = ""
			cur.vaultExpiresAt = ""
		}
		h.errs = append(h.errs, sanitizeVaultRefreshErr(leaseID, "stat", err, token))
		return
	}
	if !info.Mode().IsRegular() {
		_ = os.Remove(tmpPath)
		h.errs = append(h.errs, fmt.Sprintf("hub lease %s: vault token refresh refused: target is not a regular file", leaseID))
		return
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		h.errs = append(h.errs, sanitizeVaultRefreshErr(leaseID, "rename", err, token))
		return
	}
	cur.vaultExpiresAt = vt.GetExpiresAt()
}

// Abort orders the lease's run ended without touching the tracker. A lease
// still pending is dropped; a held one is fenced at once (every tracker
// mutation for its bead is dropped) and its pane ended by the next tick. An
// unknown lease, or one whose fencing token is newer than the abort's, is
// ignored.
func (h *HubWorker) Abort(a *hubpb.AbortLease) {
	if a == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	waiting := len(h.pending)
	h.pending = slices.DeleteFunc(h.pending, func(p *hubpb.DispatchLease) bool { return p.GetLeaseId() == a.GetLeaseId() })
	if len(h.pending) != waiting {
		// The dropped lease no longer counts against the advertised capacity.
		signal(h.notify)
	}
	l, ok := h.leases[a.GetLeaseId()]
	if !ok {
		// Possibly taken from pending by a tick that has not held it yet.
		if !slices.Contains(h.aborted, a.GetLeaseId()) {
			h.aborted = append(h.aborted, a.GetLeaseId())
			if len(h.aborted) > maxRecentAborts {
				h.aborted = h.aborted[1:]
			}
		}
		return
	}
	if a.GetFencingToken() != 0 && a.GetFencingToken() < l.fencing {
		return
	}
	delete(h.leases, l.id)
	if h.ended != nil {
		h.ended(l.vaultFile)
	}
	h.fenced[l.beadID] = struct{}{}
	h.aborts = append(h.aborts, hubAbort{lease: *l, reason: a.GetReason()})
	signal(h.wake)
	signal(h.notify)
}

// Capacity is the worker's capacity to advertise: the leases its next tick
// would admit (the free slots the last tick published, capped by
// max_spawns_per_tick, less the leases already waiting or being started),
// the hold the last tick published, and every lease it holds.
func (h *HubWorker) Capacity() *hubpb.WorkerCapacity {
	h.mu.Lock()
	defer h.mu.Unlock()
	intake := h.admit - len(h.pending) - h.inflight
	c := &hubpb.WorkerCapacity{FreeSlots: int32(max(0, min(intake, 1<<20))), HoldReason: h.hold} //nolint:gosec // clamped
	if !h.measured {
		c.FreeSlots = 0
	}
	ids := make([]string, 0, len(h.leases))
	for id := range h.leases {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		l := h.leases[id]
		c.ActiveLeases = append(c.ActiveLeases, &hubpb.ActiveLeaseStatus{
			LeaseId: l.id, FencingToken: l.fencing, BeadId: l.beadID, RunId: l.runID,
		})
	}
	return c
}

// RenewIDs is the leases to renew: every held lease the worker accepted.
func (h *HubWorker) RenewIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var ids []string
	for id, l := range h.leases {
		if l.acked {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// VaultTokenExpiries returns the RFC 3339 UTC expiry of the Vault token
// currently staged on disk for every accepted held lease that has one.
func (h *HubWorker) VaultTokenExpiries() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out map[string]string
	for id, l := range h.leases {
		if !l.acked || l.vaultFile == "" || l.vaultExpiresAt == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[id] = l.vaultExpiresAt
	}
	return out
}

// HeldLeaseDirs returns the run directory and authoritative fencing token of
// every lease the worker currently holds, sorted by lease id.
func (h *HubWorker) HeldLeaseDirs() []worker.HeldLeaseDir {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]worker.HeldLeaseDir, 0, len(h.leases))
	for _, l := range h.leases {
		if l.runDir == "" {
			continue
		}
		out = append(out, worker.HeldLeaseDir{
			LeaseID:      l.id,
			FencingToken: l.fencing,
			RunID:        l.runID,
			RunDir:       l.runDir,
		})
	}
	slices.SortFunc(out, func(a, b worker.HeldLeaseDir) int {
		return strings.Compare(a.LeaseID, b.LeaseID)
	})
	return out
}

// TakeOutbox removes and returns the queued LeaseAck and LeaseReport
// messages, oldest first.
func (h *HubWorker) TakeOutbox() []*hubpb.ConnectRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.outbox
	h.outbox = nil
	return out
}

// Requeue puts messages a send failed on back at the head of the outbox, for
// delivery after the next reconnect.
func (h *HubWorker) Requeue(msgs []*hubpb.ConnectRequest) {
	if len(msgs) == 0 {
		return
	}
	h.mu.Lock()
	h.outbox = append(slices.Clone(msgs), h.outbox...)
	h.mu.Unlock()
}

// Sent settles a sent LeaseReport in the journal, so a restart no longer
// re-sends it. Other messages need nothing.
func (h *HubWorker) Sent(m *hubpb.ConnectRequest) {
	r := m.GetLeaseReport()
	if r == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.persistLocked(events.LeaseReportDelivered, map[string]any{
		events.LeaseReportLeaseIDKey: r.GetLeaseId(), events.LeaseReportFencingTokenKey: r.GetFencingToken(),
	})
}

// persistLocked journals one durable-outbox event on the scheduler run; a
// failure is kept for the next tick to report. Callers hold h.mu.
func (h *HubWorker) persistLocked(event string, data map[string]any) {
	if h.journal == nil {
		return
	}
	if _, err := h.journal.Record(config.SchedulerRunID, event, data, events.ActorScheduler); err != nil {
		h.errs = append(h.errs, fmt.Sprintf("hub lease outbox: %v", err))
	}
}

// takeErrors removes and returns the journalling failures.
func (h *HubWorker) takeErrors() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.errs
	h.errs = nil
	return out
}

// queue appends one message to the outbox. Callers hold h.mu.
func (h *HubWorker) queue(m *hubpb.ConnectRequest) {
	h.outbox = append(h.outbox, m)
	signal(h.notify)
}

// takePending removes and returns the pending leases; they count against
// the advertised capacity until the tick publishes.
func (h *HubWorker) takePending() []*hubpb.DispatchLease {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.pending
	h.pending = nil
	h.inflight = len(out)
	return out
}

// takeAborts removes and returns the aborts to act on.
func (h *HubWorker) takeAborts() []hubAbort {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.aborts
	h.aborts = nil
	return out
}

// refuse answers a lease LeaseAck{accepted: false}.
func (h *HubWorker) refuse(l *hubpb.DispatchLease, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{
		LeaseId: l.GetLeaseId(), FencingToken: l.GetFencingToken(), Reason: reason,
	}}})
}

// holdLease records a lease the worker is about to start, before any tracker
// call its start can make, so the Beads decorator routes them to the hub. It
// reports false, holding nothing, when the hub already aborted the lease.
func (h *HubWorker) holdLease(l *hubpb.DispatchLease, runID, runDir, vaultFile string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := slices.Index(h.aborted, l.GetLeaseId()); i >= 0 {
		h.aborted = slices.Delete(h.aborted, i, i+1)
		return false
	}
	workflow, _ := leaseWorkflow(l.GetWorkflow())
	var vaultExpiresAt string
	if vaultFile != "" {
		vaultExpiresAt = l.GetVaultToken().GetExpiresAt()
	}
	h.leases[l.GetLeaseId()] = &hubLease{
		id: l.GetLeaseId(), fencing: l.GetFencingToken(), beadID: l.GetBeadId(),
		runID: runID, runDir: runDir, workflow: workflow,
		vaultFile: vaultFile, vaultExpiresAt: vaultExpiresAt,
	}
	delete(h.fenced, l.GetBeadId())
	return true
}

// restore holds a lease a previous process accepted (read back from the
// run's journal), so it is renewed and reported rather than expired, and
// queues its LeaseAck{accepted: true} again: the previous process may have
// died before sending it, and the hub ignores a repeated ack of a lease
// already active.
func (h *HubWorker) restore(l hubLease) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.leases[l.id]; ok {
		return
	}
	l.acked = true
	h.leases[l.id] = &l
	h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{
		LeaseId: l.id, FencingToken: l.fencing, Accepted: true, RunId: l.runID,
	}}})
}

// requeueReport queues a LeaseReport a previous process journalled and
// never sent, unless this process already queued one for the lease.
func (h *HubWorker) requeueReport(r *hubpb.LeaseReport) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.reported[r.GetLeaseId()]; ok {
		return
	}
	h.reported[r.GetLeaseId()] = struct{}{}
	h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: r}})
}

// accept answers a started lease LeaseAck{accepted: true}. It reports false
// when the lease is no longer held (its start ended it).
func (h *HubWorker) accept(leaseID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.leases[leaseID]
	if !ok {
		return false
	}
	l.acked = true
	h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{
		LeaseId: l.id, FencingToken: l.fencing, Accepted: true, RunId: l.runID,
	}}})
	return true
}

// leaseFor is the held lease covering beadID, or nil.
func (h *HubWorker) leaseFor(beadID string) *hubLease {
	for _, l := range h.leases {
		if l.beadID == beadID {
			return l
		}
	}
	return nil
}

// end ends the lease covering beadID with outcome: a lease not yet accepted
// is refused, an accepted one reported. handled is false when no lease
// covers the bead and it is not fenced, so the caller may act locally.
func (h *HubWorker) end(beadID, outcome, reason string) (handled bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, fenced := h.fenced[beadID]; fenced {
		return true
	}
	l := h.leaseFor(beadID)
	if l == nil {
		return false
	}
	h.endLocked(l, outcome, reason)
	return true
}

func (h *HubWorker) endLocked(l *hubLease, outcome, reason string) {
	delete(h.leases, l.id)
	if h.ended != nil {
		h.ended(l.vaultFile)
	}
	if !l.acked {
		h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{
			LeaseId: l.id, FencingToken: l.fencing, Reason: reason,
		}}})
		return
	}
	// Journalled before it is queued, so a restart before the send re-sends
	// it (a parked or failed outcome would otherwise be lost, and the hub
	// would expire the lease and re-dispatch the bead).
	h.persistLocked(events.LeaseReportQueued, map[string]any{
		events.LeaseReportLeaseIDKey: l.id, events.LeaseReportFencingTokenKey: l.fencing,
		events.LeaseReportRunKey: l.runID, events.LeaseReportOutcomeKey: outcome, events.LeaseReportReasonKey: reason,
		events.LeaseReportPRURLKey: l.prURL, events.LeaseReportBranchKey: l.branch,
	})
	h.reported[l.id] = struct{}{}
	h.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: &hubpb.LeaseReport{
		LeaseId: l.id, FencingToken: l.fencing, Outcome: outcome, Reason: reason, PrUrl: l.prURL, Branch: l.branch,
	}}})
}

// fencedBead reports whether beadID's lease was aborted.
func (h *HubWorker) fencedBead(beadID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.fenced[beadID]
	return ok
}

// holdsAcceptanceLease reports whether this worker currently holds an
// acceptance lease for beadID.
func (h *HubWorker) holdsAcceptanceLease(beadID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.leases {
		if l.beadID == beadID && l.workflow == events.WorkflowAcceptance {
			return true
		}
	}
	return false
}

// markReaped remembers that run ended via reap with its bead closed (and
// captures its latest PR URL and branch) before archiveRun moves the run out
// of board.Runs.
func (h *HubWorker) markReaped(run model.RunState) {
	h.markReapedWithReason(run, "")
}

// markAcceptanceReaped remembers that an acceptance run ended via reap and
// attaches the bounded report reason ("acceptance-report-v1:<json>" or
// capture failure detail) before archiveRun moves <runDir>.
func (h *HubWorker) markAcceptanceReaped(run model.RunState, reason string) {
	h.markReapedWithReason(run, reason)
}

func (h *HubWorker) markReapedWithReason(run model.RunState, acceptanceReason string) {
	if !run.BeadClosed {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.leases {
		if l.runID != run.RunID {
			continue
		}
		if run.PR != nil && run.PR.URL != "" {
			l.prURL = run.PR.URL
		}
		if run.Branch != "" {
			l.branch = run.Branch
		}
		if acceptanceReason != "" {
			l.acceptanceReason = acceptanceReason
		}
		l.reaped = true
	}
}

// reconcile reports every accepted lease whose run is no longer active on
// board, and remembers the pull request and branch of the rest. Only a run
// that ended reaped with its bead closed is reported completed; any other
// disappeared or inactive run (such as a manual `lotan release` or a handoff)
// is reported failed so the hub releases the bead for re-dispatch instead of
// closing it.
func (h *HubWorker) reconcile(board model.Board) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.leases {
		if !l.acked {
			continue
		}
		run, ok := board.Runs[l.runID]
		if ok {
			if run.PR != nil && run.PR.URL != "" {
				l.prURL = run.PR.URL
			}
			if run.Branch != "" {
				l.branch = run.Branch
			}
		}
		if ok && run.Active() {
			continue
		}
		if l.reaped || (ok && run.Lifecycle == model.LifecycleReaped && run.BeadClosed) {
			reason := "the run finished"
			if l.workflow == events.WorkflowAcceptance {
				if l.acceptanceReason != "" {
					reason = l.acceptanceReason
				} else {
					reason = "acceptance report missing"
				}
			}
			h.endLocked(l, LeaseOutcomeCompleted, reason)
			continue
		}
		h.endLocked(l, LeaseOutcomeFailed, "the run ended without closing its bead")
	}
}

// publish records the capacity the tick measured and how many leases the
// next tick could start (admit), settling the leases the tick took. It
// always signals the hub client, which sends the capacity only when it
// differs from what it last sent: a capacity read while an earlier tick held
// leases in flight (one that failed before publishing) must be corrected even
// when this tick measured what that tick last published.
func (h *HubWorker) publish(free, admit int, hold string) {
	h.mu.Lock()
	admit = max(0, admit)
	h.free, h.admit, h.hold, h.measured, h.inflight = free, admit, hold, true, 0
	h.mu.Unlock()
	signal(h.notify)
}

// UseHubWorker puts s in hub-worker mode: the tick takes its work only from
// hw's leases, never from local selection, and s.Beads is wrapped so a local
// Ready or Claim fails, a Release or Block of a leased bead becomes a lease
// outcome the hub applies, and every write for an aborted lease is dropped.
// nil leaves s as it is.
func (s *Scheduler) UseHubWorker(hw *HubWorker) {
	if hw == nil || hw == s.hubWorker {
		return
	}
	hw.mu.Lock()
	hw.journal = s.Store
	hw.ended = s.removeLeaseVault
	hw.mu.Unlock()
	// A new seam holds none of the leases the active runs carry yet.
	s.hubWorker, s.hubLeasesRestored = hw, false
	// A replaced seam's decorator is re-pointed at hw, so a Release or Block
	// of a lease hw holds becomes hw's lease outcome.
	if wrapped, ok := s.Beads.(hubBeads); ok {
		s.Beads = hubBeads{Client: wrapped.Client, hw: hw}
	} else {
		s.Beads = hubBeads{Client: s.Beads, hw: hw}
	}
}

// hubBeads is the Beads decorator of a hub-worker scheduler.
type hubBeads struct {
	beads.Client
	hw *HubWorker
}

func (hubBeads) Ready() ([]beads.Record, error) { return nil, errHubWorkerLocalSelection }
func (hubBeads) Claim(string) error             { return errHubWorkerLocalSelection }

func (b hubBeads) Release(beadID, reason string) error {
	if b.hw.end(beadID, LeaseOutcomeFailed, reason) {
		return nil
	}
	return b.Client.Release(beadID, reason)
}

func (b hubBeads) Block(beadID, reason string) error {
	if b.hw.end(beadID, LeaseOutcomeParked, reason) {
		return nil
	}
	return b.Client.Block(beadID, reason)
}

func (b hubBeads) Close(beadID, reason string) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	return b.Client.Close(beadID, reason)
}

func (b hubBeads) Note(beadID, text string) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	return b.Client.Note(beadID, text)
}

func (b hubBeads) AddLabel(beadID, label string) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	return b.Client.AddLabel(beadID, label)
}

func (b hubBeads) RemoveLabel(beadID, label string) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	return b.Client.RemoveLabel(beadID, label)
}

func (b hubBeads) Comment(beadID, text string) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	return b.Client.Comment(beadID, text)
}

func (b hubBeads) SetMetadata(beadID string, metadata json.RawMessage) error {
	if b.hw.fencedBead(beadID) {
		return nil
	}
	if b.hw.holdsAcceptanceLease(beadID) && metadataContainsKey(metadata, acceptance.MetadataKey) {
		return errs.Beadsf("hub worker holding an acceptance lease for %s may not write %s directly", beadID, acceptance.MetadataKey)
	}
	return b.Client.SetMetadata(beadID, metadata)
}

func metadataContainsKey(metadata json.RawMessage, key string) bool {
	if len(metadata) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(metadata, &obj); err != nil {
		return false
	}
	_, ok := obj[key]
	return ok
}

// restoreLeases, once per Scheduler, re-queues every LeaseReport the
// journal holds undelivered and holds again every lease an active run's
// claim recorded (re-acking it), so a restarted worker keeps renewing and
// reporting them. A lease whose report was ever queued is not held again.
func (s *Scheduler) restoreLeases(full model.Board, report *TickReport) {
	if s.hubLeasesRestored {
		return
	}
	s.hubLeasesRestored = true
	ended := s.restoreReports(report)
	for _, run := range full.Active() {
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read the journal for its hub lease: %v", run.RunID, err))
			continue
		}
		id, fencing := claimedLease(records)
		if _, done := ended[id]; id == "" || done {
			continue
		}
		runDir := s.Config.RunDir(run.RunID)
		fileBase, expiresAt := claimedLeaseVault(records)
		vaultFile, vaultExpiresAt := restoreLeaseVaultFile(runDir, fileBase, expiresAt)
		s.hubWorker.restore(hubLease{
			id: id, fencing: fencing, beadID: run.BeadID, runID: run.RunID, runDir: runDir,
			workflow: run.Workflow, vaultFile: vaultFile, vaultExpiresAt: vaultExpiresAt,
		})
	}
}

// claimedLease is the hub lease id and fencing token the latest run.claimed
// in records carries; "" when the run's current claim is not a hub lease.
func claimedLease(records []events.Event) (string, uint32) {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == events.RunClaimed {
			id, _ := records[i].Data[events.RunClaimedLeaseIDKey].(string)
			return id, fencingOf(records[i].Data[events.RunClaimedFencingTokenKey])
		}
	}
	return "", 0
}

// claimedLeaseVault is the non-secret Vault token file basename and initial
// expiry recorded on the latest run.claimed in records.
func claimedLeaseVault(records []events.Event) (fileBase, expiresAt string) {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == events.RunClaimed {
			fileBase, _ = records[i].Data[events.RunClaimedVaultTokenFileKey].(string)
			expiresAt, _ = records[i].Data[events.RunClaimedVaultTokenExpiresAtKey].(string)
			return fileBase, expiresAt
		}
	}
	return "", ""
}

// restoreLeaseVaultFile validates a run.claimed Vault token file basename
// inside runDir, or falls back to adopting the unique regular non-symlink
// vault-token-* file (excluding refresh temp files) when run.claimed carried
// none (pre-upgrade in-flight run).
func restoreLeaseVaultFile(runDir, fileBase, expiresAt string) (vaultFile, vaultExpiresAt string) {
	if fileBase != "" {
		if !isValidVaultTokenBasename(fileBase) {
			return "", ""
		}
		candidate := filepath.Join(runDir, fileBase)
		if filepath.Dir(candidate) != filepath.Clean(runDir) {
			return "", ""
		}
		info, err := os.Lstat(candidate)
		if err != nil || !info.Mode().IsRegular() {
			return "", ""
		}
		return candidate, expiresAt
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return "", ""
	}
	var matches []string
	for _, e := range entries {
		name := e.Name()
		if !isValidVaultTokenBasename(name) {
			continue
		}
		candidate := filepath.Join(runDir, name)
		info, err := os.Lstat(candidate)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		matches = append(matches, candidate)
	}
	if len(matches) != 1 {
		return "", ""
	}
	return matches[0], ""
}

func isValidVaultTokenBasename(name string) bool {
	if !strings.HasPrefix(name, vaultTokenPrefix) || strings.HasPrefix(name, vaultTokenRefreshPrefix) {
		return false
	}
	if len(name) <= len(vaultTokenPrefix) {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return false
	}
	return filepath.Base(name) == name
}

// HandBackHubLease gives the hub lease runID's current claim holds back to
// lotan-server, for an out-of-process `lotan release` of a hub-held run (whose
// bead bd refuses to reassign: its holder is the hub). It journals a failed
// LeaseReport on the scheduler run (lease.report_queued), which a running
// worker loop's own report for the vanished run settles and a loop started
// later re-sends (restoreReports); the hub then reopens the bead for
// re-dispatch. leaseID is "" and nothing is journalled when the run's claim
// is not a hub lease, so the caller hands the bead back through bd itself.
func HandBackHubLease(st *store.Store, runID, reason string) (leaseID string, err error) {
	records, err := journal.Read(st.JournalPath(runID))
	if err != nil {
		return "", err
	}
	id, fencing := claimedLease(records)
	if id == "" {
		return "", nil
	}
	if _, err := st.Record(config.SchedulerRunID, events.LeaseReportQueued, map[string]any{
		events.LeaseReportLeaseIDKey: id, events.LeaseReportFencingTokenKey: fencing,
		events.LeaseReportRunKey: runID, events.LeaseReportOutcomeKey: LeaseOutcomeFailed, events.LeaseReportReasonKey: reason,
	}, events.ActorScheduler); err != nil {
		return "", err
	}
	return id, nil
}

// restoreReports re-queues every LeaseReport the scheduler journal holds
// queued and not delivered, and returns every lease id with a queued report.
func (s *Scheduler) restoreReports(report *TickReport) map[string]struct{} {
	records, err := journal.Read(s.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("could not read the hub lease outbox: %v", err))
		return nil
	}
	type key struct {
		id      string
		fencing uint32
	}
	queued := map[key]*hubpb.LeaseReport{}
	var order []key
	delivered := map[key]bool{}
	ended := map[string]struct{}{}
	str := func(d map[string]any, k string) string { v, _ := d[k].(string); return v }
	for _, r := range records {
		if r.Event != events.LeaseReportQueued && r.Event != events.LeaseReportDelivered {
			continue
		}
		k := key{str(r.Data, events.LeaseReportLeaseIDKey), fencingOf(r.Data[events.LeaseReportFencingTokenKey])}
		if k.id == "" {
			continue
		}
		if r.Event == events.LeaseReportDelivered {
			delivered[k] = true
			continue
		}
		if _, dup := queued[k]; !dup {
			order = append(order, k)
		}
		ended[k.id] = struct{}{}
		queued[k] = &hubpb.LeaseReport{
			LeaseId: k.id, FencingToken: k.fencing,
			Outcome: str(r.Data, events.LeaseReportOutcomeKey), Reason: str(r.Data, events.LeaseReportReasonKey),
			PrUrl: str(r.Data, events.LeaseReportPRURLKey), Branch: str(r.Data, events.LeaseReportBranchKey),
		}
	}
	for _, k := range order {
		if !delivered[k] {
			s.hubWorker.requeueReport(queued[k])
		}
	}
	return ended
}

// fencingOf reads a journalled fencing token (a json.Number, or a float64
// from a plain decode); 0 when absent or unreadable.
func fencingOf(v any) uint32 {
	var n int64
	switch t := v.(type) {
	case json.Number:
		n, _ = t.Int64()
	case float64:
		n = int64(t)
	}
	return uint32(max(0, min(n, 1<<32-1))) //nolint:gosec // clamped
}

// abortLeases ends the run of every lease the hub aborted: its pane is
// culled and the run journalled released, and nothing is asked of the
// tracker (the hub owns the bead now).
func (s *Scheduler) abortLeases(
	full model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, homePaneID *string, report *TickReport,
) error {
	for _, a := range s.hubWorker.takeAborts() {
		run, ok := full.Runs[a.lease.runID]
		if !ok || !run.Active() {
			continue
		}
		reason := "lotan-server aborted the lease"
		if a.reason != "" {
			reason += ": " + a.reason
		}
		if run.PaneID != nil && *run.PaneID != "" {
			s.closeRunPane(run, snapshot, tabs, homePaneID, report)
		}
		if _, err := s.Store.Record(run.RunID, events.RunReleased, map[string]any{"reason": reason}, events.ActorScheduler); err != nil {
			return err
		}
		s.recordFleetRelease(run.RunID, run.BeadID, run.WorkerHarness, run.Provider, releaseReasonAborted, reason)
		s.finishSession(run.RunID, sessiontrace.OutcomeReleased, "", report)
		report.Add(LeaseAbortedKind, run.RunID, reason)
	}
	return nil
}

// releaseParkedHubRun finishes a parked run's local lifecycle in hub-worker
// mode once flagging is complete: reloads the run after parkOne and leaves it
// active when !ParkFlagged || ParkLabelPending so the next tick retries the
// comment or ParkLabel add (the lease was already ended in parkOne). Once
// fully flagged, it ends the lease idempotently with LeaseOutcomeParked,
// records run.released, finishes its telemetry session as parked, and archives
// the run directory without stripping ParkLabel so the bead stays flagged for
// a person while the worker slot frees and a later hub re-dispatch starts
// afresh on this worker.
func (s *Scheduler) releaseParkedHubRun(runID string, report *TickReport) error {
	run, err := s.Store.LoadRun(runID)
	if err != nil {
		return err
	}
	if !run.ParkFlagged || run.ParkLabelPending {
		return nil
	}
	reason := parkReason(run)
	s.hubWorker.end(run.BeadID, LeaseOutcomeParked, reason)
	if _, err := s.Store.Record(run.RunID, events.RunReleased, map[string]any{"reason": "parked: " + reason}, events.ActorScheduler); err != nil {
		return err
	}
	s.recordFleetRelease(run.RunID, run.BeadID, run.WorkerHarness, run.Provider, releaseReasonParked, "parked: "+reason)
	s.finishSession(run.RunID, sessiontrace.OutcomeParked, "", report)
	if _, err := s.archiveRunWith(run.RunID, report, nil, true); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: archiving the parked hub run: %v", run.RunID, err))
	}
	return nil
}

// leaseWorkflow maps a lease's workflow onto a candidate's; ok is false for
// one this worker does not run.
func leaseWorkflow(workflow string) (string, bool) {
	switch workflow {
	case "", events.WorkflowBuild:
		return "", true
	case events.WorkflowResearch:
		return events.WorkflowResearch, true
	case events.WorkflowAcceptance:
		return events.WorkflowAcceptance, true
	case events.WorkflowDeploy:
		return events.WorkflowDeploy, true
	}
	return "", false
}

// leaseTick is what the lease phase knows of this tick's admission.
type leaseTick struct {
	full     model.Board
	p        *placer
	fleet    Fleet
	free     int
	paused   bool
	prepare  func() error
	prepared bool
}

// startLeases starts or refuses every pending lease and publishes the
// worker's capacity. A lease is started only when every local guardrail a
// locally selected bead faces admits it; a refused one is answered
// LeaseAck{accepted: false} and nothing is asked of the tracker. Every
// refusal is queued before the first (slow: worktree, pane) start, so a
// lease over capacity or past max_spawns_per_tick is answered at once
// rather than after the leases ahead of it started.
func (s *Scheduler) startLeases(t *leaseTick, report *TickReport) error {
	hold := s.workerHold(t)
	started := 0
	gate := &memoryGate{s: s}
	var admitted []*hubpb.DispatchLease
	for _, l := range s.hubWorker.takePending() {
		reason := hold
		if reason == "" {
			reason = s.leaseRefusal(l, t, len(admitted), gate)
		}
		if reason != "" {
			s.hubWorker.refuse(l, reason)
			report.Add(LeaseRefusedKind, l.GetBeadId(), reason)
			report.Rejections = append(report.Rejections, map[string]string{"bead": l.GetBeadId(), "reason": reason})
			continue
		}
		admitted = append(admitted, l)
	}
	for i, l := range admitted {
		if !t.prepared {
			if err := t.prepare(); err != nil {
				for _, rest := range admitted[i:] {
					s.hubWorker.refuse(rest, "the worker could not place a pane: "+err.Error())
				}
				return err
			}
			t.prepared = true
		}
		ok, err := s.startLease(l, t, report)
		if err != nil {
			for _, rest := range admitted[i+1:] {
				s.hubWorker.refuse(rest, "the worker's tick failed")
			}
			return err
		}
		if ok {
			started++
		}
	}
	free := max(0, t.free-started)
	if hold == "" && free > 0 {
		hold = gate.reason([]selection.Candidate{{}})
	}
	admit := min(free, s.Config.Guardrails.MaxSpawnsPerTick)
	if hold != "" {
		admit = 0
	}
	s.hubWorker.publish(free, admit, hold)
	return nil
}

// workerHold is why this tick admits no lease at all, or "".
func (s *Scheduler) workerHold(t *leaseTick) string {
	switch {
	case t.paused:
		return workablePaused
	case s.claimsHalted:
		return "the tracker is unavailable"
	case s.diskHold != "":
		// Phase 10.6 left a mount below the hard floor: accept no new lease,
		// and publish the hold, while running leases carry on.
		return s.diskHold
	case s.throttleHold() != "":
		return s.throttleHold()
	}
	if _, err := s.Config.RequireWorkerCommand(); err != nil {
		return err.Error()
	}
	if s.Config.Guardrails.RequireWorktree && !s.Config.Worktree.Enabled {
		return "guardrail: worktrees are disabled but guardrails.require_worktree is on"
	}
	return ""
}

// leaseRefusal is why one lease may not start on this tick, or "".
func (s *Scheduler) leaseRefusal(l *hubpb.DispatchLease, t *leaseTick, started int, gate *memoryGate) string {
	runID := l.GetBeadId()
	candidate := leaseCandidate(l)
	if !config.ValidRunID(runID) {
		return "bead id is not a single path component, so it cannot name a run directory"
	}
	if _, ok := leaseWorkflow(l.GetWorkflow()); !ok {
		return fmt.Sprintf("workflow %q is not one this worker runs", l.GetWorkflow())
	}
	if t.free-started <= 0 {
		return workableNoFreePanes
	}
	if started >= s.Config.Guardrails.MaxSpawnsPerTick {
		return "max_spawns_per_tick reached on this tick"
	}
	if run, ok := t.full.Runs[runID]; ok && run.Active() {
		return "the bead already has a run on this worker"
	}
	if hold := s.guardrailBlock(candidate); hold != "" {
		return hold
	}
	return gate.reason([]selection.Candidate{candidate})
}

// leaseCandidate is the candidate a lease starts.
func leaseCandidate(l *hubpb.DispatchLease) selection.Candidate {
	workflow, _ := leaseWorkflow(l.GetWorkflow())
	return selection.Candidate{
		BeadID: l.GetBeadId(), Title: l.GetBeadTitle(), Labels: slices.Clone(l.GetBeadLabels()),
		Status: beads.StatusInProgress, FocusEpic: l.GetDrainEpic(), Workflow: workflow,
	}
}

// startLease starts one admitted lease: the post-claim start (journal,
// worktree, pane) without a local claim, then LeaseAck{accepted: true}. Any
// failure on the way hands the bead back through the Beads decorator, which
// answers the lease refused instead of releasing the bead locally.
func (s *Scheduler) startLease(l *hubpb.DispatchLease, t *leaseTick, report *TickReport) (bool, error) {
	candidate := leaseCandidate(l)
	runID := runIDFor(candidate)
	gate := ""
	if candidate.Workflow != events.WorkflowResearch && candidate.Workflow != events.WorkflowAcceptance {
		var err error
		if gate, err = s.claimGate(candidate.Labels); err != nil {
			reason := fmt.Sprintf("claim refused: %v", err)
			s.hubWorker.refuse(l, reason)
			report.Add(LeaseRefusedKind, runID, reason)
			return false, nil
		}
	}
	vault, err := s.writeLeaseVault(runID, l.GetVaultToken())
	if err != nil {
		reason := fmt.Sprintf("the worker could not stage the lease's vault token: %v", err)
		s.hubWorker.refuse(l, reason)
		report.Add(LeaseRefusedKind, runID, reason)
		return false, nil
	}
	vaultFile := vault.file()
	if !s.hubWorker.holdLease(l, runID, s.Config.RunDir(runID), vaultFile) {
		s.removeLeaseVault(vaultFile)
		report.Add(LeaseAbortedKind, runID, "lotan-server aborted the lease before it started")
		return false, nil
	}
	extra := map[string]any{
		events.RunClaimedLeaseIDKey:      l.GetLeaseId(),
		events.RunClaimedFencingTokenKey: l.GetFencingToken(),
	}
	if l.GetWorkflow() != "" {
		extra[events.RunClaimedWorkflowKey] = l.GetWorkflow()
	}
	if vaultFile != "" {
		extra[events.RunClaimedVaultTokenFileKey] = filepath.Base(vaultFile)
		if exp := l.GetVaultToken().GetExpiresAt(); exp != "" {
			extra[events.RunClaimedVaultTokenExpiresAtKey] = exp
		}
	}
	ok, err := s.launchClaimed(candidate, gate, extra, func() (string, string, error) {
		return s.leaseBranch(l)
	}, t.p, t.fleet.Owns, vault, report)
	if ok && s.hubWorker.accept(l.GetLeaseId()) {
		return true, err
	}
	// The lease did not start, or ended before it was accepted: its token
	// file has no owner left.
	s.removeLeaseVault(vaultFile)
	if !ok {
		// Every failing path above releases through the decorator, which
		// already answered the lease; this catches one that did not.
		s.hubWorker.end(runID, LeaseOutcomeFailed, "the worker could not start the lease")
	}
	return ok, err
}

// endAbortedLeaseStart ends the start of a hub lease the hub aborted while
// it was starting (its ack timeout, an operator abort); aborted is false, and
// nothing is done, for any other run. The run is journalled released (the
// Beads decorator drops the tracker write: the bead is fenced), the worktree
// this start created (createdTree, "" for none) is removed, and the run is
// archived so it pins no path for the worktree sweep and a re-dispatched
// lease of the bead starts afresh. Failing to remove or archive is a report
// error; err is only a failed release.
func (s *Scheduler) endAbortedLeaseStart(runID, createdTree string, report *TickReport) (aborted bool, err error) {
	if s.hubWorker == nil || !s.hubWorker.fencedBead(runID) {
		return false, nil
	}
	reason := "lotan-server aborted the lease before its pane was spawned"
	report.Add(LeaseAbortedKind, runID, reason)
	if err := s.releaseWithReason(runID, releaseReasonAborted, reason, report); err != nil {
		return true, err
	}
	if createdTree != "" {
		if worktrees.Remove(&s.Config, createdTree, s.Runner) {
			report.Add(worktreeRemovedKind, runID, createdTree)
		} else {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: worktree %s of the aborted lease could not be removed", runID, createdTree))
		}
	}
	if _, err := s.archiveRun(runID, report, nil); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: archiving the aborted lease's run: %v", runID, err))
	}
	return true, nil
}

// leaseBranch is the ref a lease's worktree branches off and the branch its
// pull request targets: the lease's target_branch when set (off its remote
// branch), else the epic integration branch of its drain epic, as a locally
// drained child gets; empty for both means [worktree] base_ref.
func (s *Scheduler) leaseBranch(l *hubpb.DispatchLease) (baseRef, targetBranch string, err error) {
	if !s.Config.Worktree.Enabled {
		return "", "", nil
	}
	target := strings.TrimSpace(l.GetTargetBranch())
	base := s.Config.Worktree.BaseRef
	remote := worktrees.RemoteOf(base)
	if target != "" {
		if base == remote+"/"+target {
			return "", "", nil
		}
		if strings.HasPrefix(target, "-") {
			return "", "", errs.Configf("refusing lease target branch %q: a ref must not begin with a dash", target)
		}
		return remote + "/" + target, target, nil
	}
	if epic := l.GetDrainEpic(); epic != "" {
		return worktrees.EnsureEpicBranch(&s.Config, epic, s.Runner)
	}
	return "", "", nil
}

// vaultTokenPrefix is the name prefix, in the run's directory, of a leased
// run's ephemeral Vault token files; each lease's own file is
// vaultTokenPrefix plus a random suffix, so a prior lease of the same run (its
// wrapper still dying) can neither read nor remove a re-dispatched lease's.
const vaultTokenPrefix = "vault-token-"

// vaultTokenRefreshPrefix is the name prefix of ephemeral 0600 O_EXCL staging
// files created during atomic Vault token refresh before os.Rename.
const vaultTokenRefreshPrefix = vaultTokenPrefix + ".refresh-"

// writeVaultRefreshTemp stages token in a 0600 O_EXCL temp file inside dir.
// Errors never include token bytes.
func writeVaultRefreshTemp(dir, token string) (string, error) {
	f, err := os.CreateTemp(dir, vaultTokenRefreshPrefix+"*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.WriteString(token); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// sanitizeVaultRefreshErr formats a Vault token refresh failure while
// guaranteeing zero raw token bytes appear in the returned string.
func sanitizeVaultRefreshErr(leaseID, op string, err error, token string) string {
	msg := fmt.Sprintf("hub lease %s: vault token refresh (%s): %v", leaseID, op, err)
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return msg
}

// paneVault is a hub lease's Vault access as a pane's wrapper receives it:
// the 0600 file holding the token, and the address and namespace to export
// beside it. It never holds the token itself.
type paneVault struct{ tokenFile, addr, namespace string }

// file is the token file's path, "" for no Vault access.
func (v *paneVault) file() string {
	if v == nil {
		return ""
	}
	return v.tokenFile
}

// writeLeaseVault stages the lease's brokered Vault token as a fresh, unique
// 0600 file in the run's directory and returns how the pane's wrapper finds
// it; nil, nil when the lease carries neither a token nor a Vault address. A
// tokenless placeholder carrying an address stages an empty 0600 file so a
// later LeaseRenewed can atomically elevate the lease's token without
// restarting the worker. The token is written nowhere else: not to the
// journal, the report or any argv. The file is removed when the wrapper's
// agent exits (worker.Options.VaultTokenFile), when the lease ends or is
// aborted (removeLeaseVault), when the start fails and, for any leftover, when
// the run's directory is archived (RemoveRunVaultFiles).
func (s *Scheduler) writeLeaseVault(runID string, t *hubpb.LeaseVaultToken) (*paneVault, error) {
	if t == nil || (t.GetToken() == "" && t.GetAddress() == "") {
		return nil, nil
	}
	dir := s.Config.RunDir(runID)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the run directory, as the journal's own
		return nil, err
	}
	// CreateTemp opens O_EXCL, so it never reuses or appends to an old file.
	f, err := os.CreateTemp(dir, vaultTokenPrefix+"*")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if _, err := f.WriteString(t.GetToken()); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return &paneVault{tokenFile: path, addr: t.GetAddress(), namespace: t.GetNamespace()}, nil
}

// removeLeaseVault removes one lease's own Vault token file; "" and a missing
// file are fine.
func (s *Scheduler) removeLeaseVault(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// RemoveRunVaultFiles removes every Vault token file and Vault probe IPC file
// left in runDir, so none is stranded in the archive.
func RemoveRunVaultFiles(runDir string) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), vaultTokenPrefix) {
			_ = os.Remove(filepath.Join(runDir, e.Name()))
		}
	}
	worker.RemoveVaultProbeFiles(runDir)
}
