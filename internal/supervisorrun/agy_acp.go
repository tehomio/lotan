package supervisorrun

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

const (
	defaultAgyEventBuffer = 256
	agySubagentToolName   = "invoke_subagent"
	agySubagentKind       = "subagent"
	// acpProtocolVersion is the ACP protocol version the driver speaks.
	acpProtocolVersion = 1
	// acpMethodNotFound is the JSON-RPC error code for an unsupported server
	// request.
	acpMethodNotFound = -32601
)

// AgyACPConfig configures an AgyACPDriver.
type AgyACPConfig struct {
	// Command is the harness argv (default agy acp
	// --dangerously-skip-permissions).
	Command []string
	// Model, when set, is applied with session/set_model on every session.
	Model string
	// Dir is the subprocess working directory and the session/new cwd (""
	// uses the runner's working directory).
	Dir string
	// SystemPromptAppend, when set, is sent on session/new as
	// _meta.antigravity.systemPrompt.append.
	SystemPromptAppend string
	// StateFile is exported as LOTAN_SUPERVISOR_STATE_FILE when set.
	StateFile string
	// TrimHighTokens / TrimTargetTokens are exported as the trim watermarks
	// when positive, and reported in EventContextStats.
	TrimHighTokens   int
	TrimTargetTokens int
	// EventBuffer sizes the Events() channel (default 256). A consumer that
	// falls behind never stalls RPC responses: events queue in an internal
	// pump (text deltas are dropped past maxQueuedEvents).
	EventBuffer int
	// MCPServers are passed as session/new mcpServers. Their env_from and
	// headers_from values are read from Start's environment at each start
	// and redacted from the captured stderr.
	MCPServers []config.SupervisorMCPServer
	// PassEnv, when set, launches the child with Start's env exactly as
	// given: no Hub/Vault credential is removed and no supervisor runtime
	// variable is added. A lotan worker pane sets it, because its wrapper has
	// already built the agent's environment (the same one a non-ACP agent
	// gets) and the child is a worker, not the supervisor.
	PassEnv bool
}

// AgyACPConfigFromRuntime is the driver configuration for [supervisor.runtime]
// with the runtime state file under home, the session rooted at dir (home
// when empty) and systemPromptAppend as the session's extra system prompt.
func AgyACPConfigFromRuntime(rt config.SupervisorRuntime, home, dir, systemPromptAppend string) AgyACPConfig {
	return AgyACPConfig{
		Command:            rt.Command,
		Model:              rt.Model,
		Dir:                cmp.Or(dir, home),
		SystemPromptAppend: systemPromptAppend,
		StateFile:          config.SupervisorRuntimeStatePath(home),
		TrimHighTokens:     rt.TrimHighTokens,
		TrimTargetTokens:   rt.TrimTargetTokens,
		MCPServers:         rt.MCPServers,
	}
}

// AgyACPDriver is the HarnessDriver for `agy acp`: Agent Client Protocol
// JSON-RPC 2.0, one LF-delimited message per line on the child's stdin and
// stdout.
//
// Start runs initialize, session/new and (with a Model) session/set_model.
// Prompt and Steer never block on the turn: the first starts a session/prompt
// and later ones queue, each dispatched the moment the previous turn's
// response arrives, so the runner sees one continuous turn. Abort sends
// session/cancel and drops the queue. Permission requests from agy are
// answered cancelled at once (fail closed) and other server requests are
// refused, so the headless child never waits on an answer. When the child
// exits without Close, in-flight requests fail with ErrNotRunning and
// EventProcessExit is emitted; Start may then launch a fresh child.
type AgyACPDriver struct {
	cfg   AgyACPConfig
	pump  *eventPump
	runs  sync.WaitGroup // run goroutines
	turns sync.WaitGroup // awaitTurn goroutines
	write sync.Mutex     // serializes stdin messages

	mu         sync.Mutex
	closed     bool
	proc       *acpProc
	nextID     int64
	lastStderr *stderrRing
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
	stderr  *stderrRing
	pending map[int64]chan acpResult // nil once the process is finalized
	exited  chan struct{}
	// mcpServers is the resolved session/new mcpServers list.
	mcpServers []any
	// starting: the handshake runs (its failure is Start's error, not an
	// event); closing: Close stops the child.
	starting bool
	closing  bool
}

type acpResult struct {
	data json.RawMessage
	err  error
}

