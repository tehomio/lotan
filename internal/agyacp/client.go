// Package agyacp implements the Agent Client Protocol (ACP) JSON-RPC 2.0
// stdio client for driving `agy acp` subprocesses.
package agyacp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultEventBuffer         = 256
	defaultWaitDelay           = 2 * time.Second
	defaultExitStderrTailBytes = 1 << 10
	// maxQueuedEvents bounds the pump queue; past it text deltas are dropped
	// (the full text still arrives in message_end).
	maxQueuedEvents = 1 << 14

	agySubagentToolName = "invoke_subagent"
	agySubagentKind     = "subagent"

	// acpProtocolVersion is the ACP protocol version the client speaks.
	acpProtocolVersion = 1
	// acpMethodNotFound is the JSON-RPC error code for an unsupported server
	// request.
	acpMethodNotFound = -32601
)

var (
	// ErrNotRunning indicates no ACP subprocess is currently running (never
	// started, exited, or closed).
	ErrNotRunning = errors.New("agy acp client is not running")
	// ErrAlreadyRunning indicates Start was called while a subprocess is
	// already running.
	ErrAlreadyRunning = errors.New("agy acp client is already running")
	// ErrClosed indicates Close was called; the client cannot be restarted.
	ErrClosed = errors.New("agy acp client is closed")
)

// EventKind classifies an Event emitted by Client.
type EventKind string

// Harness-neutral ACP session event kinds.
const (
	EventAgentStart    EventKind = "agent_start"
	EventAgentEnd      EventKind = "agent_end"
	EventTextDelta     EventKind = "text_delta"
	EventMessageEnd    EventKind = "message_end"
	EventToolStart     EventKind = "tool_start"
	EventToolEnd       EventKind = "tool_end"
	EventContextStats  EventKind = "context_stats"
	EventSubagentState EventKind = "subagent_state"
	EventProcessExit   EventKind = "process_exit"
)

// Event is one typed event emitted by Client.
type Event struct {
	Kind              EventKind
	Timestamp         time.Time
	Text              string
	ToolName          string
	SubagentID        string
	SubagentStatus    string
	ContextUsedTokens int
	Err               string
	ExitCode          int
}

// Config configures a Client.
type Config struct {
	// Argv is the full launch argv (may already be wrapped by sandbox and
	// resource limits).
	Argv []string
	// Dir is the subprocess working directory and session/new cwd ("" uses
	// the current working directory).
	Dir string
	// Env is the complete child environment (already scrubbed/prepared by the
	// caller). When nil, the child inherits the current process environment.
	Env []string
	// Model, when non-empty, is applied via session/set_model on every
	// session.
	Model string
	// SystemPromptAppend, when non-empty, is sent on session/new as
	// _meta.antigravity.systemPrompt.append.
	SystemPromptAppend string
	// MCPServers are passed on session/new as mcpServers (sent as a non-nil
	// empty slice when nil).
	MCPServers []any
	// ClientName is initialize clientInfo.name (default "lotan-agyacp").
	ClientName string
	// ClientVersion is initialize clientInfo.version (default "1").
	ClientVersion string
	// ProcessGroup, when true, launches the child in its own process group
	// (Setpgid: true) and kills -pgid on failed Start or Close timeout.
	ProcessGroup bool
	// StderrSecrets are literal values scrubbed from the captured stderr ring.
	StderrSecrets []string
	// EventBuffer sizes the Events() channel (default 256). A consumer that
	// falls behind never stalls RPC responses: events queue in an internal
	// pump (text deltas are dropped past maxQueuedEvents).
	EventBuffer int
	// WaitDelay bounds pipe draining after child exit (default 2s).
	WaitDelay time.Duration
}

