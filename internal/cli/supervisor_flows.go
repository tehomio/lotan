package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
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
// self_release, alerts, deploy and security with their production adapters, plus one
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

// noRelay is the ActionRelay of a supervisor with no Hub to relay through.
type noRelay struct{}

var errNoHub = fmt.Errorf("%w: [server] is not enabled, so there is no hub to relay through", supervisorflows.ErrRelayUnsupported)

func (noRelay) ClearExhausted(context.Context, string, string, string) error { return errNoHub }
func (noRelay) DrainAdd(context.Context, string, string, string) error       { return errNoHub }
func (noRelay) KillPane(context.Context, string, string, string, string) error {
	return errNoHub
}
