package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// contractConfig enables every built-in supervisor plugin plus one custom
// plugin with a command hook, the way an operator does in the user-global
// config. skill is the custom plugin's absolute skill file.
func contractConfig(skill string) string {
	return `[supervisor.closeout]
enabled = true
[supervisor.renovate]
enabled = true
[supervisor.unblock]
enabled = true
[supervisor.deploy]
enabled = true
[supervisor.devops]
enabled = true
[supervisor.self_release]
enabled = true
require_approval = true
source_repo = "/srv/lotan-src"
[supervisor.alerts]
enabled = true
[supervisor.alerts.sources.probe]
provider = "custom"
transport = "command"
command = ["probe-alerts"]
[supervisor.vault]
enabled = true
address = "http://127.0.0.1:1"
[supervisor.host_hygiene]
enabled = true
[supervisor.defects]
enabled = true
[supervisor.security]
enabled = true
[supervisor.plugins.mine]
enabled = true
skill = "` + skill + `"
command = ["true"]
`
}

func flowOf[T supervisorflows.Flow](t *testing.T, rc *supervisorrun.RunnerConfig, name string) T {
	t.Helper()
	f, ok := rc.Flows.Get(name)
	if !ok {
		t.Fatalf("flow %q is not registered", name)
	}
	typed, ok := f.(T)
	if !ok {
		t.Fatalf("flow %q is a %T", name, f)
	}
	return typed
}

// TestAllBuiltinSupervisorPluginsHaveProductionBackings is the contract that
// an operator can never enable a built-in supervisor plugin that is silently
// inert: with every plugin in config.BuiltinSupervisorPlugins() enabled, the
// production runner builder wires a backing for each, in a repository and
// outside one, and the startup invariant accepts the result. That removing any
// one backing is refused is covered by supervisorrun's
// TestValidateRunnerWiringRefusesAnyUnwiredEnabledPlugin.
func TestAllBuiltinSupervisorPluginsHaveProductionBackings(t *testing.T) {
	for _, scope := range []string{"repo", "user"} {
		t.Run(scope, func(t *testing.T) {
			isolateSupervisorMux(t)
			repo, home := homeGitRepo(t)
			skill := filepath.Join(t.TempDir(), "mine.md")
			if err := os.WriteFile(skill, []byte("# mine\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeUserGlobalConfig(t, home, contractConfig(skill))
			opts := options{repo: repo}
			if scope == "user" {
				t.Chdir(t.TempDir())
				opts = options{}
			}
			cfg, err := supervisorFlowConfig(opts, home)
			if err != nil {
				t.Fatal(err)
			}
			sup := cfg.Supervisor
			rc, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
				Opts: opts, Home: home, ID: "contract", Config: cfg,
				Driver: newScriptedHarness(), Logf: func(string, ...any) {},
			})
			if err != nil {
				t.Fatalf("buildSupervisorRunnerConfig: %v", err)
			}
			if err := validateSupervisorStartup(rc, cfg, false); err != nil {
				t.Fatalf("startup invariant: %v", err)
			}
			if _, ok := rc.Flows.Get(supervisorflows.CustomPluginFlowPrefix + "mine"); !ok {
				t.Error("the custom plugin with a command has no registered flow")
			}
			deploy := flowOf[*supervisorflows.DeployFlow](t, &rc, supervisorflows.DeployFlowName)
			release := flowOf[*supervisorflows.SelfReleaseFlow](t, &rc, supervisorflows.SelfReleaseFlowName)
			flowOf[*supervisorflows.DefectsFlow](t, &rc, supervisorflows.DefectsFlowName)
			card := supervisorflows.DeployCard{ID: "contract-card", Kind: "deploy", Repo: "/r", Summary: "s"}
			if err := deploy.Approvals.Publish(context.Background(), card); err != nil {
				t.Fatalf("publish approval card: %v", err)
			}
			if st, err := release.Approvals.Status(context.Background(), card.ID); err != nil || st != supervisorflows.ApprovalPending {
				t.Errorf("self_release sees the deploy card as %q, %v; want %q (one shared approval store)", st, err, supervisorflows.ApprovalPending)
			}
			snap, err := rc.Plugins.Snapshot(context.Background())
			if err != nil || snap.Fingerprint == "" {
				t.Fatalf("plugin registry snapshot = %+v, %v", snap, err)
			}
			for _, d := range config.BuiltinSupervisorPlugins() {
				if !d.Enabled(sup) {
					t.Errorf("%s: the contract config does not enable this built-in plugin", d.Name)
				}
			}
		})
	}
}