// Client drives an `agy acp` subprocess over LF-delimited JSON-RPC 2.0 on
// stdin and stdout.
//
// Start runs initialize, session/new and (with a Model) session/set_model.
// Prompt and Steer never block on the turn: the first starts a session/prompt
// and later ones queue, each dispatched the moment the previous turn's
// response arrives, so callers see one continuous turn. Abort sends
// session/cancel and drops the queue. Permission requests from agy are
// answered cancelled at once (fail closed) and other server requests are
// refused, so the headless child never waits on an answer. When the child
// exits without Close, in-flight requests fail with ErrNotRunning and
// EventProcessExit is emitted; Start may then launch a fresh child.
type Client struct {
	cfg   Config
	pump  *eventPump
	runs  sync.WaitGroup // run goroutines
	turns sync.WaitGroup // awaitTurn goroutines
	write sync.Mutex     // serializes stdin messages

	mu         sync.Mutex
	closed     bool
	proc       *acpProc
	nextID     int64
	lastStderr *StderrRing
	exitCode   int
	sessionID  string
	turnActive bool
	aborting   bool
	turnSeq    uint64   // identifies the in-flight session/prompt
	turnQueue  []string // prompts waiting for the active turn to end
	turnText   strings.Builder
	idle       chan struct{} // closed when the active turn ends
	tools      map[string]string
	subagents  map[string]bool
}

type acpProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  *StderrRing
	pending map[int64]chan acpResult // nil once the process is finalized
	exited  chan struct{}
	// starting: the handshake runs (its failure is Start's error, not an
	// event); closing: Close stops the child.
	starting bool
	closing  bool
}

type acpResult struct {
	data json.RawMessage
	err  error
}

// New returns an unstarted Client for cfg.
func New(cfg Config) *Client {
	return &Client{
		cfg:  cfg,
		pump: newEventPump(cmp.Or(max(cfg.EventBuffer, 0), defaultEventBuffer)),
	}
}

// Events returns the client's event stream. It survives unexpected child exits
// and later Start calls, and is closed only by Close.
func (c *Client) Events() <-chan Event { return c.pump.out }

// ActiveTurn reports whether a session/prompt (or its queued follow-ups) is
// in flight.
func (c *Client) ActiveTurn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnActive
}

// Stderr returns the scrubbed tail of the most recent child's stderr.
func (c *Client) Stderr() string {
	c.mu.Lock()
	r := c.lastStderr
	c.mu.Unlock()
	if r == nil {
		return ""
	}
	return r.Tail(DefaultStderrRingBytes)
}

// PID returns the running child process ID, or 0 when no child is running.
func (c *Client) PID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proc == nil || c.proc.cmd == nil || c.proc.cmd.Process == nil {
		return 0
	}
	return c.proc.cmd.Process.Pid
}

// ExitCode returns the exit code of the most recently exited child (0 when
// clean or not yet exited, negative signal number when terminated by signal).
func (c *Client) ExitCode() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exitCode
}

// Start launches the child subprocess and completes the ACP handshake within
// ctx. A failed handshake stops the child (without EventProcessExit) and
// returns the error; Start may be called again.
func (c *Client) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := c.launch()
	if err != nil {
		return err
	}
	err = c.handshake(ctx, p)
	c.mu.Lock()
	if err == nil && p.pending == nil {
		err = ErrNotRunning // exited after answering the handshake
	}
	if err != nil {
		p.closing = true // a failed start is reported here, not as an event
	}
	p.starting = false
	c.mu.Unlock()
	if err != nil {
		c.write.Lock()
		_ = p.stdin.Close()
		c.write.Unlock()
		c.killProc(p)
		<-p.exited
		if errors.Is(err, ErrNotRunning) && !strings.Contains(err.Error(), "; stderr: ") {
			if tail := p.stderr.Tail(defaultExitStderrTailBytes); tail != "" {
				err = fmt.Errorf("%w; stderr: %s", err, tail)
			}
		}
		return fmt.Errorf("agy acp handshake: %w", err)
	}
	return nil
}

func (c *Client) killProc(p *acpProc) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	pid := p.cmd.Process.Pid
	if pid <= 0 {
		return
	}
	if c.cfg.ProcessGroup {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		return
	}
	_ = p.cmd.Process.Kill()
}

