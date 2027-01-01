package hubdispatch

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// liveStates are the non-terminal lease states: a bead in one has a lease.
var liveStates = []hubstore.LeaseState{hubstore.LeasePendingAck, hubstore.LeaseActive, hubstore.LeaseCompleting}

// sweepLocked applies the saved reports of completing leases, releases
// pending_ack leases older than AckTimeout and expires active leases past
// expires_at. Each bead is released in Dolt before its
// lease leaves the live states, so a failed release leaves the lease for the
// next sweep instead of stranding the bead in_progress. The lease's worker,
// when attached, is told to abort it.
func (d *Dispatcher) sweepLocked(ctx context.Context, now time.Time) error {
	var errsOut []error
	if err := d.applyReportsLocked(ctx, now); err != nil {
		errsOut = append(errsOut, err)
	}
	pending, err := d.store.ListLeases(ctx, hubstore.LeaseFilter{States: []hubstore.LeaseState{hubstore.LeasePendingAck}})
	if err != nil {
		return errors.Join(append(errsOut, err)...)
	}
	for _, l := range pending {
		if now.Sub(l.ClaimedAt) < d.opts.AckTimeout {
			continue
		}
		note := fmt.Sprintf("%s lease %s to worker %s (fencing_token %d) was not acknowledged within %s; the hub released the bead for re-dispatch",
			NoteLeaseAckTimeout, l.LeaseID, l.WorkerClientID, l.FencingToken, d.opts.AckTimeout)
		if err := d.takeBackLocked(ctx, l, note, hubstore.LeaseReleased, "ack timeout", now, true); err != nil {
			errsOut = append(errsOut, err)
			continue
		}
		// The slot comes back (takeBackLocked), but not for this bead: like a
		// refusal, it is offered to other workers first.
		d.refusals[refusalKey{l.HubRepoID, l.BeadID, l.WorkerClientID}] = now
	}
	expired, err := d.store.ExpiredLeases(ctx, now)
	if err != nil {
		return errors.Join(append(errsOut, err)...)
	}
	for _, l := range expired {
		if l.State != hubstore.LeaseActive {
			continue // pending_ack: the ack-timeout pass above owns it
		}
		note := fmt.Sprintf("%s lease %s held by worker %s (fencing_token %d) was not renewed before %s; the hub released the bead for re-dispatch",
			NoteLeaseExpired, l.LeaseID, l.WorkerClientID, l.FencingToken, wireTime(l.ExpiresAt))
		if err := d.takeBackLocked(ctx, l, note, hubstore.LeaseExpired, NoteLeaseExpired+" not renewed before expiry", now, true); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	return errors.Join(errsOut...)
}

// takeBackLocked releases l's bead in Dolt with note (none when empty),
// moves the lease to state, and, with abort, orders its worker (if
// attached) to abort it.
func (d *Dispatcher) takeBackLocked(
	ctx context.Context, l hubstore.Lease, note string, state hubstore.LeaseState, reason string, now time.Time, abort bool,
) error {
	tr, err := d.trackerFor(ctx, l.HubRepoID)
	if err != nil {
		return fmt.Errorf("lease %s: %w", l.LeaseID, err)
	}
	if err := tr.Release(l.BeadID, note); err != nil {
		return fmt.Errorf("lease %s: releasing %s: %w", l.LeaseID, l.BeadID, err)
	}
	if err := d.store.TransitionLease(ctx, hubstore.LeaseTransition{
		LeaseID: l.LeaseID, Fencing: l.FencingToken, From: []hubstore.LeaseState{l.State},
		To: state, Reason: reason, Now: now,
	}); err != nil {
		return fmt.Errorf("lease %s: %w", l.LeaseID, err)
	}
	d.log.Info("hub dispatch: lease taken back", "lease", l.LeaseID, "bead", l.BeadID, "state", state, "reason", reason)
	d.queueVaultRevokeLocked(l.LeaseID)
	if l.Workflow == events.WorkflowAcceptance {
		d.resetAcceptanceLocked(tr, l.BeadID, now)
	}
	if w := d.workers[l.WorkerClientID]; w != nil {
		if l.State == hubstore.LeasePendingAck {
			// A lease never acknowledged (refused, ack timeout, operator
			// abort) hands its slot back, never past what the worker last
			// advertised: the worker's capacity may read as it did before
			// the lease, so it would not re-advertise the slot itself.
			w.freeSlots = min(w.freeSlots+1, w.advertisedSlots)
		}
		if abort {
			d.abortLocked(w, l.LeaseID, l.FencingToken, reason)
		}
	}
	return nil
}

// ErrLeaseNotLive is returned by AbortLease for a lease that already ended.
var ErrLeaseNotLive = errors.New("hubdispatch: lease is not live")

// AbortLease is the operator's abort of a live lease: the bead is released in
// Dolt with a [hub-lease-aborted] handoff note for re-dispatch, the lease
// becomes aborted, and its worker (if attached) is ordered to kill the run.
// It returns hubstore.ErrLeaseNotFound for an unknown lease and
// ErrLeaseNotLive for one that already ended. Aborting a completing lease
// throws away its saved, not yet applied report.
func (d *Dispatcher) AbortLease(ctx context.Context, leaseID, reason string) error {
	defer d.flushVaultRevokes(ctx) // after the unlock below
	d.mu.Lock()
	defer d.mu.Unlock()
	l, err := d.store.GetLease(ctx, leaseID)
	if err != nil {
		return err
	}
	if !slices.Contains(liveStates, l.State) {
		return fmt.Errorf("%w: %s is %s", ErrLeaseNotLive, leaseID, l.State)
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = "aborted by an operator"
	}
	note := fmt.Sprintf("%s lease %s held by worker %s (fencing_token %d) was aborted by an operator: %s; the hub released the bead for re-dispatch",
		NoteLeaseAborted, l.LeaseID, l.WorkerClientID, l.FencingToken, reason)
	if err := d.takeBackLocked(ctx, l, note, hubstore.LeaseAborted, reason, d.now(), true); err != nil {
		return err
	}
	d.Wake()
	return nil
}

// abortLocked orders w to kill the run of a lease without touching Dolt.
func (d *Dispatcher) abortLocked(w *workerState, leaseID string, fencing uint32, reason string) {
	err := w.Send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_AbortLease{AbortLease: &hubpb.AbortLease{
		LeaseId: leaseID, FencingToken: fencing, Reason: reason,
	}}})
	if err != nil {
		d.log.Info("hub dispatch: abort not delivered", "lease", leaseID, "client", w.ClientID, "err", err)
	}
}

