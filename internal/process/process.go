// Package process is the seam through which the scheduler's phases and
// adapters shell out.
//
// Their calls to zellij, bd, git and gh go through a Runner. Two places
// deliberately sit outside it — see Runner's doc comment for which and why.
// Tests substitute RecordingRunner (fake.go), a scripted fake, which is
// what lets the whole reconcile loop be exercised without a terminal
// multiplexer or a network.
package process

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

// DefaultTimeout is 60 seconds: the timeout an Options with a zero Timeout
// gets.
const DefaultTimeout = 60 * time.Second

// waitDelay is the grace period exec.Cmd.WaitDelay gets: how long Wait will
// keep draining the captured pipes after the child is KNOWN to be finished
// with them — either the deadline fired and the child was killed, or the
// child exited — before closing them itself and returning.
//
// It exists because cmd.Stdout/cmd.Stderr are *bytes.Buffer, so Wait blocks
// until EVERY writer of the inherited pipes closes. A descendant that a child
// left behind by EXITING on its own (a daemon started from a configured
// setup_command, say) is not killed — see the comment on cmd.Cancel in
// execRunner.Run below for what is and is not killed — so without a WaitDelay
// Wait blocks on that lingering writer forever, a scheduler tick that never
// finishes, which is worse than a failed one because nothing reports it.
//
// 100ms is chosen to be far longer than draining an already-closed pipe can
// take (the data is in the kernel buffer; the copy goroutines only need to
// be scheduled once) and far shorter than any timeout a caller would set, so
// it cannot make a timeout meaningfully less prompt. It CANNOT truncate a
// legitimately slow-but-alive command: the timer does not start while the
// child is still running, only once the deadline has already killed it or it
// has already exited. The only output it can cut short is output a lingering
// DESCENDANT would have written after its parent was gone — which is exactly
// the case that otherwise hangs, and which Run's timeout branch discards
// wholesale anyway.
const waitDelay = 100 * time.Millisecond

// maxCaptureBytes is how much of EACH captured stream one Run will hold before
// it kills the command and fails it.
//
// It exists because a child that writes without stopping is otherwise bounded
// only by the timeout, and 60 seconds of output is not a survivable amount of
// memory. Measured with a faithful replica of the uncapped Run:
// `sh -c 'cat /dev/zero'` buffered 537 MB in 700ms, which projects to tens of
// GB at DefaultTimeout — the scheduler is OOM-killed long before the deadline
// it was relying on fires. That is reachable through worktrees.runSetup, which
// runs operator-configured setup_commands at the default timeout, and an OOM
// takes the whole scheduler down where a failed command loses one tick.
//
// 64 MiB is chosen from measurement at both ends. The largest payload shachar
// asks for is the unfinished `bd list --json --limit 0`, ~7.2 MB against this
// repo's backlog (7,158,042 bytes on 2026-10-28); 64 MiB is ~9x that. The
// largest `bd` can produce here at all is the full-history `bd list --all
// --json`, which measured 119 MB (19,033 beads) on 2026-10-28, past this cap,
// and is why nothing in shachar runs it unscoped any more (the hub client
// reads scoped listings and `bd count` instead). So no legitimate output — a
// big `bd --json`, a `gh` response, a chatty setup_command — can reach the
// cap, while still bounding one Run's RETAINED capture at 128 MiB across the
// two streams. Retained is not resident: bytes.Buffer grows by doubling and
// copying, so filling both streams to the cap measured 390 MiB peak RSS /
// 384 MiB TotalAlloc, ~3x the retained figure — budget against that number,
// not the 128 MiB one, if you're sizing this against available memory.
//
// PER STREAM, not combined: the streams carry independent things, and a
// command that chatters on stderr should not shrink the room a legitimate
// stdout payload has. The cost of that choice is a factor of two on the bound,
// which the headroom above absorbs.
const maxCaptureBytes = 64 << 20

