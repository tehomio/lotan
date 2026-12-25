package supervisorrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/term"
)

// Restart backoff for a crashed harness (design supervisor-runtime §2).
const (
	DefaultBackoffMin   = time.Second
	DefaultBackoffMax   = 30 * time.Second
	DefaultBackoffReset = time.Minute

	// DefaultPassTimeout bounds one vault, tmp or status pass.
	DefaultPassTimeout = 30 * time.Second

	// DefaultMaxTurnDuration bounds how long an active turn may block pending
	// wakes before the runner forces an abort and session recycle.
	DefaultMaxTurnDuration = 15 * time.Minute

	// forcedRecycleCeilingMultiplier is the multiple of trim_high_tokens at
	// which a wedged active turn with a pending recycle is forcefully aborted
	// and recycled.
	forcedRecycleCeilingMultiplier = 2

	inputBuffer = 64

	// maxApprovalNoteBytes caps the operator note kept in a decision record.
	maxApprovalNoteBytes = 512
)

// InputKind classifies an Input to the Runner.
type InputKind string

// The inputs the Hub bridge and the attach socket deliver.
const (
	// InputMessage: human text for the LLM.
	InputMessage InputKind = "message"
	// InputApprovalRequest: record Approval as awaiting a human decision.
	InputApprovalRequest InputKind = "approval_request"
	// InputApproval: a human decision on approval ApprovalID.
	InputApproval InputKind = "approval"
	// InputControl: an operator Action: "trim", "recycle", "wake" or
	// "self_release" (run the self-release flow now).
	InputControl InputKind = "control"
	// InputWake: a structured exception a server flow raised for the LLM.
	InputWake InputKind = "wake"
)

// Input is one human or Hub input to the orchestrator. Every human input
// reaches the LLM; none is coalesced away.
type Input struct {
	Kind InputKind
	// Text is the message (InputMessage) or the approval note (InputApproval).
	Text string
	// Steer delivers an InputMessage into the active turn instead of queueing
	// it as a follow-up prompt.
	Steer bool
	// Approval is the request for InputApprovalRequest.
	Approval *ApprovalRecord
	// ApprovalID and Decision ("approve" or "reject") for InputApproval.
	ApprovalID string
	Decision   string
	// Action for InputControl.
	Action string
	// Exception is the server flow's normalized exception for InputWake.
	Exception *supervisorflows.WakeException
	// wakeAck, when non-nil, receives the structured WakeOutcome from onServerWake.
	wakeAck chan WakeOutcome
	// wakeClaim coordinates SendWake timeout cancellation with onInput so a wake
	// acked as skipped is never acted on later.
	wakeClaim *atomic.Int32
}

const (
	wakePending int32 = iota
	wakeClaimed
	wakeCancelled
)

type mcpProbeSample struct {
	server string
	err    error
}

// Wake is one reason the deterministic side woke the LLM.
type Wake struct {
	Source  string // "vault", "tmp", "status", "operator"
	Summary string
	// Detail is optional extra prompt text after the summary line, such as a
	// flow's framed exception envelope.
	Detail string

	// triageKey is the prompt key of the question a triage wake is about.
	triageKey string
	// triageEscalation is the id of the triaging escalation a judgeable
	// server wake is about.
	triageEscalation string
}

// RunnerConfig wires the Runner. Driver, Store and SupervisorID are required;
// every other field has a working default or disables its feature when nil.
type RunnerConfig struct {
	SupervisorID string
	// Runtime supplies the cadences and switches ([supervisor.runtime]).
	Runtime config.SupervisorRuntime
	// Driver is the harness. Run owns its lifecycle and closes it on exit.
	Driver HarnessDriver
	// Env is the base environment passed to Driver.Start.
	Env   []string
	Store *Store
	// Plugins, when set, is polled for fingerprint changes.
	Plugins PluginRegistry
	Clock   Clock

	// HubHeartbeat and LocalHeartbeat are the 10s and 5m heartbeat sinks; nil
	// disables that loop.
	HubHeartbeat   HeartbeatFunc
	LocalHeartbeat HeartbeatFunc
	// Vault runs only when VaultConfig.Enabled is set ([supervisor.vault]).
	Vault VaultRenewer
	// VaultConfig supplies the renewal cadence and whether an interactive
	// re-authentication wakes the LLM.
	VaultConfig config.SupervisorVault
	// Tmp runs only when HostHygiene.Enabled is set ([supervisor.host_hygiene]);
	// default TmpFS on HostHygiene.TmpDir (the system temp directory when
	// empty).
	Tmp TmpCleaner
	// HostHygiene supplies the prune and alert thresholds of the Tmp loop.
	HostHygiene config.SupervisorHostHygiene
	// Status, when set, drives the status snapshot loop.
	Status StatusCollector
	// MCPProber probes configured [[supervisor.runtime.mcp_servers]] on the
	// runtime.mcp_health_interval_seconds cadence; nil defaults to
	// NewDefaultMCPProber(Env) when MCPServers is non-empty and the cadence is
	// positive.
	MCPProber MCPProber
	// MCPFailureThreshold is how many consecutive failed probes open
	// supervisor-mcp-unhealthy (default DefaultMCPFailureThreshold).
	MCPFailureThreshold int

	// Flows, when set, runs the deterministic flows: periodic ones on their
	// cadence and explicit ones on a control action (self_release). FlowEnv
	// is the template of every flow run (config, forge, relay); the runner
	// fills in the time, trigger and counters. Only exceptions wake the LLM.
	Flows   *supervisorflows.Registry
	FlowEnv supervisorflows.Env
	// FlowTimeout bounds one flow run; default DefaultFlowTimeout.
	FlowTimeout time.Duration
	// FlowPollInterval overrides FlowPollInterval when positive.
	FlowPollInterval time.Duration

	// Prompts triages pending questions and opens an interactive prompt pane
	// per question and approval card; a nil Prompts.Launcher opens no pane
	// (see PromptConfig.Launcher).
	Prompts PromptConfig

	// Bootstrap builds the prompt that re-hydrates a new or restarted
	// session from state; default DefaultBootstrapPrompt.
	Bootstrap func(RuntimeState) string

	// OnEvent and OnWake observe driver events and wakes (for the attach
	// socket and Hub bridge). They run on the orchestrator goroutine and must
	// not block.
	OnEvent func(DriverEvent)
	OnWake  func(Wake)
	Logf    func(format string, args ...any)

	BackoffMin, BackoffMax, BackoffReset time.Duration
	PassTimeout                          time.Duration
}

