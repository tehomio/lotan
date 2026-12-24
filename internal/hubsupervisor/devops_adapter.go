// Server adapters of the deterministic DevOps velocity flow
// (supervisorflows.DevOpsFlow): its hub_flow_state persistence, the Layer 1
// GitHub Actions source over the server forge, the Layer 3 factory velocity
// read from hub_leases and hub_drains, the open devops-velocity bead count
// from the Dolt trackers, the committable lifecycle [devops] SLOs read from
// the bare mirrors, the per-repository ingest secrets, and the OTel recorder.

package hubsupervisor

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	// devopsStateKey is the DevOps flow's single hub_flow_state row.
	devopsStateKey = "state"
	// MaxLifecycleTOMLBytes caps the .agents/lifecycle.toml blob read from a
	// bare mirror; a larger file is refused without being read.
	MaxLifecycleTOMLBytes = 64 << 10
	// lifecyclePath is where a repository commits its lifecycle policy.
	lifecyclePath = ".agents/lifecycle.toml"
	// DefaultDevOpsSLOCacheTTL is how long a mirror-read SLO table is reused.
	DefaultDevOpsSLOCacheTTL = 5 * time.Minute
	// DefaultMaxAPICallsPerTick bounds the GitHub calls one repository's
	// Layer 1 poll makes per tick.
	DefaultMaxAPICallsPerTick = 100
	// devopsHistoryRuns bounds the stored runs a poll dedupes against.
	devopsHistoryRuns = 5000
	// leaseOutcomeCompleted starts the release_reason of a lease whose worker
	// reported the bead completed (hubdispatch.OutcomeCompleted).
	leaseOutcomeCompleted = "completed"
)

// devopsBranch accepts a plain branch name for origin/<branch>:<path>.
var devopsBranch = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// ---- state ----

// HubDevOpsStateStore persists the DevOps flow's JSON state in hub_flow_state
// under flow_name = "devops".
type HubDevOpsStateStore struct {
	Store FlowStateStore
}

var _ supervisorflows.DevOpsStateStore = (*HubDevOpsStateStore)(nil)

// Load implements supervisorflows.DevOpsStateStore.
func (s *HubDevOpsStateStore) Load(ctx context.Context) ([]byte, bool, error) {
	if s.Store == nil {
		return nil, false, errors.New("devops state store: hub store is not configured")
	}
	fs, err := s.Store.GetFlowState(ctx, supervisorflows.DevOpsFlowName, devopsStateKey)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(fs.StateJSON), true, nil
}

// Save implements supervisorflows.DevOpsStateStore.
func (s *HubDevOpsStateStore) Save(ctx context.Context, schemaVersion int, raw []byte, now time.Time) error {
	if s.Store == nil {
		return errors.New("devops state store: hub store is not configured")
	}
	return s.Store.PutFlowState(ctx, hubstore.FlowState{
		FlowName: supervisorflows.DevOpsFlowName, StateKey: devopsStateKey,
		SchemaVersion: schemaVersion, StateJSON: string(raw), UpdatedAt: now,
	})
}

// ---- beads ----

// DoltDevOpsBeads implements supervisorflows.DevOpsBeads over the server's
// Dolt bead trackers. It never creates beads; the supervisor LLM does.
type DoltDevOpsBeads struct {
	Repos    RepoStore
	Trackers func(repo hubstore.Repo) (beads.Client, error)
}

var _ supervisorflows.DevOpsBeads = (*DoltDevOpsBeads)(nil)

