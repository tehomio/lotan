package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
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
// self_release, alerts, deploy and defects with their production adapters, plus one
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

	defectBeads := &bdDefectBeads{}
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
		&supervisorflows.DefectsFlow{
			Beads:   defectBeads,
			Origins: defectBeads,
			Reverts: gitDefectReverts{run: process.Default},
			Targets: defectsTargets(targets, &defectsStores{}),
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
