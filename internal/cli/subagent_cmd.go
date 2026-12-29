// The `subagent` subcommand: in-pane subagent broker (`subagent run`) and stdio
// JSON-RPC 2.0 MCP server (`subagent mcp`) with 4-layer tier resolution and
// cross-family Claude failover.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/subagent"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	subagentSubcommand = "subagent"
	subagentVerbRun    = "run"
	subagentVerbMCP    = "mcp"
	exitSubagentFailed = 1 // runtime or subprocess failure (exitError is 2 for config/usage)
)

// Test seams for subagent CLI tests; nil means production defaults.
var (
	subagentMCPInput io.Reader
	subagentRunner   subagent.Runner
	subagentLookPath func(string) (string, error)
)

func runSubagentSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: subagent: a verb is required (want %s or %s)\n", config.Program, subagentVerbRun, subagentVerbMCP)
		subagentUsage(stderr)
		return exitUsage
	}
	switch argv[0] {
	case "-h", "--help":
		out := newCommandWriter(stdout)
		subagentUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	case subagentVerbRun:
		return runSubagentRun(argv[1:], opts, stdout, stderr)
	case subagentVerbMCP:
		return runSubagentMCP(argv[1:], opts, stdout, stderr)
	default:
		if strings.HasPrefix(argv[0], "-") {
			flags := newSubcommandFlags(subagentSubcommand)
			if code, ok := parseNoPositional(flags, argv, subagentUsage, stdout, stderr); !ok {
				return code
			}
		}
		scrubbedPrintf(stderr, "%s: unknown subagent verb %q (want %s or %s)\n", config.Program, argv[0], subagentVerbRun, subagentVerbMCP)
		subagentUsage(stderr)
		return exitUsage
	}
}

func runSubagentRun(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	var persona, prompt, promptFile, cwd, family, parentFamily, timeoutRaw string
	var noCrossFamily bool

	flags := newSubcommandFlags(subagentSubcommand + " " + subagentVerbRun)
	flags.BoolVar(&asJSON, "json", opts.json, "print the lotan.subagent.run/v1 JSON document")
	flags.StringVar(&persona, "persona", "", "persona name to invoke (required)")
	flags.StringVar(&prompt, "prompt", "", "prompt text for the subagent")
	flags.StringVar(&promptFile, "prompt-file", "", "path to a file containing the prompt text")
	flags.StringVar(&cwd, "cwd", "", "working directory for the subagent process")
	flags.StringVar(&family, "family", subagent.FamilyAuto, "target model family: auto|gemini|claude")
	flags.StringVar(&parentFamily, "parent-family", "", "parent worker model family: gemini|claude")
	flags.BoolVar(&noCrossFamily, "no-cross-family", false, "disable automatic cross-family routing for review personas")
	flags.StringVar(&timeoutRaw, "timeout", "", "subprocess timeout duration (default: $LOTAN_SPAWN_BUDGET_SECONDS or 10m)")

	if code, ok := parseNoPositional(flags, argv, subagentRunUsage, stdout, stderr); !ok {
		return code
	}

	usageErr := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: "+format+"\n", append([]any{config.Program}, args...)...)
		subagentRunUsage(stderr)
		return exitUsage
	}

	if strings.TrimSpace(persona) == "" {
		return usageErr("subagent run: --persona is required")
	}
	hasPrompt := flags.Changed("prompt")
	hasPromptFile := flags.Changed("prompt-file")
	if hasPrompt && hasPromptFile {
		return usageErr("subagent run: --prompt and --prompt-file are mutually exclusive")
	}
	if !hasPrompt && !hasPromptFile {
		return usageErr("subagent run: one of --prompt or --prompt-file is required")
	}
	if hasPromptFile {
		data, err := os.ReadFile(promptFile)
		if err != nil {
			scrubbedPrintf(stderr, "%s: subagent run: read --prompt-file: %v\n", config.Program, err)
			return exitSubagentFailed
		}
		prompt = string(data)
	}

	var timeout time.Duration
	if flags.Changed("timeout") {
		d, err := time.ParseDuration(timeoutRaw)
		if err != nil || d <= 0 {
			return usageErr("subagent run: invalid --timeout %q (want positive duration, e.g. 2m)", timeoutRaw)
		}
		timeout = d
	}

	req, err := buildSubagentBaseRequest(opts)
	if err != nil {
		scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
		if errors.Is(err, subagent.ErrUsage) {
			return exitUsage
		}
		return exitSubagentFailed
	}
	req.Persona = persona
	req.Prompt = prompt
	req.Cwd = cwd
	req.Family = family
	req.ParentFamily = parentFamily
	req.NoCrossFamily = noCrossFamily
	req.Timeout = timeout

	res, err := subagent.Run(context.Background(), req)
	if err != nil {
		if errors.Is(err, subagent.ErrUsage) {
			scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
			return exitUsage
		}
		scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
		return exitSubagentFailed
	}

	if asJSON {
		emitTo(stdout, stderr, res, "", true)
	} else if res.Output != "" {
		out := stdout
		if res.ExitCode != 0 {
			out = stderr
		}
		_, _ = fmt.Fprintln(out, res.Output)
	}
	if res.ExitCode != 0 {
		return exitSubagentFailed
	}
	return exitOK
}

