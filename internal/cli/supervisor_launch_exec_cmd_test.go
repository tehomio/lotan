// Tests for the hidden `_supervisor-exec` wrapper. The exec is stubbed, so
// each test sees the argv and environment the supervisor command would get.
package cli

import (
	"bytes"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/supervisor"
)

const (
	execSecretBWS   = "sentinel-bws-5e1d"
	execSecretVault = "sentinel-vault-c07b"
)

type execRecord struct {
	called bool
	path   string
	argv   []string
	env    []string
}

// execRig points HOME at a fresh private-capable directory, stubs the exec and
// sets the supervisor id the pane was launched with.
func execRig(t *testing.T) *execRecord {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(supervisor.EnvSupervisorID, "box")
	rec := &execRecord{}
	previous := supervisorExec
	t.Cleanup(func() { supervisorExec = previous })
	supervisorExec = func(path string, argv, env []string) error {
		rec.called, rec.path, rec.argv, rec.env = true, path, argv, env
		return nil
	}
	return rec
}

// writeHandoff writes a launch-env file as `supervisor start` does and points
// the wrapper at it.
func writeHandoff(t *testing.T, id string) string {
	t.Helper()
	path, err := supervisor.WriteLaunchEnv(id, map[string]string{"BWS_ACCESS_TOKEN": execSecretBWS, "VAULT_ADDR": execSecretVault})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(supervisor.EnvSupervisorEnvFile, path)
	return path
}

func runExec(t *testing.T) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
	code := runSupervisorExecSubcommand([]string{"--", "/bin/true", "--flag"}, &stderr)
	out := stderr.String()
	if strings.Contains(out, execSecretBWS) || strings.Contains(out, execSecretVault) {
		t.Fatal("the wrapper printed a secret value")
	}
	return code, out
}

func requireGone(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Lstat(path)
	if gone := errors.Is(err, os.ErrNotExist); gone != want {
		t.Fatalf("%s gone = %v, want %v (%v)", filepath.Base(path), gone, want, err)
	}
}

func TestSupervisorExecLoadsUnlinksAndExecsWithTheCallerEnvironment(t *testing.T) {
	rec := execRig(t)
	path := writeHandoff(t, "box")
	code, _ := runExec(t)
	if code != exitOK || !rec.called || rec.path != "/bin/true" || !slices.Equal(rec.argv, []string{"/bin/true", "--flag"}) {
		t.Fatalf("code %d, exec %+v", code, rec)
	}
	if !slices.Contains(rec.env, "BWS_ACCESS_TOKEN="+execSecretBWS) || !slices.Contains(rec.env, "VAULT_ADDR="+execSecretVault) ||
		!slices.Contains(rec.env, supervisor.EnvSupervisorID+"=box") {
		t.Fatal("the exec'd environment lacks the handed-off variables or the supervisor id")
	}
	if slices.ContainsFunc(rec.env, func(kv string) bool { return strings.HasPrefix(kv, supervisor.EnvSupervisorEnvFile+"=") }) {
		t.Fatal("the launch-env path leaked into the supervisor's environment")
	}
	requireGone(t, path, true)
}

