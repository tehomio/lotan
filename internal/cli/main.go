// Package cli is the body of the lotan command-line binary: cmd/lotan is a
// thin main package that stamps the release version and calls Main.
//
// The binary is the zellij dispatch scheduler: it keeps a pool of agent
// panes working the bead backlog (docs/scheduler.md). Its conductor commands
// (tick, loop, serve, attach) reconcile panes in a live zellij session; worker
// commands run inside panes and append their events to the journal; the
// offline activation command (activate) writes the Pi persona settings from
// the tier ladder and needs no session.
//
// Argv is parsed by github.com/spf13/pflag (register entry in
// .agents/docs/decisions/shachar-go-dependencies.md). Global flags come BEFORE
// the subcommand (`shachar --json config`) because the root FlagSet is
// non-interspersed. The argv behaviours worth knowing are recorded beside
// usage() in argv.go.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Process exit codes.
//
// exitError IS 2, NOT 1. Configuration and usage failures exit 2, while a
// conductor command returns 1 when the last service in any domain fails to
// reconcile:
//
//	--config /nonexistent-zz.toml config   -> 2
//	badsubcommand                          -> 2
//	(no arguments)                         -> 2
//
// Exit statuses are part of shachar's own contract: a wrapper or CI script
// branching on them would break silently if they moved.
//
// The two names are kept apart despite sharing a value because they name
// different situations, and so that a change to one is visible on its own.
//
// A FAMILY OF SHACHAR REFUSALS SHARES ONE SHAPE: the binary reports a path
// problem and exits 2 like every other refusal rather than crashing or
// guessing. Each member documents its own situation:
//
//	homeDirError             — a "~name" home directory, which shachar refuses outright
//	fspath.ErrDanglingSymlink — a path through a symlink whose target is missing
//	filepath.EvalSymlinks errors — a symlink loop or unreadable component
//
// The list is deliberately not counted: a count written here goes stale the
// commit a member is added. Name the members or say nothing; do not count
// them.
const (
	exitOK         = 0
	exitTickFailed = 1
	// exitHubRefused is a server-backed supervisor action the hub refused or
	// could not serve; a malformed command is exitUsage.
	exitHubRefused = 1
	exitError      = 2
	exitUsage      = 2
)

// version is the build version. The release build stamps the thin main
// package (cmd/lotan) via -ldflags "-X main.version=<version>"
// (.config/mise/scripts/lotan-release.sh, run by
// .github/workflows/release.yml), and it hands it to Main. "dev" means an
// unstamped local build.
var version = "dev"

// Environment variables discoverRepo and discoverStateDir read (the worker
// wrapper exports them INTO a pane).
//
// They are named here rather than in internal/config because only this layer
// reads them: they override what the config layers resolve, they are not part
// of the configuration the layers produce. The config, worker-command and
// state-dir variables (LOTAN_CONFIG, LOTAN_WORKER_CMD, LOTAN_STATE_DIR)
// live in internal/config as config.ConfigPathEnv / config.WorkerCmdEnv /
// config.StateDirEnv.
const (
	repoEnv = "LOTAN_REPO"
)

// configSubcommand is the first subcommand this binary shipped. Named rather
// than spelled inline because the bare literal sat two lines from the
// `--config` FLAG's name, where the two read as the same string and are not.
//
// workerSubcommand is declared in worker_cmd.go, beside the subcommand it
// names, rather than here: this constant is kept for the flag-name collision
// it documents, not as a registry every subcommand's name must join.
const configSubcommand = "config"

// dispatch* are the conductor entry boundaries. Keeping them as narrow seams
// lets dispatch tests observe parsed global values without constructing zellij.
var (
	dispatchTickSubcommand    = runTickSubcommand
	dispatchLoopSubcommand    = runLoopSubcommand
	dispatchServeSubcommand   = runServeSubcommand
	dispatchAttachSubcommand  = runAttachSubcommand
	dispatchCompactSubcommand = runCompactSubcommand
)

// options is the parsed global flag set — everything that precedes the
// subcommand. It is a value type so runConfig can be driven from a test
// without a process.
type options struct {
	// repo is --repo: the repository root, empty for "discover it".
	repo string
	// config is --config: an extra config file layered above the usual ones,
	// empty for "none".
	config string
	// stateDir is --state-dir: an override for the scheduler state
	// directory, empty for "take whatever the config layers give".
	stateDir string
	// json is --json: machine-readable output. For `config` it changes
	// NOTHING (see runConfig); it is accepted because every other subcommand
	// this binary grows will read it.
	json bool
	// version is --version: print the build version and exit.
	version bool
	// session is --session: the zellij session conductor commands act on.
	session string
	// multiplexer is --multiplexer: auto, zellij, herdr, herdr-core, tmux or headless (flag help: auto|zellij|herdr|herdr-core|tmux|headless); empty defers to [multiplexer] backend.
	multiplexer string
}

// followInterval is how often a hub-following loop or supervisor runs a
// follow step; zero is update.FollowInterval. Only MainWith's
// WithFollowInterval sets it.
var followInterval time.Duration

