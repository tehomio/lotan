package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func TestGitSecurityMirrorReadsTheHeadWithoutACheckout(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "--initial-branch=main")
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lifecycle.toml"), []byte("[security_trigger]\nprefixes = [\"auth/\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	// An uncommitted edit is not what the audit reads.
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lifecycle.toml"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := gitSecurityMirror{}
	data, sha, err := m.ReadHeadFile(context.Background(), repo, ".agents/lifecycle.toml")
	if err != nil || sha != head || !strings.Contains(string(data), "prefixes") {
		t.Fatalf("ReadHeadFile = %q, %q, %v; want the committed file at %s", data, sha, err, head)
	}
	if _, _, err := m.ReadHeadFile(context.Background(), repo, "missing.toml"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: err = %v, want os.ErrNotExist", err)
	}
	files, err := m.ListHeadFiles(context.Background(), repo, sha)
	if err != nil || !slices.Equal(files, []string{".agents/lifecycle.toml"}) {
		t.Fatalf("ListHeadFiles = %v, %v", files, err)
	}
}
