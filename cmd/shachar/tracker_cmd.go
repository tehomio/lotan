package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/tracker"
)

const trackerSubcommand = "tracker"

const trackerCommitVerb = "commit"

// trackerCommit is tracker.CommitConfigured behind the command's test seam.
var trackerCommit = func(runner process.Runner, req tracker.Request) tracker.Result {
	return tracker.CommitConfigured(runner, req)
}

// runTrackerSubcommand makes the tracker durable at a defined point. It is
// loop-independent by contract: it reads only the tracker identity of --repo
// (the committed .agents/scheduler.toml or, when that declares none, the
// repository's home-local config layer, through tracker.CommitConfigured) and
// no other config layer, scheduler state, election or TEVEL_SCHEDULER_RUN, so a
// manually invoked workflow commits identically.
// stdout carries exactly one JSON document on success and on not-durable;
// usage errors write nothing to stdout.
func runTrackerSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 || argv[0] != trackerCommitVerb {
		if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
			trackerUsage(stdout)
			return exitOK
		}
		if len(argv) == 0 {
			if _, err := fmt.Fprintf(stderr, "%s: tracker needs a verb (commit)\n", config.Program); err != nil {
				return exitUsage
			}
		} else {
			if _, err := fmt.Fprintf(stderr, "%s: unknown tracker verb %q (want commit)\n", config.Program, argv[0]); err != nil {
				return exitUsage
			}
		}
		trackerUsage(stderr)
		return exitUsage
	}
	req, code, ok := parseTrackerArgs(argv[1:], opts, stdout, stderr)
	if !ok {
		return code
	}
	return emitTrackerResult(trackerCommit(nil, req), stdout, stderr)
}

// parseTrackerArgs parses and validates the `tracker commit` flags. ok is
// false when the caller must return code (help or usage error, already written).
func parseTrackerArgs(args []string, opts options, stdout, stderr io.Writer) (req tracker.Request, code int, ok bool) {
	var point, message, bead, repo string
	fs := newSubcommandFlags(trackerSubcommand + " " + trackerCommitVerb)
	fs.StringVar(&point, "point", "", "commit point: claim, handoff or interval")
	fs.StringVar(&message, "message", "", "commit message")
	fs.StringVar(&bead, "bead", "", "bead id the commit concerns")
	fs.StringVar(&repo, "repo", opts.repo, "repository directory (default: the working directory)")
	if code, parsed := parseNoPositional(fs, args, trackerUsage, stdout, stderr); !parsed {
		return req, code, false
	}
	refuse := func(format string, args ...any) (tracker.Request, int, bool) {
		if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, fmt.Sprintf(format, args...)); err != nil {
			return req, exitUsage, false
		}
		trackerUsage(stderr)
		return req, exitUsage, false
	}
	if point == "" {
		return refuse("tracker commit requires --point")
	}
	p, err := tracker.ParsePoint(point)
	if err != nil {
		return refuse("%v", err)
	}
	if strings.TrimSpace(message) == "" {
		return refuse("tracker commit requires a non-empty --message")
	}
	if bead != "" && !beads.ValidID(bead) {
		return refuse("invalid --bead %q", bead)
	}
	return tracker.Request{Point: p, Message: message, Bead: bead, Repo: repo}, exitOK, true
}

// emitTrackerResult prints the one JSON document and maps durability to an exit code.
func emitTrackerResult(res tracker.Result, stdout, stderr io.Writer) int {
	if res.Attempts == nil {
		res.Attempts = []string{}
	}
	doc, err := json.Marshal(res)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", doc); err != nil {
		return exitUsage
	}
	if res.Durable {
		return exitOK
	}
	return exitError
}

func trackerUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s tracker commit --point {claim|handoff|interval} --message TEXT [--bead ID] [--repo DIR]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Make the tracker durable at a defined point; prints one JSON document."); err != nil {
		return
	}
}
