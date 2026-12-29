package extplugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

const (
	mcpProtocolVersion = "2024-11-05"
	// maxMCPStdoutBytes bounds total bytes read from a single stdio MCP
	// invocation (initialize + tools/call envelope + up to 64 KiB tool text).
	maxMCPStdoutBytes = 2 * watcher.MaxEvidenceBytes
)

// MCPServerConfig configures a runner-local stdio MCP server launched directly
// via exec.CommandContext (zero shell, scrubbed env + explicit env_allow).
type MCPServerConfig struct {
	Command  string
	Args     []string
	EnvAllow []string
	Timeout  time.Duration
}

type validatedMCPServer struct {
	command  string
	args     []string
	envAllow map[string]struct{}
	timeout  time.Duration
}

// StdioMCPCaller implements MCPCaller by spawning a configured stdio MCP server
// per tool call and speaking JSON-RPC 2.0 (`initialize` ->
// `notifications/initialized` -> `tools/call`) with bounded output and timeouts.
type StdioMCPCaller struct {
	servers map[string]validatedMCPServer
}

var _ MCPCaller = (*StdioMCPCaller)(nil)

// NewStdioMCPCaller validates all configured stdio MCP servers fail-closed.
func NewStdioMCPCaller(servers map[string]MCPServerConfig) (*StdioMCPCaller, error) {
	out := make(map[string]validatedMCPServer, len(servers))
	for rawName, cfg := range servers {
		name := strings.TrimSpace(rawName)
		if name == "" {
			return nil, errors.New("extplugin/mcp: server name must not be empty")
		}
		cmdPath := strings.TrimSpace(cfg.Command)
		if cmdPath == "" {
			return nil, fmt.Errorf("extplugin/mcp: server %q: command is required", name)
		}
		if !filepath.IsAbs(cmdPath) {
			return nil, fmt.Errorf("extplugin/mcp: server %q: command %q must be an absolute path", name, cmdPath)
		}
		if watcher.ContainsShellMetachars(cmdPath) {
			return nil, fmt.Errorf("extplugin/mcp: server %q: command %q contains disallowed characters", name, cmdPath)
		}
		allow := make(map[string]struct{}, len(cfg.EnvAllow))
		for _, k := range cfg.EnvAllow {
			k = strings.TrimSpace(k)
			if k != "" {
				allow[k] = struct{}{}
			}
		}
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultExecTimeout
		}
		out[name] = validatedMCPServer{
			command:  cmdPath,
			args:     append([]string(nil), cfg.Args...),
			envAllow: allow,
			timeout:  timeout,
		}
	}
	return &StdioMCPCaller{servers: out}, nil
}

// HasServer reports whether server is configured on this caller.
func (c *StdioMCPCaller) HasServer(server string) bool {
	if c == nil {
		return false
	}
	_, ok := c.servers[strings.TrimSpace(server)]
	return ok
}

type mcpRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int   `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpToolCallResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError"`
}