// hubBackoffMin and hubBackoffMax cap the hub client's reconnect backoff;
// zero uses hubclient's defaults. Only MainWith's WithHubBackoff sets them.
var hubBackoffMin, hubBackoffMax time.Duration

// skipAssetReconcile skips user-asset reconciliation during hub-follow binary
// swaps and rollbacks. Only MainWith's WithSkipAssetReconcile sets it.
var skipAssetReconcile bool

// Option is a Go-only setting of MainWith for a test build of the CLI
// (internal/itest/seamlotan). cmd/lotan passes none, and no flag,
// environment variable or configuration key of the released binary reaches
// one.
type Option func()

// WithFollowInterval runs the hub follow's steps ([update] follow = "hub")
// every d instead of every update.FollowInterval.
func WithFollowInterval(d time.Duration) Option {
	return func() { followInterval = d }
}

// WithHubBackoff sets the hub client's reconnect backoff bounds instead of
// hubclient's defaults.
func WithHubBackoff(min, max time.Duration) Option {
	return func() { hubBackoffMin, hubBackoffMax = min, max }
}

// WithSkipAssetReconcile skips user-asset reconciliation during hub-follow
// binary swaps and rollbacks.
func WithSkipAssetReconcile() Option {
	return func() { skipAssetReconcile = true }
}

// MainWith is Main with the test build's options applied first.
func MainWith(v string, opts ...Option) int {
	for _, o := range opts {
		o()
	}
	return Main(v)
}

// Main runs the CLI on the process arguments with the build version v
// stamped into the calling main package, and returns the process exit code.
func Main(v string) int {
	if v != "" {
		version = v
	}
	return run(os.Args[1:], os.Stdout, os.Stderr)
}

// commandWriter remembers the first output failure so void render/usage
// callbacks cannot turn a broken pipe into a successful command. Once a
// stream fails, do not attempt to write the remainder of a partial document.
type commandWriter struct {
	mu *sync.Mutex
	io.Writer
	err error
}

func newCommandWriter(w io.Writer) *commandWriter {
	return &commandWriter{Writer: w, mu: &sync.Mutex{}}
}

func (w *commandWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.Writer.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}

func (w *commandWriter) failed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err != nil
}

// run is main's testable body: it parses argv, dispatches a subcommand, and
// returns the process exit code.
//
// STREAM DISCIPLINE. REQUESTED help is output and goes to STDOUT with status 0
// (`-h` and `config -h`); a usage ERROR and its usage text go to
// STDERR with status 2. The distinction is not cosmetic: this usage text is
// the whole of PR 1's documentation, and `shachar -h > usage.txt` has to
// produce the documentation rather than an empty file.
//
// TELEMETRY BRACKET. Once a subcommand handler is resolved (and only then:
// --version, help, a missing and an unknown subcommand never install anything)
// run installs the OpenTelemetry providers and the journal log bridge, runs the
// handler, and flushes through Providers.Shutdown on return. The offline
// `skill`, `persona`, `context`, `standards`, `bench` and `spec` commands are the exception: they run with no telemetry
// at all. A return is not the only way out: a reloading loop/serve replaces its image through
// reload.Restart's syscall.Exec, which skips every defer, so the same flush is
// also registered as reload's pre-exec hook (and cleared on return). The exit
// code is the handler's return value; it is never derived from Shutdown, and
// with no endpoint configured the whole bracket is a no-op.
func run(argv []string, stdout, stderr io.Writer) (code int) {
	out, diagnostic := newCommandWriter(stdout), newCommandWriter(stderr)
	// The caller may pass the same non-thread-safe writer for both streams.
	diagnostic.mu = out.mu
	stdout, stderr = out, diagnostic
	defer func() {
		// A command that could not deliver its output did not succeed. Keep
		// an existing failure code, including the command's own diagnostics.
		if code == exitOK && (out.failed() || diagnostic.failed()) {
			code = exitUsage
		}
	}()
	var opts options
	fs := newGlobalFlags(&opts)
	rootUsage := func(w io.Writer) { usage(w, fs) }
	if code, ok := parseSubcommand(fs, argv, rootUsage, stdout, stderr); !ok {
		return code
	}

	if opts.version {
		if _, err := fmt.Fprintf(stdout, "%s\n", version); err != nil {
			return exitUsage
		}
		return exitOK
	}

	if fs.NArg() == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: a subcommand is required\n", config.Program); err != nil {
			return exitUsage
		}
		usage(stderr, fs)
		return exitUsage
	}
	command, commandArgv := fs.Arg(0), fs.Args()[1:]
	// The hidden in-sandbox proxy bridge is dispatched before the registry (so
	// no usage lists it) and before telemetry (so it exports nothing).
	if command == sandbox.ProxyBridgeSubcommand {
		return runSandboxProxyBridgeSubcommand(commandArgv, stdout, stderr)
	}
	// The hidden supervisor-pane wrapper likewise: it must load and unlink the
	// caller's launch-env file before anything else runs.
	if command == supervisor.LaunchExecSubcommand {
		return runSupervisorExecSubcommand(commandArgv, stderr)
	}
	handler, ok := commandHandlers(opts, stdout, stderr)[command]
	if !ok {
		if _, err := fmt.Fprintf(stderr, "%s: unknown subcommand %q\n", config.Program, command); err != nil {
			return exitUsage
		}
		usage(stderr, fs)
		return exitUsage
	}
	if probeGuardRefuses(command, commandArgv) {
		if _, err := fmt.Fprintf(stderr, "%s: refusing mutating command %q inside a QA probe ($%s is set)\n", config.Program, command, envQAProbe); err != nil {
			return exitUsage
		}
		return exitError
	}
	// skill, persona, context, standards, bench and spec are offline
	// command families: they install no telemetry.
	if offlineCommands[command] {
		return handler(commandArgv)
	}
	// Install's error is ignored on purpose: Install has already written its
	// one stderr line and returned Disabled providers, and telemetry is never
	// fatal to a command.
	p, _ := telemetry.Install(context.Background(), telemetryOptions(command, opts))
	journalotel.Install(p)
	// The reload pre-exec hook only force-flushes: syscall.Exec skips the
	// deferred flushTelemetry, but an exec that fails leaves this process
	// (a long-lived loop) running on, so the hook must not tear telemetry
	// down. The deferred flushTelemetry stays the one teardown.
	setReloadPreExec(func() { forceFlushTelemetry(p) })
	defer flushTelemetry(p)
	defer setReloadPreExec(nil)
	return handler(commandArgv)
}