// cappedWriter is the io.Writer Run captures each stream into: a bytes.Buffer
// that stops accumulating — and reports that it did — once one more write
// would carry it past limit.
//
// Writes always report full success (len(p), nil) even after overflow. An
// error here would stop os/exec's copy goroutine while the child kept writing
// into a pipe nobody drains, so the child would block until the timeout
// instead of dying now; discarding cheaply and letting onOverflow kill it is
// prompt and cannot deadlock.
//
// The mutex is defensive, not required by the current call pattern. It can
// look load-bearing because cmd.WaitDelay bounds how long Wait blocks (see
// waitDelay above) — but that field only bounds how long Wait waits on the
// PIPES. Checked against $GOROOT/src/os/exec/exec.go: Cmd.Wait always calls
// Cmd.awaitGoroutines, and on the WaitDelay/ctx-cancellation path also goes
// through Cmd.watchCtx first; both of those, on the branch where the timer
// fires, force-close the pipes to unstick a lingering copy goroutine and
// THEN still do a blocking `<-c.goroutineErr` before returning. That channel
// receive is a happens-before edge over every Write the goroutine made, so
// by the time cmd.Run() returns and Run reads these fields, the copy
// goroutine has already finished — there is no race today.
//
// The lock stays anyway. It is cheap (one lock per 32 KiB pipe chunk — the
// buffer size io.Copy defaults to for this pipe-to-Writer copy), and
// cappedWriter's own state (buf, the overflow flag) is otherwise
// unsynchronized: a future change that reads overflowed() or String() from
// another goroutine, or that starts a second reader before Wait returns,
// would silently depend on an invariant enforced three files away in
// os/exec's internals rather than on anything visible here.
type cappedWriter struct {
	// limit is the maximum number of bytes buf will hold.
	limit int
	// onOverflow fires exactly once, on the first write that overflows. Run
	// passes the context's cancel func, which kills the child.
	onOverflow func()

	mu       sync.Mutex
	buf      bytes.Buffer
	overflow bool
}

// Write appends p while it fits, and otherwise discards it and marks the
// stream overflowed. Never returns an error; see the type's doc comment.
func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	first := false
	if !w.overflow {
		if w.buf.Len()+len(p) > w.limit {
			w.overflow, first = true, true
		} else {
			w.buf.Write(p) // documented never to return an error
		}
	}
	w.mu.Unlock()
	if first && w.onOverflow != nil {
		w.onOverflow()
	}
	return len(p), nil
}

// overflowed reports whether the stream exceeded its limit.
func (w *cappedWriter) overflowed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.overflow
}

// String returns what was captured before any overflow.
func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// describeLimit is how many CODE POINTS each variable-length part of
// Describe's one-liner is truncated to. It bounds untrusted subprocess text on
// its way into an error message. This is this package's own policy: other
// packages cap their own subprocess text with their own constants, and nothing
// couples the values.
const describeLimit = 200

// CommandResult is the outcome of one Run call. Value semantics throughout —
// Argv is COPIED on
// construction by every constructor in this package, so a caller's slice
// cannot mutate a stored result after the fact.
type CommandResult struct {
	Argv       []string
	ReturnCode int
	Stdout     string
	Stderr     string
	// TimedOutAfter is the deadline the command was killed at, set only by
	// Run's timeout branch; zero for every other outcome. ReturnCode is still
	// the 127 sentinel there (callers that only read OK() are unchanged), but
	// Describe reads this field so a timeout is never reported as
	// "exited 127" -- a reader takes that for a missing binary, when the
	// command in fact ran and was killed at its deadline (tevel-hktv9).
	TimedOutAfter time.Duration
}

// OK reports whether the command exited zero.
func (r CommandResult) OK() bool {
	return r.ReturnCode == 0
}

