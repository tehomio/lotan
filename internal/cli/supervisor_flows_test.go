package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestSupervisorUnblockReportsLocalConfigReadOnly(t *testing.T) {
	repo, home := homeGitRepo(t)

	// Defaults: disabled and inactive, the documented bounds, no files written.
	code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "unblock", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	doc := decodeRenovateDocument(t, out)
	for k, want := range map[string]any{
		"schema": "lotan.supervisor.unblock/v1", "scope": "repo", "enabled": false, "active": false,
		"poll_interval_seconds": float64(300), "max_auto_clears_per_run": float64(2), "stall_minutes": float64(15),
		"max_branch_resets": float64(1), "auto_admit_blockers": true,
		"skill": ".lotan/skills/lotan-supervisor-unblock.md",
	} {
		if !reflect.DeepEqual(doc[k], want) {
			t.Errorf("%s = %#v, want %#v", k, doc[k], want)
		}
	}
	if patterns, _ := doc["transient_patterns"].([]any); len(patterns) == 0 {
		t.Errorf("transient_patterns = %#v, want the defaults", doc["transient_patterns"])
	}
	requireAbsent(t, filepath.Join(home, ".lotan", "supervisor"))

	// The user-global layer enables it; `--json` before the verb is the same document.
	writeUserGlobalConfig(t, home, "[supervisor.unblock]\nenabled = true\nstall_minutes = 30\n")
	code, out, errOut = runCapture(t, "--repo", repo, "--json", "supervisor", "unblock")
	if code != exitOK || errOut != "" {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	doc = decodeRenovateDocument(t, out)
	if doc["enabled"] != true || doc["active"] != true || doc["stall_minutes"] != float64(30) {
		t.Errorf("document = %v", doc)
	}

	// Invalid bounds are refused with exit 2 naming the key.
	writeUserGlobalConfig(t, home, "[supervisor.unblock]\nmax_auto_clears_per_run = 0\n")
	code, out, errOut = runCapture(t, "--repo", repo, "supervisor", "unblock", "--json")
	if code != exitError || out != "" || !strings.Contains(errOut, "supervisor.unblock.max_auto_clears_per_run") {
		t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestSupervisorSelfReleaseRunRefusals(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "disabled") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
	t.Run("bad flag", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		if code, _, _ := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--bogus"); code != exitUsage {
			t.Fatalf("code %d, want %d", code, exitUsage)
		}
	})
}

// gitIn runs git in dir with a fixed identity.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSupervisorSelfReleaseRunFailsClosedOnReleaseHold(t *testing.T) {
	repo, home := homeGitRepo(t)
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "--bare", "--initial-branch=main")

	src := filepath.Join(t.TempDir(), "lotan-src")
	gitIn(t, filepath.Dir(src), "clone", "-q", origin, src)
	gitIn(t, src, "checkout", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(src, "cmd", "lotan"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join("cmd", "lotan", "main.go"), "package main\n")
	gitIn(t, src, "add", "-A")
	gitIn(t, src, "commit", "-q", "-m", "init")
	gitIn(t, src, "tag", "-a", "-m", "v0.1.0", "v0.1.0")
	write("RELEASE_HOLD", "not now\n")
	gitIn(t, src, "add", "-A")
	gitIn(t, src, "commit", "-q", "-m", "hold the release")
	gitIn(t, src, "push", "-q", "origin", "main", "--tags")

	writeUserGlobalConfig(t, home, "[supervisor.self_release]\nenabled = true\nsource_repo = "+`"`+src+`"`+"\n")
	for _, argv := range [][]string{
		{"--repo", repo, "supervisor", "self-release", "run", "--json"},
		{"--repo", repo, "supervisor", "self-release", "run"},
	} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitError || out != "" || !strings.Contains(errOut, "release-hold-active") {
			t.Fatalf("%v: code %d stdout %q stderr %q, want exit %d reporting release-hold-active", argv, code, out, errOut, exitError)
		}
	}
	if tags := gitIn(t, origin, "tag", "--list"); tags != "v0.1.0" {
		t.Fatalf("origin tags = %q, want only v0.1.0: a held release cuts no tag", tags)
	}
}

func TestSupervisorFlowKitRegistersEverySupervisorFlow(t *testing.T) {
	kit, err := newSupervisorFlowKit(config.Config{Supervisor: config.DefaultSupervisor()}, t.TempDir(), config.Server{}, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"alerts", "closeout", "deploy", "renovate", "self_release", "unblock"}
	if got := kit.Registry.Names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("flows = %v, want %v", got, want)
	}
	// Nothing is enabled by default, so nothing runs periodically.
	if p := kit.Registry.Periodic(kit.Env.Config); len(p) != 0 {
		t.Fatalf("periodic flows by default = %v, want none", p)
	}
}
