package cli

import (
	"slices"
	"testing"
)

func TestUpStartsTheSupervisorAndDrainsAndDownStopsThem(t *testing.T) {
	fake, home := supervisorLaunchHome(t, `["pi", "/skill:lotan-supervisor"]`)
	ctl, _ := installFakeDaemons(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")

	up := decodeJSON[upDocument](t, mustRun(t, "--multiplexer", "herdr-core", "up", repo, "--json"))
	if up.Schema != upSchema || up.Supervisor.Action != "started" || up.Supervisor.SupervisorID != "sup-box" ||
		len(up.Drains) != 1 || up.Drains[0].RepoRoot != repo || up.Drains[0].Action != "started" {
		t.Fatalf("up = %+v", up)
	}
	up = decodeJSON[upDocument](t, mustRun(t, "--multiplexer", "herdr-core", "up", repo, "--no-supervisor", "--json"))
	if up.Supervisor.Action != "skipped" || len(fake.Terminals()) != 1 {
		t.Fatalf("up --no-supervisor = %+v", up)
	}

	down := decodeJSON[upDocument](t, mustRun(t, "--multiplexer", "herdr-core", "down", repo, "--json"))
	if down.Schema != downSchema || down.Supervisor.Action != "skipped" || len(registryEntries(t, home)) != 1 {
		t.Fatalf("down = %+v; the supervisor must keep running", down)
	}
	down = decodeJSON[upDocument](t, mustRun(t, "--multiplexer", "herdr-core", "down", "--all", "--json"))
	if down.Supervisor.Action != "stopped" || len(registryEntries(t, home)) != 0 {
		t.Fatalf("down --all = %+v", down)
	}
	want := []string{"start " + repo, "start " + repo, "stop " + repo}
	if !slices.Equal(ctl.calls, want) {
		t.Fatalf("drain calls = %v, want %v", ctl.calls, want)
	}
}
