package sessiontrace

import (
	"context"
	"slices"
	"sort"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/throttle"
)

// Run states reported on the lotan.run.state attribute of lotan.run.active.
const (
	StateWorking      = "working"
	StateWaitingInput = "waiting_input"
	StateBlocked      = "blocked"
	StateStalled      = "stalled"
	StateExhausted    = "exhausted"
	StateMemoryWedged = "memory_wedged"
	StateThrottled    = "throttled"
)

// RunGauge is the live state of one active run, including its DrainEpic, as observed by the gauges.
type RunGauge struct {
	Bead                  string
	Domain                string // TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	Epic, EpicRoot        string
	DrainEpic             string
	State, Workflow, Step string
	Round                 int
	StepAge, Idle         float64 // seconds
}

// HostSample is one host memory measurement; a nil field was not measured.
type HostSample struct {
	AvailableMB, TotalMB, SomeAvg10, FullAvg10 *float64
}

// FocusSample is one open drain for the focus gauges: its epic and when it was
// set.
type FocusSample struct {
	Epic  string
	Since time.Time
}

// Live holds the latest snapshots behind the observable gauges. Every method
// is safe for concurrent use and on a nil receiver.
type Live struct {
	mu                 sync.Mutex
	runs               map[string][]RunGauge
	runsPublished      bool
	host               HostSample
	disk               []DiskMountSample
	candidates         map[string]int
	usage              []UsageSeries
	accounts           []AccountState
	agyQuota           func() (throttle.AgyQuota, bool)
	focuses            []FocusSample
	now                func() time.Time
	diskReclaimedBytes metric.Int64Counter
	diskReclaimRuns    metric.Int64Counter
}

type liveInstruments struct {
	runActive, runRound, candidates, focusActive  metric.Int64ObservableGauge
	stepAge, idle, hostAvail, hostTotal, hostSome metric.Float64ObservableGauge
	hostFull, usage, agyUsage, focusAge           metric.Float64ObservableGauge
	accountState, agyHold, agyHealth              metric.Int64ObservableGauge
	diskAvail, diskTotal, diskFreeInodes          metric.Int64ObservableGauge
	diskTotalInodes, diskHold                     metric.Int64ObservableGauge
}

