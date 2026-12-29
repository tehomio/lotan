package agyacp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

const (
	fakeACPModeEnv       = "FAKE_AGYACP_MODE"
	fakeACPLogEnv        = "FAKE_AGYACP_LOG"
	fakeACPLeakEnv       = "FAKE_AGYACP_LEAK"
	fakeACPGateEnv       = "FAKE_AGYACP_GATE"
	fakeACPFailEnv       = "FAKE_AGYACP_FAIL"
	fakeACPHoldStdoutEnv = "FAKE_AGYACP_HOLD_STDOUT"
)

func TestMain(m *testing.M) {
	switch os.Getenv(fakeACPModeEnv) {
	case "1":
		os.Exit(fakeACP())
	case "hold-stdout":
		if path := os.Getenv(fakeACPHoldStdoutEnv); path != "" {
			if f, err := os.Open(path); err == nil {
				_, _ = bufio.NewReader(f).ReadString('\n')
				_ = f.Close()
			}
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeACP speaks ACP JSON-RPC 2.0 on stdin/stdout for Client tests.
func fakeACP() int {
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
	replies := make(chan json.RawMessage, 2)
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
			emit(map[string]any{"id": "unk-1", "method": "vendor/unsupported", "params": map[string]any{}})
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
					fmt.Fprintf(os.Stderr, "fatal: leaked %s\n", os.Getenv(fakeACPLeakEnv))
					return 3
				}
				turns.Add(1)
				go runTurn(msg.ID, msg.Params.SessionID, text)
			}
		}
		if err != nil {
			if fail != "" {
				<-time.After(time.Hour)
			}
			turns.Wait()
			if hold := os.Getenv(fakeACPHoldStdoutEnv); hold != "" {
				// Spawn a grandchild inheriting stdout/stderr so the child exits
				// cleanly (0) while the pipes remain open past WaitDelay.
				gc := exec.Command(os.Args[0], "-test.run=^$")
				gc.Env = append(os.Environ(), fakeACPModeEnv+"=hold-stdout", fakeACPHoldStdoutEnv+"="+hold)
				gc.Stdout = os.Stdout
				gc.Stderr = os.Stderr
				_ = gc.Start()
			}
			return 0
		}
	}
}
