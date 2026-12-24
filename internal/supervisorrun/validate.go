package supervisorrun

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ValidateRunnerWiring is the startup invariant of `lotan supervisor run`: it
// reports the first enabled built-in plugin whose production backing is not
// wired into rc, so a plugin an operator enabled can never be silently inert.
// It checks the runner's required parts (Driver, Store, Plugins, and Status
// when a status cadence is set) and then every enabled descriptor of
// config.BuiltinSupervisorPlugins(). A built-in plugin with no wiring case
// fails closed.
//
// It never dials anything: a flow adapter is checked for presence only.
func ValidateRunnerWiring(rc RunnerConfig, sup config.Supervisor) error {
	switch {
	case rc.Driver == nil:
		return errors.New("supervisor runner has no harness driver")
	case rc.Store == nil:
		return errors.New("supervisor runner has no runtime state store")
	case rc.Plugins == nil:
		return errors.New("supervisor runner has no plugin registry")
	case rc.Status == nil && rc.Runtime.StatusIntervalSec > 0:
		return errors.New("supervisor runner has no status collector")
	}
	for _, d := range config.BuiltinSupervisorPlugins() {
		if !d.Enabled(sup) {
			continue
		}
		if missing := missingBacking(rc, d.Name); len(missing) > 0 {
			return fmt.Errorf("built-in plugin %q is enabled but not wired: missing %s", d.Name, strings.Join(missing, ", "))
		}
	}
	return nil
}

// missingBacking lists what built-in plugin name lacks in rc; an unknown name
// reports itself as unwired.
func missingBacking(rc RunnerConfig, name string) []string {
	var missing []string
	need := func(ok bool, what string) {
		if !ok {
			missing = append(missing, what)
		}
	}
	flow := func(flowName string) (supervisorflows.Flow, bool) {
		if rc.Flows == nil {
			missing = append(missing, "flow registry")
			return nil, false
		}
		f, ok := rc.Flows.Get(flowName)
		if !ok {
			missing = append(missing, "registered "+flowName+" flow")
			return f, false
		}
		if !f.Enabled(rc.FlowEnv.Config) {
			missing = append(missing, flowName+" flow enabled in runner config")
			return f, false
		}
		return f, true
	}
	switch name {
	case "vault":
		need(rc.VaultConfig.Enabled, "vault enabled in runner config")
		need(rc.Vault != nil, "vault renewer")
	case "host_hygiene":
		need(rc.HostHygiene.Enabled, "host hygiene enabled in runner config")
		need(rc.Tmp != nil, "tmp cleaner")
	case "closeout":
		if f, ok := flow(supervisorflows.CloseoutFlowName); ok {
			c, _ := f.(*supervisorflows.CloseoutFlow)
			need(c != nil && c.Source != nil, "closeout source")
			need(c != nil && c.Git != nil, "closeout git")
			need(c != nil && c.GH != nil, "closeout gh")
			need(rc.FlowEnv.Forge != nil, "forge")
		}
	case "unblock":
		if f, ok := flow(supervisorflows.UnblockFlowName); ok {
			u, _ := f.(*supervisorflows.UnblockFlow)
			need(u != nil && u.Source != nil, "unblock source")
			need(rc.FlowEnv.Relay != nil, "action relay")
		}
	case "deploy":
		if f, ok := flow(supervisorflows.DeployFlowName); ok {
			d, _ := f.(*supervisorflows.DeployFlow)
			need(d != nil && d.Source != nil, "deploy source")
			need(d != nil && d.Approvals != nil, "deploy approvals")
		}
	case "self_release":
		if f, ok := flow(supervisorflows.SelfReleaseFlowName); ok {
			s, _ := f.(*supervisorflows.SelfReleaseFlow)
			need(s != nil && s.Git != nil, "self-release git")
			need(s != nil && s.CI != nil, "self-release ci")
			need(s != nil && s.Host != nil, "self-release host")
			need(s != nil && s.Approvals != nil, "self-release approvals")
			need(rc.FlowEnv.Forge != nil, "forge")
			need(rc.FlowEnv.Relay != nil, "action relay")
		}
	case "alerts":
		if f, ok := flow(supervisorflows.AlertsFlowName); ok {
			a, _ := f.(*supervisorflows.AlertsFlow)
			need(a != nil && a.Beads != nil, "alerts beads")
			need(a != nil && (a.FeedClient != nil || a.Poll != nil), "alerts feed client")
		}
	case "defects":
		if f, ok := flow(supervisorflows.DefectsFlowName); ok {
			d, _ := f.(*supervisorflows.DefectsFlow)
			need(d != nil && (d.Store != nil || d.Targets != nil), "defects store")
			need(d != nil && d.Beads != nil, "defects beads")
		}
	case "renovate":
		if f, ok := flow(supervisorflows.RenovateFlowName); ok {
			r, _ := f.(*supervisorflows.RenovateFlow)
			need(r != nil && r.Beads != nil, "renovate beads")
			need(rc.FlowEnv.Forge != nil, "forge")
			need(rc.FlowEnv.Relay != nil, "action relay")
		}
	case "devops":
		if f, ok := flow(supervisorflows.DevOpsFlowName); ok {
			d, _ := f.(*supervisorflows.DevOpsFlow)
			need(d != nil && d.Targets != nil, "devops targets")
			need(d != nil && d.StateStore != nil, "devops state store")
		}
	case "security":
		if f, ok := flow(supervisorflows.SecurityFlowName); ok {
			s, _ := f.(*supervisorflows.SecurityFlow)
			need(s != nil && s.Beads != nil, "security beads")
			need(s != nil && (s.Store != nil || s.Targets != nil), "security store")
			need(rc.FlowEnv.Forge != nil, "forge")
			need(rc.FlowEnv.Relay != nil, "action relay")
		}
	default:
		return []string{"a wiring case for this plugin"}
	}
	return missing
}