// Runner is the orchestrator: it owns the harness driver, runs the
// deterministic loops, and decides when the LLM is woken, when a crashed
// harness restarts, and when a recycle may run.
//
// One goroutine (Run) owns all orchestration state. Heartbeats run in their
// own goroutines since they never wake the LLM; the other loops run inline,
// each pass bounded by PassTimeout.
type Runner struct {
	cfg    RunnerConfig
	clock  Clock
	inputs chan Input

	// orchestrator-goroutine state
	active            bool // a turn is active or a prompt was just accepted
	activeSince       time.Time
	awaitFreshSession bool // drop stale pre-recycle events until the fresh session's EventAgentStart
	driverUp          bool
	upSince           time.Time
	delay             time.Duration
	restart           Timer
	idle              Timer
	turnTimer         Timer
	pending           []Wake
	anomalies         map[string]map[string]bool // source -> raised keys

	flowCtx     context.Context
	flowWG      sync.WaitGroup
	flowResults chan flowResult
	flowBusy    map[string]bool
	flowLast    map[string]time.Time
	// deployRerun holds the deploy cards approved while a deploy tick was
	// running. When that tick finishes without dispatching one of them, the
	// flow runs once more so the approval is not left to the next poll.
	deployRerun map[string]bool

	vaultReauthLogged bool

	promptQuestionsErrLogged bool
	promptLaunchErrLogged    map[string]bool // by prompt key

	// triageWoken holds the questions this runner has queued a triage wake
	// for; triageFailed those whose wake could not be delivered (by key).
	triageWoken  map[string]bool
	triageFailed map[string]bool

	mcpHealth            *MCPHealthTracker
	mcpWG                sync.WaitGroup
	mcpProbeResults      chan []mcpProbeSample
	mcpProbeBusy         bool
	running              atomic.Bool
	driverUpAtomic       atomic.Bool
	recyclePendingAtomic atomic.Bool
}

// NewRunner returns an unstarted Runner.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.Driver == nil || cfg.Store == nil || cfg.SupervisorID == "" {
		return nil, errors.New("supervisorrun: runner needs a driver, a store and a supervisor id")
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Bootstrap == nil {
		cfg.Bootstrap = DefaultBootstrapPrompt
	}
	if cfg.BackoffMin <= 0 {
		cfg.BackoffMin = DefaultBackoffMin
	}
	if cfg.BackoffMax < cfg.BackoffMin {
		cfg.BackoffMax = max(DefaultBackoffMax, cfg.BackoffMin)
	}
	if cfg.BackoffReset <= 0 {
		cfg.BackoffReset = DefaultBackoffReset
	}
	if cfg.PassTimeout <= 0 {
		cfg.PassTimeout = DefaultPassTimeout
	}
	if cfg.FlowTimeout <= 0 {
		cfg.FlowTimeout = DefaultFlowTimeout
	}
	if cfg.HostHygiene.Enabled && cfg.Tmp == nil {
		if dir := cfg.HostHygiene.TmpDir; dir != "" {
			cfg.Tmp = NewTmpFSAt(dir)
		} else {
			cfg.Tmp = NewTmpFS()
		}
	}
	if cfg.Prompts.Harness == "" {
		cfg.Prompts.Harness = cfg.Runtime.Harness
	}
	if cfg.Prompts.TriageTimeout == 0 {
		switch q := cfg.Runtime.QuestionTriageTimeoutSeconds; {
		case q < 0:
			cfg.Prompts.TriageTimeout = -1
		case q > 0:
			cfg.Prompts.TriageTimeout = time.Duration(q) * time.Second
		}
	}
	if len(cfg.Runtime.MCPServers) > 0 && cfg.MCPProber == nil && cfg.Runtime.MCPHealthIntervalSeconds > 0 {
		cfg.MCPProber = NewDefaultMCPProber(cfg.Env)
	}
	return &Runner{
		cfg:       cfg,
		clock:     cfg.Clock,
		inputs:    make(chan Input, inputBuffer),
		delay:     cfg.BackoffMin,
		anomalies: map[string]map[string]bool{},

		flowResults: make(chan flowResult, inputBuffer),
		flowBusy:    map[string]bool{},
		flowLast:    map[string]time.Time{},
		deployRerun: map[string]bool{},

		promptLaunchErrLogged: map[string]bool{},
		triageWoken:           map[string]bool{},
		triageFailed:          map[string]bool{},
		mcpHealth:             NewMCPHealthTracker(cfg.MCPFailureThreshold),
		mcpProbeResults:       make(chan []mcpProbeSample, 1),
	}, nil
}

