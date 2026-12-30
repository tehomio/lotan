package subagent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/usage"
)

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestRunAuthoringOverlayAgentAndReadOnlyRoleEnforcement(t *testing.T) {
	_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)

	t.Run("author persona passes dangerously-skip-permissions and sandbox dir flags", func(t *testing.T) {
		runner := &fakeRunner{
			results: []CommandResult{{ReturnCode: 0, Stdout: `{"output":"implemented"}`}},
		}
		res, err := Run(context.Background(), Request{
			Persona:       "senior-engineer",
			Prompt:        "Implement feature",
			LoadOptions:   loadOpts,
			HomeDir:       homeDir,
			LotanHome:     lotanHome,
			AgyGeminiDir:  "/staged/gemini",
			AgyAppDataDir: "/staged/app-data",
			Runner:        runner,
			Now:           func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Schema != SchemaRunV1 || res.Backend != BackendAgyGemini || res.ResolvedFamily != FamilyGemini || res.CrossFamily || res.Degraded {
			t.Fatalf("unexpected result: %+v", res)
		}
		if res.Output != "implemented" {
			t.Fatalf("Output = %q, want implemented", res.Output)
		}
		calls := runner.Calls()
		if len(calls) != 1 {
			t.Fatalf("calls = %d, want 1", len(calls))
		}
		argv := calls[0].Argv
		for _, want := range []string{"--no-server", "--gemini-dir", "/staged/gemini", "--app-data-dir", "/staged/app-data", "--dangerously-skip-permissions", "--agent", "agy-senior-engineer", "--model", "gemini-4-neon-medium", "--effort", "medium", "--output-format", "json"} {
			if !slices.Contains(argv, want) {
				t.Errorf("argv %v missing %q", argv, want)
			}
		}
		if slices.Contains(argv, "Implement feature") {
			t.Errorf("agy prompt must be passed on stdin, not argv: %v", argv)
		}
		if calls[0].Stdin != "Implement feature" {
			t.Errorf("stdin = %q, want %q", calls[0].Stdin, "Implement feature")
		}
	})

	t.Run("overlay agent resolves to agy-ovl-<h8>-<name> when present", func(t *testing.T) {
		const repoKey = "acme/widget"
		h8 := adapters.AgyOverlayHash(repoKey)
		agentsDir := filepath.Join(homeDir, ".gemini", "config", "plugins", "lotan", "agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ovlAgent := "agy-ovl-" + h8 + "-senior-engineer"
		if err := os.WriteFile(filepath.Join(agentsDir, ovlAgent+".md"), []byte("---\nname: \""+ovlAgent+"\"\n---\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		runner := &fakeRunner{}
		if _, err := Run(context.Background(), Request{
			Persona:     "senior-engineer",
			Prompt:      "Build",
			LoadOptions: loadOpts,
			RepoKey:     repoKey,
			HomeDir:     homeDir,
			LotanHome:   lotanHome,
			Runner:      runner,
			Now:         func() time.Time { return now },
		}); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		argv := runner.Calls()[0].Argv
		idx := slices.Index(argv, "--agent")
		if idx < 0 || idx+1 >= len(argv) || argv[idx+1] != ovlAgent {
			t.Fatalf("--agent = %v, want %q", argv, ovlAgent)
		}
	})

	t.Run("review persona never gets dangerously-skip-permissions while qa-breaker does", func(t *testing.T) {
		runner := &fakeRunner{}
		if _, err := Run(context.Background(), Request{
			Persona:       "review-senior-engineer",
			Prompt:        "Review diff",
			NoCrossFamily: true,
			LoadOptions:   loadOpts,
			HomeDir:       homeDir,
			LotanHome:     lotanHome,
			Runner:        runner,
			Now:           func() time.Time { return now },
		}); err != nil {
			t.Fatalf("review Run error: %v", err)
		}
		if slices.Contains(runner.Calls()[0].Argv, "--dangerously-skip-permissions") {
			t.Fatalf("review-senior-engineer unexpectedly received --dangerously-skip-permissions: %v", runner.Calls()[0].Argv)
		}

		qaRunner := &fakeRunner{}
		if _, err := Run(context.Background(), Request{
			Persona:       "qa-breaker",
			Prompt:        "Probe",
			NoCrossFamily: true,
			LoadOptions:   loadOpts,
			HomeDir:       homeDir,
			LotanHome:     lotanHome,
			Runner:        qaRunner,
			Now:           func() time.Time { return now },
		}); err != nil {
			t.Fatalf("qa-breaker Run error: %v", err)
		}
		if !slices.Contains(qaRunner.Calls()[0].Argv, "--dangerously-skip-permissions") {
			t.Fatalf("qa-breaker missing --dangerously-skip-permissions: %v", qaRunner.Calls()[0].Argv)
		}
	})

	t.Run("unknown persona fails with ErrUsage without invoking any model", func(t *testing.T) {
		runner := &fakeRunner{}
		_, err := Run(context.Background(), Request{
			Persona:     "no-such-persona",
			Prompt:      "hi",
			LoadOptions: loadOpts,
			HomeDir:     homeDir,
			LotanHome:   lotanHome,
			Runner:      runner,
		})
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "no-such-persona") {
			t.Fatalf("err = %v, want ErrUsage naming no-such-persona", err)
		}
		if len(runner.Calls()) != 0 {
			t.Fatalf("runner invoked %d times for unknown persona", len(runner.Calls()))
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestRunCrossFamilyClaudeReviewOrderAndFailover(t *testing.T) {
	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	reset := now.Add(2 * time.Hour).UnixMilli()
	piFound := func(bin string) (string, error) { return "/usr/bin/" + bin, nil }
	piMissing := func(bin string) (string, error) { return "", errors.New("not found") }

	t.Run("default order [agy, pi] fails over from halted snapshot 3p-* to pi-anthropic with read-only tools", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		if err := usage.PublishAgy(lotanHome, usage.AgySample{
			SampledAtMs: now.UnixMilli(),
			Buckets: map[string]usage.AgyReading{
				"gemini-5h":     {Remaining: 0.80, ResetAtMs: reset},
				"gemini-weekly": {Remaining: 0.80, ResetAtMs: reset},
				"3p-5h":         {Remaining: 0.02, ResetAtMs: reset},
				"3p-weekly":     {Remaining: 0.80, ResetAtMs: reset},
			},
		}, now); err != nil {
			t.Fatalf("PublishAgy: %v", err)
		}

		runner := &fakeRunner{
			results: []CommandResult{{ReturnCode: 0, Stdout: "LGTM from pi"}},
		}
		res, err := Run(context.Background(), Request{
			Persona:      "review-senior-engineer",
			Prompt:       "Review diff",
			ParentFamily: FamilyGemini,
			LoadOptions:  loadOpts,
			HomeDir:      homeDir,
			LotanHome:    lotanHome,
			LookPath:     piFound,
			Runner:       runner,
			Now:          func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendPiAnthropic || res.ResolvedFamily != FamilyClaude || !res.CrossFamily || res.Degraded || res.ExitCode != 0 {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(res.Attempts) != 2 || !res.Attempts[0].Skipped || res.Attempts[0].Reason != reasonQuotaHalted || res.Attempts[1].Backend != BackendPiAnthropic {
			t.Fatalf("attempts = %+v, want [skipped quota-halted agy-3p, pi-anthropic]", res.Attempts)
		}
		calls := runner.Calls()
		if len(calls) != 1 || calls[0].Argv[0] != "pi" {
			t.Fatalf("calls = %+v, want single pi call", calls)
		}
		toolsIdx := slices.Index(calls[0].Argv, "--tools")
		if toolsIdx < 0 || toolsIdx+1 >= len(calls[0].Argv) {
			t.Fatalf("pi argv missing --tools: %v", calls[0].Argv)
		}
		for _, forbidden := range []string{"edit", "write", "bash"} {
			if slices.Contains(strings.Split(calls[0].Argv[toolsIdx+1], ","), forbidden) {
				t.Errorf("review-senior-engineer pi --tools %q must not include %q", calls[0].Argv[toolsIdx+1], forbidden)
			}
		}
	})

	t.Run("pi-first order [pi, agy] prefers pi-anthropic and fails over to agy-3p on 429", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		runner := &fakeRunner{
			results: []CommandResult{
				{ReturnCode: 1, Stderr: "HTTP 429 Too Many Requests"},
				{ReturnCode: 0, Stdout: `{"output":"LGTM from agy-3p"}`},
			},
		}
		res, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            "Review diff",
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"pi", "agy"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          piFound,
			Runner:            runner,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendAgy3P || res.ResolvedFamily != FamilyClaude || !res.CrossFamily || res.Degraded || res.Output != "LGTM from agy-3p" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(res.Attempts) != 2 || res.Attempts[0].Backend != BackendPiAnthropic || res.Attempts[0].Reason != reasonRateLimited || res.Attempts[1].Backend != BackendAgy3P {
			t.Fatalf("attempts = %+v", res.Attempts)
		}
	})

	t.Run("dual Claude exhaustion degrades to same-family agy-gemini with explicit metadata", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		runner := &fakeRunner{
			results: []CommandResult{
				{ReturnCode: 1, Stderr: "RESOURCE_EXHAUSTED"},
				{ReturnCode: 1, Stderr: "429 rate limit exceeded"},
				{ReturnCode: 0, Stdout: `{"output":"degraded review"}`},
			},
		}
		res, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            "Review diff",
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"agy", "pi"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          piFound,
			Runner:            runner,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendAgyGemini || res.ResolvedFamily != FamilyGemini || res.CrossFamily || !res.Degraded || res.Output != "degraded review" {
			t.Fatalf("unexpected degraded result: %+v", res)
		}
		if len(res.Attempts) != 3 {
			t.Fatalf("attempts = %+v, want 3", res.Attempts)
		}
	})

	t.Run("pure-agy order [agy] skips pi and degrades to agy-gemini when agy-3p returns 429", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		runner := &fakeRunner{
			results: []CommandResult{
				{ReturnCode: 1, Stderr: "HTTP 429"},
				{ReturnCode: 0, Stdout: `{"output":"gemini fallback"}`},
			},
		}
		res, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            "Review diff",
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"agy"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          piMissing,
			Runner:            runner,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendAgyGemini || !res.Degraded || res.CrossFamily || len(res.Attempts) != 2 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("order [agy, pi] with pi missing and agy-3p 429 degrades to agy-gemini with skipped pi attempt", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		runner := &fakeRunner{
			results: []CommandResult{
				{ReturnCode: 1, Stderr: "HTTP 429"},
				{ReturnCode: 0, Stdout: `{"output":"gemini fallback"}`},
			},
		}
		res, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            "Review diff",
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"agy", "pi"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          piMissing,
			Runner:            runner,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendAgyGemini || res.ResolvedFamily != FamilyGemini || res.CrossFamily || !res.Degraded || res.Output != "gemini fallback" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(res.Attempts) != 3 ||
			res.Attempts[0].Backend != BackendAgy3P || res.Attempts[0].Reason != reasonRateLimited ||
			res.Attempts[1].Backend != BackendPiAnthropic || !res.Attempts[1].Skipped || res.Attempts[1].Reason != reasonBinaryMissing ||
			res.Attempts[2].Backend != BackendAgyGemini || res.Attempts[2].ExitCode != 0 {
			t.Fatalf("attempts = %+v, want [agy-3p rate-limited, skipped pi-anthropic binary-unavailable, agy-gemini ok]", res.Attempts)
		}
		if len(runner.Calls()) != 2 {
			t.Fatalf("runner calls = %d, want 2", len(runner.Calls()))
		}
	})

	t.Run("all Pi anthropic accounts halted skips pi-anthropic with quota-halted", func(t *testing.T) {
		_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
		snap := usage.Snapshot{
			PublishedAt: now,
			FreshFor:    10 * time.Minute,
			Rotations: []usage.RotationObservation{
				{
					Provider: usage.Anthropic,
					Members: []usage.Observation{
						{
							Member: usage.MemberID{AccountID: "acct-1", PiProvider: "anthropic"},
							Status: usage.StatusFresh,
							Sample: &usage.Sample{
								ObservedAt: now,
								FiveHour:   usage.Window{Present: true, Utilization: 97.0, ResetsAt: now.Add(time.Hour)},
							},
						},
					},
				},
			},
		}
		if err := usage.WriteSnapshot(lotanHome, snap, now); err != nil {
			t.Fatalf("WriteSnapshot: %v", err)
		}

		runner := &fakeRunner{
			results: []CommandResult{{ReturnCode: 0, Stdout: `{"output":"from agy-3p"}`}},
		}
		res, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            "Review diff",
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"pi", "agy"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          piFound,
			Runner:            runner,
			Now:               func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Backend != BackendAgy3P || len(res.Attempts) != 2 || !res.Attempts[0].Skipped || res.Attempts[0].Reason != reasonQuotaHalted {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestExecRunnerTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := `sleep 30 & pid=$!; printf '%d\n' "$pid" > "$1.tmp" && mv "$1.tmp" "$1"; wait`
	res := (execRunner{}).Run(context.Background(), []string{"sh", "-c", script, "sh", pidFile}, "", dir, 250*time.Millisecond)
	if !res.TimedOut {
		t.Fatalf("TimedOut = false, want true; res=%+v", res)
	}
	if res.ReturnCode == 0 {
		t.Fatalf("ReturnCode = 0 on timeout, want non-zero")
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("parse grandchild pid %q: %v", string(raw), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("grandchild pid %d still alive after process-group kill (last kill(0) err=%v)", pid, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestRunFlagShapedPromptCannotInjectFlags(t *testing.T) {
	_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)

	t.Run("agy review passes flag-shaped prompt on stdin without putting it on argv", func(t *testing.T) {
		runner := &fakeRunner{}
		const hostile = "--dangerously-skip-permissions"
		if _, err := Run(context.Background(), Request{
			Persona:       "review-senior-engineer",
			Prompt:        hostile,
			NoCrossFamily: true,
			LoadOptions:   loadOpts,
			HomeDir:       homeDir,
			LotanHome:     lotanHome,
			Runner:        runner,
			Now:           func() time.Time { return now },
		}); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		call := runner.Calls()[0]
		if slices.Contains(call.Argv, hostile) {
			t.Fatalf("hostile prompt leaked into agy argv: %v", call.Argv)
		}
		if call.Stdin != hostile {
			t.Fatalf("agy stdin = %q, want %q", call.Stdin, hostile)
		}
	})

	t.Run("pi review separates flag-shaped prompt with -- end-of-options", func(t *testing.T) {
		runner := &fakeRunner{results: []CommandResult{{ReturnCode: 0, Stdout: "LGTM"}}}
		const hostile = "--tools=read,bash,edit,write"
		if _, err := Run(context.Background(), Request{
			Persona:           "review-senior-engineer",
			Prompt:            hostile,
			ParentFamily:      FamilyGemini,
			ClaudeReviewOrder: []string{"pi"},
			LoadOptions:       loadOpts,
			HomeDir:           homeDir,
			LotanHome:         lotanHome,
			LookPath:          func(bin string) (string, error) { return "/usr/bin/" + bin, nil },
			Runner:            runner,
			Now:               func() time.Time { return now },
		}); err != nil {
			t.Fatalf("Run error: %v", err)
		}
		argv := runner.Calls()[0].Argv
		sepIdx := slices.Index(argv, "--")
		if sepIdx < 0 || sepIdx+1 != len(argv)-1 || argv[sepIdx+1] != hostile {
			t.Fatalf("pi argv = %v, want trailing [-- %q]", argv, hostile)
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestExecRunnerNormalExitKillsBackgroundGrandchild(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := `sleep 30 >/dev/null 2>&1 & pid=$!; printf '%d\n' "$pid" > "$1.tmp" && mv "$1.tmp" "$1"; exit 0`
	res := (execRunner{}).Run(context.Background(), []string{"sh", "-c", script, "sh", pidFile}, "", dir, 5*time.Second)
	if res.TimedOut || res.ReturnCode != 0 {
		t.Fatalf("res = %+v, want normal exit 0", res)
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("parse grandchild pid %q: %v", string(raw), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("grandchild pid %d still alive after normal leader exit (last kill(0) err=%v)", pid, err)
		}
	}
}
