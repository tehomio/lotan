// This file is the toolchain-gate half of the delegation-guard mutation
// harness (see delegation_claims.go for the claims grammar and
// delegation_mutate.go for how a mutant's bytes are built). It answers
// exactly one question for a given mutant: does it survive the Go
// toolchain?
//
// BOTH go build AND go vet MUST gate every mutation rung, run
// INDEPENDENTLY, and this is not belt-and-braces. `go build` never compiles
// _test.go files — that is simply not part of what "build" means — so a
// mutant that only breaks a test file (renames something a test calls,
// changes a signature a test depends on) passes `go build` cleanly and would
// be scored a SURVIVOR by a build-only gate, even though the guard's own
// test suite would refuse to compile against it. `go vet` DOES compile the
// package's test files as part of type-checking them, so it is vet, not
// build, that catches that class of mutant. The two verdicts are kept
// separate in GateVerdict (BuildOK, VetOK) rather than collapsed into one
// bool precisely so a caller can assert the split explicitly: a
// GATE-REJECTED(vet) rung must show BuildOK==true, VetOK==false, which is
// exactly the shape a build-only gate would misreport as a survivor.
//
// TOOLCHAIN ABSENCE IS AN ERROR, NEVER A SKIP. Every supported way these
// tests run — a developer machine with Go installed to build this very
// module, or CI's .github/workflows/go.yml — already has a `go` binary on hand,
// so a missing toolchain is not an expected, tolerable condition. Skipping
// silently here would delete the mutation-testing criterion for the whole run
// without any visible sign beyond a suspiciously fast `go test`. This package
// offers no escape hatch, because there is no legitimate machine where `go`
// is absent while `go test ./internal/testutil/...` is running at all.
//
// MUTANTS ARE NEVER WRITTEN INTO THE MODULE'S WORKING TREE. GateOverlay and
// GateTestRows both write the mutant's bytes to a file under the caller's
// own scratch directory (a t.TempDir(), by convention) and an -overlay JSON
// mapping the real target's absolute path to that scratch file, then invoke
// `go build`, `go vet` and `go test` with -overlay pointed at it. Both of
// those files really are on disk — the toolchain reads the replacement from
// a path, so it must be — but they live only under the scratch directory,
// and the target file inside the module is never opened for writing by this
// package, nor is any path the rest of the build reads. That is
// what makes the harness safe to run concurrently with anything else reading
// the tree, and what keeps a crashed run from leaving a mutated file behind
// for the next one to trip over.
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package testutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// GateVerdict is the outcome of running `go build` and `go vet` over a
// mutant, independently. BuildOutput/VetOutput carry the combined
// stdout+stderr of each run, for failure messages.
type GateVerdict struct {
	BuildOK bool
	VetOK   bool

	BuildOutput string
	VetOutput   string
}

// GateRowVerdict is one requested test's outcome from GateTestRows.
type GateRowVerdict int

// The three verdicts a requested runtime row can report. GateRowFail is the
// interesting one — it is what puts the row's token into a rung's LIVE kill
// set — and GateRowPass simply means the row stayed green under the mutant.
//
// GateRowSkip IS NOT A NEUTRAL THIRD VALUE. A skipped row measured nothing,
// so the batch runner treats its token as UNKNOWN and drops it from BOTH the
// claimed and the live set before comparing them, which silently shrinks the
// table the rung is scored against. RunDelegationBatch therefore treats a SKIP as an error: the rows are an
// obligation and a reduced comparison must not pass quietly.
const (
	GateRowPass GateRowVerdict = iota
	GateRowFail
	GateRowSkip
)

// GuardBatchInnerEnv names the environment variable GateTestRows sets on the
// `go test` subprocess it spawns, and that RunDelegationBatch checks in order
// to skip. It marks "you are already running inside a mutated overlay": a
// delegation batch that re-entered there would run the whole mutation ladder
// again inside an already-mutated subprocess. Producer and consumer must
// agree on the spelling, so both use this constant rather than a literal — a
// typo would fail OPEN (no skip, runaway re-entry), not red.
const GuardBatchInnerEnv = "SHACHAR_GUARDBATCH_INNER"