// Send queues a human or Hub input for the orchestrator. It blocks only when
// the queue is full, until ctx ends.
func (r *Runner) Send(ctx context.Context, in Input) error {
	select {
	case r.inputs <- in:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// DefaultBootstrapPrompt re-hydrates a new or restarted session from the
// externalized state.
func DefaultBootstrapPrompt(s RuntimeState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Supervisor session %d starting. Resume from the externalized runtime state.\n", s.SessionGeneration)
	b.WriteString("Do not call `schedule`, recurring timers, or self-polling loops: the runtime owns polling and wakes. End each turn cleanly so queued wakes flush and context recycles.\n")
	if s.RecycleReason != "" {
		fmt.Fprintf(&b, "Recycle reason: %s.\n", s.RecycleReason)
	}
	for _, a := range s.InFlightSubagents {
		fmt.Fprintf(&b, "In flight before the restart (its process is gone; verify): %s %s %s (%s) %s\n", a.ID, a.Kind, a.Target, a.Persona, a.Status)
	}
	for _, a := range s.PendingApprovals {
		fmt.Fprintf(&b, "Awaiting approval %s: %s\n", a.ID, a.Summary)
	}
	var sev1IDs, digestIDs, parkedIDs, triagingIDs []string
	for _, e := range s.Escalations {
		// Ids only: every other escalation field is untrusted text.
		switch {
		case e.IsParked():
			parkedIDs = append(parkedIDs, e.ID)
		case e.IsTriaging():
			triagingIDs = append(triagingIDs, e.ID)
		case e.NeedsDecision() && e.IsSev1():
			sev1IDs = append(sev1IDs, e.ID)
		default: // a non-sev1 needs_decision record, or an answered one
			digestIDs = append(digestIDs, e.ID)
		}
	}
	if n := len(triagingIDs); n > 0 {
		fmt.Fprintf(&b, "Triaging escalations (%d, hidden from the operator until their deadline): %s. Verify each, then resolve or park it, or promote a genuine human gate with `lotan supervisor escalation update --escalate <id>`.\n", n, strings.Join(triagingIDs, ", "))
	}
	if n := len(sev1IDs); n > 0 {
		fmt.Fprintf(&b, "Sev1 escalations needing the operator now (%d): %s. Read them with `lotan supervisor escalation list --json`.\n", n, strings.Join(sev1IDs, ", "))
	}
	if n := len(digestIDs); n > 0 {
		fmt.Fprintf(&b, "Digest escalations (%d, your work; not shown to the operator as waiting): %s. Fix or file and drain each, and resolve it when its cause is gone.\n", n, strings.Join(digestIDs, ", "))
	}
	if n := len(parkedIDs); n > 0 {
		fmt.Fprintf(&b, "Parked escalations (%d): %s. Read them with `lotan supervisor escalation list --json`.\n", n, strings.Join(parkedIDs, ", "))
	}
	return strings.TrimRight(b.String(), "\n")
}

// Run drives the harness and the loops until ctx ends (returning nil) or the
// driver is closed underneath it (ErrDriverClosed).
func (r *Runner) Run(ctx context.Context) error {
	if err := r.initState(ctx); err != nil {
		return err
	}
	r.running.Store(true)
	defer r.running.Store(false)
	var wg sync.WaitGroup
	hbCtx, stopHB := context.WithCancel(ctx)
	r.flowCtx = hbCtx
	defer func() {
		stopHB()
		wg.Wait()
		r.flowWG.Wait()
		r.mcpWG.Wait()
		r.shutdown()
	}()
	for _, hb := range []struct {
		every time.Duration
		fn    HeartbeatFunc
	}{{HubHeartbeatInterval, r.cfg.HubHeartbeat}, {LocalHeartbeatInterval, r.cfg.LocalHeartbeat}} {
		if hb.fn != nil {
			wg.Add(1)
			go heartbeatLoop(hbCtx, r.clock.NewTicker(hb.every), hb.fn, r.cfg.Logf, &wg)
		}
	}

	var vaultC, tmpC, statusC, pluginC, flowC, promptC, mcpC <-chan time.Time
	for _, l := range []struct {
		on    bool
		every time.Duration
		c     *<-chan time.Time
	}{
		{r.cfg.VaultConfig.Enabled && r.cfg.Vault != nil, r.vaultInterval(), &vaultC},
		{r.cfg.HostHygiene.Enabled && r.cfg.Tmp != nil, TmpCleanupInterval, &tmpC},
		{r.cfg.Status != nil, time.Duration(r.cfg.Runtime.StatusIntervalSec) * time.Second, &statusC},
		{r.cfg.Plugins != nil, PluginPollInterval, &pluginC},
		{r.cfg.Flows != nil, r.flowPollInterval(), &flowC},
		{len(r.cfg.Runtime.MCPServers) > 0 && r.cfg.MCPProber != nil, r.mcpHealthInterval(), &mcpC},
		// Always on: it also fails open overdue triaging escalations.
		{true, PromptReconcileInterval, &promptC},
	} {
		if l.on && l.every > 0 {
			t := r.clock.NewTicker(l.every)
			defer t.Stop()
			*l.c = t.C()
		}
	}

	if err := r.startDriver(ctx); err != nil {
		return err
	}
	r.reconcilePrompts(ctx)
	if vaultC != nil && ctx.Err() == nil {
		// Renew once at the start, not a whole interval later: a supervisor
		// restarted more often than renew_interval_minutes would otherwise
		// never renew.
		r.renewVault(ctx)
		r.flushWakes(ctx)
	}
	events := r.cfg.Driver.Events()
	for {
		var restartC, idleC, turnC <-chan time.Time
		if r.restart != nil {
			restartC = r.restart.C()
		}
		if r.idle != nil {
			idleC = r.idle.C()
		}
		if r.turnTimer != nil {
			turnC = r.turnTimer.C()
		}
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				return ErrDriverClosed
			}
			if err := r.onEvent(ctx, ev); err != nil {
				return err
			}
		case in := <-r.inputs:
			r.onInput(ctx, in)
			if in.Kind == InputApproval || in.Kind == InputApprovalRequest {
				// A card decided anywhere closes its pane now, not a tick later.
				r.reconcilePrompts(ctx)
			}
		case <-vaultC:
			r.renewVault(ctx)
		case <-tmpC:
			r.pass(ctx, func(c context.Context) { r.raise("tmp", tmpPass(c, r.cfg.Tmp, r.clock.Now(), r.cfg.HostHygiene)) })
		case <-statusC:
			r.onStatus(ctx)
		case <-pluginC:
			r.onPluginPoll(ctx)
		case <-flowC:
			r.onFlowPoll()
		case <-promptC:
			r.reconcileTriage()
			r.reconcilePrompts(ctx)
		case <-mcpC:
			r.startMCPProbe()
		case results := <-r.mcpProbeResults:
			r.onMCPProbeResults(results)
		case res := <-r.flowResults:
			r.onFlowResult(res)
			r.reconcilePrompts(ctx) // flows publish and resolve cards
		case <-idleC:
			r.idle = nil
			r.requestRecycle(ctx, fmt.Sprintf("idle for %d minutes", r.cfg.Runtime.IdleRecycleMinutes))
		case <-turnC:
			r.turnTimer = nil
			if r.active && len(r.pending) > 0 {
				r.forceRecycle(ctx, fmt.Sprintf("active turn exceeded %s with %d pending wake(s)", DefaultMaxTurnDuration, len(r.pending)))
			}
		case <-restartC:
			r.restart = nil
			if err := r.startDriver(ctx); err != nil {
				return err
			}
		}
		r.checkWedgedTurn(ctx)
		r.flushWakes(ctx)
	}
}

// vaultInterval is the Vault renewal cadence: renew_interval_minutes, else
// VaultRenewInterval.
func (r *Runner) vaultInterval() time.Duration {
	if m := r.cfg.VaultConfig.RenewIntervalMinutes; m > 0 {
		return time.Duration(m) * time.Minute
	}
	return VaultRenewInterval
}

// mcpHealthInterval is the periodic MCP health-probe cadence; 0 disables it.
func (r *Runner) mcpHealthInterval() time.Duration {
	if s := r.cfg.Runtime.MCPHealthIntervalSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return 0
}

// startMCPProbe probes every configured MCP server in a background goroutine
// (at most one probe cycle in flight) and delivers the results back to the
// orchestrator loop via mcpProbeResults so slow probes never block wakes.
func (r *Runner) startMCPProbe() {
	if r.mcpProbeBusy || r.cfg.MCPProber == nil || len(r.cfg.Runtime.MCPServers) == 0 {
		return
	}
	r.mcpProbeBusy = true
	servers := slices.Clone(r.cfg.Runtime.MCPServers)
	prober := r.cfg.MCPProber
	parent := r.flowCtx
	r.mcpWG.Add(1)
	go func() {
		defer r.mcpWG.Done()
		results := make([]mcpProbeSample, 0, len(servers))
		for _, srv := range servers {
			if parent.Err() != nil {
				return
			}
			pctx, cancel := context.WithTimeout(parent, DefaultMCPProbeTimeout)
			err := prober.Probe(pctx, srv)
			cancel()
			if parent.Err() != nil {
				return
			}
			results = append(results, mcpProbeSample{server: srv.Name, err: err})
		}
		select {
		case r.mcpProbeResults <- results:
		case <-parent.Done():
		}
	}()
}

