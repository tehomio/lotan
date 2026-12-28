package cli

import (
	"errors"
	"fmt"
	"io"
	"math"
	"syscall"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/worktrees"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	adoptSubcommand = "adopt"
	briefSubcommand = "brief"
)

// lifecycleMux is the slice of a multiplexer client the lifecycle commands use.
type lifecycleMux interface {
	Snapshot() (multiplexer.Snapshot, error)
	RequireInside() error
	WriteChars(string, string) error
	ClosePane(string, string) error
	HomePaneID() (string, error)
	PaneIDFromEnv(map[string]string) string
}

type lifecycleBeads interface {
	Release(string, string) error
	RemoveLabel(string, string) error
}

// The lifecycle seams live together in ONE block, even though release-only
// ones (newLifecycleBeads, removeWorktree, lifecycleOpenProcess) are now exercised
// from lifecycle_release_cmd.go: a test that swaps them reads this block to
// find out what is swappable, and splitting it by caller would hide half.
var (
	newLifecycleMux = func(cfg config.Config, flag, session string) (lifecycleMux, error) {
		return buildMultiplexer(cfg, flag, session, zellij.EnvironMap())
	}
	newLifecycleBeads                     = func(cwd string) lifecycleBeads { return beads.NewCLI(nil, cwd) }
	removeWorktree                        = func(cfg *config.Config, path string) bool { return worktrees.Remove(cfg, path, nil) }
	lifecycleClock                        = events.Utcnow
	lifecycleOpenProcess terminate.Opener = terminate.OpenPID
	// lifecyclePIDEnviron reads the initial environment of a pid; tests swap it.
	lifecyclePIDEnviron = terminate.ReadProcEnviron
)

// briefContext is what briefing a pane needs beyond the two strings the user
// typed: the resolved config, the session to steer, and the two streams.
// Built once in runBriefSubcommand, for the same reason as focusContext in
// admission_cmd.go — (runFlag, text, session) were three adjacent string
// parameters the compiler could not tell apart.
type briefContext struct {
	cfg         config.Config
	session     string
	multiplexer string
	stdout      io.Writer
	stderr      io.Writer
}

func runBriefSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	runFlag, text, code, ok := parseBriefFlags(argv, stdout, stderr)
	if !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	return briefContext{cfg: cfg, session: opts.session, multiplexer: opts.multiplexer, stdout: stdout, stderr: stderr}.execute(runFlag, text)
}

func parseBriefFlags(argv []string, stdout, stderr io.Writer) (string, string, int, bool) {
	var runFlag string
	fs := newSubcommandFlags(briefSubcommand)
	fs.StringVar(&runFlag, "run", "", "bead id")
	if code, ok := parseRootReported(fs, briefSubcommand, argv, briefUsage, briefParserUsage, stdout, stderr); !ok {
		return "", "", code, false
	}
	args := fs.Args()
	if len(args) == 0 {
		code := subparserError(stderr, briefSubcommand, briefParserUsage, "the following arguments are required: text")
		return "", "", code, false
	}
	if code, ok := refuseRootExtras(fs, 1, stderr); !ok {
		return "", "", code, false
	}
	return runFlag, args[0], exitOK, true
}

func (c briefContext) execute(runFlag, text string) int {
	runID, err := resolveExternalRun(runFlag)
	if err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	st := store.New(c.cfg, lifecycleClock)
	run, err := st.LoadRun(runID)
	if err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	if handled, code := c.tryBriefACP(st, runID, run, text); handled {
		return code
	}
	if code := c.validateRun(runID, run); code != exitOK {
		return code
	}
	session, err := sessionName(c.session, c.cfg)
	if err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	client, err := newLifecycleMux(c.cfg, c.multiplexer, session)
	if err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	if err := client.RequireInside(); err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	snapshot, err := client.Snapshot()
	if err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	shown := term.ScrubName(*run.PaneID)
	found, worker := workerPaneIn(c.cfg, snapshot, *run.PaneID)
	if !found {
		return lifecycleError(c.stderr, fmt.Sprintf("%s: pane %s is not in the bound session — refusing to type into it", runID, shown))
	}
	if !worker {
		return lifecycleError(c.stderr, fmt.Sprintf("%s: pane %s is not a worker pane — refusing to type into it", runID, shown))
	}
	if err := client.WriteChars(*run.PaneID, text); err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	if _, err := st.Record(runID, events.RunBriefed, map[string]any{"text": text, "fingerprint": ""}, events.ActorScheduler); err != nil {
		return lifecycleError(c.stderr, err.Error())
	}
	if _, err := fmt.Fprintf(c.stdout, "%s: briefed pane %s\n", runID, shown); err != nil {
		return exitUsage
	}
	return exitOK
}