// NewAgyACPDriver returns an unstarted driver.
func NewAgyACPDriver(cfg AgyACPConfig) *AgyACPDriver {
	return &AgyACPDriver{cfg: cfg, pump: newEventPump(cmp.Or(max(cfg.EventBuffer, 0), defaultAgyEventBuffer))}
}

var _ HarnessDriver = (*AgyACPDriver)(nil)

// Events implements HarnessDriver.
func (d *AgyACPDriver) Events() <-chan DriverEvent { return d.pump.out }

// ActiveTurn reports whether a session/prompt (or its queued follow-ups) is
// in flight, for the recycle gate.
func (d *AgyACPDriver) ActiveTurn() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.turnActive
}

// Stderr is the scrubbed tail of the most recent child's stderr.
func (d *AgyACPDriver) Stderr() string {
	d.mu.Lock()
	r := d.lastStderr
	d.mu.Unlock()
	if r == nil {
		return ""
	}
	return r.tail(harnessStderrRingBytes)
}

// Start implements HarnessDriver: it launches the child and completes the
// ACP handshake within ctx. A failed handshake stops the child (without
// EventProcessExit) and returns the error; Start may be called again.
func (d *AgyACPDriver) Start(ctx context.Context, env []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := d.launch(env)
	if err != nil {
		return err
	}
	err = d.handshake(ctx, p)
	d.mu.Lock()
	if err == nil && p.pending == nil {
		err = ErrNotRunning // it exited after answering the handshake
	}
	if err != nil {
		p.closing = true // a failed start is reported here, not as an event
	}
	p.starting = false
	d.mu.Unlock()
	if err != nil {
		d.write.Lock()
		_ = p.stdin.Close()
		d.write.Unlock()
		if pid := p.cmd.Process.Pid; pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		<-p.exited
		return fmt.Errorf("supervisor harness handshake: %w", err)
	}
	return nil
}

func (d *AgyACPDriver) launch(env []string) (*acpProc, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrDriverClosed
	}
	if d.proc != nil {
		return nil, ErrAlreadyRunning
	}
	argv := append([]string(nil), d.cfg.Command...)
	if len(argv) == 0 {
		argv = append(argv, config.DefaultSupervisorCommandFor(config.SupervisorHarnessAgy)...)
	}
	childEnv, secrets := harnessEnv(env, d.cfg.StateFile, d.cfg.TrimHighTokens, d.cfg.TrimTargetTokens)
	if d.cfg.PassEnv && env != nil {
		childEnv, secrets = slices.Clone(env), nil
	}
	mcpServers, mcpSecrets := acpMCPServers(d.cfg.MCPServers, env)
	secrets = append(secrets, mcpSecrets...)

	// Not CommandContext: the child outlives ctx and is stopped by Close.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = childEnv
	cmd.Dir = d.cfg.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = harnessWaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("supervisor harness stdin: %w", err)
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	ring := &stderrRing{max: harnessStderrRingBytes, secrets: secrets}
	cmd.Stderr = ring
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start supervisor harness %q: %w", argv[0], err)
	}
	p := &acpProc{
		cmd: cmd, stdin: stdin, stderr: ring, pending: map[int64]chan acpResult{}, exited: make(chan struct{}), starting: true,
		mcpServers: mcpServers,
	}
	d.proc = p
	d.lastStderr = ring
	d.resetTurnLocked()
	d.sessionID = ""
	d.pump.start()
	d.runs.Add(1)
	go d.run(p, pr, pw)
	return p, nil
}

func (d *AgyACPDriver) handshake(ctx context.Context, p *acpProc) error {
	if _, err := d.call(ctx, p, "initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "lotan-supervisor", "version": "1"},
	}); err != nil {
		return err
	}
	return d.openSession(ctx, p)
}

// openSession creates a session (applying the model) and makes it current.
func (d *AgyACPDriver) openSession(ctx context.Context, p *acpProc) error {
	cwd := d.cfg.Dir
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("session cwd: %w", err)
		}
		cwd = wd
	}
	params := map[string]any{"cwd": cwd, "mcpServers": p.mcpServers}
	if d.cfg.SystemPromptAppend != "" {
		params["_meta"] = map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": d.cfg.SystemPromptAppend}}}
	}
	data, err := d.call(ctx, p, "session/new", params)
	if err != nil {
		return err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(data, &res); err != nil || res.SessionID == "" {
		return errors.New("agy acp: session/new returned no sessionId")
	}
	if d.cfg.Model != "" {
		if _, err := d.call(ctx, p, "session/set_model", map[string]any{"sessionId": res.SessionID, "modelId": d.cfg.Model}); err != nil {
			return err
		}
	}
	d.mu.Lock()
	if d.proc == p {
		d.sessionID = res.SessionID
	}
	d.mu.Unlock()
	return nil
}

