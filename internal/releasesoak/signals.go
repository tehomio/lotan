package releasesoak

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// ErrReaderUnavailable is recorded when an enabled signal has no injected reader.
var ErrReaderUnavailable = errors.New("signal reader not configured")

type probeMinCreatedAtKey struct{}

// WithProbeMinCreatedAt attaches the rollout merge timestamp to ctx so workflow
// soak probes require a run created at or after the rollout merge.
func WithProbeMinCreatedAt(ctx context.Context, since time.Time) context.Context {
	if since.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, probeMinCreatedAtKey{}, since.UTC())
}

// ProbeMinCreatedAt returns the minimum workflow run creation timestamp from ctx.
func ProbeMinCreatedAt(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	t, ok := ctx.Value(probeMinCreatedAtKey{}).(time.Time)
	return t, ok && !t.IsZero()
}

// HealthReading is one probe of the released service's health endpoint.
type HealthReading struct {
	Healthy bool   `json:"healthy"`
	Detail  string `json:"detail,omitempty"`
}

// ProcessReading identifies the running hub process so restarts after a
// verified rollout are detected.
type ProcessReading struct {
	BootID    string    `json:"bootId,omitempty"`
	StartedAt time.Time `json:"startedAt,omitempty"`
}

// ClientsReading lists currently live workers and supervisors plus any
// undergoing a planned restart.
type ClientsReading struct {
	Live           []string `json:"live,omitempty"`
	PlannedRestart []string `json:"plannedRestart,omitempty"`
}

// RepoDrainReading reports one repository's workable bead count and whether
// any beads closed or leases completed since the previous sample (or soak start).
type RepoDrainReading struct {
	Repo            string `json:"repo"`
	WorkableBeads   int    `json:"workableBeads"`
	BeadsClosed     int    `json:"beadsClosed"`
	LeasesCompleted int    `json:"leasesCompleted"`
}

// StuckWorkReading counts stalled, exhausted, overdue, and overdue acceptance
// runs observed in one sample.
type StuckWorkReading struct {
	Stalled           int `json:"stalled"`
	Exhausted         int `json:"exhausted"`
	Overdue           int `json:"overdue"`
	OverdueAcceptance int `json:"overdueAcceptance"`
}

// AlertReading represents one active alert or defect for the released service.
type AlertReading struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	Service string `json:"service,omitempty"`
}

// ProbeReading is the outcome of one configured URL or workflow probe
// (zaphon, tevel).
type ProbeReading struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Signal reader interfaces injected by the controller.
type (
	// HealthReader probes service health (e.g. /healthz).
	HealthReader interface {
		CheckHealth(ctx context.Context) (HealthReading, error)
	}
	// RestartReader reads the current hub process identity and start time.
	RestartReader interface {
		ReadProcess(ctx context.Context) (ProcessReading, error)
	}
	// LogRateReader reads the hub's WARN+ERROR log rate (lines/min) over window.
	LogRateReader interface {
		ReadLogRate(ctx context.Context, window time.Duration) (float64, error)
	}
	// ClientReader reads currently live workers/supervisors and planned restarts.
	ClientReader interface {
		ReadClients(ctx context.Context) (ClientsReading, error)
	}
	// DrainReader reads workable bead counts and drain progress per repository.
	DrainReader interface {
		ReadDrains(ctx context.Context) ([]RepoDrainReading, error)
	}
	// StuckWorkReader reads stalled, exhausted, overdue, and overdue acceptance counts.
	StuckWorkReader interface {
		ReadStuckWork(ctx context.Context) (StuckWorkReading, error)
	}
	// AlertReader lists active alerts or defects for the released service.
	AlertReader interface {
		ReadAlerts(ctx context.Context) ([]AlertReading, error)
	}
	// ProbeReader runs configured URL or workflow probes (zaphon, tevel).
	ProbeReader interface {
		RunProbes(ctx context.Context) ([]ProbeReading, error)
	}
)

// Sources groups the injected signal readers used by baseline capture and soak
// sampling. Any nil reader for an enabled signal is treated as missing data.
type Sources struct {
	Health    HealthReader
	Restarts  RestartReader
	LogRate   LogRateReader
	Clients   ClientReader
	Drains    DrainReader
	StuckWork StuckWorkReader
	Alerts    AlertReader
	Probes    ProbeReader
}

