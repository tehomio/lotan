package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/subagent"
)

type cliFakeSubagentRunner struct {
	calls   [][]string
	results []subagent.CommandResult
}

func (f *cliFakeSubagentRunner) Run(_ context.Context, argv []string, _ string, _ time.Duration) subagent.CommandResult {
	f.calls = append(f.calls, append([]string(nil), argv...))
	if len(f.results) == 0 {
		return subagent.CommandResult{ReturnCode: 0, Stdout: `{"output":"cli ok"}`}
	}
	r := f.results[0]
	f.results = f.results[1:]
	return r
}

func installSubagentTestSeams(t *testing.T, r subagent.Runner, lp func(string) (string, error)) {
	t.Helper()
	oldRunner, oldLP, oldIn := subagentRunner, subagentLookPath, subagentMCPInput
	subagentRunner = r
	subagentLookPath = lp
	t.Cleanup(func() {
		subagentRunner = oldRunner
		subagentLookPath = oldLP
		subagentMCPInput = oldIn
	})
}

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
	})
}