// NewLive builds a Live and registers its observable gauges on meter. A nil
// meter yields a Live with no instruments; Set* still works. Registration
// errors are swallowed: telemetry is never fatal.
func NewLive(meter metric.Meter) *Live {
	l := &Live{
		runs:       map[string][]RunGauge{},
		candidates: map[string]int{},
		now:        time.Now,
	}
	if meter == nil {
		return l
	}
	var in liveInstruments
	var err error
	i64 := func(dst *metric.Int64ObservableGauge, name, desc, unit string) {
		if err != nil {
			return
		}
		*dst, err = meter.Int64ObservableGauge(name, metric.WithDescription(desc), metric.WithUnit(unit))
	}
	f64 := func(dst *metric.Float64ObservableGauge, name, desc, unit string) {
		if err != nil {
			return
		}
		*dst, err = meter.Float64ObservableGauge(name, metric.WithDescription(desc), metric.WithUnit(unit))
	}
	i64(&in.runActive, telemetry.MetricRunActive, "Active runs, one series per run", "")
	f64(&in.stepAge, telemetry.MetricRunStepAgeSeconds, "Age of the run's current workflow step", "s")
	i64(&in.runRound, telemetry.MetricRunStepRound, "Round of the run's current workflow step", "")
	f64(&in.idle, telemetry.MetricRunIdleSeconds, "Seconds since the run's last worker event", "s")
	f64(&in.hostAvail, telemetry.MetricHostMemoryAvailableMB, "Host available memory in MB", "")
	f64(&in.hostTotal, telemetry.MetricHostMemoryTotalMB, "Host total memory in MB", "")
	f64(&in.hostSome, telemetry.MetricHostMemoryPressureSomeAvg10, "Host memory pressure (some, avg10)", "")
	f64(&in.hostFull, telemetry.MetricHostMemoryPressureFullAvg10, "Host memory pressure (full, avg10)", "")
	i64(&in.candidates, telemetry.MetricSchedulerCandidates, "Scheduler candidates", "")
	f64(&in.usage, telemetry.MetricSubscriptionUsageRatio, "Subscription usage ratio per account and window", "1")
	i64(&in.accountState, telemetry.MetricSubscriptionAccountState,
		"Subscription usage state per account (value 1)", "1")
	f64(&in.agyUsage, telemetry.MetricAgyUsageRatio, "Antigravity quota usage ratio per bucket", "1")
	i64(&in.agyHold, telemetry.MetricAgyAdmissionHold, "Whether an Antigravity bucket holds admission (1) or permits it (0)", "1")
	i64(&in.agyHealth, telemetry.MetricAgyProbeHealthy, "Whether the latest Antigravity quota probe read all buckets (1=healthy)", "1")
	i64(&in.focusActive, telemetry.MetricFocusActive, "Whether an epic is in focus", "")
	f64(&in.focusAge, telemetry.MetricFocusAgeSeconds, "Age of each epic focus", "s")
	i64(&in.diskAvail, telemetry.MetricHostDiskAvailableBytes, "Host available disk space in bytes per mount", "By")
	i64(&in.diskTotal, telemetry.MetricHostDiskTotalBytes, "Host total disk space in bytes per mount", "By")
	i64(&in.diskFreeInodes, telemetry.MetricHostDiskFreeInodes, "Host free inodes per mount", "{inode}")
	i64(&in.diskTotalInodes, telemetry.MetricHostDiskTotalInodes, "Host total inodes per mount", "{inode}")
	i64(&in.diskHold, telemetry.MetricHostDiskHold, "Whether host disk pressure holds admission (1) or permits it (0) per mount", "1")
	if err != nil {
		return l
	}
	l.diskReclaimedBytes, l.diskReclaimRuns = newDiskReclaimCounters(meter)
	_, _ = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		l.liveObserve(o, &in)
		return nil
	},
		in.runActive, in.stepAge, in.runRound, in.idle, in.hostAvail, in.hostTotal,
		in.hostSome, in.hostFull, in.candidates, in.usage, in.accountState, in.agyUsage, in.agyHold, in.agyHealth, in.focusActive, in.focusAge,
		in.diskAvail, in.diskTotal, in.diskFreeInodes, in.diskTotalInodes, in.diskHold)
	return l
}

// SetRuns replaces the domain's run snapshot with a copy; no runs deletes it.
func (l *Live) SetRuns(domain string, runs []RunGauge) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Even an empty snapshot is authoritative; merely constructing Live is not.
	l.runsPublished = true
	if len(runs) == 0 {
		delete(l.runs, domain)
		return
	}
	l.runs[domain] = append([]RunGauge(nil), runs...)
}

// SetHost replaces the host memory sample.
func (l *Live) SetHost(s HostSample) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.host = s
}

// SetCandidates records the candidate count of a domain.
func (l *Live) SetCandidates(domain string, n int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.candidates[domain] = n
}

// SetFocuses replaces the open drains behind the focus gauges; nil or empty
// clears them.
func (l *Live) SetFocuses(focuses []FocusSample) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(focuses) == 0 {
		l.focuses = nil
		return
	}
	l.focuses = slices.Clone(focuses)
}

// liveAttrs builds an attribute set from key/value pairs, omitting empty or
// token-rejected values.
func liveAttrs(kvs ...attribute.KeyValue) metric.MeasurementOption {
	out := make([]attribute.KeyValue, 0, len(kvs))
	for _, kv := range kvs {
		if kv.Valid() {
			out = append(out, kv)
		}
	}
	return metric.WithAttributes(out...)
}

func liveTok(key attribute.Key, v string) attribute.KeyValue {
	if v == "" {
		return attribute.KeyValue{}
	}
	kv, ok := telemetry.TokenAttr(key, v)
	if !ok {
		return attribute.KeyValue{}
	}
	return kv
}

