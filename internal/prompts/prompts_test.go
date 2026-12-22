package prompts

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// write creates relative under repoRoot with the given text and returns its
// full path, making the parent directories it needs.
func write(t *testing.T, repoRoot, relative, text string) string {
	t.Helper()
	full := filepath.Join(repoRoot, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", relative, err)
	}
	if err := os.WriteFile(full, []byte(text), 0o644); err != nil {
		t.Fatalf("write %s: %v", relative, err)
	}
	return full
}

// baseConfig returns a DefaultConfig fixture rooted at a fresh temp
// directory.
func baseConfig(t *testing.T) config.Config {
	t.Helper()
	return config.DefaultConfig(t.TempDir())
}

// -- Expand ------------------------------------------------------------

func TestExpandGlobsAndPlainPathsBothResolve(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	write(t, cfg.RepoRoot, ".beads/formulas/build.formula.toml", "a")
	write(t, cfg.RepoRoot, ".beads/formulas/build-direct.formula.toml", "b")

	found := Expand(cfg.RepoRoot, []string{
		".lotan/skills/scheduler.md",
		".beads/formulas/build*.formula.toml",
	})

	names := make([]string, len(found))
	for i, path := range found {
		names[i] = filepath.Base(path)
	}
	// Sorted by full path, so ".beads/..." precedes ".lotan/...".
	want := []string{"build-direct.formula.toml", "build.formula.toml", "scheduler.md"}
	if len(names) != len(want) {
		t.Fatalf("Expand returned %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("Expand()[%d] = %q, want %q (full: %v)", i, names[i], want[i], found)
		}
	}
}

func TestExpandAPatternMatchingNothingIsNotAnError(t *testing.T) {
	cfg := baseConfig(t)

	if found := Expand(cfg.RepoRoot, []string{"nowhere/at/all.md"}); len(found) != 0 {
		t.Fatalf("Expand() = %v, want empty", found)
	}
}

func TestExpandBlankEntriesAreIgnored(t *testing.T) {
	cfg := baseConfig(t)

	if found := Expand(cfg.RepoRoot, []string{"", "   "}); len(found) != 0 {
		t.Fatalf("Expand() = %v, want empty", found)
	}
}

