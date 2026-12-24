package sessiontrace

import (
	"context"
	"math"
	"sort"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
)

// DiskMountSample is one monitored filesystem measurement for the host disk
// observable gauges. Mount must be one of the closed-set role labels ("repo",
// "state", "cache", "tmp"); unknown labels are dropped. When InodesMeasured is
// false or TotalInodes is 0, the inode gauges are omitted for that mount.
type DiskMountSample struct {
	Mount          string
	AvailableBytes uint64
	TotalBytes     uint64
	FreeInodes     uint64
	TotalInodes    uint64
	InodesMeasured bool
	Hold           bool
}

// DiskReclaimSample describes one disk reclaim pass recorded on
// lotan.disk.reclaimed_bytes and lotan.disk.reclaim_runs. Tier and Outcome are
// normalized to their closed sets (else "unknown"). ReclaimedBytes entries
// outside the closed category set or with non-positive byte counts are skipped.
type DiskReclaimSample struct {
	Tier           string
	Outcome        string
	ReclaimedBytes map[string]int64
}

// SetDisk replaces the host disk gauge snapshot with a copy of mounts, sorted
// by mount label. Entries whose Mount is not in the closed set ("repo",
// "state", "cache", "tmp") are dropped. When two valid entries share a Mount,
// the last one wins. nil or empty clears every disk gauge series.
func (l *Live) SetDisk(mounts []DiskMountSample) {
	if l == nil {
		return
	}
	last := make(map[string]int, len(mounts))
	for i, m := range mounts {
		if !validDiskMount(m.Mount) {
			continue
		}
		last[m.Mount] = i
	}
	kept := make([]DiskMountSample, 0, len(last))
	for _, i := range last {
		kept = append(kept, mounts[i])
	}
	sort.SliceStable(kept, func(i, j int) bool {
		return kept[i].Mount < kept[j].Mount
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.disk = kept
}

// RecordDiskReclaim increments lotan.disk.reclaimed_bytes (per positive
// closed-set category) and lotan.disk.reclaim_runs (by 1) using the counters
// registered on l. Safe on a nil receiver or a Live built with a nil meter.
func (l *Live) RecordDiskReclaim(ctx context.Context, sample DiskReclaimSample) {
	if l == nil {
		return
	}
	recordDiskReclaim(ctx, l.diskReclaimedBytes, l.diskReclaimRuns, sample)
}

// RecordDiskReclaim increments lotan.disk.reclaimed_bytes (per positive
// closed-set category) and lotan.disk.reclaim_runs (by 1) on meter. A nil
// meter is a no-op; telemetry errors are swallowed.
func RecordDiskReclaim(ctx context.Context, meter metric.Meter, sample DiskReclaimSample) {
	if meter == nil {
		return
	}
	reclaimedBytes, reclaimRuns := newDiskReclaimCounters(meter)
	recordDiskReclaim(ctx, reclaimedBytes, reclaimRuns, sample)
}

func newDiskReclaimCounters(meter metric.Meter) (metric.Int64Counter, metric.Int64Counter) {
	if meter == nil {
		return nil, nil
	}
	reclaimedBytes, err := meter.Int64Counter(
		telemetry.MetricDiskReclaimedBytes,
		metric.WithDescription("Bytes reclaimed by disk hygiene passes per category and tier"),
		metric.WithUnit("By"),
	)
	if err != nil {
		reclaimedBytes = nil
	}
	reclaimRuns, err := meter.Int64Counter(
		telemetry.MetricDiskReclaimRuns,
		metric.WithDescription("Disk hygiene reclaim passes by tier and outcome"),
		metric.WithUnit("{run}"),
	)
	if err != nil {
		reclaimRuns = nil
	}
	return reclaimedBytes, reclaimRuns
}

func recordDiskReclaim(ctx context.Context, reclaimedBytes, reclaimRuns metric.Int64Counter, sample DiskReclaimSample) {
	if ctx == nil {
		ctx = context.Background()
	}
	tier := normalizeDiskTier(sample.Tier)
	outcome := normalizeDiskOutcome(sample.Outcome)

	if reclaimedBytes != nil && len(sample.ReclaimedBytes) > 0 {
		for _, cat := range liveSortedKeys(sample.ReclaimedBytes) {
			if !validDiskCategory(cat) {
				continue
			}
			n := sample.ReclaimedBytes[cat]
			if n <= 0 {
				continue
			}
			reclaimedBytes.Add(ctx, n, metric.WithAttributeSet(attribute.NewSet(
				telemetry.AttrDiskCategory.String(cat),
				telemetry.AttrDiskTier.String(tier),
			)))
		}
	}
	if reclaimRuns != nil {
		reclaimRuns.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
			telemetry.AttrDiskTier.String(tier),
			telemetry.AttrDiskOutcome.String(outcome),
		)))
	}
}

// liveObserveDisk observes the host disk gauges. The caller holds l.mu.
func (l *Live) liveObserveDisk(o metric.Observer, in *liveInstruments) {
	for _, m := range l.disk {
		a := metric.WithAttributeSet(attribute.NewSet(telemetry.AttrDiskMount.String(m.Mount)))
		o.ObserveInt64(in.diskAvail, clampUint64ToInt64(m.AvailableBytes), a)
		o.ObserveInt64(in.diskTotal, clampUint64ToInt64(m.TotalBytes), a)
		if m.InodesMeasured && m.TotalInodes > 0 {
			o.ObserveInt64(in.diskFreeInodes, clampUint64ToInt64(m.FreeInodes), a)
			o.ObserveInt64(in.diskTotalInodes, clampUint64ToInt64(m.TotalInodes), a)
		}
		var hold int64
		if m.Hold {
			hold = 1
		}
		o.ObserveInt64(in.diskHold, hold, a)
	}
}

func validDiskMount(mount string) bool {
	switch mount {
	case "repo", "state", "cache", "tmp":
		return true
	default:
		return false
	}
}

func validDiskCategory(cat string) bool {
	switch cat {
	case "worktree", "artifacts", "gocache", "golangci_lint",
		"uv", "npm", "cargo", "archive", "handoff_archive", "bench", "tmp",
		"git_maint", "hub_mirror":
		return true
	default:
		return false
	}
}

func normalizeDiskTier(tier string) string {
	switch tier {
	case "scheduled", "soft", "hard", "manual", "ok":
		return tier
	default:
		return "unknown"
	}
}

func normalizeDiskOutcome(outcome string) string {
	switch outcome {
	case "ok", "partial", "error", "skipped_busy":
		return outcome
	default:
		return "unknown"
	}
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
