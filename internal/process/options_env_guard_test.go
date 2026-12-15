// This guard is an EXTERNAL test package, unlike its two siblings.
//
// It uses no symbol from package process — every Options, Runner and
// CallOptions below is comment prose, a string constant or fixture source, and
// nothing here touches an unexported name. What it DOES have is roughly forty
// generic package-level declarations (violation, binding, goFile, taintState,
// scopeTyper, nameCensus, scanResult, moduleFiles, parseGoFile, renderExpr,
// mapFile and the rest), and injecting those into internal/process compile
// unit buys nothing while risking a collision with a future non-test
// declaration — which would be a compile error in the PACKAGE, not just in a
// test. go.mod records that this module is an active merge surface
// with PRs landing from parallel worktrees, and this package already has one
// in flight. internal/events/delegation_guard_test.go is package events for
// the opposite reason: it declares far fewer names. Do not read this as a
// standard to apply there.
package process_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/tehomio/lotan/internal/testutil/containment"
)

// This file holds the charter that keeps a whole environment out of a
// process.Options and out of a CI log, and it is where that charter is stated
// in FULL: both rules, and every accepted false negative and false positive
// they carry. Elsewhere in the tree, prose points AT this charter without
// restating it — docs/scheduler.md names the hazard, and process.go says the
// rules are held here rather than assumed. Do not read that as an inventory:
// what matters is the direction, not the count. No pointer anywhere carries
// the accepted-error lists below, which are the part that must not be
// duplicated.
//
// WHAT IS PROVEN, exactly, and nothing wider. Two rules, each derived from
// source on every run, over the whole Go module:
//
// RULE 1 — no NON-TEST .go file lets a whole-environment source REACH a
// process.Options Env field. Reach means taint reachability (computeTaint);
// a whole-environment source is a zero-argument call to anything named
// Environ (isLevelZeroSource); the sinks are the Env element of an Options
// composite literal (envSinkViolations) and an assignment to .Env on an
// Options-typed name (assignSinkViolations).
//
// RULE 2 — no .go file, test or not, passes a whole process.Options, or any
// slice, array or map collection of them, as a TOP-LEVEL ARGUMENT to a
// formatting or printing call, whatever the verb (printViolations).
//
// It is NOT proven that no environment can ever leak. Both rules are
// syntactic and both accept named errors in both directions; the full list is
// below, and every entry is the deliberate price of a rule a reader can hold
// in their head.
//
// WHY THIS FILE EXISTS. The hazard chain, every link verified in-tree except
// the last:
//
//  1. process.Options.Env is the child process environment. Nil inherits the
//     parent, non-nil replaces it; that distinction is load-bearing and is
//     stated authoritatively on the Env field itself in process.go. This file
//     does not restate it.
//  2. RecordingRunner retains a COPY of Options.Env for every recorded call,
//     for the life of the runner (copyOptions, into CallOptions, in
//     fake.go). That is correct, it is the point of bead
//     tevel-m9zu6.23, and NOTHING here may be used as an argument to weaken
//     it.
//  3. No production Options literal in the module sets Env today. What keeps
//     that from being an assumption is the Options-construction census (A5),
//     which finds real literals in six packages, plus rule 1 holding over all
//     of them. Note what that does NOT say: rule 1 bans a whole-environment
//     SOURCE reaching Env, never an explicit env, so a green rule 1 is not a
//     claim that Env is unpopulated — it is a claim about where the value
//     came from.
//  4. The natural way for a caller to populate it is an env built as a copy of
//     the scheduler's whole environment with a per-call nonce layered on,
//     which per bead tevel-fmq0o carries inherited Vault and AWS credentials.
//     internal/compact is the caller exposed to it and requires an explicit
//     caller-supplied env instead.
//  5. CI runs go test -count=1 ./... with no -v (.config/mise/conf.d/go.toml) as UID 0
//     (.github/workflows/go.yml runs it in infra/images/ci-mise, whose Dockerfile
//     declares no USER over debian:bookworm-slim), and the CI system of the time (Woodpecker, since retired) that logged the
//     incident below masked only the password half of
//     URL userinfo. A failing test that formats a whole Options therefore
//     lands unmasked in a public CI log — the mechanism of bead tevel-8grp1,
//     where a ghu_ token reached CI logs.
//
// This guard scans the WHOLE module rather than one package so it covers
// internal/compact (bead tevel-m9zu6.6) and every package after it. BOTH rules
// are green, which is exactly the state in which a guard rots into a no-op — so
// the anti-vacuity anchors are what make the green EARNED rather than merely
// reported. A1-A5, A7-A9 and A11 are t.Fatalf assertions that run BEFORE any
// violation is inspected; A6 and A10 are the two rules own zero-violation
// reports, which is what everything before them exists to give meaning to.
//
// RULE 1 IS REACHABILITY, NOT SOURCE DETECTION, and that half is load-bearing
// rather than decorative. internal/zellij has a real whole-environment chain:
// environMap wraps os.Environ, NewCLI assigns env = environMap() when its env
// parameter is nil, and &CLI{env: env} stores it in the CLI.env field. That
// chain is CORRECT CODE. CLI.env is read-only, and the check is one command:
// grep c.env in internal/zellij/zellij.go returns exactly two hits, both map
// lookups — one in InsideZellij, one in HomePaneID. The only write is the
// env: element of the &CLI composite literal in NewCLI, which that grep does
// not match and which is the assignment, not a read. So the field never
// reaches a Runner and never reaches Options.Env. A guard that flagged
// os.Environ() outright would have gone red on zellij.go on day one. zellij is
// therefore the in-tree NEGATIVE anchor for rule 1, worth more than a
// synthetic row because it is real code that a wrong rule breaks; corpus row
// N1 reconstructs its shape so the synthetic suite pins it too.
//
// AN EXPLICIT, CALLER-SUPPLIED ENV IS PERMITTED, and must stay permitted. It
// is the prescribed fix on bead tevel-m9zu6.6, not the thing banned — as is a
// per-call addition layered on top of a caller-supplied env (corpus rows N2
// and N3). Only a whole-environment SOURCE reaching Env is a violation.
//
// RULE 1 ACCEPTED FALSE NEGATIVES:
//   - An Options reached THROUGH A FIELD — s.opts.Env = env — is invisible.
//     Sink 2 fires only on an IDENT base the enclosing function types as an
//     Options, on purpose: that restriction is what keeps the rule off the
//     config.Worker.Env SHAPE — an Env field on a type that is not an Options
//     — which corpus row N4 reconstructs. Note that N4 has to ADD taint the
//     live site lacks: internal/config decode.go EnvVars.UnmarshalTOML builds the map from
//     the decoded TOML table (a make when nil),
//     and internal/config contains no whole-environment source at all, only
//     os.Getenv, which isLevelZeroSource rejects on both its name and its
//     argument count. The live line is quiet twice over. The base is typed by the same
//     scopeTyper MACHINERY rule 2 uses but deliberately NOT by rule 2
//     verdicts — see the permissive entry in the false-positive list below —
//     so a var declaration, a parameter, a receiver, a composite literal, an
//     Options-typed field and a CALL all count (rows E6, E9, E12 and E13).
//   - Cross-package taint through a METHOD call. A call written q.F where q
//     is not an import qualifier is resolved against the CALLER own
//     directory, so a method call on a receiver from another package does not
//     carry taint across the package boundary.
//   - Taint does not cross a CALL ARGUMENT into a parameter. computeTaint
//     seeds idents from var, :=, = and range clauses only, so
//     New(runner, environMap()) does not taint New parameter env. What makes
//     that acceptable rather than a hole is where the hazard chain actually
//     puts the defaulting: inside a constructor, and the
//     in-helper shape — Options{Env: defaulted(env)} where defaulted calls
//     environMap — is caught. Intra-procedural is the model this guard is
//     specified around, not an oversight. Bead tevel-wlnvb owns whether to
//     widen it.
//   - A struct EMBEDDING process.Options is invisible to sink 2:
//     s.Env = environMap() on such a struct types its base as the outer
//     struct, not as an Options. This is a different shape from the named
//     field case above, and neither is covered by the other.
//   - _test.go files are outside rule 1 entirely (corpus row N5), as are
//     testdata and vendor directories (N7, isSkippedDir), and a nested git
//     checkout under any name (N8).
//
// RULE 1 ACCEPTED FALSE POSITIVES:
//   - The level-0 source keys on the NAME Environ, not on a resolved os
//     qualifier. That is what catches os.Environ, syscall.Environ and
//     cmd.Environ in one rule with no import resolution and no alias blind
//     spot (corpus row E7), and it over-reports on an unrelated zero-argument
//     Environ() — the safe direction.
//   - taintState.funcs is keyed by directory and function NAME, ignoring
//     the receiver, and the q.F widening above also over-reports: a bare or
//     receiver-qualified call to a same-named function in the caller own
//     package is treated as the tainted one.
//   - taintState.fields is keyed by directory and FIELD NAME,
//     package-scoped deliberately, because a field is tainted by what its
//     own package assigns to it and a receiver type is not syntactically
//     resolvable. Two unrelated fields sharing a name in one package share
//     a verdict.
//   - Sink 2 types its base off the PERMISSIVE census verdicts, where a name
//     is an Options if ANY declaration of it in the module is one (see
//     censusVerdicts). So a base bound through a name that some other package
//     also declares as an Options-returning function is treated as an Options
//     here even when it is not, and a tainted assignment to a field of it
//     named Env is reported. That is priced deliberately: rule 2 must refuse
//     an ambiguous name or it goes red on correct code (row G4), but sink 2
//     also demands the field be named Env AND the right-hand side carry a
//     whole-environment source, and losing a real leak to an unrelated
//     declaration in another package is the worse trade. Corpus row E11
//     carries both halves. Anchor A11 checks only part of it: it compares the
//     two policies for names typed as an Options VALUE, and sink 2 also
//     reaches a value THROUGH a shapeMany name, by ranging over it or
//     indexing it. That path is UNCHECKED, and a diverging shapeMany name
//     already exists here — Options is permissive shapeMany and strict
//     untyped, from the live internal/limits against internal/archive
//     collision — so a struct with an Options-named field of some other type
//     carrying its own Env field would be reported. Bead tevel-kibha owns
//     adding the shapeMany arm to A11. And when a name resolves to MORE THAN
//     ONE non-none shape, the winner is fixed by shapePrecedence — shapeValue
//     before shapeMany — rather than by map order, which Go randomizes:
//     value wins because both consumers are specified to be loud, sink 2
//     firing only on a value base and A11 fatalling only when permissive says
//     value where strict does not. Row E16 pins that precedence end to end,
//     and TestPermissiveVerdictIsDeterministicAndPrefersValue pins the
//     determinism a single row cannot — a map range satisfies one resolution
//     half the time.
//
// RULE 2 IS TWO DELIBERATE WIDENINGS over the literal wording of the bead,
// and they are owned here rather than hidden:
//
//	(a) VERB-FREE. Every fmt verb applied to a struct renders every field, Env
//	    included. %T is the sole verb that would not, so banning it is an
//	    ACCEPTED FALSE POSITIVE with no in-tree instance and an obvious remedy
//	    (name the type in prose). Buying that removes a format-string scanner,
//	    verb alignment, star-width handling and the Fprintf format-argument
//	    index wrinkle — machinery whose own failure modes would each need
//	    corpus rows. The rule a reader can hold in their head is: an Options
//	    value never goes into a print call. Corpus row F4 pins the widening.
//	(b) ALL .go FILES, not just _test.go. A production log line dumping an
//	    Options is the same leak; nothing in-tree does it, so the wider rule
//	    costs nothing and removes a test/non-test split. Corpus row F6 pins it.
//
// RULE 2 ACCEPTED FALSE NEGATIVES:
//   - An Options laundered through a helper — t.Fatalf("%v", describe(opts))
//     — is not caught. Only TOP-LEVEL arguments are typed, because len(opts)
//     is an int and opts[0].Cwd is a string and both must stay quiet (rows G1
//     and G2).
//   - A test that names .Env EXPLICITLY is not caught, and three live sites
//     do exactly that, all in fake_test.go: one prints
//     runner.CallOptions[0].Env in
//     TestRunCopiesOptionsEnvIntoCallOptionsNotAliased, which proves Run does
//     not ALIAS the caller map; two more print CallOptions[0].Env and
//     CallOptions[1].Env in
//     TestRunRecordsNilEnvAsNilAndNonNilEmptyEnvAsNonNilEmpty, which proves
//     copyOptions nil-vs-non-nil-empty semantics. Those are SelectorExprs,
//     not Options values, so they are not in the typed set and rule 2 never
//     sees them. That is by design, not an exemption: between them the three
//     Env values are a one-key literal, nil, and an empty map — none of them
//     an inherited environment.
//     The rule holds the shape a compact test would reach for BY ACCIDENT (a
//     whole Options in a %v); a test that spells .Env has CHOSEN to print an
//     environment, and that choice is visible in the diff. Corpus row G3 pins
//     it: catching it would be a bug in the rule, not a find.
//   - An AMBIGUOUS name is not typed. Field and method names are module-wide
//     keys because a receiver type cannot be resolved syntactically, so a
//     name counts as Options-typed only if EVERY declaration of it in the
//     module is Options-shaped. This is measured, not defensive: the field
//     name Options is declared as []process.Options in internal/limits
//     (optionsRecorder) AND as []string on model.Question, which
//     internal/archive prints with %#v. Without the ambiguity rule the guard
//     goes RED on that correct line. CONSEQUENCE: recorder.Options in
//     internal/limits/scope_test.go is invisible to rule 2. Neither of its
//     sites prints the whole value, and the remedy for a future one is to
//     rename the field. Corpus row G4 reconstructs the collision.
//   - An identifier bound at PACKAGE level rather than inside the enclosing
//     function is not typed. Identifier typing is function-scoped, which is
//     both more accurate and what keeps generic names like want and opts
//     usable across a package (row G5); within one function the FIRST binding
//     of a name wins, so a name a later block shadows with a different type is
//     not retyped by the shadow (row G8).
//   - An Options that is not a function FIRST result is untyped. methodCensus
//     keys on the first result, which is what types (process.Options, error)
//     (row F10) and leaves (error, process.Options) untyped; symmetrically,
//     when ONE call feeds SEVERAL names only the first name takes the result
//     shape, which is what keeps the err of opts, err := b.Build() quiet.
//   - An Options CONTAINED in a printed value is not seen. Rule 2 types the
//     top-level argument, so a struct that merely holds one is shapeNone and
//     printing it is unreported, while %+v renders the nested Env in full.
//     The live shape is t.Fatalf("runner = %+v", runner) on a
//     *process.RecordingRunner: rule 1 can be fully satisfied — an explicit
//     caller-supplied env, exactly what rule1Fix prescribes — and the
//     environment still reaches a CI log. Closing it by transitive
//     containment would need real type resolution, which this stdlib-only
//     syntactic guard deliberately avoids and which would fight the
//     ambiguity rule above; bead tevel-5myp3 owns whether a narrower
//     name-keyed rule is worth adding instead. Corpus row G9 asserts the
//     silence so it is measured rather than assumed.
//   - A printer whose selected name is outside printerNames is not seen, and
//     neither is a printer reached as a bare identifier through a dot import.
//
// RULE 2 ACCEPTED FALSE POSITIVES:
//   - printerNames matches the SELECTED identifier regardless of receiver, so
//     an unrelated method named Log or Print on some other type would be
//     treated as a printer. None exists in-tree.
//   - First-binding-wins runs the other way too: a name bound to an Options
//     first and shadowed by something else in a later block stays typed as an
//     Options, so printing the shadow would be reported. That is the safe
//     direction for a leak guard, and no in-tree site has the shape.
//   - %T, per widening (a) above.
//
// WHY NOT go/types — declined, not overlooked, because every accepted error
// above traces to one cause. Both rules answer a single question, is this
// expression a process.Options, and answer it SYNTACTICALLY: a module-wide
// name census, a three-way ambiguity resolution, a hand-rolled
// import-qualifier resolver and a function-scoped typer. Every false negative
// and false positive listed above exists because a NAME is the key, and a
// name is the key because a receiver type cannot be resolved syntactically.
//
// go/types resolves receivers, and it is stdlib, so the module's
// dependency policy is no objection. It would retire optionsShape, both
// censuses, censusVerdicts and scopeTyper in favour of Info.TypeOf, and would
// let a printing call become an argument landing in a variadic ...any
// parameter, retiring printerNames and its dot-import blind spot with it. It
// would also dissolve two things this file carries as structure rather than
// as choice: bead tevel-kibha exists ONLY because censusVerdicts has two maps
// that can diverge, and fileViolations builds a SECOND scopeTyper to hand
// assignSinkViolations only because of that same permissive/strict split.
//
// What decides it is the cost. Type-checking needs a custom types.Importer
// for the real tree AND for every synthetic corpus module, since go/importer
// gc mode finds no precompiled export data for them; and the obvious escape,
// swallowing type-check errors to keep going, would reintroduce exactly the
// silent blindness the anchors exist to prevent. A guard that quietly
// type-checks nothing is worse than a syntactic guard that states what it
// cannot see. Bead tevel-ynhaz owns the evaluation.
//
// EXEMPTIONS: there are none, and there is no mechanism for one. Rule 2 holds
// on this tree with zero exemptions today. If a site is ever found where a
// field-wise assertion genuinely loses diagnostic value, the shape to add is
// an explicitly enumerated, anchored ledger compared in BOTH directions, in
// the manner of knownDuplications in internal/events/delegation_guard_test.go
// — one row per site naming the bead that owns it, with its own
// both-directions test. A blanket or pattern-shaped exemption is not
// acceptable.
//
// NOTHING HERE IS GATED ON PRIVILEGES. CI runs as UID 0, so a test guarded on
// euid would contribute zero coverage in exactly the environment that gates
// the merge.

