package supervisorrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	// DefaultMCPHealthInterval is the default periodic MCP health-probe cadence.
	DefaultMCPHealthInterval = 5 * time.Minute

	// DefaultMCPProbeTimeout bounds a single MCP server health probe.
	DefaultMCPProbeTimeout = 10 * time.Second

	// DefaultMCPFailureThreshold is how many consecutive failed probes open
	// the supervisor-mcp-unhealthy level escalation.
	DefaultMCPFailureThreshold = 2

	// MCPHealthFlowName is the flow identifier recorded on MCP health
	// escalations.
	MCPHealthFlowName = "mcp-health"

	// EscalationKindMCPUnhealthy is the level escalation kind raised when a
	// configured MCP server fails consecutive health probes.
	EscalationKindMCPUnhealthy = "supervisor-mcp-unhealthy"

	// MCPUnhealthyDedupPrefix prefixes the dedup key of an unhealthy MCP server
	// escalation: "mcp:unhealthy:<server>".
	MCPUnhealthyDedupPrefix = "mcp:unhealthy:"

	mcpProbeMaxRespBytes = 64 << 10
)

// MCPUnhealthyDedupKey returns the canonical dedup key for server's unhealthy
// escalation.
func MCPUnhealthyDedupKey(server string) string {
	return MCPUnhealthyDedupPrefix + server
}

// MCPProber checks whether a configured MCP server responds to a lightweight
// JSON-RPC initialize / tools/list probe.
type MCPProber interface {
	Probe(ctx context.Context, server config.SupervisorMCPServer) error
}

// DefaultMCPProber probes stdio, HTTP, and SSE MCP servers with a bounded
// timeout and never echoes configured secrets or credentials in errors.
type DefaultMCPProber struct {
	env     []string
	client  *http.Client
	timeout time.Duration
}

// NewDefaultMCPProber returns a DefaultMCPProber using env (or os.Environ when
// nil) to resolve env_from and headers_from.
func NewDefaultMCPProber(env []string) *DefaultMCPProber {
	return &DefaultMCPProber{
		env:     slices.Clone(env),
		client:  netutil.NewHTTPClient(DefaultMCPProbeTimeout, true),
		timeout: DefaultMCPProbeTimeout,
	}
}

