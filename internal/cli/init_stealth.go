// `shachar init --stealth`: the zero-commit onboarding.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/term"
)

const initStealthUsage = "install in zero-commit stealth mode: core assets under ~/.lotan/user-assets, the bd tracker, rendered adapters and Pi settings under ~/.lotan/repos/<key>/; writes nothing in the repository"

// initStealthRunner runs bd for the stealth tracker; nil means process.Default.
// A test seam.
var initStealthRunner process.Runner

// initStealthSandboxHost is the machine the sandbox probe decides against; the
// zero value means the real host. A test seam.
var initStealthSandboxHost sandbox.Host

type initStealthDocument struct {
	Mode               string          `json:"mode"`
	Root               string          `json:"root"`
	OK                 bool            `json:"ok"`
	CoreRoot           string          `json:"core_root"`
	RenderedRoot       string          `json:"rendered_root"`
	TrackerDir         string          `json:"tracker_dir"`
	Written            []string        `json:"written"`
	Refused            []updateRefusal `json:"refused"`
	Rendered           int             `json:"rendered"`
	Formulas           int             `json:"formulas"`
	Settings           string          `json:"settings"`
	TrackerInitialized bool            `json:"tracker_initialized"`
	ConfigWritten      bool            `json:"config_written"`
	Telemetry          initTelemetry   `json:"telemetry"`
	SandboxBackend     string          `json:"sandbox_backend,omitempty"`
	SandboxNetwork     string          `json:"sandbox_network,omitempty"`
	SandboxWarning     string          `json:"sandbox_warning,omitempty"`
}

// runInitStealth installs the discovered repository in stealth mode
// (install.InstallStealth). Without --yes it asks first, refusing when stdin is
// not a terminal.
func runInitStealth(yes bool, opts options, stdout, stderr io.Writer, fail func(error) int) int {
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return fail(err)
	}
	if err := initRefusePendingMigration(opts); err != nil {
		return fail(err)
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return fail(err)
	}
	// Onboarding into stealth never reads what the checkout commits: the
	// configuration is loaded as stealth before [repo] mode is written.
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return fail(homeDirError("--config", opts.config))
		}
		explicit = expanded
	}
	cfg, err := config.LoadStealth(root, explicit)
	if err != nil {
		return fail(err)
	}
	// The configured harness's adapters are rendered beside Pi's, so a stealth
	// Claude or Codex launch finds the .claude/.codex directories it mounts.
	h, err := harness.For(cfg.Worker.Harness)
	if err != nil {
		return fail(err)
	}
	roots := assetroots.Stealth(root, layout)
	if !yes {
		if code, ok := initStealthConfirm(roots, stderr); !ok {
			return code
		}
	}
	rep, err := install.InstallStealth(install.StealthOptions{Roots: roots, Runner: initStealthRunner, Harnesses: []string{string(h.Kind())}, SandboxHost: initStealthSandboxHost})
	if err != nil {
		return fail(err)
	}
	refused, body := renderReconcileReport(rep.Assets)
	doc := initStealthDocument{
		Mode: config.RepoModeStealth, Root: root, OK: rep.Assets.OK(),
		CoreRoot: roots.CoreRoot, RenderedRoot: roots.RenderedRoot, TrackerDir: roots.TrackerDir,
		Written: append([]string{}, rep.Assets.Written...), Refused: refused,
		Rendered: len(rep.Rendered), Formulas: len(rep.Formulas), Settings: rep.Settings,
		TrackerInitialized: rep.TrackerInitialized, ConfigWritten: rep.ConfigWritten,
		SandboxBackend: rep.SandboxBackend, SandboxNetwork: rep.SandboxNetwork, SandboxWarning: rep.SandboxWarning,
	}
	if doc.OK {
		doc.Telemetry = runInitTelemetry(opts)
	}
	lines := []string{
		"mode: stealth (" + term.ScrubName(root) + "; nothing written in the repository)",
		"core assets: " + term.ScrubName(roots.CoreRoot),
	}
	lines = append(lines, body...)
	if doc.OK {
		tracker := "tracker: " + term.ScrubName(roots.TrackerDir) + " (existing)"
		if rep.TrackerInitialized {
			tracker = "tracker: " + term.ScrubName(roots.TrackerDir) + " (initialized)"
		}
		lines = append(lines, tracker,
			fmt.Sprintf("rendered: %d adapter(s) and %s", len(rep.Rendered), term.ScrubName(rep.Settings)),
			fmt.Sprintf("formulas: %d", len(rep.Formulas)))
		if rep.ConfigWritten {
			lines = append(lines, "config: set [repo] mode = \"stealth\" and [tracker] shape = \"local\" in "+term.ScrubName(layout.LocalConfigPath))
		}
		var sandboxKeys []string
		if rep.SandboxBackend != "" {
			sandboxKeys = append(sandboxKeys, "backend = "+strconv.Quote(rep.SandboxBackend))
		}
		if rep.SandboxNetwork != "" {
			sandboxKeys = append(sandboxKeys, "network = "+strconv.Quote(rep.SandboxNetwork))
		}
		if len(sandboxKeys) > 0 {
			lines = append(lines, "sandbox: [worker.sandbox] "+strings.Join(sandboxKeys, ", "))
		}
		if rep.SandboxWarning != "" {
			lines = append(lines, "warning: "+rep.SandboxWarning)
		}
		lines = append(lines, doc.Telemetry.line())
	}
	lines = append(lines, reconcileSummary(rep.Assets))
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if !doc.OK {
		return exitDrift
	}
	return exitOK
}

// initStealthConfirm shows where a stealth install writes and reads one answer.
func initStealthConfirm(roots assetroots.Roots, stderr io.Writer) (int, bool) {
	if !initStdinIsTerminal() {
		// Diagnostics are best-effort; the outcome is the exit status.
		_, _ = fmt.Fprintf(stderr, "%s: %s: stdin is not a terminal; pass --yes to install without prompting (nothing written)\n", config.Program, initSubcommand)
		return exitUsage, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s --stealth will write nothing in %s and install into:\n", config.Program, initSubcommand, term.ScrubName(roots.RepoRoot))
	fmt.Fprintf(&b, "  core assets  %s\n  tracker      %s\n  rendered     %s\n  config       %s/config.toml\n",
		term.ScrubName(roots.CoreRoot), term.ScrubName(roots.TrackerDir), term.ScrubName(roots.RenderedRoot), term.ScrubName(roots.RepoHomeDir))
	b.WriteString("Proceed? [y/N] ")
	_, _ = io.WriteString(stderr, term.ScrubTerminalText(b.String()))
	line, err := bufio.NewReader(initStdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		_, _ = fmt.Fprintf(stderr, "%s: %s: cannot read the answer: %s; nothing written\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error()))
		return exitError, false
	}
	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		_, _ = fmt.Fprintf(stderr, "%s: %s: aborted; nothing written\n", config.Program, initSubcommand)
		return exitUsage, false
	}
	return 0, true
}