func (c *Client) launch() (*acpProc, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	if c.proc != nil {
		return nil, ErrAlreadyRunning
	}
	if len(c.cfg.Argv) == 0 {
		return nil, errors.New("agy acp: empty argv")
	}

	// Not CommandContext: the child outlives ctx and is stopped by Close.
	cmd := exec.Command(c.cfg.Argv[0], c.cfg.Argv[1:]...)
	if c.cfg.Env != nil {
		cmd.Env = slices.Clone(c.cfg.Env)
	}
	cmd.Dir = c.cfg.Dir
	if c.cfg.ProcessGroup {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	waitDelay := c.cfg.WaitDelay
	if waitDelay <= 0 {
		waitDelay = defaultWaitDelay
	}
	cmd.WaitDelay = waitDelay

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("agy acp stdin: %w", err)
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	ring := NewStderrRing(DefaultStderrRingBytes, c.cfg.StderrSecrets)
	cmd.Stderr = ring
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		return nil, fmt.Errorf("start agy acp %q: %w", c.cfg.Argv[0], err)
	}
	p := &acpProc{
		cmd:      cmd,
		stdin:    stdin,
		stderr:   ring,
		pending:  map[int64]chan acpResult{},
		exited:   make(chan struct{}),
		starting: true,
	}
	c.proc = p
	c.lastStderr = ring
	c.exitCode = 0
	c.resetTurnLocked()
	c.sessionID = ""
	c.pump.start()
	c.runs.Add(1)
	go c.run(p, pr, pw)
	return p, nil
}

func (c *Client) clientInfo() (name, version string) {
	return cmp.Or(c.cfg.ClientName, "lotan-agyacp"), cmp.Or(c.cfg.ClientVersion, "1")
}

func (c *Client) handshake(ctx context.Context, p *acpProc) error {
	name, version := c.clientInfo()
	if _, err := c.call(ctx, p, "initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": name, "version": version},
	}); err != nil {
		return err
	}
	return c.openSession(ctx, p)
}

// openSession creates a session (applying Model when configured) and makes it
// current.
func (c *Client) openSession(ctx context.Context, p *acpProc) error {
	cwd := c.cfg.Dir
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("session cwd: %w", err)
		}
		cwd = wd
	}
	mcpServers := c.cfg.MCPServers
	if mcpServers == nil {
		mcpServers = []any{}
	}
	params := map[string]any{"cwd": cwd, "mcpServers": mcpServers}
	if c.cfg.SystemPromptAppend != "" {
		params["_meta"] = map[string]any{
			"antigravity": map[string]any{
				"systemPrompt": map[string]any{
					"append": c.cfg.SystemPromptAppend,
				},
			},
		}
	}
	data, err := c.call(ctx, p, "session/new", params)
	if err != nil {
		return err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(data, &res); err != nil || res.SessionID == "" {
		return errors.New("agy acp: session/new returned no sessionId")
	}
	if c.cfg.Model != "" {
		if _, err := c.call(ctx, p, "session/set_model", map[string]any{
			"sessionId": res.SessionID,
			"modelId":   c.cfg.Model,
		}); err != nil {
			return err
		}
	}
	c.mu.Lock()
	if c.proc == p {
		c.sessionID = res.SessionID
	}
	c.mu.Unlock()
	return nil
}

// run reads the child's stdout until it ends, reaps the child and settles
// everything waiting on it.
func (c *Client) run(p *acpProc, pr *io.PipeReader, pw *io.PipeWriter) {
	defer c.runs.Done()
	read := make(chan struct{})
	go func() {
		defer close(read)
		c.readLoop(p, pr)
	}()
	waitErr := p.cmd.Wait()
	_ = pw.Close()
	<-read

	exitCode := exitCodeFromWait(p.cmd.ProcessState, waitErr)
	exitMsg := "agy acp exited"
	if waitErr != nil {
		exitMsg += ": " + waitErr.Error()
	}
	if tail := p.stderr.Tail(defaultExitStderrTailBytes); tail != "" {
		exitMsg += "; stderr: " + tail
	}
	exitErr := fmt.Errorf("%w (%s)", ErrNotRunning, exitMsg)

	c.mu.Lock()
	if c.proc == p {
		c.proc = nil
		c.sessionID = ""
		c.exitCode = exitCode
		c.resetTurnLocked()
	}
	pending := p.pending
	p.pending = nil
	quiet := p.closing || p.starting
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- acpResult{err: exitErr}
	}
	close(p.exited)
	if !quiet {
		c.pump.emit(Event{
			Kind:      EventProcessExit,
			Timestamp: time.Now(),
			Err:       exitMsg,
			ExitCode:  exitCode,
		})
	}
}