// Probe runs a lightweight health check against server within ctx (bounded by
// DefaultMCPProbeTimeout).
func (p *DefaultMCPProber) Probe(ctx context.Context, server config.SupervisorMCPServer) error {
	timeout := p.timeout
	if timeout <= 0 {
		timeout = DefaultMCPProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch server.Type {
	case config.SupervisorMCPTypeStdio:
		return p.probeStdio(probeCtx, server)
	case config.SupervisorMCPTypeHTTP:
		return p.probeHTTP(probeCtx, server)
	case config.SupervisorMCPTypeSSE:
		return p.probeSSE(probeCtx, server)
	default:
		return fmt.Errorf("unsupported mcp server type %q", server.Type)
	}
}

type mcpRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var mcpInitializePayload = []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"lotan-supervisor","version":"1"}}}`)
var mcpInitializedNotif = []byte(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
var mcpToolsListPayload = []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)

func (p *DefaultMCPProber) hostEnvMap() map[string]string {
	env := p.env
	if env == nil {
		env = os.Environ()
	}
	host := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			host[k] = v
		}
	}
	return host
}

func (p *DefaultMCPProber) probeStdio(ctx context.Context, server config.SupervisorMCPServer) error {
	host := p.hostEnvMap()
	childEnv, secrets := buildMCPStdioEnv(p.env, host, server.Env, server.EnvFrom)

	cmd := exec.Command(server.Command, server.Args...) //nolint:gosec // operator-configured local MCP server
	cmd.Env = childEnv
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return scrubProbeErr(fmt.Errorf("stdin pipe: %w", err), secrets)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return scrubProbeErr(fmt.Errorf("stdout pipe: %w", err), secrets)
	}
	stderr := &stderrRing{max: 4096, secrets: secrets}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return scrubProbeErr(fmt.Errorf("stderr pipe: %w", err), secrets)
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return scrubProbeErr(fmt.Errorf("start mcp server: %w", err), secrets)
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()

	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderr, stderrR)
	}()

	var closePipesOnce sync.Once
	closePipes := func() {
		closePipesOnce.Do(func() {
			_ = stdin.Close()
			_ = stdoutR.Close()
			_ = stderrR.Close()
		})
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	afterDone := make(chan struct{})
	stopKill := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		// Close our pipe ends so Scanner.Scan and stderr io.Copy unblock even
		// if an escaped (setsid) descendant still holds the write ends open.
		closePipes()
	})
	defer func() {
		if !stopKill() {
			<-afterDone
		}
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		closePipes()
		_ = cmd.Wait()
		<-stderrDone
	}()

	reader := bufio.NewScanner(stdoutR)
	reader.Buffer(make([]byte, 4096), mcpProbeMaxRespBytes)

	if err := writeJSONLine(stdin, mcpInitializePayload); err != nil {
		return scrubProbeErr(mcpStdioFailure("write initialize", err, ctx, stderr), secrets)
	}
	if err := readMCPResponse(reader, "1"); err != nil {
		return scrubProbeErr(mcpStdioFailure("initialize", err, ctx, stderr), secrets)
	}
	if err := writeJSONLine(stdin, mcpInitializedNotif); err != nil {
		return scrubProbeErr(mcpStdioFailure("write initialized", err, ctx, stderr), secrets)
	}
	if err := writeJSONLine(stdin, mcpToolsListPayload); err != nil {
		return scrubProbeErr(mcpStdioFailure("write tools/list", err, ctx, stderr), secrets)
	}
	if err := readMCPResponse(reader, "2"); err != nil {
		return scrubProbeErr(mcpStdioFailure("tools/list", err, ctx, stderr), secrets)
	}
	return nil
}

func writeJSONLine(w io.Writer, line []byte) error {
	if _, err := w.Write(line); err != nil {
		return err
	}
	_, err := w.Write([]byte("\n"))
	return err
}

func readMCPResponse(sc *bufio.Scanner, wantID string) error {
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg mcpRPCMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		id := strings.TrimSpace(string(msg.ID))
		if id != wantID && id != `"`+wantID+`"` {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("rpc error %d: %s", msg.Error.Code, msg.Error.Message)
		}
		return nil
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return io.EOF
}

func mcpStdioFailure(step string, err error, ctx context.Context, stderr *stderrRing) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", step, ctx.Err())
	}
	if tail := strings.TrimSpace(stderr.tail(512)); tail != "" {
		return fmt.Errorf("%s: %w (stderr: %s)", step, err, tail)
	}
	return fmt.Errorf("%s: %w", step, err)
}

func (p *DefaultMCPProber) probeHTTP(ctx context.Context, server config.SupervisorMCPServer) error {
	host := p.hostEnvMap()
	headers, secrets := resolveMCPHeaders(host, server.HeadersFrom)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(mcpInitializePayload))
	if err != nil {
		return scrubProbeErr(fmt.Errorf("build request: %w", err), secrets)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return scrubProbeErr(fmt.Errorf("http initialize: %w", err), secrets)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return scrubProbeErr(fmt.Errorf("http initialize: status %d", resp.StatusCode), secrets)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		body, err := io.ReadAll(io.LimitReader(resp.Body, mcpProbeMaxRespBytes))
		if err != nil {
			return scrubProbeErr(fmt.Errorf("read response: %w", err), secrets)
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var msg mcpRPCMessage
			if err := json.Unmarshal(body, &msg); err != nil {
				return scrubProbeErr(fmt.Errorf("decode response: %w", err), secrets)
			}
			if msg.Error != nil {
				return scrubProbeErr(fmt.Errorf("rpc error %d: %s", msg.Error.Code, msg.Error.Message), secrets)
			}
		}
	}
	return nil
}

func (p *DefaultMCPProber) probeSSE(ctx context.Context, server config.SupervisorMCPServer) error {
	host := p.hostEnvMap()
	headers, secrets := resolveMCPHeaders(host, server.HeadersFrom)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		return scrubProbeErr(fmt.Errorf("build request: %w", err), secrets)
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return scrubProbeErr(fmt.Errorf("sse connect: %w", err), secrets)
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return scrubProbeErr(fmt.Errorf("sse connect: status %d", resp.StatusCode), secrets)
	}
	return nil
}

func buildMCPStdioEnv(base []string, host, literal, from map[string]string) (env []string, secrets []string) {
	if base == nil {
		base = os.Environ()
	}
	merged := make(map[string]string, len(base)+len(literal)+len(from))
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok {
			merged[k] = v
		}
	}
	for k, v := range literal {
		merged[k] = v
	}
	for _, k := range slices.Sorted(maps.Keys(from)) {
		v := host[from[k]]
		if v == "" {
			continue
		}
		if len(v) >= minRedactedSecretValueSz {
			secrets = append(secrets, v)
		}
		merged[k] = v
	}
	env = make([]string, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		env = append(env, k+"="+merged[k])
	}
	return env, secrets
}

func resolveMCPHeaders(host, from map[string]string) (headers map[string]string, secrets []string) {
	headers = make(map[string]string, len(from))
	for _, k := range slices.Sorted(maps.Keys(from)) {
		v := host[from[k]]
		if v == "" {
			continue
		}
		if len(v) >= minRedactedSecretValueSz {
			secrets = append(secrets, v)
		}
		headers[k] = v
	}
	return headers, secrets
}

func scrubProbeErr(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[REDACTED]")
		}
	}
	msg = supervisorflows.Scrub(redact.Secrets(msg), maxEscalationSummaryBytes)
	return errors.New(msg)
}

// MCPHealthTracker tracks consecutive MCP probe failures per server name in a
// goroutine-safe manner. Once a server reaches threshold consecutive failures
// (default DefaultMCPFailureThreshold), it is marked unhealthy until a probe
// succeeds.
type MCPHealthTracker struct {
	threshold int

	mu        sync.RWMutex
	failures  map[string]int
	unhealthy map[string]string // server -> last scrubbed error
}

// NewMCPHealthTracker returns an empty tracker with threshold consecutive
// failures required to mark a server unhealthy (DefaultMCPFailureThreshold when
// threshold <= 0).
func NewMCPHealthTracker(threshold int) *MCPHealthTracker {
	if threshold <= 0 {
		threshold = DefaultMCPFailureThreshold
	}
	return &MCPHealthTracker{
		threshold: threshold,
		failures:  map[string]int{},
		unhealthy: map[string]string{},
	}
}

// RecordFailure increments server's consecutive failure count and returns
// whether server is now unhealthy and its current consecutive failure count.
func (t *MCPHealthTracker) RecordFailure(server string, err error) (unhealthy bool, count int) {
	reason := "probe failed"
	if err != nil {
		reason = supervisorflows.Scrub(redact.Secrets(err.Error()), maxEscalationSummaryBytes)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.failures[server]++
	count = t.failures[server]
	if count >= t.threshold {
		t.unhealthy[server] = reason
		return true, count
	}
	return false, count
}

// RecordSuccess resets server's failure counter and returns true if server was
// previously marked unhealthy.
func (t *MCPHealthTracker) RecordSuccess(server string) (recovered bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.failures, server)
	if _, was := t.unhealthy[server]; was {
		delete(t.unhealthy, server)
		return true
	}
	return false
}

// IsUnhealthy reports whether server is currently marked unhealthy.
func (t *MCPHealthTracker) IsUnhealthy(server string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.unhealthy[server]
	return ok
}

// UnhealthyServers returns the sorted names of all currently unhealthy MCP
// servers.
func (t *MCPHealthTracker) UnhealthyServers() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if len(t.unhealthy) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(t.unhealthy))
}

// upsertMCPUnhealthyEscalation opens or refreshes the supervisor-mcp-unhealthy
// level escalation for server inside a RuntimeState update.
func upsertMCPUnhealthyEscalation(s *RuntimeState, server, reason string, failures int, now time.Time) EscalationRecord {
	dedupKey := MCPUnhealthyDedupKey(server)
	summary := fmt.Sprintf("MCP server %s failed %d consecutive health probes", server, failures)
	diag := scrubEscalationText(reason, maxEscalationDiagnosisBytes)
	e := supervisorflows.WakeException{
		Flow:     MCPHealthFlowName,
		Kind:     EscalationKindMCPUnhealthy,
		Severity: supervisorflows.WakeEscalate,
		Target:   server,
		Summary:  summary,
		Facts: map[string]any{
			"server":               server,
			"consecutive_failures": failures,
			"error":                diag,
		},
		DedupKey: dedupKey,
	}.Normalize(MCPHealthFlowName, now)
	res := seedEscalation(s, e, true, now, time.Time{})
	for i := range s.Escalations {
		if s.Escalations[i].ID == res.ID || s.Escalations[i].DedupKey == dedupKey {
			s.Escalations[i].Summary = scrubEscalationText(summary, maxEscalationSummaryBytes)
			s.Escalations[i].Diagnosis = diag
			s.Escalations[i].UpdatedAt = now.UTC()
			return s.Escalations[i]
		}
	}
	return EscalationRecord{}
}

// pruneMCPUnhealthyEscalation closes any open supervisor-mcp-unhealthy
// escalation for server as cause_gone.
func pruneMCPUnhealthyEscalation(s *RuntimeState, server string, now time.Time) []EscalationRecord {
	dedupKey := MCPUnhealthyDedupKey(server)
	return closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
		return x.DedupKey == dedupKey, "MCP server health probe recovered"
	}, true, now)
}
