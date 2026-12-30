package cli

import (
	"context"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/subagent"
)

type cliFakeSubagentRunner struct {
	calls   [][]string
	stdins  []string
	results []subagent.CommandResult
}

func (f *cliFakeSubagentRunner) Run(_ context.Context, argv []string, stdin string, _ string, _ time.Duration) subagent.CommandResult {
	f.calls = append(f.calls, append([]string(nil), argv...))
	f.stdins = append(f.stdins, stdin)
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
