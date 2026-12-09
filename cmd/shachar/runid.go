// The run-id predicate: the one gate that decides whether a caller-supplied
// "--run" value is safe to hand to config.RunDir and, downstream of it,
// store, archive and journal.
//
// It lives in a file of its own, apart from any one subcommand, because the
// scheduler binds "--run" at many points and the decision below
// has to be made once — with its reasoning and its tests — rather than
// re-derived at each of them. `worker` is the subcommand that binds it
// first; see THE CALL-SITE CONTRACT on validateRunID for what every binder
// owes this gate.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/worker"
)

// errRunIDEmpty is what a run id that resolved to nothing becomes. It is the
// package's only package-level sentinel error, and that asymmetry with its
// three siblings below (each an inline fmt.Errorf) is mechanical, not a
// signal: this is the only refusal whose message does not depend on the
// refused runID, so it is the only one that CAN be hoisted to a package-level
// var — the other three embed runID via fmt.Errorf, which a package-level
// value has no way to do. Nothing in this package matches it with errors.Is;
// it is not meant to be distinguished from its siblings that way.
//
// ONE SENTENCE FOR THIS SITUATION: "no run id: pass --run <bead-id> (inside a
// worker pane it is already in $TEVEL_SCHEDULER_RUN)". `worker` used to carry
// a private copy of it (resolveWorkerRunID) while the other subcommands
// reported the same condition in their own words — so one binary gave two
// answers to one question. With $TEVEL_SCHEDULER_RUN unset, `report --phase
// x`, `pr --number 1`, `done`, `blocked --reason w`, `exhausted --reason w`,
// `release`, `archive`, `brief hello` and `ask --question q --no-wait` all
// exit 2 with that one sentence. The interpolation is worker.EnvRun rather
// than the literal, so renaming the key cannot leave this text stale.
var errRunIDEmpty = fmt.Errorf(
	"no run id: pass --run <bead-id> (inside a worker pane it is already in $%s)",
	worker.EnvRun)

// runIDScope tells validateRunID whether config.SchedulerRunID is a
// permitted value for this bind point. See THE runIDScope PARAMETER below
// for why this is a named type rather than a bare bool or a second function.
type runIDScope int

const (
	// externalRun refuses config.SchedulerRunID: the default for every
	// "--run" bind point except the two named below.
	externalRun runIDScope = iota
	// schedulerRun permits config.SchedulerRunID: `answer --run` and
	// `ask --run`.
	schedulerRun
)

// resolveExternalRun resolves the ordinary CLI shape: an empty flag inherits
// the worker-pane run ID, then the external scope refuses scheduler ownership.
//
// `worker` is a caller like any other. It held a private resolveWorkerRunID
// that re-derived this exact fallback and then called validateRunID itself,
// which is this function spelled twice — and the two spellings had already
// drifted: one reported an unresolvable run id in one set of words and
// the other in different words. One resolver, one answer.
func resolveExternalRun(raw string) (string, error) {
	return resolveRunWithWorkerFallback(raw, externalRun)
}

// resolveSchedulerCapableRun uses the same worker fallback as external binds,
// but deliberately permits the scheduler journal for its two authorized users.
func resolveSchedulerCapableRun(raw string) (string, error) {
	return resolveRunWithWorkerFallback(raw, schedulerRun)
}

// resolveRunWithWorkerFallback is the first of the five resolve shapes THE
// CALL-SITE CONTRACT enumerates, with the validateRunID gate on the end: the flag when given, else $TEVEL_SCHEDULER_RUN, else errRunIDEmpty; then
// validateRunID on the RESOLVED id, never the raw flag.
//
// The environment half goes through worker.DefaultRunID rather than reading
// the variable here, because the package that exports the key
// owns what reading it means. See TestWorkerRunIDComesFromTheWorkerPackage.
func resolveRunWithWorkerFallback(raw string, scope runIDScope) (string, error) {
	runID := raw
	if runID == "" {
		runID = worker.DefaultRunID()
	}
	if err := validateRunID(runID, scope); err != nil {
		return "", err
	}
	return runID, nil
}

// resolveAnswerRun intentionally diverges from the worker fallback: answer
// defaults straight to the scheduler journal and never reads a worker env.
func resolveAnswerRun(raw string) (string, error) {
	runID := raw
	if runID == "" {
		runID = config.SchedulerRunID
	}
	if err := validateRunID(runID, schedulerRun); err != nil {
		return "", err
	}
	return runID, nil
}

