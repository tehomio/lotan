package agyacp

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"testing"
)

const (
	fakeACPModeEnv = "FAKE_AGYACP_MODE"
	fakeACPLogEnv  = "FAKE_AGYACP_LOG"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeACPModeEnv) == "1" {
		os.Exit(fakeACP())
	}
	os.Exit(m.Run())
}

// fakeACP speaks ACP JSON-RPC 2.0 on stdin/stdout for Client-only tests.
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

	replies := make(chan json.RawMessage, 1)
	var turns sync.WaitGroup

	runTurn := func(id json.RawMessage, text string) {
		defer turns.Done()
		if text == "hi" {
			emit(map[string]any{"id": "unk-1", "method": "vendor/unsupported", "params": map[string]any{}})
			<-replies
		}
		emit(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn"}})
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
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			result := func(r any) { emit(map[string]any{"id": msg.ID, "result": r}) }
			switch msg.Method {
			case "":
				replies <- msg.ID
			case "initialize":
				result(map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}})
			case "session/new":
				result(map[string]any{"sessionId": "sess-1"})
			case "session/prompt":
				text := ""
				if len(msg.Params.Prompt) > 0 {
					text = msg.Params.Prompt[0].Text
				}
				turns.Add(1)
				go runTurn(msg.ID, text)
			}
		}
		if err != nil {
			turns.Wait()
			return 0
		}
	}
}