// onMCPProbeResults applies one completed MCP probe cycle on the orchestrator
// goroutine, opening/refreshing or pruning supervisor-mcp-unhealthy escalations.
func (r *Runner) onMCPProbeResults(results []mcpProbeSample) {
	r.mcpProbeBusy = false
	for _, res := range results {
		if res.err != nil {
			unhealthy, count := r.mcpHealth.RecordFailure(res.server, res.err)
			if unhealthy {
				r.update(func(s *RuntimeState) {
					upsertMCPUnhealthyEscalation(s, res.server, res.err.Error(), count, r.clock.Now())
				})
				r.cfg.Logf("mcp health probe: %s failed (%d consecutive): %v", res.server, count, res.err)
			}
			continue
		}
		recovered := r.mcpHealth.RecordSuccess(res.server)
		if recovered || r.hasOpenMCPEscalation(res.server) {
			r.update(func(s *RuntimeState) {
				pruneMCPUnhealthyEscalation(s, res.server, r.clock.Now())
			})
			r.cfg.Logf("mcp health probe: %s recovered", res.server)
		}
	}
}

func (r *Runner) hasOpenMCPEscalation(server string) bool {
	dedupKey := MCPUnhealthyDedupKey(server)
	st := r.load()
	return slices.ContainsFunc(st.Escalations, func(x EscalationRecord) bool {
		return x.DedupKey == dedupKey
	})
}

// UnhealthyMCPServers implements WakeHealthObserver.
func (r *Runner) UnhealthyMCPServers() []string {
	return r.mcpHealth.UnhealthyServers()
}

// WakeDegradedReason implements WakeHealthObserver.
func (r *Runner) WakeDegradedReason() string {
	if r.recyclePendingAtomic.Load() {
		return "recycle-pending"
	}
	if r.running.Load() && !r.driverUpAtomic.Load() {
		return "harness-restarting"
	}
	if unhealthy := r.mcpHealth.UnhealthyServers(); len(unhealthy) > 0 {
		return "mcp-server-unhealthy:" + unhealthy[0]
	}
	return ""
}

// SendWake implements WakeSink: it evaluates MCP server health and runtime
// state, skipping wakes targeting an unhealthy MCP server or a full queue, and
// reporting ok|skipped|degraded for Hub SupervisorAck replies. Any path that
// acks skipped guarantees the wake is dropped and never later delivered.
func (r *Runner) SendWake(ctx context.Context, e supervisorflows.WakeException) (WakeOutcome, error) {
	if srv := wakeTargetMCPServer(e); srv != "" && r.mcpHealth.IsUnhealthy(srv) {
		return WakeOutcome{Status: WakeOutcomeSkipped, Reason: "mcp-server-unhealthy:" + srv}, nil
	}
	if err := ctx.Err(); err != nil {
		return WakeOutcome{}, fmt.Errorf("supervisorrun: runner busy: %w", err)
	}
	timer := r.clock.NewTimer(dispatchTimeout)
	defer timer.Stop()
	if !r.running.Load() {
		select {
		case r.inputs <- Input{Kind: InputWake, Exception: &e}:
		case <-timer.C():
			if ctx.Err() != nil {
				return WakeOutcome{}, fmt.Errorf("supervisorrun: runner busy: %w", ctx.Err())
			}
			return WakeOutcome{Status: WakeOutcomeSkipped, Reason: "runner-queue-full"}, nil
		case <-ctx.Done():
			return WakeOutcome{}, fmt.Errorf("supervisorrun: runner busy: %w", ctx.Err())
		}
		if reason := r.WakeDegradedReason(); reason != "" {
			return WakeOutcome{Status: WakeOutcomeDegraded, Reason: reason}, nil
		}
		return WakeOutcome{Status: WakeOutcomeOK}, nil
	}
	claim := new(atomic.Int32)
	ack := make(chan WakeOutcome, 1)
	select {
	case r.inputs <- Input{Kind: InputWake, Exception: &e, wakeAck: ack, wakeClaim: claim}:
	case <-timer.C():
		if ctx.Err() != nil {
			return WakeOutcome{}, fmt.Errorf("supervisorrun: runner busy: %w", ctx.Err())
		}
		return WakeOutcome{Status: WakeOutcomeSkipped, Reason: "runner-queue-full"}, nil
	case <-ctx.Done():
		return WakeOutcome{}, fmt.Errorf("supervisorrun: runner busy: %w", ctx.Err())
	}
	select {
	case out := <-ack:
		return out, nil
	case <-timer.C():
		if !claim.CompareAndSwap(wakePending, wakeCancelled) {
			return <-ack, nil
		}
		if ctx.Err() != nil {
			return WakeOutcome{}, ctx.Err()
		}
		return WakeOutcome{Status: WakeOutcomeSkipped, Reason: "runner-turn-wedged"}, nil
	case <-ctx.Done():
		if !claim.CompareAndSwap(wakePending, wakeCancelled) {
			return <-ack, nil
		}
		return WakeOutcome{}, ctx.Err()
	}
}

// renewVault runs one Vault renewal pass and raises its anomalies.
func (r *Runner) renewVault(ctx context.Context) {
	r.pass(ctx, func(c context.Context) {
		r.raise("vault", vaultPass(c, r.cfg.Vault, r.cfg.VaultConfig.EscalateInteractiveAuth, r.logVaultReauthOnce, func() { r.vaultReauthLogged = false }))
	})
}

// logVaultReauthOnce logs a suppressed re-authentication need once per run,
// so a token that stays expired does not flood the log every pass.
func (r *Runner) logVaultReauthOnce(format string, args ...any) {
	if r.vaultReauthLogged {
		return
	}
	r.vaultReauthLogged = true
	r.cfg.Logf(format, args...)
}

// pass runs one loop pass bounded by PassTimeout.
func (r *Runner) pass(ctx context.Context, fn func(context.Context)) {
	c, cancel := context.WithTimeout(ctx, r.cfg.PassTimeout)
	defer cancel()
	fn(c)
}

// call runs one driver or plugin call bounded by PassTimeout. The
// orchestrator goroutine also drains Driver.Events(), so an unbounded call
// could wait on a response the driver can only deliver after the events are
// drained.
func (r *Runner) call(ctx context.Context, fn func(context.Context) error) error {
	c, cancel := context.WithTimeout(ctx, r.cfg.PassTimeout)
	defer cancel()
	return fn(c)
}

func (r *Runner) update(change func(*RuntimeState)) RuntimeState {
	now := r.clock.Now()
	s, err := r.cfg.Store.Update(func(s *RuntimeState) {
		change(s)
		pruneEscalationMemory(s, now)
	})
	if err != nil {
		r.cfg.Logf("runtime state update failed: %v", err)
	}
	r.recyclePendingAtomic.Store(s.RecyclePending)
	return s
}