// OpenVelocityBeads implements supervisorflows.DevOpsBeads: the repository's
// unfinished beads labelled devops-velocity.
func (b *DoltDevOpsBeads) OpenVelocityBeads(ctx context.Context, t supervisorflows.DevOpsTarget) (int, error) {
	if b.Trackers == nil {
		return 0, errors.New("devops beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, t.HubRepoID)
	if err != nil {
		return 0, fmt.Errorf("devops beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return 0, fmt.Errorf("devops beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return 0, fmt.Errorf("devops beads: %w", err)
	}
	n := 0
	for _, r := range records {
		if slices.Contains(r.Labels, supervisorflows.DevOpsBeadLabel) {
			n++
		}
	}
	return n, nil
}

// ---- metrics ----

// MeterDevOpsMetrics records the flow's observations as the bounded-cardinality
// lotan.devops.* instruments on Meter. Recording never fails; a nil Meter
// records nothing.
type MeterDevOpsMetrics struct {
	Meter   metric.Meter
	Limiter *telemetry.DevOpsLabelLimiter
}

var _ supervisorflows.DevOpsMetrics = (*MeterDevOpsMetrics)(nil)

// RecordEvent implements supervisorflows.DevOpsMetrics.
func (m *MeterDevOpsMetrics) RecordEvent(ctx context.Context, ev telemetry.DevOpsEvent) {
	telemetry.RecordDevOpsEvent(ctx, m.Meter, ev, m.Limiter)
}

// RecordSnapshot implements supervisorflows.DevOpsMetrics.
func (m *MeterDevOpsMetrics) RecordSnapshot(ctx context.Context, snap telemetry.DevOpsSnapshot) {
	telemetry.RecordDevOpsSnapshot(ctx, m.Meter, snap, m.Limiter)
}

// ---- Layer 1 source ----

// ActionsClient is the server forge's GitHub Actions surface;
// *hubforge.Client implements it.
type ActionsClient interface {
	ListWorkflowRuns(ctx context.Context, repo hubstore.Repo, opts forge.WorkflowRunsOptions) (forge.WorkflowRunsResult, error)
	ListRunJobs(ctx context.Context, repo hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error)
}

// HubForgeDevOpsSource is the server's Layer 1 collector: one conditional
// (ETag) poll of the default branch's completed workflow runs, deduplicated
// against the runs already stored, with per-attempt jobs read only for newly
// discovered runs and at most MaxAPICallsPerTick GitHub calls per repository.
// A run whose jobs did not fit the budget is still returned (without jobs),
// so no run is lost to a later 304. A poll refused by the rate-limit guard is
// an empty collection, not a failure.
type HubForgeDevOpsSource struct {
	Repos   RepoStore
	Actions ActionsClient
	// MaxAPICallsPerTick bounds one repository's calls; zero means
	// DefaultMaxAPICallsPerTick.
	MaxAPICallsPerTick int
}

var _ supervisorflows.DevOpsSource = (*HubForgeDevOpsSource)(nil)

// Collect implements supervisorflows.DevOpsSource.
func (s *HubForgeDevOpsSource) Collect(ctx context.Context, t supervisorflows.DevOpsTarget, now time.Time) (supervisorflows.DevOpsCollection, error) {
	var out supervisorflows.DevOpsCollection
	if s.Actions == nil {
		return out, errNoServerForge
	}
	repo, err := resolveRepo(ctx, s.Repos, t.HubRepoID)
	if err != nil {
		return out, err
	}
	budget := s.MaxAPICallsPerTick
	if budget <= 0 {
		budget = DefaultMaxAPICallsPerTick
	}
	branch := t.SLO.DefaultBranch.Value
	if branch == "" {
		branch = repo.DefaultBranch
	}
	pages := min(forge.MaxRunPages, max(1, budget/4))
	res, err := s.Actions.ListWorkflowRuns(ctx, repo, forge.WorkflowRunsOptions{Branch: branch, MaxPages: pages})
	if errors.Is(err, forge.ErrActionsQuotaLow) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("list workflow runs: %w", err)
	}
	if res.NotModified || len(res.Runs) == 0 {
		return out, nil
	}
	budget -= max(1, (len(res.Runs)+forge.ActionsPerPage-1)/forge.ActionsPerPage)
	runs := res.Runs
	if !now.IsZero() && t.DevOps.RetentionDays > 0 {
		// Runs past retention were pruned on purpose; do not re-import them.
		cutoff := now.Add(-time.Duration(t.DevOps.RetentionDays) * 24 * time.Hour)
		runs = slices.DeleteFunc(slices.Clone(runs), func(r forge.ActionsRun) bool { return r.CompletedAt.Before(cutoff) })
		if len(runs) == 0 {
			return out, nil
		}
	}
	fresh, err := s.unseen(ctx, t, runs)
	if err != nil {
		return out, err
	}
	// Spend the job budget newest first: the newest runs matter most.
	jobs := make([][]forge.ActionsJob, len(fresh))
	quotaLow := res.Throttled
	for i := len(fresh) - 1; i >= 0 && budget > 0 && !quotaLow; i-- {
		run := fresh[i]
		jr, err := s.Actions.ListRunJobs(ctx, repo, run.ID, max(1, run.Attempt))
		budget -= max(1, (len(jr.Jobs)+forge.ActionsPerPage-1)/forge.ActionsPerPage)
		switch {
		case errors.Is(err, forge.ErrActionsQuotaLow):
			quotaLow = true
		case err != nil:
			return supervisorflows.DevOpsCollection{}, fmt.Errorf("list jobs of run %d: %w", run.ID, err)
		default:
			jobs[i] = jr.Jobs
			quotaLow = jr.Throttled
		}
	}
	for i, run := range fresh {
		out.Runs = append(out.Runs, devopsRunOf(run, jobs[i]))
		for _, j := range jobs[i] {
			out.Jobs = append(out.Jobs, devopsJobOf(run, j))
		}
	}
	return out, nil
}

// unseen returns the runs not yet stored, oldest first.
func (s *HubForgeDevOpsSource) unseen(ctx context.Context, t supervisorflows.DevOpsTarget, runs []forge.ActionsRun) ([]forge.ActionsRun, error) {
	oldest := runs[0].CompletedAt
	for _, r := range runs {
		if r.CompletedAt.Before(oldest) {
			oldest = r.CompletedAt
		}
	}
	stored, err := t.Store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{
		HubRepoID: t.HubRepoID, Since: oldest.Add(-time.Minute), Limit: devopsHistoryRuns,
	})
	if err != nil {
		return nil, fmt.Errorf("list stored runs: %w", err)
	}
	seen := make(map[string]bool, len(stored))
	for _, r := range stored {
		seen[r.RunID+"#"+strconv.Itoa(r.Attempt)] = true
	}
	var fresh []forge.ActionsRun
	for _, r := range runs {
		if !seen[strconv.FormatInt(r.ID, 10)+"#"+strconv.Itoa(max(1, r.Attempt))] {
			fresh = append(fresh, r)
		}
	}
	slices.SortStableFunc(fresh, func(a, b forge.ActionsRun) int { return a.CompletedAt.Compare(b.CompletedAt) })
	return fresh, nil
}

// devopsConclusion maps a GitHub conclusion onto the report's closed set.
func devopsConclusion(c string) string {
	switch c {
	case devops.ConclusionSuccess, devops.ConclusionFailure, devops.ConclusionCancelled,
		devops.ConclusionTimedOut, devops.ConclusionSkipped:
		return c
	}
	return devops.ConclusionUnknown
}

// devopsRunOf converts a polled run. GitHub's DurationMS excludes the queue,
// the stored duration includes it (RunMS subtracts it again). The run's cache
// verdict is a miss when any job missed, a hit when every job reporting one
// hit, and unknown otherwise.
func devopsRunOf(r forge.ActionsRun, jobs []forge.ActionsJob) hubstore.DevOpsRun {
	var cache *bool
	for _, j := range jobs {
		if j.CacheHit == nil {
			continue
		}
		v := *j.CacheHit
		if cache == nil || !v {
			cache = &v
		}
	}
	return hubstore.DevOpsRun{
		RunID: strconv.FormatInt(r.ID, 10), Attempt: max(1, r.Attempt), Workflow: r.Workflow,
		Branch: r.Branch, HeadSHA: r.HeadSHA, Event: r.Event, Conclusion: devopsConclusion(r.Conclusion),
		Source: devops.SourceGitHubActions, StartedAt: r.StartedAt, CompletedAt: r.CompletedAt,
		DurationMS: max(0, r.DurationMS) + max(0, r.QueueMS), QueueMS: max(0, r.QueueMS),
		CacheHit: cache, HTMLURL: r.URL,
	}
}

func devopsJobOf(r forge.ActionsRun, j forge.ActionsJob) hubstore.DevOpsJob {
	return hubstore.DevOpsJob{
		RunID: strconv.FormatInt(r.ID, 10), Attempt: max(1, r.Attempt), JobID: strconv.FormatInt(j.ID, 10),
		JobName: j.Name, RunnerClass: j.RunnerClass, Conclusion: devopsConclusion(j.Conclusion),
		StartedAt: j.StartedAt, CompletedAt: j.CompletedAt, QueueMS: j.QueueMS, RunMS: j.RunMS,
		CacheHit: j.CacheHit, SlowestStep: j.SlowestStep, SlowestStepMS: j.SlowestStepMS,
	}
}

// ---- Layer 3 factory velocity ----

// FactoryStore is the part of the hub store the factory velocity reads.
type FactoryStore interface {
	ListLeases(ctx context.Context, f hubstore.LeaseFilter) ([]hubstore.Lease, error)
	ListDrains(ctx context.Context, hubRepoID string) ([]hubstore.Drain, error)
}

// HubFactoryVelocitySource is the server's Layer 3 reader over the last
// devops.DefaultSLOWindow: the build wall-clock p90 of the leases workers
// finished, the retry/exhaustion waste ratio (lease time that did not end
// in a completed bead, over all finished lease time), and the CI merge wait
// p90 of the epic closeout pull requests waiting on CI and merge (pr-open).
// Samples counts the finished leases.
type HubFactoryVelocitySource struct {
	Store FactoryStore
}

var _ supervisorflows.DevOpsFactorySource = (*HubFactoryVelocitySource)(nil)

// Velocity implements supervisorflows.DevOpsFactorySource.
func (s *HubFactoryVelocitySource) Velocity(ctx context.Context, t supervisorflows.DevOpsTarget, now time.Time) (supervisorflows.DevOpsFactoryVelocity, error) {
	var v supervisorflows.DevOpsFactoryVelocity
	if s.Store == nil {
		return v, errors.New("factory velocity: hub store is not configured")
	}
	since := now.Add(-devops.DefaultSLOWindow)
	leases, err := s.Store.ListLeases(ctx, hubstore.LeaseFilter{
		HubRepoID: t.HubRepoID,
		States:    []hubstore.LeaseState{hubstore.LeaseReleased, hubstore.LeaseExpired, hubstore.LeaseAborted},
	})
	if err != nil {
		return v, fmt.Errorf("factory velocity: list leases: %w", err)
	}
	var builds []float64
	var total, wasted float64
	for _, l := range leases {
		if l.UpdatedAt.Before(since) || l.ClaimedAt.IsZero() {
			continue
		}
		secs := max(0, l.UpdatedAt.Sub(l.ClaimedAt).Seconds())
		v.Samples++
		total += secs
		if l.State == hubstore.LeaseReleased && strings.HasPrefix(l.ReleaseReason, leaseOutcomeCompleted) {
			builds = append(builds, secs)
			continue
		}
		wasted += secs
	}
	if len(builds) > 0 {
		v.BuildWallP90Seconds = devops.Percentile(builds, 0.9)
	}
	if total > 0 {
		v.RetryWasteRatio = wasted / total
	}
	drains, err := s.Store.ListDrains(ctx, t.HubRepoID)
	if err != nil {
		return v, fmt.Errorf("factory velocity: list drains: %w", err)
	}
	var waits []float64
	for _, d := range drains {
		c := d.Closeout
		if c == nil || c.Stage != model.CloseoutPROpen {
			continue
		}
		start, err1 := time.Parse(time.RFC3339, c.StartedAt)
		end, err2 := time.Parse(time.RFC3339, c.UpdatedAt)
		if err1 != nil || err2 != nil || end.Before(since) {
			continue
		}
		waits = append(waits, max(0, end.Sub(start).Seconds()))
	}
	if len(waits) > 0 {
		v.CIMergeWaitP90Seconds = devops.Percentile(waits, 0.9)
	}
	return v, nil
}

// ---- committable SLOs from the bare mirror ----

// DevOpsSLOResolver resolves a repository's effective lifecycle [devops] SLOs.
type DevOpsSLOResolver interface {
	ResolveDevOps(ctx context.Context, repo hubstore.Repo) (lifecycleconfig.DevOps, error)
}

// MirrorDevOpsSLOResolver reads a repository's committed .agents/lifecycle.toml
// straight from its bare mirror (git cat-file -s, then git cat-file blob
// origin/<default>:.agents/lifecycle.toml, at most MaxLifecycleTOMLBytes, no
// checkout, no hook, nothing executed from the repository), decodes only its
// numeric [devops] table, and layers the trusted --supervisor-config
// [repos."owner/repo".devops] override over it. A repository without the
// file reads as the defaults (disabled) plus its override. Results are
// cached for TTL.
type MirrorDevOpsSLOResolver struct {
	Mirrors *hubcloseout.Mirrors
	// Override returns repo's raw [repos."owner/repo".devops] table, nil when
	// none; see ValidateDevOpsSLOOverride.
	Override func(repo hubstore.Repo) map[string]any
	// TTL is the cache lifetime; zero means DefaultDevOpsSLOCacheTTL.
	TTL time.Duration
	Now func() time.Time

	mu    sync.Mutex
	cache map[string]cachedSLO
}

type cachedSLO struct {
	at  time.Time
	slo lifecycleconfig.DevOps
}

var _ DevOpsSLOResolver = (*MirrorDevOpsSLOResolver)(nil)

// ResolveDevOps implements DevOpsSLOResolver.
func (m *MirrorDevOpsSLOResolver) ResolveDevOps(ctx context.Context, repo hubstore.Repo) (lifecycleconfig.DevOps, error) {
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	ttl := m.TTL
	if ttl <= 0 {
		ttl = DefaultDevOpsSLOCacheTTL
	}
	m.mu.Lock()
	c, ok := m.cache[repo.HubRepoID]
	m.mu.Unlock()
	if ok && now().Sub(c.at) < ttl {
		return c.slo, nil
	}
	raw, err := m.readLifecycle(ctx, repo)
	if err != nil {
		return lifecycleconfig.DevOps{}, err
	}
	var override map[string]any
	if m.Override != nil {
		override = m.Override(repo)
	}
	slo, err := layerDevOps(raw, override)
	if err != nil {
		return lifecycleconfig.DevOps{}, fmt.Errorf("devops slo %s: %w", repo.HubRepoID, err)
	}
	m.mu.Lock()
	if m.cache == nil {
		m.cache = map[string]cachedSLO{}
	}
	m.cache[repo.HubRepoID] = cachedSLO{at: now(), slo: slo}
	m.mu.Unlock()
	return slo, nil
}

// readLifecycle returns the committed lifecycle.toml on the default branch,
// nil when the branch or the file is absent.
func (m *MirrorDevOpsSLOResolver) readLifecycle(ctx context.Context, repo hubstore.Repo) ([]byte, error) {
	if m.Mirrors == nil {
		return nil, errors.New("devops slo: no mirrors configured")
	}
	branch := repo.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	if !devopsBranch.MatchString(branch) || strings.Contains(branch, "..") {
		return nil, fmt.Errorf("devops slo %s: default branch is not a plain branch name", repo.HubRepoID)
	}
	rev := "origin/" + branch + ":" + lifecyclePath
	var out []byte
	err := m.Mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		size, err := runner.Run([]string{"git", "-C", path, "cat-file", "-s", rev}, process.Options{NoCheck: true})
		if err != nil {
			return err
		}
		if size.ReturnCode != 0 {
			return nil // no such branch or file
		}
		n, err := strconv.ParseInt(strings.TrimSpace(size.Stdout), 10, 64)
		if err != nil {
			return fmt.Errorf("devops slo %s: unreadable blob size", repo.HubRepoID)
		}
		if n > MaxLifecycleTOMLBytes {
			return fmt.Errorf("devops slo %s: %s is larger than %d bytes", repo.HubRepoID, lifecyclePath, MaxLifecycleTOMLBytes)
		}
		res, err := runner.Run([]string{"git", "-C", path, "cat-file", "blob", rev}, process.Options{})
		if err != nil {
			return err
		}
		out = []byte(res.Stdout)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// layerDevOps decodes the [devops] table of raw (which may be nil) with
// override merged over it key by key (workflows and suites per entry and
// field) and validates the result as one lifecycle layer.
func layerDevOps(raw []byte, override map[string]any) (lifecycleconfig.DevOps, error) {
	base := map[string]any{}
	if len(raw) > 0 {
		// Validate the committed document on its own first, so its error
		// names the committed file rather than the merged table.
		if _, err := lifecycleconfig.ParseDevOpsFromTOML(raw); err != nil {
			return lifecycleconfig.DevOps{}, err
		}
		var doc map[string]any
		if _, err := toml.Decode(string(raw), &doc); err != nil {
			return lifecycleconfig.DevOps{}, err
		}
		if t, ok := doc["devops"].(map[string]any); ok {
			base = t
		}
	}
	return parseDevOpsTable(mergeTable(base, override))
}

// ValidateDevOpsSLOOverride checks a --supervisor-config
// [repos."owner/repo".devops] table: the same numeric keys and bounds as a
// committed lifecycle [devops] table.
func ValidateDevOpsSLOOverride(override map[string]any) error {
	_, err := parseDevOpsTable(override)
	return err
}

func parseDevOpsTable(t map[string]any) (lifecycleconfig.DevOps, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any{"devops": t}); err != nil {
		return lifecycleconfig.DevOps{}, err
	}
	return lifecycleconfig.ParseDevOpsFromTOML(buf.Bytes())
}

// mergeTable returns base with over merged in: nested tables merge per key,
// any other value replaces.
func mergeTable(base, over map[string]any) map[string]any {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]any{}
	}
	for k, v := range over {
		sub, isTable := v.(map[string]any)
		prev, wasTable := out[k].(map[string]any)
		if isTable && wasTable {
			out[k] = mergeTable(prev, sub)
			continue
		}
		out[k] = v
	}
	return out
}

