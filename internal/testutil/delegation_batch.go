// This file is the batch-runner half of the delegation-guard mutation
// harness: it re-takes a guard's WHOLE mutation table on every run and
// asserts the live result against the header's parsed claims (see
// delegation_claims.go for the claim grammar, delegation_mutate.go for how a
// rung's mutant bytes are built, and delegation_gate.go for how a mutant is
// judged against the Go toolchain).
//
// WHY THE WHOLE TABLE, EVERY RUN. A guard's header makes GLOBAL claims —
// which rows a token kills, which rows it kills EXCLUSIVELY, and roll-up
// totals — that are only true relative to the complete rung set. Comparing
// one new rung against the OLD totals would never notice that the new rung
// changes another token's exclusivity; re-deriving every claim from every
// rung, every run, is what makes an added rung automatically re-validate
// every claim that existed before it, rather than silently going stale.
//
// WHY RUNTIME ROWS ARE VERIFIED ONLY WHERE CLAIMED OR ON SURVIVORS. OPT and
// BEHAVIOUR rows require actually executing a compiled mutant (go test),
// which is orders of magnitude slower than the in-process structural
// checks. Running every runtime row against every rung would multiply wall
// time for no measured escape: this harness instead runs a runtime row only
// when the rung's own claim cites it, or (to prove full survival) on every
// rung the header claims survives everything. A runtime row firing on a
// rung where it is neither claimed nor a claimed survivor goes undetected —
// an accepted, documented limitation, not an oversight.
//
// WHY A REGENERATION BLOCK. When a claim mismatch fires, transcribing the
// harness's derived truth back into the claims grammar by hand is exactly
// the kind of manual step that drifts. On any mismatch the failure output
// additionally logs one block, in claims-grammar syntax, holding every
// rung's arrow, every required KILLS/EXCLUSIVE line and the LADDER TOTALS
// line as the harness itself derived them — a legitimate re-measure is a
// paste of that block, never a hand transcription.
//
// THE BLOCK IS ONLY PRINTED FOR A COMPLETE MEASUREMENT. A SKIPped runtime
// row means that row measured NOTHING for its rung, so a block derived from
// that run would silently omit a token the header legitimately claims, and
// pasting it would DELETE a previously measured claim rather than re-measure
// it. Rather than emit a reduced table in paste-able form,
// batchRegenerationBlock refuses: when any rung recorded an UNKNOWN token it
// prints which rungs and rows were not measured, and says to re-run with the
// missing toolchain present (a SKIPped runtime row is an error in itself).
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package testutil

