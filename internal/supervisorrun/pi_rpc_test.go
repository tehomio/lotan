package supervisorrun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// The test binary doubles as a scripted fake `pi --mode rpc` when
// fakePiModeEnv is set: TestMain runs fakePi instead of the tests.
const (
	fakePiModeEnv   = "FAKE_PI_MODE"
	fakePiLogEnv    = "FAKE_PI_LOG"
	fakePiEnvOutEnv = "FAKE_PI_ENV_OUT"
	fakePiLeakEnv   = "FAKE_PI_LEAK"
	fakeVaultValue  = "s3cr3t-vault-value"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakePiModeEnv) == "1" {
		os.Exit(fakePi())
	}
	if os.Getenv(fakeACPModeEnv) == "1" {
		os.Exit(fakeACP())
	}
	os.Exit(m.Run())
}

// fakePi speaks Pi's RPC protocol on stdin/stdout. A prompt runs one scripted
// turn; the prompt "crash" exits 3 after writing $FAKE_PI_LEAK to stderr; the
// steer "reject" fails. Every received record is appended to $FAKE_PI_LOG.
func fakePi() int {
	if path := os.Getenv(fakePiEnvOutEnv); path != "" {
		if err := os.WriteFile(path, []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
			return 2
		}
	}
	var log *os.File
	if path := os.Getenv(fakePiLogEnv); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 2
		}
		defer func() { _ = f.Close() }()
		log = f
	}
	out := bufio.NewWriter(os.Stdout)
	emit := func(rec map[string]any) {
		b, _ := json.Marshal(rec)
		_, _ = out.Write(append(b, '\n'))
		_ = out.Flush()
	}
	respond := func(id, command string, ok bool, data any) {
		rec := map[string]any{"type": "response", "command": command, "success": ok}
		if id != "" {
			rec["id"] = id
		}
		if ok && data != nil {
			rec["data"] = data
		}
		if !ok {
			rec["error"] = fmt.Sprint(data)
		}
		emit(rec)
	}
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			if log != nil {
				_, _ = log.Write(line)
			}
			var cmd struct {
				ID      string `json:"id"`
				Type    string `json:"type"`
				Message string `json:"message"`
			}
			if json.Unmarshal(line, &cmd) != nil {
				respond("", "parse", false, "bad json")
				continue
			}
			switch cmd.Type {
			case "prompt":
				if cmd.Message == "crash" {
					fmt.Fprintf(os.Stderr, "fatal: vault said %s\n", os.Getenv(fakePiLeakEnv))
					return 3
				}
				respond(cmd.ID, "prompt", true, map[string]string{"disposition": "started"})
				emit(map[string]any{"type": "agent_start"})
				emit(map[string]any{"type": "extension_ui_request", "id": "ui-1", "method": "confirm", "title": "ok?"})
				emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "contentIndex": 0, "delta": "Hel"}})
				emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "contentIndex": 0, "delta": "lo"}})
				emit(map[string]any{"type": "tool_execution_start", "toolCallId": "call-1", "toolName": "subagent", "args": map[string]any{}})
				emit(map[string]any{"type": "tool_execution_end", "toolCallId": "call-1", "toolName": "subagent", "isError": false, "result": map[string]any{"content": []any{}}})
				emit(map[string]any{"type": "message_end", "message": map[string]any{
					"role": "assistant", "stopReason": "stop",
					"content": []any{map[string]any{"type": "text", "text": "Hello"}},
					"usage":   map[string]any{"input": 1000, "output": 234, "totalTokens": 1234},
				}})
				emit(map[string]any{"type": "agent_end", "messages": []any{}, "willRetry": false})
				emit(map[string]any{"type": "agent_settled", "aborted": false})
			case "steer":
				if cmd.Message == "reject" {
					respond(cmd.ID, "steer", false, "steer rejected")
				} else {
					respond(cmd.ID, "steer", true, map[string]string{"disposition": "queued"})
				}
			case "abort":
				respond(cmd.ID, "abort", true, nil)
			case "new_session":
				respond(cmd.ID, "new_session", true, map[string]bool{"cancelled": false})
			case "get_state":
				respond(cmd.ID, "get_state", true, map[string]any{"isStreaming": false, "sessionId": "sess-1", "messageCount": 2})
			}
		}
		if err != nil {
			return 0
		}
	}
}

