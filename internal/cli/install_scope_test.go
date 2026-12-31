package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// makeSourceRepo turns dir into a Git repository that config.IsLotanSource
// recognizes as the tehomio/lotan source checkout.
func makeSourceRepo(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"remote", "add", "origin", "https://github.com/tehomio/lotan.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	marker := filepath.Join(dir, "internal", "payload", "gen", "main.go")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRemovedScopeFlagsExit2BeforeAnyRead pins that --stealth exits 2 naming the plain command
// on init, update, verify, activate and tiers resolve, and --user does on activate and tiers
// resolve. On init, update and verify --user is the deprecated user-scope alias (see
// TestDeprecatedUserFlagSelectsUserScopeAnywhere); --stealth wins over it, with no deprecation line.
func TestRemovedScopeFlagsExit2BeforeAnyRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"init --stealth", []string{"init", "--stealth", "--yes"}, "run lotan init"},
		{"update --stealth", []string{"update", "--stealth"}, "run lotan update"},
		{"verify --stealth", []string{"verify", "--stealth"}, "run lotan verify"},
		{"init --stealth --user", []string{"init", "--stealth", "--user", "--yes"}, "run lotan init"},
		{"update --user --stealth", []string{"update", "--assets-only", "--user", "--stealth"}, "run lotan update"},
		{"verify --user --stealth", []string{"verify", "--user", "--stealth"}, "run lotan verify"},
		{"activate --user", []string{"activate", "--user"}, "run lotan activate"},
		{"activate --stealth", []string{"activate", "--stealth"}, "run lotan activate"},
		{"tiers resolve --user", []string{"tiers", "resolve", "--user", "mid-engineer"}, "run lotan tiers resolve"},
		{"tiers resolve --stealth", []string{"tiers", "resolve", "--stealth", "mid-engineer"}, "run lotan tiers resolve"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errs := runCapture(t, tc.argv...)
			if code != exitUsage {
				t.Fatalf("exit = %d, want %d; stderr=%q", code, exitUsage, errs)
			}
			if !strings.Contains(errs, tc.want) || strings.Contains(errs, "--user is deprecated") {
				t.Fatalf("stderr = %q, want a removed message naming %q and no deprecation line", errs, tc.want)
			}
			wantMsg := "--user/--stealth were removed"
			if tc.argv[0] == "init" || tc.argv[0] == "update" || tc.argv[0] == "verify" {
				wantMsg = "--stealth was removed"
			}
			if !strings.Contains(errs, wantMsg) {
				t.Fatalf("stderr = %q, want %q", errs, wantMsg)
			}
		})
	}
}

// gitState is the repository state a user-scope command must leave alone: HEAD, the tracked
// files and the porcelain status with ignored files.
func gitState(t *testing.T, repo string) string {
	t.Helper()
	var b strings.Builder
	for _, args := range [][]string{{"rev-parse", "--verify", "-q", "HEAD"}, {"ls-files"}, {"status", "--porcelain", "--ignored"}} {
		out, _ := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		b.WriteString(strings.Join(args, " ") + ":\n" + string(out))
	}
	return b.String()
}

func deprecationLines(stderr string) int {
	return strings.Count(stderr, "--user is deprecated")
}

