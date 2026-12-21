package scheduler

import (
	"math"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/store"
)

// SetFleetWideGauges sets the gauges that describe the whole state directory: host
// memory (no domain) and every open drain. Called once per conductor rotation before
// the first service and once per direct tick — never by a domain service.
func SetFleetWideGauges(live *sessiontrace.Live, st *store.Store, host *pressure.Snapshot, now time.Time) {
	live.SetHost(fleetGaugeHostSample(host))
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		return
	}
	open := sessiontrace.FoldFocus(records, now).Open()
	samples := make([]sessiontrace.FocusSample, 0, len(open))
	for _, o := range open {
		samples = append(samples, sessiontrace.FocusSample{Epic: o.Epic, Since: o.Since})
	}
	live.SetFocuses(samples)
}

// SetDiskGauges sets the host disk gauges from one disk hygiene pass: one
// series per monitored mount role, so a filesystem serving several roles
// (deduplicated by device) is reported under each of them with the same
// figures. hold is the pass's verdict, applied to every role because a disk
// hold blocks admission fleet-wide. Inode figures are passed through only
// when the filesystem measures inodes. nil or empty mounts clears every disk
// series. Called by phase 10.6 (disk.go); separate from SetFleetWideGauges
// so that function's signature stays unchanged.
func SetDiskGauges(live *sessiontrace.Live, mounts []disk.MountInfo, hold bool) {
	samples := make([]sessiontrace.DiskMountSample, 0, len(mounts))
	for _, m := range mounts {
		roles := m.Roles
		if len(roles) == 0 && m.Role != "" {
			roles = []string{m.Role}
		}
		for _, role := range roles {
			samples = append(samples, sessiontrace.DiskMountSample{
				Mount:          role,
				AvailableBytes: m.AvailBytes,
				TotalBytes:     m.TotalBytes,
				FreeInodes:     m.FreeInodes,
				TotalInodes:    m.TotalInodes,
				InodesMeasured: m.InodesMeasured,
				Hold:           hold,
			})
		}
	}
	live.SetDisk(samples)
}

// fleetGaugeHostSample converts a pressure snapshot to a HostSample; nil yields the
// empty sample, and a non-finite reading is dropped.
func fleetGaugeHostSample(snap *pressure.Snapshot) sessiontrace.HostSample {
	if snap == nil {
		return sessiontrace.HostSample{}
	}
	return sessiontrace.HostSample{
		AvailableMB: fleetGaugeFinite(snap.AvailableMB),
		TotalMB:     fleetGaugeFinite(snap.TotalMB),
		SomeAvg10:   fleetGaugeFinite(snap.SomeAvg10),
		FullAvg10:   fleetGaugeFinite(snap.FullAvg10),
	}
}

// fleetGaugeFinite is nil for nil/NaN/±Inf, else a pointer to a copy.
func fleetGaugeFinite(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	c := *v
	return &c
}
