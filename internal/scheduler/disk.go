// The disk hygiene phase (10.6): the loop's own call into the disk hygiene
// engine, right after the worktree sweep and before spawn. The engine
// (internal/disk) owns every probe, every threshold, every reclaim and the
// persisted <stateDir>/disk-state.json; this file only decides WHEN to call
// it, turns what it did into report lines, journals hold transitions, and
// keeps the verdict the admission gate (memoryGate) reads.

package scheduler

import (
	"context"
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/sessiontrace"
)

// defaultDiskReclaimTimeout bounds a single tick's disk hygiene pass well below
// the hub's lease ack timeout (2m default), so no disk reclaim step can hold up
// hub lease acknowledgement.
const defaultDiskReclaimTimeout = 30 * time.Second

func (s *Scheduler) effectiveDiskReclaimTimeout() time.Duration {
	if s.diskReclaimTimeout > 0 {
		return s.diskReclaimTimeout
	}
	return defaultDiskReclaimTimeout
}

// DiskHygiene is the disk hygiene pass as the tick sees it: probe the
// monitored filesystems, reclaim (scheduled, soft or hard-floor emergency)
// before deciding anything, re-probe, evaluate the two-tier hysteresis
// policy and persist the verdict. *disk.Manager is the production
// implementation (its own hooks carry the worktree sweep and idle artifact
// strip); a test supplies its own.
type DiskHygiene interface {
	CheckAndReclaim(ctx context.Context) (disk.ReclaimResult, error)
}

var _ DiskHygiene = (*disk.Manager)(nil)

// Report action kinds of the disk hygiene phase.
const (
	// DiskReclaimedKind: a reclaim pass freed bytes; the detail names the tier
	// and the total.
	DiskReclaimedKind = "disk-reclaimed"
	// DiskHoldEnteredKind: a mount stayed below the hard floor after reclaim,
	// so new spawns and hub-worker leases are held from this tick on.
	DiskHoldEnteredKind = "disk-hold-entered"
	// DiskHoldClearedKind: free space recovered past the hard floor plus the
	// recovery hysteresis and the hold lifted.
	DiskHoldClearedKind = "disk-hold-cleared"
)

// checkDisk is the disk hygiene phase (10.6). It runs only with a
// DiskHygiene seam and `[disk] enabled`; otherwise it holds nothing.
//
// Reclaim comes first, inside CheckAndReclaim: a hold is only entered (or
// kept) on what is still short AFTER the engine has freed what it could.
// The verdict becomes s.diskHold, which the admission gate turns into a
// pressureHold for new spawns, research dispatches and hub-worker leases.
// Nothing here ends, signals or parks a running worker.
//
// It never fails the tick. A pass that could not even probe is a report
// error and leaves the previous verdict standing — a disk that could not be
// measured is no evidence it recovered. Hold transitions are journalled on
// _scheduler exactly once each: the engine reports them against its
// persisted state, so a restarted loop inheriting an active hold does not
// journal a second disk.hold_entered.
func (s *Scheduler) checkDisk(report *TickReport) {
	if s.Disk == nil || !s.Config.Disk.Enabled {
		s.diskHold = ""
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.effectiveDiskReclaimTimeout())
	defer cancel()
	res, err := s.Disk.CheckAndReclaim(ctx)
	if err != nil && res.Tier == "" {
		report.Errors = append(report.Errors, fmt.Sprintf("disk hygiene could not run: %v", err))
		return
	}
	for _, e := range res.Errors {
		report.Errors = append(report.Errors, "disk hygiene: "+e)
	}
	if err != nil && len(res.Errors) == 0 {
		report.Errors = append(report.Errors, "disk hygiene: "+err.Error())
	}

	if res.Decision.HoldActive {
		s.diskHold = "disk hold: " + holdCause(res.Decision.Reason) +
			"; new spawns held until free space recovers past the hard floor plus hysteresis"
	} else {
		s.diskHold = ""
	}

	if res.RanReclaim && res.TotalReclaimedBytes > 0 {
		report.Add(DiskReclaimedKind, config.SchedulerRunID,
			fmt.Sprintf("%s reclaim freed %s", res.Tier, humanBytes(res.TotalReclaimedBytes)))
	}
	if res.RanReclaim || res.SkippedLockBusy {
		s.Live.RecordDiskReclaim(context.Background(), reclaimSample(res))
	}
	s.journalDiskTransition(res, report)
	SetDiskGauges(s.Live, res.Mounts, res.Decision.HoldActive)
}

// journalDiskTransition journals and reports a hold that began or ended on
// this pass. A failed journal write is a report error; the hold itself
// still stands, because it lives in the engine's state, not the journal.
func (s *Scheduler) journalDiskTransition(res disk.ReclaimResult, report *TickReport) {
	var (
		name, kind string
		data       map[string]any
	)
	switch {
	case res.HoldEntered:
		name, kind = events.DiskHoldEntered, DiskHoldEnteredKind
		data = map[string]any{
			"reason":          res.Decision.Reason,
			"tier":            res.Tier,
			"reclaimed_bytes": res.TotalReclaimedBytes,
		}
	case res.HoldCleared:
		name, kind = events.DiskHoldCleared, DiskHoldClearedKind
		data = map[string]any{"tier": res.Tier}
	default:
		return
	}
	detail := holdCause(res.Decision.Reason)
	if res.HoldCleared {
		detail = "free space recovered past the hard floor plus hysteresis"
	}
	report.Add(kind, config.SchedulerRunID, detail)
	if _, err := s.Store.Record(config.SchedulerRunID, name, data, events.ActorScheduler); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("could not journal %s: %v", name, err))
	}
}

// holdCause is the engine's reason, or a generic one when it gave none.
func holdCause(reason string) string {
	if reason == "" {
		return "a monitored mount is below the hard floor"
	}
	return reason
}

// reclaimSample is res as the reclaim counters take it.
func reclaimSample(res disk.ReclaimResult) sessiontrace.DiskReclaimSample {
	bytes := make(map[string]int64, len(res.Categories))
	for _, c := range res.Categories {
		if c.ReclaimedBytes > 0 {
			bytes[c.Category] += c.ReclaimedBytes
		}
	}
	return sessiontrace.DiskReclaimSample{Tier: res.Tier, Outcome: res.Outcome, ReclaimedBytes: bytes}
}

// humanBytes renders n in the largest binary unit that keeps it >= 1.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
