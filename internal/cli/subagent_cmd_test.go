package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/subagent"
)

// @spec-ref: openspec/specs/lotan/cli/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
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

		// Subprocess timeout (exit_code 124) also maps to process exit 1.
		timeoutFake := &cliFakeSubagentRunner{
			results: []subagent.CommandResult{{ReturnCode: 124, TimedOut: true, Stderr: "context deadline exceeded"}},
		}
		installSubagentTestSeams(t, timeoutFake, nil)
		out.Reset()
		errb.Reset()
		code = run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "senior-engineer",
			"--prompt", "Timed out",
			"--json",
		}, &out, &errb)
		if code != 1 {
			t.Fatalf("timeout exit = %d, want 1; stdout=%q stderr=%q", code, out.String(), errb.String())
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

// @spec-ref: openspec/specs/lotan/cli/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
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

		var out, errb bytes.Buffer
		code := run([]string{
			"--repo", repoRoot,
			"subagent", "run",
			"--persona", "senior-engineer",
			"--prompt", "hi",
			"--cwd", filepath.Join(t.TempDir(), "does-not-exist"),
		}, &out, &errb)
		if code != 2 {
			t.Fatalf("exit = %d, want 2; stdout=%q stderr=%q", code, out.String(), errb.String())
		}
		if len(fake.calls) != 0 {
			t.Fatalf("runner invoked %d times for nonexistent cwd", len(fake.calls))
		}
	})
}
