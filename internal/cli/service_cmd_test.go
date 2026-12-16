package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestServiceInstallStatusAndUninstallDriveTheSystemdInstance(t *testing.T) {
	home := daemonHome(t)
	_, runner := installFakeDaemons(t)
	prev := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prev })
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	key := homeLayoutOf(t, repo).RepoKey
	instance := "lotan-drain@" + key + ".service"

	doc := decodeJSON[serviceStatusDocument](t, mustRun(t, "service", "install", "lot", "--json"))
	if doc.Schema != serviceStatusSchema || doc.Runtime != "systemd-user" || len(doc.Units) != 1 ||
		!doc.Units[0].Installed || doc.Units[0].RepoKey != key || doc.Units[0].RepoRoot != repo {
		t.Fatalf("install = %+v", doc)
	}
	unit, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/lotan-drain@.service"))
	if err != nil || !strings.Contains(string(unit), "KillMode=process") || !strings.Contains(string(unit), "/opt/lotan/bin/lotan") {
		t.Fatalf("template unit = %q, %v", unit, err)
	}
	if !slices.ContainsFunc(runner.Calls, func(c []string) bool {
		return slices.Equal(c, []string{"systemctl", "--user", "enable", "--now", instance})
	}) {
		t.Fatalf("systemctl calls = %v, want enable --now %s", runner.Calls, instance)
	}

	status := decodeJSON[serviceStatusDocument](t, mustRun(t, "service", "status", "--json"))
	if len(status.Units) != 1 || !status.Units[0].Installed {
		t.Fatalf("status = %+v", status)
	}

	mustRun(t, "service", "uninstall", "--all")
	status = decodeJSON[serviceStatusDocument](t, mustRun(t, "service", "status", "--json"))
	if len(status.Units) != 1 || status.Units[0].Installed {
		t.Fatalf("status after uninstall = %+v", status)
	}
}