// A file that passes the private-object checks is consumed even when its
// content is refused, so no secret stays on disk.
func TestSupervisorExecConsumesThenRefusesABadVerifiedFile(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T) string{
		"corrupt": func(t *testing.T) string {
			p := writeHandoff(t, "box")
			if err := os.WriteFile(p, []byte("{not json "+execSecretBWS), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"oversized": func(t *testing.T) string {
			p := writeHandoff(t, "box")
			if err := os.WriteFile(p, bytes.Repeat([]byte(" "), supervisor.MaxLaunchEnvBytes+1), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"another supervisor's": func(t *testing.T) string { return writeHandoff(t, "other") },
	} {
		t.Run(name, func(t *testing.T) {
			rec := execRig(t)
			path := arrange(t)
			if code, _ := runExec(t); code != exitUsage || rec.called {
				t.Fatalf("code %d, exec called %v", code, rec.called)
			}
			requireGone(t, path, true)
		})
	}
}

// An object that fails the private checks, or a path outside the launch-env
// directory, is refused and never deleted.
func TestSupervisorExecRefusesUnsafeObjectsWithoutDeletingThem(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T) (refused string, keep []string){
		"symlink": func(t *testing.T) (string, []string) {
			p := writeHandoff(t, "box")
			target := filepath.Join(filepath.Dir(p), "target")
			if err := os.Rename(p, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			return p, []string{p, target}
		},
		"mode 0644": func(t *testing.T) (string, []string) {
			p := writeHandoff(t, "box")
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
			return p, []string{p}
		},
		"hard link": func(t *testing.T) (string, []string) {
			p := writeHandoff(t, "box")
			other := filepath.Join(t.TempDir(), "other")
			if err := os.Link(p, other); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
			return p, []string{p, other}
		},
		"outside the launch-env dir": func(t *testing.T) (string, []string) {
			p := writeHandoff(t, "box")
			outside := filepath.Join(filepath.Dir(filepath.Dir(p)), filepath.Base(p))
			if err := os.Rename(p, outside); err != nil {
				t.Fatal(err)
			}
			t.Setenv(supervisor.EnvSupervisorEnvFile, outside)
			return outside, []string{outside}
		},
		"wrong name": func(t *testing.T) (string, []string) {
			p := writeHandoff(t, "box")
			wrong := filepath.Join(filepath.Dir(p), "registry.json")
			if err := os.Rename(p, wrong); err != nil {
				t.Fatal(err)
			}
			t.Setenv(supervisor.EnvSupervisorEnvFile, wrong)
			return wrong, []string{wrong}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := execRig(t)
			_, keep := arrange(t)
			if code, _ := runExec(t); code != exitUsage || rec.called {
				t.Fatalf("code %d, exec called %v", code, rec.called)
			}
			for _, p := range keep {
				requireGone(t, p, false)
			}
			if name == "hard link" {
				body, err := os.ReadFile(keep[1])
				if err != nil || !bytes.Contains(body, []byte(execSecretBWS)) {
					t.Fatalf("the other link's content changed (%v)", err)
				}
			}
		})
	}
}

// A pane respawn re-runs the argv after the file was consumed: the wrapper
// warns and starts the supervisor anyway.
func TestSupervisorExecWarnsAndStartsWhenTheFileIsGone(t *testing.T) {
	rec := execRig(t)
	path := writeHandoff(t, "box")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	code, out := runExec(t)
	if code != exitOK || !rec.called || strings.Count(strings.TrimSpace(out), "\n") != 0 || !strings.Contains(out, "warning") {
		t.Fatalf("code %d, exec called %v, stderr %q", code, rec.called, out)
	}
	if slices.Contains(rec.env, "BWS_ACCESS_TOKEN="+execSecretBWS) {
		t.Fatal("a removed file still handed off its environment")
	}
}

// With HOME unset the passwd home resolves the directory; the wrapper either
// starts (no such file there) or refuses — it never panics.
func TestSupervisorExecWithoutHomeUsesThePasswdHome(t *testing.T) {
	rec := execRig(t)
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		t.Skip("no passwd home")
	}
	t.Setenv("HOME", "")
	if err := os.Unsetenv("HOME"); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(u.HomeDir)
	if err != nil {
		t.Skipf("passwd home unresolvable: %v", err)
	}
	t.Setenv(supervisor.EnvSupervisorEnvFile, filepath.Join(canonical, ".lotan", "supervisor", "launch-env-"+strings.Repeat("0", 32)+".json"))
	code, out := runExec(t)
	switch {
	case code == exitOK && rec.called && strings.Contains(out, "warning"):
	case code == exitUsage && !rec.called:
	default:
		t.Fatalf("code %d, exec called %v, stderr %q", code, rec.called, out)
	}
}

func TestSupervisorExecNeedsACommand(t *testing.T) {
	rec := execRig(t)
	for _, argv := range [][]string{nil, {"--"}, {"/bin/true"}} {
		if code := runSupervisorExecSubcommand(argv, &bytes.Buffer{}); code != exitUsage || rec.called {
			t.Fatalf("argv %v: code %d, exec called %v", argv, code, rec.called)
		}
	}
	// The hidden subcommand is reached through the top-level dispatch.
	var stdout, stderr bytes.Buffer
	if code := run([]string{supervisor.LaunchExecSubcommand, "--", "/bin/true"}, &stdout, &stderr); code != exitOK || !rec.called {
		t.Fatalf("run: code %d, exec called %v, stderr %q", code, rec.called, stderr.String())
	}
}