func TestExpandADirectoryMatchedByAGlobIsNotAPrompt(t *testing.T) {
	cfg := baseConfig(t)
	if err := os.MkdirAll(filepath.Join(cfg.RepoRoot, ".agents"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if found := Expand(cfg.RepoRoot, []string{".agents*"}); len(found) != 0 {
		t.Fatalf("Expand() = %v, want empty (a directory is not a prompt file)", found)
	}
}

func TestExpandAnUnusablePatternIsSkippedRatherThanRaised(t *testing.T) {
	// Defence in depth: config.RequireUsablePatterns refuses "x**y" at load
	// time (fspath.ValidatePattern's "**" refusal), but a Config built directly
	// in code — as this test, and any caller resolving every tick, does —
	// never passes the loader. Expand must not let one bad pattern cost the
	// whole call.
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, "real.md", "text")

	found := Expand(cfg.RepoRoot, []string{"x**y", "real.md"})
	if len(found) != 1 || filepath.Base(found[0]) != "real.md" {
		t.Fatalf("Expand() = %v, want just real.md", found)
	}
}

func TestExpandAnAbsolutePathIsKeptOnlyWhenItIsAFile(t *testing.T) {
	cfg := baseConfig(t)
	file := write(t, cfg.RepoRoot, "outside.md", "text")
	dir := filepath.Join(cfg.RepoRoot, "adir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	missing := filepath.Join(cfg.RepoRoot, "gone.md")

	found := Expand(cfg.RepoRoot, []string{file, dir, missing})
	if len(found) != 1 || found[0] != file {
		t.Fatalf("Expand() = %v, want just %q (a file is kept, a directory and a "+
			"missing absolute path are dropped)", found, file)
	}
}

// -- what makes up each fingerprint -------------------------------------

func TestResolveRewritingADocumentByteForByteIsNotAChange(t *testing.T) {
	cfg := baseConfig(t)
	doc := write(t, cfg.RepoRoot, ".lotan/workflows/build.md", "do the thing")
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md"}
	before := Resolve(cfg).Worker

	if err := os.WriteFile(doc, []byte("do the thing"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}

	if after := Resolve(cfg).Worker; after != before {
		t.Fatalf("Resolve(cfg).Worker changed after a byte-identical rewrite: %q -> %q", before, after)
	}
}

// TestResolveChangingTheWorkerCommandMovesTheWorkerPrompt is one of the
// two-author property's two required rows: cfg.Worker.Command changes with
// every watched file byte-identical, and Prompts.Worker must move. Without
// this, the fingerprint would only cover the files listed and miss the half
// of the prompt the operator writes directly into [worker] command.
func TestResolveChangingTheWorkerCommandMovesTheWorkerPrompt(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/workflows/build.md", "do the thing")
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md"}
	cfg.Worker.Command = []string{"agent", "/build {bead}"}
	before := Resolve(cfg).Worker

	cfg.Worker.Command = []string{"agent", "/build {bead} carefully"}

	if after := Resolve(cfg).Worker; after == before {
		t.Fatalf("Resolve(cfg).Worker unchanged after changing cfg.Worker.Command")
	}
}

// TestPromptsFingerprintCoversResearchCommand: [worker] research_command is the
// template a Research pane's instructions are expanded from, so changing it
// with every watched file and the build command byte-identical must move
// Prompts.Worker — and must move nothing else Resolve reports.
func TestPromptsFingerprintCoversResearchCommand(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/workflows/build.md", "do the thing")
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md"}
	cfg.Prompts.Supervisor = []string{".lotan/skills/scheduler.md"}
	cfg.Worker.Command = []string{"agent", "/build {bead}"}
	cfg.Worker.ResearchCommand = []string{"agent", "/research {bead}"}
	before := Resolve(cfg)

	cfg.Worker.ResearchCommand = []string{"agent", "/research {bead} carefully"}
	after := Resolve(cfg)

	if after.Worker == before.Worker {
		t.Fatalf("Resolve(cfg).Worker unchanged after changing cfg.Worker.ResearchCommand")
	}
	if after.Supervisor != before.Supervisor {
		t.Errorf("Supervisor moved %q -> %q; research_command is not the supervisor's prompt", before.Supervisor, after.Supervisor)
	}
	if !slices.Equal(after.SupervisorPaths, before.SupervisorPaths) || !slices.Equal(after.WorkerPaths, before.WorkerPaths) {
		t.Errorf("watched paths moved: supervisor %v -> %v, worker %v -> %v",
			before.SupervisorPaths, after.SupervisorPaths, before.WorkerPaths, after.WorkerPaths)
	}

	// Unset and set are different prompts too: binding research_command for
	// the first time is a change of instructions.
	cfg.Worker.ResearchCommand = []string{}
	if unset := Resolve(cfg).Worker; unset == after.Worker || unset == before.Worker {
		t.Fatalf("Resolve(cfg).Worker with research_command unset = %q, want it distinct from both bound values", unset)
	}

	// The digest is research_command's words hashed after the build command's
	// and before the injected sentences, in that order.
	cfg.Worker.ResearchCommand = []string{"agent", "/research {bead}"}
	extras := append(append(slices.Clone(cfg.Worker.Command), cfg.Worker.ResearchCommand...), config.InjectedPrompts()...)
	if want := Digest(Expand(cfg.RepoRoot, cfg.Prompts.Worker), extras); Resolve(cfg).Worker != want {
		t.Fatalf("Resolve(cfg).Worker = %q, want Digest over command, research_command, injected = %q", Resolve(cfg).Worker, want)
	}
}

// TestPromptsFingerprintCoversAcceptanceCommand verifies that [worker]
// acceptance_command contributes to Prompts.Worker without moving Supervisor.
func TestPromptsFingerprintCoversAcceptanceCommand(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/workflows/build.md", "do the thing")
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md"}
	cfg.Prompts.Supervisor = []string{".lotan/skills/scheduler.md"}
	cfg.Worker.Command = []string{"agent", "/build {bead}"}
	cfg.Worker.AcceptanceCommand = []string{"agent", "/acceptance {bead}"}
	before := Resolve(cfg)

	cfg.Worker.AcceptanceCommand = []string{"agent", "/acceptance {bead} --strict"}
	after := Resolve(cfg)

	if after.Worker == before.Worker {
		t.Fatalf("Resolve(cfg).Worker unchanged after changing cfg.Worker.AcceptanceCommand")
	}
	if after.Supervisor != before.Supervisor {
		t.Errorf("Supervisor moved %q -> %q; acceptance_command is not the supervisor's prompt", before.Supervisor, after.Supervisor)
	}
	cfg.Worker.AcceptanceCommand = nil
	if unset := Resolve(cfg).Worker; unset == after.Worker || unset == before.Worker {
		t.Fatalf("Resolve(cfg).Worker with acceptance_command unset = %q, want it distinct from bound values", unset)
	}
}

// TestResolveChangingTheSkillCommandMovesTheSupervisorPrompt is the other
// two-author row: cfg.Compact.SkillCommand changes with every watched file
// byte-identical, and Prompts.Supervisor must move — pointing the brief at a
// different command is as much a change of instructions as editing the
// runbook it names.
func TestResolveChangingTheSkillCommandMovesTheSupervisorPrompt(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	cfg.Prompts.Supervisor = []string{".lotan/skills/scheduler.md"}
	cfg.Compact.SkillCommand = "/scheduler"
	before := Resolve(cfg).Supervisor

	cfg.Compact.SkillCommand = "/other-runbook"

	if after := Resolve(cfg).Supervisor; after == before {
		t.Fatalf("Resolve(cfg).Supervisor unchanged after changing cfg.Compact.SkillCommand")
	}
}

func TestResolveTheTwoAudiencesDoNotShareAFingerprint(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	doc := write(t, cfg.RepoRoot, ".lotan/workflows/build.md", "workflow")
	cfg.Prompts.Supervisor = []string{".lotan/skills/scheduler.md"}
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md"}
	before := Resolve(cfg)

	if err := os.WriteFile(doc, []byte("workflow, edited"), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	after := Resolve(cfg)

	if after.Worker == before.Worker {
		t.Fatalf("Resolve(cfg).Worker unchanged after editing a worker document")
	}
	if after.Supervisor != before.Supervisor {
		t.Fatalf("Resolve(cfg).Supervisor changed (%q -> %q) after editing only a worker document",
			before.Supervisor, after.Supervisor)
	}
}

func TestResolveReportsTheFilesItActuallyCovered(t *testing.T) {
	cfg := baseConfig(t)
	write(t, cfg.RepoRoot, ".lotan/skills/scheduler.md", "runbook")
	cfg.Prompts.Supervisor = []string{".lotan/skills/scheduler.md"}
	cfg.Prompts.Worker = []string{}

	resolved := Resolve(cfg)

	if len(resolved.SupervisorPaths) != 1 || filepath.Base(resolved.SupervisorPaths[0]) != "scheduler.md" {
		t.Fatalf("SupervisorPaths = %v, want just scheduler.md", resolved.SupervisorPaths)
	}
	if len(resolved.WorkerPaths) != 0 {
		t.Fatalf("WorkerPaths = %v, want empty", resolved.WorkerPaths)
	}
}

// -- the two empty rules -------------------------------------------------

func TestResolveNoSupervisorPromptConfiguredIsNeverAChange(t *testing.T) {
	cfg := baseConfig(t)
	cfg.Prompts.Supervisor = []string{}

	resolved := Resolve(cfg)

	if resolved.Supervisor != "" {
		t.Fatalf("Supervisor = %q, want \"\" (the off position)", resolved.Supervisor)
	}
	if resolved.SupervisorChangedFrom("anything-at-all") {
		t.Fatalf("SupervisorChangedFrom reported a change against the unconfigured off position")
	}
}

// TestResolveAConfiguredButCurrentlyEmptySupervisorStillHashes is the arm of
// the two-armed condition a bare "supervisorPaths non-empty" reading would
// miss: the list names a pattern, nothing on disk matches it yet, and the
// hash must still be non-empty so a file that appears later reads as a
// change from "matched nothing" rather than from "off".
func TestResolveAConfiguredButCurrentlyEmptySupervisorStillHashes(t *testing.T) {
	cfg := baseConfig(t)
	cfg.Prompts.Supervisor = []string{"nowhere/at/all.md"}

	resolved := Resolve(cfg)

	if resolved.Supervisor == "" {
		t.Fatalf("Supervisor = \"\", want a non-empty hash: the list is configured, even though it matches nothing yet")
	}
}

func TestResolveTheWorkerDigestIsNeverEmpty(t *testing.T) {
	cfg := baseConfig(t)
	cfg.Prompts.Worker = []string{}
	cfg.Worker.Command = []string{}

	if resolved := Resolve(cfg).Worker; resolved == "" {
		t.Fatalf("Worker = \"\", want non-empty: config.InjectedPrompts() is always part of it")
	}
}

func TestSupervisorChangedFromAFirstReadingIsABaselineRatherThanAChange(t *testing.T) {
	// Without this, the tick after this feature ships would reset a
	// supervisor that had just started the loop, for an edit nobody made.
	p := Prompts{Supervisor: "abc"}
	if p.SupervisorChangedFrom("") {
		t.Fatalf("SupervisorChangedFrom(\"\") reported a change against an empty (never-recorded) baseline")
	}
}

func TestSupervisorChangedFromAMovedReadingIsAChange(t *testing.T) {
	p := Prompts{Supervisor: "abc"}
	if !p.SupervisorChangedFrom("def") {
		t.Fatalf("SupervisorChangedFrom(%q) reported no change from %q", "abc", "def")
	}
}

func TestSupervisorChangedFromAnUnchangedReadingIsNotAChange(t *testing.T) {
	p := Prompts{Supervisor: "abc"}
	if p.SupervisorChangedFrom("abc") {
		t.Fatalf("SupervisorChangedFrom(%q) reported a change against an identical recorded value", "abc")
	}
}

// -- Digest ---------------------------------------------------------------

func TestDigestAFileAppearingMovesTheDigestEvenWithIdenticalBytes(t *testing.T) {
	root := t.TempDir()
	first := write(t, root, "a.md", "same")
	second := write(t, root, "b.md", "same")

	if Digest([]string{first}, nil) == Digest([]string{first, second}, nil) {
		t.Fatalf("Digest was unchanged when an identical-content file was added — paths must be hashed, not just bytes")
	}
}

func TestDigestAnUnreadableFileCountsAsAChangeRatherThanAnError(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "gone.md")

	if Digest([]string{missing}, nil) == Digest(nil, nil) {
		t.Fatalf("Digest of a vanished path matched Digest of nothing at all — a vanished file must read as a change")
	}
}

// hashInGivenOrder replicates Digest's byte stream EXACTLY, except it does
// not re-sort: it hashes paths in whatever order the caller hands it. This
// is what lets TestExpandAndDigestSortByteWise compute the
// hash a component-wise-sort mutant would actually produce (Digest itself
// always re-sorts internally, so feeding it a pre-shuffled slice can never
// observe what a broken internal comparator would do — only a hash computed
// independently, in an explicit order, can).
func hashInGivenOrder(paths []string, extras []string) string {
	sha := sha256.New()
	for _, path := range paths {
		sha.Write([]byte(path))
		data, err := os.ReadFile(path)
		if err != nil {
			data = []byte(fmt.Sprintf("<unreadable: %v>", err))
		}
		sha.Write(data)
		sha.Write([]byte{0})
	}
	for _, extra := range extras {
		sha.Write([]byte(extra))
		sha.Write([]byte{0})
	}
	return hex.EncodeToString(sha.Sum(nil))
}

// TestExpandAndDigestSortByteWise pins Expand's exact output order AND the
// hash Digest produces over it, for a repo holding both "a/b.md" and
// "a-1.md".
//
// Paths are sorted byte-wise ('-' is 0x2D, '/' is 0x2F), so "a-1.md" comes
// BEFORE "a/b.md". A component-wise sort would reverse them and feed the hash a
// different byte stream, silently moving the prompt fingerprint.
//
// Digest itself always re-sorts its input (see Digest's doc comment), so
// merely calling Digest with a shuffled slice cannot exercise a broken
// INTERNAL comparator — only comparing against a hash computed
// independently, in an explicitly named order (hashInGivenOrder above), can.
func TestExpandAndDigestSortByteWise(t *testing.T) {
	root := t.TempDir()
	nested := write(t, root, "a/b.md", "nested")
	dashed := write(t, root, "a-1.md", "dashed")

	found := Expand(root, []string{"a/b.md", "a-1.md"})
	if len(found) != 2 || found[0] != dashed || found[1] != nested {
		t.Fatalf("Expand order = %v, want [%q, %q] (byte-wise: \"a-1.md\" < \"a/b.md\")",
			found, dashed, nested)
	}

	byteWiseHash := hashInGivenOrder([]string{dashed, nested}, nil)
	otherHash := hashInGivenOrder([]string{nested, dashed}, nil)
	if byteWiseHash == otherHash {
		t.Fatalf("the two orderings produced the same hash %q — this fixture does not "+
			"exercise the sort", byteWiseHash)
	}

	got := Digest(found, nil)
	if got != byteWiseHash {
		t.Fatalf("Digest(found) = %q, want the byte-wise-ordered hash %q", got, byteWiseHash)
	}
	// Digest must also order an unsorted input, without touching it.
	in := []string{nested, dashed}
	if got := Digest(in, nil); got != byteWiseHash {
		t.Fatalf("Digest(unsorted) = %q, want %q", got, byteWiseHash)
	}
	if in[0] != nested || in[1] != dashed {
		t.Fatalf("Digest reordered the caller's slice: %v", in)
	}
}

// -- Resolve over a fixture repo ------------------------------------------

// -- regular files only: the S_ISREG rows -------------------------------
//
// Every row below exists because `!info.IsDir()` — which is what both
// filters here used to be — is not a regular-file test. The unit-level
// contract of the primitive itself lives in fspath; what these rows add is
// that internal/prompts actually CALLS it, on both branches, and that the
// resulting fingerprint is the one over regular files only. fspath's rows
// cannot prove either of those, and this package's rows cannot be replaced
// by them.

// mkfifoAt and socketAt build the two non-regular, non-directory entries
// used below. Neither needs privilege — which is the point: CI runs as root
// and `mise run go:test` passes no -v, so a row that skipped for an
// unprivileged user would be deleted silently exactly where it gates a merge.
func mkfifoAt(t *testing.T, path string) string {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
	return path
}

// shortFixtureDir is t.TempDir with one property t.TempDir cannot offer: a
// SHORT path. A unix socket address is capped at 108 bytes by the kernel
// (sizeof sockaddr_un.sun_path), and t.TempDir names its directory after the
// TEST, so a descriptive test name plus a long TMPDIR overruns the cap and
// bind(2) fails EINVAL — which reads as a broken fixture, not as the code
// under test. Measured: it really does fail here for the golden row
// below. Used only by the rows that create a socket.
func shortFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sh")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func socketAt(t *testing.T, path string) string {
	t.Helper()
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix %s: %v", path, err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return path
}

// TestExpandANonRegularFileMatchedByAGlobIsNotAPrompt is the glob branch's
// S_ISREG row. A socket and a FIFO both match "*.md" as readily as a
// document does, and both are non-directories, so a negated directory test
// keeps them and puts them in the digest.
func TestExpandANonRegularFileMatchedByAGlobIsNotAPrompt(t *testing.T) {
	cfg := config.DefaultConfig(shortFixtureDir(t))
	real := write(t, cfg.RepoRoot, "real.md", "text")
	socketAt(t, filepath.Join(cfg.RepoRoot, "s.md"))
	mkfifoAt(t, filepath.Join(cfg.RepoRoot, "p.md"))

	found := Expand(cfg.RepoRoot, []string{"*.md"})
	if len(found) != 1 || found[0] != real {
		t.Fatalf("Expand() = %v, want just %q — a socket and a FIFO matched by the "+
			"glob are not prompts (Path.is_file() is S_ISREG, not !is_dir())", found, real)
	}
}

// TestExpandAnAbsoluteNonRegularFileIsDropped is the same rule on the
// absolute branch, which stats its own text and never reaches fspath.Glob.
// /dev/null rather than a mknod'd node: creating a device node needs root,
// naming one in a config does not.
func TestExpandAnAbsoluteNonRegularFileIsDropped(t *testing.T) {
	cfg := baseConfig(t)
	fifo := mkfifoAt(t, filepath.Join(cfg.RepoRoot, "p.md"))

	for _, path := range []string{"/dev/null", fifo} {
		if found := Expand(cfg.RepoRoot, []string{path}); len(found) != 0 {
			t.Errorf("Expand([%q]) = %v, want empty — an absolute path naming a "+
				"non-regular file is not a prompt", path, found)
		}
	}
}

// TestExpandAnAbsolutePathSpelledWithATrailingSlashIsStillAFile pins the
// PARSE half of the regular-file test. "/srv/prompts/brief.md/" is a spelling
// a config file can carry; cleaning the path drops the trailing separator, so
// it stats a regular file and keeps it, while a raw stat(2) of the untouched
// text gets ENOTDIR from the kernel and drops it.
func TestExpandAnAbsolutePathSpelledWithATrailingSlashIsStillAFile(t *testing.T) {
	cfg := baseConfig(t)
	file := write(t, cfg.RepoRoot, "brief.md", "text")

	found := Expand(cfg.RepoRoot, []string{file + "/"})
	if len(found) != 1 || found[0] != file {
		t.Fatalf("Expand([%q]) = %v, want just %q — the trailing "+
			"separator is cleaned away before it stats", file+"/", found, file)
	}
}

// withinDeadline runs call on another goroutine and fails the test if it has
// not returned in ten seconds.
//
// EVERY probe that touches a FIFO goes through this, and the indirection is
// the point rather than an inconvenience: os.ReadFile on a FIFO blocks in
// open(2) until a writer appears, with no timeout to expire and no partial
// result, so a regression of readRegularFile's guard would wedge `go test`
// until its own ten-minute panic — which reports a hung test binary rather
// than the behaviour that broke. A row that cannot state its own failure is
// worth less than no row.
//
// The goroutine is left blocked when the deadline fires. That is deliberate:
// it cannot be cancelled (a blocked open is not interruptible from Go), the
// test is already failing, and the process is about to exit.
func withinDeadline(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s blocked for 10s: opening a FIFO for reading waits for a writer "+
			"that never comes, so this is an unbounded hang of every tick", what)
	}
}