// CallTool implements MCPCaller.
func (c *StdioMCPCaller) CallTool(ctx context.Context, server, tool string, args map[string]any) (string, error) {
	srv, ok := c.servers[strings.TrimSpace(server)]
	if !ok {
		return "", fmt.Errorf("extplugin/mcp: unknown server %q", server)
	}

	childEnv, strippedSecrets := buildScrubbedEnv(os.Environ(), srv.envAllow)
	runCtx, cancel := context.WithTimeout(ctx, srv.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, srv.command, srv.args...)
	cmd.Env = childEnv
	cmd.WaitDelay = execWaitDelay

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", fmt.Errorf("extplugin/mcp: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("extplugin/mcp: stdout pipe: %w", err)
	}
	stderr := &cappedBuffer{max: maxExecStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("extplugin/mcp: start %q: %s", server, watcher.ScrubError(err, strippedSecrets...))
	}

	// Ensure the child process is always reaped.
	waitOnce := false
	cleanup := func() error {
		_ = stdin.Close()
		if !waitOnce {
			waitOnce = true
			return cmd.Wait()
		}
		return nil
	}
	defer func() {
		cancel()
		_ = cleanup()
	}()

	limited := &io.LimitedReader{R: stdout, N: maxMCPStdoutBytes + 1}
	reader := bufio.NewReader(limited)

	// 1. initialize
	initID := 1
	if err := writeMCPRPC(stdin, mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      &initID,
		Method:  "initialize",
		Params: map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "lotan-watcher",
				"version": "1",
			},
		},
	}); err != nil {
		return "", c.wrapCallErr(ctx, runCtx, srv.timeout, "initialize write", err, stderr, strippedSecrets)
	}
	if _, err := readMCPRPCResponse(reader, limited, initID); err != nil {
		return "", c.wrapCallErr(ctx, runCtx, srv.timeout, "initialize", err, stderr, strippedSecrets)
	}

	// 2. notifications/initialized
	if err := writeMCPRPC(stdin, mcpRPCRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}); err != nil {
		return "", c.wrapCallErr(ctx, runCtx, srv.timeout, "notifications/initialized", err, stderr, strippedSecrets)
	}

	// 3. tools/call
	if args == nil {
		args = map[string]any{}
	}
	callID := 2
	if err := writeMCPRPC(stdin, mcpRPCRequest{
		JSONRPC: "2.0",
		ID:      &callID,
		Method:  "tools/call",
		Params: map[string]any{
			"name":      tool,
			"arguments": args,
		},
	}); err != nil {
		return "", c.wrapCallErr(ctx, runCtx, srv.timeout, "tools/call write", err, stderr, strippedSecrets)
	}
	callResp, err := readMCPRPCResponse(reader, limited, callID)
	if err != nil {
		return "", c.wrapCallErr(ctx, runCtx, srv.timeout, "tools/call", err, stderr, strippedSecrets)
	}

	// Close stdin to signal EOF and reap child cleanly.
	_ = cleanup()

	var toolRes mcpToolCallResult
	if err := json.Unmarshal(callResp.Result, &toolRes); err != nil {
		return "", fmt.Errorf("extplugin/mcp: decode tools/call result: %w", err)
	}

	var sb strings.Builder
	for _, item := range toolRes.Content {
		if item.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(item.Text)
			if sb.Len() > watcher.MaxEvidenceBytes {
				return "", fmt.Errorf("extplugin/mcp: tool output exceeded %d bytes", watcher.MaxEvidenceBytes)
			}
		}
	}
	out := sb.String()
	if out == "" && len(bytes.TrimSpace(callResp.Result)) > 0 {
		if len(callResp.Result) > watcher.MaxEvidenceBytes {
			return "", fmt.Errorf("extplugin/mcp: tool output exceeded %d bytes", watcher.MaxEvidenceBytes)
		}
		out = string(callResp.Result)
	}
	if toolRes.IsError {
		msg := watcher.ScrubSummary(out, strippedSecrets...)
		if msg == "" {
			msg = "mcp tool returned isError=true"
		}
		return "", fmt.Errorf("extplugin/mcp: tool %q failed: %s", tool, msg)
	}
	return out, nil
}

func (c *StdioMCPCaller) wrapCallErr(ctx, runCtx context.Context, timeout time.Duration, phase string, err error, stderr *cappedBuffer, secrets []string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("extplugin/mcp: %s timed out after %s", phase, timeout)
	}
	errMsg := watcher.ScrubSummary(stderr.String(), secrets...)
	if errMsg != "" {
		return fmt.Errorf("extplugin/mcp: %s: %s (stderr: %s)", phase, watcher.ScrubError(err, secrets...), errMsg)
	}
	return fmt.Errorf("extplugin/mcp: %s: %s", phase, watcher.ScrubError(err, secrets...))
}

func writeMCPRPC(w io.Writer, req mcpRPCRequest) error {
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

func readMCPRPCResponse(r *bufio.Reader, limited *io.LimitedReader, wantID int) (mcpRPCResponse, error) {
	wantStr := fmt.Sprintf("%d", wantID)
	for {
		line, err := r.ReadBytes('\n')
		if limited.N == 0 {
			return mcpRPCResponse{}, fmt.Errorf("stdout exceeded %d bytes", maxMCPStdoutBytes)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var resp mcpRPCResponse
			if uErr := json.Unmarshal(trimmed, &resp); uErr != nil {
				return mcpRPCResponse{}, fmt.Errorf("invalid JSON-RPC response: %w", uErr)
			}
			// Ignore server notifications (no id).
			idTrim := bytes.TrimSpace(resp.ID)
			if len(idTrim) > 0 && string(idTrim) == wantStr {
				if resp.Error != nil {
					return mcpRPCResponse{}, fmt.Errorf("rpc error %d: %s", resp.Error.Code, resp.Error.Message)
				}
				return resp, nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return mcpRPCResponse{}, fmt.Errorf("unexpected EOF waiting for JSON-RPC response id=%d", wantID)
			}
			return mcpRPCResponse{}, err
		}
	}
}
