package supervisorrun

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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// Environment the Pi subprocess receives; read by the Lotan Pi extension
// (.lotan/harness/lotan/src/supervisor-context.ts).
const (
	EnvSupervisorRuntime     = "LOTAN_SUPERVISOR_RUNTIME"
	EnvSupervisorStateFile   = "LOTAN_SUPERVISOR_STATE_FILE"
	EnvSupervisorTrimHigh    = "LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS"
	EnvSupervisorTrimTarget  = "LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS"
	defaultPiEventBuffer     = 256
	piStderrRingBytes        = 64 << 10
	piExitStderrTailBytes    = 1 << 10
	piWaitDelay              = 2 * time.Second
	subagentToolName         = "subagent"
	piFollowUpBehavior       = "followUp"
	minRedactedSecretValueSz = 8
)

// defaultPiCommand is the harness argv when none is configured.
var defaultPiCommand = []string{"pi", "--mode", "rpc"}

// PiRPCConfig configures a PiRPCDriver.
type PiRPCConfig struct {
	// Command is the harness argv (default pi --mode rpc).
	Command []string
	// Model, when set, is passed as --model.
	Model string
	// Dir is the working directory ("" inherits the runner's).
	Dir string
	// StateFile is exported as LOTAN_SUPERVISOR_STATE_FILE when set.
	StateFile string
	// TrimHighTokens / TrimTargetTokens are exported as the trim watermarks
	// when positive, and reported in EventContextStats.
	TrimHighTokens   int
	TrimTargetTokens int
	// EventBuffer sizes the Events() channel (default 256). A consumer that
	// falls behind never stalls command responses: events queue in an
	// internal pump (text deltas are dropped past maxQueuedEvents).
	EventBuffer int
}

// PiRPCConfigFromRuntime is the driver configuration for [supervisor.runtime]
// with the runtime state file under home.
func PiRPCConfigFromRuntime(rt config.SupervisorRuntime, home string) PiRPCConfig {
	return PiRPCConfig{
		Command:          rt.Command,
		Model:            rt.Model,
		StateFile:        config.SupervisorRuntimeStatePath(home),
		TrimHighTokens:   rt.TrimHighTokens,
		TrimTargetTokens: rt.TrimTargetTokens,
	}
}

// PiState is the subset of Pi's get_state response the runner uses.
type PiState struct {
	IsStreaming         bool   `json:"isStreaming"`
	IsCompacting        bool   `json:"isCompacting"`
	SessionID           string `json:"sessionId"`
	SessionFile         string `json:"sessionFile"`
	SessionName         string `json:"sessionName"`
	MessageCount        int    `json:"messageCount"`
	PendingMessageCount int    `json:"pendingMessageCount"`
}

// PiRPCDriver is the HarnessDriver for `pi --mode rpc`: JSONL commands on
// the child's stdin, responses and session events on its stdout
// (Pi docs/rpc.md, rpc-commands.md, json.md).
//
// Commands carry a driver-unique id and are correlated with their response
// by it. Session events become DriverEvents. Extension dialogs (select,
// confirm, input, editor) are answered cancelled at once, since nothing can
// answer them interactively and an unanswered dialog would stall Pi. When the
// child exits without Close, in-flight commands fail with ErrNotRunning and
// EventProcessExit is emitted; Start may then launch a fresh child.
type PiRPCDriver struct {
	cfg    PiRPCConfig
	events chan DriverEvent
	done   chan struct{} // closed by Close
	// queue holds events between the stdout reader and Events(), so a
	// response is never stuck behind a consumer that has stopped draining.
	qmu      sync.Mutex
	queue    []DriverEvent
	wake     chan struct{} // cap 1: the queue went non-empty
	pumpDone chan struct{} // non-nil once the pump runs; closed when it exits
	runs     sync.WaitGroup
	write    sync.Mutex // serializes stdin records

	mu         sync.Mutex
	closed     bool
	proc       *piProc
	nextID     uint64
	activeTurn bool
	lastStderr *stderrRing
}

type piProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	stderr  *stderrRing
	pending map[string]chan piResult // nil once the process is finalized
	exited  chan struct{}
	closing bool
}

type piResult struct {
	data json.RawMessage
	err  error
}