// run reads the child's stdout until it ends, reaps the child and settles
// everything waiting on it.
func (d *AgyACPDriver) run(p *acpProc, pr *io.PipeReader, pw *io.PipeWriter) {
	defer d.runs.Done()
	read := make(chan struct{})
	go func() {
		defer close(read)
		d.readLoop(p, pr)
	}()
	waitErr := p.cmd.Wait()
	_ = pw.Close()
	<-read

	exitMsg := "supervisor harness exited"
	if waitErr != nil {
		exitMsg += ": " + waitErr.Error()
	}
	if tail := p.stderr.tail(harnessExitStderrTailBytes); tail != "" {
		exitMsg += "; stderr: " + tail
	}
	exitErr := fmt.Errorf("%w (%s)", ErrNotRunning, exitMsg)

	d.mu.Lock()
	if d.proc == p {
		d.proc = nil
		d.sessionID = ""
		d.resetTurnLocked()
	}
	pending := p.pending
	p.pending = nil
	quiet := p.closing || p.starting
	d.mu.Unlock()
	for _, ch := range pending {
		ch <- acpResult{err: exitErr}
	}
	close(p.exited)
	if !quiet {
		d.pump.emit(DriverEvent{Kind: EventProcessExit, Timestamp: time.Now(), Err: exitMsg})
	}
}

// resetTurnLocked drops every turn and tool record, releasing Abort waiters.
func (d *AgyACPDriver) resetTurnLocked() {
	d.turnSeq++
	d.turnActive = false
	d.aborting = false
	d.turnQueue = nil
	d.turnText.Reset()
	if d.idle != nil {
		close(d.idle)
		d.idle = nil
	}
	d.tools = map[string]string{}
	d.subagents = map[string]bool{}
}

// readLoop splits stdout on LF only (JSON strings may hold U+2028/U+2029)
// and dispatches each message.
func (d *AgyACPDriver) readLoop(p *acpProc, r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(bytes.TrimSpace(line)) > 0 {
			d.dispatch(p, line)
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

func (d *AgyACPDriver) dispatch(p *acpProc, line []byte) {
	var msg acpMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return // stdout is protocol-only; an unparseable line is skipped
	}
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		d.answerServerRequest(p, msg)
	case msg.Method == "session/update":
		d.sessionUpdate(msg.Params)
	case msg.Method == "" && hasID:
		d.settle(p, msg)
	}
}

// answerServerRequest replies off the reader goroutine, so a child that is
// itself blocked writing stdout can never deadlock the reply.
func (d *AgyACPDriver) answerServerRequest(p *acpProc, msg acpMessage) {
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if msg.Method == "session/request_permission" {
		reply["result"] = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	} else {
		reply["error"] = map[string]any{"code": acpMethodNotFound, "message": "method not supported by lotan supervisor: " + msg.Method}
	}
	go func() { _ = d.send(p, reply) }()
}

func (d *AgyACPDriver) settle(p *acpProc, msg acpMessage) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	d.mu.Lock()
	ch, ok := p.pending[id]
	delete(p.pending, id)
	d.mu.Unlock()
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