// staleReason says why a worker's claim on (leaseID, fencing) is no longer
// valid, or "" when the worker still holds that live lease.
func staleReason(l hubstore.Lease, err error, clientID string, fencing uint32) string {
	switch {
	case errors.Is(err, hubstore.ErrLeaseNotFound):
		return "unknown lease"
	case err != nil:
		return ""
	case l.WorkerClientID != clientID:
		return "lease belongs to another worker"
	case l.FencingToken != fencing:
		return "stale fencing token"
	case !slices.Contains(liveStates, l.State):
		return "lease is " + string(l.State)
	}
	return ""
}

// Capacity records a worker's free slots, hold reason and (when sent)
// capabilities, and aborts every lease it reports holding that is no longer
// its live lease: the reconnect of a worker whose leases expired meanwhile.
// A completing lease is still live, so it is not aborted.
func (d *Dispatcher) Capacity(ctx context.Context, clientID, sessionID string, c *hubpb.WorkerCapacity) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.worker(clientID, sessionID)
	if w == nil {
		return
	}
	w.capacityKnown = true
	w.freeSlots = int(c.GetFreeSlots())
	w.advertisedSlots = w.freeSlots
	w.hold = c.GetHoldReason()
	if c.GetCapabilities() != nil {
		w.Capabilities = c.GetCapabilities()
	}
	for _, held := range c.GetActiveLeases() {
		l, err := d.store.GetLease(ctx, held.GetLeaseId())
		if reason := staleReason(l, err, clientID, held.GetFencingToken()); reason != "" {
			d.abortLocked(w, held.GetLeaseId(), held.GetFencingToken(), reason)
		} else if err != nil {
			d.log.Warn("hub dispatch: reading lease", "lease", held.GetLeaseId(), "err", err)
		}
	}
	d.Wake()
}