// DevOpsSLOTargets maps a resolved SLO table onto the run-level targets the
// Hub's summary route evaluates: the repository's own ci_wall, ci_queue and
// cache_hit bounds (Subject ""), then each workflow's. A disabled table has
// none.
func DevOpsSLOTargets(d lifecycleconfig.DevOps) []devops.SLOTarget {
	if !d.Enabled.Value {
		return nil
	}
	ms := func(s int) float64 { return float64(s) * 1000 }
	var out []devops.SLOTarget
	add := func(subject string, p50, p90, queue int, cache float64) {
		if p50 > 0 || p90 > 0 {
			out = append(out, devops.SLOTarget{Indicator: devops.IndicatorCIWall, Subject: subject, P50Max: ms(p50), P90Max: ms(p90)})
		}
		if queue > 0 {
			out = append(out, devops.SLOTarget{Indicator: devops.IndicatorCIQueue, Subject: subject, P90Max: ms(queue)})
		}
		if cache > 0 {
			out = append(out, devops.SLOTarget{Indicator: devops.IndicatorCacheHit, Subject: subject, MinRatio: cache})
		}
	}
	add("", d.CIWallP50Seconds.Value, d.CIWallP90Seconds.Value, d.CIQueueP90Seconds.Value, d.MinCacheHitRatio.Value)
	deref := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	for _, name := range slices.Sorted(maps.Keys(d.Workflows)) {
		w := d.Workflows[name].Value
		cache := 0.0
		if w.MinCacheHitRatio != nil {
			cache = *w.MinCacheHitRatio
		}
		add(name, deref(w.WallP50Seconds), deref(w.WallP90Seconds), deref(w.QueueP90Seconds), cache)
	}
	return out
}