// moduleRoot is the repository root, reached from this package directory. A test
// working directory is the directory of the package under test, and this
// package is internal/process.
const moduleRoot = "../.."

// modulePath is the module import path, from the go.mod module line.
const modulePath = "github.com/tehomio/lotan"

// processPkgDir is the directory declaring Options, relative to the module
// root, and processImportPath is what another package writes to reach it.
const (
	processPkgDir     = "internal/process"
	processImportPath = modulePath + "/" + processPkgDir
)

// envFieldName is the Options field both rules are about.
const envFieldName = "Env"

// optionsTypeName is the type name both rules key on. It is resolved through
// the import graph (goFile.optionsShape), never matched as text.
const optionsTypeName = "Options"

// environFuncName is the level-0 whole-environment source: rule 1 keys on this
// NAME rather than on a resolved os qualifier, which is what catches
// os.Environ, syscall.Environ and cmd.Environ at once (corpus row E7).
const environFuncName = "Environ"

// ---------------------------------------------------------------------------
// ANTI-VACUITY ANCHORS
//
// Both rules are green on this tree, and an empty violation list is
// indistinguishable from a walk that considered nothing. Every anchor named
// below is asserted with t.Fatalf BEFORE a single violation is inspected.
// They are ANCHORS, not the rule: none of them narrows or widens what is
// enforced, and a change that legitimately moves one is expected to move the
// anchor with it.
//
// The full set, so a reader auditing one is not chasing a number that never
// existed: A1 the module root, A2 the walk, A3 the level-0 source, A4 the
// ident and field layers, A5 the Options-construction census, A6 rule 1 zero
// violations, A7 the field census and its ambiguity verdict, A8 the method
// census, A9 the typed-expression pass, A10 rule 2 zero violations, A11 the
// two ambiguity policies still agreeing on VALUE-typed sink-2 bases. A6
// and A10 are the rules themselves and are therefore t.Errorf reports rather
// than t.Fatalf anchors; every other number is a fatal check in one of the two
// real-tree tests below.
// ---------------------------------------------------------------------------

// anchorScannedNonTestFiles is A2 for rule 1: real non-test files the walk
// must have opened. A walk that skips everything reports no violations.
var anchorScannedNonTestFiles = []string{
	"internal/cli/main.go",
	"internal/beads/beads.go",
	"internal/process/fake.go",
	"internal/worktrees/worktrees.go",
	"internal/zellij/zellij.go",
}

// anchorScannedTestFiles is A2 for rule 2, which scans test files too. Both
// named files are the ones bead tevel-m9zu6.39 converted to field-wise
// assertions; if the walk stops opening them, rule 2 stops holding the very
// sites it was written for.
var anchorScannedTestFiles = []string{
	"internal/process/fake_test.go",
	"internal/worktrees/worktrees_test.go",
}

// anchorTaintedFunc is A3: internal/zellij.environMap must come out of the
// fixpoint as a tainted FUNC, which proves level-0 detection ran on real
// source rather than on nothing.
const anchorTaintedFunc = "internal/zellij.environMap"

// anchorTaintedIdent and anchorTaintedField are A4, a two-hop chain through
// real code: environMap taints the local env inside NewCLI, and the
// composite literal &CLI{env: env} carries that into the package field key.
// If either hop stops firing, the fixpoint has broken, not the tree.
const (
	anchorTaintedIdent = "internal/zellij/zellij.go#NewCLI.env"
	anchorTaintedField = "internal/zellij.env"
)

// anchorOptionsCensusDirs is A5: the package directories that really do
// construct a process.Options today. Directories rather than line numbers,
// which rot. Together with A3 this is what makes the rule-1 zero EARNED —
// there IS a whole-environment source in this module, there ARE Options
// constructions, and they do not meet.
var anchorOptionsCensusDirs = []string{
	"internal/beads",
	"internal/github",
	"internal/limits",
	"internal/process",
	"internal/worktrees",
	"internal/zellij",
}

// anchorTypedBindingFiles is A9: files the rule-2 typing must have produced
// at least one Options-typed identifier binding from. internal/worktrees has
// the opts := runner.OptionsMatching(...) shape (the binding survives this
// bead conversion of that file — only the print call changed), and
// internal/github has the for i, opts := range runner.CallOptions shape.
// Without A9, a walk that typed nothing would report nothing.
var anchorTypedBindingFiles = []string{
	"internal/github/github_test.go",
	"internal/worktrees/worktrees_test.go",
}

// anchorUniqueOptionsField and anchorUniqueOptionsMethod are A7 and A8: the
// two module-wide censuses must resolve these names as Options-typed, or
// nothing downstream of them is typed either. anchorAmbiguousOptionsField is
// the other half of A7 and the one a future reader is most tempted to delete:
// it proves the ambiguity rule RAN rather than being dead code.
const (
	anchorUniqueOptionsField    = "CallOptions"
	anchorUniqueOptionsMethod   = "OptionsMatching"
	anchorAmbiguousOptionsField = optionsTypeName
)

// printerNames is the fixed set rule 2 treats as a formatting or printing
// call, matched on the SELECTED identifier regardless of receiver. Both
// directions of error are stated in the header.
var printerNames = map[string]bool{
	"Errorf": true, "Fatalf": true, "Logf": true, "Skipf": true,
	"Panicf": true, "Sprintf": true, "Printf": true, "Fprintf": true,
	"Sprint": true, "Sprintln": true, "Print": true, "Println": true,
	"Fprint": true, "Fprintln": true, "Error": true, "Fatal": true,
	"Log": true, "Skip": true, "Panic": true,
}

// optShape is how much of an Options an expression or a declared type is: not
// one at all, one VALUE (Options or *Options), or MANY of them (a slice, an
// array, or a map whose value type is one). The many arm is not decoration —
// it is what makes runner.CallOptions[0] an Options while runner.CallOptions
// is many of them, and both are violations. Map and slice share one arm
// because rule 2 treats them identically: indexing either yields a value, and
// ranging over either binds one.
type optShape int

const (
	shapeNone optShape = iota
	shapeValue
	shapeMany
)

// violation is one source position a rule rejects.
type violation struct {
	rule int
	file string
	line int
	ref  string
	why  string
	fix  string
}

// key is the comparable form the synthetic corpus asserts on: the rule, the
// file, and the offending expression as written. Line numbers are left out
// deliberately — a corpus row that pinned them would fail on an edit to the
// fixture above it rather than on a change to the guard.
func (v violation) key() string {
	return "R" + strconv.Itoa(v.rule) + " " + v.file + ":" + v.ref
}

// binding is one identifier the rule-2 typing decided is Options-shaped,
// reported so A9 can assert the typing really ran on real source.
type binding struct {
	file string
	line int
	name string
}

// goFile is one parsed .go file plus the import facts both rules need: which
// qualifiers in THIS file name the process package, and which directory each
// qualifier resolves to for taint purposes.
type goFile struct {
	path         string // slash path relative to the module root
	dir          string // its package directory
	isTest       bool
	fset         *token.FileSet
	parsed       *ast.File
	pkgName      string
	importDirs   map[string]string // qualifier -> module-relative dir
	importExtern map[string]bool   // qualifier -> imported from outside this module
	processQuals map[string]bool   // qualifiers binding processImportPath
	selfProcess  bool              // this file IS package process, so bare Options is it
}

// line is the 1-based line of pos in this file.
func (f *goFile) line(pos token.Pos) int {
	return f.fset.Position(pos).Line
}

// optionsShape classifies a TYPE EXPRESSION as written in this file. A bare
// Options counts only inside package process itself; anywhere else it must be
// qualified by an identifier this file binds to the process import path, so
// another package own type named Options is correctly not one of ours.
func (f *goFile) optionsShape(e ast.Expr) optShape {
	switch x := e.(type) {
	case nil:
		return shapeNone
	case *ast.StarExpr:
		return f.optionsShape(x.X)
	case *ast.ParenExpr:
		return f.optionsShape(x.X)
	case *ast.ArrayType:
		if f.optionsShape(x.Elt) == shapeValue {
			return shapeMany
		}
		return shapeNone
	case *ast.MapType:
		if f.optionsShape(x.Value) == shapeValue {
			return shapeMany
		}
		return shapeNone
	case *ast.Ident:
		if f.selfProcess && x.Name == optionsTypeName {
			return shapeValue
		}
		return shapeNone
	case *ast.SelectorExpr:
		q, ok := x.X.(*ast.Ident)
		if ok && f.processQuals[q.Name] && x.Sel.Name == optionsTypeName {
			return shapeValue
		}
		return shapeNone
	}
	return shapeNone
}

// isSkippedDir reports whether the directory p, named name, is excluded from
// the walk. The name set is the one the go tool itself excludes from ./...:
// testdata, vendor, and anything starting with a dot or an underscore. vendor
// is in the set because third-party source is not this module to police. A
// nested git checkout is skipped whatever its name
// (containment.IsNestedCheckout, corpus row N8), for the same reason: its
// source belongs to another checkout.
func isSkippedDir(fsys fs.FS, p, name string) bool {
	return name == "testdata" || name == "vendor" ||
		strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		containment.IsNestedCheckout(fsys, p)
}