// Describe renders a human-facing one-liner: the argv, the exit code, and the
// LAST LINE of whichever of stderr/stdout is non-empty (stderr preferred).
// A result with TimedOutAfter set renders as
// `"<argv>" timed out after <d> and was killed` instead, with no exit code
// and no tail, so a timeout is never read as "exited 127".
//
// The text is trimmed with strings.TrimSpace and the last line is whatever
// follows the last "\n" of the trimmed text. Only "\n" (and so "\r\n")
// ends a line: other separators such as U+2028 or a lone "\r" do not.
//
// Two deliberate properties of the rendering.
//
// The first: BOTH variable-length pieces — the joined argv and the tail —
// are truncated to describeLimit code points. The tail is untrusted
// subprocess output, and the argv echoes whatever was passed (a failed
// `bd note <id> <text>` would otherwise reproduce the whole note in an
// error). The joined argv is truncated AFTER joining, not per element, so an
// argv that is long because it has many arguments is bounded too. Truncation
// is silent, with no ellipsis, because that is exactly what the decode paths
// this borrows the limit from do.
//
// The second: each capped piece is then rendered with %q, in strconv.Quote
// form. The argv is assembled from tracker text and the tail is raw
// subprocess output, and this string is destined for a caller's error text
// and the terminal-facing streams that carry it onward — the conductor's
// stderr channel, the tick report — so a control sequence embedded in either
// piece must not survive into rendered output whatever consumes it. The cap
// runs FIRST, so the size ceiling bounds the raw text rather than its
// escaped form: each quoted piece is at most 10*describeLimit+2 code points
// (%q can expand a single code point to a ["\Uxxxxxxxx"]-shaped
// ten-character escape, plus the two quote characters).
//
// NOT FOR THE JOURNAL. A site that hands the line to Store.Record as a field
// of its own uses JournalText instead (tevel-cbv5w): the journal's encoder
// escapes C0, DEL, C1 and every format character at write time
// (journal.encodeLine, tevel-n9umc), so quoting here as well would store
// each escape a second time — an ESC as "\\x1b" — in a file no reader
// unquotes. That is internal/compact's boundary too: escape where text is
// RENDERED, journal it raw. An error that carries this line and is later
// journalled whole is an error, not a journal field, and keeps it quoted.
//
// %q does not guarantee the rendered text still LOOKS like its input — it
// escapes non-printable code points but leaves printable ones, including
// homoglyphs, untouched. That distinct concern belongs to tevel-dlauf; this
// function is not a faithfulness guarantee.
func (r CommandResult) Describe() string {
	argv, tail := r.describeParts()
	if r.TimedOutAfter > 0 {
		// A timeout has no exit status and its Stderr is only the context
		// error's text, so neither the sentinel code nor that tail is worth
		// rendering: the deadline is the whole story.
		return fmt.Sprintf("%q timed out after %s and was killed", argv, r.TimedOutAfter)
	}
	return fmt.Sprintf("%q exited %d: %q", argv, r.ReturnCode, tail)
}

// JournalText is Describe's line for the journal: the same two pieces under
// the same describeLimit cap and the same timeout shape, interpolated BARE
// rather than with %q.
//
// Use it only where the text becomes a journal field (Store.Record's data),
// never where it is printed, returned as an error or appended to a report:
// it carries whatever control bytes the subprocess wrote, and is safe on
// disk only because journal.encodeLine escapes them there. See Describe for
// why the two boundaries differ.
func (r CommandResult) JournalText() string {
	argv, tail := r.describeParts()
	if r.TimedOutAfter > 0 {
		return fmt.Sprintf("%s timed out after %s and was killed", argv, r.TimedOutAfter)
	}
	return fmt.Sprintf("%s exited %d: %s", argv, r.ReturnCode, tail)
}

