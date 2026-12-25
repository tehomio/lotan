package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainctl"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/service"
	"github.com/tehomio/lotan/internal/term"
)

// The detached drain daemon verbs of the drain family (start, stop, restart,
// logs) and the repository selection they share with `service`, `up` and
// `down`. The daemon itself is `lotan --repo <root> serve`, managed by
// internal/drainctl: an installed OS service when its manager answers, a
// detached setsid process otherwise.

const (
	drainStartVerb   = "start"
	drainStopVerb    = "stop"
	drainRestartVerb = "restart"
	drainLogsVerb    = "logs"

	// drainControlSchema versions the `drain start|stop|restart --json` document.
	drainControlSchema = "lotan.drain.control/v1"

	// exitDaemonFailed is a daemon verb that ran but whose daemon (or log)
	// could not be brought to the asked state. A refusal before anything ran
	// (a usage, configuration or target error) stays exit 2.
	exitDaemonFailed = 1

	defaultDrainLogLines = 100
)

// drainControl is what the daemon verbs drive: drainctl.Controller, or a fake
// in tests.
type drainControl interface {
	Start(t drainctl.Target) (drainctl.Result, error)
	Stop(t drainctl.Target, force bool) (drainctl.Result, error)
	Restart(t drainctl.Target, force bool) (drainctl.Result, error)
}

// newServiceManager builds the OS service manager for home. A package
// variable so tests drive a recording runner instead of systemctl/launchctl.
var newServiceManager = service.NewManager

// newDrainControl builds the controller the daemon verbs use, delegating to
// mgr for a repository whose unit is installed. A package variable so tests
// observe the targets without spawning a conductor.
var newDrainControl = func(mgr service.Manager) drainControl {
	return drainctl.Controller{Service: &mgr, HerdrRunner: herdrCoreRunner}
}

// daemonEntry is one repository's outcome in lotan.drain.control/v1 and the
// drains of lotan.up/v1 and lotan.down/v1.
type daemonEntry struct {
	RepoKey  string `json:"repo_key"`
	RepoRoot string `json:"repo_root"`
	Action   string `json:"action"`
	Runtime  string `json:"runtime"`
	PID      int    `json:"pid"`
	LogPath  string `json:"log_path"`
	Warning  string `json:"warning,omitempty"`
	Error    string `json:"error,omitempty"`
}

// drainControlDocument is the `drain start|stop|restart --json` document.
type drainControlDocument struct {
	Schema   string        `json:"schema"`
	Verb     string        `json:"verb"`
	Drains   []daemonEntry `json:"drains"`
	Warnings []string      `json:"warnings"`
}

// allSelection is which registered repositories --all names for a verb.
type allSelection int

const (
	// allBoot is the boot set: an active drain or autostart (start, restart, up, service install).
	allBoot allSelection = iota
	// allRunning is every registered repository whose drain daemon is running (stop, down).
	allRunning
	// allInstalled is every registered repository with an installed OS service (service uninstall).
	allInstalled
)

// daemonTargetConflict is the usage refusal for a target selection, "" when
// it is consistent: --repo and positional targets are exclusive, and --all
// takes neither. --all also refuses a state directory override, which would
// put every repository's daemon in one directory.
func daemonTargetConflict(opts options, positional []string, all bool) string {
	if msg := daemonSelectionConflict(opts, positional, all); msg != "" {
		return msg
	}
	if all && (opts.stateDir != "" || os.Getenv(config.StateDirEnv) != "") {
		return "--all cannot be combined with --state-dir or " + config.StateDirEnv + ": each repository keeps its own state directory"
	}
	return ""
}

// daemonSelectionConflict is daemonTargetConflict without the state-directory rule: the
// --repo, positional target and --all combinations that name conflicting repositories.
func daemonSelectionConflict(opts options, positional []string, all bool) string {
	switch {
	case opts.repo != "" && len(positional) > 0:
		return "pass the repository either as --repo or as a positional target, not both"
	case all && (opts.repo != "" || len(positional) > 0):
		return "--all selects the repositories itself; it takes no --repo or positional target"
	}
	return ""
}

// daemonForwardConflict refuses the global options a spawned daemon would not
// see: the daemon runs `lotan --repo <root> serve` with only --multiplexer and
// --session forwarded, so a --config or --state-dir flag here would make this
// command probe one state directory while the daemon used another.
func daemonForwardConflict(opts options) string {
	switch {
	case opts.config != "":
		return "--config is not forwarded to the drain daemon; set " + config.ConfigPathEnv + " instead"
	case opts.stateDir != "":
		return "--state-dir is not forwarded to the drain daemon; set " + config.StateDirEnv + " instead"
	}
	return ""
}

