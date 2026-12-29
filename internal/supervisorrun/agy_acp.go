package supervisorrun

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/agyacp"
	"github.com/tehomio/lotan/internal/config"
)

const (
	defaultAgyEventBuffer = 256
	agySubagentToolName   = "invoke_subagent"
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
	// variable is added.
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

// AgyACPDriver is the HarnessDriver for `agy acp`, adapting *agyacp.Client
// with supervisor runtime environment preparation, MCP server secret
// resolution, and DriverEvent translation.
type AgyACPDriver struct {
	cfg      AgyACPConfig
	pump     *eventPump
	forwards sync.WaitGroup

	mu            sync.Mutex
	closed        bool
	starting      bool
	pendingClient *agyacp.Client
	client        *agyacp.Client
	lastClient    *agyacp.Client
}

// NewAgyACPDriver returns an unstarted driver.
func NewAgyACPDriver(cfg AgyACPConfig) *AgyACPDriver {
	return &AgyACPDriver{
		cfg:  cfg,
		pump: newEventPump(cmp.Or(max(cfg.EventBuffer, 0), defaultAgyEventBuffer)),
	}
}

var _ HarnessDriver = (*AgyACPDriver)(nil)

// Events implements HarnessDriver.
func (d *AgyACPDriver) Events() <-chan DriverEvent { return d.pump.out }

// ActiveTurn reports whether a session/prompt (or its queued follow-ups) is
// in flight, for the recycle gate.
func (d *AgyACPDriver) ActiveTurn() bool {
	d.mu.Lock()
	c := d.client
	d.mu.Unlock()
	if c == nil {
		return false
	}
	return c.ActiveTurn()
}

// Stderr is the scrubbed tail of the most recent child's stderr.
func (d *AgyACPDriver) Stderr() string {
	d.mu.Lock()
	c := d.lastClient
	d.mu.Unlock()
	if c == nil {
		return ""
	}
	return c.Stderr()
}

// Start implements HarnessDriver: it launches the child and completes the
// ACP handshake within ctx. A failed handshake stops the child (without
// EventProcessExit) and returns the error; Start may be called again.
func (d *AgyACPDriver) Start(ctx context.Context, env []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrDriverClosed
	}
	if d.starting || (d.client != nil && d.client.PID() > 0) {
		d.mu.Unlock()
		return ErrAlreadyRunning
	}
	old := d.client
	d.client = nil
	d.starting = true
	d.mu.Unlock()

	if old != nil {
		_ = old.Close(ctx)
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

	c := agyacp.New(agyacp.Config{
		Argv:               argv,
		Dir:                d.cfg.Dir,
		Env:                childEnv,
		Model:              d.cfg.Model,
		SystemPromptAppend: d.cfg.SystemPromptAppend,
		MCPServers:         mcpServers,
		ClientName:         "lotan-supervisor",
		ClientVersion:      "1",
		ProcessGroup:       true,
		StderrSecrets:      secrets,
		EventBuffer:        d.cfg.EventBuffer,
		WaitDelay:          harnessWaitDelay,
	})

	d.mu.Lock()
	if d.closed {
		d.starting = false
		d.mu.Unlock()
		_ = c.Close(context.Background())
		return ErrDriverClosed
	}
	d.pendingClient = c
	d.mu.Unlock()

	if err := c.Start(ctx); err != nil {
		_ = c.Close(context.Background())
		d.mu.Lock()
		if d.pendingClient == c {
			d.pendingClient = nil
		}
		d.lastClient = c
		d.starting = false
		closed := d.closed
		d.mu.Unlock()
		if closed {
			return ErrDriverClosed
		}
		return fmt.Errorf("supervisor harness handshake: %w", mapACPError(err))
	}

	d.mu.Lock()
	if d.pendingClient == c {
		d.pendingClient = nil
	}
	if d.closed {
		d.starting = false
		d.mu.Unlock()
		_ = c.Close(context.Background())
		return ErrDriverClosed
	}
	d.client = c
	d.lastClient = c
	d.starting = false
	d.pump.start()
	d.forwards.Add(1)
	go d.forward(c)
	d.mu.Unlock()
	return nil
}

func (d *AgyACPDriver) forward(c *agyacp.Client) {
	defer d.forwards.Done()
	for ev := range c.Events() {
		d.pump.emit(d.mapEvent(ev))
	}
}

func (d *AgyACPDriver) mapEvent(ev agyacp.Event) DriverEvent {
	out := DriverEvent{
		Kind:       DriverEventKind(ev.Kind),
		Timestamp:  ev.Timestamp,
		Text:       ev.Text,
		ToolName:   ev.ToolName,
		SubagentID: ev.SubagentID,
		Err:        ev.Err,
	}
	switch ev.Kind {
	case agyacp.EventContextStats:
		out.Context = &ContextMeter{
			EstimatedTokens:  ev.ContextUsedTokens,
			TrimHighTokens:   d.cfg.TrimHighTokens,
			TrimTargetTokens: d.cfg.TrimTargetTokens,
		}
	case agyacp.EventSubagentState:
		out.SubagentInfo = &SubagentRecord{
			ID:        ev.SubagentID,
			Kind:      cmp.Or(ev.ToolName, agySubagentToolName),
			Status:    ev.SubagentStatus,
			StartedAt: ev.Timestamp,
		}
	}
	return out
}

func (d *AgyACPDriver) activeClient() (*agyacp.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, ErrDriverClosed
	}
	if d.client == nil {
		return nil, ErrNotRunning
	}
	return d.client, nil
}