func (l *Live) liveObserve(o metric.Observer, in *liveInstruments) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, d := range liveSortedKeys(l.runs) {
		for _, g := range l.runs[d] {
			liveObserveRun(o, in, g)
		}
	}
	l.liveObserveHost(o, in)
	if len(l.candidates) > 0 {
		var total int64
		for _, n := range l.candidates {
			total += int64(n)
		}
		o.ObserveInt64(in.candidates, total)
	}
	l.liveObserveUsage(o, in)
	l.liveObserveAgy(o, in)
	l.liveObserveFocus(o, in)
	l.liveObserveDisk(o, in)
}

// liveSortedKeys returns m's keys in ascending order.
func liveSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// liveObserveRun observes one run: its active, step-age, round and
// idle series. The step series are observed only when it is on a step.
func liveObserveRun(o metric.Observer, in *liveInstruments, g RunGauge) {
	var state attribute.KeyValue
	if g.State != "" {
		state = attribute.String(string(telemetry.AttrRunState), g.State)
	}
	o.ObserveInt64(in.runActive, 1, liveAttrs(
		liveTok(telemetry.AttrBeadID, g.Bead),
		liveTok(telemetry.AttrDrainEpic, g.DrainEpic),
		liveTok(telemetry.AttrEpicID, g.Epic), liveTok(telemetry.AttrEpicRoot, g.EpicRoot),
		state, liveTok(telemetry.AttrWorkflow, g.Workflow),
		liveTok(telemetry.AttrWorkflowStep, g.Step)))
	if g.Workflow != "" && g.Step != "" {
		step := liveAttrs(
			liveTok(telemetry.AttrBeadID, g.Bead),
			liveTok(telemetry.AttrDrainEpic, g.DrainEpic),
			liveTok(telemetry.AttrWorkflow, g.Workflow), liveTok(telemetry.AttrWorkflowStep, g.Step))
		o.ObserveFloat64(in.stepAge, g.StepAge, step)
		o.ObserveInt64(in.runRound, int64(g.Round), step)
	}
	o.ObserveFloat64(in.idle, g.Idle, liveAttrs(
		liveTok(telemetry.AttrBeadID, g.Bead), liveTok(telemetry.AttrDrainEpic, g.DrainEpic)))
}

// liveObserveHost holds the total heartbeat until the first run snapshot, so a
// same-PID exec cannot advance it ahead of the old run series.
func (l *Live) liveObserveHost(o metric.Observer, in *liveInstruments) {
	var total *float64
	if l.runsPublished {
		total = l.host.TotalMB
	}
	for _, h := range []struct {
		g *metric.Float64ObservableGauge
		v *float64
	}{
		{&in.hostAvail, l.host.AvailableMB}, {&in.hostTotal, total},
		{&in.hostSome, l.host.SomeAvg10}, {&in.hostFull, l.host.FullAvg10},
	} {
		if h.v != nil {
			o.ObserveFloat64(*h.g, *h.v)
		}
	}
}

// liveObserveFocus observes every open drain whose epic is a safe token.
//
// The series are deliberately UNCAPPED (decided in tevel-26o2o1.7): their
// count is the number of open drains, and `shachar focus` admits a drain only
// for a real epic that is neither already focused nor overlapping another
// drain, so it is bounded by the open, disjoint epics a human chose to focus —
// the same "bounded by the number of open epics" rule every epic-id metric
// attribute follows. A journal that bypasses the CLI is written by someone
// who already controls the scheduler, and a cap would hide a drain that is
// still being worked. TestLiveObservesEveryDrainUncapped pins this.
func (l *Live) liveObserveFocus(o metric.Observer, in *liveInstruments) {
	for _, f := range l.focuses {
		kv := liveTok(telemetry.AttrFocusEpic, f.Epic)
		if !kv.Valid() {
			continue
		}
		a := liveAttrs(kv)
		o.ObserveInt64(in.focusActive, 1, a)
		o.ObserveFloat64(in.focusAge, seconds(f.Since, l.now()), a)
	}
}
