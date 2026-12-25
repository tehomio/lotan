package service_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/service"
)

const (
	keyA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func newManager(t *testing.T, goos string) (service.Manager, *process.RecordingRunner) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { // fspath refuses a group-writable home
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	rr := &process.RecordingRunner{}
	return service.Manager{Runner: rr, GOOS: goos, Home: home, UID: 501}, rr
}

func unit(key string) service.Unit {
	return service.Unit{
		Key:        key,
		Root:       "/work/acme/lotan",
		Executable: "/usr/local/bin/lotan",
		Env:        map[string]string{"PATH": "/usr/bin:/bin"},
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Native OS service management (`lotan service install|uninstall|status`)
func TestSystemdInstallWritesLoadBearingUnitAndEnablesInstance(t *testing.T) {
	m, rr := newManager(t, "linux")

	if m.IsInstalled(keyA) {
		t.Fatal("IsInstalled before Install = true")
	}
	if err := m.Install(unit(keyA), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}

	tmpl := readFile(t, filepath.Join(m.Home, ".config/systemd/user/lotan-drain@.service"))
	for _, want := range []string{"KillMode=process", "Restart=on-failure", "ExecStart=/usr/local/bin/lotan --repo %i serve"} {
		if !strings.Contains(tmpl, want) {
			t.Errorf("template unit lacks %q:\n%s", want, tmpl)
		}
	}
	envPath := filepath.Join(m.Home, ".lotan/repos", keyA, "service.env")
	fi, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("service.env mode = %v, want 0600", fi.Mode().Perm())
	}
	if env := readFile(t, envPath); !strings.Contains(env, `PATH="/usr/bin:/bin"`) {
		t.Errorf("service.env = %q, want the captured PATH", env)
	}
	if got := rr.CallsMatching("systemctl", "--user", "daemon-reload"); len(got) != 1 {
		t.Errorf("daemon-reload calls = %v", got)
	}
	if got := rr.CallsMatching("systemctl", "--user", "enable", "--now", "lotan-drain@"+keyA+".service"); len(got) != 1 {
		t.Errorf("enable --now calls = %v (all: %v)", got, rr.Calls)
	}
	if !m.IsInstalled(keyA) {
		t.Error("IsInstalled after Install = false")
	}
}

func TestSystemdUninstallKeepsTemplateUntilLastInstance(t *testing.T) {
	m, rr := newManager(t, "linux")
	for _, k := range []string{keyA, keyB} {
		if err := m.Install(unit(k), service.InstallOptions{NoStart: true}); err != nil {
			t.Fatal(err)
		}
	}
	if got := rr.CallsMatching("systemctl", "--user", "enable", "lotan-drain@"+keyA+".service"); len(got) != 1 {
		t.Errorf("NoStart install must enable without --now, calls: %v", rr.Calls)
	}
	tmpl := filepath.Join(m.Home, ".config/systemd/user/lotan-drain@.service")

	if err := m.Uninstall(keyA); err != nil {
		t.Fatal(err)
	}
	if m.IsInstalled(keyA) {
		t.Error("keyA still installed after Uninstall")
	}
	if _, err := os.Stat(tmpl); err != nil {
		t.Errorf("template removed while %s is still installed: %v", keyB, err)
	}
	if err := m.Uninstall(keyB); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmpl); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("template should be removed with the last instance, stat err = %v", err)
	}
	if got := rr.CallsMatching("systemctl", "--user", "disable", "--now", "lotan-drain@"+keyB+".service"); len(got) != 1 {
		t.Errorf("disable calls = %v", got)
	}
}

