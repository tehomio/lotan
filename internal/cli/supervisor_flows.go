package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/telemetry"
)

// supervisorFlowKit is the seven deterministic flows (design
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
func newSupervisorFlowKit(cfg config.Config, home string, server config.Server, logf func(string, ...any), stderr io.Writer) (supervisorFlowKit, error) {
	hub, err := newHubAPIClient(server, logf, stderr)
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
// self_release, alerts, chores, deploy, defects and security with their production adapters, plus one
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
	defectBeads := &bdDefectBeads{}
	flows := []supervisorflows.Flow{
		&supervisorflows.CloseoutFlow{
			Source: &prodCloseoutSource{targets: targets, logf: logf},
			Git:    gitCloseout{run: process.Default, gh: forge.NewGHRunner(cfg.Forge, nil)},
			GH:     ghCloseout{cfg: cfg.Forge},
		},
		&supervisorflows.RenovateFlow{Beads: &bdFixBeads{}, Targets: renovateTargets(targets, hub)},
		&supervisorflows.ChoresFlow{Beads: &bdChoreBeads{}, Repos: choreRepos(targets)},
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
			Factory:    newArchivedFactorySource(devopsKit),
			Metrics:    &standaloneDevOpsMetrics{limiter: telemetry.NewDevOpsLabelLimiter()},
		},
		&supervisorflows.DefectsFlow{
			Beads:   defectBeads,
			Origins: defectBeads,
			Reverts: gitDefectReverts{run: process.Default},
			Targets: defectsTargets(targets, &defectsStores{}),
		},
		// Standalone security has no approvals surface and no rotator:
		// rotation executes only on lotan-server, so gated PRs and leaks
		// surface as wakes and needs-human beads.
		&supervisorflows.SecurityFlow{
			Beads:   &bdSecurityBeads{},
			Mirror:  gitSecurityMirror{},
			Targets: securityTargets(targets, &securityStores{}, logf),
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
// [supervisor.renovate] is enabled, each with its own guardrails, forge,
// deploy-on-merge flag, rollout hold state, and loop to admit a fix bead on.
func renovateTargets(targets targetResolver, hub *hubAPIClient) func(context.Context) ([]supervisorflows.RenovateTarget, error) {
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
			deploys := localDeploysOnMerge(t)
			held, holdReason := localRenovateRolloutHold(ctx, hub, t, deploys)
			out = append(out, supervisorflows.RenovateTarget{
				RepoRoot:          t.RepoRoot,
				Renovate:          t.Config.Supervisor.Renovate,
				Guardrails:        t.Config.Guardrails,
				Forge:             supervisorforge.NewGH(t.Config.Forge, nil),
				ClientID:          unblockClientID(t),
				DeploysOnMerge:    deploys,
				RolloutHold:       held,
				RolloutHoldReason: holdReason,
			})
		}
		return out, nil
	}
}