// gateGoTool resolves the active toolchain on PATH. A missing toolchain is
// a hard failure, never a skipped mutation gate.
func gateGoTool() (string, error) {
	if found, err := exec.LookPath("go"); err == nil {
		return found, nil
	}
	return "", fmt.Errorf("gate: no go toolchain found on PATH; a go toolchain is required here, never optional")
}

// gateOverlay is the JSON shape the go tool's -overlay flag expects: a map
// from the real (absolute) source path to the replacement file that should
// be read in its place.
type gateOverlay struct {
	Replace map[string]string `json:"Replace"`
}

// gateWriteOverlay writes mutant to scratch/mutant.go and an overlay.json
// beside it that replaces moduleRoot/targetRel with that file, returning the
// overlay.json path. Building the JSON through encoding/json rather than by
// hand keeps path escaping correct regardless of the platform or the
// characters in moduleRoot.
func gateWriteOverlay(moduleRoot, targetRel string, mutant []byte, scratch string) (string, error) {
	mutantPath := filepath.Join(scratch, "mutant.go")
	if err := os.WriteFile(mutantPath, mutant, 0o644); err != nil {
		return "", fmt.Errorf("gate: writing mutant file: %w", err)
	}

	absTarget, err := filepath.Abs(filepath.Join(moduleRoot, targetRel))
	if err != nil {
		return "", fmt.Errorf("gate: resolving absolute path for %s: %w", targetRel, err)
	}

	overlay := gateOverlay{Replace: map[string]string{absTarget: mutantPath}}
	data, err := json.MarshalIndent(overlay, "", "  ")
	if err != nil {
		return "", fmt.Errorf("gate: marshalling overlay JSON: %w", err)
	}

	overlayPath := filepath.Join(scratch, "overlay.json")
	if err := os.WriteFile(overlayPath, data, 0o644); err != nil {
		return "", fmt.Errorf("gate: writing overlay.json: %w", err)
	}
	return overlayPath, nil
}

// gateRunOverlaySubcommand runs `go <subcommand> -overlay <overlayPath>
// ./...` with cmd.Dir = moduleRoot, and reports whether it exited zero. A
// nonzero EXIT CODE from the subcommand itself is a verdict (false, not an
// error); a failure to even start the process is reported as err.
//
// TERMINATION BY SIGNAL IS AN ERROR, NOT A VERDICT. An *exec.ExitError also
// covers a process killed by a signal (OOM killer, SIGKILL, SIGSEGV in the
// toolchain), where Exited() is false and there is no exit code at all.
// Scoring that as "the subcommand said no" is the one place a toolchain
// malfunction could be read as a passing assertion: a GATE-REJECTED(vet)
// rung asserts exactly BuildOK && !VetOK, so a vet that was killed rather
// than run would confirm the claim while having measured nothing. Only a
// genuine, completed non-zero exit yields (false, out, nil).
func gateRunOverlaySubcommand(goTool, moduleRoot, overlayPath, subcommand string) (bool, string, error) {
	cmd := exec.Command(goTool, subcommand, "-overlay", overlayPath, "./...")
	cmd.Dir = moduleRoot
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, string(out), nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.Exited() {
		return false, string(out), nil
	}
	return false, string(out), fmt.Errorf("gate: running go %s -overlay %s ./... (dir=%s): %w", subcommand, overlayPath, moduleRoot, err)
}

// GateOverlay materializes mutant as an overlay replacing
// moduleRoot/targetRel and runs `go build -overlay ... ./...` followed by
// `go vet -overlay ... ./...`, both from moduleRoot, both against the SAME
// overlay. Both commands run regardless of whether the first one failed —
// the two verdicts are independent by design (see the package doc comment).
// scratch must be a directory the caller owns exclusively (a t.TempDir(),
// by convention); GateOverlay writes scratch/mutant.go and
// scratch/overlay.json into it and never touches anything under
// moduleRoot.
func GateOverlay(moduleRoot, targetRel string, mutant []byte, scratch string) (GateVerdict, error) {
	goTool, err := gateGoTool()
	if err != nil {
		return GateVerdict{}, err
	}
	overlayPath, err := gateWriteOverlay(moduleRoot, targetRel, mutant, scratch)
	if err != nil {
		return GateVerdict{}, err
	}

	buildOK, buildOut, err := gateRunOverlaySubcommand(goTool, moduleRoot, overlayPath, "build")
	if err != nil {
		return GateVerdict{}, err
	}
	vetOK, vetOut, err := gateRunOverlaySubcommand(goTool, moduleRoot, overlayPath, "vet")
	if err != nil {
		return GateVerdict{}, err
	}

	return GateVerdict{
		BuildOK:     buildOK,
		VetOK:       vetOK,
		BuildOutput: buildOut,
		VetOutput:   vetOut,
	}, nil
}

