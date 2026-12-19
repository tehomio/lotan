package cli

import (
	"slices"
	"testing"
)

// The combined lifecycle (up starting the supervisor pane and the drain, down
// leaving the supervisor alone, down --all stopping both) runs against the
// real daemon, hc core and lotan.up/v1 / lotan.down/v1 goldens in IT-ISO-03
// (internal/itest). This keeps the fast flag unit: --no-supervisor starts the
// drain and leaves the supervisor pane unlaunched.
func TestUpNoSupervisorStartsOnlyTheDrain(t *testing.T) {
	fake, home := supervisorLaunchHome(t, `["pi", "/skill:lotan-supervisor"]`)
	ctl, _ := installFakeDaemons(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")

	up := decodeJSON[upDocument](t, mustRun(t, "--multiplexer", "herdr-core", "up", repo, "--no-supervisor", "--json"))
	if up.Schema != upSchema || up.Supervisor.Action != "skipped" || len(up.Drains) != 1 ||
		up.Drains[0].RepoRoot != repo || up.Drains[0].Action != "started" {
		t.Fatalf("up --no-supervisor = %+v", up)
	}
	if len(fake.Terminals()) != 0 || len(registryEntries(t, home)) != 0 {
		t.Fatalf("up --no-supervisor launched a supervisor pane: %d terminals, registry %+v", len(fake.Terminals()), registryEntries(t, home))
	}
	if want := []string{"start " + repo}; !slices.Equal(ctl.calls, want) {
		t.Fatalf("drain calls = %v, want %v", ctl.calls, want)
	}
}