// localRenovateRolloutHold consults the Hub's release-train holds, active
// deploy soaks, and non-terminal post-merge release runs for a local target.
// When the repository deploys on merge and no hold source is configured or
// readable, it fails closed (RolloutHold=true) so Renovate merges wait until
// rollout/soak state can be verified.
func localRenovateRolloutHold(ctx context.Context, hub *hubAPIClient, t supervisorTarget, deploysOnMerge bool) (bool, string) {
	if hub == nil {
		if deploysOnMerge {
			return true, "repository deploys on merge and no hub hold source is configured (failing closed)"
		}
		return false, ""
	}
	cfg := t.Config
	if cfg.RepoRoot == "" {
		cfg.RepoRoot = t.RepoRoot
	}
	repoID, err := hubRepoIDFor(cfg)
	if err != nil || repoID == "" {
		if deploysOnMerge || t.ClientID != "" {
			return true, "cannot identify hub repository for rollout hold check (failing closed)"
		}
		return false, ""
	}
	qctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
	defer cancel()

	// 1. Release train holds (release_hold / deploy_hold).
	raw, err := hub.call(qctx, serverAction{method: http.MethodGet, path: repoPath(repoID, "release-train")})
	if err != nil {
		var refused *hubActionError
		if !deploysOnMerge && errors.As(err, &refused) && refused.status == http.StatusNotFound {
			return false, ""
		}
		return true, "hub release-train state unreadable (failing closed)"
	}
	var rt struct {
		DeployHold                bool   `json:"deployHold"`
		ReleaseHold               bool   `json:"releaseHold"`
		HoldReason                string `json:"holdReason"`
		RenovateRolloutHold       *bool  `json:"renovateRolloutHold"`
		RenovateRolloutHoldReason string `json:"renovateRolloutHoldReason"`
	}
	if err := json.Unmarshal(raw, &rt); err != nil {
		return true, "hub release-train response unreadable (failing closed)"
	}
	if rt.ReleaseHold {
		return true, "release hold is active"
	}
	if rt.DeployHold {
		return true, "deploy hold is active"
	}
	if rt.RenovateRolloutHold != nil {
		if *rt.RenovateRolloutHold {
			reason := strings.TrimSpace(rt.RenovateRolloutHoldReason)
			if reason == "" {
				reason = "renovate rollout hold is active"
			}
			return true, reason
		}
		return false, ""
	}

	// 2. Active deploy soaks.
	soakRaw, err := hub.call(qctx, serverAction{method: http.MethodGet, path: repoPath(repoID, "soaks") + "?limit=20"})
	if err != nil {
		var refused *hubActionError
		if !errors.As(err, &refused) || refused.status != http.StatusNotImplemented {
			return true, "hub deploy soak state unreadable (failing closed)"
		}
	} else {
		var soaksDoc struct {
			Soaks []struct {
				SoakID string `json:"soakId"`
				Status string `json:"status"`
			} `json:"soaks"`
		}
		if err := json.Unmarshal(soakRaw, &soaksDoc); err != nil {
			return true, "hub deploy soak response unreadable (failing closed)"
		}
		for _, sk := range soaksDoc.Soaks {
			if sk.Status == "verifying" || sk.Status == "soaking" {
				return true, fmt.Sprintf("deploy soak %s is %s", sk.SoakID, sk.Status)
			}
		}
	}

	// 3. Active post-merge release runs.
	runs, err := listReleaseRuns(qctx, hub, repoID, releaseRunListLimit)
	if err != nil {
		var refused *hubActionError
		if !errors.As(err, &refused) || refused.status != http.StatusNotImplemented {
			return true, "hub release run state unreadable (failing closed)"
		}
	} else {
		for _, run := range runs.Runs {
			if hubstore.ReleaseRunHoldsRenovate(run.State) {
				return true, fmt.Sprintf("release run %s is %s", run.RunID, run.State)
			}
		}
	}
	return false, ""
}

// localDeploysOnMerge reports whether a local repository's merges deploy live
// based on its supervisor deploy config or lifecycle release pipeline /
// deploy_adapter declarations.
func localDeploysOnMerge(t supervisorTarget) bool {
	if t.Config.Supervisor.Deploy.Enabled {
		return true
	}
	opts, err := config.LifecycleOptions(t.RepoRoot)
	if err != nil {
		return false
	}
	if rp, err := lifecycleconfig.ResolveReleasePipelineLayered(opts); err == nil {
		if rp.Archetype.Value == hubstore.ReleaseArchetypeContinuousGitOps ||
			rp.Archetype.Value == hubstore.ReleaseArchetypeStagedMonorepo {
			return true
		}
	}
	if eff, err := lifecycleconfig.ResolveLayered(opts); err == nil && eff.DeployAdapter.Value != nil {
		return true
	}
	return false
}

