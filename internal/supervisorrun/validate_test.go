package supervisorrun

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

type stubAlertBeads struct{}

func (stubAlertBeads) OpenAlertBeads(context.Context, string, string) ([]supervisorflows.AlertBead, error) {
	return nil, nil
}
func (stubAlertBeads) CommentBead(context.Context, string, string, string) error { return nil }

type stubFixBeads struct{}

func (stubFixBeads) OpenFixBeads(context.Context, string) ([]supervisorflows.FixBead, error) {
	return nil, nil
}

func (stubFixBeads) FileFixBead(context.Context, string, supervisorflows.FixBeadSpec) (string, error) {
	return "", nil
}

type stubDevOpsStateStore struct{}

func (stubDevOpsStateStore) Load(context.Context) ([]byte, bool, error) { return nil, false, nil }
func (stubDevOpsStateStore) Save(context.Context, int, []byte, time.Time) error {
	return nil
}

// allEnabled is a supervisor config with every built-in plugin switched on.
func allEnabled() config.Supervisor {
	sup := config.Supervisor{}
	sup.Alerts.Enabled = true
	sup.Closeout.Enabled = true
	sup.Deploy.Enabled = true
	sup.DevOps.Enabled = true
	sup.Defects.Enabled = true
	sup.HostHygiene.Enabled = true
	sup.Renovate.Enabled = true
	sup.SelfRelease.Enabled = true
	sup.Security.Enabled = true
	sup.Unblock.Enabled = true
	sup.Vault.Enabled = true
	return sup
}

// wiredFlows are the production-shaped flows, each with every adapter set.
type wiredFlows struct {
	closeout *supervisorflows.CloseoutFlow
	unblock  *supervisorflows.UnblockFlow
	deploy   *supervisorflows.DeployFlow
	release  *supervisorflows.SelfReleaseFlow
	alerts   *supervisorflows.AlertsFlow
	renovate *supervisorflows.RenovateFlow
	devops   *supervisorflows.DevOpsFlow
	defects  *supervisorflows.DefectsFlow
	security *supervisorflows.SecurityFlow
}

func wiredRunner(t *testing.T) (RunnerConfig, *wiredFlows) {
	t.Helper()
	rel := &supervisorflows.FakeSelfRelease{}
	w := &wiredFlows{
		closeout: &supervisorflows.CloseoutFlow{Source: &supervisorflows.FakeCloseoutSource{}, Git: &supervisorflows.FakeCloseoutGit{}, GH: &supervisorflows.FakeCloseoutGH{}},
		unblock:  &supervisorflows.UnblockFlow{Source: &supervisorflows.FakeUnblockSource{}},
		deploy:   &supervisorflows.DeployFlow{Source: &supervisorflows.FakeDeploySource{}, Approvals: &supervisorflows.FakeDeployApprovals{}},
		release:  &supervisorflows.SelfReleaseFlow{Git: rel, CI: rel, Host: rel, Approvals: rel},
		alerts:   &supervisorflows.AlertsFlow{Beads: stubAlertBeads{}, FeedClient: &supervisorflows.AlertsFeedClient{}},
		renovate: &supervisorflows.RenovateFlow{Beads: stubFixBeads{}},
		devops: &supervisorflows.DevOpsFlow{
			Targets:    func(context.Context) ([]supervisorflows.DevOpsTarget, error) { return nil, nil },
			StateStore: stubDevOpsStateStore{},
		},
		defects: &supervisorflows.DefectsFlow{
			Beads:   &supervisorflows.FakeDefectBeads{},
			Targets: func(context.Context) ([]supervisorflows.DefectsTarget, error) { return nil, nil },
		},
		security: &supervisorflows.SecurityFlow{
			Beads:   &supervisorflows.FakeSecurityBeads{},
			Targets: func(context.Context) ([]supervisorflows.SecurityTarget, error) { return nil, nil },
		},
	}
	reg, err := supervisorflows.NewRegistry(w.closeout, w.unblock, w.deploy, w.release, w.alerts, w.renovate, w.defects, w.devops, w.security)
	if err != nil {
		t.Fatal(err)
	}
	rc := RunnerConfig{
		SupervisorID: "host:default",
		Runtime:      config.DefaultSupervisorRuntime(),
		Driver:       newFakeDriver(),
		Store:        NewStore(testHome(t)),
		Plugins:      &fakePlugins{},
		Status:       &fakeStatus{calls: make(chan struct{}, 1)},
		Vault:        &fakeVault{calls: make(chan struct{}, 1)},
		Tmp:          &fakeTmp{used: []float64{1}},
		Flows:        reg,
		VaultConfig:  allEnabled().Vault,
		HostHygiene:  allEnabled().HostHygiene,
		FlowEnv:      supervisorflows.Env{Config: allEnabled(), Forge: supervisorforge.NewFakeClient(), Relay: &supervisorflows.FakeRelay{}},
	}
	return rc, w
}

func TestValidateRunnerWiringAcceptsAFullyWiredRunner(t *testing.T) {
	rc, _ := wiredRunner(t)
	if err := ValidateRunnerWiring(rc, allEnabled()); err != nil {
		t.Fatalf("ValidateRunnerWiring = %v, want nil for a fully wired runner", err)
	}
}

func TestValidateRunnerWiringIgnoresDisabledPlugins(t *testing.T) {
	rc, _ := wiredRunner(t)
	rc.Vault, rc.Tmp, rc.Flows = nil, nil, nil
	if err := ValidateRunnerWiring(rc, config.Supervisor{}); err != nil {
		t.Fatalf("ValidateRunnerWiring = %v, want nil when no plugin is enabled", err)
	}
}

