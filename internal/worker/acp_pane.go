package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/sandbox"
)

const (
	agyGeminiDirFlag  = "--gemini-dir"
	agyAppDataDirFlag = "--app-data-dir"
)

// ACPLaunch is what an ACPSessionFactory starts: the full subprocess argv
// (limits prefix, sandbox wrapper, then the real `agy acp ...` command, with
// no model and no prompt), the environment the agent runs in (the same one
// a non-ACP agent gets), the model applied over session/set_model, the
// session/new mcpServers entries, and the session/new systemPrompt.append text.
type ACPLaunch struct {
	Argv               []string
	Env                []string
	Model              string
	MCPServers         []any
	SystemPromptAppend string
}

const (
	// acpSubagentMCPServerName matches internal/subagent's MCP server name.
	acpSubagentMCPServerName = "lotan-subagent"

	// acpDelegationSystemPromptAppend is appended to the agy ACP session's
	// system prompt on session/new so orchestrator and research seats delegate
	// step personas through the wired lotan-subagent MCP server (or `lotan
	// subagent run` via `run_command`), matching internal/adapters' agy tool
	// binding instructions.
	acpDelegationSystemPromptAppend = "Orchestrator and research seats delegate step personas via the `lotan_run_subagent` MCP tool (or `lotan subagent run` via `run_command`)."
)

// acpExecutable resolves the current lotan binary for the in-pane
// `lotan subagent mcp` stdio server. Overridden in tests when needed.
var acpExecutable = func() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return config.Program
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	return exe
}

// acpSubagentMCPServers returns the ACP session/new mcpServers list wiring the
// in-pane `lotan subagent mcp` stdio server. Uses the ACP McpServerStdio wire
// shape (name, command, args, env).
func acpSubagentMCPServers() []any {
	return []any{
		map[string]any{
			"name":    acpSubagentMCPServerName,
			"command": acpExecutable(),
			"args":    []string{"subagent", "mcp"},
			"env":     []any{},
		},
	}
}

// ACPSessionFactory builds one unstarted ACPSession for launch. The worker
// subcommand supplies the production factory; Run calls it once per
// RunACPWithRetry attempt.
type ACPSessionFactory func(ctx context.Context, launch ACPLaunch) (ACPSession, error)

// acp reports whether this pane drives its agent over ACP.
func (opts Options) acp() bool {
	return opts.Harness == config.WorkerHarnessAgy
}

// acpChildArgv is the argv Run wraps: for an ACP pane the real `agy acp`
// subprocess argv harness.ParseAgyACPWorkerArgv splits out of argv (with the
// model and initial prompt in the returned spec), otherwise argv itself.
func acpChildArgv(opts Options, argv []string) ([]string, harness.AgyACPLaunchSpec, error) {
	if !opts.acp() {
		return argv, harness.AgyACPLaunchSpec{}, nil
	}
	spec, err := harness.ParseAgyACPWorkerArgv(argv)
	if err != nil {
		return nil, harness.AgyACPLaunchSpec{}, err
	}
	return spec.SubprocessArgv, spec, nil
}

// appendAgySandboxDirFlags appends --gemini-dir and --app-data-dir to an agy
// acp launch argv when the sandbox WrapResult exports sandbox.AgyGeminiDirEnv
// or sandbox.AgyAppDataDirEnv and the flag is not already present on argv.
// Callers invoke this only for the agy ACP path so non-agy argvs are never
// mutated.
func appendAgySandboxDirFlags(argv []string, envOverrides map[string]string) []string {
	if len(envOverrides) == 0 {
		return argv
	}
	geminiDir := envOverrides[sandbox.AgyGeminiDirEnv]
	appDataDir := envOverrides[sandbox.AgyAppDataDirEnv]
	if geminiDir == "" && appDataDir == "" {
		return argv
	}
	out := slices.Clone(argv)
	if geminiDir != "" && !hasArgvFlag(out, agyGeminiDirFlag) {
		out = append(out, agyGeminiDirFlag, geminiDir)
	}
	if appDataDir != "" && !hasArgvFlag(out, agyAppDataDirFlag) {
		out = append(out, agyAppDataDirFlag, appDataDir)
	}
	return out
}

func hasArgvFlag(argv []string, flag string) bool {
	prefix := flag + "="
	for _, arg := range argv {
		if arg == flag || strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

// runACPPane drives one ACP agent through RunACPWithRetry and returns its
// exit code (-int(sig) when a terminating signal stopped it) and the error
// that ended it. The run
// directory is the journal's (empty for a oneshot), so worker-acp.json,
// worker-heartbeat.json, worker-stream.jsonl and steer-*.json live beside
// journal.jsonl, where the scheduler's steering and stall checks read them.
func runACPPane(
	opts Options, spec harness.AgyACPLaunchSpec, launch, env []string, out, diagnostics io.Writer,
	signals <-chan os.Signal,
) (int, error) {
	runDir := ""
	if opts.JournalFile != "" {
		runDir = filepath.Dir(filepath.Clean(opts.JournalFile))
	}
	if out == nil {
		out = os.Stdout
	}
	factory := func(ctx context.Context, _ int) (ACPSession, error) {
		if opts.NewACPSession == nil {
			return nil, errors.New("acp session factory is nil")
		}
		return opts.NewACPSession(ctx, ACPLaunch{
			Argv:               slices.Clone(launch),
			Env:                env,
			Model:              spec.Model,
			MCPServers:         acpSubagentMCPServers(),
			SystemPromptAppend: acpDelegationSystemPromptAppend,
		})
	}
	return RunACPWithRetry(context.Background(), factory, ACPRunOptions{
		RunDir:        runDir,
		SpawnToken:    opts.SpawnToken,
		Harness:       opts.Harness,
		Model:         spec.Model,
		InitialPrompt: spec.InitialPrompt,
		Output:        out,
		Diagnostics:   diagnostics,
		Signals:       signals,
		Retry:         opts.acpRetry,
	})
}

// runOneshot is Run for Options.Oneshot: one ACP session with no journal,
// no run directory (so no worker-acp.json, heartbeat or steering), no
// sandbox and no limits, matching the bare agent main-sync launched before
// it ran on agy. The environment is childEnv's minus the per-run keys a
// oneshot has no value for. It returns the session's exit code.
func runOneshot(opts Options) int {
	errw, childOut, _ := childStdio(opts)
	if !opts.acp() {
		_, _ = fmt.Fprintf(errw, "worker: --oneshot needs the %s harness, not %q\n", config.WorkerHarnessAgy, opts.Harness)
		return exitCouldNotStart
	}
	spec, err := harness.ParseAgyACPWorkerArgv(opts.Argv)
	if err != nil {
		_, _ = fmt.Fprintf(errw, "worker: could not start %s acp: %v\n", opts.Harness, err)
		return exitCouldNotStart
	}
	opts.JournalFile = ""
	env := withoutKeys(childEnv(opts), func(name string) bool {
		return name == EnvRun || name == EnvJournal || name == EnvUsageFile || name == EnvSpawn
	})
	term := installTerminating()
	defer term.release()
	code, _ := runACPPane(opts, spec, spec.SubprocessArgv, env, childOut, errw, term.notify)
	return code
}