// securityTargets lists, each tick, the local repositories whose layered
// [supervisor.security] is enabled, each with its own guardrails, forge,
// standalone security store and loop to admit a CVE bead on. A repository
// whose store cannot open is skipped with a log line, not the whole tick.
func securityTargets(targets targetResolver, stores *securityStores, logf func(string, ...any)) func(context.Context) ([]supervisorflows.SecurityTarget, error) {
	return func(ctx context.Context) ([]supervisorflows.SecurityTarget, error) {
		resolved, err := targets.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		var out []supervisorflows.SecurityTarget
		for _, t := range resolved {
			if !t.Local || !t.Config.Supervisor.Security.Enabled {
				continue
			}
			st, repoID, err := stores.open(ctx, t.RepoRoot)
			if err != nil {
				if logf != nil {
					logf("security: %s: opening the security store: %v", t.RepoRoot, err)
				}
				continue
			}
			out = append(out, supervisorflows.SecurityTarget{
				RepoRoot:   t.RepoRoot,
				HubRepoID:  repoID,
				Security:   t.Config.Supervisor.Security,
				Guardrails: t.Config.Guardrails,
				Forge:      supervisorforge.NewGH(t.Config.Forge, nil),
				Store:      st,
				ClientID:   unblockClientID(t),
			})
		}
		return out, nil
	}
}

// securityStoreName is the standalone security store's file under a
// repository's home directory: ~/.lotan/repos/<key>/security.sqlite.
const securityStoreName = "security.sqlite"

// standaloneSecurityStore is where repoRoot's standalone security store lives
// and the hub_repo_id its rows carry: the layout's RepoKey, stable across
// every linked worktree of the repository.
func standaloneSecurityStore(repoRoot string) (path, repoID string, err error) {
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(layout.RepoDir, securityStoreName), layout.RepoKey, nil
}

// securityStores opens each repository's standalone security store once and
// keeps it for the life of the supervisor process.
type securityStores struct {
	mu     sync.Mutex
	stores map[string]hubstore.SecurityStore
}

func (s *securityStores) open(ctx context.Context, repoRoot string) (hubstore.SecurityStore, string, error) {
	path, repoID, err := standaloneSecurityStore(repoRoot)
	if err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.stores[path]; ok {
		return st, repoID, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, "", err
	}
	st, err := hubstore.OpenSecuritySQLite(ctx, path)
	if err != nil {
		return nil, "", err
	}
	if s.stores == nil {
		s.stores = map[string]hubstore.SecurityStore{}
	}
	s.stores[path] = st
	return st, repoID, nil
}

// bdSecurityBeads is the supervisorflows.SecurityBeads over the repositories'
// bd trackers: it lists the unfinished beads carrying a security label and
// files new ones with `bd create --json`.
type bdSecurityBeads struct{ bdFixBeads }

var _ supervisorflows.SecurityBeads = (*bdSecurityBeads)(nil)

