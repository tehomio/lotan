package agyacp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newFakeClient(t *testing.T, opts ...func(*Config)) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "messages.jsonl")
	cfg := Config{
		Argv:         []string{os.Args[0], "-test.run=^$"},
		Dir:          dir,
		Env:          append(os.Environ(), fakeACPModeEnv+"=1", fakeACPLogEnv+"="+logPath),
		ProcessGroup: true,
	}
	for _, o := range opts {
		o(&cfg)
	}
	c := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Close(ctx)
	})
	return c, logPath
}

func nextEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed unexpectedly")
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ACP event")
		return Event{}
	}
}

func turnEvents(t *testing.T, ch <-chan Event) []Event {
	t.Helper()
	var evs []Event
	for {
		ev := nextEvent(t, ch)
		evs = append(evs, ev)
		if ev.Kind == EventAgentEnd {
			return evs
		}
	}
}

func eventKinds(evs []Event) []EventKind {
	var out []EventKind
	for _, ev := range evs {
		out = append(out, ev.Kind)
	}
	return out
}

func loggedMessages(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open log %s: %v", logPath, err)
	}
	defer func() { _ = f.Close() }()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("decode log line: %v", err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan log: %v", err)
	}
	return out
}

func methodParams(t *testing.T, logPath, method string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range loggedMessages(t, logPath) {
		if m["method"] == method {
			p, _ := m["params"].(map[string]any)
			out = append(out, p)
		}
	}
	return out
}

func promptTexts(t *testing.T, logPath string) []string {
	t.Helper()
	var out []string
	for _, p := range methodParams(t, logPath, "session/prompt") {
		blocks, _ := p["prompt"].([]any)
		if len(blocks) > 0 {
			b, _ := blocks[0].(map[string]any)
			out = append(out, b["text"].(string))
		}
	}
	return out
}

