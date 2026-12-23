package releaseqa_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/releaseqa"
)

func initTestRepo(t *testing.T) (repo string, headSHA string) {
	t.Helper()
	repo = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		fullArgs := append([]string{"-C", repo, "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "tag.forceSignAnnotated=false"}, args...)
		cmd := exec.Command("git", fullArgs...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	git("init", "-b", "main")
	write(".lotan/personas/qa-breaker.md", "# QA Breaker\n")
	write("openspec/specs/lotan/cli/spec.md", "# CLI Spec\nRequirement: release qualify\n")
	write("internal/cli/sample.go", "package cli\n// v1\n")
	git("add", ".")
	git("commit", "-m", "chore: initial")
	git("tag", "v0.14.0")

	write("internal/cli/sample.go", "package cli\n// v2 changed\n")
	git("add", "internal/cli/sample.go")
	git("commit", "-m", "feat: update cli")
	return repo, git("rev-parse", "HEAD")
}

func TestRunRefusesInvalidAdmissionAndEnforcesIsolationAndReadOnly(t *testing.T) {
	repo, headSHA := initTestRepo(t)

	t.Run("refuses without approval, endpoint, token, or over 15m cap", func(t *testing.T) {
		r := &fakeRunner{finalText: "No findings."}
		cases := []struct {
			name string
			opts releaseqa.Options
		}{
			{
				name: "no approval",
				opts: releaseqa.Options{
					Runner: r, RepoRoot: repo, RCEndpointURL: "http://127.0.0.1:9999", RCProbeToken: "tok",
				},
			},
			{
				name: "missing endpoint",
				opts: releaseqa.Options{
					ApproveModelRun: true, Runner: r, RepoRoot: repo, RCProbeToken: "tok",
				},
			},
			{
				name: "missing token",
				opts: releaseqa.Options{
					ApproveModelRun: true, Runner: r, RepoRoot: repo, RCEndpointURL: "http://127.0.0.1:9999",
				},
			},
			{
				name: "timeout over 15m",
				opts: releaseqa.Options{
					ApproveModelRun: true, Runner: r, RepoRoot: repo,
					RCEndpointURL: "http://127.0.0.1:9999", RCProbeToken: "tok", Timeout: 16 * time.Minute,
				},
			},
		}
		for _, tc := range cases {
			if _, err := releaseqa.Run(context.Background(), tc.opts); !errors.Is(err, evalcore.ErrRefused) {
				t.Fatalf("%s: err = %v, want ErrRefused", tc.name, err)
			}
		}
		if r.count() != 0 {
			t.Fatalf("started %d trials on refused admissions", r.count())
		}
	})

	t.Run("passes isolated diff-scoped run against booted RC", func(t *testing.T) {
		r := &fakeRunner{finalText: "No findings."}
		rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun:     true,
			Runner:              r,
			Model:               "anthropic/claude-sonnet-5-5",
			RepoRoot:            repo,
			RCEndpointURL:       "http://127.0.0.1:18080",
			RCProbeToken:        "ephemeral-tok",
			ReadinessOutputPath: "/tmp/out/readiness.json",
			Timeout:             10 * time.Minute,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.Status != releaseqa.StatusPassed || rep.DirtyTree || rep.BaseRef != "v0.14.0" || rep.HeadSHA != headSHA {
			t.Fatalf("unexpected report: %+v", rep)
		}
		if r.count() != 1 {
			t.Fatalf("calls = %d, want 1", r.count())
		}
		spec := r.calls[0]
		if !slices.Contains(spec.ExcludeTools, "edit") || !slices.Contains(spec.ExcludeTools, "write") {
			t.Fatalf("ExcludeTools = %v, want edit & write masked", spec.ExcludeTools)
		}
		if !strings.HasSuffix(spec.AppendSystemPromptFile, filepath.FromSlash(".lotan/personas/qa-breaker.md")) {
			t.Fatalf("AppendSystemPromptFile = %q", spec.AppendSystemPromptFile)
		}
		if !slices.Contains(spec.BlockedReadPaths, repo) {
			t.Fatalf("BlockedReadPaths = %v, want repo root blocked", spec.BlockedReadPaths)
		}
		if !strings.Contains(r.fixtureBody["rc.diff"], "// v2 changed") {
			t.Fatalf("rc.diff missing expected diff:\n%s", r.fixtureBody["rc.diff"])
		}
		if !strings.Contains(r.fixtureBody["affected-specs.md"], "openspec/specs/lotan/cli/spec.md") {
			t.Fatalf("affected-specs.md missing discovered CLI spec:\n%s", r.fixtureBody["affected-specs.md"])
		}
		if !strings.Contains(spec.Prompt, "http://127.0.0.1:18080") || !strings.Contains(spec.Prompt, "ephemeral-tok") {
			t.Fatalf("prompt missing RC endpoint or probe token:\n%s", spec.Prompt)
		}
	})

	t.Run("fails closed when repo tree becomes dirty during run", func(t *testing.T) {
		r := &fakeRunner{
			finalText: "No findings.",
			onRun: func(evalcore.TrialSpec) {
				_ = os.WriteFile(filepath.Join(repo, "leaked.txt"), []byte("dirty\n"), 0o644)
			},
		}
		t.Cleanup(func() { _ = os.Remove(filepath.Join(repo, "leaked.txt")) })
		rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun: true,
			Runner:          r,
			RepoRoot:        repo,
			RCEndpointURL:   "http://127.0.0.1:18080",
			RCProbeToken:    "ephemeral-tok",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.Status != releaseqa.StatusFailed || !rep.DirtyTree {
			t.Fatalf("expected DirtyTree failure, got %+v", rep)
		}
	})

	t.Run("fails closed on must-fix finding and unparseable output", func(t *testing.T) {
		mustFixOut := "```yaml\nfindings:\n  - {id: qa-broken-auth, severity: must-fix, location: /api/v1/healthz, invariant: auth, repro: curl, observed: 500, expected: 200}\n```"
		r := &fakeRunner{finalText: mustFixOut}
		rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun: true,
			Runner:          r,
			RepoRoot:        repo,
			RCEndpointURL:   "http://127.0.0.1:18080",
			RCProbeToken:    "ephemeral-tok",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.Status != releaseqa.StatusFailed || len(rep.Findings) != 1 || rep.Findings[0].Severity != releaseqa.SeverityMustFix {
			t.Fatalf("expected must-fix failure, got %+v", rep)
		}

		// Garbled output must never pass.
		rBad := &fakeRunner{finalText: "Everything looks probably fine maybe?"}
		repBad, err := releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun: true,
			Runner:          rBad,
			RepoRoot:        repo,
			RCEndpointURL:   "http://127.0.0.1:18080",
			RCProbeToken:    "ephemeral-tok",
		})
		if err != nil {
			t.Fatalf("Run bad output: %v", err)
		}
		if repBad.Status != releaseqa.StatusFailed {
			t.Fatalf("unparseable output should fail closed, got %+v", repBad)
		}
	})
}