// LeaseAck activates an accepted lease (refreshing its expiry to a full
// TTL) or, on refusal, releases its bead in Dolt without a handoff note,
// keeps the bead away from that worker for RefusalCooldown and hands the
// lease's slot back (takeBackLocked), up to the worker's last advertised free
// slots. An ack for a
// lease the worker no longer holds is answered with AbortLease.
func (d *Dispatcher) LeaseAck(ctx context.Context, clientID, sessionID string, a *hubpb.LeaseAck) {
	defer d.flushVaultRevokes(ctx) // after the unlock below
	hubRepoID, beadID, elevate := d.leaseAckLocked(ctx, clientID, sessionID, a)
	if elevate {
		if err := d.ElevateDeployLease(ctx, hubRepoID, beadID); err != nil {
			d.log.Warn("hub dispatch: elevating deploy lease on ack", "repo", hubRepoID, "bead", beadID, "err", err)
		}
	}
}

func (d *Dispatcher) leaseAckLocked(ctx context.Context, clientID, sessionID string, a *hubpb.LeaseAck) (string, string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.worker(clientID, sessionID)
	if w == nil {
		return "", "", false
	}
	now := d.now()
	l, err := d.store.GetLease(ctx, a.GetLeaseId())
	if reason := staleReason(l, err, clientID, a.GetFencingToken()); reason != "" {
		if a.GetAccepted() {
			d.abortLocked(w, a.GetLeaseId(), a.GetFencingToken(), reason)
		}
		return "", "", false
	}
	if err != nil {
		d.log.Warn("hub dispatch: reading lease", "lease", a.GetLeaseId(), "err", err)
		return "", "", false
	}
	if l.State != hubstore.LeasePendingAck {
		return "", "", false // a repeated ack of a lease already active
	}
	if a.GetAccepted() {
		exp := now.Add(d.opts.LeaseTTL)
		if err := d.store.TransitionLease(ctx, hubstore.LeaseTransition{
			LeaseID: l.LeaseID, Fencing: l.FencingToken, From: []hubstore.LeaseState{hubstore.LeasePendingAck},
			To: hubstore.LeaseActive, Now: now, ExpiresAt: &exp,
		}); err != nil {
			d.log.Warn("hub dispatch: activating lease", "lease", l.LeaseID, "err", err)
			return "", "", false
		}
		if d.opts.VaultBroker != nil && l.Workflow == events.WorkflowDeploy &&
			d.isDeployApprovedLocked(ctx, l.HubRepoID, l.BeadID, now) {
			if insp, ok := d.opts.VaultBroker.(vaultPolicyInspector); ok {
				wantPolicy := insp.PolicyFor(l.HubRepoID, events.WorkflowDeploy)
				if wantPolicy != "" {
					v, verr := d.store.GetVaultLease(ctx, l.LeaseID)
					if errors.Is(verr, hubstore.ErrVaultLeaseNotFound) ||
						(verr == nil && v.RevokedAt == nil && v.PolicyName != wantPolicy) {
						return l.HubRepoID, l.BeadID, true
					}
				}
			} else {
				return l.HubRepoID, l.BeadID, true
			}
		}
		return "", "", false
	}
	reason := "worker refused"
	if r := strings.TrimSpace(a.GetReason()); r != "" {
		reason += ": " + r
	}
	if err := d.takeBackLocked(ctx, l, "", hubstore.LeaseReleased, reason, now, false); err != nil {
		d.log.Warn("hub dispatch: releasing refused lease", "lease", l.LeaseID, "err", err)
		return "", "", false
	}
	d.refusals[refusalKey{l.HubRepoID, l.BeadID, clientID}] = now
	d.Wake()
	return "", "", false
}

// LeaseRenew extends each named active lease the worker holds by a full TTL
// and answers LeaseRenewed for each (a completing lease, whose report is
// saved, is answered valid without an extension: it never expires). A lease
// the worker no longer holds (or that is already past expires_at, which is
// expired on the spot) is answered LeaseRenewed{valid:false} plus AbortLease.
// Active leases whose brokered Vault token is inside the refresh margin are
// rotated outside d.mu and answered once the refresh completes.
func (d *Dispatcher) LeaseRenew(ctx context.Context, clientID, sessionID string, r *hubpb.LeaseRenew) {
	defer d.flushVaultRevokes(ctx) // after the unlock below
	toRefresh := d.leaseRenewLocked(ctx, clientID, sessionID, r)
	for _, cand := range toRefresh {
		d.refreshLeaseVaultToken(ctx, cand)
	}
}