// parseGoFile reads file from fsys and parses it into fset. Mode 0 skips
// comments, which is the cheaper parse; it is NOT what makes prose invisible
// to either rule — the node filters are. A comment contributes no
// *ast.CallExpr and no *ast.KeyValueExpr under any mode.
func parseGoFile(t *testing.T, fsys fs.FS, file string, fset *token.FileSet) *ast.File {
	t.Helper()
	src, err := fs.ReadFile(fsys, file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	parsed, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	return parsed
}

// moduleFiles walks fsys and parses every .go file outside a skipped
// directory, in sorted path order, then resolves each file import qualifiers
// against the package clauses actually parsed — a directory base name is not
// reliably the package name it declares.
func moduleFiles(t *testing.T, fsys fs.FS) []*goFile {
	t.Helper()
	paths := goFilePaths(t, fsys)

	// PASS ONE: parse every file and record the package clause each directory
	// declares. PASS TWO, below, resolves import qualifiers — it has to come
	// second because an unaliased import binds the CLAUSE of a package whose
	// files may not have been parsed yet when the importing file is read.
	files := make([]*goFile, 0, len(paths))
	pkgNames := map[string]string{}
	for _, p := range paths {
		fset := token.NewFileSet()
		parsed := parseGoFile(t, fsys, p, fset)
		dir := path.Dir(p)
		f := &goFile{
			path:         p,
			dir:          dir,
			isTest:       strings.HasSuffix(p, "_test.go"),
			fset:         fset,
			parsed:       parsed,
			pkgName:      parsed.Name.Name,
			importDirs:   map[string]string{},
			importExtern: map[string]bool{},
			processQuals: map[string]bool{},
			selfProcess:  dir == processPkgDir,
		}
		if _, seen := pkgNames[dir]; !seen || !f.isTest {
			pkgNames[dir] = strings.TrimSuffix(parsed.Name.Name, "_test")
		}
		files = append(files, f)
	}
	for _, f := range files {
		resolveImports(f, pkgNames)
	}
	return files
}

// goFilePaths walks fsys and returns the sorted slash path of every .go file
// outside a skipped directory.
func goFilePaths(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	var paths []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && isSkippedDir(fsys, p, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", moduleRoot, err)
	}
	sort.Strings(paths)
	return paths
}

// importFact is everything one import spec binds, decoded in one place so
// resolveImports only has to record it.
type importFact struct {
	qualifier string // the identifier this import binds in the importing file
	dir       string // module-relative directory of the imported package
	path      string // the import path as written, unquoted
	internal  bool   // whether that path is inside this module
}

// importFacts decodes one import spec. It reports ok=false for an import that
// binds no usable qualifier: an unparsable path, a blank import, or a dot
// import, whose symbols arrive unqualified and which this guard therefore
// cannot resolve.
func importFacts(imp *ast.ImportSpec, pkgNames map[string]string) (importFact, bool) {
	unquoted, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		return importFact{}, false
	}
	fact := importFact{
		path:     unquoted,
		dir:      ".",
		internal: unquoted == modulePath || strings.HasPrefix(unquoted, modulePath+"/"),
	}
	if fact.internal && unquoted != modulePath {
		fact.dir = strings.TrimPrefix(unquoted, modulePath+"/")
	}
	fact.qualifier = importQualifier(imp, fact, pkgNames)
	if fact.qualifier == "" || fact.qualifier == "_" || fact.qualifier == "." {
		return importFact{}, false
	}
	return fact, true
}

// importQualifier is the identifier an import binds: its alias when it has
// one, and otherwise the imported package CLAUSE. The clause is why pkgNames
// is threaded in rather than guessed from the directory base — a directory
// name is not reliably the package name it declares, and guessing turns that
// case into a silent false negative.
func importQualifier(imp *ast.ImportSpec, fact importFact, pkgNames map[string]string) string {
	if imp.Name != nil {
		return imp.Name.Name
	}
	if !fact.internal {
		return path.Base(fact.path)
	}
	if name, ok := pkgNames[fact.dir]; ok {
		return name
	}
	return path.Base(fact.dir)
}

// resolveImports fills in a file qualifier maps from its import list.
func resolveImports(f *goFile, pkgNames map[string]string) {
	for _, imp := range f.parsed.Imports {
		fact, ok := importFacts(imp, pkgNames)
		if !ok {
			continue
		}
		if fact.internal {
			f.importDirs[fact.qualifier] = fact.dir
		} else {
			f.importExtern[fact.qualifier] = true
		}
		if fact.path == processImportPath {
			f.processQuals[fact.qualifier] = true
		}
	}
}

// ---------------------------------------------------------------------------
// RULE 1 — taint
// ---------------------------------------------------------------------------

// taintState is the joint fixpoint of rule 1, over NON-TEST files only.
//
//   - funcs is keyed dir.Name, a method by its name within its directory.
//   - idents is keyed scope.Name, where a scope is either file#FuncName for
//     anything a function binds or dir#pkg for a package-level var.
//   - fields is keyed dir.FieldName, PACKAGE-scoped deliberately: a field is
//     tainted by what its own package assigns to it, and a receiver type is
//     not syntactically resolvable.
type taintState struct {
	funcs  map[string]bool
	idents map[string]bool
	fields map[string]bool
}

func newTaintState() *taintState {
	return &taintState{
		funcs:  map[string]bool{},
		idents: map[string]bool{},
		fields: map[string]bool{},
	}
}

func (ts *taintState) size() int {
	return len(ts.funcs) + len(ts.idents) + len(ts.fields)
}

// pkgScope is the ident scope of a package-level declaration.
func pkgScope(dir string) string { return dir + "#pkg" }

// funcScope is the ident scope of one function body. Keyed by name rather
// than by position so an anchor can name it (see anchorTaintedIdent); two
// same-named declarations in one file therefore share a scope, which
// over-reports and is stated in the header.
func funcScope(f *goFile, name string) string { return f.path + "#" + name }

// isLevelZeroSource reports whether call is a WHOLE-ENVIRONMENT source: a
// zero-argument call to anything named Environ. Keying on the name rather
// than on a resolved os qualifier is what covers os.Environ, syscall.Environ
// and cmd.Environ at once, with no alias blind spot (corpus row E7).
func isLevelZeroSource(call *ast.CallExpr) bool {
	if len(call.Args) != 0 {
		return false
	}
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name == environFuncName
	case *ast.SelectorExpr:
		return fn.Sel.Name == environFuncName
	}
	return false
}

// calleeKey resolves a call target to a taintState.funcs key. A qualified
// call goes through this file import binding; a bare call, and a qualified
// call whose qualifier is NOT an import (so: a method call on a receiver),
// resolve against the caller own directory. An external-module qualifier
// resolves to nothing, since third-party code is not walked.
func calleeKey(f *goFile, fun ast.Expr) string {
	switch fn := fun.(type) {
	case *ast.Ident:
		return f.dir + "." + fn.Name
	case *ast.SelectorExpr:
		if q, ok := fn.X.(*ast.Ident); ok {
			if dir, internal := f.importDirs[q.Name]; internal {
				return dir + "." + fn.Sel.Name
			}
			if f.importExtern[q.Name] {
				return ""
			}
		}
		return f.dir + "." + fn.Sel.Name
	}
	return ""
}

// tainted reports whether any node under n reads a whole environment: a
// level-0 call, a call to a tainted func, a read of a tainted ident, or a
// selector on a tainted field of this file own package.
func (ts *taintState) tainted(f *goFile, scope string, n ast.Node) bool {
	if n == nil {
		return false
	}
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found {
			return false
		}
		switch x := node.(type) {
		case *ast.CallExpr:
			if isLevelZeroSource(x) {
				found = true
			} else if key := calleeKey(f, x.Fun); key != "" && ts.funcs[key] {
				found = true
			}
		case *ast.SelectorExpr:
			if ts.fields[f.dir+"."+x.Sel.Name] {
				found = true
			}
		case *ast.Ident:
			if ts.identTainted(f, scope, x.Name) {
				found = true
			}
		}
		return !found
	})
	return found
}

// identTainted consults the function scope first and the package scope
// second, so a local shadowing a package-level var is not mistaken for it in
// the safe direction only.
func (ts *taintState) identTainted(f *goFile, scope string, name string) bool {
	return ts.idents[scope+"."+name] || ts.idents[pkgScope(f.dir)+"."+name]
}

func (ts *taintState) markIdent(scope string, e ast.Expr) {
	if id, ok := e.(*ast.Ident); ok && id.Name != "_" {
		ts.idents[scope+"."+id.Name] = true
	}
}

// observeAssign propagates taint across one assignment, to a local name or to
// a field of this package.
func (ts *taintState) observeAssign(f *goFile, scope string, a *ast.AssignStmt) {
	for i, lhs := range a.Lhs {
		rhs := pairedRHS(a, i)
		if rhs == nil || !ts.tainted(f, scope, rhs) {
			continue
		}
		ts.markTarget(f, scope, lhs)
	}
}

// markTarget taints whatever an assignment writes THROUGH, not just what it
// writes to. The recursive arms are the load-bearing half: dst[k] = v writes
// into dst, and *p = v writes into p, so a value that reaches either has
// reached the base. Without them taint dies inside a map-build — and a
// map-build is precisely how an env copy-with-addition is written in Go, since
// Go has no map spread. internal/zellij.environMap is
// written in exactly that shape (out[key] = value inside a range over
// os.Environ), which is why corpus row E8 exists and why no anchor caught the
// gap: environMap is tainted anyway by CONTAINING the level-0 call, so every
// anchor was satisfied through a path that routed around this arm.
func (ts *taintState) markTarget(f *goFile, scope string, lhs ast.Expr) {
	switch target := lhs.(type) {
	case *ast.Ident:
		ts.markIdent(scope, target)
	case *ast.SelectorExpr:
		ts.fields[f.dir+"."+target.Sel.Name] = true
	case *ast.IndexExpr:
		ts.markTarget(f, scope, target.X)
	case *ast.StarExpr:
		ts.markTarget(f, scope, target.X)
	case *ast.ParenExpr:
		ts.markTarget(f, scope, target.X)
	}
}

// pairedRHS is the right-hand expression that feeds Lhs[i]: the matching one
// when the arities agree, and the single one when a multi-value call feeds
// several names.
func pairedRHS(a *ast.AssignStmt, i int) ast.Expr {
	if len(a.Rhs) == len(a.Lhs) {
		return a.Rhs[i]
	}
	if len(a.Rhs) == 1 {
		return a.Rhs[0]
	}
	return nil
}

// observeValueSpec propagates taint across a var or const declaration.
func (ts *taintState) observeValueSpec(f *goFile, scope string, spec *ast.ValueSpec) {
	for i, name := range spec.Names {
		var value ast.Expr
		switch {
		case len(spec.Values) == len(spec.Names):
			value = spec.Values[i]
		case len(spec.Values) == 1:
			value = spec.Values[0]
		}
		if value != nil && ts.tainted(f, scope, value) {
			ts.markIdent(scope, name)
		}
	}
}

// observeCompositeLit seeds the FIELD layer: &CLI{env: env} is how a whole
// environment gets from a local into a package field. Only an unqualified
// composite-literal type is seeded, since a qualified one belongs to another
// package and this key is directory-scoped.
func (ts *taintState) observeCompositeLit(f *goFile, scope string, lit *ast.CompositeLit) {
	if _, qualified := lit.Type.(*ast.SelectorExpr); qualified {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if ok && ts.tainted(f, scope, kv.Value) {
			ts.fields[f.dir+"."+key.Name] = true
		}
	}
}

// observeScope walks one function body or package-level declaration,
// propagating taint into idents and fields.
func (ts *taintState) observeScope(f *goFile, scope string, n ast.Node) {
	ast.Inspect(n, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.AssignStmt:
			ts.observeAssign(f, scope, x)
		case *ast.ValueSpec:
			ts.observeValueSpec(f, scope, x)
		case *ast.RangeStmt:
			if ts.tainted(f, scope, x.X) {
				ts.markIdent(scope, x.Key)
				ts.markIdent(scope, x.Value)
			}
		case *ast.CompositeLit:
			ts.observeCompositeLit(f, scope, x)
		}
		return true
	})
}

// computeTaint is the joint fixpoint, iterated until no set grows. One pass
// is not enough and that is not a theoretical concern: a helper two hops from
// the source (corpus row E5) is only reached on the third pass when the
// declarations are ordered against it.
func computeTaint(files []*goFile) *taintState {
	ts := newTaintState()
	for {
		before := ts.size()
		for _, f := range files {
			if !f.isTest {
				ts.observeFile(f)
			}
		}
		if ts.size() == before {
			return ts
		}
	}
}

// observeFile runs ONE pass of the taint relation over one non-test file: it
// grows the three sets by whatever this file now shows, given everything
// learned so far. It is deliberately not idempotent-in-one-call — reaching the
// fixpoint is computeTaint job, and keeping the two apart is what lets the loop
// above read as a fixpoint rather than as four nested levels of bookkeeping.
func (ts *taintState) observeFile(f *goFile) {
	for _, decl := range f.parsed.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			scope := funcScope(f, d.Name.Name)
			ts.observeScope(f, scope, d.Body)
			if ts.tainted(f, scope, d.Body) {
				ts.funcs[f.dir+"."+d.Name.Name] = true
			}
		case *ast.GenDecl:
			ts.observeScope(f, pkgScope(f.dir), d)
		}
	}
}

// ---------------------------------------------------------------------------
// RULE 1 — sinks
// ---------------------------------------------------------------------------

// envSinkViolations reports SINK 1 for one composite literal: the Env element
// of an Options literal, or of an element of an Options-slice literal.
func envSinkViolations(f *goFile, ts *taintState, scope string, lit *ast.CompositeLit) []violation {
	switch f.optionsShape(lit.Type) {
	case shapeValue:
		return envKeyViolations(f, ts, scope, lit)
	case shapeMany:
		var out []violation
		for _, elt := range lit.Elts {
			inner, ok := elt.(*ast.CompositeLit)
			if ok && inner.Type == nil {
				out = append(out, envKeyViolations(f, ts, scope, inner)...)
			}
		}
		return out
	case shapeNone:
	}
	return nil
}

// envKeyViolations reports the Env: elements of one Options literal whose
// value is tainted.
func envKeyViolations(f *goFile, ts *taintState, scope string, lit *ast.CompositeLit) []violation {
	var out []violation
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != envFieldName || !ts.tainted(f, scope, kv.Value) {
			continue
		}
		out = append(out, violation{
			rule: 1,
			file: f.path,
			line: f.line(kv.Pos()),
			ref:  envFieldName,
			why:  "a whole-environment source reaches this process.Options " + envFieldName + " field",
			fix:  rule1Fix,
		})
	}
	return out
}

// rule1Fix is the remedy for every rule-1 violation, and it is the shape bead
// tevel-m9zu6.6 prescribes rather than a ban on populating Env.
const rule1Fix = "take an EXPLICIT env from the caller and pass that (a per-call addition on top of it is fine); do not let os.Environ or anything wrapping it reach a Runner"