// OpenSecurityBeads implements supervisorflows.SecurityBeads.
func (b *bdSecurityBeads) OpenSecurityBeads(_ context.Context, repoRoot string) ([]supervisorflows.SecurityBead, error) {
	cli, _, err := b.client(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("security beads: %w", err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("security beads: %w", err)
	}
	out := []supervisorflows.SecurityBead{}
	for _, r := range records {
		if slices.ContainsFunc(r.Labels, func(l string) bool {
			return l == supervisorflows.SecurityCVELabel || l == supervisorflows.SecuritySecretLeakLabel || l == supervisorflows.SecurityAuditLabel
		}) {
			out = append(out, supervisorflows.SecurityBead{ID: r.ID, Title: r.Title, Labels: slices.Clone(r.Labels)})
		}
	}
	return out, nil
}

// FileSecurityBead implements supervisorflows.SecurityBeads.
func (b *bdSecurityBeads) FileSecurityBead(ctx context.Context, repoRoot string, spec supervisorflows.FixBeadSpec) (string, error) {
	return b.FileFixBead(ctx, repoRoot, spec)
}

// securityGitTimeout bounds each git plumbing call of the audit mirror.
const securityGitTimeout = 30 * time.Second

// gitSecurityMirror is the standalone supervisorflows.SecurityMirror: git
// plumbing (rev-parse, ls-tree, show) over the checkout's object store at the
// default branch head (origin/HEAD, else HEAD). It never checks anything out
// and runs no hook.
type gitSecurityMirror struct{ run process.Runner }

func (g gitSecurityMirror) git(repoRoot string, args ...string) (string, error) {
	run := g.run
	if run == nil {
		run = process.Default
	}
	res, err := run.Run(append([]string{"git", "-C", repoRoot}, args...), process.Options{Cwd: repoRoot, Timeout: securityGitTimeout, Env: config.GitEnv()})
	if err != nil {
		return "", fmt.Errorf("git %s failed", args[0])
	}
	return res.Stdout, nil
}

func (g gitSecurityMirror) head(repoRoot string) (string, error) {
	for _, ref := range []string{"origin/HEAD", "HEAD"} {
		if out, err := g.git(repoRoot, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			if sha := strings.TrimSpace(out); sha != "" {
				return sha, nil
			}
		}
	}
	return "", errors.New("no default branch head")
}

// ReadHeadFile implements supervisorflows.SecurityMirror.
func (g gitSecurityMirror) ReadHeadFile(_ context.Context, repoRoot, rel string) ([]byte, string, error) {
	head, err := g.head(repoRoot)
	if err != nil {
		return nil, "", err
	}
	listed, err := g.git(repoRoot, "ls-tree", "--name-only", head, "--", rel)
	if err != nil {
		return nil, head, err
	}
	if strings.TrimSpace(listed) != rel {
		return nil, head, fmt.Errorf("%s: %w", rel, os.ErrNotExist)
	}
	out, err := g.git(repoRoot, "show", head+":"+rel)
	if err != nil {
		return nil, head, err
	}
	return []byte(out), head, nil
}

// ListHeadFiles implements supervisorflows.SecurityMirror.
func (g gitSecurityMirror) ListHeadFiles(_ context.Context, repoRoot, head string) ([]string, error) {
	out, err := g.git(repoRoot, "ls-tree", "-r", "-z", "--name-only", head)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// choreRepos names the local repositories whose human chores the chores flow
// scans: every local target, since a chore bead lives in its repository's
// tracker.
func choreRepos(targets targetResolver) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		resolved, err := targets.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, t := range resolved {
			if t.Local && t.RepoRoot != "" {
				out = append(out, t.RepoRoot)
			}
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
			// DurationMS stores queue + execution, as the hub's devopsRunOf
			// does: forge.ActionsRun.DurationMS excludes the queue, and
			// devops.RunMS subtracts QueueMS again to recover run time.
			DurationMS: max(0, r.DurationMS) + max(0, r.QueueMS),
			QueueMS:    max(0, r.QueueMS),
			CacheHit:   cacheHit,
			HTMLURL:    r.URL,
			IngestedAt: now,
		})
	}
	return col, nil
}

// defectsTargets lists, each tick, the local repositories whose layered
// [supervisor.defects] is enabled, each with its own standalone SQLite store
// (config.DefectsStorePath), keyed by the layout repository key. A
// repository whose store cannot be opened is skipped this tick.
func defectsTargets(targets targetResolver, stores *defectsStores) func(context.Context) ([]supervisorflows.DefectsTarget, error) {
	return func(ctx context.Context) ([]supervisorflows.DefectsTarget, error) {
		resolved, err := targets.Resolve(ctx)
		if err != nil {
			return nil, err
		}
		var out []supervisorflows.DefectsTarget
		var errsOut []error
		for _, t := range resolved {
			if !t.Local || !t.Config.Supervisor.Defects.Enabled {
				continue
			}
			key, store, err := stores.open(ctx, t.RepoRoot)
			if err != nil {
				errsOut = append(errsOut, fmt.Errorf("%s: %w", t.RepoRoot, err))
				continue
			}
			out = append(out, supervisorflows.DefectsTarget{
				RepoID:   key,
				RepoRoot: t.RepoRoot,
				ClientID: unblockClientID(t),
				Policy:   t.Config.Supervisor.Defects,
				Store:    store,
			})
		}
		if len(out) == 0 && len(errsOut) > 0 {
			return nil, errors.Join(errsOut...)
		}
		return out, nil
	}
}