// baselineSignals lists the signals recorded during pre-rollout baseline
// capture and required for post-rollout comparison.
var baselineSignals = []SignalKind{
	SignalServerLog,
	SignalWorkersSupervisors,
	SignalStuckWork,
	SignalAlerts,
}

func requiresBaseline(sig SignalKind) bool {
	return slices.Contains(baselineSignals, sig)
}

// Baseline is the pre-rollout measurement recorded over the 60-minute baseline
// window before rollout (design §8) and stored in hub_release_runs.baseline_json.
type Baseline struct {
	StartedAt          time.Time          `json:"startedAt"`
	CompletedAt        time.Time          `json:"completedAt"`
	WindowMinutes      int                `json:"windowMinutes"`
	Samples            int                `json:"samples"`
	Readings           map[SignalKind]int `json:"readings,omitempty"`
	LogWarnErrorPerMin float64            `json:"logWarnErrorPerMin"`
	LiveClients        []string           `json:"liveClients,omitempty"`
	StuckWork          StuckWorkReading   `json:"stuckWork"`
	ActiveAlertIDs     []string           `json:"activeAlertIds,omitempty"`
}

// HasReading reports whether the baseline recorded at least one readable sample
// for sig.
func (b Baseline) HasReading(sig SignalKind) bool {
	return b.Readings[sig] > 0
}

// Sample holds one minute's readings and per-signal read errors.
type Sample struct {
	Health    HealthReading
	Process   ProcessReading
	LogRate   float64
	Clients   ClientsReading
	Drains    []RepoDrainReading
	StuckWork StuckWorkReading
	Alerts    []AlertReading
	Probes    []ProbeReading
	Errors    map[SignalKind]error
}

// ReadSample queries every enabled signal reader in sources. A nil reader or a
// reader error is recorded in Sample.Errors so missing data is never treated
// as a pass.
func ReadSample(ctx context.Context, sources Sources, logWindow time.Duration, enabled []SignalKind) Sample {
	if logWindow <= 0 {
		logWindow = DefaultSampleInterval
	}
	if len(enabled) == 0 {
		enabled = CoreSignals
		if sources.Probes != nil {
			enabled = append(slices.Clone(CoreSignals), SignalProbes)
		}
	}
	s := Sample{Errors: make(map[SignalKind]error)}
	for _, sig := range enabled {
		switch sig {
		case SignalServiceHealth:
			if sources.Health == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Health.CheckHealth(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.Health = v
			}
		case SignalRestarts:
			if sources.Restarts == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Restarts.ReadProcess(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.Process = v
			}
		case SignalServerLog:
			if sources.LogRate == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.LogRate.ReadLogRate(ctx, logWindow)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.LogRate = v
			}
		case SignalWorkersSupervisors:
			if sources.Clients == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Clients.ReadClients(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.Clients = v
			}
		case SignalDrains:
			if sources.Drains == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Drains.ReadDrains(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.Drains = v
			}
		case SignalStuckWork:
			if sources.StuckWork == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.StuckWork.ReadStuckWork(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.StuckWork = v
			}
		case SignalAlerts:
			if sources.Alerts == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Alerts.ReadAlerts(ctx)
			if err != nil {
				s.Errors[sig] = err
			} else {
				s.Alerts = v
			}
		case SignalProbes:
			if sources.Probes == nil {
				s.Errors[sig] = ErrReaderUnavailable
				continue
			}
			v, err := sources.Probes.RunProbes(ctx)
			s.Probes = v
			if err != nil {
				s.Errors[sig] = err
			}
		}
	}
	return s
}

// BaselineAccumulator collects pre-rollout samples over the 60-minute baseline
// window and summarizes them into a Baseline.
type BaselineAccumulator struct {
	startedAt   time.Time
	window      time.Duration
	lastAt      time.Time
	samples     int
	readings    map[SignalKind]int
	logRateSum  float64
	liveClients []string
	stuckMax    StuckWorkReading
	alertIDs    map[string]struct{}
}

