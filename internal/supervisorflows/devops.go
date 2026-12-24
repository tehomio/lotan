package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/telemetry"
)

// DevOpsFlowName is the flow's registry name and its wake Flow field.
const DevOpsFlowName = "devops"

// Wake kinds the DevOps flow emits. Only DevOpsWakeSourceUnavailable is a
// level kind (see LevelKinds): it is re-emitted every tick while the source
// stays down. The others are self-deduping: the flow emits one only when the
// regression's per-fingerprint cooldown has elapsed, so they are not level
// kinds.
const (
	// DevOpsWakeCILatency: a confirmed commit-attributed change point in a
	// workflow's execution time, or in its runner queue wait (the latter is
	// stamped needs_human: congestion is infrastructure, not a code change).
	DevOpsWakeCILatency = "ci-latency-regression"
	// DevOpsWakeTestLatency: a confirmed change point in a suite's or an
	// individual test's duration.
	DevOpsWakeTestLatency = "test-latency-regression"
	// DevOpsWakeSLOBudget: an SLO breached for two consecutive ticks, or with
	// its error budget exhausted.
	DevOpsWakeSLOBudget = "slo-budget-breach"
	// DevOpsWakeFlakeWaste: flake rate or rerun waste above its limit.
	DevOpsWakeFlakeWaste = "flaky-test-waste"
	// DevOpsWakeCacheCollapse: a confirmed drop in a workflow's cache hit
	// ratio.
	DevOpsWakeCacheCollapse = "cache-hit-collapse"
	// DevOpsWakeFactoryVelocity: Layer 3 factory delivery velocity above its
	// limit.
	DevOpsWakeFactoryVelocity = "factory-velocity-regression"
	// DevOpsWakeSourceUnavailable: the Layer 1 source failed several polls in
	// a row.
	DevOpsWakeSourceUnavailable = "devops-source-unavailable"
)

// DevOpsBeadLabel marks the beads the supervisor files for a regression; the
// open-bead cap counts them.
const DevOpsBeadLabel = "devops-velocity"

// Bounds that keep one tick's reads, series and wakes finite.
const (
	devopsStateV = 1
	// devopsHistoryDays is how far back one tick reads runs and tests;
	// devopsMaxRuns and devopsMaxTests cap how many rows.
	devopsHistoryDays = 30
	devopsMaxRuns     = 5000
	devopsMaxTests    = 50000
	// devopsMaxSubjects caps the workflows, suites and tests scored per repo.
	devopsMaxSubjects   = 32
	devopsMaxTestSeries = 20
	// devopsMaxWakes caps the wakes one repository produces in one tick.
	devopsMaxWakes = 5
	// devopsSourceDownAfter is how many consecutive failed collections make
	// the source unavailable.
	devopsSourceDownAfter = 3
	// devopsPruneEvery gates the TTL prune to once a day.
	devopsPruneEvery = 24 * time.Hour
	// devopsMinFlakeExecutions and devopsMinRuns keep a handful of samples
	// from tripping a rate limit.
	devopsMinFlakeExecutions = 20
	devopsMinRuns            = devops.MinLatencySamples
)

// DevOpsCollection is what one Layer 1 poll found since the last one.
type DevOpsCollection struct {
	// Runs and Jobs are the newly discovered completed run attempts and their
	// jobs. They are persisted by the flow and recorded in OTel once, so a
	// source must not return a run it returned before.
	Runs []hubstore.DevOpsRun
	Jobs []hubstore.DevOpsJob
}

// DevOpsSource is the Layer 1 collector: an ETag- and watermark-bounded poll
// of the forge's CI runs. The flow never talks to the forge itself.
type DevOpsSource interface {
	Collect(ctx context.Context, t DevOpsTarget, now time.Time) (DevOpsCollection, error)
}

// DevOpsFactoryVelocity is the Layer 3 delivery-velocity summary of a repo.
type DevOpsFactoryVelocity struct {
	CIMergeWaitP90Seconds float64
	BuildWallP90Seconds   float64
	RetryWasteRatio       float64
	// Samples is how many drains the summary covers.
	Samples int
}

// DevOpsFactorySource is the Layer 3 reader: how long Lotan's own runs wait
// on CI and take to build (hub leases and drains, or archived summaries).
type DevOpsFactorySource interface {
	Velocity(ctx context.Context, t DevOpsTarget, now time.Time) (DevOpsFactoryVelocity, error)
}

// DevOpsBeads counts what the open-bead cap bounds.
type DevOpsBeads interface {
	// OpenVelocityBeads counts the repo's beads in open, in_progress or
	// blocked status that carry DevOpsBeadLabel.
	OpenVelocityBeads(ctx context.Context, t DevOpsTarget) (int, error)
}

// DevOpsMetrics receives the bounded-cardinality lotan.devops.* observations;
// recording never fails. nil disables OTel emission.
type DevOpsMetrics interface {
	RecordEvent(ctx context.Context, ev telemetry.DevOpsEvent)
	RecordSnapshot(ctx context.Context, snap telemetry.DevOpsSnapshot)
}

// DevOpsStateStore persists the flow's JSON state: the daily prune gate,
// per-fingerprint wake cooldowns, SLO breach streaks and source failures.
type DevOpsStateStore interface {
	// Load returns the stored JSON state, or (nil, false, nil) when none has
	// been saved yet.
	Load(ctx context.Context) (raw []byte, ok bool, err error)
	// Save persists raw JSON state with schemaVersion at now.
	Save(ctx context.Context, schemaVersion int, raw []byte, now time.Time) error
}

// DevOpsTarget is one repository the flow watches, carrying that
// repository's own layered configuration and time-series store.
type DevOpsTarget struct {
	// Repo is the owner/name label of wakes, metrics and fingerprints.
	Repo string
	// HubRepoID keys the repo's rows in Store.
	HubRepoID string
	// ClientID names the loop a bead is admitted on, for relays that need one.
	ClientID string
	// Store holds the repo's runs, jobs, tests and regressions.
	Store hubstore.DevOpsStore
	// DevOps is the repo's layered [supervisor.devops] policy; a target whose
	// DevOps is not Enabled is skipped.
	DevOps config.SupervisorDevOps
	// SLO is the repo's resolved committable lifecycle [devops] table; a
	// target whose SLO is not Enabled is skipped.
	SLO lifecycleconfig.DevOps
	// Guardrails is the repo's [guardrails] table; a regression matching a
	// never_unattended token is stamped needs_human.
	Guardrails config.Guardrails
}

