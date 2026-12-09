package process

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

// --- CommandResult.Describe ---------------------------------------------

func TestDescribePrefersStderrThenStdoutThenEmptyTail(t *testing.T) {
	tests := []struct {
		name   string
		result CommandResult
		want   string
	}{
		{
			name:   "stderr non-empty wins over stdout",
			result: CommandResult{Argv: []string{"git", "push"}, ReturnCode: 1, Stdout: "from stdout", Stderr: "from stderr"},
			want:   `"git push" exited 1: "from stderr"`,
		},
		{
			name:   "stderr empty falls back to stdout",
			result: CommandResult{Argv: []string{"gh", "pr", "view"}, ReturnCode: 2, Stdout: "from stdout"},
			want:   `"gh pr view" exited 2: "from stdout"`,
		},
		{
			name:   "neither stream set leaves an empty tail",
			result: CommandResult{Argv: []string{"bd"}, ReturnCode: 127},
			want:   `"bd" exited 127: ""`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.result.Describe(); got != tt.want {
				t.Errorf("Describe() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDescribeSplitsLinesOnNewlineOnly(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   string
	}{
		{"LF ends a line", "first\nlast", `"cmd" exited 1: "last"`},
		{"CRLF ends a line", "first\r\nlast\n", `"cmd" exited 1: "last"`},
		{"U+2028 is not a boundary", "a\u2028b", `"cmd" exited 1: "a\u2028b"`},
		{"U+001D is not a boundary", "a\x1db", `"cmd" exited 1: "a\x1db"`},
		{"U+001F is not a boundary", "a\x1fb", `"cmd" exited 1: "a\x1fb"`},
		{"lone CR is not a boundary", "a\rb", `"cmd" exited 1: "a\rb"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CommandResult{Argv: []string{"cmd"}, ReturnCode: 1, Stderr: tt.stderr}
			if got := result.Describe(); got != tt.want {
				t.Errorf("Describe() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDescribeTruncatesBothVariableParts pins the cap on Describe's two
// unbounded pieces. Both reach the journal, the tail is untrusted subprocess
// output, and the argv echoes whatever was passed — a failed `bd note <id>
// <text>` would otherwise reproduce the whole note inside an error string.
//
// The padding is MULTI-BYTE on purpose: "é" is two bytes, so a mutant that
// truncates at describeLimit BYTES (the wrong unit — the limit counts CODE
// POINTS) keeps only half of them and fails here.
func TestDescribeTruncatesBothVariableParts(t *testing.T) {
	const pad = "é"
	long := strings.Repeat(pad, 500)

	result := CommandResult{Argv: []string{"bd", "note", "tevel-1", long}, ReturnCode: 1, Stderr: long}
	got := result.Describe()

	wantTail := strings.Repeat(pad, describeLimit)
	// The joined argv is truncated AFTER joining, so "bd note tevel-1 " eats
	// into the same 200-code-point budget the long argument shares.
	wantArgv := string([]rune(strings.Join(result.Argv, " "))[:describeLimit])

	if want := strconv.Quote(wantArgv) + " exited 1: " + strconv.Quote(wantTail); got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}
	// Stated as a bound too, but the bound is now on the ESCAPED form, not
	// the raw one: %q can expand a single code point into a ten-character
	// escape, so the per-operand half of the ceiling (10*describeLimit+2) is
	// return-code independent, while " exited 1: " is not for a return code
	// of any other width. This fixture's "é" padding is printable, so %q
	// leaves it unescaped and the ceiling below is deliberately slack for
	// it — TestDescribeCapsRawTextBeforeQuoting is where the escaped bound
	// is actually exercised, with a fixture that forces every code point to
	// expand.
	max := 2*(10*describeLimit+2) + len(" exited ") + len(strconv.Itoa(result.ReturnCode)) + len(": ")
	if n := len([]rune(got)); n > max {
		t.Errorf("Describe() is %d code points, want at most %d", n, max)
	}
}

// TestDescribeLeavesAnExactlyAtTheLimitPartWhole is the boundary half of the
// test above: at exactly describeLimit code points nothing is removed, so a
// mutant that truncates one code point early (or caps at describeLimit-1)
// fails here rather than surviving.
func TestDescribeLeavesAnExactlyAtTheLimitPartWhole(t *testing.T) {
	tail := strings.Repeat("x", describeLimit)
	result := CommandResult{Argv: []string{"bd"}, ReturnCode: 1, Stderr: tail}
	if got, want := result.Describe(), `"bd" exited 1: "`+tail+`"`; got != want {
		t.Errorf("Describe() = %q, want %q (a tail exactly at the limit must survive whole)", got, want)
	}
}

// isRenderedClean is the compound predicate every row of
// TestDescribeEscapesTerminalControlBytes is judged by: valid UTF-8 in which
// every rune is printable. It is strictly stronger than "no byte below 0x20
// and no 0x7F" — see controls-escaped-at-source — and it is deliberately one
// predicate, not two ad hoc checks per row, so all seven escaping rows and
// the one survival row are held to the same bar.
func isRenderedClean(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// TestDescribeEscapesTerminalControlBytes proves controls-escaped-at-source:
// whatever hostile byte or code point a command's argv or output tail
// carries, Describe's rendered line is valid UTF-8 in which every rune is
// printable. Seven rows carry one hostile code point each, in BOTH the argv
// element and the stderr tail — carrying it in the tail alone would let the
// printable-only scan pass an argv %s mutant on every row but the ESC one,
// since the scan only needs ONE clean operand to fail; the exact-equality
// assertion below still catches that mutant on every row regardless. The
// eighth row is a control: an emoji, left untouched by %q, proving the
// escaping is targeted at non-printable code points rather than blanket
// mangling.
//
// The ESC/BEL row's inputs and expected output are transcribed verbatim from
// spec.md's Requirement 1 Scenario 1 — the one row in this test that is
// pinned independently of the implementation, so the suite cannot merely
// agree with whatever the code does. Every other row's expected line is
// built from strconv.Quote and term.Head applied to that row's own inputs,
// then confirmed by running the suite — not transcribed.
func TestDescribeEscapesTerminalControlBytes(t *testing.T) {
	tests := []struct {
		name     string
		argvElem string
		tail     string
		rc       int
		wantLine string // set only for the transcribed ESC/BEL row
	}{
		{
			name:     "ESC-with-BEL (spec.md Requirement 1 Scenario 1)",
			argvElem: "bd note x\x1b[2J",
			tail:     "boom\a",
			rc:       1,
			wantLine: "\"bd note x\\x1b[2J\" exited 1: \"boom\\a\"",
		},
		{
			name:     "invalid UTF-8 byte 0xd9",
			argvElem: "bd\xd9note",
			tail:     "boom\xd9tail",
			rc:       1,
		},
		{
			name:     "U+202E RIGHT-TO-LEFT OVERRIDE",
			argvElem: "bd\u202enote",
			tail:     "boom\u202etail",
			rc:       1,
		},
		{
			name:     "TAB interior to the tail",
			argvElem: "bd\tnote",
			tail:     "bo\tom",
			rc:       1,
		},
		{
			name:     "U+009B SINGLE SHIFT THREE (C1 control)",
			argvElem: "bd\u009bnote",
			tail:     "boom\u009btail",
			rc:       1,
		},
		{
			name:     "U+200B ZERO WIDTH SPACE",
			argvElem: "bd\u200bnote",
			tail:     "boom\u200btail",
			rc:       1,
		},
		{
			name:     "U+007F DELETE",
			argvElem: "bd\x7fnote",
			tail:     "boom\x7ftail",
			rc:       1,
		},
		{
			name:     "emoji survives unescaped (control row)",
			argvElem: "bd😀note",
			tail:     "boom😀tail",
			rc:       1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CommandResult{Argv: []string{tt.argvElem}, ReturnCode: tt.rc, Stderr: tt.tail}
			got := result.Describe()

			want := tt.wantLine
			if want == "" {
				wantArgv := strconv.Quote(term.Head(tt.argvElem, describeLimit))
				wantTail := strconv.Quote(term.Head(strings.TrimSpace(tt.tail), describeLimit))
				want = wantArgv + " exited " + strconv.Itoa(tt.rc) + ": " + wantTail
			}
			if got != want {
				t.Fatalf("Describe() = %q, want %q", got, want)
			}

			if !isRenderedClean(got) {
				t.Errorf("Describe() = %q is not valid-UTF-8-and-all-printable", got)
			}

			if tt.name == "emoji survives unescaped (control row)" {
				if !strings.Contains(got, "😀") {
					t.Errorf("Describe() = %q, want the emoji to survive unescaped inside the quotes", got)
				}
				return
			}

			// Positive control: the row's raw inputs must themselves fail the
			// same compound predicate the output is judged by, or this row's
			// pass is vacuous. On the invalid-UTF-8 row this is carried by
			// the utf8.ValidString half, not the rune scan — a lone 0xd9
			// byte decodes to U+FFFD, which unicode.IsPrint accepts, so a
			// rune-only control would pass on that input and prove nothing.
			if isRenderedClean(tt.argvElem) {
				t.Errorf("argv element %q unexpectedly satisfies isRenderedClean; row proves nothing", tt.argvElem)
			}
			if isRenderedClean(tt.tail) {
				t.Errorf("tail %q unexpectedly satisfies isRenderedClean; row proves nothing", tt.tail)
			}
		})
	}
}

// TestDescribeCapsRawTextBeforeQuoting is what distinguishes cap-then-quote
// from quote-then-cap. 500 code points of U+E0001 (LANGUAGE TAG, a
// non-printable code point whose UTF-8 encoding is 4 bytes) are fed into
// BOTH operands, but the cap runs on the RAW text first: term.Head keeps
// only describeLimit (200) of those 500 code points before %q ever sees
// them. Only after that does %q expand each surviving code point to its
// ten-character \Uxxxxxxxx-shaped escape, so each quoted operand renders to
// exactly 2002 runes — 200*10 escaped characters plus the two quote marks —
// not the far larger figure quoting all 500 code points first would produce.
// If the cap ran AFTER quoting instead, the 200-code-point ceiling would
// bound the ALREADY-ESCAPED text, truncating mid-escape and producing a
// different (and shorter, byte-mangled) operand — this test fails under
// that ordering.
//
// The whole line is asserted at three return-code widths in the same test,
// because the line's length is NOT return-code independent: only the
// per-operand quoted half is. -1 is included alongside the two positive
// widths because it is a REAL production value (process.go documents it as
// the signal-death sentinel, see
// TestExecRunnerSignalDeathReturnsNegativeOneNotSignalNumber), and its minus
// sign contributes to the printed width exactly like a digit would — a
// mutant that mishandled the sign would go undetected by 1 and 127 alone.
func TestDescribeCapsRawTextBeforeQuoting(t *testing.T) {
	const hostile = "\U000e0001" // U+E0001 LANGUAGE TAG: non-printable, one rune, four UTF-8 bytes.
	long := strings.Repeat(hostile, 500)

	wantOperand := strconv.Quote(term.Head(long, describeLimit))
	if n := len([]rune(wantOperand)); n != 2002 {
		t.Fatalf("strconv.Quote(term.Head(...)) of 500 U+E0001 capped at %d is %d runes, want 2002 (test setup is wrong, not the implementation)", describeLimit, n)
	}

	for _, rc := range []int{1, 127, -1} {
		t.Run(fmt.Sprintf("rc=%d", rc), func(t *testing.T) {
			result := CommandResult{Argv: []string{long}, ReturnCode: rc, Stderr: long}
			got := result.Describe()

			want := wantOperand + " exited " + strconv.Itoa(rc) + ": " + wantOperand
			if got != want {
				t.Fatalf("Describe() (rc=%d) = %q, want %q", rc, got, want)
			}

			wantLen := 2*2002 + len(" exited ") + len(strconv.Itoa(rc)) + len(": ")
			if n := len([]rune(got)); n != wantLen {
				t.Errorf("Describe() (rc=%d) is %d runes, want exactly %d", rc, n, wantLen)
			}
		})
	}

	// Pinned to the run's own acceptance figures: 4015 at rc 1, 4016 at rc
	// -1, 4017 at rc 127 — the whole line's length is not return-code
	// independent because the unescaped return code contributes its own
	// printed width. All three match spec.md's Requirement 1 worked example
	// literally.
	if got := (CommandResult{Argv: []string{long}, ReturnCode: 1, Stderr: long}).Describe(); len([]rune(got)) != 4015 {
		t.Errorf("Describe() at rc 1 is %d runes, want exactly 4015", len([]rune(got)))
	}
	if got := (CommandResult{Argv: []string{long}, ReturnCode: -1, Stderr: long}).Describe(); len([]rune(got)) != 4016 {
		t.Errorf("Describe() at rc -1 is %d runes, want exactly 4016", len([]rune(got)))
	}
	if got := (CommandResult{Argv: []string{long}, ReturnCode: 127, Stderr: long}).Describe(); len([]rune(got)) != 4017 {
		t.Errorf("Describe() at rc 127 is %d runes, want exactly 4017", len([]rune(got)))
	}
}

// --- CommandFailed / errs.ErrScheduler ------------------------------------

func TestCommandFailedMatchesErrSchedulerButNotErrZellij(t *testing.T) {
	failed := &CommandFailed{Result: CommandResult{Argv: []string{"bd"}, ReturnCode: 1, Stderr: "boom"}}

	if !errors.Is(failed, errs.ErrScheduler) {
		t.Error("errors.Is(failed, errs.ErrScheduler) = false, want true")
	}
	if errors.Is(failed, errs.ErrZellij) {
		t.Error("errors.Is(failed, errs.ErrZellij) = true, want false")
	}

	var recovered *CommandFailed
	if !errors.As(failed, &recovered) {
		t.Fatal("errors.As(failed, &recovered) = false, want true")
	}
	if recovered.Result.Stderr != "boom" {
		t.Errorf("recovered.Result.Stderr = %q, want %q", recovered.Result.Stderr, "boom")
	}
}

// --- NoCheck gate ----------------------------------------------------------

// --- The real runner, exercised for real -----------------------------------

func TestExecRunnerCapturesStreamsAndExitCode(t *testing.T) {
	result, err := Default.Run(
		[]string{"/bin/sh", "-c", "echo out-line; echo err-line >&2; exit 3"},
		Options{},
	)
	var failed *CommandFailed
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v, want *CommandFailed", err)
	}
	if result.ReturnCode != 3 {
		t.Errorf("ReturnCode = %d, want 3", result.ReturnCode)
	}
	if got, want := strings.TrimRight(result.Stdout, "\n"), "out-line"; got != want {
		t.Errorf("Stdout = %q, want %q", got, want)
	}
	if got, want := strings.TrimRight(result.Stderr, "\n"), "err-line"; got != want {
		t.Errorf("Stderr = %q, want %q", got, want)
	}
	if failed.Result.ReturnCode != 3 {
		t.Errorf("failed.Result.ReturnCode = %d, want 3", failed.Result.ReturnCode)
	}
}

func TestExecRunnerNonexistentBinary(t *testing.T) {
	result, err := Default.Run([]string{"/no/such/binary-tevel-process-test"}, Options{})
	var failed *CommandFailed
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v, want *CommandFailed", err)
	}
	if result.ReturnCode != 127 {
		t.Errorf("ReturnCode = %d, want 127", result.ReturnCode)
	}
	if result.Stderr == "" {
		t.Error("Stderr is empty, want a non-empty message describing the start failure")
	}
}

func TestExecRunnerEnvNilInheritsNonNilEmptyDoesNot(t *testing.T) {
	const marker = "TEVEL_PROCESS_TEST_MARKER"
	t.Setenv(marker, "present")

	// printf, not `echo -n`: -n is a non-POSIX echo extension (absent under a
	// strict-POSIX /bin/sh, e.g. busybox's `echo` applet in POSIX mode), so
	// `echo -n` would print a literal "-n " on such a shell and break this
	// test's portability. `printf '%s'` has no trailing-newline behavior to
	// suppress in the first place.
	inherited, err := Default.Run([]string{"/bin/sh", "-c", "printf '%s' \"${" + marker + "}\""}, Options{})
	if err != nil {
		t.Fatalf("Run with nil Env: err = %v, want nil", err)
	}
	if inherited.Stdout != "present" {
		t.Errorf("Run with nil Env: Stdout = %q, want %q (the marker must be inherited)", inherited.Stdout, "present")
	}

	excluded, err := Default.Run(
		[]string{"/bin/sh", "-c", "printf '%s' \"${" + marker + "}\""},
		Options{Env: map[string]string{}},
	)
	if err != nil {
		t.Fatalf("Run with non-nil empty Env: err = %v, want nil", err)
	}
	if excluded.Stdout != "" {
		t.Errorf("Run with non-nil empty Env: Stdout = %q, want empty (a non-nil empty map must NOT inherit)", excluded.Stdout)
	}
}

func TestExecRunnerCwdIsHonoured(t *testing.T) {
	dir := t.TempDir()
	// Resolve symlinks the same way the child's own `pwd` will have to, so
	// this comparison is not tripped up by a temp directory reached through
	// one (not the case on this platform today, but cheap insurance).
	resolvedDir, err := os.Readlink(dir)
	if err != nil {
		resolvedDir = dir
	}

	result, err := Default.Run([]string{"/bin/sh", "-c", "pwd"}, Options{Cwd: dir})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	got := strings.TrimRight(result.Stdout, "\n")
	if got != dir && got != resolvedDir {
		t.Errorf("child pwd = %q, want %q", got, dir)
	}
}

// --- CommandResult value semantics -----------------------------------------

func TestCommandResultArgvIsCopiedNotAliased(t *testing.T) {
	argv := []string{"/bin/sh", "-c", "exit 0"}
	result, err := Default.Run(argv, Options{})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	argv[0] = "mutated"
	if result.Argv[0] == "mutated" {
		t.Error("result.Argv shares storage with the caller's slice; it must be copied")
	}
}

// --- Options.Env non-empty case ---------------------------------------------

func TestExecRunnerNonEmptyEnvReachesChildAsKeyEqualsValue(t *testing.T) {
	// TestExecRunnerEnvNilInheritsNonNilEmptyDoesNot only ever passes nil or
	// an EMPTY map, so the loop body at process.go that actually builds each
	// "key=value" pair (env = append(env, k+"="+v)) is never exercised by
	// that test. A mutant swapping "=" for another separator (e.g. ":")
	// survives the whole suite without this one.
	result, err := Default.Run(
		[]string{"/bin/sh", "-c", "printf '%s' \"${TEVEL_PROCESS_TEST_NONEMPTY_ENV}\""},
		Options{Env: map[string]string{"TEVEL_PROCESS_TEST_NONEMPTY_ENV": "hello-world"}},
	)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if result.Stdout != "hello-world" {
		t.Errorf("Stdout = %q, want %q (the child must see KEY=VALUE, not some other separator)", result.Stdout, "hello-world")
	}
}

// --- Zero Timeout falls back to DefaultTimeout ------------------------------

func TestRunZeroTimeoutFallsBackToDefaultTimeout(t *testing.T) {
	// A zero-valued Options must run under DefaultTimeout (60s), not a
	// literal zero: context.WithTimeout(ctx, 0) builds an ALREADY-EXPIRED
	// context, so a mutant that drops the "timeout == 0 -> DefaultTimeout"
	// fallback kills even a near-instant child. This deliberately does not
	// wait anywhere near 60s or spin a busy loop — a short sleep is enough
	// to distinguish "fell back to 60s" from "used 0" without a slow test.
	result, err := Default.Run([]string{"/bin/sh", "-c", "sleep 0.05"}, Options{})
	if err != nil {
		t.Fatalf("err = %v, want nil (zero Timeout must fall back to DefaultTimeout, not 0)", err)
	}
	if result.ReturnCode != 0 {
		t.Errorf("ReturnCode = %d, want 0", result.ReturnCode)
	}
}

// --- The timeout is a real bound, even against a lingering descendant -------

// runOutcome is one Run call's return pair, so the helper below can hand both
// back over a channel.
type runOutcome struct {
	result CommandResult
	err    error
}

// runBounded calls Default.Run on its own goroutine and reports the outcome,
// or fails the test if Run has not returned within bound.
//
// STRUCTURED SO A REGRESSION FAILS RATHER THAN WEDGING CI: the bug these
// tests protect against is an UNBOUNDED block inside cmd.Wait, and a test
// that reproduces it by simply calling Run would sit until `go test`'s
// global -timeout fired and take every other package's result down with it.
// The goroutine is deliberately not cleaned up — a wedged cmd.Wait cannot be
// interrupted from outside, and leaking it for the remainder of an
// already-failing run is the right trade against not reporting the failure.
//
// Every bound passed here must be SHORTER than the lifetime of the helper
// processes the argv starts, or a hang would be masked by those processes
// exiting on their own and Run returning "in time" for the wrong reason.
func runBounded(t *testing.T, argv []string, opts Options, bound time.Duration) runOutcome {
	t.Helper()
	return runBoundedWith(t, Default, argv, opts, bound)
}

// runBoundedWith is runBounded against a caller-supplied Runner, so the
// capture-cap tests can use an execRunner with a tiny maxCapture instead of
// producing 64 MiB to overflow the real one. Same bound contract.
func runBoundedWith(t *testing.T, runner Runner, argv []string, opts Options, bound time.Duration) runOutcome {
	t.Helper()
	done := make(chan runOutcome, 1)
	go func() {
		result, err := runner.Run(argv, opts)
		done <- runOutcome{result, err}
	}()
	select {
	case got := <-done:
		return got
	case <-time.After(bound):
		t.Fatalf("Run did not return within %s; cmd.WaitDelay must bound cmd.Wait, which blocks on the captured pipes until EVERY writer closes", bound)
		return runOutcome{} // unreachable; t.Fatalf stops the goroutine.
	}
}

// TestExecRunnerTimeoutIsEnforcedWhenADescendantHoldsThePipes is the
// regression test for a timeout that was not a bound at all.
//
// cmd.Stdout/cmd.Stderr are *bytes.Buffer, so cmd.Wait blocks until every
// writer of the inherited pipes closes. `sleep 5 &` is a GRANDCHILD holding
// the write end when the deadline fires — the shape that once left Wait
// blocked indefinitely, measured still blocked at 8s against a 1s timeout.
// That is reachable through worktrees.runSetup, which runs arbitrary
// configured setup_commands, and it presents as a scheduler tick that never
// finishes rather than one that fails.
//
// What keeps that closed today is the process-group kill on cmd.Cancel, not
// cmd.WaitDelay: measured, this test still passes in 0.2s with WaitDelay
// removed, because the grandchild dies with the group and the pipes close on
// their own. WaitDelay is held instead by
// TestExecRunnerExitedChildWithLingeringDescendantReturnsItsRealExitCode,
// whose path never reaches Cancel. What this test holds by itself is that the
// timeout branch reports 127 and DISCARDS the output produced before the
// deadline.
//
// TestExecRunnerTimeoutYieldsSentinelReturnCode does not exercise that shape
// at all: its `sleep 5` leaves no lingering descendant, so its pipes close
// when the direct child dies.
//
// The two `sleep 5`s are bounded on purpose: long enough to outlive this
// test's 2s budget (so a hang is detected, not slept through), short enough
// that nothing is orphaned for meaningfully longer than the suite runs.
func TestExecRunnerTimeoutIsEnforcedWhenADescendantHoldsThePipes(t *testing.T) {
	got := runBounded(
		t,
		// echo first, so the assertions below can prove the timeout branch
		// DISCARDS pre-deadline output rather than returning it.
		[]string{"/bin/sh", "-c", "echo out-line; echo err-line 1>&2; sleep 5 & sleep 5"},
		Options{Timeout: 200 * time.Millisecond},
		2*time.Second,
	)

	var failed *CommandFailed
	if !errors.As(got.err, &failed) {
		t.Fatalf("err = %v, want *CommandFailed", got.err)
	}
	if got.result.ReturnCode != 127 {
		t.Errorf("ReturnCode = %d, want 127 (the timeout sentinel Run's doc comment promises)", got.result.ReturnCode)
	}
	// The timeout branch builds its CommandResult from the deadline error
	// alone, so both streams of a timed-out call carry no child output: stdout
	// is empty and stderr is the timeout message, despite the child having
	// echoed to both before the deadline.
	if got.result.Stdout != "" {
		t.Errorf("Stdout = %q, want empty (a timed-out child's output is discarded)", got.result.Stdout)
	}
	if got.result.Stderr == "" {
		t.Error("Stderr is empty, want the timeout message")
	}
	if got.result.TimedOutAfter != 200*time.Millisecond {
		t.Errorf("TimedOutAfter = %s, want the 200ms deadline the command was killed at", got.result.TimedOutAfter)
	}
	if want := `"/bin/sh -c echo out-line; echo err-line 1>&2; sleep 5 & sleep 5" timed out after 200ms and was killed`; failed.Error() != want {
		t.Errorf("error = %q, want %q (a timeout must not read as \"exited 127\")", failed.Error(), want)
	}
}

// TestDescribeRendersATimeoutAsATimeout pins tevel-hktv9: a timed-out result
// keeps the 127 sentinel ReturnCode, but its one-liner names the deadline
// instead of claiming the command "exited 127", which reads as a missing
// binary. A result WITHOUT TimedOutAfter, even at 127, keeps the exit form.
func TestDescribeRendersATimeoutAsATimeout(t *testing.T) {
	timedOut := CommandResult{Argv: []string{"bd", "show", "--json", "--", "tevel-1"}, ReturnCode: 127,
		Stderr: "context deadline exceeded", TimedOutAfter: 60 * time.Second}
	if got, want := timedOut.Describe(), `"bd show --json -- tevel-1" timed out after 1m0s and was killed`; got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}
	notStarted := CommandResult{Argv: []string{"bd"}, ReturnCode: 127, Stderr: "executable file not found"}
	if got, want := notStarted.Describe(), `"bd" exited 127: "executable file not found"`; got != want {
		t.Errorf("Describe() = %q, want %q", got, want)
	}
}

// --- The capture is bounded ------------------------------------------------

// TestExecRunnerFailsWhenAStreamExceedsTheCaptureCap is the regression test
// for an unbounded capture. Before the cap, both streams went into plain
// bytes.Buffers with no limit, so a child that writes without stopping was
// bounded only by the timeout: measured, a replica of the uncapped Run
// buffered 537 MB in 700ms, which at DefaultTimeout is an OOM rather than a
// failed tick — reachable through worktrees.runSetup's configured
// setup_commands.
//
// Both streams are asserted, one per subtest, because a cap applied to only
// one of them leaves the other exactly as unbounded as before.
//
// dd, not `yes` or `cat /dev/zero`: the producer is BOUNDED — a fixed count
// that exits on its own — so a regression here fails on the deadline below
// instead of leaving a busy loop behind. It is also standard POSIX, unlike
// `head -c`. Each case runs a tiny cap through its own execRunner so it needs
// a few KiB rather than 64 MiB to overflow; the real cap gets its own test
// below.
func TestExecRunnerFailsWhenAStreamExceedsTheCaptureCap(t *testing.T) {
	// 4 KiB of output against a 1 KiB cap.
	const producer = "dd if=/dev/zero bs=1024 count=4"
	tests := []struct {
		name string
		argv []string
	}{
		{name: "stdout", argv: []string{"/bin/sh", "-c", producer + " 2>/dev/null"}},
		// ORDER IS LOAD-BEARING: 1>&2 first duplicates the real stderr onto
		// fd1, and only then is fd2 sent to /dev/null (silencing dd's own
		// summary line without taking the data with it). The reverse order
		// sends everything to /dev/null and the case proves nothing.
		{name: "stderr", argv: []string{"/bin/sh", "-c", producer + " 1>&2 2>/dev/null"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runBoundedWith(t, execRunner{maxCapture: 1024}, tt.argv, Options{}, 2*time.Second)

			var failed *CommandFailed
			if !errors.As(got.err, &failed) {
				t.Fatalf("err = %v, want *CommandFailed (overflow must fail, not truncate silently)", got.err)
			}
			if got.result.ReturnCode != 127 {
				t.Errorf("ReturnCode = %d, want 127", got.result.ReturnCode)
			}
			// Both streams are discarded, exactly as the timeout branch
			// discards: a caller must not receive a partial payload it would
			// then misparse.
			if got.result.Stdout != "" {
				t.Errorf("Stdout = %d bytes, want empty (an overflowed capture is discarded, not truncated)", len(got.result.Stdout))
			}
			if !strings.Contains(got.result.Stderr, "exceeded") {
				t.Errorf("Stderr = %q, want a message naming the exceeded limit", got.result.Stderr)
			}
		})
	}
}

// TestExecRunnerCapturesOutputRightUpToTheCap is the boundary half: output
// that exactly fills the cap is returned WHOLE and the call succeeds. Without
// it, a mutant that overflows one byte early — or that fails every command
// outright — survives the test above.
func TestExecRunnerCapturesOutputRightUpToTheCap(t *testing.T) {
	const size = 1024
	got := runBoundedWith(
		t,
		execRunner{maxCapture: size},
		[]string{"/bin/sh", "-c", "dd if=/dev/zero bs=1024 count=1 2>/dev/null"},
		Options{},
		2*time.Second,
	)
	if got.err != nil {
		t.Fatalf("err = %v, want nil (output exactly at the cap must not overflow)", got.err)
	}
	if len(got.result.Stdout) != size {
		t.Errorf("Stdout = %d bytes, want %d (captured whole, not truncated)", len(got.result.Stdout), size)
	}
}

// TestExecRunnerExitedChildWithLingeringDescendantReturnsItsRealExitCode pins
// the exited-child bullet documented on Run: the same lingering-descendant hang
// reached from the other direction, where the direct child EXITS promptly
// (the shape of a setup_command that backgrounds a daemon and returns) and
// only the grandchild holds the pipes.
//
// Without cmd.WaitDelay this hangs exactly as the timeout case does, so it
// runs under the same bound. Blocking for the full 60s default timeout and then
// reporting 127 with empty streams for a command that succeeded would be the
// wrong answer; this returns after waitDelay with the truth. Deliberate — see
// Run's doc comment.
func TestExecRunnerExitedChildWithLingeringDescendantReturnsItsRealExitCode(t *testing.T) {
	got := runBounded(
		t,
		[]string{"/bin/sh", "-c", "echo daemon-started; sleep 5 & exit 0"},
		Options{},
		2*time.Second,
	)

	if got.err != nil {
		t.Fatalf("err = %v, want nil (the child exited zero)", got.err)
	}
	if got.result.ReturnCode != 0 {
		t.Errorf("ReturnCode = %d, want 0 (the child's REAL exit code, not the timeout sentinel)", got.result.ReturnCode)
	}
	if want := "daemon-started"; strings.TrimRight(got.result.Stdout, "\n") != want {
		t.Errorf("Stdout = %q, want %q (output captured before the exit is kept here, unlike the timeout branch)", got.result.Stdout, want)
	}
}

// --- The whole process group dies on Run's own kill paths -----------------

// TestExecRunnerTimeoutKillsTheWholeProcessGroup is the regression test for the
// process-group kill documented on Run: a timeout no longer leaves a descendant
// running, because cmd.Cancel now kills the whole process group instead of just
// the direct child.
//
// A MARKER FILE, not kill(pid, 0): an orphan whose reaper is a container's
// pid 1 that does not reap becomes a ZOMBIE, and kill(pid, 0) on a zombie
// SUCCEEDS — that probe would report a dead descendant as alive by luck. The
// marker instead observes work the descendant can only do while it is still
// running: it is written only after outliving the 200ms deadline, so its
// absence 1.5s later proves the descendant was killed, not merely that it
// happened to finish on its own.
func TestExecRunnerTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "MARKER")

	got := runBounded(
		t,
		[]string{"/bin/sh", "-c", "sh -c 'sleep 1; : > " + marker + "' & sleep 5"},
		Options{Timeout: 200 * time.Millisecond, NoCheck: true},
		2*time.Second,
	)
	if got.result.ReturnCode != 127 {
		t.Fatalf("ReturnCode = %d, want 127 (the timeout sentinel)", got.result.ReturnCode)
	}

	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf(
			"MARKER exists (stat err = %v), want it to not exist: the backgrounded "+
				"descendant must be killed along with the rest of the process group on "+
				"timeout, not left to outlive it",
			err,
		)
	}
}

