package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunACPLifecycleMarkerOutputAndCleanExit(t *testing.T) {
	runDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC))
	sess := newFakeACPSession(43210)
	steerTick := newFakeTicker()
	hbTick := newFakeTicker()

	var stdout, diag bytes.Buffer
	type runRes struct {
		code int
		err  error
	}
	done := make(chan runRes, 1)
	go func() {
		code, err := RunACP(context.Background(), sess, ACPRunOptions{
			RunDir:             runDir,
			SpawnToken:         "spn-1",
			Harness:            "agy",
			Model:              "gemini-2.5-pro",
			InitialPrompt:      "implement task T3",
			Output:             &stdout,
			Diagnostics:        &diag,
			Secrets:            []string{"SUPER_SECRET_TOKEN_XYZ"},
			Clock:              clk.Now,
			NewSteerTicker:     func(time.Duration) Ticker { return steerTick },
			NewHeartbeatTicker: func(time.Duration) Ticker { return hbTick },
		})
		done <- runRes{code: code, err: err}
	}()

	// Wait until initial prompt is delivered (marker is written before Prompt).
	select {
	case got := <-sess.promptedCh:
		if got != "implement task T3" {
			t.Fatalf("prompt = %q, want %q", got, "implement task T3")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial prompt")
	}

	// Marker must exist with 0600 mode and expected schema while live.
	marker, err := ReadACPMarker(runDir)
	if err != nil {
		t.Fatalf("ReadACPMarker while running: %v", err)
	}
	if marker.Schema != ACPMarkerSchema || marker.PID != 43210 || marker.Spawn != "spn-1" || marker.Harness != "agy" || marker.Model != "gemini-2.5-pro" {
		t.Fatalf("marker = %+v", marker)
	}
	fi, err := os.Stat(ACPMarkerPath(runDir))
	if err != nil {
		t.Fatalf("stat marker: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode = %o, want 0600", fi.Mode().Perm())
	}

	// Drive a complete turn containing both a standard credential and a custom secret.
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
	sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(100 * time.Millisecond), Text: "using Bearer sk-secret1234567890 and SUPER_SECRET_TOKEN_XYZ"}
	sess.events <- ACPEvent{Kind: ACPEventToolStart, Timestamp: clk.Advance(100 * time.Millisecond), ToolName: "run_command"}
	sess.events <- ACPEvent{Kind: ACPEventToolEnd, Timestamp: clk.Advance(100 * time.Millisecond), ToolName: "run_command"}
	sess.events <- ACPEvent{Kind: ACPEventContextStats, Timestamp: clk.Advance(100 * time.Millisecond), ContextUsedTokens: 12345}
	sess.events <- ACPEvent{Kind: ACPEventMessageEnd, Timestamp: clk.Advance(100 * time.Millisecond)}
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(100 * time.Millisecond)}

	res := <-done
	if res.code != 0 || res.err != nil {
		t.Fatalf("RunACP = (%d, %v), want (0, nil)", res.code, res.err)
	}

	// Marker must be removed on exit.
	if _, err := os.Stat(ACPMarkerPath(runDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker-acp.json still exists after exit: %v", err)
	}

	// Stdout must contain progress and zero secrets.
	outStr := stdout.String()
	if strings.Contains(outStr, "sk-secret1234567890") || strings.Contains(outStr, "SUPER_SECRET_TOKEN_XYZ") {
		t.Fatalf("stdout leaked secret: %q", outStr)
	}
	if !strings.Contains(outStr, "[worker] tool start: run_command") || !strings.Contains(outStr, "[worker] turn ended") {
		t.Fatalf("stdout missing expected progress lines: %q", outStr)
	}

	// Stream log must be 0600, valid NDJSON, and scrubbed.
	streamInfo, err := os.Stat(ACPStreamPath(runDir))
	if err != nil {
		t.Fatalf("stat stream log: %v", err)
	}
	if streamInfo.Mode().Perm() != 0o600 {
		t.Fatalf("stream log mode = %o, want 0600", streamInfo.Mode().Perm())
	}
	streamBytes, err := os.ReadFile(ACPStreamPath(runDir))
	if err != nil {
		t.Fatalf("read stream log: %v", err)
	}
	if strings.Contains(string(streamBytes), "sk-secret1234567890") || strings.Contains(string(streamBytes), "SUPER_SECRET_TOKEN_XYZ") {
		t.Fatalf("worker-stream.jsonl leaked secret: %s", streamBytes)
	}
	lines := strings.Split(strings.TrimSpace(string(streamBytes)), "\n")
	if len(lines) != 7 {
		t.Fatalf("stream log has %d lines, want 7", len(lines))
	}
	var firstRec ACPStreamRecord
	if err := json.Unmarshal([]byte(lines[0]), &firstRec); err != nil {
		t.Fatalf("decode stream record: %v", err)
	}
	if firstRec.Kind != string(ACPEventAgentStart) || firstRec.Seq != 1 {
		t.Fatalf("first stream record = %+v", firstRec)
	}

	// Heartbeat must be 0600 and reflect final state.
	hbInfo, err := os.Stat(ACPHeartbeatPath(runDir))
	if err != nil {
		t.Fatalf("stat heartbeat: %v", err)
	}
	if hbInfo.Mode().Perm() != 0o600 {
		t.Fatalf("heartbeat mode = %o, want 0600", hbInfo.Mode().Perm())
	}
	hb, err := ReadACPHeartbeat(runDir)
	if err != nil {
		t.Fatalf("ReadACPHeartbeat: %v", err)
	}
	if hb.Schema != ACPHeartbeatSchema || hb.Spawn != "spn-1" || hb.TurnActive || hb.ContextUsedTokens != 12345 || hb.EventSeq != 7 || hb.StateDigest == "" {
		t.Fatalf("final heartbeat = %+v", hb)
	}
}