func (d *AgyACPDriver) sessionUpdate(raw json.RawMessage) {
	var u acpUpdate
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	up := u.Update
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if u.SessionID != "" && u.SessionID != d.sessionID {
		return // a closed session's late update
	}
	switch up.SessionUpdate {
	case "agent_message_chunk":
		var c struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(up.Content, &c) == nil && c.Type == "text" && c.Text != "" {
			d.turnText.WriteString(c.Text)
			d.pump.emit(DriverEvent{Kind: EventTextDelta, Timestamp: now, Text: c.Text})
		}
	case "tool_call":
		name := acpToolName(up.Meta, up.Title, up.Kind)
		d.tools[up.ToolCallID] = name
		d.pump.emit(DriverEvent{Kind: EventToolStart, Timestamp: now, ToolName: name})
		if name == agySubagentToolName || up.Kind == agySubagentKind {
			d.subagents[up.ToolCallID] = true
			d.pump.emit(agySubagentEvent(up.ToolCallID, "running", now))
		}
		d.toolStatusLocked(up.ToolCallID, up.Status, up.Content, now)
	case "tool_call_update":
		d.toolStatusLocked(up.ToolCallID, up.Status, up.Content, now)
	case "usage_update":
		if up.Used != nil && *up.Used >= 0 {
			d.pump.emit(DriverEvent{Kind: EventContextStats, Timestamp: now, Context: &ContextMeter{
				EstimatedTokens:  *up.Used,
				TrimHighTokens:   d.cfg.TrimHighTokens,
				TrimTargetTokens: d.cfg.TrimTargetTokens,
			}})
		}
	}
}

// toolStatusLocked ends a started tool call on a terminal status.
func (d *AgyACPDriver) toolStatusLocked(id, status string, content json.RawMessage, now time.Time) {
	name, ok := d.tools[id]
	if !ok {
		return
	}
	ev := DriverEvent{Kind: EventToolEnd, Timestamp: now, ToolName: name}
	sub := "completed"
	switch status {
	case "completed":
	case "failed", "cancelled":
		ev.Err = cmp.Or(acpContentText(content), "tool "+status)
		sub = "failed"
	default:
		return
	}
	delete(d.tools, id)
	d.pump.emit(ev)
	if d.subagents[id] {
		delete(d.subagents, id)
		d.pump.emit(agySubagentEvent(id, sub, now))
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

func agySubagentEvent(id, status string, now time.Time) DriverEvent {
	return DriverEvent{
		Kind:         EventSubagentState,
		Timestamp:    now,
		ToolName:     agySubagentToolName,
		SubagentID:   id,
		SubagentInfo: &SubagentRecord{ID: id, Kind: agySubagentToolName, Status: status, StartedAt: now},
	}
}

// send writes one JSON-RPC message to p's stdin.
func (d *AgyACPDriver) send(p *acpProc, msg map[string]any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	d.write.Lock()
	defer d.write.Unlock()
	_, err = p.stdin.Write(b)
	return err
}

// registerLocked reserves a request id on p; d.mu must be held.
func (d *AgyACPDriver) registerLocked(p *acpProc) (int64, chan acpResult, error) {
	if d.closed {
		return 0, nil, ErrDriverClosed
	}
	if p == nil || d.proc != p || p.pending == nil {
		return 0, nil, ErrNotRunning
	}
	d.nextID++
	ch := make(chan acpResult, 1)
	p.pending[d.nextID] = ch
	return d.nextID, ch, nil
}

// request writes a registered request; a failed write is ErrNotRunning (or
// the exit that already settled it).
func (d *AgyACPDriver) request(p *acpProc, id int64, ch chan acpResult, method string, params any) error {
	err := d.send(p, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err == nil {
		return nil
	}
	d.forget(p, id)
	select {
	case res := <-ch:
		return res.err
	default:
	}
	return fmt.Errorf("%w: write %s: %v", ErrNotRunning, method, err)
}

// call sends a request to p and waits for its response.
func (d *AgyACPDriver) call(ctx context.Context, p *acpProc, method string, params any) (json.RawMessage, error) {
	d.mu.Lock()
	id, ch, err := d.registerLocked(p)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := d.request(p, id, ch, method, params); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		return res.data, res.err
	case <-ctx.Done():
		d.forget(p, id)
		return nil, ctx.Err()
	}
}

func (d *AgyACPDriver) forget(p *acpProc, id int64) {
	d.mu.Lock()
	if p.pending != nil {
		delete(p.pending, id)
	}
	d.mu.Unlock()
}

// Prompt implements HarnessDriver. It returns once the prompt is sent or
// queued, never waiting for the turn.
func (d *AgyACPDriver) Prompt(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDriverClosed
	}
	p := d.proc
	if p == nil || d.sessionID == "" {
		d.mu.Unlock()
		return ErrNotRunning
	}
	if d.turnActive {
		d.turnQueue = append(d.turnQueue, text)
		d.mu.Unlock()
		return nil
	}
	d.turnActive = true
	d.aborting = false
	d.turnText.Reset()
	d.idle = make(chan struct{})
	d.pump.emit(DriverEvent{Kind: EventAgentStart, Timestamp: time.Now()})
	return d.dispatchTurnLocked(p, text)
}

// dispatchTurnLocked sends text as the active turn's session/prompt and
// awaits its response in the background. d.mu must be held; it is released.
func (d *AgyACPDriver) dispatchTurnLocked(p *acpProc, text string) error {
	d.turnSeq++
	seq, sid := d.turnSeq, d.sessionID
	id, ch, err := d.registerLocked(p)
	if err != nil {
		d.mu.Unlock()
		return err
	}
	// Added under d.mu, which Close takes to set closed before turns.Wait.
	d.turns.Add(1)
	d.mu.Unlock()
	go d.awaitTurn(p, seq, ch)
	// On a failed write the request stays pending: the dying child's exit
	// settles it.
	if err := d.send(p, map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/prompt", "params": map[string]any{
		"sessionId": sid,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	}}); err != nil {
		return fmt.Errorf("%w: write session/prompt: %v", ErrNotRunning, err)
	}
	// An Abort that began before this prompt reached stdin may have sent its
	// session/cancel first; cancel again so this turn does not run uncancelled.
	d.mu.Lock()
	recancel := d.aborting && d.proc == p && d.turnSeq == seq
	d.mu.Unlock()
	if recancel {
		_ = d.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sid}})
	}
	return nil
}