// validateRunID decides whether runID is safe to hand to config.RunDir and,
// downstream of it, store.JournalPath / archive.ArchiveName. It returns nil
// if runID may be used and a non-nil error naming the specific refusal
// otherwise.
//
// THE DECISION. shachar REFUSES a caller-supplied run id that could leave
// the state directory. The refusal has TWO parts, not one: the path-escape
// refusal argued below, and the config.SchedulerRunID reservation. Without
// the reservation, `release --run _scheduler`, `report --run _scheduler` and
// `archive --run _scheduler` would all reach the scheduler's own journal,
// by different routes to the same file. The reservation escapes nothing, so
// it is not covered by the
// path-escape framing below at all; it is a second, unrelated-in-kind
// authorization rule that happens to live in the same function because both
// are about which run ids this binary trusts an operator with.
//
// THE CHAIN THIS CLOSES. A run id flows runID -> config.RunDir /
// archive.ArchiveName -> filepath.Join -> three write sinks:
//
//  1. store.JournalPath -> Store.Record -> journal.Append, which
//     MkdirAll(dir, 0o755)s the parent, creates the file 0o644, and fsyncs.
//  2. archive.ArchiveName -> archive.Plan -> archive.Move, which RENAMES the
//     run's directory to wherever that lands.
//  3. archive.WriteSummary's joinPath, followed by os.WriteFile.
//
// filepath.Join CLEANS: a ".." run id collapses lexically and would escape
// the runs directory, and an absolute id no longer wins but is nested under
// it. The gate still refuses "/", "." and ".." for that reason.
//
// WHERE THE GATE LIVES: internal/store does not refuse these ids;
// store.JournalPath nests an absolute id under runs/ (see its doc) rather
// than rejecting it, so the refusal is made where an id enters from outside
// the state directory. There are TWO such sources, and both apply the one
// predicate, config.ValidRunID:
//
//  1. Operator "--run" values, here.
//  2. Bead ids read from bd: the scheduler names a run after its bead
//     (scheduler.runIDFor), and scheduler.start refuses a candidate whose
//     bead id fails config.ValidRunID before it claims the bead or journals
//     anything. bd's id format makes such an id unreachable in practice;
//     the gate holds regardless of what bd emits.
//
// Run ids from journal.DiscoverRunIDs need no gate: it returns bare
// os.ReadDir entry names, which can never be "/"-bearing, ".", or ".." — an
// entry name from ReadDir cannot contain a path separator, and ReadDir never
// yields "." or "..". Every other run id in the binary is one of those three
// sources passed along.
//
// DiscoverRunIDs DOES, however, produce config.SchedulerRunID on every real
// state directory: runs/_scheduler/journal.jsonl is an ordinary entry to
// ReadDir like any other run, which is exactly why store.LoadBoard filters
// config.SchedulerRunID back out of the ids DiscoverRunIDs just handed it
// (store.go's LoadBoard doc comment says as much). So the provenance
// argument above does not extend to the reservation refusal — that one is
// not a path-escape refusal applied where an id enters the state directory,
// it is a separate authorization rule; see THE DECISION above for why it is
// gated here anyway.
//
// WHY A REFUSAL. "--run" is an operator flag on many subcommands, including
// `archive --run` — the rename sink. Accepting an id that could leave the
// runs directory is the outcome this refusal exists to prevent.
//
// WHY NOT SANITIZE INSTEAD OF REFUSE. Silently rewriting a run id (say, via
// filepath.Clean) would make the id an operator typed and the directory a
// run lives in disagree. That is strictly worse than refusing: nobody can
// observe it until two processes are already looking at two different runs.
//
// THE SINGLE-PATH-COMPONENT RULE. validateRunID rejects any "/", not only a
// leading one, and this SUBSUMES rather than weakens the narrower "leading
// slash plus any .. segment" framing: journal.DiscoverRunIDs returns bare
// os.ReadDir entry names, so a run id containing a separator names a
// directory that can never be discovered, folded, or archived — a run
// created under "runs/foo/bar/" is invisible, whether or not any segment of
// it is "..". Permitting it would trade one hole for a
// quieter one: an orphaned journal the board never sees.
//
// WHY "", "." AND ".." ARE REFUSED. ".." escapes the runs directory (above);
// "" and "." escape nothing but COLLAPSE instead: filepath.Join(runsDir, "")
// and filepath.Join(runsDir, ".") both return runsDir itself, so the journal would be written INTO the runs
// directory rather than a run beneath it, and DiscoverRunIDs would never see
// it.
//
// "" IS REFUSED ONLY ON THE RESOLVED RUN ID, NOT THE RAW FLAG.
// Resolution is the flag, else worker.DefaultRunID() ($TEVEL_SCHEDULER_RUN),
// and only when THAT also comes back empty is errRunIDEmpty returned — so
// inside a worker pane a raw `--run ""` resolves to the pane's own run id and
// never reaches the refusal; resolveRunWithWorkerFallback has that shape. A
// caller that validated the raw "--run" flag before applying that env
// fallback would refuse a "" that inside a pane resolves to a valid
// run id. THE CALL-SITE CONTRACT below pins this: validateRunID runs on the
// RESOLVED run id, after the $TEVEL_SCHEDULER_RUN fallback, never on the raw
// flag. So "" is refused at the right point in the pipeline (errRunIDEmpty).
// The "." and ".." collapses and the config.SchedulerRunID reservation above
// are separate refusals.
//
// WHAT THIS DELIBERATELY DOES NOT VALIDATE. validateRunID is a path-escape
// gate, not a bead-id validator: a run id with a space, a leading "-",
// non-ASCII characters, or the literal text "_scheduler2" is ACCEPTED.
// Rejected alternative: gating "--run" on selection.bead_id_pattern. That
// pattern is operator-configurable and exists to parse pane titles out of a
// zellij tab, config.SchedulerRunID does not match it at all, and binding
// validation to it here would let an operator's regex edit silently change
// which runs "--run" can address.
//
// THE runIDScope PARAMETER. validateRunID cannot see who is calling it, so
// the caller states whether config.SchedulerRunID is a permitted value for
// this bind point, rather than the predicate inferring it. One function with
// a scope parameter, not two functions (validateRunID / validateExternalRunID):
// two functions would be two places for the same rule to drift apart.
//
// AND A NAMED TYPE, NOT A BARE bool, over both of those alternatives.
// `validateRunID(runID, false)` is all a reader gets at eleven of the
// thirteen future call sites — Go has no named arguments — and
// `type runIDScope bool` would not fix that: an untyped `false`/`true`
// literal implicitly converts to any bool-based defined type, so a caller
// could still write the unreadable literal and it would compile (verified:
// `type s bool; func f(s) {}; f(false)` builds clean). An int-based enum
// does NOT close that hole either, by the same assignability rule: an
// untyped integer constant converts to any int-based defined type just as
// freely, so `validateRunID(runID, 1)` compiles exactly as cleanly as the
// bool literal did (verified against this exact function:
// `validateRunID("_scheduler", 1)` builds and is PERMITTED — nothing here
// forces `externalRun`/`schedulerRun` at the call site). What the named int
// type actually buys is narrower: it makes the bare literal non-idiomatic
// rather than impossible. A reader following convention reaches for
// `externalRun`/`schedulerRun` by name, and `go vet`/code review are
// positioned to flag `validateRunID(x, 1)` as an unexplained magic number in
// a way they would never flag `validateRunID(x, true)` — a bool has no name
// to be missing. That is a readability improvement the ecosystem enforces
// socially, not a call-site guarantee the compiler enforces for you.
//
// Two more properties of the resulting predicate are worth pinning down
// here, because they are load-bearing and not obvious from the discussion
// above:
//
//   - The zero value DENIES. `var scope runIDScope` is externalRun (the
//     iota-zero constant), and validateRunID("_scheduler", scope) is
//     refused (verified). So a struct field left unset, a parameter a caller
//     forgot to pass, or any other zeroed read of runIDScope all land on the
//     strict branch by construction, never the permissive one.
//   - Every out-of-range runIDScope also DENIES: runIDScope(-1), (2), (7),
//     and (99) are all refused (verified), because the final check is
//     spelled `scope != schedulerRun`, not `scope == externalRun`. THIS
//     SPELLING MUST STAY — an int enum has no compiler-enforced range the
//     way a two-value bool would, so an out-of-range runIDScope is not
//     hypothetical, and the inverted form (`scope == externalRun`) would
//     fail OPEN on every one of those values instead of refusing them. Do
//     not "simplify" this to the positive check.
//
// `answer --run` DEFAULTS to config.SchedulerRunID when unset. The other
// scheduler-permitting bind point is `ask --run` — but NOT via
// `ask --scheduler`: on the `--scheduler` path "--run" is never consulted at
// all, so it is not permitted on it. The real reason is that
// `ask --run _scheduler`, WITHOUT `--scheduler`, is accepted: it reaches the
// scheduler's own journal tagged as a worker rather than as the scheduler.
// Those two bind points
// (`answer --run`, `ask --run`) pass schedulerRun. Every other "--run" bind
// point passes externalRun.
//
// THE CALL-SITE CONTRACT. This function is the ONE place the decision below
// is made, so that it is not re-derived at each subcommand that binds
// "--run". `worker` is its first caller (worker_cmd.go's
// runWorkerSubcommand); every subcommand that binds "--run" after it is
// bound by the same contract, which is why the four resolve shapes it does
// not itself use are spelled out here rather than at the one call site that
// exists. The contract, for that caller and every one after it:
//
//  1. Resolve first, validate second — but "resolve" is not one shape, it is
//     FIVE, and a caller has to pick the right one rather than assume
//     the env fallback is universal. MOST subcommands resolve the first way:
//     an empty flag falls back to the worker's own run id
//     (worker.DefaultRunID() / $TEVEL_SCHEDULER_RUN), raising if that is
//     empty too. `answer` resolves differently: the raw flag, else
//     config.SchedulerRunID — no env-fallback step at all. `ask` resolves
//     config.SchedulerRunID when `--scheduler` is set, ELSE the first shape
//     above — "--run" is never consulted on the `--scheduler` path, and there
//     is no "--run falls back to SchedulerRunID" step on the non-`--scheduler`
//     path either. `molecule --run` is a FOURTH shape and is NOT a path
//     input at all: the molecule's journal target is the scheduler journal,
//     and "--run" (else $TEVEL_SCHEDULER_RUN, else "") is folded into the
//     poured_by PAYLOAD FIELD — it must NOT be resolved-then-validated as a
//     path the way the other shapes are, or `molecule` would refuse two
//     values it should record without complaint: `--run _scheduler` and an
//     unset "--run" with no $TEVEL_SCHEDULER_RUN. `adopt` is a FIFTH shape:
//     the raw flag, else the bead id parsed from the owning pane's title with
//     selection.bead_id_pattern — no env fallback at all; THAT resolved
//     value, not $TEVEL_SCHEDULER_RUN, is what a Go caller must validate. Only THEN, for the four path-resolving shapes, does the
//     caller call validateRunID on the resolved value. Validating the raw
//     flag first is the bug the "" paragraph above warns about.
//  2. validateRunID must run before the resolved value reaches
//     config.RunDir, store, archive, or journal.
//  3. On a non-nil error the caller prints
//     `fmt.Fprintf(stderr, "%s: %v\n", config.Program, err)` and returns
//     exitError (2) — NOT exitUsage, though both share the value 2. A
//     refused "--run" is a refused FLAG VALUE, the same kind of situation as
//     an unresolvable "~name": main.go's homeDirError is this call site's
//     precedent, and it reaches the process through runConfigSubcommand's
//     `return exitError`, not exitUsage. exitUsage is main.go's name for a
//     usage mistake — a flag that fails to parse, an
//     unrecognized argument — not for a value that parsed fine and was then
//     refused (see the exitError/exitUsage const block in main.go).
//
// WHY A PLAIN error AND NOT AN errs.Kind. This is a CLI-layer refusal of a
// flag value, not a member of the internal/errs taxonomy; inventing a Kind for
// it would add a taxonomy member nothing else needs. main.go's homeDirError is the
// precedent for a bare fmt.Errorf at this CLI layer.
func validateRunID(runID string, scope runIDScope) error {
	if runID == "" {
		return errRunIDEmpty
	}
	// The path-escape decision is config.ValidRunID's, shared with the
	// scheduler's own gate on bead ids; the branches below only choose which
	// refusal to name.
	if !config.ValidRunID(runID) {
		if strings.Contains(runID, "/") {
			return fmt.Errorf("--run %q is not a run id: a run id is a single path "+
				"component, so it may not contain a slash", runID)
		}
		return fmt.Errorf("--run %q is not a run id: it names a directory relative "+
			"to the runs directory rather than a run inside it", runID)
	}
	if runID == config.SchedulerRunID && scope != schedulerRun {
		return fmt.Errorf("--run %q is reserved for the scheduler's own journal, "+
			"which this subcommand may not write to", runID)
	}
	return nil
}