func fakePiDriver(t *testing.T, opts ...func(*PiRPCConfig)) (*PiRPCDriver, []string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "commands.jsonl")
	env := append(os.Environ(), fakePiModeEnv+"=1", fakePiLogEnv+"="+logPath)
	cfg := PiRPCConfig{
		Command:          []string{os.Args[0], "-test.run=^$"},
		StateFile:        filepath.Join(dir, "runtime-state.json"),
		TrimHighTokens:   70000,
		TrimTargetTokens: 48000,
	}
	for _, o := range opts {
		o(&cfg)
	}
	d := NewPiRPCDriver(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	return d, env, logPath
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func nextEvent(t *testing.T, ch <-chan DriverEvent) DriverEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("events channel closed")
		}
		return ev
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for a driver event")
	}
	return DriverEvent{}
}

// turnEvents collects events up to and including EventAgentEnd.
func turnEvents(t *testing.T, ch <-chan DriverEvent) []DriverEvent {
	t.Helper()
	var evs []DriverEvent
	for {
		ev := nextEvent(t, ch)
		evs = append(evs, ev)
		if ev.Kind == EventAgentEnd {
			return evs
		}
	}
}

func loggedCommands(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cmds []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("command %q is not one JSON record: %v", line, err)
		}
		cmds = append(cmds, m)
	}
	return cmds
}

func TestPiRPCDriverSettlesResponsesWhileEventsGoUnread(t *testing.T) {
	d, env, _ := fakePiDriver(t, func(c *PiRPCConfig) { c.EventBuffer = 1 })
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := d.Prompt(ctx, "hello"); err != nil { // a turn of events follows the response
		t.Fatal(err)
	}
	// Nothing reads Events(); a response behind the unread turn must still land.
	if _, err := d.GetState(ctx); err != nil {
		t.Fatalf("GetState behind an unread event backlog: %v", err)
	}
	if evs := turnEvents(t, d.Events()); len(evs) < 5 {
		t.Errorf("got %d events, want the whole queued turn in order", len(evs))
	}
}

func TestPiRPCDriverRunsCommandsAndEmitsEvents(t *testing.T) {
	d, env, logPath := fakePiDriver(t)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}

	if err := d.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	evs := turnEvents(t, d.Events())
	var kinds []DriverEventKind
	var text string
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind)
		if ev.Kind == EventTextDelta {
			text += ev.Text
		}
	}
	want := []DriverEventKind{
		EventAgentStart, EventTextDelta, EventTextDelta, EventToolStart, EventSubagentState,
		EventToolEnd, EventSubagentState, EventMessageEnd, EventContextStats, EventAgentEnd,
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	if text != "Hello" || evs[7].Text != "Hello" {
		t.Errorf("streamed %q, message_end %q; want Hello", text, evs[7].Text)
	}
	if sa := evs[4].SubagentInfo; sa == nil || sa.ID != "call-1" || sa.Status != "running" || evs[6].SubagentInfo.Status != "completed" {
		t.Errorf("subagent events = %+v / %+v", evs[4].SubagentInfo, evs[6].SubagentInfo)
	}
	if c := evs[8].Context; c == nil || c.EstimatedTokens != 1234 || c.TrimHighTokens != 70000 || c.TrimTargetTokens != 48000 {
		t.Errorf("context stats = %+v", evs[8].Context)
	}
	if d.ActiveTurn() {
		t.Error("ActiveTurn after agent_settled")
	}

	if err := d.Steer(ctx, "go left"); err != nil {
		t.Errorf("Steer: %v", err)
	}
	if err := d.Steer(ctx, "reject"); err == nil || !strings.Contains(err.Error(), "steer rejected") {
		t.Errorf("rejected Steer error = %v", err)
	}
	if err := d.Abort(ctx); err != nil {
		t.Errorf("Abort: %v", err)
	}
	if err := d.NewSession(ctx, "bootstrap"); err != nil {
		t.Errorf("NewSession: %v", err)
	}
	turnEvents(t, d.Events())
	st, err := d.GetState(ctx)
	if err != nil || st.SessionID != "sess-1" || st.MessageCount != 2 {
		t.Errorf("GetState = %+v, %v", st, err)
	}
	if err := d.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := <-d.Events(); ok {
		t.Error("events channel still open after Close")
	}

	var got []string
	ids := map[any]bool{}
	for _, c := range loggedCommands(t, logPath) {
		got = append(got, fmt.Sprint(c["type"]))
		switch c["type"] {
		case "extension_ui_response":
			if c["id"] != "ui-1" || c["cancelled"] != true {
				t.Errorf("dialog answer = %v, want cancelled ui-1", c)
			}
		case "prompt":
			if c["streamingBehavior"] != "followUp" {
				t.Errorf("prompt without followUp streamingBehavior: %v", c)
			}
			fallthrough
		default:
			if c["id"] == nil || ids[c["id"]] {
				t.Errorf("command id missing or reused: %v", c)
			}
			ids[c["id"]] = true
		}
	}
	got = slices.DeleteFunc(got, func(s string) bool { return s == "extension_ui_response" })
	if wantCmds := []string{"prompt", "steer", "steer", "abort", "new_session", "prompt", "get_state"}; !slices.Equal(got, wantCmds) {
		t.Errorf("commands = %v, want %v", got, wantCmds)
	}
}

