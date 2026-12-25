# Scheduler: Go internals

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Overview](./scheduler.md)

## Module layout

lotan is one Go module (at the repository root), with one CLI, `internal/cli` (built as `cmd/lotan`; the hub `internal/hubcmd` as `cmd/lotan-server`), over the
packages under [`internal/`](../internal/). That
directory is the inventory, and this page keeps no list of it, because a list
would go stale with the next package. Every production package opens with a
`// Package <name>` doc comment that says what it holds, so
`go doc ./internal/<name>` (run from the repo root) is the quickest summary of
any one package. The packages form layers, from the bottom up:

- leaf foundations: configuration, the event vocabulary, the journal, error
  kinds, and terminal-safety scrubs;
- the run model folded from a journal, and the board store and archive built
  on it; `internal/runrecord` folds a portable record, and `internal/baseline`
  builds the derived archive dataset ([operator reference](./scheduler.md#run-records-and-workflow-baseline));
- the external-process boundary, `internal/process`, and the tool adapters
  built on it (`bd`, `gh`, git worktrees, the zellij, herdr and herdr-core
  (`hc`) multiplexers, and `internal/herdrapp`, a best-effort tab-namer for
  the herdr-app window on the same host, called only by the herdr-core
  adapter);
- the scheduler proper: the reconcile loop, with the selection, drain list
  (`internal/drains`), election, throttling, refresh and reload policy around
  it, the conductor that serves the one fleet, and the worker in a pane;
- operator-facing surfaces such as the bundled asset payload and its install,
  update and adapter rendering, plus telemetry.

The sections below cover cross-cutting design points that one package's doc
comment cannot show. They are not a package tour.

## Ordered collections in the run model

The run model's fold (`internal/model`: `RunState`, `Replay`, `Board`) needs
keyed collections that preserve insertion order: **iteration order is
observable output**, since `Replay` turns fold-local collections into slices a
reader sees and health aggregation resolves ties by iteration order. Go's map
randomizes, so the fold's keyed collections are insertion-ordered slices: the
ones that become output (questions, bead attempts, fetches, healths,
compactions, prompts-seen) are updated in place by key through a generic
`upsertBy`, and the molecule membership list keeps the same
append/replace/remove rules by hand, finding each root and member through a
key index kept beside the ordered slice (the scheduler journal's distinct
roots grow without bound, and a linear root scan would make replay quadratic
in its length). A new key appends; an existing key is replaced in place,
keeping its position. Sorting is not a substitute — sorted order is a
*different* order, and would resolve ties to the wrong entry while looking
perfectly deterministic.

## Tool and journal JSON decoding

The `bd`, `gh` and `zellij` adapters decode their tool's JSON output into
typed structs with stdlib `encoding/json`; absent or null fields become zero
values or pointers by explicit choice, and a value of the wrong type is a
decode error. Journal readers use plain Go type assertions. Messages quote
operands with Go `%q`.

`internal/strictjson` holds the one decode-and-refuse mechanism: `Decode`
decodes exactly one JSON value in `UseNumber` mode and then insists the next
read is `io.EOF`, refusing trailing content that `json.Decoder.Decode` would
silently ignore. Each caller keeps its own pre-strip and its own
refuse-vs-degrade mapping. Writers use stdlib `encoding/json` over a typed
struct at their own call site.

## The process boundary and test doubles

`internal/process` is the seam most external-tool calls go through, plus its
recording fake (`internal/worker`'s own signal-owning `exec.Command` and
`internal/cli`'s pre-adapter `runGit` are the two deliberate bypasses; see
`Runner`'s doc comment in `process.go` for why). Built on it are
`internal/beads` (the `bd` adapter), `internal/github` (pull-request and CI
state via `gh`, read-only by design), `internal/forge` (the scheduler's
forge-neutral `Forge`: a GitHub/GHES adapter wrapping `internal/github` that
adds required-check filtering, ready-for-review metadata and the review
feedback the Phase 5.2 review loop reads), `internal/supervisorforge` (the
supervisor's gh merge/write wrapper, kept apart so the scheduler can never
reach merge authority; `internal/scheduler` must not import it), `internal/worktrees` (per-run git
worktrees), `internal/tracker` (the commit-and-push driver behind
`lotan tracker commit`) and the multiplexer adapters. Beside them sits
`internal/naming` (pane and tab titles, and the parse that adopts an orphaned
pane), which depends on the run model rather than on a process; its scrub
functions live in the leaf package `internal/term`.

Every adapter except `internal/worktrees` is a `Client` interface with a real
implementation and a fake, and the fakes ship in ordinary (non-test) files
because Go cannot import a `_test.go` across packages; they model behaviour
rather than recording calls — a test asserts "the pane is gone from the next
snapshot". `internal/worktrees` deliberately has no interface of its own: it
is functions taking an injected `Runner`, so the `Runner` **is** the seam, and
its fake is `internal/process`'s `RecordingRunner` (in
`internal/process/fake.go`, guarded like any other fake; see
[Fake containment](#fake-containment)).

`internal/testutil` is a whole test-support package: `RepoRoot`, the
reflective projection behind path-keyed goldens (`testutil.Golden`,
regenerated deliberately with `LOTAN_UPDATE_GOLDEN=1 go test ./...`, refused
when `CI` is set), and a shared delegation-guard mutation harness
(`delegation_*.go`) that `internal/prompts` uses to machine-assert measured
delegation ladders on every `go test` run via `-overlay` mutants gated on BOTH
`go build` AND `go vet ./...` (`go build` alone cannot see test-file
breakage). `internal/testutil/corpus` holds a shared event corpus.

A package that exists only to serve tests declares itself with a comment line
reading exactly `//shachar:testonly` inside its package doc comment (the
comment group immediately preceding the `package` clause; the same text
anywhere else declares nothing). The guard then fails the suite if any
non-test `.go` file outside that package imports it at all, including a blank
import — this rule bans the import edge itself, unlike the fake-file rule
below, which reasons about which symbols a file names. That includes a
non-test file of *another* test-only package: such an importer takes the
helper as a parameter its calling test passes in.

`options_env_guard_test.go` holds a charter over `process.Options.Env`: it
fails `go test ./...` module-wide if a whole-environment source
(`os.Environ()` and anything wrapping one — but *not* an explicit,
caller-supplied environment, which is the prescribed shape) reaches a non-test
`Options.Env` field, or if a whole `Options` value reaches a printing call
anywhere, any verb. `RecordingRunner` retains a copy of `Options.Env`, CI runs
`go test` as UID 0, and Woodpecker masks only the password half of URL
userinfo, so a failing test that formats a whole `Options` would put the
fleet's inherited Vault and AWS credentials into a CI log. The assertions that
compare `Options` therefore check one field at a time, and an unkeyed
composite literal in the same file holds the field count: adding or removing
an `Options` field fails that package's test build. It is a tripwire, not a
guard — it catches a change in the field COUNT and deliberately not a rename.

`internal/worktreesweep` follows the same boundary: it is functions over an
injected `process.Runner` plus a `Deps` value, so a test supplies a scripted
runner, `beads.Fake` and the `store` double. Its end-to-end tests
(`apply_realgit_test.go` and siblings) run real git in temporary repositories. The
scheduler sees it only through the `WorktreeSweeper` interface in
`internal/scheduler`, and imports `worktreesweep` for that interface and its
report types, never the reverse. `internal/cli`'s `worktrees` command declares
its own two-method interface (`Plan` and `Apply`) so its tests stand in for the
package.

## Fake containment

A package's test double lives in non-test files so other packages' tests
can import it: `fake.go` plus any non-test `fake_*.go` siblings, which form
one fake family. Production code must never reach it. The guard
`internal/beads/fake_containment_test.go` fails `go test ./...`
when a non-test `.go` file outside a family names one of that family's
package-level symbols, when a fake file is in `package main`, when a fake
file declares a package-level `init()` (initialization is a reach the symbol
scans cannot see, so it belongs in a `_test.go`), or when a fake file
declares a method on a type its family does not declare (such a method joins
that production type's method set and is reachable without naming any fake
symbol). Its scan machinery lives in the test-only package
`internal/testutil/containment` (marked `//shachar:testonly`);
`fake_containment_test.go` drives it over the real tree and the package's own
tests pin it on synthetic modules. The blank interface assertion
`var _ Client = (*Fake)(nil)` is the one exempt reference. The fake-family
rule is what lets a large double split across files (`internal/multiplexer`:
`fake.go` holds Client behaviour, `fake_store.go` its store helpers).

When the guard trips, move the reference into a `_test.go`; move the symbol
into a non-fake file only if non-test code really needs it; and if the match
is a coincidental local name, rename it. For a foreign-receiver method, put it
on a type the family declares, or, if non-test code genuinely needs it, move
it into the non-fake file that declares its receiver type. The full rule,
including the exemptions, is in the guard's doc comments.

## Package doc comments

Each package in the module has exactly one package-doc block. `go/doc`
concatenates every non-test file's comment that sits directly on the
`package` clause, in filename order. A package with several such comments
therefore shows `go doc` readers whichever file sorts first, not the sentence
written to introduce the package. The block belongs to the file whose comment
opens `Package <name>` (`Command <name>` for `package main`). Every other
non-test file puts a blank line between its header comment and the clause.
That keeps every word of the header but takes it out of package-doc position,
and a short note above the blank line names the owning file so a later
tidy does not close it. Test files are exempt, because `go doc` ignores them.

No test enforces this yet; review and `go doc` keep it.

## Conductor production seams

`conductor.Seams` is how `internal/cli` hands the conductor its production
collaborators. An unbound seam stays at its zero value, which the conductor
reads as "off" or as a fallback rather than as an error. So when a binding is
missing, every package-local test still passes and the binary quietly drops
the feature: a resource cap is parsed and reported by `config`, then never
enforced. The guard
`internal/cli/seam_sweep_guard_test.go` parses the module's
non-test sources and fails when a `conductor.Seams` field has no non-test
binding in `internal/cli`. A binding is either a key in a `conductor.Seams`
composite literal or an assignment through a value the sweep can resolve to
one: a pointer parameter, a local, or the result of a package function that returns
`conductor.Seams`. The guard also fails when `conductor.Run` or
`conductor.RotateOnce` is called directly instead of through its
package-level seam variable, or when that variable has no non-test caller.
It fails as well when `conductor.SchedulerFleet` is never constructed.

Every exported field is checked, so a new seam is guarded from the moment
it is declared. A seam that is deliberately left unbound goes in the guard's
exemption ledger, `seamSweepExemptions`, with the reason its zero value is
the production value (today `CgroupRoot` and `Now`). An exemption that later
gains a binding, or that names no field, is reported as stale. The guard's
anti-vacuity tests first require an unmutated synthetic module to pass
clean, then show that each guarded binding shape trips the guard once it is
removed. Run it alone with `go test ./internal/cli -run TestSeamSweep`.

## Hub store migrations

`internal/hubstore` keeps `schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`
unchanged across SQLite and Postgres. Legacy sequential migrations (`v1..vN`) in
`internal/hubstore/migrations.go` stay immutable; new migrations register themselves
via `registerMigration` from standalone `internal/hubstore/migration_<YYYYMMDDNN>_<slug>.go`
files using an integer `YYYYMMDDNN` version literal. `allMigrations()` sorts all
registered migrations in ascending numeric order and panics on duplicate or non-positive
versions. Queries on tables extended by additive migrations (such as `hub_drains` via
`drainCols`) always use explicit column lists rather than `SELECT *` so older
`lotan-server` binaries remain downgrade-safe against newer schemas. The AST guard in
`internal/releaseplan/migrations_check.go` scans `internal/hubstore/migration*.go` to
detect duplicate versions across concurrent branches without falsely flagging
non-contiguous dates.
