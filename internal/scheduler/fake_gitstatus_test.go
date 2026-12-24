package scheduler

import (
	"slices"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// fakeGitStatusExecRunner runs every `git ... status` call for real (so a
// test proves the exact flags the probe passes against real git output) and
// hands every other call to the scripted RecordingRunner.
type fakeGitStatusExecRunner struct {
	*process.RecordingRunner
}

func (r fakeGitStatusExecRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 0 && argv[0] == worktrees.GitBin && slices.Contains(argv, "status") {
		return process.Default.Run(argv, opts)
	}
	return r.RecordingRunner.Run(argv, opts)
}
