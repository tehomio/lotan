package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/subagent"
	usagepkg "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/worker"
)

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestSubagentCLIRunAndMCP(t *testing.T) {
	isolateEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	t.Run("subagent run --json emits lotan.subagent.run/v1 and exits 0", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: `{"output":"review passed"}`}},
		}
		installSubagentTestSeams(t, fake, func(bin string) (string, error) { return "/usr/bin/" + bin, nil })

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Schema != subagent.SchemaRunV1 || doc.Backend != subagent.BackendAgy3P || !doc.CrossFamily || doc.Degraded || doc.Output != "review passed" {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("unknown persona exits 2 without invoking any model", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, nil)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "no-such-persona",
			"--prompt", "hi",
		}, &out, &errb)
		if code != exitUsage {
			t.Fatalf("exit = %d, want 2; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "no-such-persona") {
			t.Fatalf("stderr = %q, want mention of no-such-persona", errb.String())
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner called %d times for unknown persona", len(fake.calls))
		}
	})

	t.Run("invalid flags exit 2", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, nil)

		cases := [][]string{
			{"--repo", repoRoot, "subagent"},
			{"--repo", repoRoot, "subagent", "bogus"},
			{"--repo", repoRoot, "subagent", "run", "--prompt", "hi"},
			{"--repo", repoRoot, "subagent", "run", "--persona", "senior-engineer"},
			{"--repo", repoRoot, "subagent", "run", "--persona", "senior-engineer", "--prompt", "a", "--prompt-file", "b"},
			{"--repo", repoRoot, "subagent", "run", "--persona", "senior-engineer", "--prompt", "a", "--timeout", "bad"},
		}
		for _, argv := range cases {
			var out, errb bytes.Buffer
			if code := run(argv, &out, &errb); code != exitUsage {
				t.Errorf("run(%v) = %d, want 2; stderr=%q", argv, code, errb.String())
			}
		}
	})

	t.Run("subagent mcp serves tools/list over stdio", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, nil)
		subagentMCPInput = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")

		var out, errb bytes.Buffer
		code := run([]string{"--repo", repoRoot, "subagent", "mcp"}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0; stderr=%q", code, errb.String())
		}
		if !strings.Contains(out.String(), subagent.MCPToolName) {
			t.Fatalf("stdout = %q, want %s", out.String(), subagent.MCPToolName)
		}
	})

	t.Run("LOTAN_QA_PROBE refuses subagent fail-closed", func(t *testing.T) {
		t.Setenv(envQAProbe, "1")
		var out, errb bytes.Buffer
		code := run([]string{"--repo", repoRoot, "subagent", "run", "--persona", "senior-engineer", "--prompt", "hi"}, &out, &errb)
		if code != exitError || !strings.Contains(errb.String(), envQAProbe) {
			t.Fatalf("probe guard exit=%d stderr=%q, want exit 1 naming %s", code, errb.String(), envQAProbe)
		}
	})

	t.Run("non-failover failure exits 1 without failover and reports exit_code 1 in --json", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 1, Stderr: "boom"}},
		}
		installSubagentTestSeams(t, fake, func(bin string) (string, error) { return "/usr/bin/" + bin, nil })

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != 1 {
			t.Fatalf("exit = %d, want 1; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if len(fake.calls) != 1 {
			t.Fatalf("runner calls = %d, want 1 (no failover)", len(fake.calls))
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Schema != subagent.SchemaRunV1 || doc.ExitCode != 1 || doc.Backend != subagent.BackendAgy3P || doc.Degraded {
			t.Fatalf("doc = %+v, want schema=%s exit_code=1 backend=%s degraded=false", doc, subagent.SchemaRunV1, subagent.BackendAgy3P)
		}
	})

	t.Run("prompt-file reads prompt text from disk", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: `{"output":"from file"}`}},
		}
		installSubagentTestSeams(t, fake, nil)
		pf := filepath.Join(t.TempDir(), "prompt.txt")
		if err := os.WriteFile(pf, []byte("Prompt from file"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		code := run([]string{"--repo", repoRoot, "subagent", "run", "--persona", "senior-engineer", "--prompt-file", pf}, &out, &errb)
		if code != exitOK || strings.TrimSpace(out.String()) != "from file" {
			t.Fatalf("exit=%d out=%q err=%q", code, out.String(), errb.String())
		}
		if len(fake.stdins) != 1 || fake.stdins[0] != "Prompt from file" {
			t.Fatalf("stdins = %v, want single call with stdin %q", fake.stdins, "Prompt from file")
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestSubagentCLIConfigAndCwdValidationExits2(t *testing.T) {
	isolateEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	t.Run("invalid claude_review_order in config exits 2", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, nil)
		lotanDir := filepath.Join(home, ".lotan")
		if err := os.MkdirAll(lotanDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(lotanDir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[antigravity]\nclaude_review_order = [\"bogus\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(cfgPath) })

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--prompt", "Review diff",
		}, &out, &errb)
		if code != 2 {
			t.Fatalf("exit = %d, want 2; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "claude_review_order") {
			t.Fatalf("stderr = %q, want mention of claude_review_order", errb.String())
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner invoked %d times on invalid config", len(fake.calls))
		}
	})

	t.Run("nonexistent --cwd exits 2 without invoking any model", func(t *testing.T) {
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, nil)

		badCwd := filepath.Join(t.TempDir(), "does-not-exist")
		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "senior-engineer",
			"--prompt", "hi",
			"--cwd", badCwd,
		}, &out, &errb)
		if code != 2 {
			t.Fatalf("exit = %d, want 2; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "invalid cwd") || !strings.Contains(errb.String(), badCwd) {
			t.Fatalf("stderr = %q, want mention of invalid cwd %q", errb.String(), badCwd)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner invoked %d times for nonexistent cwd", len(fake.calls))
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestSubagentCLISandboxedHiddenConfig(t *testing.T) {
	isolateEnvironment(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	repoRoot, err = filepath.EvalSymlinks(repoRoot)
	if err != nil {
		t.Fatalf("eval symlinks repo root: %v", err)
	}

	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		t.Fatalf("resolve layout: %v", err)
	}
	lotanDir := filepath.Join(home, ".lotan")
	overlayDir := filepath.Join(lotanDir, "overlay")
	if err := os.MkdirAll(overlayDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(layout.LocalConfigPath), 0o700); err != nil {
		t.Fatal(err)
	}
	hostCfg := "[antigravity]\nclaude_review_order = [\"pi\", \"agy\"]\n\n[usage]\nstale_after_seconds = 60\n\n[worker.env]\nAPI_TOKEN = \"s3cret\"\n"
	if err := os.WriteFile(layout.LocalConfigPath, []byte(hostCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	captured := stubRunWorker(t, 0)
	stateDir := filepath.Join(t.TempDir(), "state")
	workerArgv := []string{"--repo", repoRoot, "--state-dir", stateDir, "worker", "--run", "lotan-sub1", "--", "echo", "hi"}
	var wOut, wErr bytes.Buffer
	if code := run(workerArgv, &wOut, &wErr); code != exitOK {
		t.Fatalf("worker run(%v) = %d\nstderr: %s", workerArgv, code, wErr.String())
	}
	wantEnv := `{"claude_review_order":["pi","agy"],"stale_after_seconds":60}`
	if got := captured.ExtraEnv[subagent.EnvSubagentConfig]; got != wantEnv {
		t.Fatalf("ExtraEnv[%s] = %q, want %q", subagent.EnvSubagentConfig, got, wantEnv)
	}
	if strings.Contains(captured.ExtraEnv[subagent.EnvSubagentConfig], "s3cret") {
		t.Fatalf("%s leaked worker.env secret", subagent.EnvSubagentConfig)
	}
	paneEnv := worker.Env(nil, captured.RunID, captured.StateDir, captured.JournalFile, captured.Repo, captured.SpawnToken, captured.ExtraEnv)
	enterPane := func(t *testing.T) {
		t.Helper()
		for _, entry := range paneEnv {
			key, value, _ := strings.Cut(entry, "=")
			t.Setenv(key, value)
		}
	}
	piFound := func(bin string) (string, error) { return "/usr/bin/" + bin, nil }

	t.Run("bwrap hides ~/.lotan and honours host claude_review_order", func(t *testing.T) {
		hidden := filepath.Join(home, "hidden-lotan")
		if err := os.Rename(lotanDir, hidden); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Rename(hidden, lotanDir) })

		enterPane(t)
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: "pi review passed"}},
		}
		installSubagentTestSeams(t, fake, piFound)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Backend != subagent.BackendPiAnthropic || !doc.CrossFamily || doc.Degraded || doc.Output != "pi review passed" {
			t.Fatalf("doc = %+v, want pi-anthropic first from host claude_review_order", doc)
		}
	})

	t.Run("bwrap hides ~/.lotan and honours host stale_after_seconds", func(t *testing.T) {
		hidden := filepath.Join(home, "hidden-lotan")
		if err := os.Rename(lotanDir, hidden); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = os.RemoveAll(lotanDir)
			_ = os.Rename(hidden, lotanDir)
		})

		// Simulate bwrap's empty ~/.lotan tmpfs with only usage.json exposed (no config.toml).
		// Sampled 200s ago with healthy 3p-5h (0.80 remaining): stale (fail-closed ->
		// quota-halted) under host stale_after_seconds=60, fresh under default 900s.
		if err := os.MkdirAll(lotanDir, 0o700); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		sampledAt := now.Add(-200 * time.Second)
		reset := now.Add(2 * time.Hour).UnixMilli()
		if err := usagepkg.PublishAgy(lotanDir, usagepkg.AgySample{
			SampledAtMs: sampledAt.UnixMilli(),
			Buckets: map[string]usagepkg.AgyReading{
				"gemini-5h":     {Remaining: 0.80, ResetAtMs: reset},
				"gemini-weekly": {Remaining: 0.80, ResetAtMs: reset},
				"3p-5h":         {Remaining: 0.80, ResetAtMs: reset},
				"3p-weekly":     {Remaining: 0.80, ResetAtMs: reset},
			},
		}, sampledAt); err != nil {
			t.Fatalf("PublishAgy: %v", err)
		}

		enterPane(t)
		t.Setenv(subagent.EnvSubagentConfig, subagent.ConfigEnvValue([]string{"agy", "pi"}, 60))
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: "pi failover on stale agy"}},
		}
		installSubagentTestSeams(t, fake, piFound)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Backend != subagent.BackendPiAnthropic || len(doc.Attempts) != 2 || !doc.Attempts[0].Skipped || doc.Attempts[0].Reason != "quota-halted" {
			t.Fatalf("doc = %+v, want agy-3p skipped as quota-halted (stale under host stale_after_seconds=60) then pi-anthropic", doc)
		}
	})

	t.Run("seatbelt denies ~/.lotan in source scope and honours host config", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-0 directory")
		}
		if err := os.Chmod(lotanDir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lotanDir, 0o700) })

		enterPane(t)
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: "seatbelt pi review"}},
		}
		installSubagentTestSeams(t, fake, piFound)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Backend != subagent.BackendPiAnthropic || doc.Output != "seatbelt pi review" {
			t.Fatalf("doc = %+v, want pi-anthropic under denied ~/.lotan", doc)
		}
	})

	t.Run("seatbelt denies ~/.lotan config in source scope without LOTAN_SUBAGENT_CONFIG tolerates unreadable home", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-0 file")
		}
		if err := os.Chmod(layout.LocalConfigPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(layout.LocalConfigPath, 0o600) })

		enterPane(t)
		t.Setenv(subagent.EnvSubagentConfig, "")
		fake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 0, Stdout: `{"output":"agy fallback ok"}`}},
		}
		installSubagentTestSeams(t, fake, piFound)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
			"--json",
		}, &out, &errb)
		if code != exitOK {
			t.Fatalf("exit = %d, want 0 (unreadable home tolerated in source worker sandbox); stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		var doc subagent.Result
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatalf("decode JSON %q: %v", out.String(), err)
		}
		if doc.Backend != subagent.BackendAgy3P || doc.Output != "agy fallback ok" {
			t.Fatalf("doc = %+v, want default agy-3p when LOTAN_SUBAGENT_CONFIG is unset", doc)
		}
	})

	t.Run("malformed LOTAN_SUBAGENT_CONFIG exits 2 without invoking runner", func(t *testing.T) {
		enterPane(t)
		t.Setenv(subagent.EnvSubagentConfig, `{"claude_review_order":["bogus"],"stale_after_seconds":900}`)
		fake := &cliFakeSubagentRunner{}
		installSubagentTestSeams(t, fake, piFound)

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "review-senior-engineer",
			"--parent-family", "gemini",
			"--prompt", "Review diff",
		}, &out, &errb)
		if code != exitUsage {
			t.Fatalf("exit = %d, want 2; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), subagent.EnvSubagentConfig) {
			t.Fatalf("stderr = %q, want mention of %s", errb.String(), subagent.EnvSubagentConfig)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner invoked %d times on malformed %s", len(fake.calls), subagent.EnvSubagentConfig)
		}
	})
}