import (
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// BatchStructuralRow is one in-process, AST-level row: Evaluate runs against
// the mutant's parsed files (keyed by base filename) and returns findings —
// a non-empty slice means the row fires (kills the mutant) for this rung; an
// empty slice means the row stays green. Evaluate is the guard package's OWN
// existing row predicate, wrapped in a closure by the guard; this harness
// never owns row logic itself.
type BatchStructuralRow struct {
	Token    string
	Evaluate func(files map[string]*ast.File) []string
}

// BatchRuntimeRow is one row that can only be judged by actually running a
// compiled mutant: Token is the claims-grammar token ("OPT" or
// "BEHAVIOUR(Name)") and Test is the exact Go test function name that row's
// behaviour lives behind.
type BatchRuntimeRow struct {
	Token string
	Test  string
}

// DelegationBatch describes one guard's mutation table: where its header and
// target live, its rows, and its rung registry. GateFn/TestRowsFn are test
// seams — nil means "use the real GateOverlay/GateTestRows" — so
// delegation_batch_test.go can drive RunDelegationBatch entirely through
// fakes, never invoking the real toolchain itself.
type DelegationBatch struct {
	ModuleRoot string // rel path from the batch test's cwd to the module root
	GuardFile  string // rel path from cwd, e.g. "encode_guard_test.go"
	GuardTest  string
	RungPrefix string
	TargetRel  string // rel to ModuleRoot, e.g. "internal/prompts/prompts.go"
	PkgRel     string // rel package path for go test, e.g. "./internal/prompts"

	Structural    []BatchStructuralRow
	Runtime       []BatchRuntimeRow
	RequiredKills []string // tokens that MUST have KILLS and EXCLUSIVE lines
	Rungs         []MutRung

	// test seams; nil => real implementations
	GateFn     func(moduleRoot, targetRel string, mutant []byte, scratch string) (GateVerdict, error)
	TestRowsFn func(moduleRoot, targetRel string, mutant []byte, scratch, pkgRel string, tests []string) (map[string]GateRowVerdict, error)
}

// batchScoredRung is what RunDelegationBatch derives for one SCORED (i.e.
// not gate-rejected) rung: its live kill set (post-UNKNOWN removal) and
// which tokens were removed as UNKNOWN for it. It is deliberately decoupled
// from *testing.T so batchCompare — the pure comparison core — can be
// exercised directly by unit tests.
type batchScoredRung struct {
	ID      string
	Live    []string // sorted live tokens, post-UNKNOWN removal
	Unknown []string // tokens removed as UNKNOWN (a runtime row SKIPped) for this rung
	Note    string   // rung.Note, carried through for failure messages
}

// batchResults is the full live-derived table batchCompare judges against
// claims.
type batchResults struct {
	Scored            []batchScoredRung
	GateRejectedCount int
}

// batchT is the minimal *testing.T surface RunDelegationBatch's internals
// need. *testing.T satisfies it (used by RunDelegationBatch itself);
// delegation_batch_test.go additionally exercises the deliberately-failing
// scenarios (a build-FAIL gate-rejected rung, a SKIPped runtime row)
// against a RECORDING fake that implements this same interface instead of a real *testing.T, precisely so that a scenario
// built to fail does not also fail the enclosing test binary — Go's
// testing package unconditionally propagates a subtest's failure to every
// ancestor *testing.T, so a real t.Run cannot be used to observe a failure
// without also reporting one.
type batchT interface {
	Helper()
	Skip(args ...any)
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	Logf(format string, args ...any)
	TempDir() string
}

// RunDelegationBatch re-derives a delegation guard's whole mutation table
// and asserts it against the header's parsed claims. See the file-level doc
// comment for why the whole table is re-taken every run and why runtime
// rows are only verified where claimed or on survivors.
//
// BOTH ESCAPES LIVE HERE, NOT IN runDelegationBatch. -short and
// GuardBatchInnerEnv describe when a REAL run must not take the whole table;
// they say nothing about the fake-driven unit tests, which call the
// unexported implementation directly to observe its failure behaviour. With
// the skips one level down, `go test -short` (or a developer who merely has
// GuardBatchInnerEnv exported in their shell) turned those tests into
// assertions against a fake that had recorded nothing — a red suite for the
// lucky ones and a vacuous green for anyone whose assertions were weaker.
// The skip paths themselves stay covered because their tests drive THIS
// function.
func RunDelegationBatch(t *testing.T, b DelegationBatch) {
	t.Helper()

	if os.Getenv(GuardBatchInnerEnv) != "" {
		t.Skip("delegation batch skipped: running inside an already-mutated " + GuardBatchInnerEnv + " subprocess")
	}
	if testing.Short() {
		t.Skip("delegation batch skipped in -short mode")
	}

	runDelegationBatch(t, b)
}

// runDelegationBatch is RunDelegationBatch's implementation, expressed over
// batchT so it can be driven by a recording fake in tests. It is
// UNCONDITIONAL: every reason not to run a batch is decided by the exported
// wrapper above.
func runDelegationBatch(t batchT, b DelegationBatch) {
	t.Helper()

	guardSrc, err := os.ReadFile(b.GuardFile)
	if err != nil {
		t.Fatalf("reading guard file %s: %v", b.GuardFile, err)
	}
	targetPath := filepath.Join(b.ModuleRoot, b.TargetRel)
	pristine, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatalf("reading target %s: %v", targetPath, err)
	}
	guardShaBefore := sha256.Sum256(guardSrc)
	targetShaBefore := sha256.Sum256(pristine)

	claims, err := ParseDelegationClaims(guardSrc, b.GuardTest, b.RungPrefix)
	if err != nil {
		t.Fatalf("parsing delegation claims from %s: %v", b.GuardFile, err)
	}

	batchCheckRegistryConsistency(t, b, claims)

	siblings, err := batchParseSiblings(targetPath, pristine)
	if err != nil {
		t.Fatalf("parsing the target package's other non-test files alongside %s: %v", b.TargetRel, err)
	}

	gateFn := b.GateFn
	if gateFn == nil {
		gateFn = GateOverlay
	}
	testRowsFn := b.TestRowsFn
	if testRowsFn == nil {
		testRowsFn = GateTestRows
	}

	claimByID := make(map[string]ClaimRung, len(claims.Rungs))
	for _, r := range claims.Rungs {
		claimByID[r.ID] = r
	}
	tokenToTest := make(map[string]string, len(b.Runtime))
	for _, rr := range b.Runtime {
		tokenToTest[rr.Token] = rr.Test
	}

	var results batchResults
	var gateRejectedIDs []string
	anyClaimMismatch := false

	for _, rung := range b.Rungs {
		claimRung := claimByID[rung.ID]
		scratch := t.TempDir()

		mutant, err := ApplyMutRung(pristine, rung)
		if err != nil {
			t.Fatalf("rung %s: building mutant: %v", rung.ID, err)
		}

		verdict, err := gateFn(b.ModuleRoot, b.TargetRel, mutant, scratch)
		if err != nil {
			t.Fatalf("rung %s: running gate: %v", rung.ID, err)
		}

		if claimRung.GateRejected {
			gateRejectedIDs = append(gateRejectedIDs, rung.ID)
			if !verdict.BuildOK {
				anyClaimMismatch = true
				t.Errorf("gate-rejected rung %s must still BUILD — go build does not compile test files; got build failure:\n%s", rung.ID, verdict.BuildOutput)
			}
			if verdict.VetOK {
				anyClaimMismatch = true
				t.Errorf("gate-rejected rung %s was supposed to be rejected by go vet, but vet succeeded", rung.ID)
			} else if strings.TrimSpace(verdict.VetOutput) == "" {
				// A vet that rejected the mutant always says why. Silence
				// means the tool did not actually report a diagnostic, and a
				// GATE-REJECTED claim is the one assertion a malfunctioning
				// toolchain could otherwise satisfy by failing to run.
				anyClaimMismatch = true
				t.Errorf("gate-rejected rung %s: go vet failed but produced NO output — that is a toolchain malfunction, not a proven rejection", rung.ID)
			}
			continue
		}

		if !verdict.BuildOK || !verdict.VetOK {
			t.Fatalf("rung %s (%s): scored mutant failed the toolchain gate (build=%v vet=%v) — a rung that does not gate is a broken mutant, never a kill\nbuild output:\n%s\nvet output:\n%s",
				rung.ID, rung.Note, verdict.BuildOK, verdict.VetOK, verdict.BuildOutput, verdict.VetOutput)
		}

		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Base(b.TargetRel), mutant, 0)
		if err != nil {
			t.Fatalf("rung %s: parsing mutant in-process: %v", rung.ID, err)
		}
		// THE ROW PREDICATES MUST SEE THE PACKAGE, NOT JUST THE MUTANT. The
		// live guards evaluate the whole non-test file set (parser.ParseDir
		// with a _test.go filter, mode 0), so a one-entry map here would hide
		// from a DECL-style row exactly the sibling-file copy it exists to
		// find — scoring a kill as a SURVIVOR, which is the one error class
		// this harness exists to make impossible. The siblings are the
		// pristine ones: only the target file is mutated.
		files := make(map[string]*ast.File, len(siblings)+1)
		for name, f := range siblings {
			files[name] = f
		}
		files[filepath.Base(b.TargetRel)] = file

		live := map[string]bool{}
		for _, row := range b.Structural {
			if findings := row.Evaluate(files); len(findings) > 0 {
				live[row.Token] = true
			}
		}

		needed := map[string]bool{}
		if claimRung.Survives {
			for _, rr := range b.Runtime {
				needed[rr.Token] = true
			}
		} else {
			for _, tok := range claimRung.Kill {
				if _, ok := tokenToTest[tok]; ok {
					needed[tok] = true
				}
			}
		}

		var unknown []string
		if len(needed) > 0 {
			testToToken := make(map[string]string, len(needed))
			tests := make([]string, 0, len(needed))
			for tok := range needed {
				testName := tokenToTest[tok]
				tests = append(tests, testName)
				testToToken[testName] = tok
			}
			sort.Strings(tests)

			verdicts, err := testRowsFn(b.ModuleRoot, b.TargetRel, mutant, scratch, b.PkgRel, tests)
			if err != nil {
				t.Fatalf("rung %s: running runtime rows %v: %v", rung.ID, tests, err)
			}
			for testName, v := range verdicts {
				tok := testToToken[testName]
				switch v {
				case GateRowFail:
					live[tok] = true
				case GateRowSkip:
					unknown = append(unknown, tok)
					t.Logf("rung %s: runtime row %s (test %s) reported SKIP (UNKNOWN)", rung.ID, tok, testName)
					anyClaimMismatch = true
					t.Errorf("rung %s: runtime row %s SKIPped — a runtime row must run on every rung; a SKIP is never tolerated", rung.ID, tok)
				case GateRowPass:
					// row stayed green; nothing to record
				}
			}
		}

		liveSorted := make([]string, 0, len(live))
		for tok := range live {
			liveSorted = append(liveSorted, tok)
		}
		sort.Strings(liveSorted)
		sort.Strings(unknown)

		results.Scored = append(results.Scored, batchScoredRung{
			ID:      rung.ID,
			Live:    liveSorted,
			Unknown: unknown,
			Note:    rung.Note,
		})
	}
	results.GateRejectedCount = len(gateRejectedIDs)

	diffs := batchCompare(claims, results)
	for _, d := range diffs {
		anyClaimMismatch = true
		t.Errorf("%s", d)
	}

	guardAfter, err := os.ReadFile(b.GuardFile)
	if err != nil {
		t.Errorf("re-reading guard file %s for residue check: %v", b.GuardFile, err)
	} else if sha256.Sum256(guardAfter) != guardShaBefore {
		t.Errorf("%s changed on disk during the batch run: mutation residue survived a restored claim", b.GuardFile)
	}
	targetAfter, err := os.ReadFile(targetPath)
	if err != nil {
		t.Errorf("re-reading target %s for residue check: %v", targetPath, err)
	} else if sha256.Sum256(targetAfter) != targetShaBefore {
		t.Errorf("%s changed on disk during the batch run: mutation residue survived a restored claim", targetPath)
	}

	if anyClaimMismatch {
		t.Logf("%s", batchRegenerationBlock(b.Rungs, gateRejectedIDs, results.Scored, b.RequiredKills))
	}
}

