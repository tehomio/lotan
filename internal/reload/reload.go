// Package reload notices that the scheduler's own binary or configuration
// changed, and restarts into it.
//
// A loop runs for hours. When someone fixes a scheduler bug in another
// terminal, every running loop is still executing the code it started with
// and will keep executing it until a human remembers to go and restart each
// one — which is exactly the moment they are least likely to. So the loop
// watches the file it was started from and re-execs itself when it changes.
//
// Restarting is free BY CONSTRUCTION, and only because of how the rest of
// shachar is built: every durable fact is in a journal, and a tick holds
// nothing in memory between iterations. A restarted loop knows precisely
// what its predecessor knew — the same property that makes a killed
// scheduler recoverable, reused.
//
// Two things this deliberately does not do.
//
// It never restarts a worker pane. The wrapper supervising a live agent is
// a separate process; re-execing the loop never touches it, so an agent
// mid-run never loses work that is not yet in any journal. Fingerprint is
// what a scheduler stamps on a pane at spawn, and what later tells a pane
// apart from a loop that has since moved on — briefing it, rather than
// restarting it out from under the agent inside it. That briefing logic
// lives in the scheduler package; this package
// only supplies the fingerprint it compares against.
//
// It never execs into a candidate that would not start. A binary or config
// file saved half-written in another terminal would otherwise take down
// every scheduler in the session at once, which is a far worse failure than
// running slightly stale code. Preflight is that check: run the candidate
// with --help under a timeout, then confirm the candidate itself loads the
// configuration (`--repo <root> [--config <path>] config`).
// A change that fails leaves the loop running the old code, saying so once,
// and re-checking every poll until it is fixed.
//
// # Watched set and preflight
//
// A compiled binary reloads differently from interpreted source:
//
//   - WATCHED SET. The running BINARY's own bytes (a compiled artifact, not
//     source) plus the config layers. There is no directory of many source
//     files to watch; the executable stands in for all of them.
//   - PREFLIGHT. There is no per-file compile step: nothing analogous exists
//     for an already-compiled binary — if it runs at all, the Go toolchain
//     already proved it was whole. What is load-bearing is the start probe
//     (the candidate answers --help) and the configuration load (the candidate
//     answers `config`, so a newer release's config keys or values are
//     validated by the candidate's own parser rather than the old running
//     binary's).
//   - The binary-path watch is now fed by internal/update's ReleaseWatch
//     (tevel-g0xvi.11), which swaps this file from a published release; this
//     package still performs the restart.
package reload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// Decision is what SourceWatch.Poll concluded this poll.
type Decision struct {
	// Restart is set when the watched set changed and the new candidate
	// passed preflight.
	Restart bool
	// Refused is set when a change was seen but refused, and only on the
	// poll that first saw THAT version — so a broken save does not reprint
	// every poll.
	Refused string
}

// exePath resolves the path of the running executable. It is the ONE seam
// WatchedPaths and RestartArgv both go through to name "the binary this
// loop would watch and re-exec into" — tests substitute a scratch helper
// script for it, so a fixture never needs to literally rebuild or run under
// the process under test. See reload_test.go.
var exePath = os.Executable

// resolvedExe is exePath with any symlink in it evaluated away, —
// WatchedPaths and RestartArgv both
// want the canonical path, not whatever route happened to launch this
// process. A symlink that cannot be resolved (dangling, or a permission the
// process lacks) falls back to the unresolved path rather than failing
// outright: the raw path is still a valid thing to watch or re-exec into,
// just not a canonicalized one.
func resolvedExe() (string, error) {
	exe, err := exePath()
	if err != nil {
		return "", err
	}
	if real, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
		return real, nil
	}
	return exe, nil
}

// Executable is the resolved path of the running binary — the file SourceWatch
// fingerprints and Restart execs into. internal/update swaps exactly this file,
// so a release swap is precisely what this watch sees change.
func Executable() (string, error) { return resolvedExe() }