// NewPiRPCDriver returns an unstarted driver.
func NewPiRPCDriver(cfg PiRPCConfig) *PiRPCDriver {
	n := cfg.EventBuffer
	if n <= 0 {
		n = defaultPiEventBuffer
	}
	return &PiRPCDriver{cfg: cfg, events: make(chan DriverEvent, n), done: make(chan struct{}), wake: make(chan struct{}, 1)}
}

var _ HarnessDriver = (*PiRPCDriver)(nil)

// Events implements HarnessDriver.
func (d *PiRPCDriver) Events() <-chan DriverEvent { return d.events }

// ActiveTurn reports whether Pi is in a run (agent_start seen, agent_settled
// not yet), for the recycle gate.
func (d *PiRPCDriver) ActiveTurn() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.activeTurn
}

// Stderr is the scrubbed tail of the most recent child's stderr.
func (d *PiRPCDriver) Stderr() string {
	d.mu.Lock()
	r := d.lastStderr
	d.mu.Unlock()
	if r == nil {
		return ""
	}
	return r.tail(piStderrRingBytes)
}

// Start implements HarnessDriver. ctx bounds only the launch: the child runs
// until it exits or Close stops it.
func (d *PiRPCDriver) Start(ctx context.Context, env []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrDriverClosed
	}
	if d.proc != nil {
		return ErrAlreadyRunning
	}
	argv := append([]string(nil), d.cfg.Command...)
	if len(argv) == 0 {
		argv = append(argv, defaultPiCommand...)
	}
	if d.cfg.Model != "" {
		argv = append(argv, "--model", d.cfg.Model)
	}
	childEnv, secrets := piEnv(env, d.cfg)

	// Not CommandContext: the child outlives ctx and is stopped by Close.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = childEnv
	cmd.Dir = d.cfg.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = piWaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("supervisor harness stdin: %w", err)
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	ring := &stderrRing{max: piStderrRingBytes, secrets: secrets}
	cmd.Stderr = ring
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start supervisor harness %q: %w", argv[0], err)
	}
	p := &piProc{cmd: cmd, stdin: stdin, stderr: ring, pending: map[string]chan piResult{}, exited: make(chan struct{})}
	d.proc = p
	d.activeTurn = false
	d.lastStderr = ring
	if d.pumpDone == nil {
		d.pumpDone = make(chan struct{})
		go d.pump(d.pumpDone)
	}
	d.runs.Add(1)
	go d.run(p, pr, pw)
	return nil
}

// run reads the child's stdout until it ends, reaps the child and settles
// everything waiting on it.
func (d *PiRPCDriver) run(p *piProc, pr *io.PipeReader, pw *io.PipeWriter) {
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
	if tail := p.stderr.tail(piExitStderrTailBytes); tail != "" {
		exitMsg += "; stderr: " + tail
	}
	exitErr := fmt.Errorf("%w (%s)", ErrNotRunning, exitMsg)

	d.mu.Lock()
	if d.proc == p {
		d.proc = nil
		d.activeTurn = false
	}
	pending := p.pending
	p.pending = nil
	closing := p.closing
	d.mu.Unlock()
	for _, ch := range pending {
		ch <- piResult{err: exitErr}
	}
	close(p.exited)
	if !closing {
		d.emit(DriverEvent{Kind: EventProcessExit, Timestamp: time.Now(), Err: exitMsg})
	}
}