// defectsStores opens each repository's standalone defect store once and
// keeps it for the life of the supervisor process.
type defectsStores struct {
	mu     sync.Mutex
	byRoot map[string]defectsStoreEntry
}

type defectsStoreEntry struct {
	key   string
	store hubstore.Store
}

func (s *defectsStores) open(ctx context.Context, root string) (string, hubstore.Store, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.byRoot[root]; ok {
		return e.key, e.store, nil
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return "", nil, err
	}
	if err := fspath.EnsurePrivateDir(layout.RepoDir); err != nil {
		return "", nil, fmt.Errorf("defect store directory: %w", err)
	}
	store, err := hubstore.OpenDefectsSQLite(ctx, config.DefectsStorePath(layout))
	if err != nil {
		return "", nil, fmt.Errorf("opening the defect store: %w", err)
	}
	if s.byRoot == nil {
		s.byRoot = map[string]defectsStoreEntry{}
	}
	s.byRoot[root] = defectsStoreEntry{key: layout.RepoKey, store: store}
	return layout.RepoKey, store, nil
}

// bdDefectBeads is the supervisorflows.DefectBeads over a repository's bd
// tracker: it files forward-fix beads with `bd create --json`, carrying the
// non-blocking caused-by edge and metadata.defect_origin, and reads their
// status.
type bdDefectBeads struct{ repoBeads }

var (
	_ supervisorflows.DefectBeads    = (*bdDefectBeads)(nil)
	_ supervisorflows.DefectsOrigins = (*bdDefectBeads)(nil)
)

// defectOriginTimeout bounds reading a deployed commit's subject.
const defectOriginTimeout = 10 * time.Second

// DeployOrigin implements supervisorflows.DefectsOrigins over the
// repository's bd tracker and local checkout: the soak's deploy bead, an
// unfinished deploy bead whose approval attestation names the commit, and
// the deployed merge commit's subject, each confirmed with bd and walked to
// its epic.
func (b *bdDefectBeads) DeployOrigin(_ context.Context, t supervisorflows.DefectsTarget, q supervisorflows.DeployOriginQuery) (supervisorflows.DeployOrigin, error) {
	cli, dir, err := b.client(t.RepoRoot)
	if err != nil {
		return supervisorflows.DeployOrigin{}, fmt.Errorf("defect origin: %w", err)
	}
	runner := b.Runner
	if runner == nil {
		runner = process.Default
	}
	src := supervisorflows.DeployOriginSources{
		Show: cli.Show,
		DeployBeads: func() ([]beads.Record, error) {
			open, err := cli.Unfinished()
			return slices.DeleteFunc(open, func(r beads.Record) bool {
				return !selection.IsDeployBead(selection.Candidate{Labels: r.Labels})
			}), err
		},
		IDPrefix: trackerPrefix(dir),
	}
	if t.RepoRoot != "" {
		src.CommitSubject = func(sha string) (string, error) {
			res, err := runner.Run([]string{"git", "-C", t.RepoRoot, "log", "-1", "--format=%s", sha + "^{commit}", "--"}, process.Options{Timeout: defectOriginTimeout})
			if err != nil {
				if gitObjectNotFound(err) {
					return "", nil
				}
				return "", err
			}
			return strings.TrimSpace(res.Stdout), nil
		}
		src.ResolveRelease = func(release string) (string, error) {
			for _, ref := range supervisorflows.ReleaseTagCandidates(release) {
				res, err := runner.Run([]string{"git", "-C", t.RepoRoot, "rev-parse", "--verify", "--quiet", ref + "^{commit}"}, process.Options{Timeout: defectOriginTimeout})
				if err != nil {
					if gitRevNotFound(err) {
						continue
					}
					return "", err
				}
				if s := strings.TrimSpace(res.Stdout); supervisorflows.ValidDeploySHA(s) {
					return s, nil
				}
			}
			return "", nil
		}
		src.FileCommit = func(filePath string) (string, error) {
			headRef, _, err := repoDefaultHeadRef(t.RepoRoot, runner)
			if err != nil || headRef == "" {
				return "", err
			}
			res, err := runner.Run([]string{"git", "-C", t.RepoRoot, "log", "-1", "--format=%H", headRef, "--", filePath}, process.Options{Timeout: defectOriginTimeout})
			if err != nil {
				if gitObjectNotFound(err) {
					return "", nil
				}
				return "", err
			}
			return strings.TrimSpace(res.Stdout), nil
		}
		src.HeadCommit = func() (string, error) {
			_, sha, err := repoDefaultHeadRef(t.RepoRoot, runner)
			return sha, err
		}
	}
	return supervisorflows.CorrelateDeployOrigin(src, q)
}

