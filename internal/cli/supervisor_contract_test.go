package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
[supervisor.plugins.mine]
enabled = true
skill = "` + skill + `"
command = ["true"]
`
}

// breakBacking removes the production backing of one built-in plugin from rc
// and returns the restore. Every built-in plugin needs an entry: a plugin
// added to config.BuiltinSupervisorPlugins without one fails the contract.
var breakBacking = map[string]func(t *testing.T, rc *supervisorrun.RunnerConfig) (restore func()){
	"vault": func(_ *testing.T, rc *supervisorrun.RunnerConfig) func() {
		old := rc.Vault
		rc.Vault = nil
		return func() { rc.Vault = old }
	},
	"host_hygiene": func(_ *testing.T, rc *supervisorrun.RunnerConfig) func() {
		old := rc.Tmp
		rc.Tmp = nil
		return func() { rc.Tmp = old }
	},
	"closeout": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.CloseoutFlow](t, rc, supervisorflows.CloseoutFlowName)
		old := f.Source
		f.Source = nil
		return func() { f.Source = old }
	},
	"renovate": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.RenovateFlow](t, rc, supervisorflows.RenovateFlowName)
		old := f.Beads
		f.Beads = nil
		return func() { f.Beads = old }
	},
	"unblock": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.UnblockFlow](t, rc, supervisorflows.UnblockFlowName)
		old := f.Source
		f.Source = nil
		return func() { f.Source = old }
	},
	"deploy": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.DeployFlow](t, rc, supervisorflows.DeployFlowName)
		old := f.Approvals
		f.Approvals = nil
		return func() { f.Approvals = old }
	},
	"self_release": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.SelfReleaseFlow](t, rc, supervisorflows.SelfReleaseFlowName)
		old := f.Approvals
		f.Approvals = nil
		return func() { f.Approvals = old }
	},
	"alerts": func(t *testing.T, rc *supervisorrun.RunnerConfig) func() {
		f := flowOf[*supervisorflows.AlertsFlow](t, rc, supervisorflows.AlertsFlowName)
		old := f.Beads
		f.Beads = nil
		return func() { f.Beads = old }
	},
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
// outside one, and removing any backing is a startup error.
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
			if err := validateSupervisorStartup(rc, cfg); err != nil {
				t.Fatalf("startup invariant: %v", err)
			}
			if _, ok := rc.Flows.Get(supervisorflows.CustomPluginFlowPrefix + "mine"); !ok {
				t.Error("the custom plugin with a command has no registered flow")
			}
			deploy := flowOf[*supervisorflows.DeployFlow](t, &rc, supervisorflows.DeployFlowName)
			release := flowOf[*supervisorflows.SelfReleaseFlow](t, &rc, supervisorflows.SelfReleaseFlowName)
			if any(deploy.Approvals) != any(release.Approvals) {
				t.Error("deploy and self_release do not share one approval store")
			}
			snap, err := rc.Plugins.Snapshot(context.Background())
			if err != nil || snap.Fingerprint == "" {
				t.Fatalf("plugin registry snapshot = %+v, %v", snap, err)
			}

			for _, d := range config.BuiltinSupervisorPlugins() {
				if !d.Enabled(sup) {
					t.Errorf("%s: the contract config does not enable this built-in plugin", d.Name)
					continue
				}
				breakIt, ok := breakBacking[d.Name]
				if !ok {
					t.Errorf("%s: the contract has no way to remove this plugin's backing", d.Name)
					continue
				}
				restore := breakIt(t, &rc)
				err := supervisorrun.ValidateRunnerWiring(rc, sup)
				restore()
				if err == nil || !strings.Contains(err.Error(), d.Name) {
					t.Errorf("%s: wiring without its backing = %v, want an error naming the plugin", d.Name, err)
				}
			}
			if err := supervisorrun.ValidateRunnerWiring(rc, sup); err != nil {
				t.Fatalf("wiring after restoring every backing: %v", err)
			}
		})
	}
}
