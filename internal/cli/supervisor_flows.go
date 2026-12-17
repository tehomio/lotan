package cli

import (
	"context"
	"fmt"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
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

// newSupervisorFlowKit registers closeout, renovate, unblock, self_release,
// alerts and deploy. A flow whose production capability this host does not
// wire yet (see the unwired list on each constructor below) fails its tick
// with a named error instead of acting on a partial view; the runner records
// that error in runtime-state.json and wakes nobody.
func newSupervisorFlowKit(cfg config.Config, home string, server config.Server, logf func(string, ...any)) (supervisorFlowKit, error) {
	reg, err := supervisorflows.NewRegistry(
		// Closeout needs an epic source, git and gh adapters; Unblock needs a
		// loop-state source; Deploy needs a deploy-bead source and a durable
		// approvals surface. None has a production adapter yet.
		&supervisorflows.CloseoutFlow{},
		&supervisorflows.RenovateFlow{},
		&supervisorflows.UnblockFlow{},
		newSelfReleaseFlow(cfg),
		&supervisorflows.AlertsFlow{Home: home},
		&supervisorflows.DeployFlow{},
	)
	if err != nil {
		return supervisorFlowKit{}, err
	}
	relay, err := supervisorFlowRelay(server, logf)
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

// supervisorFlowRelay reaches lotan loops through the Hub's relay routes when
// [server] is enabled; otherwise every action reports ErrRelayUnsupported, so
// a flow degrades to a wake or a log line instead of failing.
func supervisorFlowRelay(server config.Server, logf func(string, ...any)) (supervisorflows.ActionRelay, error) {
	if !server.Enabled {
		return noRelay{}, nil
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	return supervisorflows.HubRelay{
		BaseURL: base,
		Token:   lazyHubToken(server.TokenFile, func(msg string) { logf("%s", msg) }),
	}, nil
}

// noRelay is the ActionRelay of a supervisor with no Hub to relay through.
type noRelay struct{}

var errNoHub = fmt.Errorf("%w: [server] is not enabled, so there is no hub to relay through", supervisorflows.ErrRelayUnsupported)

func (noRelay) ClearExhausted(context.Context, string, string, string) error { return errNoHub }
func (noRelay) DrainAdd(context.Context, string, string, string) error       { return errNoHub }
func (noRelay) KillPane(context.Context, string, string, string, string) error {
	return errNoHub
}