// TestDeprecatedUserFlagSelectsUserScopeAnywhere pins the deprecated --user alias an older
// release still sends (its health probe `verify --user`, `update --assets-only --user`, the
// supervisor self-release `init --user --yes`): inside a repository, with --repo or
// $LOTAN_REPO, it is the plain user scope, prints one deprecation line, and never reads the
// repository: not its pending legacy state, not its committed or local config.
// @spec-drift-reviewed: lotan-7xqnj
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#Lotan resolves one install scope per invocation
func TestDeprecatedUserFlagSelectsUserScopeAnywhere(t *testing.T) {
	repo, home, _ := migrationFixture(t) // a repo with pending legacy state, in a private HOME
	t.Setenv(repoEnv, "")
	t.Chdir(repo)
	initSeams(t, false, initFailReader{t})
	repoBefore, stateBefore := treeDigest(t, repo), gitState(t, repo)
	assertPristine := func(t *testing.T) {
		t.Helper()
		requireUnchanged(t, repoBefore, repo)
		if got := gitState(t, repo); got != stateBefore {
			t.Fatalf("git state changed:\n%s\nwant:\n%s", got, stateBefore)
		}
		if _, err := os.Stat(filepath.Join(home, ".lotan", "repos")); !os.IsNotExist(err) {
			t.Fatalf("a repository was rendered or registered under ~/.lotan/repos: %v", err)
		}
	}
	userDoc := func(t *testing.T, out string) map[string]any {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["scope"] != "user" {
			t.Fatalf("stdout %q (%v), want a JSON document with scope user", out, err)
		}
		return doc
	}

	t.Run("plain init in the repo still refuses its pending state", func(t *testing.T) {
		code, _, errs := runCapture(t, "--repo", repo, "init", "--yes")
		if code == exitOK || !strings.Contains(errs, "pending") && !strings.Contains(errs, "legacy") {
			t.Fatalf("exit %d stderr %q, want the pending-migration refusal", code, errs)
		}
		assertPristine(t)
	})
	t.Run("init --user --repo ignores the repository", func(t *testing.T) {
		code, out, errs := runCapture(t, "--repo", repo, "--json", "init", "--user", "--yes")
		if code != exitOK || deprecationLines(errs) != 1 || strings.Contains(errs, "pending") {
			t.Fatalf("exit %d stderr %q", code, errs)
		}
		userDoc(t, out)
		if _, err := os.Stat(filepath.Join(home, ".lotan", "user-assets")); err != nil {
			t.Fatalf("user assets not installed: %v", err)
		}
		assertPristine(t)
	})
	t.Run("init --user with $LOTAN_REPO ignores the repository", func(t *testing.T) {
		t.Setenv(repoEnv, repo)
		code, out, errs := runCapture(t, "--json", "init", "--user", "--yes")
		if code != exitOK || deprecationLines(errs) != 1 {
			t.Fatalf("exit %d stderr %q", code, errs)
		}
		userDoc(t, out)
		assertPristine(t)
	})
	t.Run("verify --user in the repo reports the user scope", func(t *testing.T) {
		code, out, errs := runCapture(t, "--json", "verify", "--user")
		if code != exitOK || deprecationLines(errs) != 1 {
			t.Fatalf("exit %d stderr %q stdout %q", code, errs, out)
		}
		userDoc(t, out)
		assertPristine(t)
	})
	t.Run("update --assets-only --user --repo reports the user scope", func(t *testing.T) {
		code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only", "--user")
		if code != exitOK || deprecationLines(errs) != 1 {
			t.Fatalf("exit %d stderr %q stdout %q", code, errs, out)
		}
		if d := updateDecodeAssets(t, out); d.Scope != "user" {
			t.Fatalf("scope = %q, want user", d.Scope)
		}
		assertPristine(t)
	})
	t.Run("init --user cannot be combined with a migration submode", func(t *testing.T) {
		code, _, errs := runCapture(t, "--repo", repo, "init", "--user", "--migrate-state")
		if code != exitUsage || !strings.Contains(errs, "--user cannot be combined with --migrate-state") {
			t.Fatalf("exit %d stderr %q", code, errs)
		}
		assertPristine(t)
	})
}

// TestDeprecatedUserFlagReadsTelemetryFromTheUserLayerOnly pins that init --user reports
// telemetry from ~/.lotan/config.toml, never from the repository --repo names.
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#Lotan resolves one install scope per invocation
func TestDeprecatedUserFlagReadsTelemetryFromTheUserLayerOnly(t *testing.T) {
	repo, otlp, _ := telEnv(t)
	home := os.Getenv("HOME")
	// A committed telemetry table makes a repo-reading init report config-error.
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte(telSource), 0o644); err != nil {
		t.Fatal(err)
	}
	initSeams(t, false, initFailReader{t})
	code, d, _, errs := telInit(t, repo, "", "--user", "--yes")
	if code != exitOK || d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: "no-telemetry-source", CredentialSource: "none"}) {
		t.Fatalf("exit %d stderr %q telemetry %+v, want the repo's table ignored", code, errs, d.Telemetry)
	}
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".lotan", "config.toml"), []byte("[telemetry]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, d, _, errs = telInit(t, repo, "", "--user", "--yes")
	if code != exitOK || !d.Telemetry.Disabled || d.Telemetry.Source != "config" {
		t.Fatalf("exit %d stderr %q telemetry %+v, want the user layer's enabled = false", code, errs, d.Telemetry)
	}
}

// installPayload writes the whole payload into target with plain MkdirAll/WriteFile: a fixture writer for
// verify/update tests, NOT init (init writes through install.Install, which refuses symlinked components).
func installPayload(t *testing.T, target install.Target) int {
	t.Helper()
	entries, err := install.ExpectedEntries(target)
	if err != nil || len(entries) == 0 {
		t.Fatalf("payload entries: %d, %v", len(entries), err)
	}
	for _, e := range entries {
		p := target.Path(e.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, e.Content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return len(entries)
}

func runCapture(t *testing.T, argv ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(argv, &out, &errb)
	return code, out.String(), errb.String()
}

// expectedFor is the entry set a scope should hold: the payload plus
// rendered adapters in the repo scope, and in the user scope the user Target
// of the test's HOME (the payload, harness agents and the user render).
func expectedFor(t *testing.T, user bool) ([]archive.Entry, error) {
	t.Helper()
	if !user {
		return install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	}
	target, err := install.Resolve(true, "")
	if err != nil {
		return nil, err
	}
	return install.ExpectedEntries(target)
}

func wantCounts(t *testing.T, got verifyCounts, matches, modified, missing, unexpected int) {
	t.Helper()
	want := verifyCounts{matches, modified, missing, unexpected}
	if got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

// TestDeprecatedUserFlagStaysOutOfHelp pins that --user stays hidden: the rollback probe
// classifies a binary whose `update --help` lists --user as a legacy (pre-user-scope) release.
func TestDeprecatedUserFlagStaysOutOfHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, cmd := range []string{"init", "update", "verify"} {
		code, out, errs := runCapture(t, cmd, "--help")
		if code != exitOK || strings.Contains(out+errs, "--user") {
			t.Errorf("%s --help: exit %d, output lists --user: %q %q", cmd, code, out, errs)
		}
	}
}