func exitCodeFromWait(ps *os.ProcessState, waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		ps = ee.ProcessState
	}
	if ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal())
		}
		if ps.Exited() {
			return ps.ExitCode()
		}
	}
	return 1
}

// resetTurnLocked drops every turn and tool record, releasing Abort waiters.
func (c *Client) resetTurnLocked() {
	c.turnSeq++
	c.turnActive = false
	c.aborting = false
	c.turnQueue = nil
	c.turnText.Reset()
	if c.idle != nil {
		close(c.idle)
		c.idle = nil
	}
	c.tools = map[string]string{}
	c.subagents = map[string]bool{}
}

// readLoop splits stdout on LF only (JSON strings may hold U+2028/U+2029)
// and dispatches each message.
func (c *Client) readLoop(p *acpProc, r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(bytes.TrimSpace(line)) > 0 {
			c.dispatch(p, line)
		}
		if err != nil {
			// Drain so a late writer never blocks on a reader that left.
			_, _ = io.Copy(io.Discard, r)
			return
		}
	}
}

type acpMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) dispatch(p *acpProc, line []byte) {
	var msg acpMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return // stdout is protocol-only; an unparseable line is skipped
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		c.answerServerRequest(p, msg)
	case msg.Method == "session/update":
		c.sessionUpdate(msg.Params)
	case msg.Method == "" && hasID:
		c.settle(p, msg)
	}
}

// answerServerRequest replies off the reader goroutine, so a child that is
// itself blocked writing stdout can never deadlock the reply.
func (c *Client) answerServerRequest(p *acpProc, msg acpMessage) {
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if msg.Method == "session/request_permission" {
		reply["result"] = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	} else {
		name, _ := c.clientInfo()
		reply["error"] = map[string]any{
			"code":    acpMethodNotFound,
			"message": "method not supported by " + name + ": " + msg.Method,
		}
	}
	go func() { _ = c.send(p, reply) }()
}

func (c *Client) settle(p *acpProc, msg acpMessage) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	c.mu.Lock()
	ch, ok := p.pending[id]
	delete(p.pending, id)
	c.mu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		m := cmp.Or(msg.Error.Message, "request failed")
		ch <- acpResult{err: fmt.Errorf("agy acp: %s (code %d)", m, msg.Error.Code)}
		return
	}
	ch <- acpResult{data: msg.Result}
}

type acpUpdate struct {
	SessionID string `json:"sessionId"`
	Update    struct {
		SessionUpdate string                     `json:"sessionUpdate"`
		Content       json.RawMessage            `json:"content"`
		ToolCallID    string                     `json:"toolCallId"`
		Title         string                     `json:"title"`
		Kind          string                     `json:"kind"`
		Status        string                     `json:"status"`
		Meta          map[string]json.RawMessage `json:"_meta"`
		Used          *int                       `json:"used"`
	} `json:"update"`
}

func (c *Client) sessionUpdate(raw json.RawMessage) {
	var u acpUpdate
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	up := u.Update
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if u.SessionID != "" && u.SessionID != c.sessionID {
		return // a closed session's late update
	}
	switch up.SessionUpdate {
	case "agent_message_chunk":
		var chunk struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(up.Content, &chunk) == nil && chunk.Type == "text" && chunk.Text != "" {
			c.turnText.WriteString(chunk.Text)
			c.pump.emit(Event{Kind: EventTextDelta, Timestamp: now, Text: chunk.Text})
		}
	case "tool_call":
		name := acpToolName(up.Meta, up.Title, up.Kind)
		c.tools[up.ToolCallID] = name
		c.pump.emit(Event{Kind: EventToolStart, Timestamp: now, ToolName: name})
		if name == agySubagentToolName || up.Kind == agySubagentKind {
			c.subagents[up.ToolCallID] = true
			c.pump.emit(Event{
				Kind:           EventSubagentState,
				Timestamp:      now,
				ToolName:       agySubagentToolName,
				SubagentID:     up.ToolCallID,
				SubagentStatus: "running",
			})
		}
		c.toolStatusLocked(up.ToolCallID, up.Status, up.Content, now)
	case "tool_call_update":
		c.toolStatusLocked(up.ToolCallID, up.Status, up.Content, now)
	case "usage_update":
		if up.Used != nil && *up.Used >= 0 {
			c.pump.emit(Event{
				Kind:              EventContextStats,
				Timestamp:         now,
				ContextUsedTokens: *up.Used,
			})
		}
	}
}