// DevOpsFlow is the deterministic DevOps velocity watch. Each tick prunes the
// time series once a day, collects Layer 1 CI runs, reads Layer 2 test
// telemetry and Layer 3 factory velocity, scores them with the change-point,
// SLO and flake engines of internal/devops, records metrics, and wakes the LLM
// only for a confirmed exception that clears the open-bead cap and the
// per-fingerprint cooldown. A healthy tick returns nil and costs no LLM turn.
type DevOpsFlow struct {
	// Targets lists the repositories to watch this tick; required.
	Targets func(ctx context.Context) ([]DevOpsTarget, error)
	// StateStore persists the flow's state; required.
	StateStore DevOpsStateStore
	// Source collects Layer 1 runs; nil skips collection and scores what the
	// store already holds (Layer 2 ingest).
	Source DevOpsSource
	// Factory reads Layer 3 velocity; nil skips it.
	Factory DevOpsFactorySource
	// Beads counts open velocity beads for the cap; nil means none are open.
	Beads DevOpsBeads
	// Metrics receives OTel observations; nil skips them.
	Metrics DevOpsMetrics
}

// Name implements Flow.
func (*DevOpsFlow) Name() string { return DevOpsFlowName }

// Enabled implements Flow.
func (*DevOpsFlow) Enabled(cfg config.Supervisor) bool { return cfg.DevOps.Enabled }

// Interval implements Flow: the configured poll cadence.
func (*DevOpsFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.DevOps.PollIntervalMinutes) * time.Minute
}

// LevelKinds implements LevelFlow: only the unavailable source is re-emitted
// every tick while it holds.
func (*DevOpsFlow) LevelKinds() []string { return []string{DevOpsWakeSourceUnavailable} }

var _ LevelFlow = (*DevOpsFlow)(nil)

// devopsState is the persisted flow state.
type devopsState struct {
	Version   int                         `json:"version"`
	UpdatedAt string                      `json:"updated_at,omitempty"`
	Repos     map[string]*devopsRepoState `json:"repos"`
}

type devopsRepoState struct {
	LastPrunedAt   string `json:"last_pruned_at,omitempty"`
	SourceFailures int    `json:"source_failures,omitempty"`
	// Cooldowns maps a regression fingerprint to when it last woke.
	Cooldowns map[string]string `json:"cooldowns,omitempty"`
	// Streaks maps an SLO fingerprint to the consecutive ticks it breached.
	Streaks map[string]int `json:"streaks,omitempty"`
}

func (s *devopsState) repo(name string) *devopsRepoState {
	rs := s.Repos[name]
	if rs == nil {
		rs = &devopsRepoState{}
		s.Repos[name] = rs
	}
	if rs.Cooldowns == nil {
		rs.Cooldowns = map[string]string{}
	}
	if rs.Streaks == nil {
		rs.Streaks = map[string]int{}
	}
	return rs
}

// compact drops what carries no information, so the state stays bounded and
// an untouched tick leaves it byte-identical.
func (s *devopsState) compact(now time.Time, cooldown func(repo string) time.Duration) {
	for name, rs := range s.Repos {
		for fp, at := range rs.Cooldowns {
			if t, ok := parseTime(at); !ok || now.Sub(t) >= cooldown(name) {
				delete(rs.Cooldowns, fp)
			}
		}
		if len(rs.Cooldowns) == 0 {
			rs.Cooldowns = nil
		}
		if len(rs.Streaks) == 0 {
			rs.Streaks = nil
		}
		if rs.LastPrunedAt == "" && rs.SourceFailures == 0 && rs.Cooldowns == nil && rs.Streaks == nil {
			delete(s.Repos, name)
		}
	}
}

func loadDevOpsState(ctx context.Context, store DevOpsStateStore) (*devopsState, error) {
	st := &devopsState{Version: devopsStateV, Repos: map[string]*devopsRepoState{}}
	raw, ok, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: devops state: %w", err)
	}
	if !ok {
		return st, nil
	}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, fmt.Errorf("supervisorflows: devops state: %w", err)
	}
	if st.Repos == nil {
		st.Repos = map[string]*devopsRepoState{}
	}
	return st, nil
}