// readLoop splits stdout on LF only (Pi strings may hold U+2028/U+2029) and
// dispatches each record.
func (d *PiRPCDriver) readLoop(p *piProc, r io.Reader) {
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

type piRecord struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
	Method  string          `json:"method"`

	AssistantMessageEvent *struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
	Message    *piMessage      `json:"message"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	IsError    bool            `json:"isError"`
	Result     json.RawMessage `json:"result"`
}

type piMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Usage        *struct {
		Input       int `json:"input"`
		Output      int `json:"output"`
		CacheRead   int `json:"cacheRead"`
		CacheWrite  int `json:"cacheWrite"`
		TotalTokens int `json:"totalTokens"`
	} `json:"usage"`
}

func (d *PiRPCDriver) dispatch(p *piProc, line []byte) {
	var rec piRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return // stdout is protocol-only; an unparseable line is skipped
	}
	now := time.Now()
	switch rec.Type {
	case "response":
		d.settle(p, rec)
	case "extension_ui_request":
		switch rec.Method {
		case "select", "confirm", "input", "editor":
			id := rec.ID
			go func() {
				_ = d.send(p, map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true})
			}()
		}
	case "agent_start":
		d.setActive(true)
		d.emit(DriverEvent{Kind: EventAgentStart, Timestamp: now})
	case "agent_settled":
		// agent_end closes only one low-level run (retries and queued
		// messages may follow); agent_settled is the end of the turn.
		d.setActive(false)
		d.emit(DriverEvent{Kind: EventAgentEnd, Timestamp: now})
	case "message_update":
		if ev := rec.AssistantMessageEvent; ev != nil && ev.Type == "text_delta" && ev.Delta != "" {
			d.emit(DriverEvent{Kind: EventTextDelta, Timestamp: now, Text: ev.Delta})
		}
	case "message_end":
		d.messageEnd(rec.Message, now)
	case "tool_execution_start":
		d.emit(DriverEvent{Kind: EventToolStart, Timestamp: now, ToolName: rec.ToolName})
		if rec.ToolName == subagentToolName {
			d.emit(subagentEvent(rec.ToolCallID, "running", now))
		}
	case "tool_execution_end":
		ev := DriverEvent{Kind: EventToolEnd, Timestamp: now, ToolName: rec.ToolName}
		status := "completed"
		if rec.IsError {
			ev.Err = toolErrorText(rec.Result)
			status = "failed"
		}
		d.emit(ev)
		if rec.ToolName == subagentToolName {
			d.emit(subagentEvent(rec.ToolCallID, status, now))
		}
	}
}

func subagentEvent(id, status string, now time.Time) DriverEvent {
	return DriverEvent{
		Kind:         EventSubagentState,
		Timestamp:    now,
		ToolName:     subagentToolName,
		SubagentID:   id,
		SubagentInfo: &SubagentRecord{ID: id, Kind: subagentToolName, Status: status, StartedAt: now},
	}
}

func (d *PiRPCDriver) messageEnd(m *piMessage, now time.Time) {
	if m == nil || m.Role != "assistant" {
		return
	}
	ev := DriverEvent{Kind: EventMessageEnd, Timestamp: now, Text: messageText(m.Content)}
	if m.StopReason == "error" {
		ev.Err = m.ErrorMessage
		if ev.Err == "" {
			ev.Err = "assistant message ended in error"
		}
	}
	d.emit(ev)
	if u := m.Usage; u != nil {
		total := u.TotalTokens
		if total <= 0 {
			total = u.Input + u.Output + u.CacheRead + u.CacheWrite
		}
		if total > 0 {
			d.emit(DriverEvent{Kind: EventContextStats, Timestamp: now, Context: &ContextMeter{
				EstimatedTokens:  total,
				TrimHighTokens:   d.cfg.TrimHighTokens,
				TrimTargetTokens: d.cfg.TrimTargetTokens,
			}})
		}
	}
}

// messageText joins the text blocks of a message's content.
func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

// toolErrorText is the text of a failed tool result.
func toolErrorText(raw json.RawMessage) string {
	var res struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &res) == nil {
		if t := messageText(res.Content); t != "" {
			return t
		}
	}
	return "tool failed"
}

func (d *PiRPCDriver) settle(p *piProc, rec piRecord) {
	if rec.ID == "" {
		return // parse errors carry no id
	}
	d.mu.Lock()
	ch, ok := p.pending[rec.ID]
	delete(p.pending, rec.ID)
	d.mu.Unlock()
	if !ok {
		return
	}
	if !rec.Success {
		msg := rec.Error
		if msg == "" {
			msg = "command failed"
		}
		ch <- piResult{err: fmt.Errorf("pi rpc: %s", msg)}
		return
	}
	ch <- piResult{data: rec.Data}
}

func (d *PiRPCDriver) setActive(v bool) {
	d.mu.Lock()
	d.activeTurn = v
	d.mu.Unlock()
}

// maxQueuedEvents bounds the pump queue; past it text deltas are dropped (the
// final message still arrives in message_end) so memory stays bounded.
const maxQueuedEvents = 1 << 14

// emit queues ev for Events() without ever blocking the stdout reader.
func (d *PiRPCDriver) emit(ev DriverEvent) {
	d.qmu.Lock()
	if ev.Kind != EventTextDelta || len(d.queue) < maxQueuedEvents {
		d.queue = append(d.queue, ev)
	}
	d.qmu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// pump moves queued events to Events() in order until Close.
func (d *PiRPCDriver) pump(done chan<- struct{}) {
	defer close(done)
	for {
		d.qmu.Lock()
		batch := d.queue
		d.queue = nil
		d.qmu.Unlock()
		if len(batch) == 0 {
			select {
			case <-d.wake:
				continue
			case <-d.done:
				return
			}
		}
		for _, ev := range batch {
			select {
			case d.events <- ev:
			case <-d.done:
				return
			}
		}
	}
}

// send writes one JSONL record to p's stdin.
func (d *PiRPCDriver) send(p *piProc, rec map[string]any) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	d.write.Lock()
	defer d.write.Unlock()
	_, err = p.stdin.Write(b)
	return err
}

// call sends command fields with a fresh id and waits for its response.
func (d *PiRPCDriver) call(ctx context.Context, fields map[string]any) (json.RawMessage, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, ErrDriverClosed
	}
	p := d.proc
	if p == nil || p.pending == nil {
		d.mu.Unlock()
		return nil, ErrNotRunning
	}
	d.nextID++
	id := "lotan-" + strconv.FormatUint(d.nextID, 10)
	ch := make(chan piResult, 1)
	p.pending[id] = ch
	d.mu.Unlock()

	fields["id"] = id
	if err := d.send(p, fields); err != nil {
		d.forget(p, id)
		select {
		case res := <-ch: // the exit already settled it
			return nil, res.err
		default:
		}
		return nil, fmt.Errorf("%w: write %s: %v", ErrNotRunning, fields["type"], err)
	}
	select {
	case res := <-ch:
		return res.data, res.err
	case <-ctx.Done():
		d.forget(p, id)
		return nil, ctx.Err()
	}
}

func (d *PiRPCDriver) forget(p *piProc, id string) {
	d.mu.Lock()
	if p.pending != nil {
		delete(p.pending, id)
	}
	d.mu.Unlock()
}

// Prompt implements HarnessDriver. The prompt always carries
// streamingBehavior followUp, so it queues instead of failing when a turn is
// active (Pi ignores the field otherwise).
func (d *PiRPCDriver) Prompt(ctx context.Context, text string) error {
	_, err := d.call(ctx, map[string]any{"type": "prompt", "message": text, "streamingBehavior": piFollowUpBehavior})
	return err
}

// Steer implements HarnessDriver.
func (d *PiRPCDriver) Steer(ctx context.Context, text string) error {
	_, err := d.call(ctx, map[string]any{"type": "steer", "message": text})
	return err
}

// Abort implements HarnessDriver.
func (d *PiRPCDriver) Abort(ctx context.Context) error {
	_, err := d.call(ctx, map[string]any{"type": "abort"})
	return err
}

// NewSession implements HarnessDriver. An extension that cancels the switch
// is an error.
func (d *PiRPCDriver) NewSession(ctx context.Context, bootstrapPrompt string) error {
	data, err := d.call(ctx, map[string]any{"type": "new_session"})
	if err != nil {
		return err
	}
	var res struct {
		Cancelled bool `json:"cancelled"`
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &res); err != nil {
			return fmt.Errorf("pi rpc new_session response: %w", err)
		}
	}
	if res.Cancelled {
		return errors.New("pi rpc: new_session cancelled by an extension")
	}
	if bootstrapPrompt == "" {
		return nil
	}
	return d.Prompt(ctx, bootstrapPrompt)
}

// GetState returns Pi's current session state.
func (d *PiRPCDriver) GetState(ctx context.Context) (PiState, error) {
	data, err := d.call(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return PiState{}, err
	}
	var st PiState
	if err := json.Unmarshal(data, &st); err != nil {
		return PiState{}, fmt.Errorf("pi rpc get_state response: %w", err)
	}
	return st, nil
}

// TrimContext implements HarnessDriver. Pi has no on-demand trim command and
// its compact command is cancelled by the Lotan extension; the extension's
// windowing trims on its own before the next LLM call above the high
// watermark, so this always returns ErrTrimUnsupported.
func (d *PiRPCDriver) TrimContext(context.Context) error {
	return ErrTrimUnsupported
}

// Close implements HarnessDriver: it closes the child's stdin (Pi's orderly
// shutdown), waits for the exit until ctx ends, then kills the child's
// process group. Events() is closed once the child is reaped. Close is
// idempotent.
func (d *PiRPCDriver) Close(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	close(d.done)
	p := d.proc
	if p != nil {
		p.closing = true
	}
	pumpDone := d.pumpDone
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
	if pumpDone != nil {
		<-pumpDone
	}
	close(d.events)
	return err
}

// piEnv is base (or the current environment) without Hub/Vault credentials
// and without caller values for the runtime variables, plus those variables.
// It also returns the removed credential values, for stderr redaction.
func piEnv(base []string, cfg PiRPCConfig) (env, secrets []string) {
	if base == nil {
		base = os.Environ()
	}
	for _, kv := range base {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case isCredentialEnv(name):
			if len(value) >= minRedactedSecretValueSz {
				secrets = append(secrets, value)
			}
			continue
		case name == EnvSupervisorRuntime, name == EnvSupervisorStateFile,
			name == EnvSupervisorTrimHigh, name == EnvSupervisorTrimTarget:
			continue
		}
		env = append(env, kv)
	}
	env = append(env, EnvSupervisorRuntime+"=1")
	if cfg.StateFile != "" {
		env = append(env, EnvSupervisorStateFile+"="+cfg.StateFile)
	}
	if cfg.TrimHighTokens > 0 {
		env = append(env, EnvSupervisorTrimHigh+"="+strconv.Itoa(cfg.TrimHighTokens))
	}
	if cfg.TrimTargetTokens > 0 {
		env = append(env, EnvSupervisorTrimTarget+"="+strconv.Itoa(cfg.TrimTargetTokens))
	}
	return env, secrets
}

// isCredentialEnv reports a Vault or Lotan (Hub) credential variable: a
// VAULT_* or LOTAN_* name mentioning TOKEN or SECRET (VAULT_TOKEN,
// LOTAN_SERVER_TOKEN_FILE, a hub bearer token, ...). Model-provider and forge
// credentials stay: the harness needs them to work.
func isCredentialEnv(name string) bool {
	u := strings.ToUpper(name)
	if !strings.HasPrefix(u, "VAULT_") && !strings.HasPrefix(u, "LOTAN_") {
		return false
	}
	return strings.Contains(u, "TOKEN") || strings.Contains(u, "SECRET")
}

// stderrRing keeps the last max bytes written; tail scrubs secrets.
type stderrRing struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	secrets []string
}

func (r *stderrRing) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, b...)
	if over := len(r.buf) - r.max; over > 0 {
		r.buf = append(r.buf[:0], r.buf[over:]...)
		// Drop the cut line so a half secret never survives redaction.
		if i := bytes.IndexByte(r.buf, '\n'); i >= 0 {
			r.buf = append(r.buf[:0], r.buf[i+1:]...)
		} else {
			r.buf = r.buf[:0]
		}
	}
	return len(b), nil
}

var (
	stderrUserinfoRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s@]*@`)
	stderrBearerRE   = regexp.MustCompile(`(?i)(bearer\s+)\S+`)
	stderrAssignRE   = regexp.MustCompile(`(?i)((?:token|secret|password|api[_-]?key)["']?\s*[:=]\s*["']?)[^\s"',;]+`)
)

// tail is the scrubbed last n bytes, trimmed of surrounding whitespace.
func (r *stderrRing) tail(n int) string {
	r.mu.Lock()
	s := string(r.buf)
	secrets := r.secrets
	r.mu.Unlock()
	for _, v := range secrets {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	s = stderrUserinfoRE.ReplaceAllString(s, "${1}[REDACTED]@")
	s = stderrBearerRE.ReplaceAllString(s, "${1}[REDACTED]")
	s = stderrAssignRE.ReplaceAllString(s, "${1}[REDACTED]")
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(s, ""))
}