// TestDigestDoesNotBlockOnAFifo is the row for the worst consequence of
// getting the regular-file test wrong: not a fingerprint that disagrees, but
// a tick that never finishes.
//
// Digest is exercised DIRECTLY, not only through Resolve, and the two probes
// pin two INDEPENDENT lines of defence. Expand's filter is what keeps a FIFO
// from ever reaching Digest; readRegularFile's fstat is what saves an
// exported Digest whose doc comment says plainly that its contract does not
// depend on Expand's. Removing either one alone leaves this test green
// through the other, which is why both probes are here.
func TestDigestDoesNotBlockOnAFifo(t *testing.T) {
	cfg := baseConfig(t)
	fifo := mkfifoAt(t, filepath.Join(cfg.RepoRoot, "p.md"))
	cfg.Prompts.Worker = []string{"*.md"}

	withinDeadline(t, "Digest over a FIFO path handed in directly",
		func() { Digest([]string{fifo}, nil) })
	withinDeadline(t, "Resolve with a FIFO matched by a worker glob",
		func() { Resolve(cfg) })
}

// -- the S_ISREG rows, stated as fingerprints ------------------------------

// -- an unstattable match takes the whole pattern with it ----------------
//
// A pattern is dropped entirely — every match it had already resolved
// included — the moment one match's regular-file test fails to answer.
// Keeping the matches that resolved fine looks obviously more useful, but it
// would make the watched set depend on which match happened to be
// unstattable, which splits the fingerprint.
//
// THE TRIGGER IS ENAMETOOLONG, NOT A chmod, AND THAT IS THE POINT. The
// natural way to make stat fail is a directory that is readable but not
// searchable — and root bypasses the search bit, so under uid 0 both files
// resolve and the row proves nothing. CI runs as
// uid 0 and `mise run go:test` passes no -v, so a chmod-guarded row is
// deleted in silence exactly where it gates the merge. PATH_MAX is enforced
// for every uid, so the fixture below holds under both: Expand answers an
// empty list under uid 1000 and uid 0 alike, where an Expand that dropped only
// the offending match would answer [<deep_root>/a.md].
//
// The chmod row is kept as its unprivileged companion because it is the case
// operators actually hit; it is guarded and it is NOT what proves the
// criterion.

