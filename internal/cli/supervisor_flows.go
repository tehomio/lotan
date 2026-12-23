package cli

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/process"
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