func TestPiRPCDriverEnvInjectsRuntimeVarsWithoutCredentials(t *testing.T) {
	d, env, _ := fakePiDriver(t)
	envOut := filepath.Join(t.TempDir(), "env")
	env = append(env,
		fakePiEnvOutEnv+"="+envOut,
		"VAULT_TOKEN="+fakeVaultValue,
		"LOTAN_HUB_TOKEN=hub-bearer-value",
		"LOTAN_HUB_ADMIN_TOKEN_FILE=/home/x/.lotan/admin.token",
		"LOTAN_SERVER_TOKEN_FILE=/home/x/.lotan/server.token",
		config.SupervisorTokenFileEnv+"=/home/x/.lotan/sup.token",
		EnvSupervisorRuntime+"=0",
		"VAULT_ADDR=https://vault.example",
		"KEEP_ME=1",
	)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetState(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	child := strings.Split(string(raw), "\n")
	for _, want := range []string{
		EnvSupervisorRuntime + "=1",
		EnvSupervisorStateFile + "=" + d.cfg.StateFile,
		EnvSupervisorTrimHigh + "=70000",
		EnvSupervisorTrimTarget + "=48000",
		config.SupervisorTokenFileEnv + "=/home/x/.lotan/sup.token",
		"VAULT_ADDR=https://vault.example",
		"KEEP_ME=1",
	} {
		if !slices.Contains(child, want) {
			t.Errorf("child env lacks %s", want)
		}
	}
	for _, kv := range child {
		name, _, _ := strings.Cut(kv, "=")
		if name == "VAULT_TOKEN" || name == "LOTAN_HUB_TOKEN" || name == "LOTAN_HUB_ADMIN_TOKEN_FILE" || name == "LOTAN_SERVER_TOKEN_FILE" || kv == EnvSupervisorRuntime+"=0" {
			t.Errorf("child env leaks %s", kv)
		}
	}
}

func TestPiRPCDriverSurfacesExitAndRestarts(t *testing.T) {
	d, env, _ := fakePiDriver(t)
	// The fake echoes the stripped Vault token to stderr, standing in for a
	// harness that learned it elsewhere: the exit report must redact it.
	env = append(env, "VAULT_TOKEN="+fakeVaultValue, fakePiLeakEnv+"="+fakeVaultValue)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx, env); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Start = %v, want ErrAlreadyRunning", err)
	}

	if err := d.Prompt(ctx, "crash"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Prompt to a crashing harness = %v, want ErrNotRunning", err)
	}
	ev := nextEvent(t, d.Events())
	if ev.Kind != EventProcessExit || !strings.Contains(ev.Err, "exit status 3") {
		t.Fatalf("event = %+v, want process_exit with exit status 3", ev)
	}
	if !strings.Contains(ev.Err, "[REDACTED]") || strings.Contains(ev.Err, fakeVaultValue) || strings.Contains(d.Stderr(), fakeVaultValue) {
		t.Errorf("exit report does not redact the credential: %q", ev.Err)
	}
	if err := d.Abort(ctx); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Abort after exit = %v, want ErrNotRunning", err)
	}

	if err := d.Start(ctx, env); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if _, err := d.GetState(ctx); err != nil {
		t.Fatalf("GetState after restart: %v", err)
	}
}
