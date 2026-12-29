package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	defaultSteerPollInterval = 200 * time.Millisecond
	defaultHeartbeatInterval = time.Second
	defaultAbortGrace        = 3 * time.Second
	maxSteerDrainPasses      = 8
)

// ACPEventKind classifies an event emitted by an ACPSession.
type ACPEventKind string

// Harness-neutral ACP session event kinds matching the future internal/agyacp
// client and internal/supervisorrun's ACP protocol shape.
const (
	ACPEventAgentStart    ACPEventKind = "agent_start"
	ACPEventAgentEnd      ACPEventKind = "agent_end"
	ACPEventTextDelta     ACPEventKind = "text_delta"
	ACPEventMessageEnd    ACPEventKind = "message_end"
	ACPEventToolStart     ACPEventKind = "tool_start"
	ACPEventToolEnd       ACPEventKind = "tool_end"
	ACPEventContextStats  ACPEventKind = "context_stats"
	ACPEventSubagentState ACPEventKind = "subagent_state"
	ACPEventProcessExit   ACPEventKind = "process_exit"
)

// ACPEvent is one typed event emitted by an ACPSession.
type ACPEvent struct {
	Kind              ACPEventKind
	Timestamp         time.Time
	Text              string
	ToolName          string
	SubagentID        string
	SubagentStatus    string
	ContextUsedTokens int
	Err               string
	ExitCode          int
}

// ACPSession is the harness-agnostic session interface driven by RunACP.
// The future internal/agyacp.Client (or a thin adapter over it) satisfies this
// contract without coupling internal/worker to internal/supervisorrun.
type ACPSession interface {
	Start(ctx context.Context) error
	Prompt(ctx context.Context, text string) error
	Steer(ctx context.Context, text string) error
	Abort(ctx context.Context) error
	Close(ctx context.Context) error
	Events() <-chan ACPEvent
	PID() int
	ExitCode() int
}

// Ticker is a minimal clock-driven ticker interface so callers and tests can
// inject deterministic ticks without time.Sleep.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

type realTicker struct {
	t *time.Ticker
}

func (r realTicker) C() <-chan time.Time { return r.t.C }
func (r realTicker) Stop()               { r.t.Stop() }

func defaultNewTicker(d time.Duration) Ticker {
	return realTicker{t: time.NewTicker(d)}
}

// ACPRunOptions configures RunACP.
type ACPRunOptions struct {
	// RunDir is the per-run directory for worker-acp.json, worker-heartbeat.json,
	// worker-stream.jsonl, and steer-*.json. When empty (e.g. --oneshot without
	// a run directory), run-dir state files and steering IPC are disabled.
	RunDir string
	// SpawnToken stamps worker-acp.json and worker-heartbeat.json.
	SpawnToken string
	// Harness names the worker harness (e.g. "agy").
	Harness string
	// Model names the configured model (recorded in worker-acp.json when set).
	Model string
	// InitialPrompt is sent via Prompt immediately after Start succeeds.
	InitialPrompt string
	// Output receives formatted, secret-scrubbed progress lines (typically stdout).
	Output io.Writer
	// Diagnostics receives non-fatal wrapper diagnostics (typically stderr).
	Diagnostics io.Writer
	// Secrets are literal secret values scrubbed in addition to redact.Secrets.
	Secrets []string
	// Clock supplies timestamps; nil defaults to time.Now.
	Clock func() time.Time
	// SteerPollInterval controls steer-*.json polling frequency (default 200ms).
	SteerPollInterval time.Duration
	// HeartbeatInterval controls the throttle window for non-transition
	// worker-heartbeat.json flushes (default 1s).
	HeartbeatInterval time.Duration
	// AbortGrace bounds Abort and Close on cancellation or signal (default 3s).
	AbortGrace time.Duration
	// StreamMaxBytes caps worker-stream.jsonl before single rotation (default 4 MiB).
	StreamMaxBytes int64
	// NewSteerTicker overrides the steer polling ticker (for deterministic tests).
	NewSteerTicker func(time.Duration) Ticker
	// NewHeartbeatTicker overrides the heartbeat flush ticker (for deterministic tests).
	NewHeartbeatTicker func(time.Duration) Ticker
	// Signals is watched alongside ctx.Done() for termination signals (e.g.
	// SIGINT, SIGTERM, SIGHUP).
	Signals <-chan os.Signal
	// Retry configures bounded exponential-backoff retries when using
	// RunACPWithRetry. Nil uses DefaultRetryPolicy().
	Retry *RetryPolicy
}