// awaitTurn ends the turn seq when its session/prompt response arrives,
// dispatching the next queued prompt at once when there is one.
func (d *AgyACPDriver) awaitTurn(p *acpProc, seq uint64, ch chan acpResult) {
	defer d.turns.Done()
	res := <-ch
	now := time.Now()
	d.mu.Lock()
	if d.proc != p || d.turnSeq != seq {
		d.mu.Unlock() // the child exited or the session was replaced
		return
	}
	ev := DriverEvent{Kind: EventMessageEnd, Timestamp: now, Text: d.turnText.String()}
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
	d.pump.emit(ev)
	d.turnText.Reset()
	if len(d.turnQueue) == 0 || d.sessionID == "" || d.aborting {
		// The turn ends. Abort dropped the queue it saw, so anything queued
		// since then starts a fresh turn rather than being lost.
		d.turnActive = false
		d.aborting = false
		if d.idle != nil {
			close(d.idle)
			d.idle = nil
		}
		d.pump.emit(DriverEvent{Kind: EventAgentEnd, Timestamp: now})
		if len(d.turnQueue) == 0 || d.sessionID == "" {
			d.turnQueue = nil
			d.mu.Unlock()
			return
		}
		d.turnActive = true
		d.idle = make(chan struct{})
		d.pump.emit(DriverEvent{Kind: EventAgentStart, Timestamp: now})
	}
	next := d.turnQueue[0]
	d.turnQueue = d.turnQueue[1:]
	_ = d.dispatchTurnLocked(p, next) // a failed write surfaces as the exit
}

// Steer implements HarnessDriver. ACP has no mid-turn input, so steering
// text queues as the immediate follow-up of the active turn (or starts one),
// leaving in-flight tool calls and subagents undisturbed.
func (d *AgyACPDriver) Steer(ctx context.Context, text string) error {
	return d.Prompt(ctx, text)
}

// Abort implements HarnessDriver: it drops queued prompts, sends
// session/cancel and waits until the turn ends.
func (d *AgyACPDriver) Abort(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDriverClosed
	}
	p := d.proc
	if p == nil {
		d.mu.Unlock()
		return ErrNotRunning
	}
	d.turnQueue = nil
	if !d.turnActive {
		d.aborting = false
		d.mu.Unlock()
		return nil
	}
	d.aborting = true
	idle, sid := d.idle, d.sessionID
	d.mu.Unlock()
	if err := d.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sid}}); err != nil {
		return fmt.Errorf("%w: write session/cancel: %v", ErrNotRunning, err)
	}
	select {
	case <-idle:
		// run() also releases idle when the child exits, before p.exited.
		d.mu.Lock()
		gone := d.proc != p
		d.mu.Unlock()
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

// NewSession implements HarnessDriver: it closes the current session
// (best effort), opens a fresh one with the model applied and prompts it
// with bootstrapPrompt. A turn still active is cancelled and ended.
func (d *AgyACPDriver) NewSession(ctx context.Context, bootstrapPrompt string) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDriverClosed
	}
	p := d.proc
	if p == nil {
		d.mu.Unlock()
		return ErrNotRunning
	}
	old, wasActive := d.sessionID, d.turnActive
	d.sessionID = ""
	d.resetTurnLocked()
	if wasActive {
		d.pump.emit(DriverEvent{Kind: EventAgentEnd, Timestamp: time.Now()})
	}
	d.mu.Unlock()
	if old != "" {
		if wasActive {
			_ = d.send(p, map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": old}})
		}
		// The server may already have dropped the session: only a dead
		// child or ctx stops the switch.
		if _, err := d.call(ctx, p, "session/close", map[string]any{"sessionId": old}); err != nil &&
			(errors.Is(err, ErrNotRunning) || errors.Is(err, ErrDriverClosed) || ctx.Err() != nil) {
			return err
		}
	}
	if err := d.openSession(ctx, p); err != nil {
		return err
	}
	if bootstrapPrompt == "" {
		return nil
	}
	return d.Prompt(ctx, bootstrapPrompt)
}

