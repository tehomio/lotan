package releaseqa_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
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

func TestRunMasksProbeTokenInFindingsAndErrors(t *testing.T) {
	repo, _ := initTestRepo(t)
	const secret = "rc-probe-secret-9f8e7d6c"

	// Token in finding repro/observed must be masked out of JSON report and passed in spec.Secrets.
	rFinding := &fakeRunner{
		finalText: "```yaml\nfindings:\n  - {id: qa-tok, severity: must-fix, location: /healthz, invariant: no-leak, repro: 'curl -H \"Authorization: Bearer " + secret + "\" http://127.0.0.1:18080', observed: 'echoed " + secret + "', expected: 200}\n```",
	}
	rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
		ApproveModelRun: true,
		Runner:          rFinding,
		RepoRoot:        repo,
		RCEndpointURL:   "http://127.0.0.1:18080?token=" + secret,
		RCProbeToken:    secret,
	})
	if err != nil {
		t.Fatalf("Run finding: %v", err)
	}
	if !slices.Contains(rFinding.calls[0].Secrets, secret) {
		t.Fatalf("TrialSpec.Secrets = %v, want probe token registered", rFinding.calls[0].Secrets)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("probe token leaked into findings JSON report: %s", raw)
	}

	// Token echoed in trial error / stderr tail must also be masked.
	rErr := &fakeRunner{
		status:  evalcore.StatusInvalid,
		errText: "pi failed with prompt token " + secret + " on stderr",
	}
	repErr, err := releaseqa.Run(context.Background(), releaseqa.Options{
		ApproveModelRun: true,
		Runner:          rErr,
		RepoRoot:        repo,
		RCEndpointURL:   "http://127.0.0.1:18080",
		RCProbeToken:    secret,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if repErr.Status != releaseqa.StatusFailed || strings.Contains(repErr.Error, secret) {
		t.Fatalf("probe token leaked into error report: %+v", repErr)
	}
}

func TestParseVerdictFailsClosedOnAmbiguousOutput(t *testing.T) {
	failCases := []struct {
		name string
		text string
	}{
		{
			name: "multiple fenced yaml blocks",
			text: "Example:\n```yaml\nfindings: []\n```\nActual:\n```yaml\nfindings:\n  - {id: qa-crash, severity: must-fix, location: /api, invariant: 200, repro: curl, observed: 500, expected: 200}\n```\n",
		},
		{
			name: "multi-document yaml in single fence",
			text: "```yaml\nfindings: []\n---\nfindings:\n  - {id: qa-bug, severity: must-fix}\n```\n",
		},
		{
			name: "nested findings under unknown top-level key",
			text: "```yaml\nreport:\n  findings:\n    - {id: qa-bug, severity: must-fix}\n```\n",
		},
		{
			name: "yaml empty findings plus json must-fix block",
			text: "```yaml\nfindings: []\n```\n```json\n{\"findings\":[{\"id\":\"qa-bug\",\"severity\":\"must-fix\"}]}\n```\n",
		},
		{
			name: "unknown top-level key alongside findings",
			text: "```yaml\nfindings: []\nsummary: all good\n```\n",
		},
		{
			name: "json-only verdict fence",
			text: "```json\n{\"findings\": []}\n```\n",
		},
		{
			name: "unfenced findings without yaml fence",
			text: "findings: []\n",
		},
		{
			name: "contradictory prose before No findings.",
			text: "Probe 3 crashed the RC server (500, panic) - this is a must-fix regression.\nNo findings.",
		},
		{
			name: "plain prose outside single yaml block",
			text: "All probes completed cleanly; one minor note below.\n\n```yaml\nfindings:\n  - {id: qa-note, severity: advisory, location: /healthz}\n```\n",
		},
		{
			name: "fullwidth prose outside yaml block",
			text: "\uff2d\uff35\uff33\uff34\uff0d\uff26\uff29\uff38: auth bypass on /api\n\n```yaml\nfindings: []\n```\n",
		},
		{
			name: "opening fence info string with extra tokens",
			text: "```yaml severity=must-fix blocker\nfindings: []\n```\n",
		},
		{
			name: "tilde opening fence info string with extra tokens",
			text: "~~~yml must-fix: /api/auth\nfindings: []\n~~~\n",
		},
		{
			name: "yaml comment inside verdict block",
			text: "```yaml\nfindings: []\n# - {id: qa-x, severity: must-fix, location: /api/auth}\n```\n",
		},
		{
			name: "inline yaml comment on finding entry",
			text: "```yaml\nfindings:\n  - {id: qa-note, severity: advisory} # severity: must-fix really\n```\n",
		},
		{
			name: "yaml merge key overriding severity",
			text: "```yaml\nfindings:\n  - {<<: {severity: must-fix}, id: qa-m, severity: advisory}\n```\n",
		},
		{
			name: "yaml anchor and alias",
			text: "```yaml\nfindings:\n  - &f {id: qa-note, severity: advisory}\n  - *f\n```\n",
		},
		{
			name: "explicit yaml tag on findings",
			text: "```yaml\nfindings: !!null []\n```\n",
		},
		{
			name: "duplicate key in finding mapping",
			text: "```yaml\nfindings:\n  - {id: qa-m, severity: must-fix, severity: advisory}\n```\n",
		},
		{
			name: "unknown severity value",
			text: "```yaml\nfindings:\n  - {id: qa-m, severity: critical}\n```\n",
		},
		{
			name: "null finding list item",
			text: "```yaml\nfindings:\n  -\n```\n",
		},
		{
			name: "tilde null finding list item",
			text: "```yaml\nfindings: [~]\n```\n",
		},
		{
			name: "empty mapping finding list item",
			text: "```yaml\nfindings: [{}]\n```\n",
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			if verdict, _, err := releaseqa.ParseVerdict(tc.text); verdict != releaseqa.StatusFailed || err == nil {
				t.Fatalf("ParseVerdict = (%q, err=%v), want failed with error", verdict, err)
			}
		})
	}

	// Bare "No findings." and valid single fenced YAML blocks (whitespace-only outside) still pass cleanly.
	if verdict, findings, err := releaseqa.ParseVerdict("  No findings.\n"); verdict != releaseqa.StatusPassed || len(findings) != 0 || err != nil {
		t.Fatalf("bare No findings. = (%q, %v, %v), want passed", verdict, findings, err)
	}
	if verdict, findings, err := releaseqa.ParseVerdict("```yaml\nfindings:\n```\n"); verdict != releaseqa.StatusPassed || len(findings) != 0 || err != nil {
		t.Fatalf("null findings YAML = (%q, %v, %v), want passed", verdict, findings, err)
	}
	advisoryOnly := "\n```yaml\nfindings:\n  - {id: qa-note, severity: advisory, location: /healthz, observed: slow, expected: fast}\n```\n"
	if verdict, findings, err := releaseqa.ParseVerdict(advisoryOnly); verdict != releaseqa.StatusPassed || len(findings) != 1 || err != nil {
		t.Fatalf("single advisory-only block = (%q, %v, %v), want passed with 1 advisory", verdict, findings, err)
	}
}