// assignSinkViolations reports SINK 2: x.Env = <tainted> where x is a name the
// enclosing function binds to an Options VALUE.
//
// The base is typed by the same scopeTyper MACHINERY rule 2 uses, deliberately.
// An earlier spelling recognised only a composite literal, which left
// opts := base(); opts.Env = ... unreported even though rule 2 already knew how
// to type a call result — one file deriving the same fact two ways, with the
// weaker derivation silently governing the more important rule. So anything
// rule 2 can type, sink 2 can stand on: a var declaration, a parameter, a
// receiver, a composite literal, an Options-typed field, or a call. Corpus row
// E9 is the call form, E6 the var form.
//
// IT DOES NOT SHARE RULE 2 VERDICTS, and that is the whole point of
// censusVerdicts having two maps. The converse of the sentence above is the
// dangerous half: anything rule 2 REFUSES to type, for rule 2 own unrelated
// reasons, sink 2 would lose too. Rule 2 refuses an AMBIGUOUS name, so an
// unrelated Build() string in some other package would have silently hidden a
// genuine taint-into-Env here. Sink 2 therefore consumes the PERMISSIVE map.
// Row E11 pins both what that buys and what it costs, and it is the row a
// future change to rule 2 ambiguity handling will trip over.
//
// The base must still be an IDENT. An Options reached through a selector —
// s.opts.Env = env — remains the accepted false negative named in the header.
func assignSinkViolations(f *goFile, ts *taintState, scope string, typer *scopeTyper, a *ast.AssignStmt) []violation {
	var out []violation
	for i, lhs := range a.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != envFieldName {
			continue
		}
		base, ok := sel.X.(*ast.Ident)
		if !ok || typer.idents[base.Name] != shapeValue {
			continue
		}
		rhs := pairedRHS(a, i)
		if rhs == nil || !ts.tainted(f, scope, rhs) {
			continue
		}
		out = append(out, violation{
			rule: 1,
			file: f.path,
			line: f.line(sel.Pos()),
			ref:  base.Name + "." + envFieldName,
			why:  "a whole-environment source is assigned to this process.Options " + envFieldName + " field",
			fix:  rule1Fix,
		})
	}
	return out
}

// optionsConstructionDirs counts, per package directory, the process.Options
// composite literals a NON-TEST file constructs. It is the A5 census anchor,
// NOT the rule: nothing is reported because of it.
func optionsConstructionDirs(files []*goFile) map[string]int {
	dirs := map[string]int{}
	for _, f := range files {
		if f.isTest {
			continue
		}
		ast.Inspect(f.parsed, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok && f.optionsShape(lit.Type) != shapeNone {
				dirs[f.dir]++
			}
			return true
		})
	}
	return dirs
}

// ---------------------------------------------------------------------------
// RULE 2 — the module-wide type censuses
// ---------------------------------------------------------------------------

// nameCensus is one module-wide name census: every shape each declaration of
// a given name was written with. It is a map from a name to the SET of shapes
// seen, because the verdict depends on the whole set and not on the last one.
type nameCensus map[string]map[optShape]bool

func (c nameCensus) record(name string, shape optShape) {
	if c[name] == nil {
		c[name] = map[optShape]bool{}
	}
	c[name][shape] = true
}

// censusVerdicts is one name census resolved TWO ways, because the two rules
// need different answers to the same ambiguity and coupling them once already
// cost a real hole (see the note on assignSinkViolations).
//
//   - unique: every declaration of the name in the module is Options-shaped.
//     This is what RULE 2 consumes.
//   - ambiguous: some declarations are and some are not. Anchored by A7,
//     because a rule that never finds an ambiguous name has stopped applying
//     the ambiguity rule at all.
//   - permissive: at least one declaration is Options-shaped. This is what
//     RULE 1 sink 2 consumes.
type censusVerdicts struct {
	unique     map[string]optShape
	ambiguous  map[string]bool
	permissive map[string]optShape
}

// verdicts resolves a census into all three sets.
//
// THE AMBIGUITY RULE, and why only one rule pays for it. Field and method
// names are module-wide keys because a receiver type cannot be resolved
// syntactically. RULE 2 reports on the NAME ALONE, so it must refuse an
// ambiguous name or it goes red on correct code — the collision is live and
// measured, and the header names it. RULE 1 sink 2 reports only when the
// field is named Env AND the right-hand side carries a whole-environment
// source; that conjunction supplies the specificity the ambiguity rule buys
// for rule 2, so paying for it twice would trade a real leak for a risk sink
// 2 has already priced in another way. Corpus row E11 holds both halves of
// that trade. A name with no Options-shaped declaration at all is in none of
// the three sets.
func (c nameCensus) verdicts() censusVerdicts {
	typed := map[string]optShape{}
	ambiguous := map[string]bool{}
	permissive := map[string]optShape{}
	for name, shapes := range c {
		seen, distinct := resolveShape(shapes)
		if distinct == 0 {
			continue
		}
		permissive[name] = seen
		if distinct > 1 || shapes[shapeNone] {
			ambiguous[name] = true
			continue
		}
		typed[name] = seen
	}
	return censusVerdicts{unique: typed, ambiguous: ambiguous, permissive: permissive}
}

// shapePrecedence is the order resolveShape considers the non-none shapes in,
// and it is an ORDER rather than a map range on purpose.
//
// Go randomizes map iteration, so reading "whichever non-none shape came out
// last" made both consumers of the permissive verdict nondeterministic for any
// name carrying two distinct Options shapes: anchor A11 became a flaky
// t.Fatalf, and — the worse half — on the runs where the coin landed the other
// way it passed silently, hiding the leak it exists to detect. Rule 1
// sink 2 types its base off the same map, so a leak could be reported on one
// CI run and not the next. No in-tree name has two distinct non-none shapes
// today, which is why nothing was flapping; the shape arrives the first time a
// second Options-shaped declaration of an existing name lands.
//
// shapeValue comes FIRST because both consumers are specified to be loud.
// Sink 2 fires only on a shapeValue base, and A11 fatals only when permissive
// says shapeValue where strict does not — so preferring shapeValue is the
// choice that reports the leak and trips the anchor, and preferring shapeMany
// is the choice that stays quiet. For a guard whose whole purpose is to fail
// noisily on an ambiguous case, quiet is the wrong tie-break.
var shapePrecedence = []optShape{shapeValue, shapeMany}

// resolveShape picks one name shape out of the set of shapes its declarations
// were written with, and reports how many DISTINCT non-none shapes it saw so
// the caller can tell a unique verdict from an ambiguous one.
func resolveShape(shapes map[optShape]bool) (optShape, int) {
	var seen optShape
	distinct := 0
	for _, shape := range shapePrecedence {
		if !shapes[shape] {
			continue
		}
		if distinct == 0 {
			seen = shape
		}
		distinct++
	}
	return seen, distinct
}

// fieldCensus records every STRUCT field declaration in the module by name.
func fieldCensus(files []*goFile) nameCensus {
	census := nameCensus{}
	for _, f := range files {
		ast.Inspect(f.parsed, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok || st.Fields == nil {
				return true
			}
			for _, field := range st.Fields.List {
				shape := f.optionsShape(field.Type)
				for _, name := range field.Names {
					census.record(name.Name, shape)
				}
			}
			return true
		})
	}
	return census
}

// methodCensus records the RESULT shape of every function, method and
// interface method in the module, by name, taking the shape of the FIRST
// result. That covers (process.Options, error), which a single-result rule
// would leave untyped, and it pairs with scopeTyper.bindAssign: when one call
// feeds several names, only the first name takes this shape.
//
// Recording shapeNone for a name is NOT a conservative choice, and it must not
// be read as one. An untyped name is an UNREPORTED name — the permissive
// direction — because a shapeNone declaration makes the name ambiguous under
// verdicts and ambiguity means the guard stays quiet. It is the price of a
// name-keyed census over a module whose receiver types cannot be resolved
// syntactically, not a safety margin.
//
// Package-level functions are in the same census as methods on purpose: both
// are reached as qualifier.Name at a call site, and one census with one
// ambiguity rule is simpler than two that have to agree.
func methodCensus(files []*goFile) nameCensus {
	census := nameCensus{}
	for _, f := range files {
		record := func(name string, results *ast.FieldList) {
			shape := shapeNone
			if results != nil && len(results.List) > 0 {
				shape = f.optionsShape(results.List[0].Type)
			}
			census.record(name, shape)
		}
		for _, decl := range f.parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Type != nil {
				record(fn.Name.Name, fn.Type.Results)
			}
		}
		ast.Inspect(f.parsed, func(n ast.Node) bool {
			iface, ok := n.(*ast.InterfaceType)
			if !ok || iface.Methods == nil {
				return true
			}
			for _, method := range iface.Methods.List {
				sig, ok := method.Type.(*ast.FuncType)
				if !ok {
					continue
				}
				for _, name := range method.Names {
					record(name.Name, sig.Results)
				}
			}
			return true
		})
	}
	return census
}

// ---------------------------------------------------------------------------
// RULE 2 — function-scoped identifier typing
// ---------------------------------------------------------------------------

// scopeTyper types the identifiers of ONE function (or of one package-level
// declaration, with an empty ident map). Typing is function-scoped, which is
// both more accurate and what keeps generic names like want and opts usable
// across a package — see corpus row G5.
type scopeTyper struct {
	file     *goFile
	fields   map[string]optShape
	methods  map[string]optShape
	idents   map[string]optShape
	bindings []binding
}

func newScopeTyper(f *goFile, fields, methods map[string]optShape) *scopeTyper {
	return &scopeTyper{
		file:    f,
		fields:  fields,
		methods: methods,
		idents:  map[string]optShape{},
	}
}

// bind records what one identifier is bound to. THE FIRST BINDING IN A
// FUNCTION WINS: a name shadowed later by a different type — block-scoped
// shadowing is the compilable way to write that inside one function — is not
// retyped by the shadow. That is the function-local half of the ambiguity
// rule, pinned by corpus row G8, and it is what makes the enclosing function
// the unit of typing rather than the file.
func (st *scopeTyper) bind(e ast.Expr, shape optShape) {
	id, ok := e.(*ast.Ident)
	if !ok || id.Name == "_" {
		return
	}
	if _, seen := st.idents[id.Name]; seen {
		return
	}
	st.idents[id.Name] = shape
	if shape != shapeNone {
		st.bindings = append(st.bindings, binding{
			file: st.file.path,
			line: st.file.line(id.Pos()),
			name: id.Name,
		})
	}
}

func (st *scopeTyper) bindFieldList(list *ast.FieldList) {
	if list == nil {
		return
	}
	for _, field := range list.List {
		shape := st.file.optionsShape(field.Type)
		for _, name := range field.Names {
			st.bind(name, shape)
		}
	}
}

// shapeOf types one EXPRESSION. Every arm is derived — a composite literal
// from its own type, a selector from the field census, a call from the method
// census, an index from the slice it indexes, an identifier from this
// function bindings. No type name and no symbol name is hard-coded here; that
// is what makes runner.OptionsMatching(...) Options-typed without this file
// ever naming it.
func (st *scopeTyper) shapeOf(e ast.Expr) optShape {
	switch x := e.(type) {
	case nil:
		return shapeNone
	case *ast.ParenExpr:
		return st.shapeOf(x.X)
	case *ast.StarExpr:
		return st.shapeOf(x.X)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return st.shapeOf(x.X)
		}
		return shapeNone
	case *ast.CompositeLit:
		return st.file.optionsShape(x.Type)
	case *ast.TypeAssertExpr:
		return st.file.optionsShape(x.Type)
	case *ast.SelectorExpr:
		return st.fields[x.Sel.Name]
	case *ast.CallExpr:
		return st.methods[calleeName(x.Fun)]
	case *ast.IndexExpr:
		if st.shapeOf(x.X) == shapeMany {
			return shapeValue
		}
		return shapeNone
	case *ast.Ident:
		return st.idents[x.Name]
	}
	return shapeNone
}

// calleeName is the name a call selects, or the empty string when the callee
// is not a plain identifier or selector.
func calleeName(fun ast.Expr) string {
	switch fn := fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// typeScope walks one declaration in source order, binding every identifier a
// param, result, receiver, var, short declaration, assignment or range clause
// introduces. A single pre-order pass is enough for straight-line code, which
// is what test bodies are.
func (st *scopeTyper) typeScope(decl ast.Decl) {
	if fn, ok := decl.(*ast.FuncDecl); ok {
		st.bindFieldList(fn.Recv)
		if fn.Type != nil {
			st.bindFieldList(fn.Type.Params)
			st.bindFieldList(fn.Type.Results)
		}
	}
	ast.Inspect(decl, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			if x.Type != nil {
				st.bindFieldList(x.Type.Params)
				st.bindFieldList(x.Type.Results)
			}
		case *ast.ValueSpec:
			st.typeValueSpec(x)
		case *ast.AssignStmt:
			st.bindAssign(x)
		case *ast.RangeStmt:
			st.bind(x.Key, shapeNone)
			if st.shapeOf(x.X) == shapeMany {
				st.bind(x.Value, shapeValue)
			} else {
				st.bind(x.Value, shapeNone)
			}
		}
		return true
	})
}

// bindAssign binds the left-hand names of one assignment. When the arities
// agree the pairing is direct; when ONE call feeds SEVERAL names, only the
// first name takes the call result shape (methodCensus records the first
// result) and the rest are bound untyped. Binding every name to the call shape
// instead would type the err of opts, err := b.Build() as an Options and
// report a printed error — see corpus row F10, which prints both.
func (st *scopeTyper) bindAssign(a *ast.AssignStmt) {
	if len(a.Lhs) == len(a.Rhs) {
		for i, lhs := range a.Lhs {
			st.bind(lhs, st.shapeOf(a.Rhs[i]))
		}
		return
	}
	for i, lhs := range a.Lhs {
		if i == 0 && len(a.Rhs) == 1 {
			st.bind(lhs, st.shapeOf(a.Rhs[0]))
			continue
		}
		st.bind(lhs, shapeNone)
	}
}

