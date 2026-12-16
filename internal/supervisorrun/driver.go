package supervisorrun

import (
	"context"
	"errors"
	"time"
)

// DriverEventKind classifies a DriverEvent (design supervisor-runtime §2).
type DriverEventKind string

// The harness-neutral event kinds a HarnessDriver emits.
const (
	// EventAgentStart: the harness began a run; a turn is now active.
	EventAgentStart DriverEventKind = "agent_start"
	// EventAgentEnd: the harness settled; no turn is active and no automatic
	// work (retry, queued steering/follow-up) remains.
	EventAgentEnd DriverEventKind = "agent_end"
	// EventTextDelta: streamed assistant text in Text.
	EventTextDelta DriverEventKind = "text_delta"
	// EventMessageEnd: one assistant message completed; Text is its full
	// text, Err its provider error when it ended in error.
	EventMessageEnd DriverEventKind = "message_end"
	// EventToolStart / EventToolEnd: a tool call ToolName started or finished
	// (Err set when the tool reported an error).
	EventToolStart DriverEventKind = "tool_start"
	EventToolEnd   DriverEventKind = "tool_end"
	// EventContextStats: fresh context-window telemetry in Context.
	EventContextStats DriverEventKind = "context_stats"
	// EventSubagentState: a subagent started or finished (SubagentID,
	// SubagentInfo).
	EventSubagentState DriverEventKind = "subagent_state"
	// EventProcessExit: the harness process ended without Close; Err carries
	// the exit status and a scrubbed stderr tail. The driver may be started
	// again.
	EventProcessExit DriverEventKind = "process_exit"
)

// DriverEvent is one typed event from the harness.
type DriverEvent struct {
	Kind         DriverEventKind
	Timestamp    time.Time
	Text         string
	ToolName     string
	SubagentID   string
	SubagentInfo *SubagentRecord
	Context      *ContextMeter
	Err          string
}

// HarnessDriver is the boundary between the deterministic Go runner and the
// LLM harness process. Events() is one channel for the driver's lifetime: it
// survives a process exit and a later Start, and is closed only by Close.
type HarnessDriver interface {
	// Start launches the harness with env as the base environment (nil means
	// the current process environment); the driver adds its own runtime
	// variables and removes Hub/Vault credentials.
	Start(ctx context.Context, env []string) error
	// Prompt sends user text, queued as a follow-up when a turn is active.
	Prompt(ctx context.Context, text string) error
	// Steer queues text into the active turn.
	Steer(ctx context.Context, text string) error
	// Abort stops the active turn and returns once the harness is idle.
	Abort(ctx context.Context) error
	// NewSession replaces the session and, when bootstrapPrompt is not
	// empty, prompts the new session with it.
	NewSession(ctx context.Context, bootstrapPrompt string) error
	// TrimContext asks the harness to trim its context window now.
	TrimContext(ctx context.Context) error
	Events() <-chan DriverEvent
	// Close stops the harness (gracefully until ctx ends, then by force) and
	// closes Events().
	Close(ctx context.Context) error
}

var (
	// ErrNotRunning: the harness process is not running (never started,
	// exited, or closed).
	ErrNotRunning = errors.New("supervisor harness is not running")
	// ErrAlreadyRunning: Start was called while the process still runs.
	ErrAlreadyRunning = errors.New("supervisor harness is already running")
	// ErrDriverClosed: Close was called; the driver cannot be restarted.
	ErrDriverClosed = errors.New("supervisor harness driver is closed")
	// ErrTrimUnsupported: the harness offers no on-demand trim; its context
	// windowing runs on its own at the high watermark.
	ErrTrimUnsupported = errors.New("supervisor harness has no on-demand context trim")
)