// toolStatusLocked ends a started tool call on a terminal status.
func (c *Client) toolStatusLocked(id, status string, content json.RawMessage, now time.Time) {
	name, ok := c.tools[id]
	if !ok {
		return
	}
	ev := Event{Kind: EventToolEnd, Timestamp: now, ToolName: name}
	sub := "completed"
	switch status {
	case "completed":
	case "failed", "cancelled":
		ev.Err = cmp.Or(acpContentText(content), "tool "+status)
		sub = "failed"
	default:
		return
	}
	delete(c.tools, id)
	c.pump.emit(ev)
	if c.subagents[id] {
		delete(c.subagents, id)
		c.pump.emit(Event{
			Kind:           EventSubagentState,
			Timestamp:      now,
			ToolName:       agySubagentToolName,
			SubagentID:     id,
			SubagentStatus: sub,
		})
	}
}

// acpToolName names a tool call: a toolName in _meta (top level or one
// vendor object down), else the title, else the kind, else "tool".
func acpToolName(meta map[string]json.RawMessage, title, kind string) string {
	var name string
	if raw, ok := meta["toolName"]; ok && json.Unmarshal(raw, &name) == nil && name != "" {
		return name
	}
	for _, raw := range meta {
		var vendor struct {
			ToolName string `json:"toolName"`
		}
		if json.Unmarshal(raw, &vendor) == nil && vendor.ToolName != "" {
			return vendor.ToolName
		}
	}
	return cmp.Or(title, kind, "tool")
}