func TestRunACPSteeringDeliveryAndTurnContinuation(t *testing.T) {
	runDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	sess := newFakeACPSession(1001)
	steerTick := newFakeTicker()
	hbTick := newFakeTicker()

	var stdout, diag bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code, _ := RunACP(context.Background(), sess, ACPRunOptions{
			RunDir:             runDir,
			SpawnToken:         "spn-steer",
			Harness:            "agy",
			InitialPrompt:      "start",
			Output:             &stdout,
			Diagnostics:        &diag,
			Clock:              clk.Now,
			NewSteerTicker:     func(time.Duration) Ticker { return steerTick },
			NewHeartbeatTicker: func(time.Duration) Ticker { return hbTick },
		})
		done <- code
	}()

	<-sess.promptedCh
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}

	// Drop a wrong-mode file alongside a valid steer file; only the valid one is delivered.
	badFile := filepath.Join(runDir, "steer-0000-badmode.json")
	if err := os.WriteFile(badFile, []byte(`{"schema":"lotan.worker.steer/v1","id":"0000-badmode","kind":"brief","text":"nope"}`), 0o644); err != nil { //nolint:gosec // intentional bad-mode fixture
		t.Fatal(err)
	}
	if err := os.Chmod(badFile, 0o644); err != nil { //nolint:gosec // intentional bad-mode fixture regardless of umask
		t.Fatal(err)
	}
	if _, err := WriteSteerFileAt(runDir, "brief", "first steer", clk.Advance(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	steerTick.Tick(clk.Advance(200 * time.Millisecond))

	select {
	case got := <-sess.steeredCh:
		if got != "first steer" {
			t.Fatalf("steered = %q, want %q", got, "first steer")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first steer delivery")
	}

	// Queue a second steer before emitting agent_end; RunACP must deliver it and stay alive.
	if _, err := WriteSteerFileAt(runDir, "handoff", "second steer before end", clk.Advance(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Second)}

	select {
	case got := <-sess.steeredCh:
		if got != "second steer before end" {
			t.Fatalf("second steer = %q, want %q", got, "second steer before end")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second steer on agent_end")
	}

	// Now end the continued turn with no pending steer files.
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Second)}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunACP exit")
	}

	if got := sess.Steers(); len(got) != 2 || got[0] != "first steer" || got[1] != "second steer before end" {
		t.Fatalf("steers = %v", got)
	}
	if HasPendingSteerFiles(runDir) {
		t.Fatal("pending steer files remain after exit")
	}
	if !strings.Contains(diag.String(), "rejected steer file 0000-badmode") {
		t.Fatalf("diagnostics missing bad-mode rejection: %q", diag.String())
	}
}