// batchParseSiblings parses every OTHER non-test .go file in the target's
// own directory that belongs to the target's package, keyed by base name,
// so a rung's row predicates can be handed the same file set the live guard
// builds with parser.ParseDir.
//
// IT MIRRORS parser.ParseDir DELIBERATELY: same _test.go exclusion, same
// mode 0 (no comments, no positions beyond the fset), same one-package
// grouping — the package clause of the pristine target decides which package
// that is, so a directory holding a second package (or a `package main`
// sitting beside a library) contributes nothing, exactly as ParseDir's
// per-package map would give the guard. Subdirectories are not walked,
// because a Go package is one directory.
//
// The siblings are parsed ONCE and shared across every rung: they are the
// pristine bytes in all of them (only the target file is ever mutated), and
// the row predicates only read.
func batchParseSiblings(targetPath string, pristine []byte) (map[string]*ast.File, error) {
	fset := token.NewFileSet()
	targetFile, err := parser.ParseFile(fset, filepath.Base(targetPath), pristine, 0)
	if err != nil {
		return nil, fmt.Errorf("parsing pristine target %s: %w", targetPath, err)
	}
	pkgName := targetFile.Name.Name

	dir := filepath.Dir(targetPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading target directory %s: %w", dir, err)
	}

	siblings := map[string]*ast.File{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if name == filepath.Base(targetPath) {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parsing sibling %s: %w", filepath.Join(dir, name), err)
		}
		if f.Name.Name != pkgName {
			continue
		}
		siblings[name] = f
	}
	return siblings, nil
}