// refuseUsage writes a usage refusal (diagnostic, then usage) and returns exit 2.
func refuseUsage(stderr io.Writer, msg string, usage func(io.Writer)) int {
	scrubbedPrintf(stderr, "%s: %s\n", config.Program, msg)
	usage(stderr)
	return exitUsage
}

// selectDaemonTargets resolves the repositories a daemon verb acts on: every
// positional target (through the registry resolver), else --all's selection
// from ~/.lotan/repos.json, else --repo or the working directory's repository.
// create prepares each repository's default state directory (buildConfig);
// otherwise nothing is created. A repository --all cannot load is a warning,
// not a failure; a named target that cannot be resolved is an error.
func selectDaemonTargets(opts options, positional []string, all bool, sel allSelection, mgr service.Manager, create bool) ([]drainctl.Target, []string, error) {
	if !all {
		roots := positional
		if len(roots) == 0 {
			roots = []string{""}
		}
		targets := make([]drainctl.Target, 0, len(roots))
		for _, p := range roots {
			root := ""
			if p != "" {
				r, err := resolveRepoTarget(p, "target")
				if err != nil {
					return nil, nil, err
				}
				root = r
			}
			t, err := daemonTarget(opts, root, create)
			if err != nil {
				return nil, nil, err
			}
			targets = append(targets, t)
		}
		return targets, nil, nil
	}

	home, err := registryHome()
	if err != nil {
		return nil, nil, err
	}
	var entries []repos.Entry
	var warnings []string
	if sel == allBoot {
		entries, warnings, err = drainctl.SelectBootRepos(home)
	} else {
		entries, err = repos.List(home)
	}
	if err != nil {
		return nil, nil, err
	}
	var targets []drainctl.Target
	for _, e := range entries {
		if sel != allBoot {
			if fi, serr := os.Stat(e.Root); serr != nil || !fi.IsDir() {
				if sel == allInstalled && mgr.IsInstalled(e.Key) {
					// The unit outlives its checkout; uninstalling needs only the key.
					targets = append(targets, drainctl.Target{Key: e.Key, Root: e.Root})
				}
				continue
			}
		}
		t, err := daemonTarget(opts, e.Root, create && sel == allBoot)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipping %s: %v", e.Root, err))
			continue
		}
		switch sel {
		case allRunning:
			if !daemonRunning(t, mgr) {
				continue
			}
		case allInstalled:
			if !mgr.IsInstalled(t.Key) {
				continue
			}
		}
		targets = append(targets, t)
	}
	return targets, warnings, nil
}

// daemonTarget is the drainctl target for root ("" keeps --repo or the
// working directory), with the global --multiplexer and --session forwarded.
func daemonTarget(opts options, root string, create bool) (drainctl.Target, error) {
	o := opts
	if root != "" {
		o.repo = root
	}
	var cfg config.Config
	var err error
	if create {
		cfg, err = buildConductConfig(o)
	} else {
		cfg, err = resolveConfig(o)
	}
	if err != nil {
		return drainctl.Target{}, err
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return drainctl.Target{}, err
	}
	return drainctl.Target{
		Key: layout.RepoKey, Root: cfg.RepoRoot, StateDir: cfg.StateDir,
		Multiplexer: opts.multiplexer, Session: opts.session,
	}, nil
}

// daemonRunning reports whether t's conductor holds loop.lock, or its OS
// service is active (a unit between restarts holds no lock yet).
func daemonRunning(t drainctl.Target, mgr service.Manager) bool {
	if p, err := election.Probe(t.StateDir); err == nil && p.Running {
		return true
	}
	return mgr.IsInstalled(t.Key) && mgr.Status(t.Key).Active
}

// controlDrains runs verb on every target and reports each outcome; failed
// is true when any target errored.
func controlDrains(ctl drainControl, verb string, targets []drainctl.Target, force bool) (entries []daemonEntry, failed bool) {
	entries = []daemonEntry{}
	for _, t := range targets {
		var res drainctl.Result
		var err error
		switch verb {
		case drainStartVerb:
			res, err = ctl.Start(t)
		case drainStopVerb:
			res, err = ctl.Stop(t, force)
		default:
			res, err = ctl.Restart(t, force)
		}
		e := daemonEntry{
			RepoKey: t.Key, RepoRoot: t.Root, Action: res.Action, Runtime: res.Runtime,
			PID: res.PID, LogPath: t.LogPath(), Warning: res.Warning,
		}
		if res.LogPath != "" {
			e.LogPath = res.LogPath
		}
		if err != nil {
			e.Action, e.Error, failed = "failed", err.Error(), true
		}
		entries = append(entries, e)
	}
	return entries, failed
}