func TestRunACPSteerTickBeforeQueuedAgentEndDoesNotDropSteer(t *testing.T) {
	runDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC))
	sess := newFakeACPSession(1002)
	steerTick := newFakeTicker()
	hbTick := newFakeTicker()

	// Simulate the race where the previous turn's AgentEnd is already queued in
	// Events() when the steer ticker fires and delivers a steer (which unlinks
	// the steer file and starts a follow-up turn).
	sess.onSteer = func(_ string) {
		sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Millisecond)}
	}

	var stdout bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code, _ := RunACP(context.Background(), sess, ACPRunOptions{
			RunDir:             runDir,
			SpawnToken:         "spn-steer-race",
			Harness:            "agy",
			InitialPrompt:      "start",
			Output:             &stdout,
			Clock:              clk.Now,
			NewSteerTicker:     func(time.Duration) Ticker { return steerTick },
			NewHeartbeatTicker: func(time.Duration) Ticker { return hbTick },
		})
		done <- code
	}()

	<-sess.promptedCh
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
	waitHeartbeat(t, runDir, func(hb ACPHeartbeat) bool { return hb.EventSeq == 1 && hb.TurnActive })

	if _, err := WriteSteerFileAt(runDir, "brief", "do follow-up", clk.Advance(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	steerTick.Tick(clk.Advance(200 * time.Millisecond))

	select {
	case got := <-sess.steeredCh:
		if got != "do follow-up" {
			t.Fatalf("steered = %q, want %q", got, "do follow-up")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for steer delivery")
	}

	// Wait until the stale agent_end has been processed (3 stream records:
	// agent_start, steer, agent_end). RunACP must stay alive for the follow-up turn.
	waitStreamLines(t, runDir, 3)

	// Drive the follow-up turn triggered by the steer.
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
	sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(100 * time.Millisecond), Text: "follow-up completed"}
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(100 * time.Millisecond)}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunACP exit after follow-up turn")
	}

	if !strings.Contains(stdout.String(), "follow-up completed") {
		t.Fatalf("stdout missing follow-up turn output (session closed prematurely on stale agent_end): %q", stdout.String())
	}
}

func TestRunACPHeartbeatThrottlingAndImmediateTransitions(t *testing.T) {
	runDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC))
	sess := newFakeACPSession(2002)
	steerTick := newFakeTicker()
	hbTick := newFakeTicker()

	done := make(chan int, 1)
	go func() {
		code, _ := RunACP(context.Background(), sess, ACPRunOptions{
			RunDir:             runDir,
			SpawnToken:         "spn-hb",
			Harness:            "agy",
			HeartbeatInterval:  time.Second,
			Clock:              clk.Now,
			NewSteerTicker:     func(time.Duration) Ticker { return steerTick },
			NewHeartbeatTicker: func(time.Duration) Ticker { return hbTick },
		})
		done <- code
	}()

	<-sess.startedCh

	// Turn start flushes immediately.
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Now()}
	hb1 := waitHeartbeat(t, runDir, func(hb ACPHeartbeat) bool { return hb.EventSeq == 1 && hb.TurnActive })

	// Text deltas within 1s are throttled until hbTick fires.
	sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(100 * time.Millisecond), Text: "hello"}
	sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(100 * time.Millisecond), Text: " world"}
	waitStreamLines(t, runDir, 3)

	// Confirm the two deltas within 1s were throttled and did not flush yet.
	if hbMid, err := ReadACPHeartbeat(runDir); err != nil || hbMid.EventSeq != 1 {
		t.Fatalf("throttled heartbeat = (%+v, %v), want EventSeq=1 before tick", hbMid, err)
	}

	// Advance clock and fire hbTick to flush dirty throttled state.
	hbTick.Tick(clk.Advance(time.Second))
	hb2 := waitHeartbeat(t, runDir, func(hb ACPHeartbeat) bool { return hb.EventSeq == 3 })
	if hb2.StateDigest == hb1.StateDigest {
		t.Fatalf("state digest did not advance: %q", hb2.StateDigest)
	}

	// Rate-limit transition flushes immediately even within <1s.
	sess.events <- ACPEvent{Kind: ACPEventMessageEnd, Timestamp: clk.Advance(50 * time.Millisecond), Err: "HTTP 429 RESOURCE_EXHAUSTED"}
	hb3 := waitHeartbeat(t, runDir, func(hb ACPHeartbeat) bool { return hb.RateLimited })
	if !strings.Contains(hb3.RateLimitDetail, "429") {
		t.Fatalf("rate_limit_detail = %q, want 429 detail", hb3.RateLimitDetail)
	}

	// Tool start flushes immediately and clears rate_limited.
	sess.events <- ACPEvent{Kind: ACPEventToolStart, Timestamp: clk.Advance(50 * time.Millisecond), ToolName: "read_file"}
	hb4 := waitHeartbeat(t, runDir, func(hb ACPHeartbeat) bool { return hb.EventSeq == 5 && !hb.RateLimited })
	if hb4.LastEventKind != string(ACPEventToolStart) {
		t.Fatalf("last_event_kind = %q, want tool_start", hb4.LastEventKind)
	}

	// Clean turn end.
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(50 * time.Millisecond)}
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(50 * time.Millisecond)}
	if code := <-done; code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
}

