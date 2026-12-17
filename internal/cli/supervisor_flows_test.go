package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func TestSupervisorSelfReleaseRunRefusals(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "disabled") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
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
	code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--json")
	if code != exitError || out != "" || !strings.Contains(errOut, "release-hold-active") {
		t.Fatalf("code %d stdout %q stderr %q, want exit %d reporting release-hold-active", code, out, errOut, exitError)
	}
	if tags := gitIn(t, origin, "tag", "--list"); tags != "v0.1.0" {
		t.Fatalf("origin tags = %q, want only v0.1.0: a held release cuts no tag", tags)
	}
}

// TestSupervisorRunSchedulesEnabledFlows proves `lotan supervisor run` wires the
// flow registry into the runner: an enabled periodic flow is ticked and
// recorded in runtime-state.json. The runner polls flows every
// supervisorrun.FlowPollInterval, so this waits out one poll.
func TestSupervisorRunSchedulesEnabledFlows(t *testing.T) {
	f := startSupervisorWithConfig(t, "sup-flows", "[supervisor.unblock]\nenabled = true\n")
	store := supervisorrun.NewStore(f.home)
	deadline := time.Now().Add(supervisorrun.FlowPollInterval + 15*time.Second)
	for {
		if st, err := store.Load(); err == nil && st.Flows["unblock"].Runs > 0 {
			if st.Flows["unblock"].LastTrigger != supervisorflows.TriggerPeriodic {
				t.Fatalf("unblock trigger = %q, want %q", st.Flows["unblock"].LastTrigger, supervisorflows.TriggerPeriodic)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the enabled unblock flow never ran; flows = %+v", func() any { st, _ := store.Load(); return st.Flows }())
		}
		time.Sleep(100 * time.Millisecond)
	}
}