// -- the read cap ---------------------------------------------------------

// sparseFile makes a regular file of exactly size bytes without writing
// them: truncate leaves a hole that reads back as zeros, so a 16 MiB fixture
// costs no disk and no time. The bytes are what readRegularFile counts, and
// a hole yields bytes like any other extent.
func sparseFile(t *testing.T, path string, size int64) string {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create(%s): %v", path, err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatalf("Truncate(%s, %d): %v", path, size, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(%s): %v", path, err)
	}
	return path
}

// TestReadRegularFileReadsAFileExactlyAtTheCap pins the boundary from below:
// the cap is the largest size still read WHOLE, not the first size refused.
// Without this row a cap that refused at exactly maxDigestBytes would pass
// the refusal test below and quietly shrink the accepted range by a byte.
func TestReadRegularFileReadsAFileExactlyAtTheCap(t *testing.T) {
	path := sparseFile(t, filepath.Join(t.TempDir(), "at-cap.md"), maxDigestBytes)

	data, err := readRegularFile(path)
	if err != nil {
		t.Fatalf("readRegularFile at the cap: %v", err)
	}
	if len(data) != maxDigestBytes {
		t.Errorf("len(data) = %d, want %d — a file at the cap must be read whole", len(data), maxDigestBytes)
	}
}

