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

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/releaseqa"
)

func initTestRepo(t *testing.T) (repo string, headSHA string) {
	t.Helper()
	return initTestRepoWithSpecs(t, map[string]string{
		"openspec/specs/lotan/cli/spec.md": "# CLI Spec\nRequirement: release qualify\n",
	})
}

func initTestRepoWithSpecs(t *testing.T, specs map[string]string) (repo string, headSHA string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	personaPath := filepath.Join(config.UserLayout(home).UserCoreRoot, ".lotan", "personas", "qa-breaker.md")
	if err := os.MkdirAll(filepath.Dir(personaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(personaPath, []byte("# QA Breaker\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
	for rel, body := range specs {
		write(rel, body)
	}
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

	t.Run("collects nested leaf specs for split domain in sorted order", func(t *testing.T) {
		splitRepo, _ := initTestRepoWithSpecs(t, map[string]string{
			"openspec/specs/lotan/cli/release/spec.md": "# Release CLI Spec\n",
			"openspec/specs/lotan/cli/core/spec.md":    "# Core CLI Spec\n",
			"openspec/specs/lotan/cli/README.md":       "# Ignored README\n",
		})
		r := &fakeRunner{finalText: "No findings."}
		rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
			ApproveModelRun: true,
			Runner:          r,
			RepoRoot:        splitRepo,
			RCEndpointURL:   "http://127.0.0.1:18080",
			RCProbeToken:    "ephemeral-tok",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.Status != releaseqa.StatusPassed || r.count() != 1 {
			t.Fatalf("unexpected report=%+v calls=%d", rep, r.count())
		}
		body := r.fixtureBody["affected-specs.md"]
		coreIdx := strings.Index(body, "## openspec/specs/lotan/cli/core/spec.md")
		releaseIdx := strings.Index(body, "## openspec/specs/lotan/cli/release/spec.md")
		if coreIdx < 0 || releaseIdx < 0 || coreIdx >= releaseIdx {
			t.Fatalf("affected-specs.md missing sorted nested CLI specs (core=%d, release=%d):\n%s", coreIdx, releaseIdx, body)
		}
		if strings.Contains(body, "README.md") {
			t.Fatalf("affected-specs.md should not include non-spec README.md:\n%s", body)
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
		mustFixOut := "```json\n{\"findings\":[{\"id\":\"qa-broken-auth\",\"severity\":\"must-fix\",\"location\":\"/api/v1/healthz\",\"invariant\":\"auth\",\"repro\":\"curl\",\"observed\":\"500\",\"expected\":\"200\"}]}\n```"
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
	const secret = "rc-probe secret 9f8e7d6c"

	// Token in finding repro/observed and endpoint URL (raw, query-escaped, path-escaped)
	// must be masked out of JSON report and passed in spec.Secrets.
	rFinding := &fakeRunner{
		finalText: "```json\n{\"findings\":[{\"id\":\"qa-tok\",\"severity\":\"must-fix\",\"location\":\"/healthz\",\"invariant\":\"no-leak\",\"repro\":\"curl -H 'Authorization: Bearer " + secret + "' http://127.0.0.1:18080\",\"observed\":\"echoed " + secret + "\",\"expected\":\"200\"}]}\n```",
	}
	rep, err := releaseqa.Run(context.Background(), releaseqa.Options{
		ApproveModelRun: true,
		Runner:          rFinding,
		RepoRoot:        repo,
		RCEndpointURL:   "http://127.0.0.1:18080/rc-probe%20secret%209f8e7d6c?token=rc-probe+secret+9f8e7d6c",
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
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "9f8e7d6c") {
		t.Fatalf("probe token leaked into findings JSON report: %s", raw)
	}

	// Invalid --rc-endpoint-url admission error must not echo the raw URL or embedded token.
	if _, err := releaseqa.ValidateEndpointURL("http:///x?t=TOK_LEAK"); !errors.Is(err, evalcore.ErrRefused) || strings.Contains(err.Error(), "TOK_LEAK") {
		t.Fatalf("ValidateEndpointURL invalid URL: err = %v, want ErrRefused without raw URL", err)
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
		name    string
		text    string
		wantErr bool
	}{
		{
			name:    "prose outside single json block",
			text:    "All probes completed cleanly; one minor note below.\n\n```json\n{\"findings\":[{\"id\":\"qa-note\",\"severity\":\"advisory\",\"location\":\"/healthz\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "contradictory prose before No findings.",
			text:    "Probe 3 crashed the RC server (500, panic) - this is a must-fix regression.\nNo findings.",
			wantErr: true,
		},
		{
			name:    "two fenced json blocks",
			text:    "```json\n{\"findings\":[]}\n```\n```json\n{\"findings\":[{\"id\":\"qa-crash\",\"severity\":\"must-fix\",\"location\":\"/api\",\"invariant\":\"200\",\"repro\":\"curl\",\"observed\":\"500\",\"expected\":\"200\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "yaml info string rejected",
			text:    "```yaml\nfindings: []\n```\n",
			wantErr: true,
		},
		{
			name:    "uppercase JSON info string rejected",
			text:    "```JSON\n{\"findings\":[]}\n```\n",
			wantErr: true,
		},
		{
			name:    "opening fence info string with extra tokens",
			text:    "```json severity=must-fix blocker\n{\"findings\":[]}\n```\n",
			wantErr: true,
		},
		{
			name:    "unfenced json object",
			text:    "{\"findings\":[]}\n",
			wantErr: true,
		},
		{
			name:    "trailing json object after verdict",
			text:    "```json\n{\"findings\":[]}\n{\"findings\":[{\"id\":\"qa-bug\",\"severity\":\"must-fix\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "trailing junk after json verdict",
			text:    "```json\n{\"findings\":[]} // must-fix\n```\n",
			wantErr: true,
		},
		{
			name:    "duplicate top-level key",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-bug\",\"severity\":\"must-fix\"}],\"findings\":[]}\n```\n",
			wantErr: true,
		},
		{
			name:    "duplicate key in finding object",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"must-fix\",\"severity\":\"advisory\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "case-variant duplicate key in finding object",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"must-fix\",\"SEVERITY\":\"advisory\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "unknown top-level key alongside findings",
			text:    "```json\n{\"findings\":[],\"summary\":\"all good\"}\n```\n",
			wantErr: true,
		},
		{
			name:    "nested findings under unknown top-level key",
			text:    "```json\n{\"report\":{\"findings\":[{\"id\":\"qa-bug\",\"severity\":\"must-fix\"}]}}\n```\n",
			wantErr: true,
		},
		{
			name:    "unknown key inside finding object",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-a\",\"severity\":\"advisory\",\"extra\":\"must-fix\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "null findings array",
			text:    "```json\n{\"findings\":null}\n```\n",
			wantErr: true,
		},
		{
			name:    "null finding entry",
			text:    "```json\n{\"findings\":[null]}\n```\n",
			wantErr: true,
		},
		{
			name:    "empty object finding entry",
			text:    "```json\n{\"findings\":[{}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "non-string field value in finding",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-a\",\"severity\":\"advisory\",\"observed\":500}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "null field value in finding",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-a\",\"severity\":\"advisory\",\"observed\":null}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "wrong severity case",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"ADVISORY\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "severity with trailing whitespace",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"advisory\u00a0\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "unknown severity value",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"critical\"}]}\n```\n",
			wantErr: true,
		},
		{
			name:    "must-fix finding fails verdict",
			text:    "```json\n{\"findings\":[{\"id\":\"qa-m\",\"severity\":\"must-fix\",\"location\":\"/healthz\",\"observed\":\"500\",\"expected\":\"200\"}]}\n```\n",
			wantErr: false,
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			verdict, _, err := releaseqa.ParseVerdict(tc.text)
			if verdict != releaseqa.StatusFailed {
				t.Fatalf("ParseVerdict = (%q, err=%v), want failed", verdict, err)
			}
			if tc.wantErr && err == nil {
				t.Fatalf("ParseVerdict = (%q, err=nil), want non-nil error", verdict)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ParseVerdict = (%q, err=%v), want nil error for valid must-fix", verdict, err)
			}
		})
	}

	// Bare "No findings.", empty findings list, and valid single advisory-only JSON blocks pass cleanly.
	if verdict, findings, err := releaseqa.ParseVerdict("  No findings.\n"); verdict != releaseqa.StatusPassed || len(findings) != 0 || err != nil {
		t.Fatalf("bare No findings. = (%q, %v, %v), want passed", verdict, findings, err)
	}
	if verdict, findings, err := releaseqa.ParseVerdict("```json\n{\"findings\": []}\n```\n"); verdict != releaseqa.StatusPassed || len(findings) != 0 || err != nil {
		t.Fatalf("empty findings JSON = (%q, %v, %v), want passed", verdict, findings, err)
	}
	advisoryOnly := "\n```json\n{\"findings\":[{\"id\":\"qa-note\",\"severity\":\"advisory\",\"location\":\"/healthz\",\"observed\":\"slow\",\"expected\":\"fast\"}]}\n```\n"
	if verdict, findings, err := releaseqa.ParseVerdict(advisoryOnly); verdict != releaseqa.StatusPassed || len(findings) != 1 || err != nil {
		t.Fatalf("single advisory-only block = (%q, %v, %v), want passed with 1 advisory", verdict, findings, err)
	}
	advisoryPlainFence := "```\n{\"findings\":[{\"id\":\"qa-note\",\"severity\":\"advisory\"}]}\n```\n"
	if verdict, findings, err := releaseqa.ParseVerdict(advisoryPlainFence); verdict != releaseqa.StatusPassed || len(findings) != 1 || err != nil {
		t.Fatalf("empty-info-string advisory-only block = (%q, %v, %v), want passed with 1 advisory", verdict, findings, err)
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

func TestRunResolvesDefaultPersonaByScope(t *testing.T) {
	writeFile := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	evalPath := func(t *testing.T, p string) string {
		t.Helper()
		res, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	initRepo := func(t *testing.T, source bool) string {
		t.Helper()
		repo := evalPath(t, t.TempDir())
		git := func(args ...string) {
			t.Helper()
			full := append([]string{"-C", repo, "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "tag.forceSignAnnotated=false"}, args...)
			cmd := exec.Command("git", full...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		git("init", "-b", "main")
		if source {
			git("remote", "add", "origin", "https://github.com/tehomio/lotan.git")
			writeFile(t, filepath.Join(repo, "internal", "payload", "gen", "main.go"), "package main\n")
			writeFile(t, filepath.Join(repo, ".lotan", "personas", "qa-breaker.md"), "# Source QA Breaker\n")
		}
		writeFile(t, filepath.Join(repo, "app.go"), "package app\n// v1\n")
		git("add", ".")
		git("commit", "-m", "chore: init")
		git("tag", "v0.14.0")
		writeFile(t, filepath.Join(repo, "app.go"), "package app\n// v2\n")
		git("add", "app.go")
		git("commit", "-m", "feat: change")
		return repo
	}

	t.Run("consumer repo uses user core root when checkout has no .lotan", func(t *testing.T) {
		home := evalPath(t, t.TempDir())
		t.Setenv("HOME", home)
		want := filepath.Join(config.UserLayout(home).UserCoreRoot, ".lotan", "personas", "qa-breaker.md")
		writeFile(t, want, "# User Core QA Breaker\n")

		repo := initRepo(t, false)
		r := &fakeRunner{finalText: "No findings."}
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
		if rep.Status != releaseqa.StatusPassed || r.count() != 1 {
			t.Fatalf("unexpected report=%+v calls=%d", rep, r.count())
		}
		if got := r.calls[0].AppendSystemPromptFile; got != want {
			t.Fatalf("AppendSystemPromptFile = %q, want %q", got, want)
		}
	})

	t.Run("consumer repo falls back to legacy home root", func(t *testing.T) {
		home := evalPath(t, t.TempDir())
		t.Setenv("HOME", home)
		want := filepath.Join(home, ".lotan", "personas", "qa-breaker.md")
		writeFile(t, want, "# Legacy Home QA Breaker\n")

		repo := initRepo(t, false)
		r := &fakeRunner{finalText: "No findings."}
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
		if rep.Status != releaseqa.StatusPassed || r.count() != 1 {
			t.Fatalf("unexpected report=%+v calls=%d", rep, r.count())
		}
		if got := r.calls[0].AppendSystemPromptFile; got != want {
			t.Fatalf("AppendSystemPromptFile = %q, want %q", got, want)
		}
	})

	t.Run("lotan source repo uses checkout over user core root", func(t *testing.T) {
		home := evalPath(t, t.TempDir())
		t.Setenv("HOME", home)
		writeFile(t, filepath.Join(config.UserLayout(home).UserCoreRoot, ".lotan", "personas", "qa-breaker.md"), "# User Core QA Breaker\n")

		repo := initRepo(t, true)
		want := filepath.Join(repo, ".lotan", "personas", "qa-breaker.md")
		r := &fakeRunner{finalText: "No findings."}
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
		if rep.Status != releaseqa.StatusPassed || r.count() != 1 {
			t.Fatalf("unexpected report=%+v calls=%d", rep, r.count())
		}
		if got := r.calls[0].AppendSystemPromptFile; got != want {
			t.Fatalf("AppendSystemPromptFile = %q, want %q", got, want)
		}
	})
}