// describeParts returns the capped joined argv and the capped last line of
// stderr (else stdout), unescaped: the two pieces Describe quotes and
// JournalText does not. The tail is empty for a timed-out result, which
// renders none.
func (r CommandResult) describeParts() (argv, tail string) {
	argv = term.Head(strings.Join(r.Argv, " "), describeLimit)
	if r.TimedOutAfter > 0 {
		return argv, ""
	}
	detail := r.Stderr
	if detail == "" {
		detail = r.Stdout
	}
	detail = strings.TrimSpace(detail)
	return argv, term.Head(detail[strings.LastIndexByte(detail, '\n')+1:], describeLimit)
}

// CommandFailed is returned (never panicked) when a Run call's command
// exited non-zero and its Options did not set NoCheck. It carries the full
// CommandResult so a caller that wants the failed command's output has it
// without unwrapping anything else.
type CommandFailed struct {
	Result CommandResult
}

// Error renders the same one-liner as Result.Describe.
func (e *CommandFailed) Error() string {
	return e.Result.Describe()
}

// Is reports that a *CommandFailed matches errs.ErrScheduler (and any other
// *errs.Error of KindScheduler) under errors.Is, but NOT errs.ErrZellij or
// any other specific kind.
//
// Every phase's blanket scheduler-error handling has to cover a failing
// external tool exactly as it covers a failing adapter — a git that will not
// create a worktree and a bd that will not parse are the same kind of problem
// to a caller doing broad error handling. errs.Error's own Kind() matches itself
// plus the shared KindScheduler root; CommandFailed has no *errs.Error of its
// own to delegate to (it needs to carry Result, which *errs.Error cannot), so
// it implements the same Is contract by hand instead.
func (e *CommandFailed) Is(target error) bool {
	t, ok := target.(*errs.Error)
	return ok && t.Kind() == errs.KindScheduler
}

// Options configures one Run call. The zero value is an inherited environment,
// the parent's working directory, DefaultTimeout, and checking enabled.
//
// ADDING A FIELD HERE IS MEANT TO BREAK A TEST BUILD. fake_test.go asserts an
// Options field by field rather than with reflect.DeepEqual (see Env below for
// why nothing may format a whole Options), and a per-field loop silently
// ignores a field nobody added to it. An unkeyed composite literal in that
// file is pinned to this struct's field count, so a new field stops it
// compiling. Two edits are then owed — that loop AND the literal — and only
// the literal reports itself. Its comment says what to do; do not defuse it by
// keying it.
type Options struct {
	// Cwd is the child's working directory. Empty means the parent's own
	// working directory.
	Cwd string
	// Env is the child's environment. NIL means INHERIT the parent's
	// environment; a NON-NIL, EMPTY map means an EMPTY environment, which
	// replaces the environment wholesale even though it is empty. Go's
	// exec.Cmd.Env distinguishes nil (inherit) from a non-nil empty slice (no
	// environment) the same way. Both halves of this are worth restating
	// because they look identical in a diff: "Env: nil" and "Env:
	// map[string]string{}" differ by exactly this.
	//
	// That a whole environment must never reach this field from a non-test
	// file, and that a whole Options must never reach a printing call, is
	// now held rather than assumed by options_env_guard_test.go.
	Env map[string]string
	// Timeout is the wall-clock limit before the command is killed. Zero
	// means DefaultTimeout, the same way NoCheck's zero value stands in for
	// checking being on, below.
	Timeout time.Duration
	// NoCheck suppresses the failure check: by default a non-zero exit returns
	// a *CommandFailed unless the caller opts out. Naming this field Check
	// bool would make Go's zero value mean "do not check" and silently turn
	// every un-set call site into a non-failing one — exactly backwards from
	// every existing call site's intent. Spelled as NoCheck, a zero-valued
	// Options checks.
	NoCheck bool
}

// Runner is the seam the scheduler's phases and adapters make their external
// tool invocations through, so a scripted RecordingRunner can stand in for a
// real subprocess in a test. Two places deliberately bypass it —
// internal/worker spawns the operator's [worker] command with its own
// exec.Command because it must own that child's signal handling (worker.go),
// and cmd/shachar's runGit predates the adapter and is documented to fold into
// it — so "every" would overstate it.
type Runner interface {
	Run(argv []string, opts Options) (CommandResult, error)
}