// TestReadRegularFileRefusesOneByteOverTheCap pins the boundary from above,
// and pins REFUSAL specifically: a truncating read would return
// maxDigestBytes bytes and no error, hashing a prefix.
func TestReadRegularFileRefusesOneByteOverTheCap(t *testing.T) {
	path := sparseFile(t, filepath.Join(t.TempDir(), "over-cap.md"), maxDigestBytes+1)

	data, err := readRegularFile(path)
	if err == nil {
		t.Fatalf("readRegularFile returned %d bytes and no error, want a refusal — "+
			"a silent truncation would hash a prefix", len(data))
	}
	if !strings.Contains(err.Error(), "cap") {
		t.Errorf("err = %v, want it to say the read cap is what refused", err)
	}
}

// TestDigestFoldsAnOverSizedFileInAsUnreadable is the same refusal seen from
// Digest, which is the only caller. The marker is what keeps the digest
// change-sensitive: an over-sized file must still contribute SOMETHING that
// differs from the file not being listed at all.
func TestDigestFoldsAnOverSizedFileInAsUnreadable(t *testing.T) {
	dir := t.TempDir()
	over := sparseFile(t, filepath.Join(dir, "over-cap.md"), maxDigestBytes+1)

	got := Digest([]string{over}, nil)
	if got == Digest(nil, nil) {
		t.Error("digest of an over-sized file equals the empty digest — it contributed nothing")
	}

	sha := sha256.New()
	sha.Write([]byte(over))
	if _, err := sha.Write(fmt.Appendf(nil, "<unreadable: %s: larger than the %d-byte read cap>", over, maxDigestBytes)); err != nil {
		t.Errorf("I/O: %v", err)
	}
	sha.Write([]byte{0})
	if want := hex.EncodeToString(sha.Sum(nil)); got != want {
		t.Errorf("Digest = %s, want %s — the over-cap marker is not the one folded in", got, want)
	}
}