// telemetryOptions builds the Install options for command, applying the
// effective repository telemetry policy first: [telemetry] enabled = false
// disables export outright (no OTLP file is read, no socket opened), and the
// repository's private otlp.env, when it exists, replaces the user-global one.
// Only the telemetry policy is consulted, so an unrelated configuration error
// never blocks a command; but if the policy itself cannot be determined (an
// unsafe layer or otlp.env, or no resolvable repository) telemetry fails
// closed to disabled, silently (the command reports a configuration or
// repository error of its own), so a repository's opt-out can never be lost to
// an error.
func telemetryOptions(command string, opts options) telemetry.Options {
	// ServiceName stays empty on purpose: telemetry.Install then defaults
	// service.name to "lotan" unless OTEL_SERVICE_NAME is set.
	o := telemetry.Options{Mode: telemetryMode(command), Version: version, ServiceName: ""}
	policy, err := resolveTelemetryPolicy(opts)
	if err != nil {
		o.Disabled = true
		return o
	}
	o.Disabled = !policy.Enabled
	o.OTLPFileOverride = policy.RepoOTLPPath
	return o
}

// resolveTelemetryPolicy is config.ResolveTelemetryPolicy for the repository
// and --config the command line names.
func resolveTelemetryPolicy(opts options) (config.TelemetryPolicy, error) {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return config.TelemetryPolicy{}, err
	}
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return config.TelemetryPolicy{}, homeDirError("--config", opts.config)
		}
		explicit = expanded
	}
	return config.ResolveTelemetryPolicy(repoRoot, explicit)
}

// setReloadPreExec is reload.SetPreExec reached through a package var, so a
// test can capture the hook run registers and drive it as an exec would.
var setReloadPreExec = reload.SetPreExec

// telemetryMode returns LongLived for the long-running commands (loop, serve,
// attach) and ShortLived for every other subcommand, including
// tick and worker.
func telemetryMode(command string) telemetry.Mode {
	switch command {
	case loopSubcommand, serveSubcommand, attachSubcommand:
		return telemetry.LongLived
	}
	return telemetry.ShortLived
}

// forceFlushTelemetry exports whatever p has batched, leaving the providers
// and the journal mirror installed. Each flush is bounded by the mode
// budget; their errors are swallowed, as Shutdown's is in flushTelemetry.
// It collects twice: lotan.run.step.subagents series report 0 at their first
// collection and their total at the next (internal/sessiontrace/subagents.go),
// and the Final-fold aggregates export a zero baseline at their first successful
// export (internal/telemetry/zerobaseline.go) and their real value at the next; a
// reload exec never reaches the deferred Shutdown's second collection.
// The second collection flushes metrics only, and runs only when the first
// flush's metric export succeeded: a trace or log export failure does not
// skip it, while an unreachable endpoint (which fails the metric export too)
// still costs one budget, not two.
func forceFlushTelemetry(p *telemetry.Providers) {
	if _, metricErr := p.ForceFlushWithMetricResult(context.Background()); metricErr == nil {
		_ = p.ForceFlushMetrics(context.Background())
	}
}

// flushTelemetry stops the journal mirror, flushes and closes the providers,
// and resets the process globals so a later in-process run starts clean. The
// exit code is run's return value and is never derived from Shutdown's error;
// the export-failure line, if any, is the SDK error handler's (install.go).
func flushTelemetry(p *telemetry.Providers) {
	journalotel.Install(nil)                   // stop mirroring before the providers close
	_ = p.Shutdown(context.Background())       // bounded by the mode budget inside Shutdown
	telemetry.SetCurrent(telemetry.Disabled()) // no stale provider for a later in-process run
}

// Nightly trigger: no-op comment so main HEAD has a push pipeline for nightly-publish-shachar.