func TestClientSessionLifecycleAndEvents(t *testing.T) {
	mcp := []any{
		map[string]any{"name": "subagent", "command": "lotan", "args": []any{"subagent", "mcp"}, "env": []any{}},
	}
	c, logPath := newFakeClient(t, func(cfg *Config) {
		cfg.Model = "gemini-test"
		cfg.SystemPromptAppend = "Read skill instructions"
		cfg.MCPServers = mcp
		cfg.ClientName = "lotan-worker"
		cfg.ClientVersion = "2"
	})
	ctx := testCtx(t)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if c.PID() <= 0 {
		t.Fatalf("PID() = %d, want > 0 while running", c.PID())
	}

	if err := c.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	evs := turnEvents(t, c.Events())
	want := []EventKind{
		EventAgentStart, EventTextDelta, EventTextDelta,
		EventToolStart, EventSubagentState, EventToolEnd, EventSubagentState,
		EventToolStart, EventToolEnd, EventContextStats, EventMessageEnd, EventAgentEnd,
	}
	if got := eventKinds(evs); !slices.Equal(got, want) {
		t.Fatalf("event kinds = %v, want %v", got, want)
	}
	if evs[1].Text+evs[2].Text != "Hello" || evs[10].Text != "Hello" || evs[10].Err != "" {
		t.Errorf("streamed %q%q, message_end %+v; want Hello", evs[1].Text, evs[2].Text, evs[10])
	}
	if evs[3].ToolName != "invoke_subagent" || evs[4].SubagentID != "call-1" || evs[4].SubagentStatus != "running" {
		t.Errorf("subagent start = %+v / %+v", evs[3], evs[4])
	}
	if evs[6].SubagentID != "call-1" || evs[6].SubagentStatus != "completed" || evs[5].Err != "" {
		t.Errorf("subagent end = %+v / %+v", evs[5], evs[6])
	}
	if evs[7].ToolName != "read_file" || evs[8].ToolName != "read_file" || evs[8].Err != "no such file" {
		t.Errorf("failed tool = %+v / %+v", evs[7], evs[8])
	}
	if evs[9].ContextUsedTokens != 1234 {
		t.Errorf("ContextUsedTokens = %d, want 1234", evs[9].ContextUsedTokens)
	}
	if c.ActiveTurn() {
		t.Error("ActiveTurn() = true after turn ended")
	}

	if err := c.NewSession(ctx, "boot"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if bootEvs := turnEvents(t, c.Events()); bootEvs[len(bootEvs)-2].Kind != EventMessageEnd || bootEvs[len(bootEvs)-2].Text != "echo:boot" {
		t.Errorf("bootstrap turn = %+v", bootEvs)
	}

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c.PID() != 0 {
		t.Errorf("PID() = %d after Close, want 0", c.PID())
	}
	if _, ok := <-c.Events(); ok {
		t.Error("events channel still open after Close")
	}

	var methods []string
	for _, m := range loggedMessages(t, logPath) {
		if s, ok := m["method"].(string); ok {
			methods = append(methods, s)
			continue
		}
		switch m["id"] {
		case "perm-1":
			res, _ := m["result"].(map[string]any)
			outcome, _ := res["outcome"].(map[string]any)
			if outcome["outcome"] != "cancelled" {
				t.Errorf("permission answer = %v, want cancelled", m)
			}
		case "unk-1":
			errObj, _ := m["error"].(map[string]any)
			if code, _ := errObj["code"].(float64); int(code) != acpMethodNotFound {
				t.Errorf("unknown request answer = %v, want code %d", m, acpMethodNotFound)
			}
		default:
			t.Errorf("unexpected client response: %v", m)
		}
		methods = append(methods, "<response>")
	}
	wantMethods := []string{
		"initialize", "session/new", "session/set_model", "session/prompt", "<response>", "<response>",
		"session/close", "session/new", "session/set_model", "session/prompt",
	}
	if !slices.Equal(methods, wantMethods) {
		t.Errorf("messages = %v, want %v", methods, wantMethods)
	}

	inits := methodParams(t, logPath, "initialize")
	clientInfo, _ := inits[0]["clientInfo"].(map[string]any)
	if clientInfo["name"] != "lotan-worker" || clientInfo["version"] != "2" {
		t.Errorf("initialize clientInfo = %v, want lotan-worker/2", clientInfo)
	}
	news := methodParams(t, logPath, "session/new")
	meta, _ := news[0]["_meta"].(map[string]any)
	ag, _ := meta["antigravity"].(map[string]any)
	sp, _ := ag["systemPrompt"].(map[string]any)
	if news[0]["cwd"] != c.cfg.Dir || sp["append"] != c.cfg.SystemPromptAppend {
		t.Errorf("session/new params = %v", news[0])
	}
	if !reflect.DeepEqual(news[0]["mcpServers"], mcp) {
		t.Errorf("session/new mcpServers = %#v, want %#v", news[0]["mcpServers"], mcp)
	}
}

func TestClientSteerQueuesAndAbortCancels(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	c, logPath := newFakeClient(t, func(cfg *Config) {
		cfg.Env = append(cfg.Env, fakeACPGateEnv+"="+gate)
	})
	ctx := testCtx(t)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitTurnStarted := func() {
		t.Helper()
		if err := c.Prompt(ctx, "wait"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		for _, want := range []EventKind{EventAgentStart, EventTextDelta} {
			if ev := nextEvent(t, c.Events()); ev.Kind != want {
				t.Fatalf("event = %+v, want %s", ev, want)
			}
		}
	}

	// Abort cancels the turn and drops queued steering prompts.
	waitTurnStarted()
	if err := c.Steer(ctx, "dropped"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if err := c.Abort(ctx); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if c.ActiveTurn() {
		t.Error("ActiveTurn() = true after Abort returned")
	}
	if got := eventKinds(turnEvents(t, c.Events())); !slices.Equal(got, []EventKind{EventMessageEnd, EventAgentEnd}) {
		t.Errorf("aborted turn ended with %v", got)
	}

	// Steer queues follow-up delivered in one continuous turn once the first completes.
	waitTurnStarted()
	if err := c.Steer(ctx, "follow"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	w, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err := w.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	evs := turnEvents(t, c.Events())
	if got := eventKinds(evs); !slices.Equal(got, []EventKind{EventMessageEnd, EventTextDelta, EventMessageEnd, EventAgentEnd}) {
		t.Fatalf("follow-up events = %v", got)
	}
	if evs[0].Text != "waiting" || evs[2].Text != "echo:follow" {
		t.Errorf("messages = %q, %q", evs[0].Text, evs[2].Text)
	}

	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := promptTexts(t, logPath); !slices.Equal(got, []string{"wait", "wait", "follow"}) {
		t.Errorf("prompts sent = %v, want [wait wait follow]", got)
	}
	if cancels := methodParams(t, logPath, "session/cancel"); len(cancels) != 1 || cancels[0]["sessionId"] != "sess-1" {
		t.Errorf("session/cancel = %v, want one for sess-1", cancels)
	}
}

func TestClientProcessExitScrubsStderrAndAllowsRestart(t *testing.T) {
	const secret = "super-secret-token-value-12345"
	c, _ := newFakeClient(t, func(cfg *Config) {
		cfg.StderrSecrets = []string{secret}
		cfg.Env = append(cfg.Env, fakeACPLeakEnv+"="+secret)
	})
	ctx := testCtx(t)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Start = %v, want ErrAlreadyRunning", err)
	}

	if err := c.Prompt(ctx, "crash"); err != nil && !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Prompt to crashing child = %v", err)
	}
	var ev Event
	for ev.Kind != EventProcessExit {
		ev = nextEvent(t, c.Events())
		if ev.Kind == EventMessageEnd || ev.Kind == EventAgentEnd {
			t.Fatalf("crashed turn reported %+v, want only process_exit", ev)
		}
	}
	if ev.ExitCode != 3 || c.ExitCode() != 3 {
		t.Errorf("ExitCode event=%d client=%d, want 3", ev.ExitCode, c.ExitCode())
	}
	if !strings.Contains(ev.Err, "exit status 3") {
		t.Errorf("process_exit Err = %q, want exit status 3", ev.Err)
	}
	if !strings.Contains(ev.Err, "[REDACTED]") || strings.Contains(ev.Err, secret) || strings.Contains(c.Stderr(), secret) {
		t.Errorf("stderr/exit report leaked secret: err=%q stderr=%q", ev.Err, c.Stderr())
	}
	if c.PID() != 0 || c.ActiveTurn() {
		t.Errorf("after exit: PID=%d ActiveTurn=%v, want 0/false", c.PID(), c.ActiveTurn())
	}
	if err := c.Prompt(ctx, "x"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Prompt after exit = %v, want ErrNotRunning", err)
	}

	if err := c.Start(ctx); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	if err := c.Prompt(ctx, "again"); err != nil {
		t.Fatalf("Prompt after restart: %v", err)
	}
	if evs := turnEvents(t, c.Events()); evs[0].Kind != EventAgentStart {
		t.Errorf("restarted turn = %v", eventKinds(evs))
	}
}

func TestClientStartFailureKillsProcessGroup(t *testing.T) {
	for _, step := range []string{"initialize", "set_model"} {
		t.Run(step, func(t *testing.T) {
			c, _ := newFakeClient(t, func(cfg *Config) {
				cfg.Model = "gemini-test"
				cfg.Env = append(cfg.Env, fakeACPFailEnv+"="+step)
			})
			ctx := testCtx(t)
			failed := make(chan error, 1)
			go func() { failed <- c.Start(ctx) }()
			select {
			case err := <-failed:
				if err == nil || !strings.Contains(err.Error(), "scripted failure") {
					t.Fatalf("Start = %v, want handshake failure", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Start did not stop wedged child")
			}
			if c.PID() != 0 {
				t.Errorf("PID() = %d after failed Start, want 0", c.PID())
			}
		})
	}
}

func TestStderrRingBoundsAndRedacts(t *testing.T) {
	const literal = "my-literal-secret-99999"
	r := NewStderrRing(64, []string{literal})
	_, _ = r.Write([]byte("prefix-line-that-will-be-dropped-because-it-exceeds-ring-size\n"))
	_, _ = r.Write([]byte("kept line with " + literal + "\n"))
	got := r.Tail(64)
	if strings.Contains(got, literal) {
		t.Errorf("Tail leaked literal secret: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Errorf("Tail = %q, want [REDACTED]", got)
	}
	if strings.Contains(got, "prefix-line") {
		t.Errorf("Tail did not drop truncated leading line: %q", got)
	}
}

func TestClientCleanExitReportsZeroWhenWaitDelayExpires(t *testing.T) {
	holdFIFO := filepath.Join(t.TempDir(), "hold.fifo")
	if err := syscall.Mkfifo(holdFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(holdFIFO, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_, _ = f.WriteString("done\n")
			_ = f.Close()
		}
	})

	c, _ := newFakeClient(t, func(cfg *Config) {
		cfg.WaitDelay = 50 * time.Millisecond
		cfg.Env = append(cfg.Env, fakeACPHoldStdoutEnv+"="+holdFIFO)
	})
	ctx := testCtx(t)
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := c.ExitCode(); got != 0 {
		t.Fatalf("ExitCode() = %d after clean exit with WaitDelay exceeded, want 0", got)
	}
}