// batchCheckRegistryConsistency runs the fatal, structural consistency
// checks between the rung registry (b.Rungs) and the parsed header claims,
// before any mutant is ever built. A failure here means the header and the
// registry have drifted apart in a way no per-rung comparison could even be
// attempted against, so every check is a t.Fatalf.
func batchCheckRegistryConsistency(t batchT, b DelegationBatch, claims DelegationClaims) {
	t.Helper()

	registryIDs := make([]string, 0, len(b.Rungs))
	for _, r := range b.Rungs {
		registryIDs = append(registryIDs, r.ID)
	}
	claimIDs := make([]string, 0, len(claims.Rungs))
	for _, r := range claims.Rungs {
		claimIDs = append(claimIDs, r.ID)
	}
	sortedRegistry := append([]string(nil), registryIDs...)
	sort.Strings(sortedRegistry)
	sortedClaims := append([]string(nil), claimIDs...)
	sort.Strings(sortedClaims)
	if !batchStringSliceEqual(sortedRegistry, sortedClaims) {
		t.Fatalf("rung registry vs header claims mismatch: registry=%s claims=%s", batchFormatSet(sortedRegistry), batchFormatSet(sortedClaims))
	}

	definedSet := make(map[string]bool, len(claimIDs))
	for _, id := range claimIDs {
		definedSet[id] = true
	}
	var undefinedCited []string
	for _, id := range claims.Cited {
		if !definedSet[id] {
			undefinedCited = append(undefinedCited, id)
		}
	}
	if len(undefinedCited) > 0 {
		t.Fatalf("header cites rung id(s) not among the defined rungs: %s", batchFormatSet(undefinedCited))
	}

	allowedTokens := make(map[string]bool, len(b.Structural)+len(b.Runtime))
	for _, row := range b.Structural {
		allowedTokens[row.Token] = true
	}
	for _, row := range b.Runtime {
		allowedTokens[row.Token] = true
	}
	for _, r := range claims.Rungs {
		for _, tok := range r.Kill {
			if !allowedTokens[tok] {
				t.Fatalf("rung %s claims token %q, which is neither a structural nor a runtime row of this batch", r.ID, tok)
			}
		}
	}

	if !claims.HasTotals {
		t.Fatalf("header is missing its LADDER TOTALS line")
	}

	for _, tok := range b.RequiredKills {
		if _, ok := claims.Kills[tok]; !ok {
			t.Fatalf("token %q is required to have a KILLS line but has none", tok)
		}
		if _, ok := claims.Exclusive[tok]; !ok {
			t.Fatalf("token %q is required to have an EXCLUSIVE line but has none", tok)
		}
	}
}