func (d *Dispatcher) leaseRenewLocked(ctx context.Context, clientID, sessionID string, r *hubpb.LeaseRenew) []vaultRefreshCandidate {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.worker(clientID, sessionID)
	if w == nil {
		return nil
	}
	now := d.now()
	workerExpiries := r.GetVaultTokenExpiresAt()
	var toRefresh []vaultRefreshCandidate
	for _, id := range r.GetLeaseIds() {
		l, err := d.store.GetLease(ctx, id)
		reason := staleReason(l, err, clientID, l.FencingToken)
		if reason == "" && err != nil {
			d.log.Warn("hub dispatch: reading lease", "lease", id, "err", err)
			continue
		}
		expires := l.ExpiresAt
		if reason == "" && l.State == hubstore.LeaseActive {
			if now.After(l.ExpiresAt) {
				note := fmt.Sprintf("%s lease %s held by worker %s (fencing_token %d) was renewed only after %s; the hub released the bead for re-dispatch",
					NoteLeaseExpired, l.LeaseID, l.WorkerClientID, l.FencingToken, wireTime(l.ExpiresAt))
				reason = NoteLeaseExpired + " not renewed before expiry"
				if err := d.takeBackLocked(ctx, l, note, hubstore.LeaseExpired, reason, now, true); err != nil {
					d.log.Warn("hub dispatch: expiring late renewal", "lease", id, "err", err)
				}
				// takeBackLocked already sent AbortLease when it succeeded.
				d.renewedLocked(w, l, false, "", reason, nil)
				continue
			}
			expires = now.Add(d.opts.LeaseTTL)
			if err := d.store.RenewLease(ctx, l.LeaseID, l.FencingToken, expires, now); err != nil {
				d.log.Warn("hub dispatch: renewing lease", "lease", id, "err", err)
				continue
			}
			if effectiveWF, ok := d.shouldQueueVaultRefreshLocked(ctx, l, workerExpiries[l.LeaseID], now); ok {
				d.refreshing[l.LeaseID] = true
				toRefresh = append(toRefresh, vaultRefreshCandidate{
					clientID:          clientID,
					sessionID:         sessionID,
					lease:             l,
					expiresAt:         expires,
					effectiveWorkflow: effectiveWF,
				})
				continue
			}
		}
		if reason != "" {
			d.renewedLocked(w, l, false, "", reason, nil)
			d.abortLocked(w, id, l.FencingToken, reason)
			continue
		}
		d.renewedLocked(w, l, true, wireTime(expires), "", nil)
	}
	return toRefresh
}

// renewedLocked answers one renewal; send failures surface on the stream.
func (d *Dispatcher) renewedLocked(w *workerState, l hubstore.Lease, valid bool, expiresAt, abortReason string, vt *hubpb.LeaseVaultToken) {
	_ = w.Send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_LeaseRenewed{LeaseRenewed: &hubpb.LeaseRenewed{
		LeaseId: l.LeaseID, FencingToken: l.FencingToken, ExpiresAt: expiresAt, Valid: valid, AbortReason: abortReason, VaultToken: vt,
	}}})
}

// LeaseReport ends the worker's live lease with its outcome: completed
// closes a non-research bead in Dolt idempotently if it is still open
// (leaving an already-closed bead or a research goal bead alone), failed
// releases the bead with a [hub-lease-failed] note for re-dispatch, and parked
// blocks it with a [hub-lease-parked] note for a person. An acceptance lease's
// report, whatever its outcome, is evaluated as the epic's acceptance verdict
// instead (acceptanceReportLocked). A report whose lease
// or fencing token is not the worker's live lease is ignored: a fenced worker
// never mutates Dolt.
//
// The report is saved on the lease (completing) before Dolt is touched, so a
// tracker outage does not lose it: the worker never sends it again, and the
// sweep re-applies a completing lease's saved report on every Tick, also
// after a hub restart, until Dolt accepts it. The first saved report wins; a
// repeated report for a completing lease only retries the saved one.
func (d *Dispatcher) LeaseReport(ctx context.Context, clientID, sessionID string, r *hubpb.LeaseReport) {
	defer d.flushVaultRevokes(ctx)    // after the unlock below
	defer d.flushAcceptanceWakes(ctx) // after the unlock below
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.worker(clientID, sessionID) == nil {
		return
	}
	now := d.now()
	l, err := d.store.GetLease(ctx, r.GetLeaseId())
	if reason := staleReason(l, err, clientID, r.GetFencingToken()); reason != "" || err != nil {
		d.log.Info("hub dispatch: ignoring report", "lease", r.GetLeaseId(), "client", clientID, "reason", reason, "err", err)
		return
	}
	if l.State != hubstore.LeaseCompleting {
		outcome := strings.ToLower(strings.TrimSpace(r.GetOutcome()))
		detail := strings.TrimSpace(r.GetReason())
		if err := d.store.TransitionLease(ctx, hubstore.LeaseTransition{
			LeaseID: l.LeaseID, Fencing: l.FencingToken,
			From: []hubstore.LeaseState{hubstore.LeasePendingAck, hubstore.LeaseActive},
			To:   hubstore.LeaseCompleting, Reason: "report pending: " + outcome, Now: now,
			Report: &hubstore.LeaseReport{Outcome: outcome, Detail: detail},
		}); err != nil {
			d.log.Warn("hub dispatch: saving report", "lease", l.LeaseID, "outcome", outcome, "err", err)
			return
		}
		l.State, l.ReportOutcome, l.ReportDetail = hubstore.LeaseCompleting, outcome, detail
		// The run is over: its Vault token goes now (spec: revoke on
		// LeaseReport); the revoke at release repeats harmlessly.
		d.queueVaultRevokeLocked(l.LeaseID)
	}
	if err := d.applyReportLocked(ctx, l, now); err != nil {
		d.log.Warn("hub dispatch: lease report pending; will retry", "lease", l.LeaseID, "outcome", l.ReportOutcome, "err", err)
	}
}