// typeValueSpec binds a var or const declaration, preferring its written type
// over the shape of its value.
func (st *scopeTyper) typeValueSpec(spec *ast.ValueSpec) {
	declared := st.file.optionsShape(spec.Type)
	for i, name := range spec.Names {
		if spec.Type != nil {
			st.bind(name, declared)
			continue
		}
		switch {
		case len(spec.Values) == len(spec.Names):
			st.bind(name, st.shapeOf(spec.Values[i]))
		case len(spec.Values) == 1:
			st.bind(name, st.shapeOf(spec.Values[0]))
		default:
			st.bind(name, shapeNone)
		}
	}
}

// ---------------------------------------------------------------------------
// RULE 2 — the print-call scan
// ---------------------------------------------------------------------------

// isPrintingCall reports whether call selects one of printerNames.
func isPrintingCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && printerNames[sel.Sel.Name]
}

// printViolations reports every whole Options value passed as a TOP-LEVEL
// argument to one printing call. Sub-expressions are deliberately not
// inspected: len(opts) is an int and opts[0].Cwd is a string, and both must
// stay quiet (corpus rows G1 and G2).
func printViolations(f *goFile, st *scopeTyper, call *ast.CallExpr) []violation {
	if !isPrintingCall(call) {
		return nil
	}
	var out []violation
	for _, arg := range call.Args {
		if st.shapeOf(arg) == shapeNone {
			continue
		}
		out = append(out, violation{
			rule: 2,
			file: f.path,
			line: f.line(arg.Pos()),
			ref:  renderExpr(arg),
			why:  "passes a whole process.Options value to a printing call, which renders every field including " + envFieldName,
			fix:  rule2Fix,
		})
	}
	return out
}

// fileViolations runs BOTH rules over one file, one declaration at a time, on
// a single identifier-typing pass per declaration. Rule 1 additionally
// consumes the taint fixpoint and is skipped entirely for a _test.go file;
// rule 2 sees every file.
func fileViolations(f *goFile, ts *taintState, fields, methods censusVerdicts) ([]violation, []binding) {
	var out []violation
	var bindings []binding
	for _, decl := range f.parsed.Decls {
		st := newScopeTyper(f, fields.unique, methods.unique)
		st.typeScope(decl)
		bindings = append(bindings, st.bindings...)
		scope := pkgScope(f.dir)
		if fn, ok := decl.(*ast.FuncDecl); ok {
			scope = funcScope(f, fn.Name.Name)
		}
		// Rule 1 sink 2 types its base off the PERMISSIVE verdicts, so an
		// ambiguity rule 2 needs does not blind rule 1 (see
		// assignSinkViolations and corpus row E11). Built only for a non-test
		// file, since rule 1 does not scan tests at all.
		var base *scopeTyper
		if !f.isTest {
			base = newScopeTyper(f, fields.permissive, methods.permissive)
			base.typeScope(decl)
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				if !f.isTest {
					out = append(out, envSinkViolations(f, ts, scope, x)...)
				}
			case *ast.AssignStmt:
				if !f.isTest {
					out = append(out, assignSinkViolations(f, ts, scope, base, x)...)
				}
			case *ast.CallExpr:
				out = append(out, printViolations(f, st, x)...)
			}
			return true
		})
	}
	return out, bindings
}

// rule2Fix is the remedy for every rule-2 violation.
const rule2Fix = "assert and print the fields you mean (Cwd, NoCheck, Timeout) one at a time; never hand a whole Options or []Options to a printer"

// renderExpr is a small, stable rendering of an expression, used as the
// corpus comparison key.
//
// The better fix is go/printer, which is TOTAL over every ast.Expr and would
// kill the default arm by construction — roughly five lines against these
// twenty-eight, and no kind set to drift. Deferred rather than rejected: it
// rewrites the want key of all forty-five corpus rows on a file already past
// adversarial verification, which is a change to make deliberately and not as
// a rider. Bead tevel-wsl70 owns it.
func renderExpr(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return renderExpr(x.X) + "." + x.Sel.Name
	case *ast.IndexExpr:
		return renderExpr(x.X) + "[i]"
	case *ast.CallExpr:
		return renderExpr(x.Fun) + "(...)"
	case *ast.CompositeLit:
		if x.Type == nil {
			return "{...}"
		}
		return renderExpr(x.Type) + "{...}"
	case *ast.ArrayType:
		return "[]" + renderExpr(x.Elt)
	case *ast.StarExpr:
		return "*" + renderExpr(x.X)
	case *ast.ParenExpr:
		return "(" + renderExpr(x.X) + ")"
	case *ast.UnaryExpr:
		return x.Op.String() + renderExpr(x.X)
	case *ast.BasicLit:
		return x.Value
	case *ast.TypeAssertExpr:
		return renderExpr(x.X) + ".(" + renderExpr(x.Type) + ")"
	}
	// The default names the NODE KIND rather than a bare sentinel. renderExpr
	// kinds have to track scopeOf typed kinds, and they had already drifted
	// once: shapeOf typed a TypeAssertExpr while renderExpr did not render
	// one, so a genuine violation reported the useless ref "expr". A default
	// that identifies itself turns the next such drift into a legible report
	// instead of an anonymous one. It is a TYPE name, never operand content.
	return fmt.Sprintf("%T", e)
}

// ---------------------------------------------------------------------------
// THE SCAN
// ---------------------------------------------------------------------------

// scanResult is one scanModule run: everything the two rules found, plus
// everything the anti-vacuity anchors need to prove the walk, the fixpoint
// and the censuses actually ran on real source.
type scanResult struct {
	scanned        []string
	scannedNonTest []string
	taint          *taintState
	optionsDirs    map[string]int
	fields         censusVerdicts
	methods        censusVerdicts
	typedBindings  []binding
	violations     []violation
}

// rule returns just the violations of one rule, in file then line order.
func (r scanResult) rule(n int) []violation {
	var out []violation
	for _, v := range r.violations {
		if v.rule == n {
			out = append(out, v)
		}
	}
	return out
}

// scanModule walks fsys once, parses each .go file once, and runs both rules
// over that shared parse.
//
// One walk and one parse, two rules, because both turn on the same question —
// which expression here is a process.Options — and both need the same
// qualifier resolution to answer it. The rules themselves stay independent:
// rule 1 consumes the taint fixpoint over non-test files, rule 2 consumes the
// two module-wide name censuses over all files, and neither reads the other
// results.
func scanModule(t *testing.T, fsys fs.FS) scanResult {
	t.Helper()
	files := moduleFiles(t, fsys)

	fields := fieldCensus(files).verdicts()
	methods := methodCensus(files).verdicts()

	result := scanResult{
		taint:       computeTaint(files),
		optionsDirs: optionsConstructionDirs(files),
		fields:      fields,
		methods:     methods,
	}

	for _, f := range files {
		result.scanned = append(result.scanned, f.path)
		if !f.isTest {
			result.scannedNonTest = append(result.scannedNonTest, f.path)
		}
		found, bindings := fileViolations(f, result.taint, fields, methods)
		result.violations = append(result.violations, found...)
		result.typedBindings = append(result.typedBindings, bindings...)
	}

	sort.SliceStable(result.violations, func(i, j int) bool {
		a, b := result.violations[i], result.violations[j]
		if a.file != b.file {
			return a.file < b.file
		}
		if a.line != b.line {
			return a.line < b.line
		}
		return a.rule < b.rule
	})
	return result
}

// realTree is the module itself, with A1: a moduleRoot that is not the module
// root makes every walk below walk the wrong tree, and a wrong tree is green.
func realTree(t *testing.T) fs.FS {
	t.Helper()
	fsys := os.DirFS(moduleRoot)
	if _, err := fs.Stat(fsys, "go.mod"); err != nil {
		t.Fatalf("A1: moduleRoot %q does not look like the module root (no go.mod there): %v", moduleRoot, err)
	}
	return fsys
}

// assertScanned is A2: the walk really opened the named files.
func assertScanned(t *testing.T, scanned []string, want []string, which string) {
	t.Helper()
	seen := make(map[string]bool, len(scanned))
	for _, p := range scanned {
		seen[p] = true
	}
	for _, file := range want {
		if !seen[file] {
			t.Fatalf("A2: the %s walk never opened %s — the WALK is broken, and this guard is checking nothing until it is fixed (it opened %d files)",
				which, file, len(scanned))
		}
	}
}

// TestNoWholeEnvironmentSourceReachesAnOptionsEnvField is RULE 1 on the real
// tree. Anchors A1-A5 and A11 are checked with t.Fatalf before a single
// violation is inspected; A6 is the violation report itself, at the bottom.
func TestNoWholeEnvironmentSourceReachesAnOptionsEnvField(t *testing.T) {
	result := scanModule(t, realTree(t))

	assertScanned(t, result.scannedNonTest, anchorScannedNonTestFiles, "non-test")

	if !result.taint.funcs[anchorTaintedFunc] {
		t.Fatalf("A3: the taint fixpoint did not mark %s as a tainted func — LEVEL-0 DETECTION is broken, not the tree; it marked %d funcs",
			anchorTaintedFunc, len(result.taint.funcs))
	}
	if !result.taint.idents[anchorTaintedIdent] {
		t.Fatalf("A4: the taint fixpoint did not mark the ident %s — the IDENT LAYER is broken, not the tree; it marked %d idents",
			anchorTaintedIdent, len(result.taint.idents))
	}
	if !result.taint.fields[anchorTaintedField] {
		t.Fatalf("A4: the taint fixpoint did not mark the field %s — the FIELD LAYER, or the assignment path into it, is broken, not the tree; it marked %d fields",
			anchorTaintedField, len(result.taint.fields))
	}
	for _, dir := range anchorOptionsCensusDirs {
		if result.optionsDirs[dir] == 0 {
			t.Fatalf("A5: the Options-construction census found no process.Options literal in %s — either the census is broken or that package stopped constructing one; a zero here makes the rule-1 green vacuous",
				dir)
		}
	}

	// A11: the ambiguity SPLIT does not diverge on any name typed as an
	// Options VALUE. Sink 2 types its base off the permissive verdicts while
	// rule 2 uses the strict ones, and for value-typed names the two agree
	// throughout this module, so neither policy reaches a sink-2 base the
	// other misses.
	//
	// THIS IS NARROWER THAN IT LOOKS, and the gap is real rather than
	// hypothetical. Sink 2 also reaches a value THROUGH a shapeMany name, by
	// ranging over it or indexing it, and this loop does not compare that
	// case — Options is permissive shapeMany and strict untyped RIGHT NOW,
	// from the live internal/limits against internal/archive collision. Bead
	// tevel-kibha owns widening the comparison; until then the header prices
	// the resulting over-report on the rule-1 false-positive list.
	//
	// A failure here is NOT automatically a bug: it means some name is now
	// Options-shaped in one package and something else in another, and the
	// split has become load-bearing. Read the named site, confirm it really is
	// a sink-2 base, and then move this anchor deliberately.
	for _, verdicts := range []censusVerdicts{result.fields, result.methods} {
		for name, shape := range verdicts.permissive {
			if shape == shapeValue && verdicts.unique[name] != shapeValue {
				t.Fatalf("A11: %q is an Options value under the PERMISSIVE verdicts but not under the STRICT ones — the rule-1/rule-2 ambiguity split has become load-bearing on real code; see assignSinkViolations and corpus row E11", name)
			}
		}
	}

	// A6: zero rule-1 violations. A t.Errorf loop and not a t.Fatalf anchor,
	// because this IS rule 1 — everything above exists to make reaching this
	// loop with nothing to report mean something.
	for _, v := range result.rule(1) {
		t.Errorf("%s:%d: %s — %s. %s", v.file, v.line, v.ref, v.why, v.fix)
	}
}

// TestNoWholeOptionsValueIsPassedToAPrintingCall is RULE 2 on the real tree.
// Anchors A1, A2 and A7-A9 are checked with t.Fatalf before a single
// violation is inspected; A10 is the violation report itself, at the bottom.
func TestNoWholeOptionsValueIsPassedToAPrintingCall(t *testing.T) {
	result := scanModule(t, realTree(t))

	assertScanned(t, result.scanned, anchorScannedNonTestFiles, "all-files")
	assertScanned(t, result.scanned, anchorScannedTestFiles, "all-files")

	if result.fields.unique[anchorUniqueOptionsField] != shapeMany {
		t.Fatalf("A7: the field census did not type %s as a slice of Options — the FIELD CENSUS is broken, and nothing reached through a field is typed until it is fixed (it typed %d field names)",
			anchorUniqueOptionsField, len(result.fields.unique))
	}
	if !result.fields.ambiguous[anchorAmbiguousOptionsField] {
		t.Fatalf("A7: the field census no longer finds the name %s AMBIGUOUS. Either the ambiguity rule stopped running — in which case this guard is about to go red on correct code that prints a non-Options field of that name — or the module really does declare it one way now, and this anchor moves with a corpus row proving the narrowing",
			anchorAmbiguousOptionsField)
	}
	if result.methods.unique[anchorUniqueOptionsMethod] != shapeMany {
		t.Fatalf("A8: the method census did not type %s as returning a slice of Options — the METHOD CENSUS is broken, and nothing reached through a call is typed until it is fixed (it typed %d method names)",
			anchorUniqueOptionsMethod, len(result.methods.unique))
	}
	bound := map[string]bool{}
	for _, b := range result.typedBindings {
		bound[b.file] = true
	}
	for _, file := range anchorTypedBindingFiles {
		if !bound[file] {
			t.Fatalf("A9: the rule-2 typing produced no Options-typed identifier binding from %s — a walk that typed nothing reports nothing (it typed %d bindings in all)",
				file, len(result.typedBindings))
		}
	}

	// A10: zero rule-2 violations, and the same note as A6 applies.
	for _, v := range result.rule(2) {
		t.Errorf("%s:%d: %s — %s. %s", v.file, v.line, v.ref, v.why, v.fix)
	}
}