func (r *Runner) load() RuntimeState {
	s, err := r.cfg.Store.Load()
	if err != nil {
		r.cfg.Logf("runtime state load failed: %v", err)
	}
	return s
}

func (r *Runner) initState(ctx context.Context) error {
	var snap PluginSnapshot
	if r.cfg.Plugins != nil {
		err := r.call(ctx, func(c context.Context) (e error) { snap, e = r.cfg.Plugins.Snapshot(c); return e })
		if err != nil {
			return fmt.Errorf("supervisorrun: plugin snapshot: %w", err)
		}
	}
	s, err := r.cfg.Store.Update(func(s *RuntimeState) {
		s.SupervisorID = r.cfg.SupervisorID
		if r.cfg.Plugins != nil {
			applyPlugins(s, snap)
		}
	})
	if err != nil {
		return err
	}
	r.recyclePendingAtomic.Store(s.RecyclePending)
	return nil
}

func applyPlugins(s *RuntimeState, snap PluginSnapshot) {
	s.PluginFingerprint = snap.Fingerprint
	s.ActiveSkills = slices.Clone(snap.ActiveSkills)
	s.ActivePlugins = s.ActivePlugins[:0:0]
	for _, p := range snap.Plugins {
		s.ActivePlugins = append(s.ActivePlugins, ActivePlugin{Name: p.Name, Version: p.Version, Enabled: p.Enabled})
	}
}

func (r *Runner) shutdown() {
	if r.restart != nil {
		r.restart.Stop()
	}
	if r.idle != nil {
		r.idle.Stop()
	}
	r.stopTurnTimer()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := r.cfg.Driver.Close(ctx); err != nil && !errors.Is(err, ErrDriverClosed) {
		r.cfg.Logf("driver close: %v", err)
	}
}

// startDriver starts the harness and re-hydrates it from the state file. A
// failed start schedules a backed-off retry; only a closed driver is fatal.
func (r *Runner) startDriver(ctx context.Context) error {
	err := r.call(ctx, func(c context.Context) error { return r.cfg.Driver.Start(c, r.cfg.Env) })
	switch {
	case errors.Is(err, ErrDriverClosed):
		return err
	case err != nil && !errors.Is(err, ErrAlreadyRunning):
		r.cfg.Logf("harness start failed: %v", err)
		r.scheduleRestart()
		return nil
	}
	r.driverUp = true
	r.driverUpAtomic.Store(true)
	r.markTurnIdle()
	r.upSince = r.clock.Now()
	st := r.load()
	r.prompt(ctx, r.cfg.Bootstrap(st))
	if len(st.InFlightSubagents) > 0 {
		// The prompt carried them; the process that ran them is gone, so no
		// event will ever finish them and they must not block a recycle.
		r.update(func(s *RuntimeState) { s.InFlightSubagents = nil })
	}
	return nil
}

// scheduleRestart arms the restart timer with exponential backoff
// (BackoffMin doubling to BackoffMax); a harness that ran for BackoffReset
// before dying starts over at BackoffMin.
func (r *Runner) scheduleRestart() {
	if r.driverUp {
		r.failOpenAllTriage("supervisor LLM unavailable")
		r.untagEscalationWakes()
		r.failQuestionTriage()
	}
	r.driverUp = false
	r.driverUpAtomic.Store(false)
	r.awaitFreshSession = false
	r.markTurnIdle()
	if r.idle != nil {
		r.idle.Stop()
		r.idle = nil
	}
	if !r.upSince.IsZero() && r.clock.Now().Sub(r.upSince) >= r.cfg.BackoffReset {
		r.delay = r.cfg.BackoffMin
	}
	r.upSince = time.Time{}
	d := r.delay
	r.delay = min(r.delay*2, r.cfg.BackoffMax)
	r.restart = r.clock.NewTimer(d)
}

func (r *Runner) onEvent(ctx context.Context, ev DriverEvent) error {
	if r.cfg.OnEvent != nil {
		r.cfg.OnEvent(ev)
	}
	switch ev.Kind {
	case EventAgentStart:
		r.awaitFreshSession = false
		r.markTurnActive()
	case EventAgentEnd:
		if r.awaitFreshSession {
			return nil
		}
		r.markTurnIdle()
		r.startIdle()
		r.maybeRecycle(ctx)
		if len(r.triageWoken) > 0 && r.promptsActive() {
			r.reconcilePrompts(ctx)
		}
	case EventContextStats:
		if r.awaitFreshSession {
			return nil
		}
		if ev.Context != nil {
			c := *ev.Context
			r.update(func(s *RuntimeState) { s.Context = c })
			high := r.cfg.Runtime.TrimHighTokens
			if high <= 0 {
				high = c.TrimHighTokens
			}
			if r.cfg.Runtime.Harness == config.SupervisorHarnessAgy && high > 0 && c.EstimatedTokens > high {
				r.requestRecycle(ctx, fmt.Sprintf("context tokens %d exceeded high watermark %d", c.EstimatedTokens, high))
			}
			if r.active && high > 0 && c.EstimatedTokens >= high*forcedRecycleCeilingMultiplier {
				if st := r.load(); st.RecyclePending {
					r.forceRecycle(ctx, fmt.Sprintf("context tokens %d exceeded hard ceiling %d while turn active", c.EstimatedTokens, high*forcedRecycleCeilingMultiplier))
				}
			}
		}
	case EventSubagentState:
		if r.awaitFreshSession {
			return nil
		}
		r.update(func(s *RuntimeState) { applySubagent(s, ev) })
		r.maybeRecycle(ctx)
	case EventMessageEnd:
		if ev.Err != "" {
			r.cfg.Logf("harness message error: %s", scrubbedHarnessError(ev.Err))
		}
	case EventProcessExit:
		if r.restart == nil {
			r.cfg.Logf("harness exited: %s", ev.Err)
			r.scheduleRestart()
			// Hand the questions the dead session was triaging to the
			// operator now, before the restart's backoff brings it back up.
			if len(r.triageWoken) > 0 && r.promptsActive() {
				r.reconcilePrompts(ctx)
			}
		}
	}
	return nil
}

func (r *Runner) startIdle() {
	r.stopIdle()
	if m := r.cfg.Runtime.IdleRecycleMinutes; m > 0 && r.driverUp {
		r.idle = r.clock.NewTimer(time.Duration(m) * time.Minute)
	}
}

func (r *Runner) stopIdle() {
	if r.idle != nil {
		r.idle.Stop()
		r.idle = nil
	}
}

func (r *Runner) markTurnActive() {
	if !r.active {
		r.active = true
		r.activeSince = r.clock.Now()
		r.stopTurnTimer()
		if DefaultMaxTurnDuration > 0 && r.driverUp {
			r.turnTimer = r.clock.NewTimer(DefaultMaxTurnDuration)
		}
	}
	r.stopIdle()
}