// applyReportsLocked re-applies the saved report of every completing lease;
// a lease whose report Dolt still refuses stays completing for the next
// sweep.
func (d *Dispatcher) applyReportsLocked(ctx context.Context, now time.Time) error {
	completing, err := d.store.ListLeases(ctx, hubstore.LeaseFilter{States: []hubstore.LeaseState{hubstore.LeaseCompleting}})
	if err != nil {
		return err
	}
	var errsOut []error
	for _, l := range completing {
		if err := d.applyReportLocked(ctx, l, now); err != nil {
			errsOut = append(errsOut, fmt.Errorf("lease %s: report pending: %w", l.LeaseID, err))
		}
	}
	return errors.Join(errsOut...)
}

// applyReportLocked applies the saved report of the completing lease l to
// Dolt and releases the lease (see LeaseReport). Every tracker write is safe
// to repeat, so a retry after a partial apply (or a crash between the Dolt
// write and the release) changes nothing twice. A tracker error is returned
// and leaves the lease completing; a bead that no longer exists drops the
// report and releases the lease.
func (d *Dispatcher) applyReportLocked(ctx context.Context, l hubstore.Lease, now time.Time) error {
	outcome, detail := l.ReportOutcome, l.ReportDetail
	tr, err := d.trackerFor(ctx, l.HubRepoID)
	if err != nil {
		return err
	}
	who := fmt.Sprintf("lease %s on worker %s (fencing_token %d)", l.LeaseID, l.WorkerClientID, l.FencingToken)
	switch {
	case l.Workflow == events.WorkflowAcceptance:
		// The report carries the acceptance manifest, not a close: the hub
		// evaluates it, records the verdict and gives the epic back.
		detail, err = d.acceptanceReportLocked(ctx, tr, l, who, outcome, detail, now)
	case outcome == OutcomeCompleted:
		if l.Workflow != events.WorkflowResearch {
			var status string
			status, err = tr.StatusOf(l.BeadID)
			if err == nil {
				if _, satisfied := beads.SatisfiedStatuses[status]; !satisfied {
					closeReason := fmt.Sprintf("%s %s completed", NoteLeaseCompleted, who)
					if detail != "" {
						closeReason += ": " + detail
					}
					err = tr.Close(l.BeadID, closeReason)
				}
			}
		}
	case outcome == OutcomeParked:
		err = tr.Block(l.BeadID, FormatLeaseParkedNote(l.LeaseID, l.WorkerClientID, l.FencingToken, detail))
	default:
		err = tr.Release(l.BeadID, fmt.Sprintf("%s %s ended %s: %s", NoteLeaseFailed, who, outcome, detail))
	}
	beadGone := errors.Is(err, beads.ErrNotFound)
	if err != nil && !beadGone {
		return err
	}
	reason := outcome
	switch {
	case beadGone:
		d.log.Warn("hub dispatch: bead of reported lease not found; report dropped", "lease", l.LeaseID, "bead", l.BeadID, "err", err)
		reason += ": bead not found; report dropped"
	case detail != "":
		reason += ": " + detail
	}
	if err := d.store.TransitionLease(ctx, hubstore.LeaseTransition{
		LeaseID: l.LeaseID, Fencing: l.FencingToken, From: []hubstore.LeaseState{hubstore.LeaseCompleting},
		To: hubstore.LeaseReleased, Reason: reason, Now: now,
	}); err != nil {
		return fmt.Errorf("closing reported lease: %w", err)
	}
	if !beadGone && outcome == OutcomeCompleted && l.Workflow != events.WorkflowResearch {
		d.removeClosedBeadDrainLocked(ctx, l.HubRepoID, l.BeadID)
	}
	if !beadGone && outcome == OutcomeParked && l.Workflow != events.WorkflowAcceptance {
		d.queueParkedWakeLocked(tr, l, detail)
	}
	d.queueVaultRevokeLocked(l.LeaseID)
	d.Wake()
	return nil
}