func mapACPError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, agyacp.ErrNotRunning):
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	case errors.Is(err, agyacp.ErrAlreadyRunning):
		return fmt.Errorf("%w: %v", ErrAlreadyRunning, err)
	case errors.Is(err, agyacp.ErrClosed):
		return fmt.Errorf("%w: %v", ErrDriverClosed, err)
	default:
		return err
	}
}

// Prompt implements HarnessDriver. It returns once the prompt is sent or
// queued, never waiting for the turn.
func (d *AgyACPDriver) Prompt(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := d.activeClient()
	if err != nil {
		return err
	}
	return mapACPError(c.Prompt(ctx, text))
}

// Steer implements HarnessDriver. ACP has no mid-turn input, so steering
// text queues as the immediate follow-up of the active turn (or starts one),
// leaving in-flight tool calls and subagents undisturbed.
func (d *AgyACPDriver) Steer(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := d.activeClient()
	if err != nil {
		return err
	}
	return mapACPError(c.Steer(ctx, text))
}

// Abort implements HarnessDriver: it drops queued prompts, sends
// session/cancel and waits until the turn ends.
func (d *AgyACPDriver) Abort(ctx context.Context) error {
	c, err := d.activeClient()
	if err != nil {
		return err
	}
	return mapACPError(c.Abort(ctx))
}

// NewSession implements HarnessDriver: it closes the current session
// (best effort), opens a fresh one with the model applied and prompts it
// with bootstrapPrompt. A turn still active is cancelled and ended.
func (d *AgyACPDriver) NewSession(ctx context.Context, bootstrapPrompt string) error {
	c, err := d.activeClient()
	if err != nil {
		return err
	}
	return mapACPError(c.NewSession(ctx, bootstrapPrompt))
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
	c := d.client
	d.client = nil
	pending := d.pendingClient
	d.pendingClient = nil
	d.mu.Unlock()

	var err error
	if c != nil {
		err = c.Close(ctx)
	}
	if pending != nil && pending != c {
		if perr := pending.Close(ctx); err == nil {
			err = perr
		}
	}
	d.forwards.Wait()
	d.pump.finish()
	return err
}

// eventPump queues events between the forwarder and Events(), so the
// forwarder never blocks on a consumer that has stopped draining.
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
