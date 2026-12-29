package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
)

// newGlobalFlags declares the global flags.
//
// The set is non-interspersed: the global options end at the subcommand token
// and everything after it goes to the subcommand's own parser, so `shachar
// config --json` is refused while `shachar --json config` is not.
// --session names the zellij session an invocation acts on.
func newGlobalFlags(opts *options) *pflag.FlagSet {
	fs := pflag.NewFlagSet(config.Program, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	fs.SetInterspersed(false)
	fs.StringVar(&opts.repo, "repo", "", "repository: a path, or a registered alias, owner/repo or unique basename (default: git toplevel of the cwd)")
	fs.StringVar(&opts.config, "config", "", "extra config file, layered on top of the usual ones")
	fs.StringVar(&opts.stateDir, "state-dir", "", "override the scheduler state directory")
	fs.BoolVar(&opts.json, "json", false, "machine-readable output")
	fs.BoolVar(&opts.version, "version", false, "print the build version and exit")
	fs.StringVar(&opts.session, "session", "", "zellij session to act on")
	fs.StringVar(&opts.multiplexer, "multiplexer", "", "auto|zellij|herdr|herdr-core|tmux|headless — which terminal multiplexer to drive (headless needs none); default [multiplexer] backend, then auto-detection")
	return fs
}

// usage writes the global usage text — this binary's entire documentation for
// PR 1 — to w. The caller picks w: stdout when help was ASKED for, stderr
// when it accompanies a diagnostic.
//
// ARGV BEHAVIOURS WORTH KNOWING are recorded here rather than hand-rolled
// around. argv is parsed by github.com/spf13/pflag (tevel-m9zu6.141), and
// where pflag's answer is acceptable it is declared, not worked around. This
// is a record, not a contract: a change to shachar's argv does not have to add
// a bullet here. What is pinned is pinned by the test a bullet names.
//
//   - SINGLE-DASH LONG SPELLINGS and PREFIX ABBREVIATIONS are refused:
//     `-repo R config`, `--rep R config` and `worker --ru x -h` exit 2 on
//     stderr.
//   - SHORT HELP CLUSTERS are help: `-hh`, `config -hh`, `config -hfoo` print
//     help on stdout and exit 0, and so does `-h` after a positional
//     (`config extra -h`). `--help=x` is help too.
//   - THE UNDECLARED-OPTION DIAGNOSTIC is "unrecognized arguments: --x" on
//     every command, exit 2 on stderr. Only the FIRST undeclared option is
//     named, because pflag stops there, and it is named alone wherever it
//     stands: `archive extra -x` and `report extra -x` name "-x"
//     (TestUndeclaredOptionAfterPositionalIsNamedAlone in
//     lifecycle_cmd_test.go, and the report-family grid in
//     report_cmd_part2_test.go). That is the token the operator has to fix,
//     and no command runs on an argv carrying an undeclared option. For the
//     same reason a later -h is never reached: `status --nope -h` exits 2
//     naming --nope.
//   - THE MARKER IS RESIDUE IN ITS PLACE on every command without a
//     positional: `config -- extra` names "-- extra" and `done --run r extra
//     --` names "extra --"; a trailing bare `--` on tick, loop, serve, attach
//     and compact is refused by the marker itself. `-- config` runs config.
//   - REQUIRED OPTIONS DECIDE ON PRESENCE (tevel-nx03s): `report --phase ""`
//     journals an empty phase and `adopt --pane ""` gets past the required
//     check.
//   - BOOLEANS TAKE `=value`: `--json=true config` prints config, and
//     `tick --verbose=true -h` is help. pflag accepts `--bool=value` by
//     design.
//   - AN OPTION-LOOKING VALUE IS A VALUE (BLESSED, NOT OPEN; tevel-eeyhe): a
//     value option takes the next token whatever it looks like, on every
//     subcommand, so a later help wins (`report --phase -h --help` is help/0)
//     and without one the command runs with the token as its value:
//     `report --phase ok --run --` journals to a run named "--", `answer
//     --answer -- --run x` takes "--" as the answer, `focus epic --note
//     --clear` journals a focus with note "--clear" and `focus epic --allow
//     --clear` allows a bead named "--clear" (TestFocusRejectsOptionLikeMissingValues
//     in admission_cmd_part2_test.go pins that parse; with no focus set it
//     exits 2 with "no focus is set"). `adopt --pane -h` takes "-h" as the
//     pane. The values these options carry are mostly free text (--reason,
//     --note, --detail, --question, --answer), where a leading dash is
//     ordinary prose; refusing it would mean a hand-rolled, per-flag pre-scan
//     over pflag. And nothing taken this way escapes anything: an id-valued
//     option still passes its own validation (--run goes through
//     validateRunID, which refuses a path escape), so a run named "--" is an
//     inert journal of its own and an allowance for a bead named "--clear"
//     matches no bead.
//   - A NUMERIC OPTION'S BAD VALUE keeps pflag's text: `loop --max-ticks x` is
//     `invalid argument "x" for "--max-ticks" flag: ...` (likewise
//     `--interval`, `pr --number`, `worker --reserve-extra`), exit 2.
//   - `adopt` HAS NO -h PRESCAN: `adopt --nope -h` and `adopt --pane p --nope
//     -h` exit 2 naming --nope, as on every other command; `adopt -h --nope`
//     is help/0.
//   - `--version` prints this build's version and exits 0 (see the `version`
//     var). It is listed because it is as argv-observable as the rest, via
//     this function's output.
//   - `questions` SCRUBS terminal control sequences out of the question text
//     it renders (term.ScrubTerminalText). Question text is journal-backed
//     and operator-supplied, so it reaches a terminal from an untrusted
//     writer; `status` scrubs the same strings, and two commands rendering
//     one Question.Text to one terminal under two rules would be a defect.
//     This is the same kind of safe-direction refusal as validateRunID's
//     run-id refusals.
//   - LAYOUT: root help's options section is laid out by pflag's FlagUsages.
//     The help text itself is each subcommand's usage function in this
//     package; TestRequestedHelpGoesToStdout (main_part2_test.go) and
//     TestRootHelpAndUsagesNameShachar (program_name_test.go) pin its stream
//     and program name.
func usage(w io.Writer, fs *pflag.FlagSet) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] <subcommand>\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w,
		"The zellij dispatch scheduler: it keeps a pool of agent panes working the bead\n"+
			"backlog. `loop` is the entrypoint; `tick` reconciles once, `status` reads the board.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "subcommands:\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  config      print the resolved configuration as JSON\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  worker      internal: run an agent inside a worker pane\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  vault       probe Vault secrets inside a hub-leased worker run\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  tick        reconcile the pane fleet once\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  loop        reconcile the pane fleet repeatedly\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  serve       serve the fleet\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  attach      attach to the fleet\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  compact     reset the home pane\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  tracker     commit the tracker at a defined point (claim|handoff|interval)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  report      record a progress phase from inside a pane\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  pr          announce the pull request this run opened\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  done        record that a run completed\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  blocked     record or clear a run block\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  exhausted   record or clear exhausted verification\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  status      show the scheduler board without changing it\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  adherence   print a run's orchestration adherence score\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  baseline    build and compare the workflow performance baseline\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  devops      record, check and report CI/test velocity and SLOs (devops record|check|status|report)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  questions   list unanswered scheduler questions\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  ask         request human input\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  answer      answer a pending question\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  adopt       attach a run to an existing pane\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  brief       send an instruction to a run pane\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  release     abandon a run and hand its bead back\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  worktrees   list worktrees with their sweep verdicts; --apply reaps now\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  disk        report disk space, hold state and reclaimable bytes; disk gc [--apply] reclaims now\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  archive     archive a run journal\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  molecule    manage molecule-owned beads\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  drain       manage the drain list and the detached drain daemon (drain add|remove|list|status|allow|start|stop|restart|logs|deploy-auth)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  repo        the repository registry --repo targets resolve against (repo list|register|unregister|alias|autostart)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  service     install, remove and inspect the per-repository OS service for the drain daemon (service install|uninstall|status)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  up          ensure the supervisor pane and start drain daemons\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  down        stop drain daemons (and the supervisor with --supervisor or --all)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  pause       stop admitting new work while runs in flight drain\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  fallback    inspect or toggle the google-ai-ultra -> agy fallback latch (status|on|off|clear)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  tiers       resolve a persona's tier binding from the layered ladder, offline (tiers resolve [--agy] <persona>)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  subagent    run an in-pane persona subagent or stdio MCP broker (subagent run|mcp)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  init        install the agent assets and formulas this binary carries\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  activate    write the Pi persona settings for a profile from the tier ladder\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  verify      check the installed agent assets against this binary\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  doctor      check local environment health (Vault token shape, worker sandbox posture)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  skill       lint, audit, test and eval skill packages; print the skill standards (skill lint|standards|audit|test|eval)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  persona     lint, audit, test and eval personas; print the persona standards (persona lint|standards|audit|test|eval)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  context     lint, audit, test and eval agent context; print the context standards (context lint|standards|audit|test|eval)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  standards   report research-source freshness and verify standards citations (standards status|check)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  supervisor  managed supervisor pane, runtime, heartbeat and plugin settings (supervisor start|stop|status|run|attach|approve|reject|answer|heartbeat|plugins|alerts|renovate|closeout|deploy|defects|devops|security|self-release|vault|host-hygiene)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  security    security findings, CVE and secret-leak triage, and credential rotation (security status|list|show|record|audit|rotate)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  bench       scaffold, validate, plan, run, report, compare and snapshot agentic benchmarks (bench init|validate|plan|run|report|compare|snapshot)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  spec        check bidirectional spec-to-test traceability (spec check [--diff-base REF] [--all] [--require-every-spec])\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  import      import external tracker tickets as beads (import github|external)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  defect      inspect, ingest and retro escaped defects; resume a paused defect flow (defect list|show|ingest|retro|resume)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  rollback    inspect and drive host and hub rollbacks (rollback status|list|apply|clear-hold)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  update      swap in a newer release and reconcile the installed agent assets\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options come BEFORE the subcommand, e.g. `%s --json config`.\n\n",
		config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n"); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, fs.FlagUsages()); err != nil {
		return
	}
}