// TestReadRegularFileReadsASizeZeroRegularFileThatHasContent pins the
// PREMISE the cap's shape rests on: for a regular file, st_size and the
// number of bytes a read yields are two different things — every readable
// file under /proc reports 0 and yields content. That is why the cap is
// spelled as a bound on bytes READ.
//
// WHAT THIS ROW DOES NOT DO, stated plainly because the name it first
// carried claimed otherwise: it does not kill a cap written as
// `info.Size() > maxDigestBytes`. Such a cap also passes here — it declines
// to refuse, then reads unbounded — and killing it needs a regular file that
// reports a small size and yields more than 16 MiB, which nothing portable
// produces. The argument against the stat-size spelling is in
// readRegularFile's comment and is a design one, not a tested one.
//
// /proc/self/status is world-readable, so this row runs identically as root
// and as anyone else — it neither skips nor branches on privilege.
func TestReadRegularFileReadsASizeZeroRegularFileThatHasContent(t *testing.T) {
	const path = "/proc/self/status"
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v — this suite targets Linux", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatalf("%s is mode %s size %d, want a regular file reporting size 0 — "+
			"the premise of this test no longer holds", path, info.Mode(), info.Size())
	}

	data, err := readRegularFile(path)
	if err != nil {
		t.Fatalf("readRegularFile(%s): %v", path, err)
	}
	if len(data) == 0 {
		t.Error("read 0 bytes from a size-0 regular file that has content — " +
			"the read length is coming from the stat size, not from the file")
	}
}