// ---- targets ----

// ServerDevOpsTargets lists the repositories the server-hosted DevOps flow
// watches: every hub repository whose resolved SLO table is enabled, each
// with the server's [devops] policy, its guardrails and the hub store.
type ServerDevOpsTargets struct {
	Repos RepoStore
	// Store holds every repository's DevOps time series (the hub store).
	Store hubstore.DevOpsStore
	SLO   DevOpsSLOResolver
	// Policy is the server's [devops] policy (Enabled mirrors [flows.devops]).
	Policy     config.SupervisorDevOps
	Guardrails func(repo hubstore.Repo) config.Guardrails
	// OnChange, when set, is told of every repository a tick or an ingest
	// evaluated (the Hub publishes a devops SSE event).
	OnChange func(hubRepoID string)
	Log      *slog.Logger

	mu   sync.Mutex
	last []string
}

// Targets lists the enabled targets; a repository whose SLOs cannot be read
// is skipped (and logged) so it never stalls the others.
func (s *ServerDevOpsTargets) Targets(ctx context.Context) ([]supervisorflows.DevOpsTarget, error) {
	if s.Repos == nil || s.Store == nil {
		return nil, errors.New("devops targets: hub store is not configured")
	}
	repos, err := s.Repos.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var out []supervisorflows.DevOpsTarget
	var ids []string
	for _, repo := range repos {
		t, err := s.target(ctx, repo)
		if err != nil {
			s.logger().Warn("devops: skipping repository", "repo", repo.HubRepoID, "err", err)
			continue
		}
		if !t.SLO.Enabled.Value {
			continue
		}
		out = append(out, t)
		ids = append(ids, repo.HubRepoID)
	}
	s.mu.Lock()
	s.last = ids
	s.mu.Unlock()
	return out, nil
}

