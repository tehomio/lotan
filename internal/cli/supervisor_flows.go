package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/telemetry"
)

// supervisorFlowKit is the six deterministic flows (design
// deterministic-supervisor-flows §5) registered for one supervisor process,
// with the template environment every flow run starts from. `supervisor run`
// hands Registry and Env to the runner; `supervisor self-release run` runs
// the self-release flow once from the same kit.
type supervisorFlowKit struct {
	Registry *supervisorflows.Registry
	Env      supervisorflows.Env
}

// supervisorFlowConfig is the configuration the flows read: the repository's
// resolved config inside a repository, else the user-global [supervisor]
// table with no repo-scoped settings.
// The self-release source repo comes back with its home directory expanded.
func supervisorFlowConfig(opts options, home string) (config.Config, error) {
	var cfg config.Config
	if supervisorInRepoScope(opts) {
		var err error
		if cfg, err = resolveConfig(opts); err != nil {
			return config.Config{}, err
		}
	} else {
		sup, err := config.LoadSupervisor(home)
		if err != nil {
			return config.Config{}, err
		}
		cfg.Supervisor = sup
	}
	if src := cfg.Supervisor.SelfRelease.SourceRepo; src != "" {
		expanded, err := expandSupervisorPath("supervisor.self_release.source_repo", src)
		if err != nil {
			return config.Config{}, err
		}
		cfg.Supervisor.SelfRelease.SourceRepo = expanded
	}
	return cfg, nil
}

// newSupervisorFlowKit is newSupervisorFlowKitWithStore for a caller with no
// runner of its own (`supervisor self-release run`): the approvals surface is
// the supervisor's durable runtime state under home, and the repositories the
// flows span are resolved from cfg (its repository inside one, else every
// registered repository).
func newSupervisorFlowKit(cfg config.Config, home string, server config.Server, logf func(string, ...any)) (supervisorFlowKit, error) {
	hub, err := newHubAPIClient(server, logf)
	if err != nil {
		return supervisorFlowKit{}, err
	}
	targets := &supervisorTargetResolver{
		home: home, hub: hub, logf: logf,
		inRepo:      func(options) bool { return cfg.RepoRoot != "" },
		resolveRepo: func(options) (config.Config, error) { return cfg, nil },
	}
	return newSupervisorFlowKitWithStore(cfg, home, server, logf, supervisorrun.NewStore(home), targets, hub)
}

