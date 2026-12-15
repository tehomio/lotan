package sandbox

import (
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// command is the operator-supplied backend: [worker.sandbox] command is an
// argv prefix placed in front of the agent argv. Placeholders {worktree},
// {run_dir} and {repo} are substituted in every element. Confinement is
// entirely the template's business — including the network posture, which this
// backend cannot enforce — so the template must exec its trailing argv.
type command struct {
	template []string
}

func newCommand(template []string, host Host) (Wrapper, error) {
	if len(template) == 0 || strings.TrimSpace(template[0]) == "" {
		return nil, errs.Configf("[worker.sandbox] backend \"command\" needs a non-empty command")
	}
	// A placeholder in the program name is resolved at Wrap time; only a
	// literal program can be checked now.
	if !strings.Contains(template[0], "{") {
		if _, err := host.LookPath(template[0]); err != nil {
			return nil, errs.Configf("[worker.sandbox] command %q is not on PATH; "+
				"refusing to run the agent unsandboxed", template[0])
		}
	}
	return command{template: append([]string(nil), template...)}, nil
}

func (command) Name() string { return BackendCommand }

func (c command) Wrap(argv []string, spec Spec) (WrapResult, error) {
	r := strings.NewReplacer("{worktree}", spec.WorktreeDir, "{run_dir}", spec.StateRunDir, "{repo}", spec.RepoDir)
	wrapped := make([]string, 0, len(c.template)+len(argv))
	for _, t := range c.template {
		wrapped = append(wrapped, r.Replace(t))
	}
	if wrapped[0] == "" {
		return failed(errs.Configf("[worker.sandbox] command program expanded to nothing"))
	}
	return WrapResult{Argv: append(wrapped, argv...), Cleanup: noop}, nil
}