// tryBriefACP delivers text via run-dir steering IPC when runID is an active,
// started, non-exited run with a live worker-acp.json marker matching the run's
// spawn token, bypassing multiplexer WriteChars entirely. Returns handled=false
// when the run is not an active live ACP worker so the caller falls back to
// validateRun and the multiplexer pane path.
func (c briefContext) tryBriefACP(st *store.Store, runID string, run model.RunState, text string) (bool, int) {
	if !run.Active() || !run.WorkerStarted || run.WorkerExited() {
		return false, exitOK
	}
	runDir := c.cfg.RunDir(runID)
	if !hasLiveACPWorker(runDir, run.SpawnToken) {
		return false, exitOK
	}
	msg, err := worker.WriteSteerFile(runDir, "brief", text)
	if err != nil {
		return true, lifecycleError(c.stderr, err.Error())
	}
	if _, err := st.Record(runID, events.RunBriefed, map[string]any{"text": text, "fingerprint": ""}, events.ActorScheduler); err != nil {
		return true, lifecycleError(c.stderr, err.Error())
	}
	if _, err := fmt.Fprintf(c.stdout, "%s: briefed ACP worker (steer %s)\n", runID, msg.ID); err != nil {
		return true, exitUsage
	}
	return true, exitOK
}

// hasLiveACPWorker reports whether runDir holds a valid worker-acp.json whose
// spawn token matches spawnToken (when non-empty) and whose recorded PID is
// alive in the caller's PID namespace.
func hasLiveACPWorker(runDir, spawnToken string) bool {
	marker, err := worker.ReadACPMarker(runDir)
	if err != nil {
		return false
	}
	if spawnToken != "" && marker.Spawn != spawnToken {
		return false
	}
	return pidAlive(marker.PID)
}

// pidAlive reports whether pid exists in the caller's pid namespace.
func pidAlive(pid int) bool {
	if pid <= 1 || pid > math.MaxInt32 {
		return false
	}
	proc, err := lifecycleOpenProcess(pid)
	if err != nil {
		return !errors.Is(err, syscall.ESRCH)
	}
	defer func() { _ = proc.Close() }()
	err = proc.Signal(0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// workerPaneIn finds paneID in snapshot and reports whether it is a worker pane: a worker candidate in
// a fleet's worker tab. found is false when the snapshot does not hold the pane at all.
func workerPaneIn(cfg config.Config, snapshot multiplexer.Snapshot, paneID string) (found, worker bool) {
	pane, found := snapshot.Pane(paneID)
	if !found {
		return false, false
	}
	return true, scheduler.IsWorkerPane(cfg, pane)
}

func (c briefContext) validateRun(runID string, run model.RunState) int {
	if run.PaneID == nil || *run.PaneID == "" {
		return lifecycleError(c.stderr, fmt.Sprintf("%s: has no live pane to brief", runID))
	}
	if !run.WorkerStarted {
		return lifecycleError(c.stderr, fmt.Sprintf("%s: pane %s has never journalled a worker event, so there is no evidence an agent is reading it — refusing to type into it", runID, term.ScrubName(*run.PaneID)))
	}
	return exitOK
}

// lifecycleRefuseResidue is the ONE place the lifecycle subcommands that
// declare NO positional — `adopt`, `release`, `archive` — decide what they
// must refuse: any token residue() reports, which includes a trailing bare
// "--" marker (see residue).
//
// CALL IT AFTER THE REQUIRED-FLAG CHECK, never before: a missing required
// flag is reported ahead of any extras, so `adopt --` names --pane.
// `release` and `archive` have no required flag and so call it straight after
// the parse.
//
// `brief` deliberately is NOT a caller. It HAS a positional (text), so
// that positional consumes a trailing marker; it calls
// refuseRootExtras(fs, 1) itself.
//
// It is refuseExtras with this binary's own wording ("<name> accepts no
// positional arguments", exit 2 via lifecycleError), and shares its convention: a false second result means the code is final.
func lifecycleRefuseResidue(fs *pflag.FlagSet, name string, stderr io.Writer) (int, bool) {
	if len(residue(fs, 0)) > 0 {
		return lifecycleError(stderr, name+" accepts no positional arguments"), false
	}
	return exitOK, true
}
func lifecycleError(stderr io.Writer, message string) int {
	if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, message); err != nil {
		return exitUsage
	}
	return exitError
}
func briefParserUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+" brief [-h] [--run RUN] text\n"); err != nil {
		return
	}
}
func briefUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` brief [-h] [--run RUN] text

positional arguments:
  text        one line; newlines are collapsed because Enter submits

options:
  -h, --help  show this help message and exit
  --run RUN
`); err != nil {
		return
	}
}