// batchCompare is the pure comparison core: given the parsed header claims
// and the live-derived results table, it returns one diff string per
// mismatch (empty when everything reconciles). It performs no I/O and never
// touches *testing.T, so it can be — and is — unit-tested directly for
// every comparison case the batch makes: per-rung mismatch, survivor
// mismatch, KILLS mismatch, EXCLUSIVE derivation (including an empty
// exclusive set), totals mismatch, and UNKNOWN removal semantics.
//
// UNKNOWN IS REMOVED FROM THE ROLL-UPS TOO, NOT JUST FROM THE PER-RUNG
// COMPARISON. A SKIPped runtime row never sets live[tok], so a rung whose
// only claimed kill SKIPped reconciles per-rung (claimed {} vs live {}) and
// would then, left alone, fall into the DERIVED SURVIVORS, drop out of that
// token's derived KILLS, perturb every EXCLUSIVE set computed from kills and
// shift derived survivors= in TOTALS — a fan-out of spurious diffs from the
// one condition the harness just declared removed from comparison. So:
//
//   - a rung with no live kills but at least one UNKNOWN token is
//     INDETERMINATE, not a survivor, and is dropped from both the claimed
//     and the derived survivor sets (and from the totals' survivor count);
//   - KILLS tok ignores rungs that recorded tok as UNKNOWN on BOTH sides,
//     since "not in kills[tok]" is absence of evidence for them, not
//     evidence of a non-kill;
//   - EXCLUSIVE tok ignores, on both sides, every rung with ANY UNKNOWN
//     token, because exclusivity is a claim about the OTHER tokens on that
//     rung and one of them was not measured.
func batchCompare(claims DelegationClaims, results batchResults) []string {
	var diffs []string

	claimByID := make(map[string]ClaimRung, len(claims.Rungs))
	for _, r := range claims.Rungs {
		claimByID[r.ID] = r
	}

	kills := map[string][]string{}
	var survivors []string
	// unknownFor[tok] holds the rungs that measured nothing for tok;
	// anyUnknown holds every rung with at least one such token;
	// indeterminate holds those of them that also killed nothing live.
	unknownFor := map[string]map[string]bool{}
	anyUnknown := map[string]bool{}
	indeterminate := map[string]bool{}

	for _, sr := range results.Scored {
		claimRung := claimByID[sr.ID]
		claimed := batchSubtract(claimRung.Kill, sr.Unknown)
		sort.Strings(claimed)
		live := append([]string(nil), sr.Live...)
		sort.Strings(live)

		if !batchStringSliceEqual(claimed, live) {
			diffs = append(diffs, fmt.Sprintf("rung %s (%s): claimed kills %s, live kills %s", sr.ID, sr.Note, batchFormatSet(claimed), batchFormatSet(live)))
		}

		for _, tok := range sr.Unknown {
			if unknownFor[tok] == nil {
				unknownFor[tok] = map[string]bool{}
			}
			unknownFor[tok][sr.ID] = true
			anyUnknown[sr.ID] = true
		}

		for _, tok := range live {
			kills[tok] = append(kills[tok], sr.ID)
		}
		switch {
		case len(live) > 0:
			// killed something; not a survivor either way
		case len(sr.Unknown) > 0:
			indeterminate[sr.ID] = true
		default:
			survivors = append(survivors, sr.ID)
		}
	}
	for tok := range kills {
		sort.Strings(kills[tok])
	}
	sort.Strings(survivors)

	var claimedSurvivors []string
	for _, r := range claims.Rungs {
		if r.Survives && !indeterminate[r.ID] {
			claimedSurvivors = append(claimedSurvivors, r.ID)
		}
	}
	sort.Strings(claimedSurvivors)
	if !batchStringSliceEqual(claimedSurvivors, survivors) {
		diffs = append(diffs, fmt.Sprintf("survivors: claimed %s, derived %s", batchFormatSet(claimedSurvivors), batchFormatSet(survivors)))
	}

	killTokens := make([]string, 0, len(claims.Kills))
	for tok := range claims.Kills {
		killTokens = append(killTokens, tok)
	}
	sort.Strings(killTokens)
	for _, tok := range killTokens {
		want := batchSubtractSet(claims.Kills[tok], unknownFor[tok])
		sort.Strings(want)
		got := batchSubtractSet(kills[tok], unknownFor[tok])
		if !batchStringSliceEqual(want, got) {
			diffs = append(diffs, fmt.Sprintf("KILLS %s: claimed %s, derived %s", tok, batchFormatSet(want), batchFormatSet(got)))
		}
	}

	exclusiveTokens := make([]string, 0, len(claims.Exclusive))
	for tok := range claims.Exclusive {
		exclusiveTokens = append(exclusiveTokens, tok)
	}
	sort.Strings(exclusiveTokens)
	for _, tok := range exclusiveTokens {
		want := batchSubtractSet(claims.Exclusive[tok], anyUnknown)
		sort.Strings(want)
		got := batchSubtractSet(batchExclusive(tok, kills), anyUnknown)
		if !batchStringSliceEqual(want, got) {
			diffs = append(diffs, fmt.Sprintf("EXCLUSIVE %s: claimed %s, derived %s", tok, batchFormatSet(want), batchFormatSet(got)))
		}
	}

	if claims.HasTotals {
		defined := len(claims.Rungs)
		gateRejected := results.GateRejectedCount
		scored := defined - gateRejected
		survivorCount := len(survivors)
		want := claims.Totals
		// The header's survivors= counts every rung it claims survives; the
		// derived count cannot include the indeterminate ones, so discount
		// them from the claim as well rather than reporting a phantom diff.
		for _, r := range claims.Rungs {
			if r.Survives && indeterminate[r.ID] {
				want.Survivors--
			}
		}
		got := ClaimTotals{Defined: defined, Scored: scored, GateRejected: gateRejected, Survivors: survivorCount}
		if want != got {
			diffs = append(diffs, fmt.Sprintf("LADDER TOTALS: claimed defined=%d scored=%d gate-rejected=%d survivors=%d, derived defined=%d scored=%d gate-rejected=%d survivors=%d",
				want.Defined, want.Scored, want.GateRejected, want.Survivors, got.Defined, got.Scored, got.GateRejected, got.Survivors))
		}
	}

	return diffs
}

