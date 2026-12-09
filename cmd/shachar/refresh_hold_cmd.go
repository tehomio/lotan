package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/refreshhold"
	"github.com/tehomio/lotan/internal/worker"
)

const refreshHoldSubcommand = "refresh-hold"

var refreshHoldWait = 60 * time.Second
var refreshHoldBeforeAppend = func() {}
var refreshHoldLock = refreshhold.Lock

func refreshHoldUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s refresh-hold [--run RUN] [--clear --run RUN --reason REASON]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN        the run to hold or release\n  --clear          release a hold\n  --reason REASON  required when clearing\n", config.Program)
}

func runRefreshHoldSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var run, reason string
	var clear bool
	fs := newSubcommandFlags(refreshHoldSubcommand)
	fs.StringVar(&run, "run", "", "")
	fs.StringVar(&reason, "reason", "", "")
	fs.BoolVar(&clear, "clear", false, "")
	var diagnostic bytes.Buffer
	if code, ok := parseNoPositional(fs, argv, refreshHoldUsage, stdout, &diagnostic); !ok {
		if diagnostic.Len() > 0 {
			_, _ = fmt.Fprintln(stderr, strings.SplitN(diagnostic.String(), "\n", 2)[0])
		}
		return code
	}
	if (!clear && fs.Changed("reason")) || (clear && (run == "" || strings.TrimSpace(reason) == "")) {
		_, _ = fmt.Fprintln(stderr, "refresh-hold: --clear requires --run and --reason; --reason requires --clear")
		return exitUsage
	}
	fail := func(err error) int { _, _ = fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); return exitError }
	pane := os.Getenv(worker.EnvRun)
	if pane != "" {
		if err := validateRunID(pane, externalRun); err != nil {
			return fail(err)
		}
	}
	if !clear {
		if pane == "" {
			if fs.Changed("run") {
				return fail(fmt.Errorf("SET requires a scheduler pane"))
			}
			return exitOK
		}
		if run == "" {
			run = pane
		}
		if err := validateRunID(run, externalRun); err != nil {
			return fail(err)
		}
		if run != pane {
			return fail(fmt.Errorf("run does not match pane"))
		}
	} else if err := validateRunID(run, externalRun); err != nil {
		return fail(err)
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return fail(err)
	}
	path := reportStoreFor(cfg).JournalPath(run)
	info, err := os.Stat(path)
	if err != nil {
		return fail(err)
	}
	if !info.Mode().IsRegular() {
		return fail(fmt.Errorf("journal is not a regular file"))
	}
	release, err := refreshHoldLock(cfg, run, refreshHoldWait)
	if err != nil {
		return fail(err)
	}
	defer release()
	info, err = os.Stat(path)
	if err != nil {
		return fail(err)
	}
	if !info.Mode().IsRegular() {
		return fail(fmt.Errorf("journal is not a regular file"))
	}
	state, err := reportRunFor(path, run)
	if err != nil {
		return fail(err)
	}
	if state.Finished() {
		return fail(fmt.Errorf("run is finished"))
	}
	if _, err = os.Stat(path); err != nil {
		return fail(err)
	}
	if state.RefreshHeld == !clear {
		if clear {
			_, _ = fmt.Fprintf(stdout, "%s: refresh hold cleared\n", run)
		}
		return exitOK
	}
	entry := journal.Entry{Run: run, Actor: events.ActorWorker, Event: events.RunRefreshHeld}
	if clear {
		entry.Actor = events.ActorHuman
		entry.Event = events.RunRefreshHoldReleased
		entry.Data = map[string]any{"reason": strings.TrimSpace(reason)}
	}
	refreshHoldBeforeAppend()
	if _, err = journal.AppendIfExists(path, entry, nil); err != nil {
		return fail(err)
	}
	if clear {
		_, _ = fmt.Fprintf(stdout, "%s: refresh hold cleared\n", run)
	}
	return exitOK
}