// ---------------------------------------------------------------------------
// THE SYNTHETIC CORPUS
// ---------------------------------------------------------------------------

// syntheticBase is the module every corpus case is built on top of, as an
// fstest.MapFS — never an edit to the real tree. It carries, deliberately:
//
//   - internal/process, so the field census has a real CallOptions and the
//     method census a real OptionsMatching to find. It also carries Runner and
//     CommandResult so that every fixture below is COMPILABLE Go against this
//     base, not merely parsable — a fixture that does not type-check is a
//     fixture whose shape nobody can check against the real thing;
//   - internal/zellij, the live in-tree shape: a whole-environment source that
//     reaches a package field and stops there, an Options constructed in the
//     same package without an Env, and an Options-typed binding that is never
//     printed.
//
// Every one of those is what TestSyntheticBaseAloneIsClean asserts BEFORE it
// asserts the base contributes zero violations, because a zero over a walk
// that considered nothing controls for nothing.
func syntheticBase() fstest.MapFS {
	const processGo = `package process

type Options struct {
	Cwd     string
	Env     map[string]string
	NoCheck bool
}

type CommandResult struct {
	ReturnCode int
	Stdout     string
	Stderr     string
}

type Runner interface {
	Run(argv []string, opts Options) (CommandResult, error)
}

type RecordingRunner struct {
	Calls       [][]string
	CallOptions []Options
}

func (r *RecordingRunner) Run(argv []string, opts Options) (CommandResult, error) {
	r.Calls = append(r.Calls, argv)
	r.CallOptions = append(r.CallOptions, opts)
	return CommandResult{}, nil
}

func (r *RecordingRunner) OptionsMatching(prefix ...string) []Options { return r.CallOptions }
`

	const zellijGo = `package zellij

import (
	"os"
	"strings"

	"MODULE/internal/process"
)

type CLI struct {
	env map[string]string
}

func environMap() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

func NewCLI(env map[string]string) *CLI {
	if env == nil {
		env = environMap()
	}
	return &CLI{env: env}
}

func (c *CLI) InsideZellij() bool {
	_, present := c.env["ZELLIJ"]
	return present
}

func (c *CLI) runOptions() process.Options {
	return process.Options{Cwd: "/repo"}
}

func (c *CLI) probe() string {
	opts := c.runOptions()
	return opts.Cwd
}
`

	return fstest.MapFS{
		"go.mod":                      mapFile("module " + modulePath + "\n\ngo 1.26\n"),
		"internal/process/process.go": mapFile(processGo),
		"internal/zellij/zellij.go":   mapFile(zellijGo),
	}
}

// mapFile is fstest boilerplate with MODULE expanded to the module path, so a
// fixture can write an import the way real source does.
func mapFile(src string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(strings.NewReplacer("MODULE", modulePath).Replace(src))}
}