// daemonEntriesText renders daemon outcomes one line each.
func daemonEntriesText(entries []daemonEntry, warnings []string) string {
	var b strings.Builder
	for _, w := range warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	if len(entries) == 0 {
		b.WriteString("drains: no repository selected\n")
	}
	for _, e := range entries {
		if e.Error != "" {
			fmt.Fprintf(&b, "drain %s: failed: %s\n", e.RepoRoot, e.Error)
			continue
		}
		detail := e.Runtime
		if e.PID > 0 {
			detail += fmt.Sprintf(", pid %d", e.PID)
		}
		fmt.Fprintf(&b, "drain %s: %s (%s); log %s\n", e.RepoRoot, strings.ReplaceAll(e.Action, "_", " "), detail, e.LogPath)
		if e.Warning != "" {
			fmt.Fprintf(&b, "  warning: %s\n", e.Warning)
		}
	}
	return b.String()
}

// runDrainDaemon is `drain start|stop|restart [<target> | --all]`.
func runDrainDaemon(verb string, argv []string, opts options, stdout, stderr io.Writer) int {
	var all, force bool
	asJSON := opts.json
	fs := newSubcommandFlags(drainSubcommand + " " + verb)
	fs.BoolVar(&all, "all", false, "every registered repository the verb applies to")
	if verb != drainStartVerb {
		fs.BoolVar(&force, "force", false, "SIGKILL a daemon that ignores SIGTERM")
	}
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	usage := func(w io.Writer) { drainDaemonUsage(w, verb) }
	if code, ok := parseSubcommand(fs, argv, usage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 1, usage, stderr); !ok {
		return code
	}
	positional := fs.Args()
	if msg := daemonTargetConflict(opts, positional, all); msg != "" {
		return refuseUsage(stderr, msg, usage)
	}
	if verb != drainStopVerb {
		if msg := daemonForwardConflict(opts); msg != "" {
			return refuseUsage(stderr, msg, usage)
		}
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	mgr := newServiceManager(home)
	sel := allBoot
	if verb != drainStartVerb {
		sel = allRunning
	}
	targets, warnings, err := selectDaemonTargets(opts, positional, all, sel, mgr, verb != drainStopVerb)
	if err != nil {
		return admissionError(stderr, err)
	}
	entries, failed := controlDrains(newDrainControl(mgr), verb, targets, force)
	doc := drainControlDocument{Schema: drainControlSchema, Verb: verb, Drains: entries, Warnings: nonNilStrings(warnings)}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(daemonEntriesText(entries, warnings)), asJSON)
	if failed {
		return exitDaemonFailed
	}
	return exitOK
}

// runDrainLogs is `drain logs [<target>] [--lines N] [-f|--follow]`.
func runDrainLogs(argv []string, opts options, stdout, stderr io.Writer) int {
	var lines int
	var follow bool
	fs := newSubcommandFlags(drainSubcommand + " " + drainLogsVerb)
	fs.IntVar(&lines, "lines", defaultDrainLogLines, "how many trailing lines to print")
	fs.BoolVarP(&follow, "follow", "f", false, "keep printing appended lines until interrupted")
	usage := func(w io.Writer) { drainDaemonUsage(w, drainLogsVerb) }
	if code, ok := parseSubcommand(fs, argv, usage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 1, usage, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), false); msg != "" {
		return refuseUsage(stderr, msg, usage)
	}
	if lines < 0 {
		return refuseUsage(stderr, "--lines must not be negative", usage)
	}
	targets, _, err := selectDaemonTargets(opts, fs.Args(), false, allBoot, service.Manager{}, false)
	if err != nil {
		return admissionError(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := drainctl.TailLogs(ctx, stdout, targets[0].LogPath(), lines, follow); err != nil {
		scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
		return exitDaemonFailed
	}
	return exitOK
}

func drainDaemonUsage(w io.Writer, verb string) {
	var line string
	switch verb {
	case drainStartVerb:
		line = "drain start [-h] [--json] [target | --all]"
	case drainStopVerb:
		line = "drain stop [-h] [--force] [--json] [target | --all]"
	case drainRestartVerb:
		line = "drain restart [-h] [--force] [--json] [target | --all]"
	default:
		line = "drain logs [-h] [--lines N] [-f|--follow] [target]"
	}
	if _, err := fmt.Fprintf(w, "usage: %s %s\n", config.Program, line); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, `
target is a path or a registered repository (alias, owner/repo or unique
basename; see `+config.Program+` repo list); default: --repo, else the working
directory's repository. start --all covers registered repositories with an
active drain or autostart; stop/restart --all every running daemon.
`); err != nil {
		return
	}
}