// TestKillProcessGroupDeclinesOnceTheLeaderIsReaped pins killProcessGroup's
// guard. Once os/exec has reaped the leader the raw kill(-pid) must NOT be
// issued: the group can already be empty by then, and an empty group's pgid
// is free for an unrelated process to take (POSIX reserves it only for the
// group's lifetime). os/exec is free to invoke Cancel that late — Cmd.Wait
// reaps before it reads Cmd.watchCtx's result — so this is a reachable state,
// not a hypothetical one.
//
// ROOT-PROOF BY CONSTRUCTION: no euid guard and no privilege check, so it
// cannot silently vanish from a CI suite that runs as uid 0 without -v.
func TestKillProcessGroupDeclinesOnceTheLeaderIsReaped(t *testing.T) {
	// A leader that is genuinely RUNNING, not one that has already exited: a
	// child that exits is an unreaped ZOMBIE, and both Signal(0) and
	// kill(-pgid) answer nil for a zombie exactly as they do for a live
	// process, so that shape could not tell the halves below apart.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	if err := killProcessGroup(cmd.Process); err != nil {
		t.Fatalf("killProcessGroup on a running leader = %v, want nil (the guard must not block the path Run relies on)", err)
	}
	_ = cmd.Wait() // reaps the leader the call above just killed

	err := killProcessGroup(cmd.Process)
	if !errors.Is(err, os.ErrProcessDone) {
		t.Errorf(
			"killProcessGroup after the reap = %v, want os.ErrProcessDone: it must decline "+
				"rather than issue kill(-%d), a pgid nothing of ours holds any more",
			err, cmd.Process.Pid,
		)
	}
}