// WatchedPaths is every file whose contents decide how this process
// behaves: the running binary, plus the configuration layers that exist. A
// loop resolves its Config once, before the loop starts, so a config edit
// is exactly as stale as a binary edit and wants the same restart.
//
// The layers are the checked ones Load layers (config.ResolvedLayerPaths),
// including the home-local layer; a layout, legacy-state or home-layer trust
// failure is returned with the watched set named, never answered with a
// silently executable-only set. The user-wide usage snapshot and its lease are
// not configuration and are never watched.
func WatchedPaths(cfg config.Config, explicitConfig string) ([]string, error) {
	exe, err := resolvedExe()
	if err != nil {
		return nil, fmt.Errorf("reload: resolve watched executable: %w", err)
	}
	layers, err := config.ResolvedLayerPaths(cfg.RepoRoot, explicitConfig)
	if err != nil {
		return nil, fmt.Errorf("reload: resolve the watched configuration layers: %w", err)
	}
	paths := []string{exe}
	for _, layer := range layers {
		info, statErr := os.Stat(layer)
		if statErr == nil && info.Mode().IsRegular() {
			paths = append(paths, layer)
		}
	}
	return paths, nil
}

// Fingerprint is a content hash over the watched set, so a no-op save is
// not a change. Content rather than modification time on purpose: a
// formatter that rewrites a file byte for byte, or a checkout that restores
// one, must not cost a restart.
func Fingerprint(paths []string) string {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)

	digest := sha256.New()
	for _, path := range sorted {
		digest.Write([]byte(path))
		data, err := os.ReadFile(path)
		if err != nil {
			// Vanished mid-scan; fold the error text in as the "content"
			// so the fingerprint still changes rather than the scan
			// failing outright.
			data = []byte(fmt.Sprintf("<unreadable: %v>", err))
		}
		digest.Write(data)
		digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// PreflightTimeout bounds how long each candidate probe (`--help`, `config`)
// may run before preflight assumes something is wrong. A var, not a const, so
// a test can shrink it to prove the timeout branch genuinely fires without a
// real 30-second wait; see reload_test.go.
var PreflightTimeout = 30 * time.Second

// probeWaitDelay bounds the EXTRA time probeCommand may spend waiting on the
// candidate's stdout/stderr pipes after the candidate PROCESS ITSELF has
// already exited or been killed.
//
// Without it, a candidate that backgrounds a child before exiting — a shell
// script running `sleep 30 &` and then `exit 0` — leaves that grandchild
// holding the pipe's write end open, and os/exec reads a pipe until EOF by
// default: Run() would block for the grandchild's entire lifetime,
// regardless of PreflightTimeout, since PreflightTimeout only bounds the
// CONTEXT and CommandContext's default Cancel only kills the DIRECT child.
// Measured before this existed: `sleep N &; exit 0` returned after N
// seconds flat, not after PreflightTimeout.
//
// os/exec's own doc for Cmd.WaitDelay is what fixes this: its timer starts
// at the EARLIER of the context finishing or Wait observing the candidate's
// own exit, so it bounds both shapes of hang in one setting — a direct
// child that outlives PreflightTimeout AND an already-exited child that
// left a grandchild behind. A var, not a const, so a test can shrink it the
// same way it shrinks PreflightTimeout.
var probeWaitDelay = 2 * time.Second

// maxProbeOutputBytes bounds how much of EACH of the candidate's two streams
// probeCommand keeps (tevel-zngke). A real `shachar --help` or `shachar config`
// is a few KiB; a
// candidate that writes without end was measured accumulating 686 MiB of
// allocations inside a 3-second probe when the capture was an uncapped
// bytes.Buffer. Past the cap the candidate is killed and REFUSED rather than
// its output truncated and judged: a probe that read only part of what the
// candidate said has not observed the candidate, the same rule
// internal/prompts applies to an over-cap file. A var, not a const, so a test
// can shrink it.
var maxProbeOutputBytes = 1 << 20 // 1 MiB

// cappedBuffer keeps at most limit bytes of what is written to it. The first
// write that would cross the limit marks it overflowed and calls onOverflow
// (probeCommand's cancel, which kills the candidate); every write, before and
// after, reports full success, so os/exec's copy goroutine keeps draining the
// pipe instead of leaving a writer blocked on it until the timeout. Each
// stream gets its own buffer, written only by that stream's copy goroutine,
// and read only after cmd.Run has waited for that goroutine.
type cappedBuffer struct {
	buf        bytes.Buffer
	limit      int
	overflowed bool
	onOverflow func()
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.overflowed {
		return len(p), nil
	}
	if room := c.limit - c.buf.Len(); len(p) > room {
		c.buf.Write(p[:room])
		c.overflowed = true
		if c.onOverflow != nil {
			c.onOverflow()
		}
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

// probeResult is what probeCommand observed. exited and exitCode come
// straight from cmd.ProcessState, which os/exec populates the moment the
// candidate PROCESS is reaped — before WaitDelay's own I/O-draining logic
// ever runs. That ordering is what makes exited/exitCode authoritative even
// when err is non-nil for an unrelated reason (a WaitDelay-forced pipe
// close reports exec.ErrWaitDelay even though the candidate itself exited
// 0): the candidate's own exit is a fact about the candidate, and closing
// its pipes early to stop waiting on a grandchild does not un-happen it.
// overflowed names the stream that went past maxProbeOutputBytes ("" when
// neither did).
type probeResult struct {
	stdout, stderr string
	overflowed     string
	exited         bool
	exitCode       int
	err            error
}

// probeCommand runs candidate with args and captures both streams, each bounded
// by maxProbeOutputBytes. A package var, real by default, so a test could
// substitute it — though every acceptance test for this package instead
// points at a real scratch helper script and lets this run for real, because
// Preflight's whole value is proving the candidate actually starts and loads
// configuration.
//
// The cap's kill goes through a context derived from ctx, so it never makes
// ctx itself report DeadlineExceeded: probeCandidate's timeout branch still
// means only "PreflightTimeout ran out".
var probeCommand = func(ctx context.Context, candidate string, args ...string) probeResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, candidate, args...)
	cmd.WaitDelay = probeWaitDelay
	outBuf := &cappedBuffer{limit: maxProbeOutputBytes, onOverflow: cancel}
	errBuf := &cappedBuffer{limit: maxProbeOutputBytes, onOverflow: cancel}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	err := cmd.Run()
	result := probeResult{stdout: outBuf.buf.String(), stderr: errBuf.buf.String(), err: err}
	switch {
	case errBuf.overflowed:
		result.overflowed = "stderr"
	case outBuf.overflowed:
		result.overflowed = "stdout"
	}
	if cmd.ProcessState != nil {
		result.exited = true
		result.exitCode = cmd.ProcessState.ExitCode()
	}
	return result
}

// probeCandidate runs candidate with args under PreflightTimeout and
// probeWaitDelay, returning "" if it exited 0 within the output cap, else a
// scrubbed refusal reason prefixed with failPrefix or startPrefix.
func probeCandidate(candidate string, args []string, label, failPrefix, startPrefix string) string {
	ctx, cancel := context.WithTimeout(context.Background(), PreflightTimeout)
	defer cancel()

	result := probeCommand(ctx, candidate, args...)

	// Checked in this exact order, and the order is the fix:
	//
	//  1. A candidate that genuinely exited 0 is a success, full stop —
	//     checked before ctx.Err() and before result.err, because neither
	//     is trustworthy here: ctx may have since expired (this candidate
	//     could have raced right up against PreflightTimeout) and result.err
	//     may be exec.ErrWaitDelay (a grandchild held a pipe open past
	//     probeWaitDelay), and NEITHER of those means the candidate failed
	//     to start. It did; a good binary must never be refused for either
	//     reason.
	//  2. Only once (1) has ruled out "it succeeded" does ctx.Err() get to
	//     mean "we gave up and killed it" — this also covers a candidate
	//     that was non-zero/signal-killed BECAUSE our own timeout fired,
	//     which result.exited alone cannot distinguish from a candidate
	//     that failed entirely on its own.
	//  3. A candidate that exited non-zero (or died by signal) on its own,
	//     inside the time budget, is the failure case — this is
	//     the signal-death shape, unrelated to our own timeout.
	//  4. A candidate that never got as far as exiting at all — no such
	//     file, not executable, and the like — never touches (1)-(3).
	//
	// One check precedes all four: a candidate that wrote more than
	// maxProbeOutputBytes to either stream is refused whatever its exit, since
	// the probe killed it (or, had it exited 0 first, kept only part of what it
	// said) and so never observed its full output (tevel-zngke).
	if result.overflowed != "" {
		return fmt.Sprintf("%s: wrote more than %d bytes to %s answering %s", failPrefix, maxProbeOutputBytes, result.overflowed, label)
	}
	if result.exited && result.exitCode == 0 {
		return ""
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("%s: timed out after %s", startPrefix, PreflightTimeout)
	}
	if result.exited {
		// The last line is cut at EVERY line break (term.IsLineBreak), not
		// just "\n", and then scrubbed: this is raw candidate output on its
		// way to the operator's terminal, so a lone "\r", NEL or U+2028 must
		// not start a new visual line and an escape must not be executed
		// (tevel-m9zu6.178).
		detail := strings.TrimSpace(firstNonEmpty(result.stderr, result.stdout))
		last := fmt.Sprintf("exit %d", result.exitCode)
		if detail != "" {
			last = term.ScrubTerminalText(term.LastLine(detail))
		}
		return fmt.Sprintf("%s: %s", failPrefix, last)
	}
	return fmt.Sprintf("%s: %v", startPrefix, result.err)
}

// probeStart actually starts the candidate binary; "" if it came up. Since the restart is an exec into
// exactly this candidate, the honest check is to run it, under a timeout so
// a candidate that never exits cannot freeze the loop that is checking it,
// and under probeWaitDelay so a candidate that DOES exit but left a
// background child behind cannot either (see probeWaitDelay's own comment).
func probeStart(candidate string) string {
	return probeCandidate(candidate, []string{"--help"}, "--help", "does not start", "could not be started for checking")
}

// configProbeArgs builds the argv for the candidate's read-only `config`
// subcommand. Global flags precede the subcommand because shachar's root
// FlagSet is non-interspersed.
func configProbeArgs(cfg config.Config, explicitConfig string) []string {
	var args []string
	if cfg.RepoRoot != "" {
		args = append(args, "--repo", cfg.RepoRoot)
	}
	if explicitConfig != "" {
		args = append(args, "--config", explicitConfig)
	}
	return append(args, "config")
}

// probeConfig asks the candidate binary to load and resolve the configuration
// via its `config` subcommand (which resolves without creating state
// directories and exits non-zero on error). Running the candidate rather than
// calling config.Load in-process lets a newer binary accept new config keys or
// provider values that the old running binary's parser does not know.
func probeConfig(candidate string, cfg config.Config, explicitConfig string) string {
	return probeCandidate(
		candidate,
		configProbeArgs(cfg, explicitConfig),
		"config",
		"configuration no longer loads",
		"configuration no longer loads",
	)
}

// firstNonEmpty returns a unless it is empty, else b.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Preflight is "" if the changed candidate would start and load the
// configuration, else the first reason it would not. candidate is the watched
// executable (WatchedPaths' first element); cfg.RepoRoot and explicitConfig
// are passed to the candidate's `config` subcommand so the candidate validates
// configuration with its own parser.
//
// NO PER-FILE COMPILE STEP: nothing analogous exists for an already-compiled
// binary — if the candidate is not even parseable, the OS refuses to start
// it, which probeStart already reports.
func Preflight(candidate string, cfg config.Config, explicitConfig string) string {
	if failure := probeStart(candidate); failure != "" {
		return fmt.Sprintf("the package %s", failure)
	}
	return probeConfig(candidate, cfg, explicitConfig)
}

// SourceWatch polls the watched set once per tick and says what to do about
// it.
type SourceWatch struct {
	cfg      config.Config
	explicit string
	baseline string
	// refused holds the fingerprint of the last version reported refused,
	// so a still-broken candidate is refused ONCE rather than every poll.
	// It is deliberately separate from baseline, which never moves off the
	// last version that actually started: the moment the file is fixed,
	// the fingerprint changes again and Poll re-checks rather than sitting
	// on a version it already rejected.
	refused string
	// watchedSetErr holds the text of the last "could not determine the
	// watched set" refusal reported, the same once-per-version shape as
	// refused above but keyed on the error text: WatchedPaths itself is
	// what failed, so there is no fingerprint to key it on. Reset to ""
	// the moment WatchedPaths succeeds again, so a later recurrence of the
	// SAME failure is reported again rather than staying silenced forever.
	watchedSetErr string
}

// New builds a SourceWatch, taking its baseline fingerprint now.
func New(cfg config.Config, explicitConfig string) (*SourceWatch, error) {
	paths, err := WatchedPaths(cfg, explicitConfig)
	if err != nil {
		return nil, err
	}
	return &SourceWatch{
		cfg:      cfg,
		explicit: explicitConfig,
		baseline: Fingerprint(paths),
	}, nil
}

// Baseline is the fingerprint SourceWatch was constructed over.
func (w *SourceWatch) Baseline() string {
	return w.baseline
}

// Poll compares the current watched set against the baseline and says what
// to do about it. Hold the OLD
// baseline on a refusal, and report the refusal only on the first sighting
// of that broken version.
func (w *SourceWatch) Poll() Decision {
	paths, err := WatchedPaths(w.cfg, w.explicit)
	if err != nil {
		// Resolving THIS process's own executable can fail
		// (e.g. it was deleted out from under the running process), and
		// Poll's signature carries no error return, so the honest answer
		// is the same shape a broken candidate gets: refuse, once per
		// distinct failure, via watchedSetErr rather than the fingerprint
		// bookkeeping above (there is no fingerprint to key it on — the
		// thing that failed is WatchedPaths itself).
		msg := fmt.Sprintf("could not determine the watched set: %v", err)
		firstSighting := w.watchedSetErr != msg
		w.watchedSetErr = msg
		if firstSighting {
			return Decision{Refused: msg}
		}
		return Decision{}
	}
	w.watchedSetErr = ""

	current := Fingerprint(paths)
	if current == w.baseline {
		return Decision{}
	}

	reason := Preflight(paths[0], w.cfg, w.explicit)
	if reason != "" {
		firstSighting := w.refused != current
		w.refused = current
		if firstSighting {
			return Decision{Refused: reason}
		}
		return Decision{}
	}

	w.refused = ""
	return Decision{Restart: true}
}

// WatchFor is what a loop should build: a *SourceWatch, or nil when
// reloading is switched off.
func WatchFor(cfg config.Config, enabled bool, explicitConfig string) (*SourceWatch, error) {
	if !enabled {
		return nil, nil
	}
	return New(cfg, explicitConfig)
}

// AnnounceStart records that THIS process is the one now reconciling.
//
// Without it a restart is unfalsifiable. The exec replaces the process, so
// when the new image dies on the way up there is nobody left to say so: the
// journal ends at scheduler.reloaded and the log ends at the notice printed
// just before it — which is exactly what a loop that reloaded and is
// quietly ticking looks like. Pairing every loop's first act with the
// handover event makes the two readable apart cold: reloaded then started
// is a restart that took, reloaded then nothing is one that did not.
//
// The pid is here because the re-execed process is no longer recognisable
// by name the way a freshly spawned one would be — the journal, not the
// process table, is what to ask.
func AnnounceStart(s *store.Store) error {
	_, err := s.Record(config.SchedulerRunID, events.SchedulerStarted, map[string]any{
		"pid":  os.Getpid(),
		"argv": os.Args[1:],
	}, events.ActorScheduler)
	return err
}

// RestartArgv builds the argv a restart would exec into: the resolved
// running executable, followed by argv (or, when argv is nil, the current
// process' own os.Args[1:]).
//
// Deliberately the resolved executable rather than os.Args[0]: this loop
// may have been started via a PATH lookup, a relative path, or a runner
// that synthesised argv[0] some other way. The executable this process is
// running as can always run again, because it just did.
func RestartArgv(argv []string) []string {
	base, err := resolvedExe()
	if err != nil {
		base = os.Args[0]
	}
	if argv == nil {
		argv = os.Args[1:]
	}
	out := make([]string, 0, len(argv)+1)
	out = append(out, base)
	out = append(out, argv...)
	return out
}

// restartArgvFunc is RestartArgv reached through a package var, so a test
// exercising a real syscall.Exec can point Restart at a scratch helper
// binary instead of re-exec-ing the test binary's own argv[0] blind.
var restartArgvFunc = RestartArgv

// preExec is the hook Restart runs immediately before the exec; nil means
// none. cmd/shachar registers a telemetry force-flush here (SetPreExec) so a
// reloading loop does not drop the spans, logs and metric points still
// batched in its providers — syscall.Exec skips every deferred call, so the
// flush run() defers would otherwise never happen on this path. The hook
// flushes without shutting anything down: when the exec fails,
// ReloadIfChanged stays put and the loop keeps running, still exporting. A
// func hook rather than a telemetry import keeps this package free of that
// dependency.
var preExec func()

// SetPreExec registers fn to run right before every Restart's exec, replacing
// any earlier hook; nil clears it. fn must be bounded and must not fail the
// restart: whatever it does, the exec proceeds unchanged after it returns.
func SetPreExec(fn func()) { preExec = fn }

// sysExec is syscall.Exec reached through a package var, so a test can prove
// the pre-exec hook runs before the exec without replacing the test process.
var sysExec = syscall.Exec

// Restart replaces this process with a fresh one. On success it never
// returns; the caller only ever observes the error case.
//
// Right before the exec it runs the registered pre-exec hook (SetPreExec) —
// in production cmd/shachar's telemetry force-flush, the one thing that IS
// flushed here, because the exec skips the defers that would otherwise flush
// it; it tears nothing down, so a failed exec leaves telemetry working. A
// panicking hook is recovered: flushing is never a reason not to restart.
// Nothing is stashed on the environment on the way out, and stdio is not
// flushed: Go's os.Stdout/os.Stderr writes are not user-space buffered by
// default, so there is nothing to flush. The environment passed to the new image is the current
// one, UNCHANGED — this is a re-exec of self, an in-place replacement,
// not a spawn of a new process on process.Options'
// seam; the whole-environment-source guard in internal/process governs
// process.Options.Env fields specifically and does not apply here.
func Restart(argv []string) error {
	execArgv := restartArgvFunc(argv)
	runPreExec()
	return sysExec(execArgv[0], execArgv, os.Environ()) //nolint:gosec // re-exec of self by design
}

// runPreExec runs the registered hook, if any, swallowing a panic so the
// exec that follows is never prevented by it.
func runPreExec() {
	if preExec == nil {
		return
	}
	defer func() { _ = recover() }()
	preExec()
}

// doRestart is Restart reached through a package var, so ReloadIfChanged's
// own tests can simulate "the exec succeeded" — which in reality never
// returns — without ending the test process.
var doRestart = Restart

// restartNotice is where ReloadIfChanged writes the plain-language line an
// operator watching the pane sees when the source changed and passed
// preflight. Real stdout by default; a
// package var, like exePath and restartArgvFunc, so a test can capture it
// without swapping the process-wide os.Stdout.
var restartNotice io.Writer = os.Stdout

// Poller is the ONE capability ReloadIfChanged needs of a watch: say what
// this poll concluded. *SourceWatch is the implementation that decides; the
// other production one, internal/update's *ReleaseWatch, wraps a SourceWatch
// and returns its decision unchanged.
//
// It is an interface rather than the concrete *SourceWatch because
// ReloadIfChanged's only production caller — the conductor's rotation, between
// services — otherwise had no way to prove it calls this at all. A
// *SourceWatch cannot be faked from another package (its fields are
// unexported, and the seams this package's own tests use — exePath,
// doRestart — are unexported too, deliberately), so the only watch such a
// caller's test could hand over was a LIVE one, whose Poll runs the real
// preflight: probeStart and probeConfig EXECUTE the candidate binary, which under `go test`
// is the test binary itself, and on a passing preflight doRestart really execs
// it. Naming the capability here lets a caller's test inject an inert fake and
// observe the refusal path instead, with the real restart machinery
// unreachable from outside this package.
//
// WHICH IS ALSO THE CONSTRAINT ON ANY FAKE: a Poller returning
// Decision{Restart: true} drives the genuine re-exec below. A fake outside
// this package must only ever return a refusal or the zero Decision. No seam
// for the exec is exported, on purpose — the way to test the restart path is a
// row in this package, which has doRestart.
type Poller interface {
	// Poll compares the watched set against the baseline and says what to
	// do about it.
	Poll() Decision
}

// disabledWatch reports the two shapes that mean "reloading is switched off",
// both of which must answer before anything calls Poll.
//
// The plain nil is a caller that never built a watch. The second is subtler
// and is why this is a named predicate rather than one condition: a caller
// that builds its watch with WatchFor holds a *SourceWatch, and WatchFor
// answers a NIL one for "switched off". Assigned into a Poller that becomes a
// non-nil interface carrying a nil pointer, which `w == nil` cannot see and
// whose Poll would dereference nil. Reloading-is-off is a supported
// configuration, so it is recognized for what it is rather than left as a nil
// panic in the caller's loop.
func disabledWatch(w Poller) bool {
	if w == nil {
		return true
	}
	sw, isWatch := w.(*SourceWatch)
	return isWatch && sw == nil
}

// maxReasonRunes bounds the refusal reason ReloadIfChanged prints and
// journals, in code points (tevel-zngke). The reason can carry text the
// candidate wrote — its last output line — and a candidate emitting one
// unterminated multi-megabyte line once produced a 57 MB reason, written
// whole into scheduler.reload_refused. The _scheduler journal is append-only
// and never archived, so one such line inflates it permanently. The probe's
// own output cap bounds the line already; this bounds the reason itself,
// whatever produced it and whichever Poller returned it.
const maxReasonRunes = 2048

// capReason is reason cut to maxReasonRunes code points (term.Head, so the
// cut never lands mid-encoding), marked with the full byte length it was cut
// from so a reader knows the tail is missing. A reason within the cap is
// returned unchanged.
func capReason(reason string) string {
	head := term.Head(reason, maxReasonRunes)
	if len(head) == len(reason) {
		return reason
	}
	return fmt.Sprintf("%s… [truncated from %d bytes]", head, len(reason))
}

// ReloadIfChanged polls watch and restarts into changed, verified source.
// Every path out of here is survivable; the one thing this must never do is
// be the reason a scheduler stops reconciling.
//
// notify carries the ONE line printed when a change was seen but refused, and — for the same reason, staying
// put rather than crashing — the line printed when the exec itself fails
// after a reload was already journaled. It is called at most once per call
// to ReloadIfChanged. The restart announcement has no injected sink among
// ReloadIfChanged's parameters; it goes through restartNotice above instead, because it is the one line
// an operator watching the pane sees on the one path this process does not
// survive to describe any other way.
func ReloadIfChanged(watch Poller, s *store.Store, notify func(string)) {
	ReloadIfChangedWithRestart(watch, s, notify, nil)
}

// ReloadIfChangedWithRestart is ReloadIfChanged with the restart itself
// injected: restart is called, in place of Restart, only once the change
// passed preflight and the reload was journaled, with the same nil argv (this
// process's own arguments) and so the same environment and pre-exec hook when
// it delegates to Restart. A nil restart is Restart. A refusal, an unchanged
// watch or a failed journal write never reaches it; an error from it is
// handled exactly as a failed exec is.
func ReloadIfChangedWithRestart(watch Poller, s *store.Store, notify func(string), restart func([]string) error) {
	if restart == nil {
		restart = doRestart
	}
	if disabledWatch(watch) {
		return
	}

	decision := watch.Poll()
	if decision.Refused != "" {
		reason := capReason(decision.Refused)
		if notify != nil {
			notify(fmt.Sprintf(
				"scheduler source changed but will not start; staying put: %s",
				reason,
			))
		}
		_, _ = s.Record(config.SchedulerRunID, events.SchedulerReloadRefused,
			map[string]any{"reason": reason}, events.ActorScheduler)
		return
	}
	if !decision.Restart {
		return
	}

	if _, err := fmt.Fprintln(restartNotice, "scheduler source changed — restarting into it"); err != nil && notify != nil {
		notify("could not write reload notice; continuing with the journalled restart")
	}
	if _, err := s.Record(config.SchedulerRunID, events.SchedulerReloaded,
		map[string]any{"argv": os.Args[1:]}, events.ActorScheduler); err != nil {
		// A failed record has to go somewhere; refusing here,
		// before the exec, is the same "stay put and say why" shape as
		// every other refusal in this function.
		if notify != nil {
			notify(fmt.Sprintf("could not record the reload, staying put: %v", err))
		}
		return
	}

	if err := restart(nil); err != nil {
		// The exec itself failed — the binary moved, or is no longer
		// executable from here. A scheduler.reload_refused immediately
		// after a scheduler.reloaded is what that looks like in the
		// journal.
		if notify != nil {
			notify(fmt.Sprintf("could not restart into the new source, staying put: %v", err))
		}
		_, _ = s.Record(config.SchedulerRunID, events.SchedulerReloadRefused,
			map[string]any{"reason": fmt.Sprintf("exec failed: %v", err)}, events.ActorScheduler)
	}
}