// FormatLeaseParkedNote formats the tracker note written when a worker parks a
// lease so producers and parsers share the exact "[hub-lease-parked] ... parked: <reason>" shape.
func FormatLeaseParkedNote(leaseID, workerClientID string, fencingToken uint32, reason string) string {
	return fmt.Sprintf("%s lease %s on worker %s (fencing_token %d) parked: %s",
		NoteLeaseParked, leaseID, workerClientID, fencingToken, reason)
}

// parkedPRRefRes match pull request references in park reasons and bead notes
// ("PR #N" and ".../pull/N") so the immediate park wake matches UnblockFlow's
// ParkAwaitsOwner predicate and is not pruned on the next unblock tick.
var parkedPRRefRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bPR\s*#(\d+)`),
	regexp.MustCompile(`(?i)/pull/(\d+)`),
}

// queueParkedWakeLocked builds and queues a WakeParkedNeedsHuman wake when a
// parked bead awaits an owner decision (supervisorflows.ParkAwaitsOwner). It
// uses supervisorflows.ParkedNeedsHumanWake with clientID "hub:<hub_repo_id>"
// and repo "<hub_repo_id>" so its DedupKey matches UnblockFlow's hub adapter.
func (d *Dispatcher) queueParkedWakeLocked(tr beads.Client, l hubstore.Lease, detail string) {
	p := supervisorflows.UnblockParked{
		Bead:   l.BeadID,
		Reason: detail,
	}
	if rec, err := tr.Show(l.BeadID); err == nil {
		p.Labels = slices.Clone(rec.Labels)
		p.OpenBlockers, p.ClosedBlockers = splitParkedBlockers(tr, rec)
		p.PRs = parkedPRRefs(detail, rec.Notes)
	} else {
		p.PRs = parkedPRRefs(detail)
	}
	if !supervisorflows.ParkAwaitsOwner(p) {
		return
	}
	w := supervisorflows.ParkedNeedsHumanWake("hub:"+l.HubRepoID, l.HubRepoID, p)
	if l.WorkerClientID != "" {
		w.Facts["worker_client"] = l.WorkerClientID
	}
	d.wakeQueue = append(d.wakeQueue, w)
}

func splitParkedBlockers(tr beads.Client, rec beads.Record) (open, closed []string) {
	seen := map[string]bool{}
	for _, dep := range rec.Dependencies {
		var id string
		var isOpen bool
		switch {
		case strings.EqualFold(dep.DependencyType, beads.BlockingDependency) && dep.ID != "":
			id = dep.ID
			_, satisfied := beads.SatisfiedStatuses[strings.ToLower(dep.Status)]
			isOpen = !satisfied
		case strings.EqualFold(dep.Type, beads.BlockingDependency) && dep.DependsOnID != "":
			id = dep.DependsOnID
			status, err := tr.StatusOf(id)
			if err != nil {
				isOpen = true
			} else {
				_, satisfied := beads.SatisfiedStatuses[strings.ToLower(status)]
				isOpen = !satisfied
			}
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

func parkedPRRefs(texts ...string) []supervisorflows.UnblockPRRef {
	text := strings.Join(texts, "\n")
	var out []supervisorflows.UnblockPRRef
	seen := map[int]bool{}
	for _, re := range parkedPRRefRes {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if len(m) < 2 {
				continue
			}
			n, err := strconv.Atoi(m[1])
			if err != nil || n <= 0 || seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, supervisorflows.UnblockPRRef{Number: n})
		}
	}
	return out
}