func TestDefaultPromptRelocation(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")
	t.Setenv(config.WorkerCmdEnv, "")
	root := t.TempDir()
	cfg, err := config.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	const skill = ".lotan/skills/lotan-woodpecker-logs.md"
	const moved = ".agents/overlay/skills/lotan-woodpecker-logs.md"
	cfg.Prompts.Supervisor = append(cfg.Prompts.Supervisor, skill)
	scheduler := write(t, root, ".lotan/skills/lotan-scheduler.md", "synthetic scheduler body")
	core := write(t, root, skill, "relocated bytes")
	before := Resolve(cfg)
	if before.Supervisor != Digest(Expand(root, cfg.Prompts.Supervisor), []string{cfg.Compact.SkillCommand}) {
		t.Fatal("default digest differs from legacy digest")
	}
	if !slices.Contains(before.SupervisorPaths, scheduler) || !slices.Contains(before.SupervisorPaths, core) {
		t.Fatalf("core paths: %v", before.SupervisorPaths)
	}
	checkDefaultOverlayMove(t, cfg, core, moved, before)
	checkDefaultIneligible(t, cfg, scheduler)
}

func checkDefaultOverlayMove(t *testing.T, cfg config.Config, core, moved string, before Prompts) {
	t.Helper()
	root := cfg.RepoRoot
	overlayPath := write(t, root, moved, "different overlay")
	both := Resolve(cfg)
	if both.Supervisor != before.Supervisor || slices.Contains(both.SupervisorPaths, overlayPath) {
		t.Fatalf("core must win: %+v", both)
	}
	write(t, root, moved, "relocated bytes")
	if err := os.Remove(core); err != nil {
		t.Fatal(err)
	}
	after := Resolve(cfg)
	if after.Supervisor != before.Supervisor || !slices.Contains(after.SupervisorPaths, overlayPath) {
		t.Fatalf("move changed fingerprint or path: before=%+v after=%+v", before, after)
	}
	write(t, root, moved, "changed")
	if Resolve(cfg).Supervisor == before.Supervisor {
		t.Fatal("overlay bytes not hashed")
	}
	if err := os.Remove(overlayPath); err != nil {
		t.Fatal(err)
	}
	missing := Resolve(cfg)
	if slices.Contains(missing.SupervisorPaths, core) || missing.Supervisor == before.Supervisor {
		t.Fatalf("missing skill: %+v", missing)
	}
}