// Target resolves one repository's target by hub_repo_id or owner/repo.
func (s *ServerDevOpsTargets) Target(ctx context.Context, repoRef string) (supervisorflows.DevOpsTarget, error) {
	if s.Store == nil {
		return supervisorflows.DevOpsTarget{}, errors.New("devops targets: hub store is not configured")
	}
	repo, err := resolveRepo(ctx, s.Repos, repoRef)
	if err != nil {
		return supervisorflows.DevOpsTarget{}, err
	}
	return s.target(ctx, repo)
}

// SLOTargets is the run-level SLO targets of a repository for the Hub's
// summary route (see DevOpsSLOTargets).
func (s *ServerDevOpsTargets) SLOTargets(ctx context.Context, repoRef string) ([]devops.SLOTarget, error) {
	t, err := s.Target(ctx, repoRef)
	if err != nil {
		return nil, err
	}
	return DevOpsSLOTargets(t.SLO), nil
}

func (s *ServerDevOpsTargets) target(ctx context.Context, repo hubstore.Repo) (supervisorflows.DevOpsTarget, error) {
	t := supervisorflows.DevOpsTarget{
		Repo: repo.RepoName, HubRepoID: repo.HubRepoID, Store: s.Store, DevOps: s.Policy,
	}
	if t.Repo == "" {
		t.Repo = repo.HubRepoID
	}
	if s.Guardrails != nil {
		t.Guardrails = s.Guardrails(repo)
	}
	if s.SLO == nil {
		return t, nil
	}
	slo, err := s.SLO.ResolveDevOps(ctx, repo)
	if err != nil {
		return t, err
	}
	t.SLO = slo
	return t, nil
}