func (r *Runner) markTurnIdle() {
	r.active = false
	r.activeSince = time.Time{}
	r.stopTurnTimer()
}

func (r *Runner) stopTurnTimer() {
	if r.turnTimer != nil {
		r.turnTimer.Stop()
		r.turnTimer = nil
	}
}

// checkWedgedTurn forces a recycle when an active turn has already exceeded
// DefaultMaxTurnDuration and at least one wake is waiting to be delivered.
func (r *Runner) checkWedgedTurn(ctx context.Context) {
	if !r.active || !r.driverUp || len(r.pending) == 0 || r.activeSince.IsZero() {
		return
	}
	if r.clock.Now().Sub(r.activeSince) < DefaultMaxTurnDuration {
		return
	}
	r.forceRecycle(ctx, fmt.Sprintf("active turn exceeded %s with %d pending wake(s)", DefaultMaxTurnDuration, len(r.pending)))
}

// subagentRunning reports whether a subagent status means still in flight.
func subagentRunning(status string) bool {
	switch status {
	case "", "running", "started", "pending", "in_progress":
		return true
	}
	return false
}

func applySubagent(s *RuntimeState, ev DriverEvent) {
	rec := SubagentRecord{ID: ev.SubagentID, Status: "running"}
	if ev.SubagentInfo != nil {
		rec = *ev.SubagentInfo
	}
	if rec.ID == "" {
		return
	}
	i := slices.IndexFunc(s.InFlightSubagents, func(a SubagentRecord) bool { return a.ID == rec.ID })
	switch {
	case !subagentRunning(rec.Status):
		if i >= 0 {
			s.InFlightSubagents = slices.Delete(s.InFlightSubagents, i, i+1)
		}
	case i >= 0:
		rec.StartedAt = s.InFlightSubagents[i].StartedAt
		s.InFlightSubagents[i] = rec
	default:
		s.InFlightSubagents = append(s.InFlightSubagents, rec)
	}
}

// onInput delivers a human or Hub input. Human text always reaches the LLM.
func (r *Runner) onInput(ctx context.Context, in Input) {
	switch in.Kind {
	case InputMessage:
		if in.Steer && r.active {
			if err := r.call(ctx, func(c context.Context) error { return r.cfg.Driver.Steer(c, in.Text) }); err == nil {
				return
			}
		}
		r.deliver(ctx, in.Text, Wake{Source: "human", Summary: in.Text})
	case InputApprovalRequest:
		if in.Approval != nil {
			rec := *in.Approval
			r.update(func(s *RuntimeState) {
				if !slices.ContainsFunc(s.PendingApprovals, func(a ApprovalRecord) bool { return a.ID == rec.ID }) {
					s.PendingApprovals = append(s.PendingApprovals, rec)
				}
			})
		}
	case InputApproval:
		r.onApproval(ctx, in)
	case InputWake:
		if in.wakeClaim != nil && !in.wakeClaim.CompareAndSwap(wakePending, wakeClaimed) {
			return
		}
		out := WakeOutcome{Status: WakeOutcomeOK}
		if in.Exception != nil {
			out = r.onServerWake(ctx, *in.Exception)
		}
		if in.wakeAck != nil {
			in.wakeAck <- out
		}
	case InputControl:
		switch in.Action {
		case "trim":
			if err := r.call(ctx, r.cfg.Driver.TrimContext); err != nil && !errors.Is(err, ErrTrimUnsupported) {
				r.cfg.Logf("trim: %v", err)
			}
		case "recycle":
			if r.active && r.load().RecyclePending {
				r.forceRecycle(ctx, "operator forced recycle while turn active")
			} else {
				r.requestRecycle(ctx, "operator request")
			}
		case "wake":
			r.pending = append(r.pending, Wake{Source: "operator", Summary: "operator requested a wake"})
			r.notify(r.pending[len(r.pending)-1])
		default:
			if _, ok := controlFlows[in.Action]; ok {
				r.controlFlow(in.Action)
			}
		}
	}
}

// onServerWake queues an exception a server flow raised as a wake, framed
// exactly as a local flow's: only the flow-chosen kind and severity ride outside
// the untrusted envelope. A non-actionable one, and a sev1 one whatever its
// wake severity, also opens its escalation, so the operator-facing record
// exists whichever side ran the flow; a judgeable non-sev1 one opens it
// triaging (triage.go). One on an answered subject whose state did not get
// worse is quiet: logged, no wake. An approval-decided wake never opens one,
// whatever its severity: it closes the escalations about the card the operator
// just decided instead. A pushed worker question runs the question triage at
// once instead of waiting for the next reconcile tick.
func (r *Runner) onServerWake(ctx context.Context, e supervisorflows.WakeException) WakeOutcome {
	if e.Flow == supervisorflows.ReleaseRunFlowName && e.Kind == wakeKindReleaseState {
		return WakeOutcome{Status: WakeOutcomeOK}
	}
	if e.Flow == QuestionWakeFlow && e.Kind == QuestionWakeKind && r.cfg.Prompts.Questions != nil && r.promptsActive() {
		r.reconcilePrompts(ctx)
		return WakeOutcome{Status: WakeOutcomeOK}
	}
	var (
		id  string
		res seedResult
	)
	state := RuntimeState{}
	switch {
	case e.Kind == supervisorflows.WakeApprovalDecided:
		targetRef, _ := e.Facts["targetRef"].(string)
		bead, _ := e.Facts["bead"].(string)
		var closed []EscalationRecord
		r.update(func(s *RuntimeState) {
			closed = resolveDecidedEscalations(s, e.Target, e.Repo, targetRef, bead, r.clock.Now())
		})
		for _, c := range closed {
			r.cfg.Logf("approval %s decided: escalation %s closed", e.Target, c.ID)
		}
	case seedsEscalation(e):
		now := r.clock.Now()
		deadline := r.triageSeedDeadline(e, now)
		state = r.update(func(s *RuntimeState) { res = seedEscalation(s, e, false, now, deadline) })
		id = res.ID
		if res.Quiet {
			r.cfg.Logf("server flow %s: %s on an answered subject (escalation %s) did not get worse; kept quiet", e.Flow, e.Kind, id)
			return WakeOutcome{Status: WakeOutcomeSkipped, Reason: "dedup-suppressed"}
		}
	}
	w := Wake{
		Source:  "flow:" + e.Flow,
		Summary: fmt.Sprintf("%s exception (%s)", e.Kind, e.Severity),
		Detail:  e.Prompt(),
	}
	if i := slices.IndexFunc(state.Escalations, func(x EscalationRecord) bool { return x.ID == id }); id != "" && i >= 0 {
		if state.Escalations[i].IsTriaging() {
			w.Summary += " [triaging escalation " + id + "]"
			w.triageEscalation = id
		} else {
			w.Summary += " [escalation " + id + "]"
		}
		if res.WhatChanged != "" {
			w.Summary += " [worsened]"
		}
	}
	r.pending = append(r.pending, w)
	r.notify(w)
	if reason := r.WakeDegradedReason(); reason != "" {
		return WakeOutcome{Status: WakeOutcomeDegraded, Reason: reason}
	}
	return WakeOutcome{Status: WakeOutcomeOK}
}