func checkDefaultIneligible(t *testing.T, cfg config.Config, scheduler string) {
	t.Helper()
	// A core-only skill is never selected from the overlay.
	if err := os.Remove(scheduler); err != nil {
		t.Fatal(err)
	}
	write(t, cfg.RepoRoot, ".agents/overlay/skills/lotan-scheduler.md", "not core")
	if len(Resolve(cfg).SupervisorPaths) != 0 {
		t.Fatal("ineligible scheduler fell back")
	}
}

func TestExplicitPromptListsHaveNoOverlayFallback(t *testing.T) {
	for _, list := range []string{`[".lotan/skills/lotan-scheduler.md", ".lotan/skills/shachar-epic-drain.md"]`, `[]`, `[".lotan/skills/lotan-woodpecker-logs.md"]`} {
		t.Run(list, func(t *testing.T) {
			home := t.TempDir()
			if err := os.Chmod(home, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			t.Setenv(config.ConfigPathEnv, "")
			t.Setenv(config.WorkerCmdEnv, "")
			root := t.TempDir()
			write(t, root, ".agents/lotan.toml", "[prompts]\nsupervisor = "+list+"\n")
			write(t, root, ".agents/overlay/skills/lotan-woodpecker-logs.md", "overlay")
			write(t, root, ".agents/overlay/overlay.toml", "[skills.lotan-woodpecker-logs]\n")
			cfg, err := config.Load(root, "")
			if err != nil {
				t.Fatal(err)
			}
			if list == `[]` && (len(cfg.Prompts.Supervisor) != 0 || Resolve(cfg).Supervisor != "") {
				t.Fatal("explicit empty list must turn the supervisor fingerprint off")
			}
			// Inject a relocated entry to distinguish provenance even for [] and an
			// explicit list equal to the defaults.
			cfg.Prompts.Supervisor = append(cfg.Prompts.Supervisor, ".lotan/skills/lotan-woodpecker-logs.md")
			if got := Resolve(cfg); len(got.SupervisorPaths) != 0 {
				t.Fatalf("explicit paths fell back: %v", got.SupervisorPaths)
			}
		})
	}
}

// TestResolveStealthReadsTheCoreSuiteFromTheUserAssets: a stealth checkout
// carries no .lotan/, so the core suite a prompt names is the one under
// ~/.lotan/user-assets, and editing it moves the fingerprint; other
// patterns still match in the checkout.
func TestResolveStealthReadsTheCoreSuiteFromTheUserAssets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := baseConfig(t)
	cfg.Repo.Mode = config.RepoModeStealth
	core := filepath.Join(home, ".lotan", config.UserAssetsDirName)
	body := write(t, core, ".lotan/workflows/build.md", "do the thing")
	local := write(t, cfg.RepoRoot, "AGENTS.md", "house rules")
	cfg.Prompts.Worker = []string{".lotan/workflows/build.md", "AGENTS.md"}

	before := Resolve(cfg)
	want := []string{local, body}
	slices.Sort(want)
	if !slices.Equal(before.WorkerPaths, want) {
		t.Fatalf("WorkerPaths = %v, want %v", before.WorkerPaths, want)
	}
	if err := os.WriteFile(body, []byte("do another thing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if after := Resolve(cfg).Worker; after == before.Worker {
		t.Fatal("editing the stealth core workflow did not move the worker prompt")
	}
}

func TestDefaultPromptsCoverResearchAndDrain(t *testing.T) {
	cfg := baseConfig(t)
	research := write(t, cfg.RepoRoot, ".lotan/skills/lotan-research.md", "research v1")
	drain := write(t, cfg.RepoRoot, ".lotan/skills/lotan-drain.md", "drain v1")

	before := Resolve(cfg)

	if err := os.WriteFile(research, []byte("research v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if after := Resolve(cfg); after.Worker == before.Worker {
		t.Fatal("editing .lotan/skills/lotan-research.md did not move the worker fingerprint")
	}

	if err := os.WriteFile(drain, []byte("drain v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if after := Resolve(cfg); after.Supervisor == before.Supervisor {
		t.Fatal("editing .lotan/skills/lotan-drain.md did not move the supervisor fingerprint")
	}
}