// changed tells OnChange about ids, or about the repositories the last
// Targets call returned when ids is empty.
func (s *ServerDevOpsTargets) changed(ids ...string) {
	if s == nil || s.OnChange == nil {
		return
	}
	if len(ids) == 0 {
		s.mu.Lock()
		ids = slices.Clone(s.last)
		s.mu.Unlock()
	}
	for _, id := range ids {
		s.OnChange(id)
	}
}

func (s *ServerDevOpsTargets) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// ---- ingest secrets ----

// DevOpsIngestConfig is one repository's [devops.ingest."owner/repo"] entry:
// exactly one of SecretFile and SecretEnv.
type DevOpsIngestConfig struct {
	Enabled    bool
	SecretFile string
	SecretEnv  string
}

// DevOpsIngestRegistry authenticates the per-repository DevOps ingest Bearer
// secrets. Each check re-reads the secret (a symlinked secret_file follows an
// atomic rotation live) and compares it in constant time.
type DevOpsIngestRegistry struct {
	// Repos maps a lowercased "owner/repo" to its ingest entry.
	Repos map[string]DevOpsIngestConfig
	// LookupEnv and ReadFile are optional test seams; nil uses os.LookupEnv
	// and a capped symlink-following read.
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
}

// AuthenticateIngest reports whether token is repoName's ingest secret. An
// unknown or disabled repository, or an empty token, is (false, nil); an
// unreadable secret is an error that never echoes the secret.
func (r *DevOpsIngestRegistry) AuthenticateIngest(_ context.Context, repoName, token string) (bool, error) {
	if r == nil {
		return false, nil
	}
	name := strings.ToLower(strings.TrimSpace(repoName))
	cfg, ok := r.Repos[name]
	if !ok || !cfg.Enabled {
		return false, nil
	}
	expected, err := loadSecret(fmt.Sprintf("devops ingest %q", name), cfg.SecretFile, cfg.SecretEnv, r.ReadFile, r.LookupEnv)
	if err != nil {
		return false, err
	}
	if token == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1, nil
}

// ---- report ingest ----

// defaultSuite names the tests of a report that names no suite.
const defaultSuite = "default"