func repoDefaultHeadRef(repoRoot string, runner process.Runner) (string, string, error) {
	refs := []string{
		"refs/remotes/origin/HEAD",
		"refs/remotes/origin/main",
		"refs/remotes/origin/master",
		"refs/heads/main",
		"refs/heads/master",
		"HEAD",
	}
	for _, ref := range refs {
		res, err := runner.Run([]string{"git", "-C", repoRoot, "rev-parse", "--verify", "--quiet", ref + "^{commit}"}, process.Options{Timeout: defectOriginTimeout})
		if err != nil {
			if gitRevNotFound(err) {
				continue
			}
			return "", "", err
		}
		if sha := strings.TrimSpace(res.Stdout); supervisorflows.ValidDeploySHA(sha) {
			return ref, sha, nil
		}
	}
	return "", "", nil
}

func gitRevNotFound(err error) bool {
	var failed *process.CommandFailed
	return errors.As(err, &failed) && failed.Result.ReturnCode == 1
}

func gitObjectNotFound(err error) bool {
	var failed *process.CommandFailed
	if !errors.As(err, &failed) || failed.Result.ReturnCode != 128 {
		return false
	}
	s := strings.ToLower(failed.Result.Stderr)
	return strings.Contains(s, "unknown revision") || strings.Contains(s, "bad revision") ||
		strings.Contains(s, "not a valid object") || strings.Contains(s, "needed a single revision")
}

// FileDefectBead implements supervisorflows.DefectBeads. Every value rides in
// one "--flag=value" word, so a title that starts with a hyphen is still only
// a value.
func (b *bdDefectBeads) FileDefectBead(_ context.Context, t supervisorflows.DefectsTarget, spec supervisorflows.DefectBeadSpec) (string, error) {
	if strings.TrimSpace(spec.Title) == "" {
		return "", errors.New("defect beads: a defect bead needs a title")
	}
	_, dir, err := b.client(t.RepoRoot)
	if err != nil {
		return "", fmt.Errorf("defect beads: %w", err)
	}
	argv := []string{beads.Bin, "create", "--json", "--title=" + spec.Title, "--priority=" + strconv.Itoa(spec.Priority)}
	if spec.Description != "" {
		argv = append(argv, "--description="+spec.Description)
	}
	if spec.Type != "" {
		argv = append(argv, "--type="+spec.Type)
	}
	if len(spec.Labels) > 0 {
		argv = append(argv, "--labels="+strings.Join(spec.Labels, ","))
	}
	var deps []string
	for _, id := range spec.CausedBy {
		if !beads.ValidID(id) {
			return "", fmt.Errorf("defect beads: caused-by target %q is not a bead id", supervisorflows.Scrub(id, 64))
		}
		deps = append(deps, beads.CausedByDependency+":"+id)
	}
	if len(deps) > 0 {
		argv = append(argv, "--deps="+strings.Join(deps, ","))
	}
	if len(spec.Metadata) > 0 {
		if !json.Valid(spec.Metadata) {
			return "", errors.New("defect beads: metadata is not JSON")
		}
		argv = append(argv, "--metadata="+string(spec.Metadata))
	}
	runner := b.Runner
	if runner == nil {
		runner = process.Default
	}
	res, err := runner.Run(argv, process.Options{Cwd: dir})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return "", errs.Beadsf("defect beads: %s", failed.Result.Describe())
		}
		return "", fmt.Errorf("defect beads: bd create: %w", err)
	}
	return createdBeadID(res.Stdout)
}