func TestRunACPStreamRotation(t *testing.T) {
	runDir := t.TempDir()
	clk := newFakeClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	sess := newFakeACPSession(3003)

	done := make(chan int, 1)
	go func() {
		code, _ := RunACP(context.Background(), sess, ACPRunOptions{
			RunDir:             runDir,
			SpawnToken:         "spn-rot",
			Harness:            "agy",
			StreamMaxBytes:     180,
			Clock:              clk.Now,
			NewSteerTicker:     func(time.Duration) Ticker { return newFakeTicker() },
			NewHeartbeatTicker: func(time.Duration) Ticker { return newFakeTicker() },
		})
		done <- code
	}()

	<-sess.startedCh
	sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
	for i := 0; i < 6; i++ {
		sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(time.Second), Text: strings.Repeat("x", 60)}
	}
	sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Second)}

	if code := <-done; code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	rotatedPath := filepath.Join(runDir, ACPStreamRotatedFileName)
	rotInfo, err := os.Stat(rotatedPath)
	if err != nil {
		t.Fatalf("rotated stream file missing: %v", err)
	}
	if rotInfo.Mode().Perm() != 0o600 {
		t.Fatalf("rotated stream mode = %o, want 0600", rotInfo.Mode().Perm())
	}
	curInfo, err := os.Stat(ACPStreamPath(runDir))
	if err != nil {
		t.Fatalf("active stream file missing: %v", err)
	}
	if curInfo.Size() > 180 {
		t.Fatalf("active stream size = %d, exceeds cap 180", curInfo.Size())
	}
}