// errNoServerForge is the Layer 1 source's error without a server forge.
var errNoServerForge = errors.New("devops source: no server forge is configured")

// IngestDevOpsReport stores one validated lotan.devops.report/v1 report for
// hubRepoID (idempotent upserts), then, when the DevOps flow is registered and
// enabled, records the CI run and test suite metrics of what it newly stored,
// runs the flow once for that repository alone (no forge poll) under the
// flow's run slot, and routes any confirmed wake. The run row is stored only
// for a whole-run report (a workflow and no suite), so a suite's test timing
// never overwrites the CI run Layer 1 recorded. A report completed more than
// devops.MaxClockSkew in the future is invalid. Once the report is stored the
// ingest succeeds: an evaluation failure (the open-bead count, a store read)
// is logged and left to the next tick, never reported as a failed ingest.
func (h *Host) IngestDevOpsReport(ctx context.Context, hubRepoID string, rep devops.Report) (hubserver.DevOpsIngestResult, error) {
	res := hubserver.DevOpsIngestResult{RunID: rep.RunID, Attempt: rep.Attempt}
	if err := devops.ValidateReport(rep); err != nil {
		return res, err
	}
	if strings.TrimSpace(rep.RunID) == "" {
		return res, &devops.ValidationError{Field: "run_id", Reason: "is required for ingest"}
	}
	now := h.o.Now().UTC()
	if err := devops.ValidateReportTimes(rep, now); err != nil {
		return res, err
	}
	targets := h.o.DevOps
	if targets == nil || targets.Store == nil {
		return res, errors.New("hubsupervisor: devops ingest is not configured")
	}
	df := h.devopsFlow()
	evaluate := df != nil && df.Enabled(h.o.Config)
	var seen reportSeen
	if evaluate && df.Metrics != nil {
		seen = storedBefore(ctx, targets.Store, hubRepoID, rep)
	}
	stored, err := storeReport(ctx, targets.Store, hubRepoID, rep, now)
	if err != nil {
		return res, err
	}
	res.JobsStored, res.TestsStored = len(rep.Jobs), len(rep.Tests)
	if !evaluate {
		return res, nil
	}
	if err := h.evaluateDevOpsReport(ctx, df, hubRepoID, stored, seen, now, &res); err != nil {
		h.o.Log.Warn("devops ingest: report stored, evaluation failed", "repo", hubRepoID, "run", rep.RunID, "err", err)
	}
	return res, nil
}

// evaluateDevOpsReport records a stored report's metrics and runs the flow
// once for its repository, filling res with the wakes and new regressions.
func (h *Host) evaluateDevOpsReport(ctx context.Context, df *supervisorflows.DevOpsFlow, hubRepoID string, stored storedReport, seen reportSeen, now time.Time, res *hubserver.DevOpsIngestResult) error {
	t, err := h.o.DevOps.Target(ctx, hubRepoID)
	if err != nil {
		return fmt.Errorf("hubsupervisor: devops target: %w", err)
	}
	if m := df.Metrics; m != nil && t.DevOps.Enabled && t.SLO.Enabled.Value {
		// Recorded once: a re-sent report adds no run or suite observation.
		if stored.run != nil && !seen.run {
			m.RecordEvent(ctx, supervisorflows.DevOpsRunEvent(t.Repo, *stored.run))
		}
		for _, ev := range supervisorflows.DevOpsSuiteEvents(t.Repo, stored.tests) {
			if !seen.suites[ev.Suite] {
				m.RecordEvent(ctx, ev)
			}
		}
	}
	if err := h.acquire(ctx, supervisorflows.DevOpsFlowName); err != nil {
		return err
	}
	defer h.release(supervisorflows.DevOpsFlowName)
	before, err := openFingerprints(ctx, t)
	if err != nil {
		return err
	}
	once := *df
	once.Source = nil
	once.Targets = func(context.Context) ([]supervisorflows.DevOpsTarget, error) {
		return []supervisorflows.DevOpsTarget{t}, nil
	}
	wakes, err := once.Tick(ctx, h.env(supervisorflows.DevOpsFlowName, supervisorflows.TriggerExplicit))
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(supervisorflows.DevOpsFlowName, now)
	}
	h.route(ctx, wakes)
	res.Wakes = len(wakes)
	if after, ferr := openFingerprints(ctx, t); ferr == nil {
		for fp := range after {
			if !before[fp] {
				res.RegressionsDetected++
			}
		}
	}
	return err
}

// reportSeen is which parts of a report were already stored before it was
// ingested (a retried or re-sent report): the run attempt, and the suites
// whose tests it already holds for that attempt.
type reportSeen struct {
	run    bool
	suites map[string]bool
}