func TestSystemdControlAndStatusDriveTheInstance(t *testing.T) {
	m, rr := newManager(t, "linux")
	if err := m.Start(keyA); err == nil {
		t.Fatal("Start on an uninstalled repo must fail")
	}
	if err := m.Install(unit(keyA), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	rr.Register([]string{"systemctl", "--user", "is-active"}, "active\n", 0)
	rr.Register([]string{"systemctl", "--user", "is-enabled"}, "enabled\n", 0)

	if err := m.Restart(keyA); err != nil {
		t.Fatal(err)
	}
	if got := rr.CallsMatching("systemctl", "--user", "restart", "lotan-drain@"+keyA+".service"); len(got) != 1 {
		t.Errorf("restart calls = %v", got)
	}
	st := m.Status(keyA)
	if st.Runtime != "systemd-user" || !st.Available || !st.Installed || !st.Enabled || !st.Active {
		t.Errorf("Status = %+v", st)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Native OS service management (`lotan service install|uninstall|status`)
func TestLaunchdInstallAbandonsProcessGroupAndBootstraps(t *testing.T) {
	m, rr := newManager(t, "darwin")
	if err := m.Install(unit(keyA), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(m.Home, "Library/LaunchAgents/io.tehom.lotan.drain."+keyA+".plist")
	body := strings.Join(strings.Fields(readFile(t, plist)), "") // insensitive to plist indentation
	for _, want := range []string{"<key>AbandonProcessGroup</key><true/>", "<key>SuccessfulExit</key><false/>", "<string>/work/acme/lotan</string>"} {
		if !strings.Contains(body, want) {
			t.Errorf("plist lacks %q:\n%s", want, body)
		}
	}
	if got := rr.CallsMatching("launchctl", "bootstrap", "gui/501", plist); len(got) != 1 {
		t.Errorf("bootstrap calls = %v", rr.Calls)
	}
	if !m.IsInstalled(keyA) {
		t.Error("IsInstalled after Install = false")
	}

	if err := m.Uninstall(keyA); err != nil {
		t.Fatal(err)
	}
	if got := rr.CallsMatching("launchctl", "bootout", "gui/501/io.tehom.lotan.drain."+keyA); len(got) == 0 {
		t.Errorf("uninstall did not bootout: %v", rr.Calls)
	}
	if m.IsInstalled(keyA) {
		t.Error("plist survived Uninstall")
	}
}

func TestLaunchdNoStartWritesPlistWithoutBootstrap(t *testing.T) {
	m, rr := newManager(t, "darwin")
	if err := m.Install(unit(keyA), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if !m.IsInstalled(keyA) {
		t.Error("plist not written")
	}
	if got := rr.CallsMatching("launchctl", "bootstrap"); len(got) != 0 {
		t.Errorf("--no-start must not bootstrap: %v", got)
	}
}

func TestAvailabilityFollowsTheManagerProbe(t *testing.T) {
	for _, tc := range []struct {
		goos  string
		probe []string
	}{
		{"linux", []string{"systemctl", "--user", "show-environment"}},
		{"darwin", []string{"launchctl", "print", "gui/501"}},
	} {
		m, rr := newManager(t, tc.goos)
		if !m.IsAvailable() {
			t.Errorf("%s: unscripted probe exits 0, want available", tc.goos)
		}
		rr.Register(tc.probe, "", 1)
		if m.IsAvailable() {
			t.Errorf("%s: probe exit 1 must be unavailable", tc.goos)
		}
	}
	if m, _ := newManager(t, "windows"); m.IsAvailable() || m.Runtime() != "" {
		t.Error("an OS with no back end must be unavailable")
	}
}

func TestInstallRejectsUnsafeUnits(t *testing.T) {
	m, _ := newManager(t, "linux")
	bad := unit("../escape")
	if err := m.Install(bad, service.InstallOptions{}); !errors.Is(err, service.ErrInvalidUnit) {
		t.Errorf("bad key: err = %v, want ErrInvalidUnit", err)
	}
	bad = unit(keyA)
	bad.Env = map[string]string{"PATH": "/bin\nExecStart=/evil"}
	if err := m.Install(bad, service.InstallOptions{}); !errors.Is(err, service.ErrInvalidUnit) {
		t.Errorf("newline in env: err = %v, want ErrInvalidUnit", err)
	}
	if m.IsInstalled(keyA) {
		t.Error("a rejected install left files behind")
	}
}

func TestCaptureEnvPreservesAndScrubsHerdrSpace(t *testing.T) {
	env := service.CaptureEnv(func(k string) string {
		switch k {
		case "PATH":
			return "/usr/bin"
		case "HC_TERMINAL_SOCKET":
			return "/tmp/hc.sock"
		case "LOTAN_HERDR_SPACE":
			return "sp-1\n\x1b"
		default:
			return ""
		}
	})
	if env["LOTAN_HERDR_SPACE"] != "sp-1" || env["HC_TERMINAL_SOCKET"] != "/tmp/hc.sock" || env["PATH"] != "/usr/bin" {
		t.Errorf("CaptureEnv = %v, want PATH, HC_TERMINAL_SOCKET, and scrubbed LOTAN_HERDR_SPACE=sp-1", env)
	}
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/cli/spec.md#Requirement: `lotan service refresh` and post-update `service.env` refresh
func TestSystemdRefreshRewritesEnvWithoutTouchingEnablementOrPanes(t *testing.T) {
	m, rr := newManager(t, "linux")
	if err := m.Install(unit(keyA), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(m.Home, ".lotan/repos", keyA, "service.env")
	if err := os.Chmod(envPath, 0o644); err != nil {
		t.Fatal(err)
	}
	before := len(rr.Calls)

	u := unit(keyA)
	u.Env = map[string]string{"PATH": "/new/bin:/usr/bin"}
	if err := m.Refresh(u); err != nil {
		t.Fatal(err)
	}

	if env := readFile(t, envPath); !strings.Contains(env, `PATH="/new/bin:/usr/bin"`) {
		t.Errorf("service.env = %q, want the refreshed PATH", env)
	}
	if fi, err := os.Stat(envPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("service.env mode = %v, %v, want 0600", fi.Mode().Perm(), err)
	}
	if len(rr.Calls) != before {
		t.Errorf("an unchanged executable ran service-manager commands: %v", rr.Calls[before:])
	}

	// A moved executable rewrites the shared template and reloads the manager, still without
	// enabling, starting, stopping or restarting anything.
	u.Executable = "/opt/lotan/bin/lotan"
	if err := m.Refresh(u); err != nil {
		t.Fatal(err)
	}
	if tmpl := readFile(t, filepath.Join(m.Home, ".config/systemd/user/lotan-drain@.service")); !strings.Contains(tmpl, "ExecStart=/opt/lotan/bin/lotan --repo %i serve") {
		t.Errorf("template = %s", tmpl)
	}
	for _, c := range rr.Calls[before:] {
		if strings.Join(c, " ") != "systemctl --user daemon-reload" {
			t.Errorf("refresh ran %v, want only daemon-reload", c)
		}
	}
}

func TestLaunchdRefreshRewritesPlistKeepingAbandonProcessGroup(t *testing.T) {
	m, rr := newManager(t, "darwin")
	if err := m.Install(unit(keyA), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	u := unit(keyA)
	u.Executable = "/opt/lotan/bin/lotan"
	u.Env = map[string]string{"PATH": "/new/bin"}
	if err := m.Refresh(u); err != nil {
		t.Fatal(err)
	}
	plist := readFile(t, filepath.Join(m.Home, "Library/LaunchAgents/io.tehom.lotan.drain."+keyA+".plist"))
	for _, want := range []string{"<string>/opt/lotan/bin/lotan</string>", "<string>/new/bin</string>", "<key>AbandonProcessGroup</key>\n\t<true/>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	if len(rr.Calls) != 0 {
		t.Errorf("refresh ran launchctl %v; the loaded agent must not be booted out", rr.Calls)
	}
}

func TestRefreshRequiresAnInstalledUnit(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		m, _ := newManager(t, goos)
		if err := m.Refresh(unit(keyA)); !errors.Is(err, service.ErrNotInstalled) {
			t.Errorf("%s: Refresh of an absent unit = %v, want ErrNotInstalled", goos, err)
		}
	}
}