func runSubagentMCP(argv []string, opts options, stdout, stderr io.Writer) int {
	flags := newSubcommandFlags(subagentSubcommand + " " + subagentVerbMCP)
	if code, ok := parseNoPositional(flags, argv, subagentMCPUsage, stdout, stderr); !ok {
		return code
	}
	baseReq, err := buildSubagentBaseRequest(opts)
	if err != nil {
		scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
		if errors.Is(err, subagent.ErrUsage) {
			return exitUsage
		}
		return exitSubagentFailed
	}
	in := subagentMCPInput
	if in == nil {
		in = os.Stdin
	}
	if err := subagent.ServeMCP(context.Background(), in, stdout, baseReq, version); err != nil {
		scrubbedPrintf(stderr, "%s: subagent mcp: %v\n", config.Program, err)
		return exitSubagentFailed
	}
	return exitOK
}

func buildSubagentBaseRequest(opts options) (subagent.Request, error) {
	scopeOpts := opts
	if scopeOpts.repo == "" {
		lastGitFailure = nil
		if out, ok := runGit("rev-parse", "--show-toplevel"); ok && strings.TrimSpace(out) != "" {
			if top, err := fspath.ResolvePrefix(strings.TrimSuffix(out, "\n")); err == nil {
				scopeOpts.repo = top
			}
		}
	}
	rs, err := resolveDetectedScope(scopeOpts)
	if err != nil {
		return subagent.Request{}, fmt.Errorf("%w: %v", subagent.ErrUsage, err)
	}

	var loadOpts tiers.LoadOptions
	switch rs.scope {
	case scopeSource:
		loadOpts = tiers.LoadOptions{
			CoreRoot:    rs.layout.RepoRoot,
			GlobalDir:   rs.layout.UserLayerDir,
			RepoRoot:    rs.layout.RepoRoot,
			RepoHomeDir: rs.layout.RepoLayerDir,
		}
	case scopeConsumer:
		core := rs.layout.UserCoreRoot
		if env := os.Getenv(assetroots.EnvAssetsRoot); env != "" {
			core = env
		}
		loadOpts = tiers.LoadOptions{
			CoreRoot:    core,
			GlobalDir:   rs.layout.UserLayerDir,
			RepoRoot:    rs.layout.RepoRoot,
			RepoHomeDir: rs.layout.RepoLayerDir,
		}
	default:
		loadOpts = tiers.LoadOptions{
			CoreRoot:  rs.layout.UserCoreRoot,
			GlobalDir: rs.layout.UserLayerDir,
		}
	}

	repoKey := rs.layout.OwnerRepoKey
	if repoKey == "" {
		repoKey = rs.layout.RepoKey
	}

	reviewOrder := config.DefaultAntigravity().ClaudeReviewOrder
	staleAfter := time.Duration(config.DefaultUsage().StaleAfterSeconds * float64(time.Second))
	if rs.scope != scopeUser || opts.config != "" {
		load := config.LoadOptions{TolerateUnreadableHome: os.Getenv(assetroots.EnvAssetsRoot) != ""}
		cfg, _, cfgErr := resolveConfigWithLayout(scopeOpts, load)
		if cfgErr != nil {
			return subagent.Request{}, fmt.Errorf("%w: %v", subagent.ErrUsage, cfgErr)
		}
		if len(cfg.Antigravity.ClaudeReviewOrder) > 0 {
			reviewOrder = cfg.Antigravity.ClaudeReviewOrder
		}
		if cfg.Usage.StaleAfterSeconds > 0 {
			staleAfter = time.Duration(cfg.Usage.StaleAfterSeconds * float64(time.Second))
		}
	}

	homeDir, _ := os.UserHomeDir()
	lotanHome := ""
	if rs.layout.UsageSnapshotPath != "" {
		lotanHome = filepath.Dir(rs.layout.UsageSnapshotPath)
	}

	return subagent.Request{
		LoadOptions:       loadOpts,
		RepoKey:           repoKey,
		ClaudeReviewOrder: reviewOrder,
		StaleAfter:        staleAfter,
		HomeDir:           homeDir,
		LotanHome:         lotanHome,
		UsageFile:         strings.TrimSpace(os.Getenv(subagent.EnvUsageFile)),
		AgyGeminiDir:      strings.TrimSpace(os.Getenv(subagent.EnvAgyGeminiDir)),
		AgyAppDataDir:     strings.TrimSpace(os.Getenv(subagent.EnvAgyAppDataDir)),
		Runner:            subagentRunner,
		LookPath:          subagentLookPath,
	}, nil
}

func subagentUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--repo TARGET] [--json] subagent <run|mcp> [options]\n\n", config.Program); err != nil {
		return
	}
	_, _ = fmt.Fprint(w, `Run an in-pane subagent or serve the stdio MCP broker.

  run  run one persona subagent with 4-layer tier resolution and cross-family failover
  mcp  serve the stdio JSON-RPC 2.0 MCP server exposing lotan_run_subagent
`)
}

func subagentRunUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--repo TARGET] [--json] subagent run --persona NAME [--prompt TEXT | --prompt-file PATH] [--cwd DIR] [--family auto|gemini|claude] [--parent-family F] [--no-cross-family] [--timeout DUR] [--json]\n\n", config.Program); err != nil {
		return
	}
	_, _ = fmt.Fprint(w, `Run one persona subagent with 4-layer agy-tiers.toml/tiers.toml resolution,
read-only role enforcement, and configurable cross-family Claude failover.

Exit 0 succeeded, 1 runtime or subprocess failure, 2 usage or unknown persona.
`)
}

func subagentMCPUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--repo TARGET] subagent mcp\n\n", config.Program); err != nil {
		return
	}
	_, _ = fmt.Fprint(w, `Serve the stdio JSON-RPC 2.0 MCP server exposing lotan_run_subagent.
`)
}