// TestScanModuleFlagsSyntheticViolations proves both rules actually go red,
// and actually stay quiet, against synthetic modules built inside this test.
//
// EVERY ROW COMMENT NAMES THE MUTANT IT KILLS. That is not decoration: this
// is a heavily-commented file, and a mutation that lands in a comment changes
// bytes, reports green, and is indistinguishable from a working guard. A row
// whose comment does not name a mutant is an arbitrary fixture the next
// reader is right to delete.
func TestScanModuleFlagsSyntheticViolations(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		// want is one violation key per expected violation, in scanModule
		// own sorted order. nil means the case must produce none.
		want []string
	}{
		// --- RULE 1, positives ---------------------------------------------
		{
			// The baseline sink. Kills: no sink detection at all. Every other
			// rule-1 positive is this row plus one indirection.
			name: "E1_source_in_the_Env_position",
			files: map[string]string{
				"internal/e1/e1.go": `package e1

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func Build() process.Options {
	return process.Options{Env: toMap(os.Environ())}
}
`,
			},
			want: []string{"R1 internal/e1/e1.go:Env"},
		},
		{
			// Kills: taint that only inspects the literal own expression. The
			// Env value here is a bare identifier and says nothing on its own;
			// only the ident layer connects it to the source. E1 survives that
			// mutation.
			name: "E2_source_reaches_Env_through_a_named_local",
			files: map[string]string{
				"internal/e2/e2.go": `package e2

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func Build() process.Options {
	env := toMap(os.Environ())
	return process.Options{Env: env}
}
`,
			},
			want: []string{"R1 internal/e2/e2.go:Env"},
		},
		{
			// The environMap shape, one hop. Kills: dropping the func layer of
			// the fixpoint. E1 and E2 both survive that mutation, because
			// neither needs a call to resolve to a tainted function.
			name: "E3_source_reaches_Env_through_a_module_local_helper",
			files: map[string]string{
				"internal/e3/e3.go": `package e3

import (
	"os"

	"MODULE/internal/process"
)

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

func Build() process.Options {
	return process.Options{Env: environMap()}
}
`,
			},
			want: []string{"R1 internal/e3/e3.go:Env"},
		},
		{
			// Kills: dropping the field layer. The value crosses from a local
			// into a struct field and is read back off the receiver, which E2
			// ident layer cannot see — the read site has no ident of its own.
			name: "E4_source_reaches_Env_through_a_struct_field",
			files: map[string]string{
				"internal/e4/e4.go": `package e4

import (
	"os"

	"MODULE/internal/process"
)

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

type container struct {
	env map[string]string
}

func newContainer() *container {
	env := environMap()
	return &container{env: env}
}

func (c *container) Build() process.Options {
	return process.Options{Env: c.env}
}
`,
			},
			want: []string{"R1 internal/e4/e4.go:Env"},
		},
		{
			// Kills: a single-pass taint that is not iterated to a fixpoint.
			// The declarations are ordered AGAINST a single pass on purpose —
			// Build before outer before inner — so one pass learns only that
			// inner is tainted. E3 is one hop and survives that mutation.
			name: "E5_source_is_two_helper_hops_away",
			files: map[string]string{
				"internal/e5/e5.go": `package e5

import (
	"os"

	"MODULE/internal/process"
)

func Build() process.Options {
	return process.Options{Env: outer()}
}

func outer() map[string]string { return inner() }

func inner() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}
`,
			},
			want: []string{"R1 internal/e5/e5.go:Env"},
		},
		{
			// Kills: implementing sink (1) only. There is no composite literal
			// with an Env key anywhere in this file; the field is populated by
			// assignment on a declared Options value.
			name: "E6_sink_is_an_assignment_not_a_literal",
			files: map[string]string{
				"internal/e6/e6.go": `package e6

import (
	"os"

	"MODULE/internal/process"
)

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

func Build() process.Options {
	var opts process.Options
	opts.Env = environMap()
	return opts
}
`,
			},
			want: []string{"R1 internal/e6/e6.go:opts.Env"},
		},
		{
			// Kills: keying the level-0 source on the qualifier os instead of
			// on the name Environ. Neither call here is os.Environ: one is a
			// different package function, the other a method on a value. Every
			// other rule-1 positive uses os and survives that mutation.
			name: "E7_syscall_Environ_and_a_cmd_Environ_method",
			files: map[string]string{
				"internal/e7/e7.go": `package e7

import (
	"os/exec"
	"syscall"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func FromSyscall() process.Options {
	return process.Options{Env: toMap(syscall.Environ())}
}

func FromCommand(cmd *exec.Cmd) process.Options {
	return process.Options{Env: toMap(cmd.Environ())}
}
`,
			},
			want: []string{"R1 internal/e7/e7.go:Env", "R1 internal/e7/e7.go:Env"},
		},

		{
			// THE SHAPE THE GUARD EXISTS TO CATCH, and the one it missed until
			// bead tevel-m9zu6.39 round 1: copying an env and adding a nonce
			// has no one-expression form in Go, so the natural spelling is a
			// copy loop, and a copy loop writes through an INDEX. Kills:
			// dropping markTarget's *ast.IndexExpr arm, which is the only thing
			// carrying taint from the ranged value into env. E2 (a plain :=
			// binding) and E4 (a composite-literal field) both survive that
			// mutation, so neither covers this. internal/zellij.environMap is
			// written in precisely this shape.
			name: "E8_source_reaches_Env_through_a_map_build_copy_loop",
			files: map[string]string{
				"internal/e8/e8.go": `package e8

import (
	"os"
	"strings"

	"MODULE/internal/process"
)

const NonceEnv = "TEVEL_COMPACT_NONCE"

func Build(nonce string) process.Options {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	env[NonceEnv] = nonce
	return process.Options{Cwd: "/repo", Env: env}
}
`,
			},
			want: []string{"R1 internal/e8/e8.go:Env"},
		},
		{
			// Sink 2 with a base bound by a CALL rather than by a var
			// declaration or a literal. Kills: typing sink 2's base from
			// composite literals alone instead of from the same scopeTyper rule
			// 2 uses — rule 2's method census already knew how to type this, and
			// the two must not disagree. E6 declares its base with var and
			// survives that mutation.
			name: "E9_sink_2_on_a_base_bound_by_a_call",
			files: map[string]string{
				"internal/e9/e9.go": `package e9

import (
	"os"

	"MODULE/internal/process"
)

func base() process.Options { return process.Options{Cwd: "/repo"} }

func toMap(entries []string) map[string]string { return nil }

func Build() process.Options {
	opts := base()
	opts.Env = toMap(os.Environ())
	return opts
}
`,
			},
			want: []string{"R1 internal/e9/e9.go:opts.Env"},
		},

		{
			// THE WHOLE POINT, END TO END: a natural but WRONG compact
			// implementation. A copy of os.Environ is built in the constructor,
			// a second copy loop with the nonce added in the caller, and the
			// result goes straight through the Runner seam. Every hop the guard
			// has is exercised at once — the level-0 source, the index-write in
			// New, the field, the field read in Probe, the index-write there,
			// and the literal. Kills: any of them. It is paired with N8, which
			// is the SAME Probe body over a caller-supplied env and must stay
			// quiet; the two together are what prove the rule discriminates on
			// PROVENANCE and not on shape.
			name: "E10_a_realistic_but_wrong_compact_wiring",
			files: map[string]string{
				"internal/compact/compact.go": `package compact

import (
	"os"
	"strings"

	"MODULE/internal/process"
)

const NonceEnv = "TEVEL_COMPACT_NONCE"

type Compactor struct {
	runner   process.Runner
	repoRoot string
	nonce    string
	env      map[string]string
}

func New(runner process.Runner, repoRoot string) *Compactor {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	return &Compactor{runner: runner, repoRoot: repoRoot, env: env}
}

func (c *Compactor) Probe(argv []string) error {
	env := map[string]string{}
	for key, value := range c.env {
		env[key] = value
	}
	env[NonceEnv] = c.nonce
	_, err := c.runner.Run(argv, process.Options{Cwd: c.repoRoot, Env: env})
	return err
}
`,
			},
			want: []string{"R1 internal/compact/compact.go:Env"},
		},

		{
			// THE AMBIGUITY SPLIT, both halves in one fixture. Two packages
			// declare a method named Build; one returns a process.Options and
			// the other does not, so the NAME is ambiguous module-wide.
			//
			// e11target is what the split BUYS: a real taint-into-Env that rule
			// 2 strict verdicts would refuse to see, because a Build() *Worker
			// in an unrelated package has nothing to do with this leak.
			// e11other is what it COSTS: sink 2 types w as an Options it is not,
			// and reports a correct line. That over-report is the accepted false
			// positive named in the header, and it is priced deliberately —
			// sink 2 also demands the field be named Env AND the right-hand
			// side be tainted, so the shape has to be genuinely leak-like to
			// reach it at all.
			//
			// Kills: handing rule 1 the STRICT verdicts, which is how the two
			// rules were coupled before. Both violations vanish together under
			// that mutation, because they are two sides of one decision. A11
			// on the real tree checks that no VALUE-typed name diverges this
			// way; the shapeMany path it does not cover is bead tevel-kibha,
			// and the header prices its over-report.
			name: "E11_an_ambiguous_method_name_still_types_a_sink_2_base",
			files: map[string]string{
				"internal/e11target/target.go": `package e11target

import (
	"os"

	"MODULE/internal/process"
)

type Thing struct{}

func toMap(entries []string) map[string]string { return nil }

func (t Thing) Build() process.Options { return process.Options{Cwd: "/repo"} }

func (t Thing) Configure() process.Options {
	opts := t.Build()
	opts.Env = toMap(os.Environ())
	return opts
}
`,
				"internal/e11other/other.go": `package e11other

import "os"

type Worker struct {
	Env map[string]string
}

type Builder struct{}

func toMap(entries []string) map[string]string { return nil }

func (b Builder) Build() *Worker { return &Worker{} }

func (b Builder) Configure() {
	w := b.Build()
	w.Env = toMap(os.Environ())
}
`,
			},
			want: []string{"R1 internal/e11other/other.go:w.Env", "R1 internal/e11target/target.go:opts.Env"},
		},
		{
			// A POINTER-typed Options base, which the spec sink-2 definition
			// names explicitly and which no other row uses. Kills: dropping
			// goFile.optionsShape *ast.StarExpr arm — without it the builder
			// result is untyped and the base falls through. E6 and E9 both use
			// a value-typed base and survive that mutation.
			name: "E12_sink_2_on_a_pointer_typed_Options_base",
			files: map[string]string{
				"internal/e12/e12.go": `package e12

import (
	"os"

	"MODULE/internal/process"
)

func newOptions() *process.Options { return &process.Options{Cwd: "/repo"} }

func toMap(entries []string) map[string]string { return nil }

func Build() *process.Options {
	opts := newOptions()
	opts.Env = toMap(os.Environ())
	return opts
}
`,
			},
			want: []string{"R1 internal/e12/e12.go:opts.Env"},
		},
		{
			// A PARENTHESIZED type expression. Legal Go that compiles, and
			// gofmt preserves it, so it can sit in committed CI-clean source.
			// Kills: dropping goFile.optionsShape *ast.ParenExpr arm. E6 writes
			// the same declaration without parentheses and survives.
			name: "E13_sink_2_on_a_parenthesized_Options_type",
			files: map[string]string{
				"internal/e13/e13.go": `package e13

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func Build() process.Options {
	var opts (process.Options)
	opts.Env = toMap(os.Environ())
	return opts
}
`,
			},
			want: []string{"R1 internal/e13/e13.go:opts.Env"},
		},
		{
			// A write THROUGH A POINTER. Kills: dropping markTarget *ast.StarExpr
			// arm — without it the assignment marks nothing, p stays clean and
			// the Env value reads as untainted. E8 writes through an index and
			// survives, so the two indirection arms are pinned separately.
			name: "E14_source_reaches_Env_through_a_pointer_write",
			files: map[string]string{
				"internal/e14/e14.go": `package e14

import (
	"os"

	"MODULE/internal/process"
)

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

func Build() process.Options {
	env := map[string]string{}
	p := &env
	*p = environMap()
	return process.Options{Env: *p}
}
`,
			},
			want: []string{"R1 internal/e14/e14.go:Env"},
		},
		{
			// A PARENTHESIZED assignment target. Legal Go that compiles, and
			// gofmt preserves it. Kills: dropping markTarget *ast.ParenExpr arm.
			// Every other rule-1 positive writes to a bare target and survives.
			name: "E15_source_reaches_Env_through_a_parenthesized_target",
			files: map[string]string{
				"internal/e15/e15.go": `package e15

import (
	"os"

	"MODULE/internal/process"
)

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

func Build() process.Options {
	var env map[string]string
	(env) = environMap()
	return process.Options{Env: env}
}
`,
			},
			want: []string{"R1 internal/e15/e15.go:Env"},
		},

		{
			// TWO DISTINCT Options shapes under ONE name, which is the case
			// that used to be resolved by Go map-iteration order. Slot is a
			// process.Options in one package and a slice of them in another,
			// so the permissive verdict has to CHOOSE, and shapePrecedence
			// makes it choose shapeValue — the loud direction, since sink 2
			// only fires on a value-typed base.
			//
			// Kills: reversing shapePrecedence, which types the base as
			// shapeMany and drops the leak. It does NOT pin determinism on its
			// own — a map range would satisfy this row roughly half the time,
			// which is exactly what made the bug survive three gates — so
			// TestPermissiveVerdictIsDeterministicAndPrefersValue holds that
			// half directly.
			name: "E16_two_Options_shapes_under_one_name_resolve_to_value",
			files: map[string]string{
				"internal/e16value/value.go": `package e16value

import "MODULE/internal/process"

type Holder struct {
	Slot process.Options
}
`,
				"internal/e16many/many.go": `package e16many

import "MODULE/internal/process"

type Batch struct {
	Slot []process.Options
}
`,
				"internal/e16sink/sink.go": `package e16sink

import (
	"os"

	"MODULE/internal/process"
)

type carrier struct {
	Slot process.Options
}

func toMap(entries []string) map[string]string { return nil }

func Build(c carrier) process.Options {
	opts := c.Slot
	opts.Env = toMap(os.Environ())
	return opts
}
`,
			},
			want: []string{"R1 internal/e16sink/sink.go:opts.Env"},
		},

		{
			// An ALIASED import of internal/process. Both rules resolve the
			// Options type through the qualifier the importing file binds, and
			// for an aliased import that is the alias — nothing in this module
			// imports process under one today, so without this row the alias
			// branch of importQualifier could be deleted with the whole suite
			// staying green. It is not academic: if internal/compact imports
			// process as p, both rules stop seeing that file entirely.
			//
			// Kills: dropping importQualifier alias branch, which falls back to
			// the package clause and binds the qualifier "process" — a name
			// this file never writes — so the sink and the print both go
			// unseen. Every other row imports process unaliased and survives.
			name: "E17_an_aliased_import_of_process_is_still_resolved",
			files: map[string]string{
				"internal/e17/e17.go": `package e17

import (
	"fmt"
	"os"

	p "MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func Build() p.Options {
	return p.Options{Env: toMap(os.Environ())}
}

func Describe(opts p.Options) string {
	return fmt.Sprintf("%v", opts)
}
`,
			},
			want: []string{"R1 internal/e17/e17.go:Env", "R2 internal/e17/e17.go:opts"},
		},

		// --- RULE 1, negatives ---------------------------------------------
		{
			// THE MOST IMPORTANT NEGATIVE ROW IN THIS FILE. It is the live
			// internal/zellij shape reconstructed: a whole-environment source
			// that reaches a package field and is read only for map lookups,
			// alongside a process.Options constructed in the same file that
			// does not set Env. Kills: replacing reachability with SOURCE
			// DETECTION — a guard that flagged os.Environ() outright, or that
			// flagged any Options in a file that contains one, goes red here,
			// and would have gone red on zellij.go on day one.
			name: "N1_the_zellij_shape_source_reaches_a_field_and_stops",
			files: map[string]string{
				"internal/n1/n1.go": `package n1

import (
	"os"
	"strings"

	"MODULE/internal/process"
)

type client struct {
	env map[string]string
}

func environMap() map[string]string {
	out := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

func newClient(env map[string]string) *client {
	if env == nil {
		env = environMap()
	}
	return &client{env: env}
}

func (c *client) inside() bool {
	_, present := c.env["ZELLIJ"]
	return present
}

func (c *client) run() process.Options {
	return process.Options{Cwd: "/repo"}
}
`,
			},
		},
		{
			// The PRESCRIBED FIX on bead tevel-m9zu6.6, which the guard must
			// never punish. Kills: banning population of Env outright — a rule
			// that did would go red here, on the very shape the bead asks for.
			name: "N2_an_explicit_caller_supplied_env",
			files: map[string]string{
				"internal/n2/n2.go": `package n2

import "MODULE/internal/process"

func Build(env map[string]string) process.Options {
	return process.Options{Env: env}
}
`,
			},
		},
		{
			// What compact will actually write: a caller-supplied env
			// with a per-call nonce layered on. Kills: banning a CALL in the
			// Env position. That rule was considered and rejected precisely
			// because it goes red here.
			name: "N3_an_explicit_env_with_a_per_call_addition",
			files: map[string]string{
				"internal/n3/n3.go": `package n3

import "MODULE/internal/process"

func withNonce(env map[string]string, nonce string) map[string]string {
	out := map[string]string{}
	for key, value := range env {
		out[key] = value
	}
	out["TEVEL_COMPACT_NONCE"] = nonce
	return out
}

func Build(env map[string]string, nonce string) process.Options {
	return process.Options{Env: withNonce(env, nonce)}
}
`,
			},
		},
		{
			// The internal/config shape: an Env field on a type that is not an
			// Options, fed by a genuinely tainted expression so the row turns
			// on the BASE type and on nothing else. Kills: dropping sink (2)
			// restriction to Options-typed bases — that mutation goes red here,
			// on config.Worker.Env, which is a different type entirely.
			name: "N4_an_Env_assignment_on_a_non_Options_type",
			files: map[string]string{
				"internal/n4/n4.go": `package n4

import "os"

type worker struct {
	Env map[string]string
}

func environMap() map[string]string {
	for _, entry := range os.Environ() {
		_ = entry
	}
	return nil
}

func configure(section *worker) {
	section.Env = environMap()
}
`,
			},
		},
		{
			// Rule 1 is NON-TEST only, and this file is E1 verbatim. Kills:
			// widening rule 1 to test files, which would report every test that
			// builds an Options out of the ambient environment on purpose.
			name: "N5_a_test_file_doing_E1_verbatim",
			files: map[string]string{
				"internal/n5/n5_test.go": `package n5

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func build() process.Options {
	return process.Options{Env: toMap(os.Environ())}
}
`,
			},
		},
		{
			// A whole environment reaching something that is not an Options at
			// all. Kills: reporting the SOURCE rather than the sink — the other
			// half of N1, with no Options anywhere in the file to hide behind.
			name: "N6_source_reaches_something_that_is_not_an_Options",
			files: map[string]string{
				"internal/n6/n6.go": `package n6

import "os"

type settings struct {
	values map[string]string
}

func toMap(entries []string) map[string]string { return nil }

func Build() *settings {
	return &settings{values: toMap(os.Environ())}
}
`,
			},
		},
		{
			// Kills: dropping isSkippedDir from the walk. Both files are E1
			// verbatim; testdata is not built and vendor is not this module to
			// police.
			name: "N7_testdata_and_vendor_are_skipped_for_rule_1",
			files: map[string]string{
				"internal/n7/testdata/leak.go": `package testdata

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func build() process.Options {
	return process.Options{Env: toMap(os.Environ())}
}
`,
				"vendor/example.com/lib/leak.go": `package lib

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func build() process.Options {
	return process.Options{Env: toMap(os.Environ())}
}
`,
			},
		},
		{
			// Kills: dropping the nested-checkout arm of isSkippedDir (bead
			// tevel-k9ta3). The file is E1 verbatim inside a plainly-named
			// directory that holds a linked worktree's .git file: no name
			// rule reaches it, and its source is another checkout's.
			name: "N8_a_plainly_named_nested_checkout_is_skipped",
			files: map[string]string{
				"worktree/.git": "gitdir: /elsewhere/.git/worktrees/worktree\n",
				"worktree/internal/n8/leak.go": `package n8

import (
	"os"

	"MODULE/internal/process"
)

func toMap(entries []string) map[string]string { return nil }

func build() process.Options {
	return process.Options{Env: toMap(os.Environ())}
}
`,
			},
		},

		{
			// E10 CORRECTED, and the row that proves the guard does not punish
			// the fix. Probe is BYTE-FOR-BYTE E10 Probe — the same two copy
			// loops, the same nonce, the same Options literal — and the only
			// difference is that New takes the env from its CALLER instead of
			// reading os.Environ. Quiet. Its test file is here too, asserting
			// field-wise, so rule 2 is exercised on the same fixture and must
			// also stay quiet. Kills: any rule that keys on the SHAPE of the Env
			// expression — a copy loop, a call in the Env position, a non-nil
			// Env at all — rather than on where the value came from. Every one
			// of those was considered and rejected, and every one goes red here.
			name: "N8_the_same_compact_wiring_over_a_caller_supplied_env",
			files: map[string]string{
				"internal/compact/compact.go": `package compact

import (
	"MODULE/internal/process"
)

const NonceEnv = "TEVEL_COMPACT_NONCE"

type Compactor struct {
	runner   process.Runner
	repoRoot string
	nonce    string
	env      map[string]string
}

func New(runner process.Runner, repoRoot string, env map[string]string) *Compactor {
	return &Compactor{runner: runner, repoRoot: repoRoot, env: env}
}

func (c *Compactor) Probe(argv []string) error {
	env := map[string]string{}
	for key, value := range c.env {
		env[key] = value
	}
	env[NonceEnv] = c.nonce
	_, err := c.runner.Run(argv, process.Options{Cwd: c.repoRoot, Env: env})
	return err
}
`,
				"internal/compact/compact_test.go": `package compact

import (
	"testing"

	"MODULE/internal/process"
)

func TestProbeRunsInTheRepoRootWithTheCallersEnv(t *testing.T) {
	runner := &process.RecordingRunner{}
	c := New(runner, "/repo", map[string]string{"PATH": "/usr/bin"})
	if err := c.Probe([]string{"bd", "ready"}); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	opts := runner.OptionsMatching("bd")
	if len(opts) != 1 {
		t.Fatalf("len(OptionsMatching(bd)) = %d, want exactly one match", len(opts))
	}
	if opts[0].Cwd != "/repo" {
		t.Errorf("Cwd = %q, want %q", opts[0].Cwd, "/repo")
	}
	if opts[0].NoCheck {
		t.Error("Probe ran with NoCheck true")
	}
	if got, want := len(opts[0].Env), 2; got != want {
		t.Errorf("Env holds %d keys, want %d (the caller one plus the nonce)", got, want)
	}
}
`,
			},
		},

		// --- RULE 2, positives ---------------------------------------------
		{
			// A field selector whose name is uniquely Options-typed module-wide.
			// Kills: dropping the FIELD census — with it gone, runner.CallOptions
			// is just a selector on an unknown type and nothing is reported.
			name: "F1_prints_a_uniquely_typed_Options_field",
			files: map[string]string{
				"internal/f1/f1_test.go": `package f1

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsCallOptions(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Fatalf("recorded %v", runner.CallOptions)
}
`,
			},
			want: []string{"R2 internal/f1/f1_test.go:runner.CallOptions"},
		},
		{
			// The internal/worktrees shape. Kills: dropping the METHOD census,
			// and separately dropping ident propagation — the printed argument
			// is a bare name, and the only thing that types it is the call it
			// was bound to. F1 survives both mutations.
			name: "F2_prints_an_identifier_bound_to_an_Options_returning_method",
			files: map[string]string{
				"internal/f2/f2_test.go": `package f2

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsOptionsMatching(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := runner.OptionsMatching("git")
	t.Fatalf("recorded %v", opts)
}
`,
			},
			want: []string{"R2 internal/f2/f2_test.go:opts"},
		},
		{
			// Kills: typing expressions only through NAMES. This argument is
			// bound to nothing and selects nothing; it is an Options because of
			// the type written on the literal itself.
			name: "F3_prints_a_composite_literal_directly",
			files: map[string]string{
				"internal/f3/f3_test.go": `package f3

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsALiteral(t *testing.T) {
	t.Errorf("recorded %+v", []process.Options{{Cwd: "/a"}})
}
`,
			},
			want: []string{"R2 internal/f3/f3_test.go:[]process.Options{...}"},
		},
		{
			// Kills: restricting rule 2 to the %v verb family. This is widening
			// (a) in the header, pinned so it stays a decision rather than an
			// accident: every fmt verb applied to a struct renders every field,
			// Env included.
			name: "F4_prints_an_Options_under_a_non_v_verb",
			files: map[string]string{
				"internal/f4/f4_test.go": `package f4

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsUnderOtherVerbs(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := runner.OptionsMatching("git")
	t.Fatalf("as a string %s", opts)
	t.Fatalf("as a number %d", opts)
}
`,
			},
			want: []string{"R2 internal/f4/f4_test.go:opts", "R2 internal/f4/f4_test.go:opts"},
		},
		{
			// Kills: requiring a format string at all. Neither call here has
			// one, and the verb-free rule is what makes that irrelevant.
			name: "F5_prints_an_Options_through_a_verbless_printer",
			files: map[string]string{
				"internal/f5/f5_test.go": `package f5

import (
	"fmt"
	"testing"

	"MODULE/internal/process"
)

func TestPrintsWithoutAFormatString(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := runner.OptionsMatching("git")
	t.Error("bad: ", opts)
	_ = fmt.Sprint(opts)
}
`,
			},
			want: []string{"R2 internal/f5/f5_test.go:opts", "R2 internal/f5/f5_test.go:opts"},
		},
		{
			// Kills: restricting rule 2 to _test.go. This is widening (b) in
			// the header: a production log line dumping an Options is the same
			// leak, and nothing in-tree does it, so the wider rule costs
			// nothing.
			name: "F6_a_non_test_file_prints_an_Options",
			files: map[string]string{
				"internal/f6/f6.go": `package f6

import (
	"fmt"

	"MODULE/internal/process"
)

func Describe(opts process.Options) string {
	return fmt.Sprintf("%v", opts)
}
`,
			},
			want: []string{"R2 internal/f6/f6.go:opts"},
		},
		{
			// The internal/github shape. Kills: ident typing that ignores range
			// clauses — the printed name is bound by neither an assignment nor
			// a declaration, only by ranging over an Options slice.
			name: "F7_prints_a_range_binding_over_an_Options_slice",
			files: map[string]string{
				"internal/f7/f7_test.go": `package f7

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsARangeBinding(t *testing.T) {
	runner := &process.RecordingRunner{}
	for _, o := range runner.CallOptions {
		t.Fatalf("call %v", o)
	}
}
`,
			},
			want: []string{"R2 internal/f7/f7_test.go:o"},
		},
		{
			// Kills: recording that stops at the first violation per file.
			// Every other row plants exactly one, so this is the only row that
			// notices.
			name: "F8_two_printed_Options_in_one_file_are_both_reported",
			files: map[string]string{
				"internal/f8/f8_test.go": `package f8

import (
	"testing"

	"MODULE/internal/process"
)

func TestFirst(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Fatalf("first %v", runner.CallOptions)
}

func TestSecond(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Fatalf("second %v", runner.CallOptions)
}
`,
			},
			want: []string{"R2 internal/f8/f8_test.go:runner.CallOptions", "R2 internal/f8/f8_test.go:runner.CallOptions"},
		},

		{
			// A MAP whose value type is an Options, printed whole and then
			// ranged. Kills: dropping goFile.optionsShape's *ast.MapType arm —
			// without it neither the whole map nor the ranged binding is typed.
			// Every other rule-2 positive reaches its Options through a slice or
			// a value and survives that mutation.
			name: "F9_prints_a_map_of_Options_and_its_range_binding",
			files: map[string]string{
				"internal/f9/f9_test.go": `package f9

import (
	"testing"

	"MODULE/internal/process"
)

type callLog struct {
	byName map[string]process.Options
}

func TestPrintsAMapOfOptions(t *testing.T) {
	log := callLog{}
	t.Errorf("all calls %v", log.byName)
	for _, o := range log.byName {
		t.Fatalf("call %v", o)
	}
}
`,
			},
			want: []string{"R2 internal/f9/f9_test.go:log.byName", "R2 internal/f9/f9_test.go:o"},
		},
		{
			// A method returning (process.Options, error), which a single-result
			// census leaves untyped. Kills: restricting methodCensus to
			// len(results.List) == 1. The printed err on the line above is the
			// row's other half and it must stay QUIET: it pins
			// scopeTyper.bindAssign's positional rule, since binding every name
			// of opts, err := b.Build() to the call's shape would report the
			// error too and this row would expect two violations, not one.
			name: "F10_prints_an_Options_from_a_multi_result_call",
			files: map[string]string{
				"internal/f10/f10_test.go": `package f10

import (
	"testing"

	"MODULE/internal/process"
)

type builder struct{}

func (b builder) Build() (process.Options, error) { return process.Options{}, nil }

func TestPrintsAMultiResultOptions(t *testing.T) {
	var b builder
	opts, err := b.Build()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	t.Fatalf("opts = %v", opts)
}
`,
			},
			want: []string{"R2 internal/f10/f10_test.go:opts"},
		},

		{
			// A TYPE-ASSERTED Options. Two arms carry this row and neither had
			// a row before: shapeOf types an *ast.TypeAssertExpr from the type
			// it asserts, and renderExpr has to RENDER one — until this row
			// existed it did not, so a genuine violation reported the ref
			// "expr" and told a reader nothing about what to fix.
			//
			// Kills: dropping either arm. Without shapeOf the violation is not
			// reported at all; without renderExpr it is reported under the
			// default kind name instead of the expression.
			name: "F11_prints_a_type_asserted_Options",
			files: map[string]string{
				"internal/f11/f11_test.go": `package f11

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsATypeAssertedOptions(t *testing.T) {
	var raw any = process.Options{Cwd: "/a"}
	t.Fatalf("opts = %v", raw.(process.Options))
}
`,
			},
			want: []string{"R2 internal/f11/f11_test.go:raw.(process.Options)"},
		},

		// --- RULE 2, negatives ---------------------------------------------
		{
			// The converted internal/worktrees shape, and the row that kills the
			// OVER-reporting direction: a guard that inspected sub-expressions
			// rather than top-level arguments goes red here, on a printed int.
			name: "G1_prints_only_the_length_of_an_Options_slice",
			files: map[string]string{
				"internal/g1/g1_test.go": `package g1

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsOnlyTheLength(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := runner.OptionsMatching("git")
	if len(opts) != 1 {
		t.Fatalf("len(OptionsMatching(fetch)) = %d, want exactly one match", len(opts))
	}
}
`,
			},
		},
		{
			// The sanctioned field-wise style this whole bead exists to make
			// people write. Kills: typing a SELECTOR by its base rather than by
			// its own field name — opts[0] is an Options, opts[0].Cwd is a
			// string, and only the second is printed.
			name: "G2_prints_individual_fields_of_an_Options",
			files: map[string]string{
				"internal/g2/g2_test.go": `package g2

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsFields(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := runner.OptionsMatching("git")
	t.Errorf("Cwd = %q", opts[0].Cwd)
	for _, o := range opts {
		t.Errorf("NoCheck = %v", o.NoCheck)
	}
}
`,
			},
		},
		{
			// CRITERION 6, PINNED. This is the shape three live sites in
			// internal/process/fake_test.go use, and catching it would be
			// a BUG IN THE RULE, not a find: those tests exist to prove
			// copyOptions nil-vs-non-nil-empty semantics and their Env values
			// are two-key literals, not an inherited environment. Kills: typing
			// a .Env selector as an Options — that mutation goes red here and
			// on the real tree at once.
			name: "G3_prints_the_Env_field_explicitly",
			files: map[string]string{
				"internal/g3/g3_test.go": `package g3

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsTheEnvExplicitly(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Errorf("Env = %v", runner.CallOptions[0].Env)
}
`,
			},
		},
		{
			// THE ARCHIVE COLLISION, reconstructed from live in-tree code:
			// model.Question.Options is []string and internal/archive prints it
			// with %#v, while internal/limits optionsRecorder.Options is
			// []process.Options. Kills: dropping the ambiguity rule — without
			// it the name Options is typed from the second declaration and the
			// guard goes RED on the first, which is correct code.
			name: "G4_an_ambiguous_field_name_is_not_typed",
			files: map[string]string{
				"internal/g4model/model.go": `package g4model

type Question struct {
	ID      string
	Options []string
}
`,
				"internal/g4limits/recorder_test.go": `package g4limits

import "MODULE/internal/process"

type optionsRecorder struct {
	Options []process.Options
}
`,
				"internal/g4archive/summary_test.go": `package g4archive

import (
	"testing"

	"MODULE/internal/g4model"
)

func TestQuestionHasNoOptions(t *testing.T) {
	question := g4model.Question{ID: "q1"}
	if question.Options != nil {
		t.Fatalf("fixture is not measuring anything: Options = %#v, want nil", question.Options)
	}
}
`,
			},
		},
		{
			// Kills: making ident typing PACKAGE-scoped. The name want is an
			// Options slice in one function and a map in another, which is the
			// shape internal/process own fake_test.go has carried; a
			// package-scoped map types the map one as an Options and goes red on
			// a correct line.
			name: "G5_the_same_name_is_typed_per_function",
			files: map[string]string{
				"internal/g5/g5_test.go": `package g5

import (
	"testing"

	"MODULE/internal/process"
)

func TestWantIsASliceOfOptions(t *testing.T) {
	runner := &process.RecordingRunner{}
	want := runner.OptionsMatching("git")
	if len(want) != 1 {
		t.Fatalf("len = %d", len(want))
	}
}

func TestWantIsAMap(t *testing.T) {
	want := map[string]string{"K": "v"}
	t.Errorf("want = %v", want)
}
`,
			},
		},
		{
			// Kills: matching on TEXT rather than on the AST. Four live lines in
			// internal/process spell the word Options inside a format string
			// while printing an error; a grep-shaped rule reports all four.
			name: "G6_the_format_string_merely_mentions_Options",
			files: map[string]string{
				"internal/g6/g6_test.go": `package g6

import (
	"errors"
	"testing"
)

func TestZeroValuedOptionsDoesNotRaise(t *testing.T) {
	err := errors.New("boom")
	t.Fatalf("zero-valued Options: err = %v", err)
}
`,
			},
		},
		{
			// Kills: dropping isSkippedDir from the walk, for rule 2 this time.
			// Both files print a whole Options; neither is this module to
			// police, and neither is compiled by go test ./... .
			name: "G7_testdata_and_vendor_are_skipped_for_rule_2",
			files: map[string]string{
				"internal/g7/testdata/leak_test.go": `package testdata

import (
	"testing"

	"MODULE/internal/process"
)

func TestLeaks(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Fatalf("recorded %v", runner.CallOptions)
}
`,
				"vendor/example.com/lib/leak_test.go": `package lib

import (
	"testing"

	"MODULE/internal/process"
)

func TestLeaks(t *testing.T) {
	runner := &process.RecordingRunner{}
	t.Fatalf("recorded %v", runner.CallOptions)
}
`,
			},
		},
		{
			// The FUNCTION-LOCAL half of the scoping rule, which G5 does not
			// reach. One function binds opts to a map and then, in an inner
			// block, shadows it with an Options slice; the printed value is the
			// map. Kills: LAST-write-wins ident typing inside a function — that
			// mutation types opts from the shadow and goes red on a printed map.
			name: "G8_a_name_shadowed_within_one_function_keeps_its_first_type",
			files: map[string]string{
				"internal/g8/g8_test.go": `package g8

import (
	"testing"

	"MODULE/internal/process"
)

func TestShadowedNameIsAmbiguous(t *testing.T) {
	runner := &process.RecordingRunner{}
	opts := map[string]string{"K": "v"}
	if len(opts) > 0 {
		opts := runner.OptionsMatching("git")
		_ = opts
	}
	t.Errorf("opts = %v", opts)
}
`,
			},
		},
		{
			// MEASURED SILENCE, not an oversight. Rule 2 types the TOP-LEVEL
			// argument, so a value that merely HOLDS an Options is shapeNone
			// and printing it is not reported — even though %+v renders the
			// nested Env in full. This row exists so that silence is asserted
			// rather than assumed, and so a future widening has to delete it
			// deliberately instead of discovering it.
			//
			// The gap is real and reproducible: a compact implementation that is
			// fully RULE-1 COMPLIANT, taking the explicit caller-supplied env
			// that rule1Fix prescribes, still puts its whole environment into a
			// CI log through t.Fatalf("runner = %+v", runner). That is the
			// tevel-8grp1 mechanism surviving a green guard, and dumping the
			// whole fake is at least as natural a debugging reflex as printing
			// runner.CallOptions, which IS caught.
			//
			// It is NOT closed by widening rule 2 to transitive containment:
			// that needs real type resolution, which this stdlib-only
			// syntactic guard deliberately avoids, and it would fight the
			// Options-name ambiguity documented above. Bead tevel-5myp3 owns
			// whether a narrower NAME-KEYED rule — banning a printed whole
			// *process.RecordingRunner, the way this file already keys on
			// CallOptions and OptionsMatching — is worth adding.
			//
			// Kills: any change that makes a holder type Options-shaped. The
			// name-keyed shape tevel-5myp3 describes turns this row red, which
			// is the point: whoever adds it must come here and decide.
			name: "G9_prints_a_value_that_merely_holds_an_Options",
			files: map[string]string{
				"internal/g9/g9_test.go": `package g9

import (
	"testing"

	"MODULE/internal/process"
)

func TestPrintsTheWholeRunner(t *testing.T) {
	runner := &process.RecordingRunner{}
	if _, err := runner.Run([]string{"bd", "ready"}, process.Options{Env: map[string]string{"VAULT_TOKEN": "x"}}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Fatalf("runner = %+v", runner)
}
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fsys := syntheticBase()
			for name, src := range tc.files {
				fsys[name] = mapFile(src)
			}

			result := scanModule(t, fsys)
			got := make([]string, 0, len(result.violations))
			for _, v := range result.violations {
				got = append(got, v.key())
			}
			if strings.Join(got, " | ") != strings.Join(tc.want, " | ") {
				t.Fatalf("violations = [%s], want [%s]", strings.Join(got, " | "), strings.Join(tc.want, " | "))
			}
		})
	}
}