// TestExecRunnerCaptureOverflowKillsTheWholeProcessGroup is the second half of
// the process-group bullet on Run: the group kill is reached from the capture-cap
// overflow as well as from the deadline, and until this test existed only the
// deadline half was held by anything.
//
// The Timeout is 10s against a 3s bound, so the deadline CANNOT be what kills
// the command — if the overflow stopped reaching cmd.Cancel, this test would
// hang out its bound rather than pass for the wrong reason. The descendant
// both produces the flood and writes the marker two seconds later, so the
// marker's absence is evidence the descendant died, not merely that it never
// got started.
func TestExecRunnerCaptureOverflowKillsTheWholeProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "MARKER")

	got := runBoundedWith(
		t,
		execRunner{maxCapture: 64},
		[]string{"/bin/sh", "-c",
			"sh -c 'head -c 200000 /dev/zero | tr \\0 x; sleep 2; : > " + marker + "' & sleep 5"},
		Options{Timeout: 10 * time.Second, NoCheck: true},
		3*time.Second,
	)
	if got.result.ReturnCode != 127 {
		t.Fatalf("ReturnCode = %d, want 127", got.result.ReturnCode)
	}
	if !strings.Contains(got.result.Stderr, "exceeded the 64-byte per-stream limit") {
		t.Fatalf("Stderr = %q, want the capture-cap message (a timeout here would mean the overflow never fired)", got.result.Stderr)
	}

	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf(
			"MARKER exists (stat err = %v), want it to not exist: the flooding descendant "+
				"must be killed with the rest of the process group when the capture cap "+
				"overflows, not left to outlive it",
			err,
		)
	}
}