// onApproval persists a human decision durably and resumes the flow that owns
// the approved card at once instead of at its next poll. The LLM is told the
// raw decision only when no enabled flow owns the card's kind: a deploy card's
// flow turns the decision into its own single structured wake, and a second,
// raw prompt would race it.
func (r *Runner) onApproval(ctx context.Context, in Input) {
	norm := normalizeDecision(in.Decision)
	var owner, kind string
	known := true
	if norm != "" && in.ApprovalID != "" {
		now := r.clock.Now().UTC()
		r.update(func(s *RuntimeState) {
			rec := ApprovalDecisionRecord{
				ID: in.ApprovalID, Decision: norm, Note: supervisorflows.Scrub(in.Text, maxApprovalNoteBytes),
				DecidedBy: "operator", ResolvedAt: now,
			}
			pending := false
			s.PendingApprovals = slices.DeleteFunc(s.PendingApprovals, func(a ApprovalRecord) bool {
				if a.ID != in.ApprovalID {
					return false
				}
				rec.Kind, rec.Repo, rec.Summary, rec.Details, rec.CreatedAt = a.Kind, a.Repo, a.Summary, a.Details, a.CreatedAt
				pending = true
				return true
			})
			if prev, ok := s.ResolvedApprovals[in.ApprovalID]; ok {
				kind = prev.Kind
				return // the first decision stands
			}
			if !pending {
				// The card was withdrawn after the decision was accepted:
				// nothing is left to decide or to tell the LLM.
				known = false
				return
			}
			owner, kind = rec.Kind, rec.Kind
			if s.ResolvedApprovals == nil {
				s.ResolvedApprovals = map[string]ApprovalDecisionRecord{}
			}
			s.ResolvedApprovals[in.ApprovalID] = rec
			pruneResolvedApprovals(s.ResolvedApprovals)
			resolveDecidedEscalations(s, in.ApprovalID, rec.Repo, "", "", now)
		})
	} else if norm == "" {
		r.cfg.Logf("approval %s: unrecognized decision %q; not recorded", in.ApprovalID, in.Decision)
	}
	if !known {
		r.cfg.Logf("approval %s: no such card (withdrawn); decision dropped", in.ApprovalID)
		return
	}
	if !r.flowOwnsApproval(kind) {
		text := fmt.Sprintf("Approval %s: %s", in.ApprovalID, in.Decision)
		if in.Text != "" {
			text += " (" + in.Text + ")"
		}
		r.deliver(ctx, text, Wake{Source: "human", Summary: text})
	}
	if norm != "approved" {
		return
	}
	// An approval resumes its flow only when that flow is registered and
	// enabled; otherwise the run would just record a failed disabled flow.
	switch owner {
	case "self_release":
		if r.flowEnabled("self_release") {
			r.controlFlow("self_release")
		}
	case supervisorflows.DeployCardKind:
		if r.flowEnabled(supervisorflows.DeployFlowName) &&
			!r.startFlow(supervisorflows.DeployFlowName, supervisorflows.TriggerPeriodic) {
			// A tick already running may have read the card before the
			// decision: run once more when it finishes, unless that tick
			// dispatched the card itself.
			r.deployRerun[in.ApprovalID] = true
		}
	}
}

// flowOwnsApproval reports whether an enabled flow turns a decision on a card
// of kind into its own structured wake, so the raw decision must not reach the
// LLM as well.
func (r *Runner) flowOwnsApproval(kind string) bool {
	return kind == supervisorflows.DeployCardKind && r.flowEnabled(supervisorflows.DeployFlowName)
}

// flowEnabled reports whether the named flow is registered and enabled in the
// runner's config.
func (r *Runner) flowEnabled(name string) bool {
	if r.cfg.Flows == nil {
		return false
	}
	f, ok := r.cfg.Flows.Get(name)
	return ok && f.Enabled(r.cfg.FlowEnv.Config)
}

// normalizeDecision maps an operator decision ("approve", "reject" or the
// already-resolved spellings) to "approved" or "rejected"; "" when unknown.
func normalizeDecision(d string) string {
	switch strings.ToLower(strings.TrimSpace(d)) {
	case "approve", "approved":
		return "approved"
	case "reject", "rejected":
		return "rejected"
	}
	return ""
}

// deliver prompts the LLM with text now; when the harness is down the text is
// kept as a pending wake and sent after the restart.
func (r *Runner) deliver(ctx context.Context, text string, fallback Wake) {
	if r.driverUp && r.prompt(ctx, text) {
		return
	}
	r.pending = append(r.pending, fallback)
}

// prompt sends text to the harness and reports success. A turn is assumed
// active until the harness settles.
func (r *Runner) prompt(ctx context.Context, text string) bool {
	if text == "" {
		return true
	}
	if err := r.call(ctx, func(c context.Context) error { return r.cfg.Driver.Prompt(c, text) }); err != nil {
		r.cfg.Logf("prompt failed: %v", err)
		return false
	}
	r.markTurnActive()
	return true
}

func (r *Runner) notify(w Wake) {
	if r.cfg.OnWake != nil {
		r.cfg.OnWake(w)
	}
}

// raise records the anomalies currently raised by source. Only a key that was
// not already raised wakes the LLM; a key that disappears is cleared so it can
// wake again if it returns. No anomalies means no wake.
func (r *Runner) raise(source string, anoms []Anomaly) {
	prev := r.anomalies[source]
	cur := make(map[string]bool, len(anoms))
	for _, a := range anoms {
		cur[a.Key] = true
		if !prev[a.Key] {
			w := Wake{Source: source, Summary: a.Summary}
			r.pending = append(r.pending, w)
			r.notify(w)
		}
	}
	r.anomalies[source] = cur
}

func (r *Runner) onStatus(ctx context.Context) {
	r.pass(ctx, func(c context.Context) {
		snap, anoms := statusPass(c, r.cfg.Status, r.clock.Now())
		if !snap.GeneratedAt.IsZero() {
			r.update(func(s *RuntimeState) { s.LastStatusSnapshot = &snap })
		}
		r.raise("status", anoms)
	})
}

func (r *Runner) onPluginPoll(ctx context.Context) {
	var snap PluginSnapshot
	err := r.call(ctx, func(c context.Context) (e error) { snap, e = r.cfg.Plugins.Snapshot(c); return e })
	if err != nil {
		r.cfg.Logf("plugin snapshot failed: %v", err)
		return
	}
	if st := r.load(); st.PluginFingerprint != snap.Fingerprint {
		r.requestRecycle(ctx, "plugin fingerprint changed")
		return
	}
	r.maybeRecycle(ctx) // retry a recycle whose NewSession failed
}