// RunACP executes the unified ACP worker lifecycle loop:
//  1. Starts sess and writes an atomic 0600 <RunDir>/worker-acp.json marker
//     (always removed on exit).
//  2. Sends InitialPrompt when non-empty.
//  3. Streams formatted, secret-scrubbed progress to Output and bounded rolling
//     <RunDir>/worker-stream.jsonl (0600, rotated once).
//  4. Maintains atomic 0600 <RunDir>/worker-heartbeat.json (throttled ~1 Hz
//     with immediate flush on turn/tool/rate-limit/steer transitions).
//  5. Polls <RunDir>/steer-*.json, claiming via rename, delivering via Steer,
//     recording, and unlinking (safely rejecting oversized/malformed/wrong-mode
//     files).
//  6. Finishes cleanly when ACPEventAgentEnd arrives with no unclaimed steer
//     files remaining; handles ACPEventProcessExit crashes; and runs bounded
//     Abort + Close on ctx cancellation or termination signal.
//
// Exit code conventions match Run: 0 on clean turn completion, 1 on turn error
// or crash without a non-zero exit code, the child's exit code on crash when
// non-zero, exitCouldNotStart (127) if Start or marker creation fails, and
// -int(sig) when stopped by a syscall.Signal.
func RunACP(ctx context.Context, sess ACPSession, opts ACPRunOptions) (int, error) {
	if sess == nil {
		return exitCouldNotStart, errors.New("acp session is nil")
	}

	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	steerPoll := opts.SteerPollInterval
	if steerPoll <= 0 {
		steerPoll = defaultSteerPollInterval
	}
	hbInterval := opts.HeartbeatInterval
	if hbInterval <= 0 {
		hbInterval = defaultHeartbeatInterval
	}
	abortGrace := opts.AbortGrace
	if abortGrace <= 0 {
		abortGrace = defaultAbortGrace
	}
	newSteerTicker := opts.NewSteerTicker
	if newSteerTicker == nil {
		newSteerTicker = defaultNewTicker
	}
	newHBTicker := opts.NewHeartbeatTicker
	if newHBTicker == nil {
		newHBTicker = defaultNewTicker
	}

	scrubber := newSecretScrubber(opts.Secrets)
	out := &progressWriter{w: opts.Output}

	diagf := func(format string, args ...any) {
		if opts.Diagnostics != nil {
			_, _ = fmt.Fprintf(opts.Diagnostics, format+"\n", args...)
		}
	}

	stream, err := openRollingStream(opts.RunDir, opts.StreamMaxBytes)
	if err != nil {
		diagf("worker: could not open stream log: %v", err)
	}
	defer func() {
		if stream != nil {
			_ = stream.Close()
		}
	}()

	startedAt := clock()
	emitACP := func(event, outcome string, auditOutcome audit.Outcome, action, reason, detail string, fields map[string]any, dur float64) {
		telemetry.RecordACPLifecycle(ctx, telemetry.Current().Meter(), telemetry.ACPLifecycleEvent{
			Harness:         opts.Harness,
			Event:           event,
			Outcome:         outcome,
			DurationSeconds: dur,
		})
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryACP,
			Action:   action,
			Outcome:  auditOutcome,
			Harness:  opts.Harness,
			Reason:   reason,
			Detail:   detail,
			Fields:   fields,
		})
	}

	signalsCh := opts.Signals
	// handshake runs op (Start or the initial Prompt) under a context a
	// termination signal cancels, so a wedged handshake cannot outlive
	// SIGTERM/SIGINT: the session is closed with grace (killing its process
	// group) and the signal is returned (0 when op finished first).
	handshake := func(op func(context.Context) error) (syscall.Signal, error) {
		if signalsCh == nil {
			return 0, op(ctx)
		}
		hctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- op(hctx) }()
		for {
			select {
			case err := <-done:
				return 0, err
			case sig, ok := <-signalsCh:
				if !ok {
					signalsCh = nil
					return 0, <-done
				}
				cancel()
				_ = closeWithGrace(sess, abortGrace)
				grace := time.NewTimer(abortGrace)
				defer grace.Stop()
				select {
				case err := <-done:
					if err != nil && !errors.Is(err, context.Canceled) {
						diagf("worker: acp handshake interrupted by %v: %s", sig, scrubber.scrub(err.Error()))
					}
				case <-grace.C:
				}
				return toSyscallSignal(sig), nil
			}
		}
	}
	signalled := func(sig syscall.Signal) (int, error) {
		emitACP("signal", "failed", audit.OutcomeFailed, "acp.exit", "signal", "", map[string]any{"signal": int(sig)}, clock().Sub(startedAt).Seconds())
		return -int(sig), nil
	}

	sig, err := handshake(sess.Start)
	if sig != 0 {
		return signalled(sig)
	}
	if err != nil {
		_ = closeWithGrace(sess, abortGrace)
		emitACP("start", "failed", audit.OutcomeFailed, "acp.start", "spawn_failed", scrubber.scrub(err.Error()), nil, 0)
		return exitCouldNotStart, fmt.Errorf("start acp session: %w", err)
	}
	emitACP("start", "ok", audit.OutcomeOK, "acp.start", "", "", map[string]any{
		"pid":   sess.PID(),
		"model": opts.Model,
	}, 0)

	if opts.RunDir != "" {
		pid := sess.PID()
		if pid <= 0 {
			pid = os.Getpid()
		}
		marker := ACPMarker{
			PID:       pid,
			Spawn:     opts.SpawnToken,
			Harness:   opts.Harness,
			Model:     opts.Model,
			StartedAt: clock().UTC().Format(time.RFC3339Nano),
		}
		if err := WriteACPMarker(opts.RunDir, marker); err != nil {
			_ = closeWithGrace(sess, abortGrace)
			return exitCouldNotStart, fmt.Errorf("write %s: %w", ACPMarkerFileName, err)
		}
		defer RemoveSteerFiles(opts.RunDir)
		defer RemoveACPMarker(opts.RunDir)
	}

	if opts.InitialPrompt != "" {
		sig, err := handshake(func(c context.Context) error { return sess.Prompt(c, opts.InitialPrompt) })
		if sig != 0 {
			return signalled(sig)
		}
		if err != nil {
			_ = closeWithGrace(sess, abortGrace)
			return nonZeroExitCode(sess.ExitCode(), 1), fmt.Errorf("send initial prompt: %w", err)
		}
	}

	var steerTicker, hbTicker Ticker
	var steerCh, hbCh <-chan time.Time
	if opts.RunDir != "" {
		steerTicker = newSteerTicker(steerPoll)
		defer steerTicker.Stop()
		steerCh = steerTicker.C()

		hbTicker = newHBTicker(hbInterval)
		defer hbTicker.Stop()
		hbCh = hbTicker.C()
	}

	hb := ACPHeartbeat{
		Schema: ACPHeartbeatSchema,
		Spawn:  opts.SpawnToken,
	}
	var lastFlushed time.Time
	var hbDirty bool
	var lastTurnErr string
	var steerSinceLastEvent bool

	flushHeartbeat := func(now time.Time, force bool) {
		if opts.RunDir == "" {
			return
		}
		if !force && !lastFlushed.IsZero() && now.Sub(lastFlushed) < hbInterval {
			hbDirty = true
			return
		}
		if err := WriteACPHeartbeat(opts.RunDir, hb); err != nil {
			diagf("worker: could not write heartbeat: %v", err)
			return
		}
		lastFlushed = now
		hbDirty = false
	}

	writeStream := func(rec ACPStreamRecord) {
		if stream == nil {
			return
		}
		if err := stream.WriteRecord(rec); err != nil {
			diagf("worker: could not write stream record: %v", err)
		}
	}

	drainSteers := func() int {
		if opts.RunDir == "" {
			return 0
		}
		delivered := 0
		for pass := 0; pass < maxSteerDrainPasses; pass++ {
			claimed, err := ClaimSteerFiles(opts.RunDir)
			if err != nil {
				diagf("worker: could not scan steer files: %v", err)
				return delivered
			}
			if len(claimed) == 0 {
				return delivered
			}
			for _, c := range claimed {
				now := clock().UTC()
				ts := now.Format(time.RFC3339Nano)
				if c.Err != nil {
					scrubbedErr := scrubber.scrub(c.Err.Error())
					diagf("worker: rejected steer file %s: %s", c.ID, scrubbedErr)
					hb.EventSeq++
					writeStream(ACPStreamRecord{
						Seq:       hb.EventSeq,
						Timestamp: ts,
						Kind:      "steer_rejected",
						SteerID:   c.ID,
						Error:     scrubbedErr,
					})
					emitACP("steer_rejected", "denied", audit.OutcomeDenied, "acp.steer", "steer_rejected", scrubbedErr, map[string]any{"steer_id": c.ID}, 0)
					c.Remove()
					continue
				}
				if err := sess.Steer(ctx, c.Message.Text); err != nil {
					scrubbedErr := scrubber.scrub(err.Error())
					diagf("worker: steer %s delivery failed: %s", c.ID, scrubbedErr)
					hb.EventSeq++
					writeStream(ACPStreamRecord{
						Seq:       hb.EventSeq,
						Timestamp: ts,
						Kind:      "steer_error",
						SteerID:   c.ID,
						SteerKind: c.Message.Kind,
						Error:     scrubbedErr,
					})
					emitACP("steer_error", "failed", audit.OutcomeFailed, "acp.steer", "steer_error", scrubbedErr, map[string]any{"steer_id": c.ID, "steer_kind": c.Message.Kind}, 0)
					c.Remove()
					continue
				}
				delivered++
				scrubbedText := scrubber.scrub(c.Message.Text)
				hb.EventSeq++
				hb.LastEventAt = ts
				hb.LastEventKind = "steer"
				hb.TurnActive = true
				writeStream(ACPStreamRecord{
					Seq:       hb.EventSeq,
					Timestamp: ts,
					Kind:      "steer",
					SteerID:   c.ID,
					SteerKind: c.Message.Kind,
					Text:      scrubbedText,
				})
				emitACP("steer_delivered", "ok", audit.OutcomeOK, "acp.steer", "", "", map[string]any{"steer_id": c.ID, "steer_kind": c.Message.Kind}, 0)
				out.writeLine("[worker] steer (%s): %s", c.Message.Kind, singleLinePreview(scrubbedText, 120))
				flushHeartbeat(now, true)
				c.Remove()
			}
			if !HasPendingSteerFiles(opts.RunDir) {
				return delivered
			}
		}
		return delivered
	}

	stopSession := func(sig syscall.Signal, cause error) (int, error) {
		now := clock().UTC()
		hb.TurnActive = false
		hb.LastEventAt = now.Format(time.RFC3339Nano)
		hb.LastEventKind = "aborted"
		flushHeartbeat(now, true)

		abortCtx, abortCancel := context.WithTimeout(context.Background(), abortGrace)
		_ = sess.Abort(abortCtx)
		abortCancel()

		closeErr := closeWithGrace(sess, abortGrace)
		dur := clock().Sub(startedAt).Seconds()
		if sig != 0 {
			emitACP("signal", "failed", audit.OutcomeFailed, "acp.exit", "signal", "", map[string]any{"signal": int(sig), "event_seq": hb.EventSeq}, dur)
			return -int(sig), closeErr
		}
		detail := ""
		if cause != nil {
			detail = scrubber.scrub(cause.Error())
		}
		emitACP("abort", "failed", audit.OutcomeFailed, "acp.exit", "aborted", detail, map[string]any{"event_seq": hb.EventSeq}, dur)
		if closeErr != nil && cause == nil {
			return 1, closeErr
		}
		return 1, cause
	}

	eventsCh := sess.Events()

	for {
		select {
		case sig, ok := <-signalsCh:
			if !ok {
				signalsCh = nil
				continue
			}
			var sysSig syscall.Signal
			if s, ok := sig.(syscall.Signal); ok {
				sysSig = s
			} else {
				sysSig = syscall.SIGTERM
			}
			return stopSession(sysSig, nil)

		case <-ctx.Done():
			return stopSession(0, ctx.Err())

		case <-steerCh:
			if drainSteers() > 0 {
				steerSinceLastEvent = true
			}

		case <-hbCh:
			if hbDirty {
				flushHeartbeat(clock().UTC(), true)
			}

		case ev, ok := <-eventsCh:
			if !ok {
				now := clock().UTC()
				hb.TurnActive = false
				hb.LastEventAt = now.Format(time.RFC3339Nano)
				hb.LastEventKind = string(ACPEventProcessExit)
				flushHeartbeat(now, true)
				_ = closeWithGrace(sess, abortGrace)
				streamErr := errors.New("acp session event stream closed unexpectedly")
				if hb.EventSeq > 0 {
					streamErr = &classifiedError{
						class:    ErrorClassFatal,
						category: CategoryUnknown,
						err:      streamErr,
					}
				}
				exitCode := nonZeroExitCode(sess.ExitCode(), 1)
				emitACP("crash", "failed", audit.OutcomeFailed, "acp.exit", "crashed", scrubber.scrub(streamErr.Error()), map[string]any{"exit_code": exitCode, "event_seq": hb.EventSeq}, now.Sub(startedAt).Seconds())
				return exitCode, streamErr
			}

			evTime := ev.Timestamp
			if evTime.IsZero() {
				evTime = clock()
			}
			evTime = evTime.UTC()
			ts := evTime.Format(time.RFC3339Nano)

			scrubbedText := scrubber.scrub(ev.Text)
			scrubbedErr := scrubber.scrub(ev.Err)

			hb.EventSeq++
			hb.LastEventAt = ts
			hb.LastEventKind = string(ev.Kind)

			rec := ACPStreamRecord{
				Seq:       hb.EventSeq,
				Timestamp: ts,
				Kind:      string(ev.Kind),
				Text:      scrubbedText,
				Tool:      ev.ToolName,
				Subagent:  ev.SubagentID,
				Status:    ev.SubagentStatus,
				Tokens:    ev.ContextUsedTokens,
				Error:     scrubbedErr,
			}

			immediateFlush := false

			switch ev.Kind {
			case ACPEventAgentStart:
				lastTurnErr = ""
				out.resetDelta()
				hb.TurnActive = true
				if hb.RateLimited {
					hb.RateLimited = false
					hb.RateLimitDetail = ""
				}
				immediateFlush = true
				out.writeLine("[worker] turn started")

			case ACPEventTextDelta:
				if hb.RateLimited {
					hb.RateLimited = false
					hb.RateLimitDetail = ""
					immediateFlush = true
				}
				out.writeDelta(scrubbedText)

			case ACPEventMessageEnd:
				if scrubbedErr != "" {
					lastTurnErr = scrubbedErr
					out.writeLine("[worker] error: %s", scrubbedErr)
					if rl, detail := classifyRateLimit(scrubbedErr); rl {
						if !hb.RateLimited || hb.RateLimitDetail != detail {
							hb.RateLimited = true
							hb.RateLimitDetail = detail
							immediateFlush = true
							emitACP("rate_limited", "denied", audit.OutcomeDenied, "acp.rate_limit", "rate_limit", detail, map[string]any{"event_seq": hb.EventSeq}, 0)
						}
					}
				} else {
					if !out.sawDelta && scrubbedText != "" {
						out.writeLine("%s", scrubbedText)
					}
					if hb.RateLimited {
						hb.RateLimited = false
						hb.RateLimitDetail = ""
						immediateFlush = true
					}
				}
				out.resetDelta()

			case ACPEventToolStart:
				if hb.RateLimited {
					hb.RateLimited = false
					hb.RateLimitDetail = ""
				}
				immediateFlush = true
				out.writeLine("[worker] tool start: %s", ev.ToolName)

			case ACPEventToolEnd:
				immediateFlush = true
				if scrubbedErr != "" {
					out.writeLine("[worker] tool end: %s (error: %s)", ev.ToolName, scrubbedErr)
					if rl, detail := classifyRateLimit(scrubbedErr); rl {
						hb.RateLimited = true
						hb.RateLimitDetail = detail
					}
				} else {
					out.writeLine("[worker] tool end: %s", ev.ToolName)
				}

			case ACPEventContextStats:
				if ev.ContextUsedTokens > 0 {
					hb.ContextUsedTokens = ev.ContextUsedTokens
				}

			case ACPEventSubagentState:
				immediateFlush = true
				out.writeLine("[worker] subagent %s: %s", ev.SubagentID, ev.SubagentStatus)

			case ACPEventProcessExit:
				hb.TurnActive = false
				if rl, detail := classifyRateLimit(scrubbedErr); rl {
					hb.RateLimited = true
					hb.RateLimitDetail = detail
				}
				writeStream(rec)
				out.writeLine("[worker] process exited: %s", scrubbedErr)
				flushHeartbeat(evTime, true)
				_ = closeWithGrace(sess, abortGrace)
				code := ev.ExitCode
				if code == 0 {
					code = sess.ExitCode()
				}
				code = nonZeroExitCode(code, 1)
				if scrubbedErr == "" {
					scrubbedErr = fmt.Sprintf("exit code %d", code)
				}
				emitACP("crash", "failed", audit.OutcomeFailed, "acp.exit", "crashed", scrubbedErr, map[string]any{"exit_code": code, "event_seq": hb.EventSeq}, evTime.Sub(startedAt).Seconds())
				return code, fmt.Errorf("acp process exited: %s", scrubbedErr)

			case ACPEventAgentEnd:
				if scrubbedErr != "" {
					lastTurnErr = scrubbedErr
					if rl, detail := classifyRateLimit(scrubbedErr); rl {
						hb.RateLimited = true
						hb.RateLimitDetail = detail
					}
				}
				writeStream(rec)
				// Check for pending steering messages or a steer delivered since
				// the previous event (whose stale AgentEnd may have already been
				// queued) before closing the session.
				wasSteered := steerSinceLastEvent
				steerSinceLastEvent = false
				if drainSteers() > 0 || wasSteered {
					continue
				}
				hb.TurnActive = false
				out.writeLine("[worker] turn ended")
				flushHeartbeat(evTime, true)
				closeErr := closeWithGrace(sess, abortGrace)
				dur := evTime.Sub(startedAt).Seconds()
				if lastTurnErr != "" {
					emitACP("error", "failed", audit.OutcomeFailed, "acp.exit", "crashed", lastTurnErr, map[string]any{"exit_code": 1, "event_seq": hb.EventSeq}, dur)
					return 1, fmt.Errorf("acp turn ended with error: %s", lastTurnErr)
				}
				if closeErr != nil {
					emitACP("error", "failed", audit.OutcomeFailed, "acp.exit", "crashed", scrubber.scrub(closeErr.Error()), map[string]any{"exit_code": 1, "event_seq": hb.EventSeq}, dur)
					return 1, closeErr
				}
				emitACP("complete", "ok", audit.OutcomeOK, "acp.exit", "completed", "", map[string]any{"exit_code": 0, "event_seq": hb.EventSeq}, dur)
				return 0, nil
			}

			steerSinceLastEvent = false
			writeStream(rec)
			flushHeartbeat(evTime, immediateFlush)
		}
	}
}

func closeWithGrace(sess ACPSession, grace time.Duration) error {
	closeCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return sess.Close(closeCtx)
}

func nonZeroExitCode(code, fallback int) int {
	if code != 0 {
		return code
	}
	return fallback
}

func classifyRateLimit(errText string) (bool, string) {
	if errText == "" {
		return false, ""
	}
	lower := strings.ToLower(errText)
	for _, needle := range []string{
		"429",
		"resource_exhausted",
		"rate limit",
		"rate_limit",
		"too many requests",
		"quota exceeded",
		"quota_exceeded",
	} {
		if strings.Contains(lower, needle) {
			return true, singleLinePreview(errText, 240)
		}
	}
	return false, ""
}

func singleLinePreview(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