// newSupervisorFlowKitWithStore registers closeout, renovate, unblock,
// self_release, alerts and deploy with their production adapters, plus one
// CustomPluginFlow per custom plugin that has a command. targets names the
// repositories the flows act on and hub (nil when [server] is not enabled) is
// the Hub's HTTP API for the remote ones. One ApprovalStore over store backs
// both the deploy and the self-release approvals.
//
// No adapter dials anything at construction: a Hub, GitHub or tracker outage
// fails the affected tick, never the start.
func newSupervisorFlowKitWithStore(cfg config.Config, home string, server config.Server, logf func(string, ...any), store *supervisorrun.Store, targets targetResolver, hub *hubAPIClient) (supervisorFlowKit, error) {
	approvals := supervisorrun.NewApprovalStore(store, nil)
	release := newSelfReleaseFlowWithStore(cfg, store)
	release.Approvals = approvals

	unblockSource := &prodUnblockSource{Targets: targets, Hub: hub, Logf: logf}
	if digests := newHubPaneDigests(server, logf); digests != nil {
		// Assigned only when non-nil: a nil *hubPaneDigests in the interface
		// would be a non-nil paneDigester.
		unblockSource.Digests = digests
	}

	devopsKit := newStandaloneDevOpsKit(targets, logf)
	flows := []supervisorflows.Flow{
		&supervisorflows.CloseoutFlow{
			Source: &prodCloseoutSource{targets: targets, logf: logf},
			Git:    gitCloseout{run: process.Default, gh: forge.NewGHRunner(cfg.Forge, nil)},
			GH:     ghCloseout{cfg: cfg.Forge},
		},
		&supervisorflows.RenovateFlow{Beads: &bdFixBeads{}, Targets: renovateTargets(targets)},
		&supervisorflows.UnblockFlow{Source: unblockSource},
		release,
		&supervisorflows.AlertsFlow{Home: home, Beads: &bdAlertBeads{}, FeedClient: &supervisorflows.AlertsFeedClient{Home: home}},
		&supervisorflows.DeployFlow{
			Source:    &prodDeploySource{targets: targets, state: store, run: process.Default, logf: logf},
			Approvals: approvals,
		},
		&supervisorflows.DevOpsFlow{
			Targets:    devopsKit.Targets,
			StateStore: &fileDevOpsStateStore{path: config.SupervisorDevOpsStatePath(home)},
			Source:     devopsKit,
			Beads:      devopsKit,
			Metrics:    &standaloneDevOpsMetrics{limiter: telemetry.NewDevOpsLabelLimiter()},
		},
	}
	names := make([]string, 0, len(cfg.Supervisor.Plugins))
	for name, p := range cfg.Supervisor.Plugins {
		if len(p.Command) > 0 {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		flows = append(flows, &supervisorflows.CustomPluginFlow{PluginName: name})
	}
	reg, err := supervisorflows.NewRegistry(flows...)
	if err != nil {
		return supervisorFlowKit{}, err
	}
	relay, err := newCompositeRelay(server, targets, logf)
	if err != nil {
		return supervisorFlowKit{}, err
	}
	return supervisorFlowKit{
		Registry: reg,
		Env: supervisorflows.Env{
			Config:     cfg.Supervisor,
			Forge:      supervisorforge.NewGH(cfg.Forge, nil),
			RepoRoot:   cfg.RepoRoot,
			Guardrails: cfg.Guardrails,
			Relay:      relay,
			Logf:       logf,
		},
	}, nil
}

// renovateTargets lists, each tick, the local repositories whose layered
// [supervisor.renovate] is enabled, each with its own guardrails, forge and
// loop to admit a fix bead on.
func renovateTargets(targets targetResolver) func(context.Context) ([]supervisorflows.RenovateTarget, error) {
	return func(ctx context.Context) ([]supervisorflows.RenovateTarget, error) {
		resolved, err := targets.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		var out []supervisorflows.RenovateTarget
		for _, t := range resolved {
			if !t.Local || !t.Config.Supervisor.Renovate.Enabled {
				continue
			}
			out = append(out, supervisorflows.RenovateTarget{
				RepoRoot:   t.RepoRoot,
				Renovate:   t.Config.Supervisor.Renovate,
				Guardrails: t.Config.Guardrails,
				Forge:      supervisorforge.NewGH(t.Config.Forge, nil),
				ClientID:   unblockClientID(t),
			})
		}
		return out, nil
	}
}

// noRelay is the ActionRelay of a supervisor with no Hub to relay through.
type noRelay struct{}

var errNoHub = fmt.Errorf("%w: [server] is not enabled, so there is no hub to relay through", supervisorflows.ErrRelayUnsupported)

func (noRelay) ClearExhausted(context.Context, string, string, string) error { return errNoHub }
func (noRelay) DrainAdd(context.Context, string, string, string) error       { return errNoHub }
func (noRelay) KillPane(context.Context, string, string, string, string) error {
	return errNoHub
}

// fileDevOpsStateStore persists the standalone DevOpsFlow JSON state under
// ~/.lotan/supervisor/devops-state.json.
type fileDevOpsStateStore struct{ path string }

var _ supervisorflows.DevOpsStateStore = (*fileDevOpsStateStore)(nil)

func (s *fileDevOpsStateStore) Load(context.Context) ([]byte, bool, error) {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func (s *fileDevOpsStateStore) Save(_ context.Context, _ int, raw []byte, _ time.Time) error {
	dir := filepath.Dir(s.path)
	if err := fspath.EnsurePrivateDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".devops-state-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, s.path)
}

// standaloneDevOpsMetrics bridges DevOpsFlow metrics to telemetry.Current().
type standaloneDevOpsMetrics struct {
	limiter *telemetry.DevOpsLabelLimiter
}

var _ supervisorflows.DevOpsMetrics = (*standaloneDevOpsMetrics)(nil)

func (m *standaloneDevOpsMetrics) RecordEvent(ctx context.Context, ev telemetry.DevOpsEvent) {
	if p := telemetry.Current(); p != nil {
		telemetry.RecordDevOpsEvent(ctx, p.Meter(), ev, m.limiter)
	}
}

func (m *standaloneDevOpsMetrics) RecordSnapshot(ctx context.Context, snap telemetry.DevOpsSnapshot) {
	if p := telemetry.Current(); p != nil {
		telemetry.RecordDevOpsSnapshot(ctx, p.Meter(), snap, m.limiter)
	}
}

// standaloneDevOpsKit backs DevOpsFlow in standalone supervisor mode: it
// resolves local repositories with [supervisor.devops] and [devops] enabled,
// caches their local devops.sqlite stores and forge clients (preserving ETag
// and rate-limit state across ticks), and counts open devops-velocity beads.
type standaloneDevOpsKit struct {
	targets targetResolver
	logf    func(string, ...any)
	beads   repoBeads

	mu      sync.Mutex
	stores  map[string]hubstore.DevOpsStore
	roots   map[string]string
	configs map[string]config.Config
	forges  map[string]*forge.GitHub
}

var (
	_ supervisorflows.DevOpsSource = (*standaloneDevOpsKit)(nil)
	_ supervisorflows.DevOpsBeads  = (*standaloneDevOpsKit)(nil)
)

func newStandaloneDevOpsKit(targets targetResolver, logf func(string, ...any)) *standaloneDevOpsKit {
	return &standaloneDevOpsKit{
		targets: targets,
		logf:    logf,
		stores:  map[string]hubstore.DevOpsStore{},
		roots:   map[string]string{},
		configs: map[string]config.Config{},
		forges:  map[string]*forge.GitHub{},
	}
}

func (k *standaloneDevOpsKit) Targets(ctx context.Context) ([]supervisorflows.DevOpsTarget, error) {
	resolved, err := k.targets.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	var out []supervisorflows.DevOpsTarget
	for _, t := range resolved {
		if !t.Local || !t.Config.Supervisor.DevOps.Enabled {
			continue
		}
		slo, err := resolveRepoDevOpsSLO(t.RepoRoot)
		if err != nil {
			if k.logf != nil {
				k.logf("devops: %s: lifecycle config: %v", t.RepoRoot, err)
			}
			continue
		}
		if !slo.Enabled.Value {
			continue
		}
		layout, err := config.ResolveLayout(t.RepoRoot)
		if err != nil {
			if k.logf != nil {
				k.logf("devops: %s: layout: %v", t.RepoRoot, err)
			}
			continue
		}
		st, err := k.storeFor(ctx, layout)
		if err != nil {
			if k.logf != nil {
				k.logf("devops: %s: open store: %v", t.RepoRoot, err)
			}
			continue
		}
		k.mu.Lock()
		k.roots[layout.RepoKey] = t.RepoRoot
		k.configs[layout.RepoKey] = t.Config
		k.mu.Unlock()
		out = append(out, supervisorflows.DevOpsTarget{
			Repo:       devopsRepoLabel(t.RepoRoot),
			HubRepoID:  layout.RepoKey,
			ClientID:   unblockClientID(t),
			Store:      st,
			DevOps:     t.Config.Supervisor.DevOps,
			SLO:        slo,
			Guardrails: t.Config.Guardrails,
		})
	}
	return out, nil
}

func (k *standaloneDevOpsKit) storeFor(ctx context.Context, layout config.Layout) (hubstore.DevOpsStore, error) {
	k.mu.Lock()
	if st, ok := k.stores[layout.RepoKey]; ok {
		k.mu.Unlock()
		return st, nil
	}
	k.mu.Unlock()
	if err := fspath.EnsurePrivateDir(layout.RepoDir); err != nil {
		return nil, err
	}
	st, err := hubstore.OpenDevOpsSQLite(ctx, devopsSQLitePath(layout))
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	if existing, ok := k.stores[layout.RepoKey]; ok {
		k.mu.Unlock()
		_ = st.Close()
		return existing, nil
	}
	k.stores[layout.RepoKey] = st
	k.mu.Unlock()
	return st, nil
}

func (k *standaloneDevOpsKit) forgeFor(repoRoot string, cfg config.ForgeConfig) *forge.GitHub {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gh, ok := k.forges[repoRoot]; ok {
		return gh
	}
	gh := forge.NewGitHub(cfg, nil, repoRoot)
	k.forges[repoRoot] = gh
	return gh
}

func (k *standaloneDevOpsKit) Collect(ctx context.Context, t supervisorflows.DevOpsTarget, now time.Time) (supervisorflows.DevOpsCollection, error) {
	k.mu.Lock()
	repoRoot := k.roots[t.HubRepoID]
	cfg := k.configs[t.HubRepoID]
	k.mu.Unlock()
	if repoRoot == "" {
		return supervisorflows.DevOpsCollection{}, fmt.Errorf("devops: unknown local repository %q", t.HubRepoID)
	}
	gh := k.forgeFor(repoRoot, cfg.Forge)
	return collectForgeActions(ctx, gh, t.Store, t.HubRepoID, t.SLO.DefaultBranch.Value, now)
}

func (k *standaloneDevOpsKit) OpenVelocityBeads(_ context.Context, t supervisorflows.DevOpsTarget) (int, error) {
	k.mu.Lock()
	repoRoot := k.roots[t.HubRepoID]
	k.mu.Unlock()
	if repoRoot == "" {
		return 0, nil
	}
	cli, _, err := k.beads.client(repoRoot)
	if err != nil {
		return 0, fmt.Errorf("devops beads: %w", err)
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

// collectForgeActions polls GitHub Actions via gh for newly completed workflow
// runs and their jobs, skipping (runID, attempt) pairs already in store.
func collectForgeActions(ctx context.Context, gh *forge.GitHub, store hubstore.DevOpsStore, hubRepoID, branch string, now time.Time) (supervisorflows.DevOpsCollection, error) {
	res, err := gh.ListWorkflowRuns(forge.WorkflowRunsOptions{Branch: branch, MaxPages: 1})
	if err != nil {
		return supervisorflows.DevOpsCollection{}, err
	}
	if res.NotModified || len(res.Runs) == 0 {
		return supervisorflows.DevOpsCollection{}, nil
	}
	existing, err := store.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{
		HubRepoID: hubRepoID,
		Branch:    branch,
		Since:     now.Add(-30 * 24 * time.Hour),
		Limit:     5000,
	})
	if err != nil {
		return supervisorflows.DevOpsCollection{}, err
	}
	seen := make(map[string]bool, len(existing))
	for _, r := range existing {
		seen[r.RunID+"#"+strconv.Itoa(r.Attempt)] = true
	}
	const maxJobCallsPerTick = 50
	var col supervisorflows.DevOpsCollection
	jobCalls := 0
	for _, r := range res.Runs {
		runID := strconv.FormatInt(r.ID, 10)
		attempt := max(1, r.Attempt)
		if seen[runID+"#"+strconv.Itoa(attempt)] {
			continue
		}
		var cacheHit *bool
		if jobCalls < maxJobCallsPerTick {
			jobCalls++
			jr, jerr := gh.ListRunJobs(r.ID, attempt)
			if jerr == nil {
				for _, j := range jr.Jobs {
					if j.CacheHit != nil {
						if cacheHit == nil {
							v := *j.CacheHit
							cacheHit = &v
						} else if *cacheHit && !*j.CacheHit {
							v := false
							cacheHit = &v
						}
					}
					col.Jobs = append(col.Jobs, hubstore.DevOpsJob{
						HubRepoID:     hubRepoID,
						RunID:         runID,
						Attempt:       attempt,
						JobID:         strconv.FormatInt(j.ID, 10),
						JobName:       j.Name,
						RunnerClass:   j.RunnerClass,
						Conclusion:    j.Conclusion,
						StartedAt:     j.StartedAt,
						CompletedAt:   j.CompletedAt,
						QueueMS:       j.QueueMS,
						RunMS:         j.RunMS,
						CacheHit:      j.CacheHit,
						SlowestStep:   j.SlowestStep,
						SlowestStepMS: j.SlowestStepMS,
					})
				}
				if jr.Throttled {
					jobCalls = maxJobCallsPerTick
				}
			}
		}
		col.Runs = append(col.Runs, hubstore.DevOpsRun{
			HubRepoID:   hubRepoID,
			RunID:       runID,
			Attempt:     attempt,
			Workflow:    r.Workflow,
			Branch:      r.Branch,
			HeadSHA:     r.HeadSHA,
			Event:       r.Event,
			Conclusion:  strings.ToLower(r.Conclusion),
			Source:      "github-actions",
			StartedAt:   r.StartedAt,
			CompletedAt: r.CompletedAt,
			DurationMS:  r.DurationMS,
			QueueMS:     r.QueueMS,
			CacheHit:    cacheHit,
			HTMLURL:     r.URL,
			IngestedAt:  now,
		})
	}
	return col, nil
}