// acpContentText joins the text of ACP tool-call content blocks.
func acpContentText(raw json.RawMessage) string {
	var blocks []struct {
		Type    string `json:"type"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "content" && bl.Content.Type == "text" {
			b.WriteString(bl.Content.Text)
		}
	}
	return b.String()
}

// send writes one JSON-RPC message to p's stdin.
func (c *Client) send(p *acpProc, msg map[string]any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.write.Lock()
	defer c.write.Unlock()
	_, err = p.stdin.Write(b)
	return err
}

// registerLocked reserves a request id on p; c.mu must be held.
func (c *Client) registerLocked(p *acpProc) (int64, chan acpResult, error) {
	if c.closed {
		return 0, nil, ErrClosed
	}
	if p == nil || c.proc != p || p.pending == nil {
		return 0, nil, ErrNotRunning
	}
	c.nextID++
	ch := make(chan acpResult, 1)
	p.pending[c.nextID] = ch
	return c.nextID, ch, nil
}

// request writes a registered request; a failed write is ErrNotRunning (or
// the exit that already settled it).
func (c *Client) request(p *acpProc, id int64, ch chan acpResult, method string, params any) error {
	err := c.send(p, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err == nil {
		return nil
	}
	c.forget(p, id)
	select {
	case res := <-ch:
		return res.err
	default:
	}
	return fmt.Errorf("%w: write %s: %v", ErrNotRunning, method, err)
}

// call sends a request to p and waits for its response.
func (c *Client) call(ctx context.Context, p *acpProc, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	id, ch, err := c.registerLocked(p)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := c.request(p, id, ch, method, params); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		return res.data, res.err
	case <-ctx.Done():
		c.forget(p, id)
		return nil, ctx.Err()
	}
}

func (c *Client) forget(p *acpProc, id int64) {
	c.mu.Lock()
	if p.pending != nil {
		delete(p.pending, id)
	}
	c.mu.Unlock()
}

// Prompt sends user text as a session/prompt (or queues it when a turn is
// active). It returns once the prompt is sent or queued, never waiting for
// the turn to finish.
func (c *Client) Prompt(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	p := c.proc
	if p == nil || c.sessionID == "" {
		c.mu.Unlock()
		return ErrNotRunning
	}
	if c.turnActive {
		c.turnQueue = append(c.turnQueue, text)
		c.mu.Unlock()
		return nil
	}
	c.turnActive = true
	c.aborting = false
	c.turnText.Reset()
	c.idle = make(chan struct{})
	c.pump.emit(Event{Kind: EventAgentStart, Timestamp: time.Now()})
	return c.dispatchTurnLocked(p, text)
}

// dispatchTurnLocked sends text as the active turn's session/prompt and
// awaits its response in the background. c.mu must be held; it is released.
func (c *Client) dispatchTurnLocked(p *acpProc, text string) error {
	c.turnSeq++
	seq, sid := c.turnSeq, c.sessionID
	id, ch, err := c.registerLocked(p)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	// Added under c.mu, which Close takes to set closed before turns.Wait.
	c.turns.Add(1)
	c.mu.Unlock()
	go c.awaitTurn(p, seq, ch)
	// On a failed write the request stays pending: the dying child's exit
	// settles it.
	if err := c.send(p, map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/prompt", "params": map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	}}); err != nil {
		return fmt.Errorf("%w: write session/prompt: %v", ErrNotRunning, err)
	}
	// An Abort that began before this prompt reached stdin may have sent its
	// session/cancel first; cancel again so this turn does not run uncancelled.
	c.mu.Lock()
	recancel := c.aborting && c.proc == p && c.turnSeq == seq
	c.mu.Unlock()
	if recancel {
		_ = c.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sid}})
	}
	return nil
}

// awaitTurn ends the turn seq when its session/prompt response arrives,
// dispatching the next queued prompt at once when there is one.
func (c *Client) awaitTurn(p *acpProc, seq uint64, ch chan acpResult) {
	defer c.turns.Done()
	res := <-ch
	now := time.Now()
	c.mu.Lock()
	if c.proc != p || c.turnSeq != seq {
		c.mu.Unlock() // the child exited or the session was replaced
		return
	}
	ev := Event{Kind: EventMessageEnd, Timestamp: now, Text: c.turnText.String()}
	if res.err != nil {
		ev.Err = res.err.Error()
	} else {
		var r struct {
			StopReason string `json:"stopReason"`
		}
		_ = json.Unmarshal(res.data, &r)
		switch r.StopReason {
		case "", "end_turn", "cancelled":
		default:
			ev.Err = "agy turn stopped: " + r.StopReason
		}
	}
	c.pump.emit(ev)
	c.turnText.Reset()
	if len(c.turnQueue) == 0 || c.sessionID == "" || c.aborting {
		// The turn ends. Abort dropped the queue it saw, so anything queued
		// since then starts a fresh turn rather than being lost.
		c.turnActive = false
		c.aborting = false
		if c.idle != nil {
			close(c.idle)
			c.idle = nil
		}
		c.pump.emit(Event{Kind: EventAgentEnd, Timestamp: now})
		if len(c.turnQueue) == 0 || c.sessionID == "" {
			c.turnQueue = nil
			c.mu.Unlock()
			return
		}
		c.turnActive = true
		c.idle = make(chan struct{})
		c.pump.emit(Event{Kind: EventAgentStart, Timestamp: now})
	}
	next := c.turnQueue[0]
	c.turnQueue = c.turnQueue[1:]
	_ = c.dispatchTurnLocked(p, next) // a failed write surfaces as the exit
}

// Steer queues steering text as the immediate follow-up of the active turn
// (or starts a turn if idle), leaving in-flight tool calls and subagents
// undisturbed.
func (c *Client) Steer(ctx context.Context, text string) error {
	return c.Prompt(ctx, text)
}

// Abort drops queued prompts, sends session/cancel and waits until the active
// turn ends.
func (c *Client) Abort(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	p := c.proc
	if p == nil {
		c.mu.Unlock()
		return ErrNotRunning
	}
	c.turnQueue = nil
	if !c.turnActive {
		c.aborting = false
		c.mu.Unlock()
		return nil
	}
	c.aborting = true
	idle, sid := c.idle, c.sessionID
	c.mu.Unlock()
	if err := c.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sid}}); err != nil {
		return fmt.Errorf("%w: write session/cancel: %v", ErrNotRunning, err)
	}
	select {
	case <-idle:
		// run() also releases idle when the child exits, before p.exited.
		c.mu.Lock()
		gone := c.proc != p
		c.mu.Unlock()
		if gone {
			return ErrNotRunning
		}
		return nil
	case <-p.exited:
		return ErrNotRunning
	case <-ctx.Done():
		return ctx.Err()
	}
}

// NewSession closes the current session (best effort), opens a fresh one with
// Model applied and prompts it with bootstrapPrompt when non-empty. A turn
// still active is cancelled and ended.
func (c *Client) NewSession(ctx context.Context, bootstrapPrompt string) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	p := c.proc
	if p == nil {
		c.mu.Unlock()
		return ErrNotRunning
	}
	old, wasActive := c.sessionID, c.turnActive
	c.sessionID = ""
	c.resetTurnLocked()
	if wasActive {
		c.pump.emit(Event{Kind: EventAgentEnd, Timestamp: time.Now()})
	}
	c.mu.Unlock()
	if old != "" {
		if wasActive {
			_ = c.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": old}})
		}
		// The server may already have dropped the session: only a dead
		// child or ctx stops the switch.
		if _, err := c.call(ctx, p, "session/close", map[string]any{"sessionId": old}); err != nil &&
			(errors.Is(err, ErrNotRunning) || errors.Is(err, ErrClosed) || ctx.Err() != nil) {
			return err
		}
	}
	if err := c.openSession(ctx, p); err != nil {
		return err
	}
	if bootstrapPrompt == "" {
		return nil
	}
	return c.Prompt(ctx, bootstrapPrompt)
}

// Close closes the child's stdin, waits for the exit until ctx ends, then
// kills the child (or its process group when ProcessGroup is set). Events()
// is closed once the child is reaped. Close is idempotent.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.pump.halt()
	p := c.proc
	if p != nil {
		p.closing = true
	}
	c.mu.Unlock()

	var err error
	if p != nil {
		c.write.Lock()
		_ = p.stdin.Close()
		c.write.Unlock()
		select {
		case <-p.exited:
		case <-ctx.Done():
			c.killProc(p)
			<-p.exited
			err = fmt.Errorf("agy acp killed after graceful shutdown timed out: %w", ctx.Err())
		}
	}
	c.runs.Wait()
	c.turns.Wait()
	c.pump.finish()
	return err
}

// eventPump queues events between the reader and Events(), so the reader
// never blocks on a consumer that has stopped draining.
type eventPump struct {
	out   chan Event
	done  chan struct{} // closed by halt
	wake  chan struct{} // cap 1: the queue went non-empty
	mu    sync.Mutex
	queue []Event
	// stopped is non-nil once the pump goroutine runs; closed when it exits.
	stopped chan struct{}
}

func newEventPump(buffer int) *eventPump {
	return &eventPump{
		out:  make(chan Event, buffer),
		done: make(chan struct{}),
		wake: make(chan struct{}, 1),
	}
}

// start runs the pump goroutine once; the caller serializes start and halt.
func (q *eventPump) start() {
	if q.stopped == nil {
		q.stopped = make(chan struct{})
		go q.run(q.stopped)
	}
}

// emit queues ev without blocking; past maxQueuedEvents text deltas are
// dropped (the full text still arrives in message_end).
func (q *eventPump) emit(ev Event) {
	q.mu.Lock()
	if ev.Kind != EventTextDelta || len(q.queue) < maxQueuedEvents {
		q.queue = append(q.queue, ev)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *eventPump) run(stopped chan<- struct{}) {
	defer close(stopped)
	for {
		q.mu.Lock()
		batch := q.queue
		q.queue = nil
		q.mu.Unlock()
		if len(batch) == 0 {
			select {
			case <-q.wake:
				continue
			case <-q.done:
				return
			}
		}
		for _, ev := range batch {
			select {
			case q.out <- ev:
			case <-q.done:
				return
			}
		}
	}
}

// halt stops delivery; finish waits for the pump and closes out.
func (q *eventPump) halt() { close(q.done) }

func (q *eventPump) finish() {
	if q.stopped != nil {
		<-q.stopped
	}
	close(q.out)
}