// TrimContext implements HarnessDriver. agy has no on-demand trim; the runner
// recycles the session above the high watermark instead.
func (d *AgyACPDriver) TrimContext(context.Context) error {
	return ErrTrimUnsupported
}

// Close implements HarnessDriver: it closes the child's stdin, waits for the
// exit until ctx ends, then kills the child's process group. Events() is
// closed once the child is reaped. Close is idempotent.
func (d *AgyACPDriver) Close(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.pump.halt()
	p := d.proc
	if p != nil {
		p.closing = true
	}
	d.mu.Unlock()

	var err error
	if p != nil {
		d.write.Lock()
		_ = p.stdin.Close()
		d.write.Unlock()
		select {
		case <-p.exited:
		case <-ctx.Done():
			if pid := p.cmd.Process.Pid; pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
			<-p.exited
			err = fmt.Errorf("supervisor harness killed after graceful shutdown timed out: %w", ctx.Err())
		}
	}
	d.runs.Wait()
	d.turns.Wait()
	d.pump.finish()
	return err
}

// eventPump queues events between a driver's reader and Events(), so the
// reader never blocks on a consumer that has stopped draining.
type eventPump struct {
	out   chan DriverEvent
	done  chan struct{} // closed by halt
	wake  chan struct{} // cap 1: the queue went non-empty
	mu    sync.Mutex
	queue []DriverEvent
	// stopped is non-nil once the pump goroutine runs; closed when it exits.
	stopped chan struct{}
}

func newEventPump(buffer int) *eventPump {
	return &eventPump{out: make(chan DriverEvent, buffer), done: make(chan struct{}), wake: make(chan struct{}, 1)}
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
func (q *eventPump) emit(ev DriverEvent) {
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

// acpMCPServers is the ACP session/new mcpServers list for servers, with each
// env_from and headers_from value read from env (the current environment
// when nil); a host variable that is unset or empty is left out. It also
// returns the resolved values, for stderr redaction. Never nil.
func acpMCPServers(servers []config.SupervisorMCPServer, env []string) (out []any, secrets []string) {
	out = []any{}
	if len(servers) == 0 {
		return out, nil
	}
	if env == nil {
		env = os.Environ()
	}
	host := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			host[k] = v
		}
	}
	pairs := func(literal, from map[string]string) []any {
		list := []any{}
		for _, k := range slices.Sorted(maps.Keys(literal)) {
			list = append(list, map[string]any{"name": k, "value": literal[k]})
		}
		for _, k := range slices.Sorted(maps.Keys(from)) {
			v := host[from[k]]
			if v == "" {
				continue
			}
			if len(v) >= minRedactedSecretValueSz {
				secrets = append(secrets, v)
			}
			list = append(list, map[string]any{"name": k, "value": v})
		}
		return list
	}
	for _, m := range servers {
		switch m.Type {
		case config.SupervisorMCPTypeStdio:
			out = append(out, map[string]any{
				"name": m.Name, "command": m.Command, "args": append([]string{}, m.Args...), "env": pairs(m.Env, m.EnvFrom),
			})
		case config.SupervisorMCPTypeHTTP, config.SupervisorMCPTypeSSE:
			out = append(out, map[string]any{
				"type": m.Type, "name": m.Name, "url": m.URL, "headers": pairs(nil, m.HeadersFrom),
			})
		}
	}
	return out, secrets
}