// batchExclusive computes token's derived exclusive kill set: the rungs it
// kills that no OTHER token in kills also kills.
func batchExclusive(token string, kills map[string][]string) []string {
	excluded := map[string]bool{}
	for other, ids := range kills {
		if other == token {
			continue
		}
		for _, id := range ids {
			excluded[id] = true
		}
	}
	var result []string
	for _, id := range kills[token] {
		if !excluded[id] {
			result = append(result, id)
		}
	}
	sort.Strings(result)
	return result
}

// batchSubtract returns a new slice holding set's elements that are not
// present in remove.
func batchSubtract(set, remove []string) []string {
	if len(remove) == 0 {
		return append([]string(nil), set...)
	}
	removeSet := make(map[string]bool, len(remove))
	for _, id := range remove {
		removeSet[id] = true
	}
	result := make([]string, 0, len(set))
	for _, id := range set {
		if !removeSet[id] {
			result = append(result, id)
		}
	}
	return result
}

// batchSubtractSet returns set's elements that are not present in remove
// (a nil remove subtracts nothing). It is batchSubtract's companion for the
// UNKNOWN roll-up reductions, where the removal side is already a set.
func batchSubtractSet(set []string, remove map[string]bool) []string {
	result := make([]string, 0, len(set))
	for _, id := range set {
		if !remove[id] {
			result = append(result, id)
		}
	}
	return result
}