// execRunner is the real Runner: it shells out.
type execRunner struct {
	// maxCapture is the per-stream capture cap. Zero — the only value any
	// production construction uses, since Default is the zero value — means
	// maxCaptureBytes. It exists as a field purely so this package's own
	// tests can exercise the overflow path against a tiny cap instead of
	// generating 64 MiB, without a mutable package-level knob a caller could
	// reach.
	maxCapture int
}

// Default is the real Runner, exported so a caller that was not handed one
// explicitly can fall back to it, since Go has no default argument values. A
// nil Runner passed to an adapter's constructor means "use process.Default", by
// convention documented on each adapter.
var Default Runner = execRunner{}

// Run shells out.
//
// Build: exec.CommandContext over a context.WithTimeout of the effective
// timeout; Dir from Cwd; Env set to "key=value" pairs when opts.Env is
// non-nil, left nil (inherit) otherwise; stdout and stderr captured into
// SEPARATE, SIZE-CAPPED buffers, two distinct streams rather than combined
// output; WaitDelay set, which is
// what makes the timeout below an actual bound rather than a hope (see
// waitDelay); and SysProcAttr.Setpgid with a cmd.Cancel override, which is
// what lets a cancellation reach the command's descendants — see the comment
// at that assignment for when it does.
//
// Four outcomes, all funnelled through finalize so the check/NoCheck gate
// is applied identically regardless of which one happened:
//
//   - Normal completion (exit zero or not): ReturnCode from
//     cmd.ProcessState.ExitCode(), the two streams from the buffers.
//
//   - CAPTURE OVERFLOW: either stream produced more than maxCaptureBytes. The
//     command is killed at once and the call FAILS, in the shape the other two
//     failure branches already use — ReturnCode 127, a message in Stderr, both
//     captured streams DISCARDED. Failing rather than truncating is the point:
//     a truncated capture is INCOMPLETE OUTPUT handed back as if it were
//     complete, which no caller can detect — sharpest for the callers that
//     parse a large payload (`bd --json`, `zellij ... --json`), where it
//     buys a misparse downstream attributed to the wrong thing, but wrong for
//     the unparsed ones too (worktrees.runSetup's operator-configured
//     setup_commands only read OK()/Describe(), and a half-captured Describe
//     misreports what happened). A loud failure here beats either.
//     Discarding what was captured keeps that impossible and matches the
//     timeout branch, which discards for the same reason. See
//     maxCaptureBytes.
//
//   - A start failure (binary missing, permission denied) or a TIMEOUT:
//     ReturnCode 127, Stderr set to the error's text. ctx.Err() is checked
//     EXPLICITLY to tell a timeout apart from a start failure, because
//     CommandContext kills the child on deadline and Run() surfaces that kill
//     as an ordinary *exec.ExitError — the same shape a ProcessState-bearing
//     normal exit has — not as anything that says "timeout" on its face.
//     Anything the child wrote BEFORE the deadline is discarded, not
//     returned: a timed-out call yields empty streams. Measured, not assumed.
//
// Captured bytes are returned as a Go string unchanged (inherently valid as a
// byte sequence, not necessarily as UTF-8); nothing is decoded or rejected.
//
// Accepted, pinned behaviours, each naming what holds it:
//
//   - A deadline or a capture-cap overflow kills the command's whole process
//     group — but only while its DIRECT CHILD is still running (see the
//     comment on cmd.Cancel below). The descendants that child spawned then
//     die with it. If the direct child has already exited, no kill happens
//     and those descendants survive, whatever this call goes on to report;
//     that is the next bullet's case. Pinned by
//     TestExecRunnerTimeoutKillsTheWholeProcessGroup and
//     TestExecRunnerCaptureOverflowKillsTheWholeProcessGroup, one per path.
//
//   - A child that EXITS but leaves a descendant holding the inherited pipes
//     returns after waitDelay with that child's REAL exit code and the output
//     captured so far, rather than blocking until the full timeout and then
//     reporting the timeout sentinel (127, empty streams) for a command that
//     in fact succeeded. Chosen deliberately: something has to be picked for
//     a case that is a hang otherwise, and reporting what the command
//     actually did — promptly — beats manufacturing a failure after a
//     60-second stall. Pinned by
//     TestExecRunnerExitedChildWithLingeringDescendantReturnsItsRealExitCode.
//
//   - Empty argv: argv[1:] below panics ("slice bounds out of range
//     [1:0]"). It is a programmer error that aborts the caller; this
//     deliberately does not add a new CommandFailed error path the Runner
//     interface never declared.
//
//   - Signal death: a child killed by a signal reports ReturnCode -1
//     (os.ProcessState.ExitCode()'s sentinel), not the signal number. The
//     check gate treats any non-zero code as a failure either way.
func (r execRunner) Run(argv []string, opts Options) (CommandResult, error) {
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)

	// The child leads its own process group (Setpgid), and Cancel is the hook
	// that kills it. The deadline and the capture-cap overflow are both WIRED
	// to that hook (cappedWriter's onOverflow IS this ctx's cancel func), and
	// those are the cases where Run discards both captured streams and reports
	// the command a failure, so leaving descendants alive past that point served
	// nothing.
	//
	// WIRED is not RUN, and what separates them is the direct child's own
	// exit. os/exec calls Cancel from a watcher that stops watching once Wait
	// has reaped that child ($GOROOT/src/os/exec/exec.go, Cmd.Wait and
	// Cmd.watchCtx), so a cancellation arriving after the child exited on its
	// own kills nothing at all. Measured on the overflow path, with the child
	// exiting while a descendant it backgrounded keeps flooding: the overflow
	// is reported, Cancel never runs, the descendant survives — the DECLINED
	// case below, reached from the other side.
	//
	// At the boundary the two can also interleave the opposite way, and that
	// is why killProcessGroup exists: Cmd.Wait reaps via c.Process.Wait()
	// BEFORE it receives from c.ctxResult, and Cmd.watchCtx's opening select
	// can take its ctx.Done branch whenever both cases are ready, so Cancel
	// can still run against an already-reaped child. What makes the
	// negative-pid kill safe there is killProcessGroup's own invariant, NOT
	// this hook's timing.
	//
	// DECLINED: this does not extend to a child that EXITS leaving a
	// descendant on the inherited pipes (the case waitDelay's comment
	// documents). Measured: on that path Cancel is never invoked at all —
	// Wait returns "exec: WaitDelay expired before I/O complete" with
	// ctx.Err() == nil — so covering it needs new code, not wider wording.
	// The reason not to write that code is Run's own contract: on that path
	// Run reports SUCCESS with the child's real exit code and its real
	// output, so killing survivors there would silently convert a successful
	// command's deliberate side effect into a loss the caller never asked for
	// — a larger, less predictable change than the leak it would close.
	// killProcessGroup's guard reaches the same place from the other side:
	// whenever Cancel DOES fire against an already-reaped leader, the child
	// exited on its own, and the descendants are left alone.
	//
	// CONSEQUENCE: Setpgid also detaches the child from this process's own
	// group, so a signal sent to THIS process's group (Ctrl-C at a terminal,
	// or a supervisor signalling the group) no longer reaches the child. That
	// detachment is pinned by TestExecRunnerChildLeadsItsOwnProcessGroup. It is
	// accepted for the reasons below, which are arguments rather than pins.
	//
	// Every command here runs under opts.Timeout (DefaultTimeout, 60s, when it
	// is unset), which bounds it for as long as this process is alive to cancel
	// it. internal/worker, which does handle terminating signals, is
	// unaffected: its installTerminating forwards them to a child it spawns
	// with its own exec.Command (worker.go), not through this seam. Stdin is left
	// nil (os/exec gives the child /dev/null) and both output streams are
	// pipes, so the child INHERITS no tty file descriptor to be stopped on; a
	// child that opens /dev/tty for itself is outside what that bounds.
	//
	// ACCEPTED FOR THE LIVE FLEET. Now that shachar drives
	// the fleet, Ctrl-C on `mise run sched:loop` reaches only the loop: it
	// ends this process, and a bd, gh or git child in flight at that moment
	// is left to run to its own exit. The timeout above no longer bounds it
	// once this process is gone, because this process is what cancels it. The
	// gap is one short, non-interactive command per in-flight call, so at
	// worst one tracker or git write lands just after the loop stopped. That
	// is accepted rather than closed: forwarding signals into these groups
	// would mean adding signal handling to every conductor command, which
	// changes far more than this seam.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process) }
	cmd.Dir = opts.Cwd
	if opts.Env != nil {
		env := make([]string, 0, len(opts.Env))
		for k, v := range opts.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	// Bound Wait's own blocking. Without this, capturing into buffers makes
	// Wait block until every writer of the pipes closes, which a grandchild
	// left behind by a child that EXITED never does — see waitDelay's doc
	// comment.
	cmd.WaitDelay = waitDelay

	// Capture into capped buffers, and kill the child the moment either one
	// overflows: cancel is this ctx's kill switch, wired to cmd.Cancel above,
	// so the command stops producing instead of running out its timeout against
	// a writer that is throwing the bytes away. See maxCaptureBytes and
	// cappedWriter.
	limit := r.maxCapture
	if limit == 0 {
		limit = maxCaptureBytes
	}
	stdout := &cappedWriter{limit: limit, onOverflow: cancel}
	stderr := &cappedWriter{limit: limit, onOverflow: cancel}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	// INVARIANT: whatever error Cancel returns cannot change which of Run's
	// four outcomes this call reports. Cancel can only have fired once ctx
	// is cancelled, and by then Start has already succeeded and ctx.Err()
	// is non-nil — so the switch below takes either the overflow case
	// (checked first) or the ctx.Err() case, and NEITHER reads runErr. Only
	// the "process never started" case below reads runErr, and Cancel
	// cannot have fired on that path.
	runErr := cmd.Run()

	var result CommandResult
	switch {
	case stdout.overflowed() || stderr.overflowed():
		// BEFORE the ctx.Err() case, not after: overflow cancels ctx itself,
		// so by this point ctx.Err() is non-nil and would otherwise claim
		// this as a timeout — the one thing it certainly is not.
		result = CommandResult{
			Argv:       copyArgv(argv),
			ReturnCode: 127,
			Stderr: fmt.Sprintf(
				"captured output exceeded the %d-byte per-stream limit; the command was killed",
				limit,
			),
		}
	case ctx.Err() != nil:
		// The deadline fired before Run() returned. See the doc comment
		// above for why ctx.Err() has to be consulted explicitly rather
		// than trusting runErr's type.
		// Stderr keeps the context error's text ("context deadline
		// exceeded"): internal/tracker classifies a transport failure on it.
		// TimedOutAfter is what Describe renders instead.
		result = CommandResult{
			Argv:          copyArgv(argv),
			ReturnCode:    127,
			Stderr:        ctx.Err().Error(),
			TimedOutAfter: timeout,
		}
	case cmd.ProcessState == nil:
		// The process never started: ProcessState is only populated once
		// Wait (which Run calls) has observed an exit.
		result = CommandResult{Argv: copyArgv(argv), ReturnCode: 127, Stderr: runErr.Error()}
	default:
		// Started and exited, zero or not — cmd.Run() reports a non-zero
		// exit as a non-nil error too, but that is neither a start failure
		// nor a timeout, so ProcessState decides here, not runErr's
		// nil-ness.
		result = CommandResult{
			Argv:       copyArgv(argv),
			ReturnCode: cmd.ProcessState.ExitCode(),
			Stdout:     stdout.String(),
			Stderr:     stderr.String(),
		}
	}
	return finalize(result, opts)
}

