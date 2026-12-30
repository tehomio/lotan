package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"syscall"
)

const (
	fakeWorkerACPModeEnv       = "FAKE_WORKER_ACP_MODE"
	fakeWorkerACPReadyEnv      = "FAKE_WORKER_ACP_READY"
	fakeWorkerACPGateEnv       = "FAKE_WORKER_ACP_GATE"
	fakeWorkerACPSessionNewEnv = "FAKE_WORKER_ACP_SESSION_NEW_OUT"
)

// runAsFakeWorkerACPChild serves a minimal ACP JSON-RPC 2.0 child when
// FAKE_WORKER_ACP_MODE is set. Modes:
//   - "sigkill-429": completes handshake, writes a 429 rate-limit error to
//     stderr on session/prompt, then SIGKILLs itself.
//   - "exit-127": completes handshake, writes a fatal error to stderr on
//     session/prompt, then exits with code 127.
//   - "gate": completes handshake, notifies FAKE_WORKER_ACP_READY with its pid
//     on session/prompt, waits for FAKE_WORKER_ACP_GATE, then ends the turn.
//   - "complete": completes handshake and immediately ends the turn on
//     session/prompt.
//   - "handshake-exit": exits during initialize without answering, producing a
//     real handshake-time agyacp.ErrNotRunning.
//   - "handshake-auth-fail": writes a 401 Unauthorized error to stderr and
//     exits during initialize.
//   - "post-progress-exit": completes handshake, emits a text delta during
//     session/prompt (advancing event_seq > 0), then exits 1.
//
// When FAKE_WORKER_ACP_SESSION_NEW_OUT is set, the raw JSON params of
// session/new are written to that file before replying.
func runAsFakeWorkerACPChild() (int, bool) {
	mode := os.Getenv(fakeWorkerACPModeEnv)
	if mode == "" {
		return 0, false
	}
	out := bufio.NewWriter(os.Stdout)
	emit := func(msg map[string]any) {
		msg["jsonrpc"] = "2.0"
		b, _ := json.Marshal(msg)
		_, _ = out.Write(append(b, '\n'))
		_ = out.Flush()
	}

	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line, &msg) == nil {
				switch msg.Method {
				case "initialize":
					switch mode {
					case "handshake-exit":
						return 0, true
					case "handshake-auth-fail":
						_, _ = fmt.Fprintln(os.Stderr, "HTTP 401 Unauthorized: invalid_api_key")
						return 1, true
					}
					emit(map[string]any{"id": msg.ID, "result": map[string]any{
						"protocolVersion":   1,
						"agentCapabilities": map[string]any{},
					}})
				case "session/new":
					if dest := os.Getenv(fakeWorkerACPSessionNewEnv); dest != "" {
						_ = os.WriteFile(dest, msg.Params, 0o600)
					}
					emit(map[string]any{"id": msg.ID, "result": map[string]any{"sessionId": "sess-1"}})
				case "session/set_model":
					emit(map[string]any{"id": msg.ID, "result": map[string]any{}})
				case "session/prompt":
					switch mode {
					case "sigkill-429":
						_, _ = fmt.Fprintln(os.Stderr, "error: 429 Too Many Requests: rate limit exceeded")
						_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
						return 137, true
					case "exit-127":
						_, _ = fmt.Fprintln(os.Stderr, "fatal: something broke")
						return 127, true
					case "complete":
						emit(map[string]any{"id": msg.ID, "result": map[string]any{"stopReason": "end_turn"}})
					case "post-progress-exit":
						emit(map[string]any{
							"method": "session/update",
							"params": map[string]any{
								"sessionId": "sess-1",
								"update": map[string]any{
									"sessionUpdate": "agent_message_chunk",
									"content": map[string]any{
										"type": "text",
										"text": "partial progress",
									},
								},
							},
						})
						return 1, true
					case "gate":
						if ready := os.Getenv(fakeWorkerACPReadyEnv); ready != "" {
							if f, oerr := os.OpenFile(ready, os.O_WRONLY, 0); oerr == nil {
								_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
								_ = f.Close()
							}
						}
						if gate := os.Getenv(fakeWorkerACPGateEnv); gate != "" {
							if f, oerr := os.Open(gate); oerr == nil {
								_, _ = bufio.NewReader(f).ReadString('\n')
								_ = f.Close()
							}
						}
						emit(map[string]any{"id": msg.ID, "result": map[string]any{"stopReason": "end_turn"}})
					}
				}
			}
		}
		if err != nil {
			return 0, true
		}
	}
}