// storedBefore reports which parts of rep the store already holds, matched
// on their stored keys: the run by (run_id, attempt), each suite's tests by
// (run_id, attempt, suite), so sibling suite reports of one CI run are each
// new. A failed read counts as not stored.
func storedBefore(ctx context.Context, store hubstore.DevOpsStore, hubRepoID string, rep devops.Report) reportSeen {
	var seen reportSeen
	if rep.Workflow != "" && rep.Suite == "" {
		runs, err := store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: hubRepoID, RunID: rep.RunID, Attempt: rep.Attempt, Limit: 1})
		seen.run = err == nil && len(runs) > 0
	}
	for _, tc := range rep.Tests {
		suite := cmp.Or(tc.Suite, rep.Suite, defaultSuite)
		if _, done := seen.suites[suite]; done {
			continue
		}
		tests, err := store.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: hubRepoID, RunID: rep.RunID, Attempt: rep.Attempt, Suite: suite, Limit: 1})
		if seen.suites == nil {
			seen.suites = map[string]bool{}
		}
		seen.suites[suite] = err == nil && len(tests) > 0
	}
	return seen
}

// devopsFlow is the registered DevOps flow, or nil.
func (h *Host) devopsFlow() *supervisorflows.DevOpsFlow {
	f, ok := h.reg.Get(supervisorflows.DevOpsFlowName)
	if !ok {
		return nil
	}
	df, _ := f.(*supervisorflows.DevOpsFlow)
	return df
}

func openFingerprints(ctx context.Context, t supervisorflows.DevOpsTarget) (map[string]bool, error) {
	regs, err := t.Store.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: t.HubRepoID, Status: "open"})
	if err != nil {
		return nil, fmt.Errorf("hubsupervisor: list regressions: %w", err)
	}
	out := make(map[string]bool, len(regs))
	for _, r := range regs {
		out[r.Fingerprint] = true
	}
	return out, nil
}

// storedReport is the rows storeReport wrote: the run (nil for a suite
// report) and the tests.
type storedReport struct {
	run   *hubstore.DevOpsRun
	tests []hubstore.DevOpsTest
}

// storeReport persists rep's run (whole-run reports only), jobs and tests.
func storeReport(ctx context.Context, store hubstore.DevOpsStore, hubRepoID string, rep devops.Report, now time.Time) (storedReport, error) {
	var out storedReport
	at := rep.CompletedAt
	if at.IsZero() {
		at = now
	}
	if rep.Workflow != "" && rep.Suite == "" {
		run := hubstore.DevOpsRun{
			HubRepoID: hubRepoID, RunID: rep.RunID, Attempt: rep.Attempt, Workflow: rep.Workflow,
			Branch: rep.Branch, HeadSHA: rep.HeadSHA, Event: rep.Event, Conclusion: rep.Conclusion,
			Source: cmp.Or(rep.Source, devops.SourceGeneric), StartedAt: timeOr(rep.StartedAt, at), CompletedAt: at,
			DurationMS: rep.DurationMS, QueueMS: rep.QueueMS, CacheHit: rep.CacheHit, IngestedAt: now,
		}
		if err := store.UpsertDevOpsRun(ctx, run); err != nil {
			return out, fmt.Errorf("hubsupervisor: store run: %w", err)
		}
		out.run = &run
	}
	if len(rep.Jobs) > 0 {
		jobs := make([]hubstore.DevOpsJob, 0, len(rep.Jobs))
		for _, j := range rep.Jobs {
			jobs = append(jobs, hubstore.DevOpsJob{
				HubRepoID: hubRepoID, RunID: rep.RunID, Attempt: rep.Attempt, JobID: cmp.Or(j.JobID, j.Name),
				JobName: j.Name, RunnerClass: j.RunnerClass, Conclusion: j.Conclusion,
				StartedAt: timeOr(rep.StartedAt, at), CompletedAt: at, QueueMS: j.QueueMS, RunMS: j.RunMS,
				CacheHit: j.CacheHit, SlowestStep: j.SlowestStep, SlowestStepMS: j.SlowestStepMS,
			})
		}
		if err := store.UpsertDevOpsJobs(ctx, jobs); err != nil {
			return out, fmt.Errorf("hubsupervisor: store jobs: %w", err)
		}
	}
	if len(rep.Tests) > 0 {
		tests := make([]hubstore.DevOpsTest, 0, len(rep.Tests))
		for _, tc := range rep.Tests {
			tests = append(tests, hubstore.DevOpsTest{
				HubRepoID: hubRepoID, RunID: rep.RunID, Attempt: rep.Attempt,
				Suite: cmp.Or(tc.Suite, rep.Suite, defaultSuite), TestName: tc.QualifiedName(), PackageName: tc.Package,
				Status: tc.Status, DurationMS: tc.DurationMS, RetryCount: tc.RetryCount,
				HeadSHA: rep.HeadSHA, RecordedAt: at,
			})
		}
		if err := store.UpsertDevOpsTests(ctx, tests); err != nil {
			return out, fmt.Errorf("hubsupervisor: store tests: %w", err)
		}
		out.tests = tests
	}
	return out, nil
}

// timeOr is t, or def when t is zero.
func timeOr(t, def time.Time) time.Time {
	if t.IsZero() {
		return def
	}
	return t
}