// NewBaselineAccumulator starts a baseline collection window at startedAt.
// window defaults to DefaultBaselineWindow (60 minutes) when <= 0.
func NewBaselineAccumulator(startedAt time.Time, window time.Duration) *BaselineAccumulator {
	if window <= 0 {
		window = DefaultBaselineWindow
	}
	return &BaselineAccumulator{
		startedAt: startedAt.UTC(),
		window:    window,
		readings:  make(map[SignalKind]int),
		alertIDs:  make(map[string]struct{}),
	}
}

// Complete reports whether the baseline window has elapsed at now.
func (a *BaselineAccumulator) Complete(now time.Time) bool {
	return !now.UTC().Before(a.startedAt.Add(a.window))
}

// Sample reads one baseline sample from sources at now and records it.
// Per-signal errors are tolerated during accumulation and returned in the map.
func (a *BaselineAccumulator) Sample(ctx context.Context, sources Sources, now time.Time) map[SignalKind]error {
	sample := ReadSample(ctx, sources, DefaultSampleInterval, baselineSignals)
	a.Record(sample, now)
	return sample.Errors
}

// Record folds a pre-read Sample into the baseline accumulator.
func (a *BaselineAccumulator) Record(s Sample, now time.Time) {
	a.samples++
	a.lastAt = now.UTC()
	if s.Errors[SignalServerLog] == nil {
		a.logRateSum += s.LogRate
		a.readings[SignalServerLog]++
	}
	if s.Errors[SignalWorkersSupervisors] == nil {
		a.liveClients = uniqueSortedStrings(s.Clients.Live)
		a.readings[SignalWorkersSupervisors]++
	}
	if s.Errors[SignalStuckWork] == nil {
		a.stuckMax.Stalled = max(a.stuckMax.Stalled, s.StuckWork.Stalled)
		a.stuckMax.Exhausted = max(a.stuckMax.Exhausted, s.StuckWork.Exhausted)
		a.stuckMax.Overdue = max(a.stuckMax.Overdue, s.StuckWork.Overdue)
		a.stuckMax.OverdueAcceptance = max(a.stuckMax.OverdueAcceptance, s.StuckWork.OverdueAcceptance)
		a.readings[SignalStuckWork]++
	}
	if s.Errors[SignalAlerts] == nil {
		for _, al := range s.Alerts {
			if id := strings.TrimSpace(al.ID); id != "" {
				a.alertIDs[id] = struct{}{}
			}
		}
		a.readings[SignalAlerts]++
	}
}

// Finalize produces the immutable Baseline summary.
func (a *BaselineAccumulator) Finalize(completedAt time.Time) Baseline {
	if completedAt.IsZero() {
		completedAt = a.lastAt
	}
	if completedAt.IsZero() {
		completedAt = a.startedAt.Add(a.window)
	}
	avgRate := 0.0
	if n := a.readings[SignalServerLog]; n > 0 {
		avgRate = a.logRateSum / float64(n)
	}
	readings := make(map[SignalKind]int, len(baselineSignals))
	for _, sig := range baselineSignals {
		readings[sig] = a.readings[sig]
	}
	alerts := make([]string, 0, len(a.alertIDs))
	for id := range a.alertIDs {
		alerts = append(alerts, id)
	}
	slices.Sort(alerts)
	return Baseline{
		StartedAt:          a.startedAt,
		CompletedAt:        completedAt.UTC(),
		WindowMinutes:      int(a.window / time.Minute),
		Samples:            a.samples,
		Readings:           readings,
		LogWarnErrorPerMin: avgRate,
		LiveClients:        slices.Clone(a.liveClients),
		StuckWork:          a.stuckMax,
		ActiveAlertIDs:     alerts,
	}
}

// CaptureBaseline captures a single-shot baseline at now using the full
// baseline window (default 60 minutes) for the server log rate and current
// snapshots for live clients, stuck work, and active alerts.
func CaptureBaseline(ctx context.Context, sources Sources, now time.Time, window time.Duration) (Baseline, map[SignalKind]error) {
	if window <= 0 {
		window = DefaultBaselineWindow
	}
	now = now.UTC()
	sample := ReadSample(ctx, sources, window, baselineSignals)
	acc := NewBaselineAccumulator(now.Add(-window), window)
	acc.Record(sample, now)
	return acc.Finalize(now), sample.Errors
}

func uniqueSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