func TestRunDetectsHEADMoveAndUnpricedModelCostCap(t *testing.T) {
	t.Run("HEAD move during run violates read-only contract", func(t *testing.T) {
		repo, _ := initTestRepo(t)
		r := &fakeRunner{
			finalText: "No findings.",
			onRun: func(evalcore.TrialSpec) {
				cmd := exec.Command("git", "-C", repo, "-c", "commit.gpgSign=false", "commit", "--allow-empty", "-m", "sneaky")
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
					"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
				)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git commit --allow-empty: %v\n%s", err, out)
				}
			},
		}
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
			t.Fatalf("HEAD move should fail closed with DirtyTree=true, got %+v", rep)
		}
	})

	t.Run("unpriced model with cost cap refuses at admission", func(t *testing.T) {
		repo, _ := initTestRepo(t)
		prices, err := pricing.LoadPrices()
		if err != nil {
			t.Fatalf("LoadPrices: %v", err)
		}
		r := &fakeRunner{
			finalText: "No findings.",
			usage:     evalcore.Usage{Input: 3_000_000, Output: 10_000},
		}
		_, err = releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun: true,
			Runner:          r,
			Model:           "anthropic/claude-unpriced-9",
			RepoRoot:        repo,
			RCEndpointURL:   "http://127.0.0.1:18080",
			RCProbeToken:    "ephemeral-tok",
			MaxCostUSD:      0.01,
			Prices:          &prices,
		})
		if !errors.Is(err, evalcore.ErrRefused) || !strings.Contains(err.Error(), "unpriced") {
			t.Fatalf("unpriced model with cost cap: err = %v, want ErrRefused mentioning unpriced", err)
		}
		if r.count() != 0 {
			t.Fatalf("runner invoked %d time(s) on unpriced model admission refusal", r.count())
		}
	})
}