// priorityCeilingFlag is the value of focus --max-priority N: the drain's
// priority ceiling. It accepts a decimal integer 0..4 only, mirroring attach
// --max-priority (the range is fleets.RequireMaxPriority's), and has no pN/PN
// form: "p2", "P2", "2.0", a word, an out-of-range number and an empty value
// are all refused, and a refused value leaves the flag unchanged. String is ""
// while the flag is unset, so an absent flag is distinguishable from 0.
type priorityCeilingFlag struct {
	value int
	set   bool
}

func (f *priorityCeilingFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.Itoa(f.value)
}

func (f *priorityCeilingFlag) Type() string { return "int" }

func (f *priorityCeilingFlag) Set(raw string) error {
	value, err := strconv.Atoi(raw)
	if err != nil || fleets.RequireMaxPriority(value) != nil {
		return fmt.Errorf("must be an integer %d-%d, got %q",
			fleets.MinPriorityLevel, fleets.MaxPriorityLevel, raw)
	}
	f.value, f.set = value, true
	return nil
}

// newSubcommandFlags returns an empty FlagSet for one subcommand. It prints
// nothing itself (the caller owns every stream) and stays interspersed:
// options may follow positionals.
func newSubcommandFlags(name string) *pflag.FlagSet {
	fs := pflag.NewFlagSet(config.Program+" "+name, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parseSubcommand parses argv into fs and reports whether the caller should
// carry on. Requested help (-h, --help, and the short clusters -hh and -hfoo)
// prints usage to stdout and exits 0; any other parse error prints a
// "shachar: <diagnostic>" line and usage to stderr and exits 2. A false second result means the returned
// code is final.
func parseSubcommand(fs *pflag.FlagSet, argv []string, usage func(io.Writer), stdout, stderr io.Writer) (int, bool) {
	err := fs.Parse(argv)
	if err == nil {
		return exitOK, true
	}
	if errors.Is(err, pflag.ErrHelp) {
		out := newCommandWriter(stdout)
		usage(out)
		if out.failed() {
			return exitUsage, false
		}
		return exitOK, false
	}
	if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, usageDiagnostic(err)); err != nil {
		return exitUsage, false
	}
	usage(stderr)
	return exitUsage, false
}

// usageDiagnostic words a pflag parse error. An undeclared option is "unrecognized arguments: --x" (a short
// cluster keeps its single dash), and an option missing its value is
// "argument --x: expected one argument". Only the first undeclared option is
// named. Any other error keeps pflag's text.
func usageDiagnostic(err error) string {
	var notExist *pflag.NotExistError
	var missing *pflag.ValueRequiredError
	switch {
	case errors.As(err, &notExist):
		if s := notExist.GetSpecifiedShortnames(); s != "" {
			return "unrecognized arguments: -" + s
		}
		return "unrecognized arguments: --" + notExist.GetSpecifiedName()
	case errors.As(err, &missing):
		return "argument --" + missing.GetSpecifiedName() + ": expected one argument"
	default:
		return err.Error()
	}
}

// residue returns the tokens a command must refuse as "unrecognized
// arguments" after a successful parse. positionals is how many positional
// arguments the command declares.
//
// The `--` marker is removed only when a POSITIONAL consumes it. A command with no positional therefore reports the marker back
// (`config --` is "unrecognized arguments: --", `config -- extra` is
// "-- extra", `done extra --` is "extra --"), while a value option that took
// `--` as its value leaves no marker behind, which here is ArgsLenAtDash
// staying -1. With positionals > 0 the marker is consumed and only the
// arguments past the declared ones are residue.
func residue(fs *pflag.FlagSet, positionals int) []string {
	args := fs.Args()
	if positionals > 0 {
		if len(args) <= positionals {
			return nil
		}
		return args[positionals:]
	}
	dash := fs.ArgsLenAtDash()
	if dash < 0 {
		if len(args) == 0 {
			return nil
		}
		return args
	}
	out := make([]string, 0, len(args)+1)
	out = append(out, args[:dash]...)
	out = append(out, "--")
	return append(out, args[dash:]...)
}

// refuseResidue reports tokens as an "unrecognized arguments" refusal: the diagnostic and then the command's usage, both on stderr, exit 2.
func refuseResidue(stderr io.Writer, tokens []string, usage func(io.Writer)) int {
	if _, err := fmt.Fprintf(stderr, "%s: unrecognized arguments: %s\n", config.Program, strings.Join(tokens, " ")); err != nil {
		return exitUsage
	}
	usage(stderr)
	return exitUsage
}

// refuseExtras is the LAST step of a parse: once the parse succeeded and any
// required-flag check passed, whatever residue(fs, positionals) reports is
// refused through refuseResidue. It shares parseSubcommand's convention: a
// false second result means the returned code is final, a true one means
// carry on.
//
// A command with a required flag calls parseSubcommand, then its own check,
// then refuseExtras, so the order stays visible at the call site. A missing
// required flag always wins over extras, and `report --` names the missing
// --phase rather than the marker. A hand-written complaint made only once the
// parse has returned (blocked's "say what is blocking the run") is NOT a
// required-flag check and belongs after refuseExtras.
func refuseExtras(fs *pflag.FlagSet, positionals int, usage func(io.Writer), stderr io.Writer) (int, bool) {
	if extra := residue(fs, positionals); len(extra) > 0 {
		return refuseResidue(stderr, extra, usage), false
	}
	return exitOK, true
}

// parseNoPositional is parseSubcommand followed by refuseExtras(fs, 0), for
// a command that declares no positional and checks nothing in between. Same
// convention: a false second result means the returned code is final.
func parseNoPositional(fs *pflag.FlagSet, argv []string, usage func(io.Writer), stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(fs, argv, usage, stdout, stderr); !ok {
		return code, false
	}
	return refuseExtras(fs, 0, usage, stderr)
}

// parseRootReported is parseSubcommand for the commands whose refusals are
// worded as parser errors rather than by this binary's usage — brief,
// focus and molecule — and shares its convention: a false second result means
// the returned code is final. Requested help prints usage to stdout and exits
// 0. An option missing its value is reported by the SUBPARSER when
// parserUsage is non-nil (parserUsage, then "shachar <name>: error: ...",
// where name is the subcommand the caller built fs for, passed explicitly
// as every subparserError caller passes it) and at the ROOT parser when it
// is nil; any other parse error is reported at the root
// (admissionUsageError). Every refusal exits 2 on stderr.
func parseRootReported(fs *pflag.FlagSet, name string, argv []string, usage, parserUsage func(io.Writer), stdout, stderr io.Writer) (int, bool) {
	err := fs.Parse(argv)
	if err == nil {
		return exitOK, true
	}
	if errors.Is(err, pflag.ErrHelp) {
		out := newCommandWriter(stdout)
		usage(out)
		if out.failed() {
			return exitUsage, false
		}
		return exitOK, false
	}
	var missing *pflag.ValueRequiredError
	if parserUsage != nil && errors.As(err, &missing) {
		return subparserError(stderr, name, parserUsage, usageDiagnostic(err)), false
	}
	admissionUsageError(stderr, usageDiagnostic(err))
	return exitUsage, false
}

// subparserError writes the subcommand-level refusal for the command name —
// its parser usage, then "shachar <name>: error: <detail>" — to w and returns
// exit 2.
func subparserError(w io.Writer, name string, parserUsage func(io.Writer), detail string) int {
	parserUsage(w)
	if _, err := fmt.Fprintf(w, "%s %s: error: %s\n", config.Program, name, detail); err != nil {
		return exitUsage
	}
	return exitUsage
}

// refuseRootExtras is refuseExtras for the commands parseRootReported serves:
// the residue is refused at the root, worded as a root parser error.
// Same convention: a false second result means the returned code is final.
func refuseRootExtras(fs *pflag.FlagSet, positionals int, stderr io.Writer) (int, bool) {
	if extra := residue(fs, positionals); len(extra) > 0 {
		admissionUsageError(stderr, "unrecognized arguments: "+strings.Join(extra, " "))
		return exitUsage, false
	}
	return exitOK, true
}