// Tick implements Flow. A quiet tick returns nil, nil.
func (f *DevOpsFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if f.Targets == nil || f.StateStore == nil {
		return nil, errors.New("supervisorflows: devops needs targets and a state store")
	}
	targets, err := f.Targets(ctx)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: devops targets: %w", err)
	}
	for _, t := range targets {
		if t.Repo == "" || t.HubRepoID == "" || t.Store == nil {
			return nil, errors.New("supervisorflows: a devops target needs a repo, a hub repo id and a store")
		}
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	st, err := loadDevOpsState(ctx, f.StateStore)
	if err != nil {
		return nil, err
	}
	before, _ := json.Marshal(st)

	var (
		wakes []WakeException
		errs  []error
	)
	cooldowns := map[string]time.Duration{}
	for _, t := range targets {
		cooldowns[t.Repo] = time.Duration(max(1, t.DevOps.CooldownHours)) * time.Hour
		if !t.DevOps.Enabled || !t.SLO.Enabled.Value {
			continue
		}
		r := &devopsRun{flow: f, env: env, t: t, now: now, rs: st.repo(t.Repo), guard: unionTokens(env.Guardrails.NeverUnattended, t.Guardrails.NeverUnattended)}
		w, err := r.tick(ctx)
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "devops: %s: %v", t.Repo, err)
			errs = append(errs, fmt.Errorf("repo %s: %w", t.Repo, err))
		}
	}
	st.compact(now, func(repo string) time.Duration {
		if d, ok := cooldowns[repo]; ok {
			return d
		}
		return 24 * time.Hour
	})
	after, _ := json.Marshal(st)
	if string(before) != string(after) {
		st.UpdatedAt = now.Format(time.RFC3339)
		raw, err := json.Marshal(st)
		if err == nil {
			err = f.StateStore.Save(ctx, devopsStateV, raw, now)
		}
		if err != nil {
			// Unsaved cooldowns would re-wake next tick; wake nothing.
			return nil, fmt.Errorf("supervisorflows: save devops state: %w", err)
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

// devopsRun is one tick for one repository.
type devopsRun struct {
	flow  *DevOpsFlow
	env   Env
	t     DevOpsTarget
	now   time.Time
	rs    *devopsRepoState
	guard []string

	runs   []hubstore.DevOpsRun  // default-branch runs, oldest first
	tests  []hubstore.DevOpsTest // oldest first
	series []devopsSeries
	cands  []devopsCandidate
	// slos are this tick's SLO verdicts and sloTargets their bounds in
	// seconds (by devopsSLOKey), flakes the flake score, for metrics.
	slos       []devops.SLOResult
	sloTargets map[string]float64
	flakes     *devops.FlakeReport
	// known holds the repo's regressions by fingerprint, updated as this tick
	// persists and resolves them; openRegs counts the open ones after.
	known    map[string]hubstore.DevOpsRegression
	openRegs int
	// openBeads is the open-bead count the cap saw; factory is the Layer 3
	// summary, nil when unread.
	openBeads int
	factory   *DevOpsFactoryVelocity
}

// devopsCandidate is a confirmed exception awaiting the cap and cooldown.
type devopsCandidate struct {
	kind        string
	fingerprint string
	critical    bool
	needsHuman  bool
	summary     string
	facts       map[string]any
	// guardTexts are matched against never_unattended tokens.
	guardTexts []string
	// firstBadSHA is the commit a change point is attributed to; "" for an
	// SLO or scalar candidate.
	firstBadSHA string
	// related are the fingerprints of candidates merged into this one.
	related []string
}

func (r *devopsRun) tick(ctx context.Context) ([]WakeException, error) {
	var errs []error
	var wakes []WakeException
	if err := r.prune(ctx); err != nil {
		errs = append(errs, err)
	}
	if w, ok := r.collect(ctx); ok {
		wakes = append(wakes, w)
	}
	if err := r.load(ctx); err != nil {
		return wakes, errors.Join(append(errs, err)...)
	}
	r.series = r.buildSeries()
	if err := r.detect(ctx); err != nil {
		errs = append(errs, err)
	}
	r.scoreSLOs()
	r.scoreFlakes()
	r.scoreFactory(ctx)
	gated, err := r.gate(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	wakes = append(wakes, gated...)
	r.record(ctx, len(gated))
	return wakes, errors.Join(errs...)
}

// prune deletes rows past the retention window, at most once a day.
func (r *devopsRun) prune(ctx context.Context) error {
	if last, ok := parseTime(r.rs.LastPrunedAt); ok && r.now.Sub(last) < devopsPruneEvery {
		return nil
	}
	cutoff := r.now.Add(-time.Duration(max(1, r.t.DevOps.RetentionDays)) * 24 * time.Hour)
	if _, err := r.t.Store.PruneDevOps(ctx, cutoff); err != nil {
		return fmt.Errorf("prune: %w", err)
	}
	r.rs.LastPrunedAt = r.now.Format(time.RFC3339)
	return nil
}

// collect polls Layer 1 and persists what it found. It returns the level wake
// once the source has failed devopsSourceDownAfter polls in a row.
func (r *devopsRun) collect(ctx context.Context) (WakeException, bool) {
	if r.flow.Source == nil {
		return WakeException{}, false
	}
	col, err := r.flow.Source.Collect(ctx, r.t, r.now)
	if err == nil {
		err = r.persist(ctx, col)
	}
	if err == nil {
		r.rs.SourceFailures = 0
		return WakeException{}, false
	}
	r.rs.SourceFailures++
	logf(r.env, "devops: %s: collect: %v", r.t.Repo, err)
	if r.rs.SourceFailures < devopsSourceDownAfter {
		return WakeException{}, false
	}
	return WakeException{
		Kind:     DevOpsWakeSourceUnavailable,
		Severity: WakeEscalate,
		Repo:     r.t.Repo,
		Target:   r.t.Repo,
		Summary:  fmt.Sprintf("DevOps CI source for %s failed %d polls in a row", r.t.Repo, r.rs.SourceFailures),
		Facts: map[string]any{
			"client": r.t.ClientID, "consecutive_failures": r.rs.SourceFailures,
			"error": scrubReason(err.Error()), "needs_human": true,
		},
		DedupKey: strings.Join([]string{DevOpsFlowName, DevOpsWakeSourceUnavailable, r.t.Repo}, "|"),
	}, true
}

func (r *devopsRun) persist(ctx context.Context, col DevOpsCollection) error {
	for _, run := range col.Runs {
		run.HubRepoID = r.t.HubRepoID
		if run.IngestedAt.IsZero() {
			run.IngestedAt = r.now
		}
		if err := r.t.Store.UpsertDevOpsRun(ctx, run); err != nil {
			return fmt.Errorf("store run: %w", err)
		}
		if m := r.flow.Metrics; m != nil {
			m.RecordEvent(ctx, DevOpsRunEvent(r.t.Repo, run))
		}
	}
	for i := range col.Jobs {
		col.Jobs[i].HubRepoID = r.t.HubRepoID
	}
	if len(col.Jobs) > 0 {
		if err := r.t.Store.UpsertDevOpsJobs(ctx, col.Jobs); err != nil {
			return fmt.Errorf("store jobs: %w", err)
		}
	}
	return nil
}

// load reads the bounded history the scorers work on.
func (r *devopsRun) load(ctx context.Context) error {
	since := r.now.Add(-devopsHistoryDays * 24 * time.Hour)
	runs, err := r.t.Store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{
		HubRepoID: r.t.HubRepoID, Branch: r.t.SLO.DefaultBranch.Value, Since: since, Limit: devopsMaxRuns,
	})
	if err != nil {
		return fmt.Errorf("list runs: %w", err)
	}
	r.runs = runs
	slices.SortStableFunc(r.runs, func(a, b hubstore.DevOpsRun) int {
		if c := a.CompletedAt.Compare(b.CompletedAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.RunID, b.RunID); c != 0 {
			return c
		}
		return a.Attempt - b.Attempt
	})
	if r.tests, err = r.t.Store.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{
		HubRepoID: r.t.HubRepoID, Since: since, Limit: devopsMaxTests,
	}); err != nil {
		return fmt.Errorf("list tests: %w", err)
	}
	slices.SortStableFunc(r.tests, func(a, b hubstore.DevOpsTest) int {
		if c := a.RecordedAt.Compare(b.RecordedAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.Suite, b.Suite); c != 0 {
			return c
		}
		if c := strings.Compare(a.TestName, b.TestName); c != 0 {
			return c
		}
		if c := strings.Compare(a.RunID, b.RunID); c != 0 {
			return c
		}
		return a.Attempt - b.Attempt
	})
	return nil
}

// succeeded reports whether a run's timing is representative: a failed or
// cancelled run ends early and would read as a speed-up.
func succeeded(run hubstore.DevOpsRun) bool { return run.Conclusion == devops.ConclusionSuccess }

func secondsToMS(seconds int) float64 { return float64(seconds) * 1000 }

// cpdOptions applies the [supervisor.devops] sensitivity bounds over the
// per-kind defaults; a zero bound keeps the default.
func (r *devopsRun) cpdOptions(kind string) devops.CPDOptions {
	o := devops.DefaultCPDOptions(kind)
	c := r.t.DevOps
	if c.CPDWindowSize > 0 {
		o.WindowSize = c.CPDWindowSize
	}
	if c.CPDMinSamples > 0 {
		o.MinSegmentSize = c.CPDMinSamples
	}
	if c.CPDMaxPValue > 0 {
		o.MaxPValue = c.CPDMaxPValue
	}
	if c.CPDMinRelativeDelta > 0 {
		o.MinRelativeDelta = c.CPDMinRelativeDelta
	}
	if c.CPDMinAbsoluteMS > 0 && kind != devops.KindCacheHit {
		o.MinAbsoluteDelta = c.CPDMinAbsoluteMS
	}
	return o
}

// devopsSeries is one commit-ordered series with how to score and wake it.
type devopsSeries struct {
	series devops.Series
	opts   devops.CPDOptions
	// sloLimit is the SLO bound in series units, 0 when none.
	sloLimit   float64
	wake       string
	needsHuman bool
	// ms is whether values are milliseconds (else a 0..1 ratio).
	ms bool
}

// buildSeries derives every series this tick scores from the loaded history.
func (r *devopsRun) buildSeries() []devopsSeries {
	var out []devopsSeries
	byWorkflow := map[string][]hubstore.DevOpsRun{}
	for _, run := range r.runs {
		if succeeded(run) {
			byWorkflow[run.Workflow] = append(byWorkflow[run.Workflow], run)
		}
	}
	for _, wf := range boundedKeys(byWorkflow) {
		runs := byWorkflow[wf]
		lim := r.workflowLimits(wf)
		lat := devops.Series{Repo: r.t.Repo, Kind: devops.KindCILatency, Subject: wf}
		que := devops.Series{Repo: r.t.Repo, Kind: devops.KindCIQueue, Subject: wf}
		cache := devops.Series{Repo: r.t.Repo, Kind: devops.KindCacheHit, Subject: wf}
		for _, run := range runs {
			at := run.CompletedAt
			lat.Samples = append(lat.Samples, devops.Sample{CommitSHA: run.HeadSHA, RunID: run.RunID, Timestamp: at, Value: float64(devops.RunMS(run.DurationMS, run.QueueMS))})
			que.Samples = append(que.Samples, devops.Sample{CommitSHA: run.HeadSHA, RunID: run.RunID, Timestamp: at, Value: float64(max(0, run.QueueMS))})
			if run.CacheHit != nil {
				v := 0.0
				if *run.CacheHit {
					v = 1
				}
				cache.Samples = append(cache.Samples, devops.Sample{CommitSHA: run.HeadSHA, RunID: run.RunID, Timestamp: at, Value: v})
			}
		}
		out = append(out,
			devopsSeries{series: lat, opts: r.cpdOptions(lat.Kind), sloLimit: max(lim.p90, lim.p50), wake: DevOpsWakeCILatency, ms: true},
			// Queue wait is runner congestion, not a code change.
			devopsSeries{series: que, opts: r.cpdOptions(que.Kind), sloLimit: lim.queueP90, wake: DevOpsWakeCILatency, needsHuman: true, ms: true},
			devopsSeries{series: cache, opts: r.cpdOptions(cache.Kind), sloLimit: lim.minCache, wake: DevOpsWakeCacheCollapse},
		)
	}
	return append(out, r.testSeries()...)
}

// testSeries builds the Layer 2 suite-duration and slowest-test series.
func (r *devopsRun) testSeries() []devopsSeries {
	type execKey struct {
		suite, run string
		attempt    int
	}
	suites := map[string]map[execKey]*devops.Sample{}
	perTest := map[string][]devops.Sample{}
	for _, tc := range r.tests {
		if tc.Status == devops.StatusSkip {
			continue
		}
		k := execKey{tc.Suite, tc.RunID, tc.Attempt}
		if suites[tc.Suite] == nil {
			suites[tc.Suite] = map[execKey]*devops.Sample{}
		}
		smp := suites[tc.Suite][k]
		if smp == nil {
			smp = &devops.Sample{CommitSHA: tc.HeadSHA, RunID: tc.RunID}
			suites[tc.Suite][k] = smp
		}
		smp.Value += float64(tc.DurationMS)
		if tc.RecordedAt.After(smp.Timestamp) {
			smp.Timestamp = tc.RecordedAt
		}
		if tc.Status == devops.StatusPass {
			name := tc.Suite + "/" + devops.TestCase{Package: tc.PackageName, Name: tc.TestName}.QualifiedName()
			perTest[name] = append(perTest[name], devops.Sample{CommitSHA: tc.HeadSHA, RunID: tc.RunID, Timestamp: tc.RecordedAt, Value: float64(tc.DurationMS)})
		}
	}
	var out []devopsSeries
	for _, suite := range boundedKeys(suites) {
		s := devops.Series{Repo: r.t.Repo, Kind: devops.KindSuiteLatency, Subject: suite}
		for _, smp := range suites[suite] {
			s.Samples = append(s.Samples, *smp)
		}
		sortSamples(s.Samples)
		out = append(out, devopsSeries{series: s, opts: r.cpdOptions(s.Kind), sloLimit: secondsToMS(r.suiteLimits(suite).p90), wake: DevOpsWakeTestLatency, ms: true})
	}
	// Only the slowest tests with enough history are worth a series.
	minSamples := max(10, 2*r.cpdOptions(devops.KindTestLatency).MinSegmentSize)
	type ranked struct {
		name string
		mean float64
	}
	var tests []ranked
	for name, smps := range perTest {
		if len(smps) < minSamples {
			continue
		}
		var sum float64
		for _, s := range smps {
			sum += s.Value
		}
		tests = append(tests, ranked{name, sum / float64(len(smps))})
	}
	slices.SortFunc(tests, func(a, b ranked) int {
		if a.mean != b.mean {
			if a.mean > b.mean {
				return -1
			}
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, t := range tests[:min(len(tests), devopsMaxTestSeries)] {
		s := devops.Series{Repo: r.t.Repo, Kind: devops.KindTestLatency, Subject: t.name, Samples: perTest[t.name]}
		sortSamples(s.Samples)
		out = append(out, devopsSeries{series: s, opts: r.cpdOptions(s.Kind), wake: DevOpsWakeTestLatency, ms: true})
	}
	return out
}

func sortSamples(s []devops.Sample) {
	slices.SortStableFunc(s, func(a, b devops.Sample) int {
		if c := a.Timestamp.Compare(b.Timestamp); c != 0 {
			return c
		}
		return strings.Compare(a.RunID, b.RunID)
	})
}

// boundedKeys returns up to devopsMaxSubjects map keys in name order.
func boundedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys[:min(len(keys), devopsMaxSubjects)]
}

// wfLimits are one workflow's effective SLO bounds: its own over the repo's.
// Latencies are milliseconds; zero is unset.
type wfLimits struct{ p50, p90, queueP90, minCache float64 }

func (r *devopsRun) workflowLimits(wf string) wfLimits {
	d := r.t.SLO
	l := wfLimits{secondsToMS(d.CIWallP50Seconds.Value), secondsToMS(d.CIWallP90Seconds.Value), secondsToMS(d.CIQueueP90Seconds.Value), d.MinCacheHitRatio.Value}
	if w, ok := d.Workflows[wf]; ok {
		if w.Value.WallP50Seconds != nil {
			l.p50 = secondsToMS(*w.Value.WallP50Seconds)
		}
		if w.Value.WallP90Seconds != nil {
			l.p90 = secondsToMS(*w.Value.WallP90Seconds)
		}
		if w.Value.QueueP90Seconds != nil {
			l.queueP90 = secondsToMS(*w.Value.QueueP90Seconds)
		}
		if w.Value.MinCacheHitRatio != nil {
			l.minCache = *w.Value.MinCacheHitRatio
		}
	}
	return l
}

// suiteLims are one suite's bounds in seconds; zero is unset.
type suiteLims struct {
	maxDuration, p90 int
	maxFlakeRate     float64
}

func (r *devopsRun) suiteLimits(suite string) suiteLims {
	var l suiteLims
	if s, ok := r.t.SLO.Suites[suite]; ok {
		if s.Value.MaxDurationSeconds != nil {
			l.maxDuration = *s.Value.MaxDurationSeconds
		}
		if s.Value.P90Seconds != nil {
			l.p90 = *s.Value.P90Seconds
		}
		if s.Value.MaxFlakeRate != nil {
			l.maxFlakeRate = *s.Value.MaxFlakeRate
		}
	}
	return l
}

// detect runs change-point detection over every series, persists new
// regressions, resolves recovered ones, and queues a candidate for every
// open regression.
func (r *devopsRun) detect(ctx context.Context) error {
	existing, err := r.t.Store.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: r.t.HubRepoID})
	if err != nil {
		return fmt.Errorf("list regressions: %w", err)
	}
	r.known = make(map[string]hubstore.DevOpsRegression, len(existing))
	for _, reg := range existing {
		r.known[reg.Fingerprint] = reg
	}
	var errs []error
	byKey := map[string]devopsSeries{}
	for _, s := range r.series {
		byKey[s.series.Kind+"\x00"+s.series.Subject] = s
	}
	// Recovery first: a regression that has healed must not wake again.
	for fp, reg := range r.known {
		s, ok := byKey[reg.Kind+"\x00"+reg.Subject]
		if reg.Status != "open" || !ok {
			continue
		}
		healed, err := devops.IsRecovered(devops.OpenRegression{FirstBadSHA: reg.FirstBadSHA, BeforeValue: reg.BeforeValue}, s.series, s.opts, s.sloLimit)
		if err != nil || !healed {
			continue
		}
		if err := r.t.Store.ResolveDevOpsRegression(ctx, reg.RegressionID, r.now); err != nil {
			errs = append(errs, fmt.Errorf("resolve regression: %w", err))
			continue
		}
		reg.Status = "resolved"
		r.known[fp] = reg
	}
	for _, s := range r.series {
		cps, err := devops.DetectRegressions(s.series, s.opts)
		if err != nil {
			logf(r.env, "devops: %s: %s %s: %v", r.t.Repo, s.series.Kind, s.series.Subject, err)
			continue
		}
		for _, cp := range cps {
			if err := r.observe(ctx, s, cp); err != nil {
				errs = append(errs, err)
			}
		}
	}
	for _, reg := range r.known {
		if reg.Status == "open" {
			r.openRegs++
		}
	}
	return errors.Join(errs...)
}

// observe persists one confirmed change point and queues its wake candidate.
// A regression that is already resolved or suppressed is left alone.
func (r *devopsRun) observe(ctx context.Context, s devopsSeries, cp devops.ChangePoint) error {
	reg, seen := r.known[cp.Fingerprint]
	if seen && reg.Status != "open" {
		return nil
	}
	if !seen {
		// A change point that already healed inside the window (first
		// enable, a restart gap) is history, not an incident.
		if healed, err := devops.IsRecovered(devops.OpenRegression{FirstBadSHA: cp.FirstBadSHA, BeforeValue: cp.BeforeMean}, s.series, s.opts, s.sloLimit); err == nil && healed {
			return nil
		}
		reg = hubstore.DevOpsRegression{
			RegressionID: r.t.HubRepoID + ":" + cp.Fingerprint, HubRepoID: r.t.HubRepoID,
			Fingerprint: cp.Fingerprint, Kind: cp.Kind, Subject: cp.Subject, Status: "open",
			Severity: cp.Severity, FirstBadSHA: cp.FirstBadSHA, LastGoodSHA: cp.LastGoodSHA,
			FirstBadRunID: cp.FirstBadRunID, BeforeValue: cp.BeforeMean, AfterValue: cp.AfterMean,
			DeltaPct: cp.DeltaPct, PValue: cp.PValue, DetectedAt: r.now,
		}
		if s.ms {
			// Minutes the shift has cost since the first bad commit.
			reg.WastedMinutes = max(0, cp.AfterMean-cp.BeforeMean) * float64(len(s.series.Samples)-cp.Index) / 60000
		}
		detail, _ := json.Marshal(map[string]any{
			"before_p50": cp.BeforeP50, "after_p50": cp.AfterP50, "direction": cp.Direction,
			"first_bad_at": cp.FirstBadAt.UTC().Format(time.RFC3339),
		})
		reg.DetailJSON = string(detail)
	}
	reg.LastSeenAt = r.now
	if err := r.t.Store.UpsertDevOpsRegression(ctx, reg); err != nil {
		return fmt.Errorf("store regression: %w", err)
	}
	r.known[cp.Fingerprint] = reg
	if !seen {
		if m := r.flow.Metrics; m != nil {
			m.RecordEvent(ctx, telemetry.DevOpsEvent{Repo: r.t.Repo, Signal: cp.Kind, RegressionsDetect: 1})
		}
	}
	unit, scale := "s", 1000.0
	if !s.ms {
		unit, scale = "ratio", 1
	}
	facts := map[string]any{
		"series": cp.Kind, "subject": cp.Subject, "unit": unit, "status": reg.Status,
		"first_bad_sha": cp.FirstBadSHA, "last_good_sha": cp.LastGoodSHA, "first_bad_run_id": cp.FirstBadRunID,
		"before_mean": cp.BeforeMean / scale, "after_mean": cp.AfterMean / scale,
		"before_p50": cp.BeforeP50 / scale, "after_p50": cp.AfterP50 / scale,
		"delta_pct": cp.DeltaPct, "p_value": cp.PValue, "severity": cp.Severity,
		"wasted_minutes": reg.WastedMinutes,
	}
	r.cands = append(r.cands, devopsCandidate{
		kind: s.wake, fingerprint: cp.Fingerprint, critical: cp.Severity == devops.SeverityCritical,
		needsHuman: s.needsHuman, facts: facts, guardTexts: []string{cp.Kind, cp.Subject}, firstBadSHA: cp.FirstBadSHA,
		summary: fmt.Sprintf("%s regression on %s: p50 %s -> %s (%+.0f%%), first bad %s, last good %s",
			cp.Kind, cp.Subject, fmtSeries(cp.BeforeP50, s.ms), fmtSeries(cp.AfterP50, s.ms), cp.DeltaPct, cp.FirstBadSHA, cp.LastGoodSHA),
	})
	return nil
}

func fmtSeries(v float64, isMS bool) string {
	if isMS {
		return strconv.FormatFloat(v/1000, 'f', 1, 64) + "s"
	}
	return strconv.FormatFloat(v*100, 'f', 0, 64) + "%"
}

// sloCandidate queues a candidate for a breached SLO. A latency SLO is chronic
// after two consecutive breaching ticks or once its error budget is gone; a
// scalar limit has no streak and wakes at once.
func (r *devopsRun) sloCandidate(kind string, res devops.SLOResult, chronicOnly, needsHuman bool, facts map[string]any) {
	fp := devops.Fingerprint(r.t.Repo, "slo_"+res.Indicator, res.Subject, "")
	if res.Insufficient || !res.Breached {
		delete(r.rs.Streaks, fp)
		return
	}
	r.rs.Streaks[fp]++
	streak := r.rs.Streaks[fp]
	exhausted := res.ErrorBudgetRemaining <= 0
	if chronicOnly && streak < 2 && !exhausted {
		return
	}
	if facts == nil {
		facts = map[string]any{}
	}
	facts["indicator"], facts["subject"] = res.Indicator, res.Subject
	facts["samples"], facts["breach_streak"], facts["reasons"] = res.Samples, streak, res.Reasons
	facts["compliance_ratio"], facts["error_budget_remaining"] = res.ComplianceRatio, res.ErrorBudgetRemaining
	r.cands = append(r.cands, devopsCandidate{
		kind: kind, fingerprint: fp, critical: exhausted, needsHuman: needsHuman, facts: facts,
		guardTexts: []string{res.Indicator, res.Subject},
		summary: fmt.Sprintf("SLO %s breached on %s (%s), compliance %.2f, error budget %.2f, %d consecutive ticks",
			res.Indicator, res.Subject, strings.Join(res.Reasons, "+"), res.ComplianceRatio, res.ErrorBudgetRemaining, streak),
	})
}

// scoreSLOs evaluates the rolling SLOs of every workflow and suite.
func (r *devopsRun) scoreSLOs() {
	d := r.t.SLO
	target := d.MinSLOComplianceRatio.Value
	now := r.now
	byWorkflow := map[string][]devops.RunRecord{}
	for _, run := range r.runs {
		if succeeded(run) {
			byWorkflow[run.Workflow] = append(byWorkflow[run.Workflow], runRecord(run))
		}
	}
	eval := func(t devops.SLOTarget, obs []devops.SLOObservation, kind string, needsHuman bool) {
		res, err := devops.EvaluateSLO(t, obs, now, devops.DefaultSLOWindow)
		if err != nil {
			logf(r.env, "devops: %s: slo %s %s: %v", r.t.Repo, t.Indicator, t.Subject, err)
			return
		}
		r.slos = append(r.slos, res)
		r.noteTarget(t.Indicator, t.Subject, devopsTargetSeconds(t))
		r.sloCandidate(kind, res, true, needsHuman, map[string]any{"p50_seconds": res.P50 / 1000, "p90_seconds": res.P90 / 1000})
	}
	for _, wf := range boundedKeys(byWorkflow) {
		lim := r.workflowLimits(wf)
		run, queue := devops.SplitQueue(byWorkflow[wf])
		if lim.p50 > 0 || lim.p90 > 0 {
			// EventMax and TargetCompliance stay unset so the engine derives
			// the objective from the percentile (0.90 for P90Max, 0.50 for
			// P50Max); forcing the default ratio would turn a p90 bound
			// into a p95 one.
			eval(devops.SLOTarget{Indicator: devops.IndicatorCIWall, Subject: wf, P50Max: lim.p50, P90Max: lim.p90}, run, DevOpsWakeSLOBudget, false)
		}
		if lim.queueP90 > 0 {
			// Runner congestion is an infrastructure issue for a human.
			eval(devops.SLOTarget{Indicator: devops.IndicatorCIQueue, Subject: wf, P90Max: lim.queueP90}, queue, DevOpsWakeSLOBudget, true)
		}
		if lim.minCache > 0 {
			eval(devops.SLOTarget{Indicator: devops.IndicatorCacheHit, Subject: wf, MinRatio: lim.minCache}, devops.CacheObservations(byWorkflow[wf]), DevOpsWakeSLOBudget, false)
		}
	}
	suites := map[string][]devops.SLOObservation{}
	for _, s := range r.suiteSeries() {
		suites[s.Subject] = s.obs
	}
	for _, suite := range boundedKeys(suites) {
		lim := r.suiteLimits(suite)
		if lim.p90 == 0 && lim.maxDuration == 0 {
			continue
		}
		t := devops.SLOTarget{Indicator: devops.IndicatorTestSuite, Subject: suite, P90Max: secondsToMS(lim.p90), EventMax: secondsToMS(lim.maxDuration)}
		if lim.maxDuration > 0 {
			t.TargetCompliance = target
		}
		eval(t, suites[suite], DevOpsWakeSLOBudget, false)
	}
}

type suiteObs struct {
	Subject string
	obs     []devops.SLOObservation
}

// suiteSeries is each suite's per-execution duration as SLO observations.
func (r *devopsRun) suiteSeries() []suiteObs {
	var out []suiteObs
	for _, s := range r.series {
		if s.series.Kind != devops.KindSuiteLatency {
			continue
		}
		o := suiteObs{Subject: s.series.Subject}
		for _, smp := range s.series.Samples {
			o.obs = append(o.obs, devops.SLOObservation{At: smp.Timestamp, Value: smp.Value})
		}
		out = append(out, o)
	}
	return out
}

func runRecord(run hubstore.DevOpsRun) devops.RunRecord {
	return devops.RunRecord{
		RunID: run.RunID, Attempt: run.Attempt, Workflow: run.Workflow, Branch: run.Branch, HeadSHA: run.HeadSHA,
		Conclusion: run.Conclusion, CompletedAt: run.CompletedAt, DurationMS: run.DurationMS, QueueMS: run.QueueMS, CacheHit: run.CacheHit,
	}
}

// scoreFlakes scores the last SLO window's reruns and flaky tests against the
// flake rate and waste limits.
func (r *devopsRun) scoreFlakes() {
	d := r.t.SLO
	since := r.now.Add(-devops.DefaultSLOWindow)
	var recs []devops.RunRecord
	runMS := map[string]int64{}
	for _, run := range r.runs {
		if run.CompletedAt.After(since) {
			recs = append(recs, runRecord(run))
			runMS[run.RunID+"#"+strconv.Itoa(run.Attempt)] = run.DurationMS
		}
	}
	var tests []devops.TestRecord
	for _, tc := range r.tests {
		if !tc.RecordedAt.After(since) {
			continue
		}
		tests = append(tests, devops.TestRecord{
			RunID: tc.RunID, Attempt: tc.Attempt, HeadSHA: tc.HeadSHA, RunDurationMS: runMS[tc.RunID+"#"+strconv.Itoa(tc.Attempt)],
			Test: devops.TestCase{Suite: tc.Suite, Name: tc.TestName, Package: tc.PackageName, Status: tc.Status, DurationMS: tc.DurationMS, RetryCount: tc.RetryCount},
		})
	}
	rep := devops.ScoreFlakes(recs, tests, devops.FlakeOptions{MaxOffenders: 5})
	r.flakes = &rep
	offenders := make([]map[string]any, 0, len(rep.Offenders))
	for _, o := range rep.Offenders {
		offenders = append(offenders, map[string]any{"suite": o.Suite, "test": devops.TestCase{Package: o.Package, Name: o.Name}.QualifiedName(), "flake_rate": o.FlakeRate, "wasted_minutes": o.WastedMinutes})
	}
	flake := func(res devops.SLOResult, observed, limit float64) {
		r.sloCandidate(DevOpsWakeFlakeWaste, res, false, false, map[string]any{
			"observed": observed, "limit": limit, "rerun_rate": rep.RerunRate, "flake_rate": rep.FlakeRate,
			"wasted_minutes": rep.TotalWastedMinutes(), "offenders": offenders,
		})
	}
	scalar := func(indicator, subject string, observed, limit float64, enough bool) {
		res := devops.EvaluateScalarSLO(indicator, subject, observed, limit)
		res.Insufficient = !enough
		r.slos = append(r.slos, res)
		flake(res, observed, limit)
	}
	if limit := float64(d.MaxFlakeWasteMinutesPerWeek.Value); limit > 0 {
		scalar(devops.IndicatorFlakeWaste, "repo", rep.TotalWastedMinutes(), limit, true)
	}
	if limit := d.MaxFlakeRate.Value; limit > 0 {
		scalar(devops.IndicatorFlakeRate, "repo", rep.FlakeRate, limit, rep.TestExecutions >= devopsMinFlakeExecutions)
	}
	for _, s := range rep.Suites {
		if limit := r.suiteLimits(s.Suite).maxFlakeRate; limit > 0 {
			scalar(devops.IndicatorFlakeRate, "suite:"+s.Suite, s.FlakeRate, limit, s.Executions >= devopsMinFlakeExecutions)
		}
	}
	for _, w := range rep.Workflows {
		if wf, ok := d.Workflows[w.Workflow]; ok && wf.Value.MaxFlakeRate != nil {
			scalar(devops.IndicatorFlakeRate, "workflow:"+w.Workflow, w.RerunRate, *wf.Value.MaxFlakeRate, w.Runs >= devopsMinRuns)
		}
	}
}

// scoreFactory scores Layer 3 delivery velocity against its limits.
func (r *devopsRun) scoreFactory(ctx context.Context) {
	d := r.t.SLO
	if r.flow.Factory == nil || (d.MaxCIMergeWaitP90Seconds.Value == 0 && d.MaxBuildWallP90Seconds.Value == 0) {
		return
	}
	v, err := r.flow.Factory.Velocity(ctx, r.t, r.now)
	if err != nil {
		logf(r.env, "devops: %s: factory velocity: %v", r.t.Repo, err)
		return
	}
	r.factory = &v
	for _, c := range []struct {
		indicator       string
		observed, limit float64
	}{
		{devops.IndicatorFactoryCIWait, v.CIMergeWaitP90Seconds, float64(d.MaxCIMergeWaitP90Seconds.Value)},
		{devops.IndicatorFactoryBuildWall, v.BuildWallP90Seconds, float64(d.MaxBuildWallP90Seconds.Value)},
	} {
		res := devops.EvaluateScalarSLO(c.indicator, "factory", c.observed, c.limit)
		res.Insufficient = v.Samples < devopsMinRuns
		r.slos = append(r.slos, res)
		r.noteTarget(c.indicator, "factory", c.limit)
		r.sloCandidate(DevOpsWakeFactoryVelocity, res, false, false, map[string]any{
			"observed_seconds": c.observed, "limit_seconds": c.limit, "retry_waste_ratio": v.RetryWasteRatio, "drains": v.Samples,
		})
	}
}

// gate applies the per-fingerprint cooldown, the open-bead cap and the
// never_unattended guardrail to the candidates and builds the wakes.
func (r *devopsRun) gate(ctx context.Context) ([]WakeException, error) {
	if len(r.cands) == 0 {
		return nil, nil
	}
	cfg := r.t.DevOps
	var errs []error
	open := cfg.MaxOpenBeadsPerRepo // fail closed: unknown counts as full
	if r.flow.Beads == nil {
		open = 0
	} else if n, err := r.flow.Beads.OpenVelocityBeads(ctx, r.t); err != nil {
		errs = append(errs, fmt.Errorf("count open velocity beads: %w", err))
	} else {
		open = n
	}
	r.openBeads = open
	cooldown := time.Duration(max(1, cfg.CooldownHours)) * time.Hour
	// Cooldown and the never_unattended guard are per candidate, so they run
	// before same-commit candidates fold: a folded candidate must neither
	// revive a cooled-down fingerprint nor shed its guardrail.
	live := r.cands[:0:0]
	for _, c := range r.cands {
		if at, ok := parseTime(r.rs.Cooldowns[c.fingerprint]); ok && r.now.Sub(at) < cooldown {
			continue
		}
		c.needsHuman = c.needsHuman || devopsGuardHit(r.guard, append([]string{c.kind}, c.guardTexts...)...) != ""
		live = append(live, c)
	}
	r.cands = mergeSameCommit(live)
	slices.SortStableFunc(r.cands, func(a, b devopsCandidate) int {
		if a.critical != b.critical {
			if a.critical {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.kind, b.kind); c != 0 {
			return c
		}
		return strings.Compare(a.fingerprint, b.fingerprint)
	})
	var wakes []WakeException
	filed := 0
	for _, c := range r.cands {
		if len(wakes) >= devopsMaxWakes {
			break
		}
		hit := devopsGuardHit(r.guard, append([]string{c.kind}, c.guardTexts...)...)
		human := c.needsHuman || hit != ""
		if !human && open+filed >= cfg.MaxOpenBeadsPerRepo {
			logf(r.env, "devops: %s: %s suppressed at the open-bead cap", r.t.Repo, c.fingerprint)
			continue
		}
		if !human {
			filed++
		}
		for _, fp := range append([]string{c.fingerprint}, c.related...) {
			r.rs.Cooldowns[fp] = r.now.Format(time.RFC3339)
		}
		wakes = append(wakes, r.wake(c, human, hit, open))
	}
	return wakes, errors.Join(errs...)
}

// mergeSameCommit folds change points of one wake kind that the engine
// attributes to the same commit into the first of them: a slow suite and its
// slow tests share one cause and need one diagnosis, not one wake each.
func mergeSameCommit(cands []devopsCandidate) []devopsCandidate {
	type group struct {
		kind, sha string
		human     bool
	}
	first := map[group]int{}
	var out []devopsCandidate
	for _, c := range cands {
		if c.firstBadSHA == "" {
			out = append(out, c)
			continue
		}
		g := group{c.kind, c.firstBadSHA, c.needsHuman}
		i, ok := first[g]
		if !ok {
			first[g] = len(out)
			out = append(out, c)
			continue
		}
		p := &out[i]
		p.related = append(p.related, c.fingerprint)
		p.critical = p.critical || c.critical
		p.guardTexts = append(p.guardTexts, c.guardTexts...)
		if subjects, _ := p.facts["related_subjects"].([]string); len(subjects) < devopsMaxTestSeries {
			subject, _ := c.facts["subject"].(string)
			p.facts["related_subjects"] = append(subjects, subject)
		}
	}
	return out
}

// wake builds the bounded exception. The drain policy is decided here, in Go:
// a needs_human exception is bead-only and the LLM never drains it.
func (r *devopsRun) wake(c devopsCandidate, human bool, hit string, open int) WakeException {
	cfg := r.t.DevOps
	mode := cfg.DrainMode
	if mode == "" {
		mode = config.AlertDrainAuto
	}
	if human {
		mode = config.AlertDrainBeadOnly
	}
	facts := map[string]any{
		"client": r.t.ClientID, "hub_repo_id": r.t.HubRepoID, "bead_label": DevOpsBeadLabel,
		"needs_human": human, "drain_mode": mode, "never_unattended": r.guard,
		"open_devops_beads": open, "max_open_beads": cfg.MaxOpenBeadsPerRepo,
		"cooldown_hours": cfg.CooldownHours,
	}
	for k, v := range c.facts {
		facts[k] = v
	}
	if hit != "" {
		facts["never_unattended_hit"] = hit
	}
	if cfg.MaxDrainPriority != nil {
		facts["max_drain_priority"] = *cfg.MaxDrainPriority
	}
	if cfg.ParentEpic != "" {
		facts["parent_epic"] = cfg.ParentEpic
	}
	sev := WakeActionable
	if human {
		sev = WakeEscalate
	}
	return WakeException{
		Kind: c.kind, Severity: sev, Repo: r.t.Repo, Target: c.fingerprint, Summary: c.summary, Facts: facts,
		// The cooldown already deduplicates; the tick time keeps the
		// registry from also suppressing a deliberate re-wake.
		DedupKey: strings.Join([]string{DevOpsFlowName, c.kind, r.t.Repo, c.fingerprint, strconv.FormatInt(r.now.Unix(), 10)}, "|"),
	}
}

// devopsGuardHit returns the first never_unattended token that is a word of
// any text, or "".
func devopsGuardHit(tokens []string, texts ...string) string {
	words := map[string]bool{}
	for _, t := range texts {
		for _, w := range strings.FieldsFunc(strings.ToLower(t), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			words[w] = true
		}
	}
	for _, tok := range tokens {
		if tok != "" && words[strings.ToLower(tok)] {
			return tok
		}
	}
	return ""
}

// noteTarget remembers an SLO's bound in seconds for its slo.target gauge.
func (r *devopsRun) noteTarget(indicator, subject string, seconds float64) {
	if seconds <= 0 {
		return
	}
	if r.sloTargets == nil {
		r.sloTargets = map[string]float64{}
	}
	r.sloTargets[devopsSLOKey(indicator, subject)] = seconds
}

// record emits the tick's gauges. Counters were recorded as they happened.
func (r *devopsRun) record(ctx context.Context, wakes int) {
	m := r.flow.Metrics
	if m == nil {
		return
	}
	f64 := func(v float64) *float64 { return &v }
	// Every SLO verdict is a slo.* series keyed by its kind; its bound is
	// configuration, so it is recorded even while samples are insufficient.
	for _, res := range r.slos {
		snap := telemetry.DevOpsSnapshot{Repo: r.t.Repo, SLOKind: res.Indicator}
		devopsSLOScope(&snap, res.Indicator, res.Subject)
		if sec, ok := r.sloTargets[devopsSLOKey(res.Indicator, res.Subject)]; ok {
			snap.SLOTargetSec = f64(sec)
		}
		if !res.Insufficient {
			snap.SLOComplianceRatio, snap.SLOErrorBudgetRemaining = f64(res.ComplianceRatio), f64(res.ErrorBudgetRemaining)
			if res.Indicator == devops.IndicatorCacheHit {
				snap.CICacheHitRatio = f64(res.Ratio)
			}
		}
		if snap.SLOTargetSec == nil && snap.SLOComplianceRatio == nil {
			continue
		}
		m.RecordSnapshot(ctx, snap)
	}
	open, beads := int64(r.openRegs), int64(r.openBeads)
	repo := telemetry.DevOpsSnapshot{Repo: r.t.Repo, RegressionsOpen: &open, SelfHealOpenBeads: &beads}
	if f := r.factory; f != nil {
		repo.FactoryCIMergeWaitP90, repo.FactoryBuildWallP90, repo.FactoryRetryWasteRatio = &f.CIMergeWaitP90Seconds, &f.BuildWallP90Seconds, &f.RetryWasteRatio
	}
	if fr := r.flakes; fr != nil {
		// The rolling SLO-window waste: a gauge, so it falls as waste ages out.
		repo.FlakeWasteMin = f64(fr.TotalWastedMinutes())
		for _, s := range fr.Suites[:min(len(fr.Suites), devopsMaxSubjects)] {
			if s.Executions > 0 {
				m.RecordSnapshot(ctx, telemetry.DevOpsSnapshot{Repo: r.t.Repo, Suite: s.Suite, TestFlakeRate: f64(s.FlakeRate)})
			}
		}
	}
	m.RecordSnapshot(ctx, repo)
	if wakes > 0 {
		m.RecordEvent(ctx, telemetry.DevOpsEvent{Repo: r.t.Repo, Signal: "wake", SelfHealWakes: int64(wakes)})
	}
}
