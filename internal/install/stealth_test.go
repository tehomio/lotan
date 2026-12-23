package install_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/sandbox"
)

func stealthRoots(t *testing.T) assetroots.Roots {
	t.Helper()
	home, repo := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return assetroots.Stealth(layout.RepoRoot, layout)
}

var absPointer = regexp.MustCompile("(?m)^Read `(/[^`]+)` now and follow it exactly\\.")

// TestInstallStealthWritesOnlyUnderTheHome: the whole install — core payload,
// tracker, formulas, rendered adapters, Pi settings and the home-local mode —
// lands under ~/.lotan; the checkout stays empty; every rendered core pointer
// names an absolute source that exists; a rerun keeps the tracker and an
// operator's own config edits.
// @spec-ref: openspec/specs/lotan/payload/spec.md#Zero-commit stealth asset and tracker resolution
func TestInstallStealthWritesOnlyUnderTheHome(t *testing.T) {
	roots := stealthRoots(t)
	cfgPath := filepath.Join(roots.RepoHomeDir, "config.toml")
	if err := os.MkdirAll(roots.RepoHomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	own := "# mine\n[tracker]\ncommit_interval_seconds = 60\n"
	if err := os.WriteFile(cfgPath, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	bd := &install.FakeBDInit{}
	rep, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: bd})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Assets.OK() || !rep.TrackerInitialized || len(bd.Inits) != 1 || len(rep.Rendered) == 0 || len(rep.Formulas) == 0 || !rep.ConfigWritten {
		t.Fatalf("report = %+v, bd inits %v", rep, bd.Inits)
	}
	if es, err := os.ReadDir(roots.RepoRoot); err != nil || len(es) != 0 {
		t.Fatalf("checkout touched: %v %v", es, err)
	}
	for _, p := range []string{
		filepath.Join(roots.CoreRoot, ".lotan", "adapters", "adapter.toml"),
		filepath.Join(roots.TrackerDir, ".beads", "formulas", filepath.Base(rep.Formulas[0])),
		filepath.Join(roots.RenderedRoot, ".pi", "settings.json"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
	pointers := 0
	for _, rel := range rep.Rendered {
		data, err := os.ReadFile(filepath.Join(roots.RenderedRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("Read `.lotan/")) {
			t.Errorf("%s keeps a relative core pointer", rel)
		}
		for _, m := range absPointer.FindAllSubmatch(data, -1) {
			pointers++
			if src := string(m[1]); !strings.HasPrefix(src, roots.CoreRoot+"/.lotan/") {
				t.Errorf("%s points at %s", rel, src)
			} else if _, err := os.Stat(src); err != nil {
				t.Errorf("%s: %v", rel, err)
			}
		}
	}
	if pointers == 0 {
		t.Fatal("no absolute core pointer rendered")
	}

	again, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: bd})
	if err != nil || again.TrackerInitialized || len(bd.Inits) != 1 || again.ConfigWritten {
		t.Fatalf("rerun = %+v %v, bd inits %v", again, err, bd.Inits)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Repo    struct{ Mode string }
		Tracker struct {
			Shape                 string
			CommitIntervalSeconds int64 `toml:"commit_interval_seconds"`
		}
	}
	if _, err := toml.Decode(string(data), &got); err != nil {
		t.Fatalf("config %q: %v", data, err)
	}
	if got.Repo.Mode != "stealth" || got.Tracker.Shape != "local" || got.Tracker.CommitIntervalSeconds != 60 || !strings.HasPrefix(string(data), "# mine\n") {
		t.Fatalf("config = %q", data)
	}
	if info, err := os.Stat(cfgPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode: %v %v", info, err)
	}
}

func sandboxHost(goos string, binaries ...string) sandbox.Host {
	return sandbox.Host{GOOS: goos, LookPath: func(file string) (string, error) {
		if slices.Contains(binaries, file) {
			return "/usr/bin/" + file, nil
		}
		return "", exec.ErrNotFound
	}}
}

func readSandboxBackend(t *testing.T, roots assetroots.Roots) (string, string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(roots.RepoHomeDir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Worker struct {
			Sandbox struct{ Backend string }
		}
	}
	if _, err := toml.Decode(string(data), &got); err != nil {
		t.Fatalf("config %q: %v", data, err)
	}
	return got.Worker.Sandbox.Backend, string(data)
}

// TestInstallStealthConfiguresTheSandboxWhenTheHostHasOne: an available host
// gets [worker.sandbox] backend = "auto" — inserted into an existing
// [worker.sandbox] table, never overriding an operator's choice — and a rerun
// changes nothing.
func TestInstallStealthConfiguresTheSandboxWhenTheHostHasOne(t *testing.T) {
	roots := stealthRoots(t)
	if err := os.MkdirAll(roots.RepoHomeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(roots.RepoHomeDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[worker.sandbox]\nnetwork = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := install.StealthOptions{Roots: roots, Runner: &install.FakeBDInit{}, SandboxHost: sandboxHost("linux", "bwrap")}
	rep, err := install.InstallStealth(opts)
	if err != nil || rep.SandboxBackend != "auto" || rep.SandboxWarning != "" || !rep.ConfigWritten {
		t.Fatalf("report = %+v, err %v", rep, err)
	}
	if backend, data := readSandboxBackend(t, roots); backend != "auto" || strings.Count(data, "[worker.sandbox]") != 1 {
		t.Fatalf("config = %q", data)
	}
	again, err := install.InstallStealth(opts)
	if err != nil || again.ConfigWritten || again.SandboxBackend != "auto" || again.SandboxWarning != "" {
		t.Fatalf("rerun = %+v, err %v", again, err)
	}
}

// TestInstallStealthLeavesTheSandboxUnsetWithAWarningWhenTheHostHasNone: no
// broken backend = "auto" is written; an operator's explicit backend is kept.
func TestInstallStealthLeavesTheSandboxUnsetWithAWarningWhenTheHostHasNone(t *testing.T) {
	roots := stealthRoots(t)
	rep, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: &install.FakeBDInit{}, SandboxHost: sandboxHost("linux")})
	if err != nil || rep.SandboxBackend != "" || !strings.Contains(rep.SandboxWarning, "bwrap") {
		t.Fatalf("report = %+v, err %v", rep, err)
	}
	if backend, data := readSandboxBackend(t, roots); backend != "" || strings.Contains(data, "worker.sandbox") {
		t.Fatalf("config = %q", data)
	}

	if err := os.WriteFile(filepath.Join(roots.RepoHomeDir, "config.toml"), []byte("[worker.sandbox]\nbackend = \"none\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err = install.InstallStealth(install.StealthOptions{Roots: roots, Runner: &install.FakeBDInit{}, SandboxHost: sandboxHost("linux", "bwrap")})
	if err != nil || rep.SandboxBackend != "none" || rep.SandboxWarning != "" {
		t.Fatalf("report = %+v, err %v", rep, err)
	}
	if backend, _ := readSandboxBackend(t, roots); backend != "none" {
		t.Fatalf("backend = %q", backend)
	}
}

func readSandboxNetwork(t *testing.T, roots assetroots.Roots) (backend, network, data string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(roots.RepoHomeDir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Worker struct {
			Sandbox struct{ Backend, Network string }
		}
	}
	if _, err := toml.Decode(string(raw), &got); err != nil {
		t.Fatalf("config %q: %v", raw, err)
	}
	return got.Worker.Sandbox.Backend, got.Worker.Sandbox.Network, string(raw)
}

// TestInstallStealthIsolatesTheNetworkWhenBwrapAndPastaArePresent: network =
// "isolated" is written beside backend = "auto" — in one [worker.sandbox]
// table, whether the table is new, header-only at EOF without a newline, or
// already holds keys — only on Linux with both bwrap and pasta, and never over
// an explicit backend = "none" or an operator's network.
func TestInstallStealthIsolatesTheNetworkWhenBwrapAndPastaArePresent(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		host                         sandbox.Host
		config                       string
		wantBackend, wantNetwork     string
		reportBackend, reportNetwork string
		wantHeaders                  int
	}{
		{"new table", sandboxHost("linux", "bwrap", "pasta"), "", "auto", "isolated", "auto", "isolated", 1},
		{"header at EOF without newline", sandboxHost("linux", "bwrap", "pasta"), "[repo]\nmode = \"stealth\"\n[tracker]\nshape = \"local\"\n[worker.sandbox]", "auto", "isolated", "auto", "isolated", 1},
		{"header with CRLF", sandboxHost("linux", "bwrap", "pasta"), "[worker.sandbox]\r\n", "auto", "isolated", "auto", "isolated", 1},
		{"operator network kept", sandboxHost("linux", "bwrap", "pasta"), "[worker.sandbox]\nnetwork = \"full\"\n", "auto", "full", "auto", "full", 1},
		{"explicit none opts out", sandboxHost("linux", "bwrap", "pasta"), "[worker.sandbox]\nbackend = \"none\"\n", "none", "", "none", "", 1},
		{"no pasta", sandboxHost("linux", "bwrap"), "", "auto", "", "auto", "", 1},
		{"macOS", sandboxHost("darwin", "sandbox-exec", "pasta"), "", "auto", "", "auto", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := stealthRoots(t)
			if tc.config != "" {
				if err := os.MkdirAll(roots.RepoHomeDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(roots.RepoHomeDir, "config.toml"), []byte(tc.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rep, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: &install.FakeBDInit{}, SandboxHost: tc.host})
			if err != nil {
				t.Fatal(err)
			}
			if rep.SandboxBackend != tc.reportBackend || rep.SandboxNetwork != tc.reportNetwork {
				t.Fatalf("report backend=%q network=%q, want %q/%q", rep.SandboxBackend, rep.SandboxNetwork, tc.reportBackend, tc.reportNetwork)
			}
			backend, network, data := readSandboxNetwork(t, roots)
			if backend != tc.wantBackend || network != tc.wantNetwork || strings.Count(data, "[worker.sandbox]") != tc.wantHeaders {
				t.Fatalf("config = %q (backend %q, network %q)", data, backend, network)
			}
		})
	}
}
