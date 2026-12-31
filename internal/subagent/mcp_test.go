package subagent

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover
func TestServeMCPHandshakeListAndToolCall(t *testing.T) {
	_, homeDir, lotanHome, loadOpts := setupBrokerFixture(t)
	now := time.Date(2026, 12, 29, 4, 0, 0, 0, time.UTC)
	runner := &fakeRunner{
		results: []CommandResult{{ReturnCode: 0, Stdout: `{"output":"review complete"}`}},
	}
	baseReq := Request{
		LoadOptions: loadOpts,
		HomeDir:     homeDir,
		LotanHome:   lotanHome,
		Runner:      runner,
		Now:         func() time.Time { return now },
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"lotan_run_subagent","arguments":{"persona":"review-senior-engineer","prompt":"Check diff","timeout_seconds":30}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"lotan_run_subagent","arguments":{"persona":"no-such-persona","prompt":"Check diff"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"other_tool","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"unknown/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeMCP(context.Background(), strings.NewReader(input), &out, baseReq, "1.2.3"); err != nil {
		t.Fatalf("ServeMCP error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d response lines, want 6 (notification must not emit):\n%s", len(lines), out.String())
	}

	// 1. initialize
	var initResp struct {
		ID     int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	if initResp.ID != 1 || initResp.Result.ServerInfo.Name != mcpServerName || initResp.Result.ServerInfo.Version != "1.2.3" {
		t.Fatalf("initialize resp = %+v", initResp)
	}

	// 2. tools/list
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 1 || listResp.Result.Tools[0].Name != MCPToolName {
		t.Fatalf("tools/list = %+v", listResp)
	}

	// 3. tools/call success
	var callResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &callResp); err != nil {
		t.Fatalf("decode tools/call: %v", err)
	}
	if callResp.Result.IsError || len(callResp.Result.Content) != 1 {
		t.Fatalf("tools/call resp = %+v", callResp)
	}
	var runRes Result
	if err := json.Unmarshal([]byte(callResp.Result.Content[0].Text), &runRes); err != nil {
		t.Fatalf("decode embedded run result: %v", err)
	}
	if runRes.Schema != SchemaRunV1 || runRes.Backend != BackendAgy3P || !runRes.CrossFamily || runRes.Output != "review complete" {
		t.Fatalf("embedded run result = %+v", runRes)
	}
	if gotTimeout := runner.Calls()[0].Timeout; gotTimeout != 30*time.Second {
		t.Fatalf("timeout = %s, want 30s", gotTimeout)
	}

	// 4. tools/call unknown persona -> isError: true
	var badPersonaResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[3]), &badPersonaResp); err != nil || !badPersonaResp.Result.IsError {
		t.Fatalf("unknown persona resp = %s, want isError:true", lines[3])
	}

	// 5. unknown tool -> -32602
	var badToolResp struct {
		Error *jsonrpcError `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[4]), &badToolResp); err != nil || badToolResp.Error == nil || badToolResp.Error.Code != jsonrpcInvalidParams {
		t.Fatalf("unknown tool resp = %s, want -32602", lines[4])
	}

	// 6. unknown method -> -32601
	var badMethodResp struct {
		Error *jsonrpcError `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[5]), &badMethodResp); err != nil || badMethodResp.Error == nil || badMethodResp.Error.Code != jsonrpcMethodNotFound {
		t.Fatalf("unknown method resp = %s, want -32601", lines[5])
	}
}