// batchStringSliceEqual compares two string slices for equality, treating
// nil and empty as equivalent.
func batchStringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// batchFormatSet renders ids in claims-grammar brace-set syntax, e.g.
// "{G1, G2}" or "{}".
func batchFormatSet(ids []string) string {
	return "{" + strings.Join(ids, ", ") + "}"
}

// batchRegenerationBlock renders the harness's own derived truth back into
// claims-grammar syntax, so a legitimate re-measure after a claim mismatch
// is a paste of this block rather than a hand transcription. It refuses to
// render anything paste-able when any rung carries an UNKNOWN token — see
// the file header for why a reduced table must never be offered as a
// replacement for the recorded one.
func batchRegenerationBlock(rungs []MutRung, gateRejectedIDs []string, scored []batchScoredRung, requiredKills []string) string {
	var sb strings.Builder

	var notMeasured []string
	for _, sr := range scored {
		if len(sr.Unknown) > 0 {
			notMeasured = append(notMeasured, fmt.Sprintf("%s %s", sr.ID, batchFormatSet(sr.Unknown)))
		}
	}
	if len(notMeasured) > 0 {
		sort.Strings(notMeasured)
		sb.WriteString("NO REGENERATION BLOCK: this run did not measure every row, so a regenerated table would DELETE claims rather than re-measure them.\n")
		sb.WriteString("rows reported UNKNOWN (SKIPped): " + strings.Join(notMeasured, "; ") + "\n")
		sb.WriteString("re-run with the tooling those rows need (a SKIP is an error: every runtime row must run) before regenerating.\n")
		return sb.String()
	}

	sb.WriteString("REGENERATION BLOCK (paste to re-measure the header's claim lines):\n")

	gateRejectedSet := make(map[string]bool, len(gateRejectedIDs))
	for _, id := range gateRejectedIDs {
		gateRejectedSet[id] = true
	}
	resultByID := make(map[string]batchScoredRung, len(scored))
	for _, sr := range scored {
		resultByID[sr.ID] = sr
	}

	kills := map[string][]string{}
	survivorCount := 0
	for _, sr := range scored {
		if len(sr.Live) == 0 {
			survivorCount++
		}
		for _, tok := range sr.Live {
			kills[tok] = append(kills[tok], sr.ID)
		}
	}
	for tok := range kills {
		sort.Strings(kills[tok])
	}

	for _, r := range rungs {
		if gateRejectedSet[r.ID] {
			fmt.Fprintf(&sb, "%s  -> GATE-REJECTED(vet)\n", r.ID)
			continue
		}
		sr, ok := resultByID[r.ID]
		if !ok {
			continue
		}
		if len(sr.Live) == 0 {
			fmt.Fprintf(&sb, "%s  -> *** SURVIVES ***\n", r.ID)
			continue
		}
		live := append([]string(nil), sr.Live...)
		sort.Strings(live)
		fmt.Fprintf(&sb, "%s  -> %s\n", r.ID, strings.Join(live, ", "))
	}

	for _, tok := range requiredKills {
		fmt.Fprintf(&sb, "KILLS %s: %s\n", tok, batchFormatSet(kills[tok]))
	}
	for _, tok := range requiredKills {
		fmt.Fprintf(&sb, "EXCLUSIVE %s: %s\n", tok, batchFormatSet(batchExclusive(tok, kills)))
	}

	defined := len(rungs)
	gateRejected := len(gateRejectedIDs)
	scoredCount := defined - gateRejected
	fmt.Fprintf(&sb, "LADDER TOTALS: defined=%d scored=%d gate-rejected=%d survivors=%d\n", defined, scoredCount, gateRejected, survivorCount)

	return sb.String()
}
