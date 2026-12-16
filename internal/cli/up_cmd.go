package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/term"
)

// `lotan up` and `lotan down`: the supervisor pane and the drain daemons
// together. up ensures the singleton supervisor (unless --no-supervisor) and
// starts the target drains; down stops the target drains and the supervisor
// only with --supervisor or --all.

const (
	upSubcommand   = "up"
	downSubcommand = "down"

	upSchema   = "lotan.up/v1"
	downSchema = "lotan.down/v1"

	// supervisorActionSkipped is the supervisor action when up/down left it alone.
	supervisorActionSkipped = "skipped"
)

// upSupervisorDocument is the supervisor half of lotan.up/v1 and lotan.down/v1.
type upSupervisorDocument struct {
	Action       string   `json:"action"`
	SupervisorID string   `json:"supervisor_id"`
	MuxBackend   string   `json:"mux_backend"`
	TerminalID   string   `json:"terminal_id"`
	Error        string   `json:"error,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

// upDocument is lotan.up/v1 and lotan.down/v1.
type upDocument struct {
	Schema     string               `json:"schema"`
	Supervisor upSupervisorDocument `json:"supervisor"`
	Drains     []daemonEntry        `json:"drains"`
	Warnings   []string             `json:"warnings"`
}

// runUpSubcommand is `up [<targets...> | --all] [--no-supervisor] [--json]`.
func runUpSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var all, noSupervisor bool
	asJSON := opts.json
	fs := newSubcommandFlags(upSubcommand)
	fs.BoolVar(&all, "all", false, "start every registered repository with an active drain or autostart")
	fs.BoolVar(&noSupervisor, "no-supervisor", false, "leave the supervisor pane alone")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, upUsage, stdout, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), all); msg != "" {
		return refuseUsage(stderr, msg, upUsage)
	}
	if msg := daemonForwardConflict(opts); msg != "" {
		return refuseUsage(stderr, msg, upUsage)
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := upDocument{Schema: upSchema, Supervisor: upSupervisorDocument{Action: supervisorActionSkipped}}
	failed := false
	if !noSupervisor {
		doc.Supervisor, failed = upSupervisor(opts)
	}
	mgr := newServiceManager(home)
	targets, warnings, err := selectDaemonTargets(opts, fs.Args(), all, allBoot, mgr, true)
	if err != nil {
		return admissionError(stderr, err)
	}
	var drainsFailed bool
	doc.Drains, drainsFailed = controlDrains(newDrainControl(mgr), drainStartVerb, targets, false)
	doc.Warnings = nonNilStrings(warnings)
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(upText(doc)), asJSON)
	if failed || drainsFailed {
		return exitDaemonFailed
	}
	return exitOK
}

func upSupervisor(opts options) (upSupervisorDocument, bool) {
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return upSupervisorDocument{Action: "failed", Error: err.Error()}, true
	}
	res, err := supervisor.Start(context.Background(), o, supervisor.StartRequest{})
	if err != nil {
		return upSupervisorDocument{Action: "failed", Error: err.Error(), Warnings: res.Warnings}, true
	}
	return upSupervisorDocument{
		Action: res.Action, SupervisorID: res.SupervisorID, MuxBackend: res.MuxBackend, TerminalID: res.TerminalID,
		Warnings: res.Warnings,
	}, false
}

// runDownSubcommand is `down [<targets...> | --all] [--supervisor] [--force] [--json]`.
func runDownSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var all, stopSupervisor, force bool
	asJSON := opts.json
	fs := newSubcommandFlags(downSubcommand)
	fs.BoolVar(&all, "all", false, "stop every running drain daemon and the supervisor")
	fs.BoolVar(&stopSupervisor, "supervisor", false, "stop the supervisor pane too")
	fs.BoolVar(&force, "force", false, "SIGKILL a daemon that ignores SIGTERM")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, downUsage, stdout, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), all); msg != "" {
		return refuseUsage(stderr, msg, downUsage)
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	mgr := newServiceManager(home)
	targets, warnings, err := selectDaemonTargets(opts, fs.Args(), all, allRunning, mgr, false)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := upDocument{Schema: downSchema, Supervisor: upSupervisorDocument{Action: supervisorActionSkipped}}
	var failed bool
	doc.Drains, failed = controlDrains(newDrainControl(mgr), drainStopVerb, targets, force)
	doc.Warnings = nonNilStrings(warnings)
	if stopSupervisor || all {
		var supFailed bool
		doc.Supervisor, supFailed = downSupervisor(opts, all)
		failed = failed || supFailed
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(upText(doc)), asJSON)
	if failed {
		return exitDaemonFailed
	}
	return exitOK
}

func downSupervisor(opts options, all bool) (upSupervisorDocument, bool) {
	o, err := supervisorLifecycleOptions(opts)
	if err != nil {
		return upSupervisorDocument{Action: "failed", Error: err.Error()}, true
	}
	res, err := supervisor.Stop(context.Background(), o, supervisor.StopRequest{All: all})
	doc := upSupervisorDocument{Action: res.Action, Warnings: res.Warnings}
	ids := make([]string, 0, len(res.Stopped))
	for _, s := range res.Stopped {
		ids = append(ids, s.SupervisorID)
	}
	doc.SupervisorID = strings.Join(ids, ",")
	if len(res.Stopped) == 1 {
		doc.MuxBackend, doc.TerminalID = res.Stopped[0].MuxBackend, res.Stopped[0].TerminalID
	}
	if err != nil {
		doc.Action, doc.Error = "failed", err.Error()
		return doc, true
	}
	return doc, false
}

func upText(doc upDocument) string {
	var b strings.Builder
	s := doc.Supervisor
	for _, w := range s.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	switch {
	case s.Error != "":
		fmt.Fprintf(&b, "supervisor: failed: %s\n", s.Error)
	case s.Action == supervisorActionSkipped:
		b.WriteString("supervisor: skipped\n")
	default:
		fmt.Fprintf(&b, "supervisor %s: %s", s.SupervisorID, strings.ReplaceAll(s.Action, "_", " "))
		if s.TerminalID != "" {
			fmt.Fprintf(&b, " (%s %s)", s.MuxBackend, s.TerminalID)
		}
		b.WriteByte('\n')
	}
	b.WriteString(daemonEntriesText(doc.Drains, doc.Warnings))
	return b.String()
}

func upUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` up [-h] [--no-supervisor] [--json] [TARGET ... | --all]

Ensure the supervisor pane is running (one per host; skipped with
--no-supervisor) and start the drain daemon of each target: --repo or the
working directory's repository by default, or with --all every registered
repository with an active drain or autostart.
`); err != nil {
		return
	}
}

func downUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` down [-h] [--supervisor] [--force] [--json] [TARGET ... | --all]

Stop the drain daemon of each target (--repo or the working directory's
repository by default; --all: every running daemon). The supervisor pane is
stopped only with --supervisor or --all. Worker panes keep running.
`); err != nil {
		return
	}
}