func TestValidateRunnerWiringRefusesAnyUnwiredEnabledPlugin(t *testing.T) {
	cases := []struct {
		name   string
		plugin string
		unwire func(*RunnerConfig, *wiredFlows)
	}{
		{"driver", "", func(rc *RunnerConfig, _ *wiredFlows) { rc.Driver = nil }},
		{"store", "", func(rc *RunnerConfig, _ *wiredFlows) { rc.Store = nil }},
		{"plugin registry", "", func(rc *RunnerConfig, _ *wiredFlows) { rc.Plugins = nil }},
		{"status collector", "", func(rc *RunnerConfig, _ *wiredFlows) { rc.Status = nil }},
		{"vault renewer", "vault", func(rc *RunnerConfig, _ *wiredFlows) { rc.Vault = nil }},
		{"tmp cleaner", "host_hygiene", func(rc *RunnerConfig, _ *wiredFlows) { rc.Tmp = nil }},
		{"closeout source", "closeout", func(_ *RunnerConfig, w *wiredFlows) { w.closeout.Source = nil }},
		{"closeout git", "closeout", func(_ *RunnerConfig, w *wiredFlows) { w.closeout.Git = nil }},
		{"closeout gh", "closeout", func(_ *RunnerConfig, w *wiredFlows) { w.closeout.GH = nil }},
		{"unblock source", "unblock", func(_ *RunnerConfig, w *wiredFlows) { w.unblock.Source = nil }},
		{"deploy source", "deploy", func(_ *RunnerConfig, w *wiredFlows) { w.deploy.Source = nil }},
		{"deploy approvals", "deploy", func(_ *RunnerConfig, w *wiredFlows) { w.deploy.Approvals = nil }},
		{"self-release git", "self_release", func(_ *RunnerConfig, w *wiredFlows) { w.release.Git = nil }},
		{"self-release ci", "self_release", func(_ *RunnerConfig, w *wiredFlows) { w.release.CI = nil }},
		{"self-release host", "self_release", func(_ *RunnerConfig, w *wiredFlows) { w.release.Host = nil }},
		{"self-release approvals", "self_release", func(_ *RunnerConfig, w *wiredFlows) { w.release.Approvals = nil }},
		{"alerts beads", "alerts", func(_ *RunnerConfig, w *wiredFlows) { w.alerts.Beads = nil }},
		{"alerts feed client", "alerts", func(_ *RunnerConfig, w *wiredFlows) { w.alerts.FeedClient = nil }},
		{"renovate beads", "renovate", func(_ *RunnerConfig, w *wiredFlows) { w.renovate.Beads = nil }},
		{"devops targets", "devops", func(_ *RunnerConfig, w *wiredFlows) { w.devops.Targets = nil }},
		{"devops state store", "devops", func(_ *RunnerConfig, w *wiredFlows) { w.devops.StateStore = nil }},
		{"defects beads", "defects", func(_ *RunnerConfig, w *wiredFlows) { w.defects.Beads = nil }},
		{"defects store", "defects", func(_ *RunnerConfig, w *wiredFlows) { w.defects.Targets = nil }},
		{"security beads", "security", func(_ *RunnerConfig, w *wiredFlows) { w.security.Beads = nil }},
		{"security store", "security", func(_ *RunnerConfig, w *wiredFlows) { w.security.Targets = nil }},
		{"forge", "closeout", func(rc *RunnerConfig, _ *wiredFlows) { rc.FlowEnv.Forge = nil }},
		{"relay", "renovate", func(rc *RunnerConfig, _ *wiredFlows) { rc.FlowEnv.Relay = nil }},
		{"vault config switch", "vault", func(rc *RunnerConfig, _ *wiredFlows) { rc.VaultConfig.Enabled = false }},
		{"host hygiene config switch", "host_hygiene", func(rc *RunnerConfig, _ *wiredFlows) { rc.HostHygiene.Enabled = false }},
		{"flow config switch", "deploy", func(rc *RunnerConfig, _ *wiredFlows) { rc.FlowEnv.Config.Deploy.Enabled = false }},
		{"flow registry", "alerts", func(rc *RunnerConfig, _ *wiredFlows) { rc.Flows = nil }},
	}
	// A built-in plugin added to config.BuiltinSupervisorPlugins must get a
	// missing-backing case here.
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.plugin] = true
	}
	for _, d := range config.BuiltinSupervisorPlugins() {
		if !covered[d.Name] {
			t.Errorf("no missing-backing case for built-in plugin %q", d.Name)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc, w := wiredRunner(t)
			tc.unwire(&rc, w)
			err := ValidateRunnerWiring(rc, allEnabled())
			if err == nil {
				t.Fatal("ValidateRunnerWiring = nil, want a refusal")
			}
			if tc.plugin != "" && !strings.Contains(err.Error(), `"`+tc.plugin+`"`) {
				t.Errorf("error = %q, want it to name plugin %q", err, tc.plugin)
			}
		})
	}
}

func TestValidateRunnerWiringRefusesAnUnregisteredFlow(t *testing.T) {
	rc, _ := wiredRunner(t)
	reg, err := supervisorflows.NewRegistry(&supervisorflows.FakeFlow{FlowName: "closeout"})
	if err != nil {
		t.Fatal(err)
	}
	rc.Flows = reg
	sup := config.Supervisor{}
	sup.Deploy.Enabled = true
	if err := ValidateRunnerWiring(rc, sup); err == nil || !strings.Contains(err.Error(), `"deploy"`) {
		t.Fatalf("ValidateRunnerWiring = %v, want a refusal naming deploy", err)
	}
}