func TestRunACPProcessExitSignalAndCancel(t *testing.T) {
	t.Run("process_exit", func(t *testing.T) {
		runDir := t.TempDir()
		sess := newFakeACPSession(4001)
		sess.exitCode = 42

		done := make(chan struct {
			code int
			err  error
		}, 1)
		go func() {
			code, err := RunACP(context.Background(), sess, ACPRunOptions{
				RunDir:             runDir,
				SpawnToken:         "spn-crash",
				Harness:            "agy",
				NewSteerTicker:     func(time.Duration) Ticker { return newFakeTicker() },
				NewHeartbeatTicker: func(time.Duration) Ticker { return newFakeTicker() },
			})
			done <- struct {
				code int
				err  error
			}{code, err}
		}()

		<-sess.startedCh
		sess.events <- ACPEvent{Kind: ACPEventProcessExit, ExitCode: 42, Err: "killed by OOM"}
		res := <-done
		if res.code != 42 || res.err == nil {
			t.Fatalf("RunACP = (%d, %v), want (42, non-nil)", res.code, res.err)
		}
		if _, err := os.Stat(ACPMarkerPath(runDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("marker survived crash: %v", err)
		}
	})

	t.Run("signal_abort_and_close", func(t *testing.T) {
		runDir := t.TempDir()
		sess := newFakeACPSession(4002)
		sigCh := make(chan os.Signal, 1)

		done := make(chan struct {
			code int
			err  error
		}, 1)
		go func() {
			code, err := RunACP(context.Background(), sess, ACPRunOptions{
				RunDir:             runDir,
				SpawnToken:         "spn-sig",
				Harness:            "agy",
				Signals:            sigCh,
				AbortGrace:         time.Second,
				NewSteerTicker:     func(time.Duration) Ticker { return newFakeTicker() },
				NewHeartbeatTicker: func(time.Duration) Ticker { return newFakeTicker() },
			})
			done <- struct {
				code int
				err  error
			}{code, err}
		}()

		<-sess.startedCh
		sigCh <- syscall.SIGTERM
		res := <-done
		if res.code != -int(syscall.SIGTERM) {
			t.Fatalf("exit code = %d, want %d", res.code, -int(syscall.SIGTERM))
		}
		if _, err := os.Stat(ACPMarkerPath(runDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("marker survived signal: %v", err)
		}
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.abortCount != 1 || sess.closeCount != 1 || !sess.abortCtxLive || !sess.closeCtxLive {
			t.Fatalf("abort/close state = abort:%d(%v) close:%d(%v)", sess.abortCount, sess.abortCtxLive, sess.closeCount, sess.closeCtxLive)
		}
	})

	// A wedged handshake still yields to SIGTERM: Start's context is
	// cancelled, the session is closed and the signal is the exit.
	t.Run("signal_during_wedged_start", func(t *testing.T) {
		sess := newFakeACPSession(4004)
		sess.startBlock = true
		sigCh := make(chan os.Signal, 1)
		done := make(chan int, 1)
		go func() {
			code, _ := RunACP(context.Background(), sess, ACPRunOptions{
				RunDir: t.TempDir(), Harness: "agy", Signals: sigCh, AbortGrace: time.Second,
			})
			done <- code
		}()

		<-sess.startedCh
		sigCh <- syscall.SIGTERM
		if code := <-done; code != -int(syscall.SIGTERM) {
			t.Fatalf("exit code = %d, want %d", code, -int(syscall.SIGTERM))
		}
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.closeCount != 1 {
			t.Fatalf("close count = %d, want 1", sess.closeCount)
		}
	})

	t.Run("context_cancel_uses_bounded_grace", func(t *testing.T) {
		runDir := t.TempDir()
		sess := newFakeACPSession(4003)
		sess.abortBlock = true
		ctx, cancel := context.WithCancel(context.Background())

		done := make(chan struct {
			code int
			err  error
		}, 1)
		go func() {
			code, err := RunACP(ctx, sess, ACPRunOptions{
				RunDir:             runDir,
				SpawnToken:         "spn-cancel",
				Harness:            "agy",
				AbortGrace:         50 * time.Millisecond,
				NewSteerTicker:     func(time.Duration) Ticker { return newFakeTicker() },
				NewHeartbeatTicker: func(time.Duration) Ticker { return newFakeTicker() },
			})
			done <- struct {
				code int
				err  error
			}{code, err}
		}()

		<-sess.startedCh
		cancel()
		select {
		case res := <-done:
			if res.code == 0 || !errors.Is(res.err, context.Canceled) {
				t.Fatalf("RunACP = (%d, %v), want (non-zero, context.Canceled)", res.code, res.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RunACP did not return within bounded abort grace")
		}
		if _, err := os.Stat(ACPMarkerPath(runDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("marker survived cancel: %v", err)
		}
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if sess.abortCount != 1 || sess.closeCount != 1 || !sess.abortCtxLive || !sess.closeCtxLive {
			t.Fatalf("abort/close should receive live grace ctx: abort:%d(%v) close:%d(%v)", sess.abortCount, sess.abortCtxLive, sess.closeCount, sess.closeCtxLive)
		}
	})
}

func waitHeartbeat(t *testing.T, runDir string, pred func(ACPHeartbeat) bool) ACPHeartbeat {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if hb, err := ReadACPHeartbeat(runDir); err == nil && pred(hb) {
			return hb
		}
		select {
		case <-deadline:
			hb, err := ReadACPHeartbeat(runDir)
			t.Fatalf("timed out waiting for heartbeat condition (last=%+v, err=%v)", hb, err)
		case <-tick.C:
		}
	}
}

func waitStreamLines(t *testing.T, runDir string, want int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if data, err := os.ReadFile(ACPStreamPath(runDir)); err == nil {
			trimmed := strings.TrimSpace(string(data))
			if trimmed != "" && len(strings.Split(trimmed, "\n")) >= want {
				return
			}
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %d stream lines", want)
		case <-tick.C:
		}
	}
}
