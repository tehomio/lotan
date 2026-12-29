package subagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// MCPToolName is the single tool exposed by `lotan subagent mcp`.
	MCPToolName = "lotan_run_subagent"

	mcpProtocolVersion = "2024-11-05"
	mcpServerName      = "lotan-subagent"

	jsonrpcParseError     = -32700
	jsonrpcInvalidRequest = -32600
	jsonrpcMethodNotFound = -32601
	jsonrpcInvalidParams  = -32602
)

type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// ServeMCP runs the stdio JSON-RPC 2.0 MCP server exposing `lotan_run_subagent`.
// It reads newline-delimited JSON-RPC 2.0 requests from in, delegates tool calls
// to Run using baseReq as defaults, and writes compact JSON-RPC 2.0 responses to out.
func ServeMCP(ctx context.Context, in io.Reader, out io.Writer, baseReq Request, serverVersion string) error {
	if serverVersion == "" {
		serverVersion = "dev"
	}
	reader := bufio.NewReader(in)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if writeErr := handleMCPLine(ctx, bytes.TrimSpace(line), out, baseReq, serverVersion); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func handleMCPLine(ctx context.Context, line []byte, out io.Writer, baseReq Request, serverVersion string) error {
	var req jsonrpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &jsonrpcError{Code: jsonrpcParseError, Message: "parse error"},
		})
	}
	// Notifications carry no id and expect no response.
	if len(bytes.TrimSpace(req.ID)) == 0 {
		return nil
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonrpcError{Code: jsonrpcInvalidRequest, Message: "invalid JSON-RPC 2.0 request"},
		})
	}

	switch req.Method {
	case "initialize":
		proto := mcpProtocolVersion
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &p) == nil && p.ProtocolVersion != "" {
			proto = p.ProtocolVersion
		}
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    mcpServerName,
					"version": serverVersion,
				},
			},
		})

	case "ping":
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})

	case "tools/list":
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": []map[string]any{mcpToolDefinition()},
			},
		})

	case "tools/call":
		return handleMCPToolCall(ctx, req, out, baseReq)

	default:
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonrpcError{Code: jsonrpcMethodNotFound, Message: fmt.Sprintf("method not found: %s", req.Method)},
		})
	}
}

func mcpToolDefinition() map[string]any {
	return map[string]any{
		"name":        MCPToolName,
		"description": "Run a Lotan persona subagent with 4-layer tier resolution, read-only role enforcement, and cross-family Claude failover.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"persona": map[string]any{
					"type":        "string",
					"description": "Persona name (for example senior-engineer or review-senior-engineer).",
				},
				"prompt": map[string]any{
					"type":        "string",
					"description": "Prompt text for the subagent.",
				},
				"cwd": map[string]any{
					"type":        "string",
					"description": "Optional working directory for the subagent.",
				},
				"family": map[string]any{
					"type":        "string",
					"enum":        []string{FamilyAuto, FamilyGemini, FamilyClaude},
					"description": "Optional model family override (auto, gemini, or claude).",
				},
				"no_cross_family": map[string]any{
					"type":        "boolean",
					"description": "Disable automatic cross-family routing for review personas.",
				},
				"timeout_seconds": map[string]any{
					"type":        "number",
					"description": "Optional timeout in seconds.",
				},
			},
			"required":             []string{"persona", "prompt"},
			"additionalProperties": false,
		},
	}
}

func handleMCPToolCall(ctx context.Context, req jsonrpcRequest, out io.Writer, baseReq Request) error {
	var params struct {
		Name      string `json:"name"`
		Arguments struct {
			Persona        string  `json:"persona"`
			Prompt         string  `json:"prompt"`
			Cwd            string  `json:"cwd"`
			Family         string  `json:"family"`
			NoCrossFamily  bool    `json:"no_cross_family"`
			TimeoutSeconds float64 `json:"timeout_seconds"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonrpcError{Code: jsonrpcInvalidParams, Message: "invalid tools/call params"},
		})
	}
	if params.Name != MCPToolName {
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &jsonrpcError{Code: jsonrpcInvalidParams, Message: fmt.Sprintf("unknown tool: %s", params.Name)},
		})
	}

	callReq := baseReq
	callReq.Persona = params.Arguments.Persona
	callReq.Prompt = params.Arguments.Prompt
	if params.Arguments.Cwd != "" {
		callReq.Cwd = params.Arguments.Cwd
	}
	if params.Arguments.Family != "" {
		callReq.Family = params.Arguments.Family
	}
	callReq.NoCrossFamily = params.Arguments.NoCrossFamily
	if params.Arguments.TimeoutSeconds > 0 {
		callReq.Timeout = time.Duration(params.Arguments.TimeoutSeconds * float64(time.Second))
	}

	res, err := Run(ctx, callReq)
	if err != nil {
		return writeMCPResponse(out, jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			},
		})
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return writeMCPResponse(out, jsonrpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(encoded)}},
			"isError": res.ExitCode != 0,
		},
	})
}

func writeMCPResponse(out io.Writer, resp jsonrpcResponse) error {
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = out.Write(raw)
	return err
}