// DefectBeadClosed implements supervisorflows.DefectBeads.
func (b *bdDefectBeads) DefectBeadClosed(_ context.Context, t supervisorflows.DefectsTarget, id string) (bool, error) {
	if !beads.ValidID(id) {
		return false, fmt.Errorf("defect beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := b.client(t.RepoRoot)
	if err != nil {
		return false, fmt.Errorf("defect beads: %w", err)
	}
	status, err := cli.StatusOf(id)
	if err != nil {
		return false, fmt.Errorf("defect beads: %w", err)
	}
	return status == "closed", nil
}

// AnnotateDefectOrigin implements supervisorflows.DefectBeads.
func (b *bdDefectBeads) AnnotateDefectOrigin(_ context.Context, t supervisorflows.DefectsTarget, id string, o defects.Origin) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("defect beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := b.client(t.RepoRoot)
	if err != nil {
		return fmt.Errorf("defect beads: %w", err)
	}
	if err := supervisorflows.AnnotateDefectOrigin(cli, id, o); err != nil {
		return fmt.Errorf("defect beads: %w", err)
	}
	return nil
}

// Bounds of one inbound revert poll.
const (
	defectRevertPollMax     = 100
	defectRevertPollTimeout = 30 * time.Second
)

// gitDefectReverts is the supervisorflows.DefectsRevertSource over a local
// checkout: the revert commits that reached HEAD since the last poll,
// normalized by the git-revert mapper. It only reads history; Lotan never
// reverts.
type gitDefectReverts struct{ run process.Runner }

var _ supervisorflows.DefectsRevertSource = gitDefectReverts{}

// RevertEvents implements supervisorflows.DefectsRevertSource. A since ref
// the checkout no longer knows (a force-push) resets the poll to HEAD.
func (g gitDefectReverts) RevertEvents(_ context.Context, t supervisorflows.DefectsTarget, since string) ([]defects.Event, string, error) {
	git := func(args ...string) (string, error) {
		res, err := g.run.Run(append([]string{"git", "-C", t.RepoRoot}, args...), process.Options{Timeout: defectRevertPollTimeout})
		return res.Stdout, err
	}
	out, err := git("rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, "", fmt.Errorf("reading HEAD: %w", err)
	}
	head := strings.TrimSpace(out)
	if since == "" || since == head {
		return nil, head, nil
	}
	log, err := git("log", "--reverse", "-n", strconv.Itoa(defectRevertPollMax), "-i",
		"--grep=^revert ", "--grep=this reverts commit", "--format=%H%x1f%cI%x1f%B%x1e", since+".."+head)
	if err != nil {
		return nil, head, fmt.Errorf("listing reverts since %s: %w", shortRef(since), err)
	}
	var events []defects.Event
	var errsOut []error
	for rec := range strings.SplitSeq(log, "\x1e") {
		fields := strings.SplitN(strings.TrimLeft(rec, "\n"), "\x1f", 3)
		if len(fields) != 3 {
			continue
		}
		body, err := json.Marshal(map[string]string{
			"repo": t.RepoRoot, "id": fields[0], "timestamp": fields[1], "message": fields[2],
		})
		if err != nil {
			continue
		}
		evs, err := defects.NormalizeWebhook(defects.SourceGitRevert, body, defects.NormalizeOptions{
			Source: "git-revert", Repo: t.RepoRoot, DeliveryID: fields[0], Now: time.Now().UTC(),
		})
		if err != nil {
			errsOut = append(errsOut, fmt.Errorf("commit %s: %w", shortRef(fields[0]), err))
			continue
		}
		events = append(events, evs...)
	}
	return events, head, errors.Join(errsOut...)
}

func shortRef(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