// flushWakes sends all pending wakes as one prompt, once no turn is active.
func (r *Runner) flushWakes(ctx context.Context) {
	if len(r.pending) == 0 || r.active || !r.driverUp {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Deterministic wake (%d):", len(r.pending))
	for _, w := range r.pending {
		fmt.Fprintf(&b, "\n- [%s] %s", w.Source, w.Summary)
		if w.Detail != "" {
			fmt.Fprintf(&b, "\n%s", w.Detail)
		}
	}
	var escalations, questions []string
	for _, w := range r.pending {
		if w.triageEscalation != "" {
			escalations = append(escalations, w.triageEscalation)
		}
		if w.triageKey != "" {
			questions = append(questions, w.triageKey)
		}
	}
	if r.prompt(ctx, b.String()) {
		r.pending = nil
		r.markTriageDelivered(escalations, questions)
		return
	}
	// The LLM could not take the wake: its triaging escalations fail open to
	// the operator now, and its questions on the next prompt pass, and only
	// there, so a later flush never also hands them to the LLM.
	due := map[string]string{}
	for _, id := range escalations {
		due[id] = "triage wake not delivered"
	}
	r.failOpenTriage(due)
	r.pending = slices.DeleteFunc(r.pending, func(w Wake) bool {
		if w.triageKey == "" {
			return false
		}
		r.triageFailed[w.triageKey] = true
		return true
	})
	r.untagEscalationWakes()
}

// untagEscalationWakes rewrites the retained wakes of escalations that failed
// open: they are plain escalation notices now, no longer triage asks.
func (r *Runner) untagEscalationWakes() {
	for i := range r.pending {
		if id := r.pending[i].triageEscalation; id != "" {
			r.pending[i].Summary = strings.Replace(r.pending[i].Summary, "[triaging escalation "+id+"]", "[escalation "+id+"]", 1)
			r.pending[i].triageEscalation = ""
		}
	}
}

// failQuestionTriage fails open every question the session was triaging when
// the harness went down: the restarted session never re-receives a wake it
// already got (the bootstrap omits prompt panes), so each one is handed to
// the operator on the next prompt pass and its undelivered wake is dropped.
func (r *Runner) failQuestionTriage() {
	for key := range r.triageWoken {
		r.triageFailed[key] = true
	}
	r.pending = slices.DeleteFunc(r.pending, func(w Wake) bool { return w.triageKey != "" })
}

// requestRecycle marks a recycle pending for reason (keeping the first
// reason) and runs it now when nothing blocks it.
func (r *Runner) requestRecycle(ctx context.Context, reason string) {
	r.update(func(s *RuntimeState) {
		if !s.RecyclePending {
			s.RequestRecycle(reason)
		}
	})
	r.maybeRecycle(ctx)
}

// maybeRecycle runs a pending recycle once no turn, subagent or approval
// blocks it (RuntimeState.CanRecycle).
func (r *Runner) maybeRecycle(ctx context.Context) {
	if !r.driverUp {
		return
	}
	st := r.load()
	if !st.RecyclePending || !st.CanRecycle(r.active) {
		return
	}
	r.recycleSession(ctx, st, false)
}

// forceRecycle aborts a wedged active turn and starts a fresh session via the
// clean recycle path, resetting r.active so pending wakes can flush.
func (r *Runner) forceRecycle(ctx context.Context, reason string) {
	if !r.driverUp {
		return
	}
	r.cfg.Logf("forcing session recycle: %s", reason)
	st := r.update(func(s *RuntimeState) {
		s.RequestRecycle(reason)
	})
	if err := r.call(ctx, r.cfg.Driver.Abort); err != nil {
		r.cfg.Logf("forced recycle abort failed: %v", err)
		if errors.Is(err, ErrNotRunning) {
			r.update(func(s *RuntimeState) { s.ClearRecycle() })
			if r.restart == nil {
				r.scheduleRestart()
			}
			return
		}
	}
	r.markTurnIdle()
	// Clear aborted subagents and triage tracking before NewSession so a
	// failing NewSession does not leave dead subagents blocking maybeRecycle
	// and the fresh session can re-triage any question whose wake was aborted.
	if len(st.InFlightSubagents) > 0 {
		r.update(func(s *RuntimeState) { s.InFlightSubagents = nil })
	}
	clear(r.triageFailed)
	r.resetTriageWakes()
	r.recycleSession(ctx, st, true)
}

// resetTriageWakes forgets which questions a replaced session was woken for,
// keeping only those whose wake is still queued, so the next prompt pass
// re-wakes the fresh session for every question still in triage (a question
// whose wake failed stays in triageFailed and still goes to the operator).
func (r *Runner) resetTriageWakes() {
	clear(r.triageWoken)
	for _, w := range r.pending {
		if w.triageKey != "" {
			r.triageWoken[w.triageKey] = true
		}
	}
}

func (r *Runner) recycleSession(ctx context.Context, st RuntimeState, forced bool) {
	var snap PluginSnapshot
	if r.cfg.Plugins != nil {
		err := r.call(ctx, func(c context.Context) (e error) { snap, e = r.cfg.Plugins.Snapshot(c); return e })
		if err != nil {
			r.cfg.Logf("plugin snapshot failed: %v", err)
			return
		}
	}
	next := st
	next.SessionGeneration++
	boot := r.cfg.Bootstrap(next)
	if err := r.call(ctx, func(c context.Context) error { return r.cfg.Driver.NewSession(c, boot) }); err != nil {
		r.cfg.Logf("recycle failed, will retry: %v", err)
		if errors.Is(err, ErrNotRunning) && r.restart == nil {
			r.scheduleRestart()
		}
		return
	}
	r.resetTriageWakes()
	r.update(func(s *RuntimeState) {
		s.SessionGeneration++
		s.ClearRecycle()
		if r.cfg.Plugins != nil {
			applyPlugins(s, snap)
		}
	})
	if forced {
		r.awaitFreshSession = true
	}
	if boot != "" {
		r.markTurnActive() // the bootstrap prompt starts a turn
	} else {
		r.markTurnIdle()
	}
}

// scrubbedHarnessError makes a harness error safe for the log: terminal
// controls are removed, newlines and tabs become spaces, and the result is
// cut to 512 bytes on a UTF-8 boundary.
func scrubbedHarnessError(text string) string {
	text = strings.NewReplacer("\n", " ", "\t", " ", "\r", " ").Replace(term.ScrubTerminalText(text))
	if len(text) > 512 {
		n := 512
		for n > 0 && !utf8.RuneStart(text[n]) {
			n--
		}
		text = text[:n]
	}
	return text
}