// killProcessGroup SIGKILLs the whole process group led by p — but only while
// p is still unreaped; if the probe fails, that error is returned verbatim and
// nothing is signalled. The code filters nothing, so read the guarantee off the
// call site rather than off the return: for THIS package's own callers,
// os.ErrProcessDone is the failure actually produced, because "os: process
// already released" needs a Release call this package never makes (os/exec's
// Wait reaps a cmd.Process instead). It is not the only failure the type can
// return in general — a child that changes its real uid (a setuid wrapper such
// as sudo) makes the probe's kill(2) fail with EPERM instead, a raw
// syscall.Errno. That case is harmless here, not absent: Run's outcome switch
// never reads Cancel's return value on the timeout path (see the INVARIANT
// comment above cmd.Run()), so a declined kill from either cause reports the
// same result.
//
// WHY kill(-pid) IS SAFE AGAINST PID REUSE AT ALL. It names a process GROUP
// by its id, and a pgid stays reserved for as long as the group still has a
// member: POSIX requires that a process group id not be reused until the
// group's lifetime ends, and that lifetime ends only when its last member
// leaves. Measured on this kernel, in a private pid namespace with pid_max
// set to 400: with the leader reaped but one group member still alive, 4000
// forks (ten wraparounds of that pid space) never reissued the leader's pid;
// with the group emptied, the same loop reissued it. So for as long as there
// is anything of ours left to kill, the signal cannot reach an unrelated
// group.
//
// WHAT THE GUARD ADDS. The complement of that invariant is the one real
// window: if the group has ALREADY emptied, the pid is free, and a recycled
// holder that had made itself a group leader would take the SIGKILL. The
// probe closes the long half of it — os.Process answers os.ErrProcessDone
// once it has been reaped, which a raw syscall.Kill has no way to know (the
// probe is nil before cmd.Wait and os.ErrProcessDone after; the test named
// below is that assertion) — and that half is reachable, because
// os/exec may call Cancel well after the reap (see the comment at the
// cmd.Cancel assignment in Run). What is left is the few instructions
// between the probe and the kill, in which the group would have to empty AND
// the pid space (4194304 wide by default here) wrap all the way back to
// p.Pid. Narrowed, not closed; stated that way on purpose.
//
// Declining after the reap costs Run no kill it wanted: a reaped leader means
// the child exited on its own, and descendants of a child that exited are the
// ones this package leaves alive by design. Which of Run's four outcomes such
// a call then reports is a separate question, decided by Run's own switch and
// not by this function — in the declines measured so far it was the 127
// sentinel, not the SUCCESS the DECLINED paragraph describes. os/exec expects
// this return: watchCtx treats os.ErrProcessDone from Cancel as "the process
// already finished" and injects no error of its own. Pinned by
// TestKillProcessGroupDeclinesOnceTheLeaderIsReaped.
func killProcessGroup(p *os.Process) error {
	if err := p.Signal(syscall.Signal(0)); err != nil {
		return err
	}
	return syscall.Kill(-p.Pid, syscall.SIGKILL)
}

// finalize applies the check/NoCheck gate process.run applies after building
// a CommandResult: `if check and not result.ok: raise CommandFailed(result)`.
// Shared by execRunner.Run and RecordingRunner.Run's matched-prefix branch so
// the gate has exactly one implementation.
func finalize(result CommandResult, opts Options) (CommandResult, error) {
	if !opts.NoCheck && !result.OK() {
		return result, &CommandFailed{Result: result}
	}
	return result, nil
}

// copyArgv returns a copy of argv, so a CommandResult's Argv cannot be
// mutated through the caller's original slice.
func copyArgv(argv []string) []string {
	out := make([]string, len(argv))
	copy(out, argv)
	return out
}
