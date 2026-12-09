package scheduler

import (
	"math"
	"time"

	"github.com/tehomio/lotan/internal/config"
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