// TestJournalTextIsDescribeUnquoted pins tevel-cbv5w: JournalText renders the
// same capped pieces and the same shapes as Describe, interpolated bare, so a
// journal field is escaped once (by the journal's encoder) rather than twice.
// Each row's expected text is assembled from the raw pieces; the Describe
// cross-check proves the two differ only by the quoting.
func TestJournalTextIsDescribeUnquoted(t *testing.T) {
	long := strings.Repeat("é", describeLimit+7)
	tests := []struct {
		name   string
		result CommandResult
		want   string
	}{
		{
			name:   "control bytes survive raw",
			result: CommandResult{Argv: []string{"git", "fetch\x1b[2J"}, ReturnCode: 128, Stderr: "noise\nfatal: \x1b[2J\u009b\u202e"},
			want:   "git fetch\x1b[2J exited 128: fatal: \x1b[2J\u009b\u202e",
		},
		{
			name:   "stdout when stderr is empty, empty tail when both are",
			result: CommandResult{Argv: []string{"bd"}, ReturnCode: 1, Stdout: "only out\n"},
			want:   "bd exited 1: only out",
		},
		{
			name:   "both pieces capped at describeLimit code points",
			result: CommandResult{Argv: []string{long}, ReturnCode: 2, Stderr: long},
			want:   string([]rune(long)[:describeLimit]) + " exited 2: " + string([]rune(long)[:describeLimit]),
		},
		{
			name:   "a timeout keeps its own shape",
			result: CommandResult{Argv: []string{"bd", "show"}, ReturnCode: 127, Stderr: "context deadline exceeded", TimedOutAfter: time.Minute},
			want:   "bd show timed out after 1m0s and was killed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.result.JournalText(); got != tc.want {
				t.Errorf("JournalText() = %q, want %q", got, tc.want)
			}
			argv, tail := tc.result.describeParts()
			want := fmt.Sprintf("%q exited %d: %q", argv, tc.result.ReturnCode, tail)
			if tc.result.TimedOutAfter > 0 {
				want = fmt.Sprintf("%q timed out after %s and was killed", argv, tc.result.TimedOutAfter)
			}
			if got := tc.result.Describe(); got != want {
				t.Errorf("Describe() = %q, want the quoted form %q", got, want)
			}
		})
	}
}
