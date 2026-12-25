package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/herdrcore"
)

// @spec-ref: openspec/specs/lotan/cli/spec.md#Native OS service management (`lotan service install|uninstall|status`)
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
	if err != nil || !strings.Contains(string(unit), "/opt/lotan/bin/lotan") {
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

func TestServiceInstallCapturesHerdrSpace(t *testing.T) {
	home := daemonHome(t)
	installFakeDaemons(t)
	prevExe := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prevExe })

	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	key := homeLayoutOf(t, repo).RepoKey
	envFile := filepath.Join(home, ".lotan/repos", key, "service.env")

	t.Run("captures from live HC_TERMINAL_ID", func(t *testing.T) {
		fake := installHerdrCore(t)
		term := fake.AddTerminal("home", map[string]string{herdrcore.LabelSpace: "sp-live"})
		t.Setenv(herdrcore.EnvTerminalID, term)
		t.Setenv(herdrcore.EnvSpace, "")

		mustRun(t, "service", "install", "lot", "--no-start")
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `LOTAN_HERDR_SPACE="sp-live"`) {
			t.Errorf("service.env = %q, want LOTAN_HERDR_SPACE=\"sp-live\"", string(raw))
		}
	})

	t.Run("preserves existing LOTAN_HERDR_SPACE", func(t *testing.T) {
		fake := installHerdrCore(t)
		term := fake.AddTerminal("home", map[string]string{herdrcore.LabelSpace: "sp-live"})
		t.Setenv(herdrcore.EnvTerminalID, term)
		t.Setenv(herdrcore.EnvSpace, "sp-preset")

		mustRun(t, "service", "install", "lot", "--no-start")
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `LOTAN_HERDR_SPACE="sp-preset"`) {
			t.Errorf("service.env = %q, want LOTAN_HERDR_SPACE=\"sp-preset\"", string(raw))
		}
		if len(fake.Calls()) != 0 {
			t.Errorf("preset LOTAN_HERDR_SPACE should skip hc get, calls = %v", fake.Calls())
		}
	})

	t.Run("succeeds when hc is unavailable", func(t *testing.T) {
		fake := installHerdrCore(t)
		fake.SetDown(true)
		t.Setenv(herdrcore.EnvTerminalID, "t1")
		t.Setenv(herdrcore.EnvSpace, "")

		mustRun(t, "service", "install", "lot", "--no-start")
		raw, err := os.ReadFile(envFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "LOTAN_HERDR_SPACE=") {
			t.Errorf("service.env unexpectedly carries LOTAN_HERDR_SPACE when hc is down: %q", string(raw))
		}
	})
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/cli/spec.md#Requirement: `lotan service refresh` and post-update `service.env` refresh
func TestServiceRefreshRerendersEnvWithoutRestarting(t *testing.T) {
	home := daemonHome(t)
	_, runner := installFakeDaemons(t)
	prev := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prev })
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	key := homeLayoutOf(t, repo).RepoKey
	t.Setenv("PATH", "/old/bin")
	mustRun(t, "service", "install", "lot", "--no-start")
	envFile := filepath.Join(home, ".lotan/repos", key, "service.env")
	calls := len(runner.Calls)

	t.Setenv("PATH", "/new/bin")
	doc := decodeJSON[serviceStatusDocument](t, mustRun(t, "service", "refresh", "--all", "--json"))
	if doc.Schema != serviceStatusSchema || len(doc.Units) != 1 || !doc.Units[0].Installed || doc.Units[0].Error != "" {
		t.Fatalf("refresh = %+v", doc)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil || !strings.Contains(string(raw), `PATH="/new/bin"`) {
		t.Fatalf("service.env = %q, %v, want the live PATH", raw, err)
	}
	if fi, err := os.Stat(envFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("service.env mode = %v, %v", fi.Mode().Perm(), err)
	}
	for _, c := range runner.Calls[calls:] {
		if slices.Contains(c, "start") || slices.Contains(c, "stop") || slices.Contains(c, "restart") || slices.Contains(c, "enable") || slices.Contains(c, "disable") {
			t.Errorf("refresh ran %v", c)
		}
	}

	// No target defaults to every installed unit.
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "service", "install", "lot", "--no-start")
	mustRun(t, "service", "refresh")
}

func TestServiceRefreshReportsAnUnitThatIsNotInstalled(t *testing.T) {
	daemonHome(t)
	installFakeDaemons(t)
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	code, out, _ := runCapture(t, "service", "refresh", "lot", "--json")
	doc := decodeJSON[serviceStatusDocument](t, out)
	if code != exitDaemonFailed || len(doc.Units) != 1 || doc.Units[0].Error == "" {
		t.Fatalf("code %d doc %+v", code, doc)
	}
}