// gateTestEvent is the subset of `go test -json`'s test2json event shape
// this package cares about: one event per (Test, Action) transition.
type gateTestEvent struct {
	Action string `json:"Action"`
	Test   string `json:"Test"`
}

// GateTestRows runs the named tests of pkgRel (a package path relative to
// moduleRoot, e.g. "./internal/prompts") against the given mutant overlay,
// via `go test -overlay ... -count=1 -json -run '^(t1|t2|...)$' pkgRel`, and
// reports each requested test's last recorded pass/fail/skip verdict.
//
// The subprocess is run with SHACHAR_GUARDBATCH_INNER=1 set, so that if
// pkgRel is itself a package whose own delegation batch test would
// otherwise re-enter (running the whole mutation ladder again inside this
// already-mutated subprocess), that inner test observes the variable and
// skips — belt-and-braces alongside the anchored -run regex, which should
// already exclude it by name.
//
// A requested test that reports NO verdict at all — typically because the
// mutant broke compilation of the test package, which go vet also would
// have caught — is an error naming it, distinct from the process's own exit
// status (which is otherwise ignored: `go test` exits non-zero on ANY
// failing test, which is an expected, normal outcome here, not a harness
// error).
func GateTestRows(moduleRoot, targetRel string, mutant []byte, scratch, pkgRel string, tests []string) (map[string]GateRowVerdict, error) {
	goTool, err := gateGoTool()
	if err != nil {
		return nil, err
	}
	overlayPath, err := gateWriteOverlay(moduleRoot, targetRel, mutant, scratch)
	if err != nil {
		return nil, err
	}

	quoted := make([]string, len(tests))
	for i, name := range tests {
		quoted[i] = regexp.QuoteMeta(name)
	}
	runRegex := "^(" + strings.Join(quoted, "|") + ")$"

	cmd := exec.Command(goTool, "test", "-overlay", overlayPath, "-count=1", "-json", "-run", runRegex, pkgRel)
	cmd.Dir = moduleRoot
	cmd.Env = append(os.Environ(), GuardBatchInnerEnv+"=1")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	requested := make(map[string]bool, len(tests))
	for _, name := range tests {
		requested[name] = true
	}

	verdicts := make(map[string]GateRowVerdict)
	parsedAny := false
	for _, line := range bytes.Split(stdout.Bytes(), []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev gateTestEvent
		// test2json emits exactly one JSON object per line, but a stray
		// non-JSON line (e.g. build output ahead of the JSON stream) is
		// tolerated by simply skipping it rather than failing the whole
		// parse.
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Test == "" || !requested[ev.Test] {
			continue
		}
		parsedAny = true
		switch ev.Action {
		case "pass":
			verdicts[ev.Test] = GateRowPass
		case "fail":
			verdicts[ev.Test] = GateRowFail
		case "skip":
			verdicts[ev.Test] = GateRowSkip
		}
	}

	if !parsedAny {
		combined := stdout.String() + stderr.String()
		if runErr != nil {
			return nil, fmt.Errorf("gate: go test -overlay %s -run %s %s produced no parseable test2json events: %w\n%s", overlayPath, runRegex, pkgRel, runErr, combined)
		}
		return nil, fmt.Errorf("gate: go test -overlay %s -run %s %s produced no parseable test2json events\n%s", overlayPath, runRegex, pkgRel, combined)
	}

	var missing []string
	for _, name := range tests {
		if _, ok := verdicts[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("gate: no verdict recorded for test(s) %s (a likely compile failure of the mutated test package): %s%s", strings.Join(missing, ", "), stdout.String(), stderr.String())
	}

	return verdicts, nil
}
