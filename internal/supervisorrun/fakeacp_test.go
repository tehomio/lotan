package supervisorrun

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// The test binary doubles as a scripted fake `agy acp` when fakeACPModeEnv is
// set: TestMain runs fakeACP instead of the tests.
const (
	fakeACPModeEnv   = "FAKE_ACP_MODE"
	fakeACPLogEnv    = "FAKE_ACP_LOG"     // every received message is appended here
	fakeACPEnvOutEnv = "FAKE_ACP_ENV_OUT" // the child's environment is written here
	fakeACPLeakEnv   = "FAKE_ACP_LEAK"    // the prompt "crash" writes this to stderr
	fakeACPGateEnv   = "FAKE_ACP_GATE"    // a FIFO; each line read releases one "wait" turn
	fakeACPFailEnv   = "FAKE_ACP_FAIL"    // "initialize" or "set_model": fail it, then hang
)

// fakeACP speaks ACP JSON-RPC 2.0 on stdin/stdout. Prompts:
//   - "hi": a permission request (the turn continues once it is answered),
//     two text chunks, an invoke_subagent call that completes, a read_file
//     call that fails, a usage_update, then end_turn;
//   - "wait": one text chunk, then end_turn once a gate line arrives or
//     cancelled on session/cancel;
//   - "crash": writes $FAKE_ACP_LEAK to stderr and exits 3;
//   - anything else: the chunk "echo:<text>", then end_turn.
func fakeACP() int {
	if path := os.Getenv(fakeACPEnvOutEnv); path != "" {
		if err := os.WriteFile(path, []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
			return 2
		}
	}
	var log *os.File
	if path := os.Getenv(fakeACPLogEnv); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 2
		}
		defer func() { _ = f.Close() }()
		log = f
	}
	var outMu sync.Mutex
	out := bufio.NewWriter(os.Stdout)
	emit := func(msg map[string]any) {
		msg["jsonrpc"] = "2.0"
		b, _ := json.Marshal(msg)
		outMu.Lock()
		defer outMu.Unlock()
		_, _ = out.Write(append(b, '\n'))
		_ = out.Flush()
	}
	update := func(sid string, u map[string]any) {
		emit(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": sid, "update": u}})
	}
	chunk := func(sid, text string) {
		update(sid, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
	}

	gate := make(chan struct{})
	if path := os.Getenv(fakeACPGateEnv); path != "" {
		go func() {
			f, err := os.Open(path) // blocks until the test opens the writer
			if err != nil {
				return
			}
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				gate <- struct{}{}
			}
		}()
	}
	cancel := make(chan struct{}, 1)
	replies := make(chan json.RawMessage, 1) // client responses to our requests
	turns := sync.WaitGroup{}
	fail := os.Getenv(fakeACPFailEnv)
	sessions := 0

	runTurn := func(id json.RawMessage, sid, text string) {
		defer turns.Done()
		reason := "end_turn"
		switch text {
		case "hi":
			emit(map[string]any{"id": "perm-1", "method": "session/request_permission", "params": map[string]any{
				"sessionId": sid, "toolCall": map[string]any{"toolCallId": "call-0"},
				"options": []any{map[string]any{"optionId": "allow", "name": "Allow", "kind": "allow_once"}},
			}})
			<-replies
			chunk(sid, "Hel")
			chunk(sid, "lo")
			update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-1", "title": "invoke_subagent", "kind": "other", "status": "pending"})
			update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-1", "status": "in_progress"})
			update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-1", "status": "completed"})
			update(sid, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-2", "title": "Read go.mod", "kind": "read",
				"_meta": map[string]any{"antigravity": map[string]any{"toolName": "read_file"}}})
			update(sid, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-2", "status": "failed",
				"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "no such file"}}}})
			update(sid, map[string]any{"sessionUpdate": "usage_update", "used": 1234, "size": 200000})
		case "wait":
			chunk(sid, "waiting")
			select {
			case <-gate:
			case <-cancel:
				reason = "cancelled"
			}
		default:
			chunk(sid, "echo:"+text)
		}
		emit(map[string]any{"id": id, "result": map[string]any{"stopReason": reason}})
	}

	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			if log != nil {
				_, _ = log.Write(line)
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					SessionID string `json:"sessionId"`
					ModelID   string `json:"modelId"`
					Prompt    []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			result := func(r any) { emit(map[string]any{"id": msg.ID, "result": r}) }
			failed := func() {
				emit(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32603, "message": "scripted failure"}})
			}
			switch msg.Method {
			case "":
				replies <- msg.ID
			case "initialize":
				if fail == "initialize" {
					failed()
					break
				}
				result(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}})
			case "session/new":
				sessions++
				result(map[string]any{"sessionId": fmt.Sprintf("sess-%d", sessions)})
			case "session/set_model":
				if fail == "set_model" {
					failed()
					break
				}
				result(map[string]any{})
			case "session/close":
				result(map[string]any{})
			case "session/cancel":
				select {
				case cancel <- struct{}{}:
				default:
				}
			case "session/prompt":
				text := ""
				if len(msg.Params.Prompt) > 0 {
					text = msg.Params.Prompt[0].Text
				}
				if text == "crash" {
					fmt.Fprintf(os.Stderr, "fatal: vault said %s\n", os.Getenv(fakeACPLeakEnv))
					return 3
				}
				turns.Add(1)
				go runTurn(msg.ID, msg.Params.SessionID, text)
			}
		}
		if err != nil {
			if fail != "" {
				// A wedged child that ignores EOF: only a kill stops it.
				<-time.After(time.Hour)
			}
			turns.Wait()
			return 0
		}
	}
}
