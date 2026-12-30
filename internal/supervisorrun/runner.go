package supervisorrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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

	// DefaultRecycleLoopWindow is the sliding window over which consecutive
	// unproductive session recycles are counted before marking the supervisor
	// degraded and raising a sev1 escalation.
	DefaultRecycleLoopWindow = 10 * time.Minute

	// DefaultRecycleLoopThreshold is the number of unproductive session recycles
	// within RecycleLoopWindow that triggers degraded mode and escalation.
	DefaultRecycleLoopThreshold = 3

	// EscalationKindRecycleLoop is the escalation kind raised when the
	// supervisor recycles repeatedly without completing a wake.
	EscalationKindRecycleLoop = "session-recycle-loop"

	recycleLoopFlow  = "runtime"
	recycleLoopCause = "supervisor:recycle-loop"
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
}

// Wake is one reason the deterministic side woke the LLM.
type Wake struct {
	Source  string // "vault", "tmp", "status", "operator"
	Summary string
	// Detail is optional extra prompt text after the summary line, such as a
	// flow's framed exception envelope.
	Detail string

	flow      string
	kind      string
	dedupKey  string
	createdAt time.Time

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

	// BackingChecker, when set, checks whether an answered escalation's
	// referenced approval card, deploy/release run, or bead has closed so the
	// runner closes it automatically on reconcile ticks. Even when nil, the
	// runner still reconciles against local RuntimeState.ResolvedApprovals.
	BackingChecker BackingStateChecker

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
	// RecycleLoopWindow and RecycleLoopThreshold control when consecutive
	// unproductive recycles (0 wakes worked) mark the supervisor degraded and
	// raise a sev1 escalation; zero values use DefaultRecycleLoopWindow and
	// DefaultRecycleLoopThreshold.
	RecycleLoopWindow    time.Duration
	RecycleLoopThreshold int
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
	active                bool // a turn is active or a prompt was just accepted
	activeSince           time.Time
	awaitFreshSession     bool // drop stale pre-recycle events until the fresh session's EventAgentStart
	driverUp              bool
	upSince               time.Time
	delay                 time.Duration
	restart               Timer
	idle                  Timer
	turnTimer             Timer
	questionDeadlineTimer Timer
	questionDeadlineAt    time.Time
	pending               []Wake
	persistedWakes        []PendingWake
	anomalies             map[string]map[string]bool // source -> raised keys

	// per-session start-up baseline and recycle-loop tracking
	inBootstrap          bool
	sessionContextTokens int
	sessionStartTokens   int
	sessionWakesWorked   int
	turnIsWake           bool
	recycleIsWatermark   bool
	recycleIsOperator    bool
	recycleIsRoutine     bool
	unproductiveRecycles []time.Time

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
	triageWoken            map[string]bool
	triageFailed           map[string]bool
	autoAnswerAttempted    map[string]bool
	autoAnswerRunRuleCount map[string]int

	// pushedQuestions holds Hub-pushed worker-question payloads as fallbacks
	// when PendingQuestions misses or fails for that client (by prompt key).
	pushedQuestions map[string]pushedQuestion
}

type pushedQuestion struct {
	q     PendingQuestion
	fresh bool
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
	if cfg.RecycleLoopWindow <= 0 {
		cfg.RecycleLoopWindow = DefaultRecycleLoopWindow
	}
	if cfg.RecycleLoopThreshold <= 0 {
		cfg.RecycleLoopThreshold = DefaultRecycleLoopThreshold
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

		promptLaunchErrLogged:  map[string]bool{},
		triageWoken:            map[string]bool{},
		triageFailed:           map[string]bool{},
		autoAnswerAttempted:    map[string]bool{},
		autoAnswerRunRuleCount: map[string]int{},
		pushedQuestions:        map[string]pushedQuestion{},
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
	if n := len(s.DigestQueue); n > 0 {
		fmt.Fprintf(&b, "Pending daily ops digest queue: %d non-urgent item(s) waiting for the next digest flush.\n", n)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Run drives the harness and the loops until ctx ends (returning nil) or the
// driver is closed underneath it (ErrDriverClosed).
func (r *Runner) Run(ctx context.Context) error {
	if err := r.initState(ctx); err != nil {
		return err
	}
	var wg sync.WaitGroup
	hbCtx, stopHB := context.WithCancel(ctx)
	r.flowCtx = hbCtx
	defer func() {
		stopHB()
		wg.Wait()
		r.flowWG.Wait()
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

	var vaultC, tmpC, statusC, pluginC, flowC, promptC <-chan time.Time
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
		// Always on: it also fails open overdue triaging escalations.
		{true, PromptReconcileInterval, &promptC},
	} {
		if l.on && l.every > 0 {
			t := r.clock.NewTicker(l.every)
			defer t.Stop()
			*l.c = t.C()
		}
	}

	// Flush any due or stranded digest queue (for example after restarting with
	// digest batching disabled) before building the bootstrap prompt so the
	// prompt reflects the flushed escalation rather than a phantom pending flush.
	r.reconcileDigest()
	if err := r.startDriver(ctx); err != nil {
		return err
	}
	r.reconcilePrompts(ctx)
	r.reconcileAnswered(ctx)
	if vaultC != nil && ctx.Err() == nil {
		// Renew once at the start, not a whole interval later: a supervisor
		// restarted more often than renew_interval_minutes would otherwise
		// never renew.
		r.renewVault(ctx)
		r.flushWakes(ctx)
	}
	events := r.cfg.Driver.Events()
	for {
		var restartC, idleC, turnC, questionDeadlineC <-chan time.Time
		if r.restart != nil {
			restartC = r.restart.C()
		}
		if r.idle != nil {
			idleC = r.idle.C()
		}
		if r.turnTimer != nil {
			turnC = r.turnTimer.C()
		}
		if r.questionDeadlineTimer != nil {
			questionDeadlineC = r.questionDeadlineTimer.C()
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
			r.reconcileAnswered(ctx)
			r.reconcileDigest()
		case <-questionDeadlineC:
			r.questionDeadlineTimer = nil
			r.questionDeadlineAt = time.Time{}
			r.reconcilePrompts(ctx)
		case res := <-r.flowResults:
			r.onFlowResult(res)
			r.reconcilePrompts(ctx) // flows publish and resolve cards
		case <-idleC:
			r.idle = nil
			r.requestRecycle(ctx, fmt.Sprintf("idle for %d minutes", r.cfg.Runtime.IdleRecycleMinutes))
		case <-turnC:
			r.turnTimer = nil
			if r.active && len(r.pending) > 0 {
				r.forceRecycle(ctx, fmt.Sprintf("active turn exceeded %s with %d pending wake(s)", DefaultMaxTurnDuration, len(r.pending)), false)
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

// reconcileAnswered closes open DispositionAnswered escalations whose
// referenced approval card, deploy/release run, or bead has closed.
func (r *Runner) reconcileAnswered(ctx context.Context) {
	r.pass(ctx, func(c context.Context) {
		closed, err := NewEscalationStore(r.cfg.Store, r.clock).ReconcileAnswered(c, r.cfg.BackingChecker)
		if err != nil {
			r.cfg.Logf("reconciling answered escalations: %v", err)
		}
		for _, rec := range closed {
			r.cfg.Logf("answered escalation %s closed: %s", rec.ID, rec.CloseReason)
		}
	})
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
	var restored []PendingWake
	if _, err := r.cfg.Store.Update(func(s *RuntimeState) {
		s.SupervisorID = r.cfg.SupervisorID
		if r.cfg.Plugins != nil {
			applyPlugins(s, snap)
		}
		s.Degraded = false
		s.DegradedReason = ""
		closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
			return x.Flow == recycleLoopFlow && x.Kind == EscalationKindRecycleLoop && x.Target == r.cfg.SupervisorID, "supervisor restarted"
		}, true, r.clock.Now())
		restored = slices.Clone(s.PendingWakes)
	}); err != nil {
		return err
	}
	r.persistedWakes = restored
	r.pending = make([]Wake, 0, len(restored))
	for _, pw := range restored {
		if pw.Source == "" && pw.Summary == "" {
			continue
		}
		r.pending = append(r.pending, Wake{
			Source:           pw.Source,
			Summary:          pw.Summary,
			Detail:           pw.Detail,
			flow:             pw.Flow,
			kind:             pw.Kind,
			dedupKey:         pw.DedupKey,
			triageEscalation: pw.TriageEscalation,
			createdAt:        pw.CreatedAt,
		})
	}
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
	r.stopQuestionDeadlineTimer()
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
		r.scheduleRestart(ctx)
		return nil
	}
	r.driverUp = true
	r.resetSessionCounters()
	r.markTurnIdle()
	r.upSince = r.clock.Now()
	st := r.load()
	boot := r.cfg.Bootstrap(st)
	if r.prompt(ctx, boot) && boot != "" {
		r.inBootstrap = true
	}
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
func (r *Runner) scheduleRestart(ctx context.Context) {
	if r.driverUp {
		if r.sessionWakesWorked == 0 {
			r.recordUnproductiveRecycle(ctx, "harness exited before completing a wake")
		}
		r.failOpenAllTriage("supervisor LLM unavailable")
		r.untagEscalationWakes()
		r.failQuestionTriage()
	} else {
		r.recordUnproductiveRecycle(ctx, "harness failed to start")
	}
	r.driverUp = false
	r.awaitFreshSession = false
	r.resetSessionCounters()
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
		if r.inBootstrap {
			r.inBootstrap = false
			r.turnIsWake = false
			r.sessionStartTokens = r.sessionContextTokens
			if r.sessionStartTokens > 0 {
				r.update(func(s *RuntimeState) {
					bh := r.cfg.Runtime.TrimHighTokens
					if bh <= 0 {
						bh = s.Context.TrimHighTokens
					}
					s.Context.BaselineTokens = r.sessionStartTokens
					if eh := effectiveTrimHigh(bh, r.sessionStartTokens); eh > 0 {
						s.Context.TrimHighTokens = eh
					}
				})
			}
		} else if r.turnIsWake {
			r.turnIsWake = false
			r.sessionWakesWorked++
			r.clearRecycleLoop(ctx, "wake completed")
		}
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
			if r.inBootstrap {
				r.sessionContextTokens = max(r.sessionContextTokens, c.EstimatedTokens)
			} else {
				r.sessionContextTokens = c.EstimatedTokens
			}
			baseHigh := r.cfg.Runtime.TrimHighTokens
			if baseHigh <= 0 {
				baseHigh = c.TrimHighTokens
			}
			effHigh := effectiveTrimHigh(baseHigh, r.sessionStartTokens)
			if effHigh > 0 {
				c.TrimHighTokens = effHigh
			}
			c.BaselineTokens = r.sessionStartTokens
			r.update(func(s *RuntimeState) { s.Context = c })
			if !r.inBootstrap && r.cfg.Runtime.Harness == config.SupervisorHarnessAgy && effHigh > 0 && c.EstimatedTokens > effHigh {
				r.requestRecycleWithFlags(ctx, fmt.Sprintf("context tokens %d exceeded high watermark %d", c.EstimatedTokens, effHigh), true, false, false)
			}
			if r.active && effHigh > 0 && c.EstimatedTokens >= effHigh*forcedRecycleCeilingMultiplier {
				if r.cfg.Runtime.Harness == config.SupervisorHarnessAgy || r.load().RecyclePending {
					r.forceRecycle(ctx, fmt.Sprintf("context tokens %d exceeded hard ceiling %d while turn active", c.EstimatedTokens, effHigh*forcedRecycleCeilingMultiplier), false)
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
			r.scheduleRestart(ctx)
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
		r.stopQuestionDeadlineTimer()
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
	r.stopQuestionDeadlineTimer()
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
	r.forceRecycle(ctx, fmt.Sprintf("active turn exceeded %s with %d pending wake(s)", DefaultMaxTurnDuration, len(r.pending)), false)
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
		if in.Exception != nil {
			r.onServerWake(ctx, *in.Exception)
		}
	case InputControl:
		switch in.Action {
		case "trim":
			if err := r.call(ctx, r.cfg.Driver.TrimContext); err != nil && !errors.Is(err, ErrTrimUnsupported) {
				r.cfg.Logf("trim: %v", err)
			}
		case "recycle":
			if r.active && r.load().RecyclePending {
				r.forceRecycle(ctx, "operator forced recycle while turn active", true)
			} else {
				r.requestRecycleWithFlags(ctx, "operator request", false, true, false)
			}
		case "wake":
			w := Wake{Source: "operator", Summary: "operator requested a wake"}
			r.enqueueWake(w)
			r.notify(w)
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
func (r *Runner) onServerWake(ctx context.Context, e supervisorflows.WakeException) {
	if e.Flow == supervisorflows.ReleaseRunFlowName && e.Kind == wakeKindReleaseState {
		if snap, ok := releaseRunFromWake(e, r.clock.Now()); ok && isTerminalReleaseState(snap.State) {
			var closed []EscalationRecord
			r.update(func(s *RuntimeState) {
				closed = closeAnsweredForRun(s, snap.RunID, snap.Repo, "release run "+snap.RunID+" "+snap.State, r.clock.Now())
			})
			for _, c := range closed {
				r.cfg.Logf("release run %s %s: answered escalation %s closed", snap.RunID, snap.State, c.ID)
			}
		}
		return
	}
	isWorkerQuestion := e.Flow == QuestionWakeFlow && e.Kind == QuestionWakeKind
	if isWorkerQuestion && r.cfg.Prompts.Questions != nil && r.promptsActive() {
		if q, ok := pendingQuestionFromWake(e); ok {
			key := QuestionPromptKey(q.RepoID, q.RunID, q.QuestionID)
			r.pushedQuestions[key] = pushedQuestion{q: q, fresh: true}
		}
		r.reconcilePrompts(ctx)
		return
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
	case !isWorkerQuestion && r.digestPolicy().ShouldBatch(e):
		now := r.clock.Now()
		var dres digestEnqueueResult
		r.update(func(s *RuntimeState) { dres = enqueueDigestEntry(s, e, now) })
		if dres.Quiet {
			r.cfg.Logf("server flow %s: %s on an answered subject (escalation %s) did not get worse; kept quiet", e.Flow, e.Kind, dres.ID)
		} else {
			r.cfg.Logf("server flow %s: %s routed to daily ops digest (%d queued)", e.Flow, e.Kind, dres.Count)
		}
		if dres.Dropped > 0 {
			r.cfg.Logf("digest: queue cap (%d) exceeded; dropped %d oldest item(s)", maxDigestEntries, dres.Dropped)
		}
		if dres.Count >= maxDigestEntries {
			r.reconcileDigest()
		}
		return
	case !isWorkerQuestion && seedsEscalation(e):
		now := r.clock.Now()
		deadline := r.triageSeedDeadline(e, now)
		state = r.update(func(s *RuntimeState) { res = seedEscalation(s, e, false, now, deadline) })
		id = res.ID
		if res.Quiet {
			r.cfg.Logf("server flow %s: %s on an answered subject (escalation %s) did not get worse; kept quiet", e.Flow, e.Kind, id)
			return
		}
	}
	if !isWorkerQuestion && supervisorflows.IsOwnerDecisionKind(e.Flow, e.Kind, wakeSuggestedAction(e)) {
		r.cfg.Logf("server flow %s: %s (escalation %s) requires an owner decision; not waking the LLM", e.Flow, e.Kind, id)
		return
	}
	w := Wake{
		Source:   "flow:" + e.Flow,
		Summary:  fmt.Sprintf("%s exception (%s)", e.Kind, e.Severity),
		Detail:   e.Prompt(),
		flow:     e.Flow,
		kind:     e.Kind,
		dedupKey: e.DedupKey,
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
	r.enqueueWake(w)
	r.notify(w)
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
		r.turnIsWake = true
		return
	}
	r.enqueueWake(fallback)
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
			w := Wake{Source: source, Summary: a.Summary, dedupKey: source + "|" + a.Key}
			r.enqueueWake(w)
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
		r.turnIsWake = true
		r.mutatePending(func([]Wake) []Wake { return nil })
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
	r.mutatePending(func(pending []Wake) []Wake {
		pending = slices.DeleteFunc(pending, func(w Wake) bool {
			if w.triageKey == "" {
				return false
			}
			r.triageFailed[w.triageKey] = true
			return true
		})
		for i := range pending {
			if id := pending[i].triageEscalation; id != "" {
				pending[i].Summary = strings.Replace(pending[i].Summary, "[triaging escalation "+id+"]", "[escalation "+id+"]", 1)
				pending[i].triageEscalation = ""
			}
		}
		return pending
	})
}

// untagEscalationWakes rewrites the retained wakes of escalations that failed
// open: they are plain escalation notices now, no longer triage asks.
func (r *Runner) untagEscalationWakes() {
	r.mutatePending(func(pending []Wake) []Wake {
		for i := range pending {
			if id := pending[i].triageEscalation; id != "" {
				pending[i].Summary = strings.Replace(pending[i].Summary, "[triaging escalation "+id+"]", "[escalation "+id+"]", 1)
				pending[i].triageEscalation = ""
			}
		}
		return pending
	})
}

// failQuestionTriage fails open every question the session was triaging when
// the harness went down: the restarted session never re-receives a wake it
// already got (the bootstrap omits prompt panes), so each one is handed to
// the operator on the next prompt pass and its undelivered wake is dropped.
func (r *Runner) failQuestionTriage() {
	for key := range r.triageWoken {
		r.triageFailed[key] = true
	}
	r.mutatePending(func(pending []Wake) []Wake {
		return slices.DeleteFunc(pending, func(w Wake) bool { return w.triageKey != "" })
	})
}

// enqueueWake adds or updates a pending wake (deduping by dedupKey and capping
// durable wakes at maxPendingWakes with release wakes preferred) and persists
// durable wakes to RuntimeState.PendingWakes.
func (r *Runner) enqueueWake(w Wake) {
	if w.createdAt.IsZero() {
		w.createdAt = r.clock.Now().UTC()
	}
	r.mutatePending(func(pending []Wake) []Wake {
		if w.dedupKey != "" {
			if idx := slices.IndexFunc(pending, func(x Wake) bool { return x.dedupKey == w.dedupKey }); idx >= 0 {
				pending[idx] = w
				return pending
			}
		}
		pending = append(pending, w)
		return prunePendingWakes(pending)
	})
}

// mutatePending is the single mutation point for r.pending; it keeps
// RuntimeState.PendingWakes in sync with the durable subset of r.pending.
func (r *Runner) mutatePending(fn func([]Wake) []Wake) {
	r.pending = fn(r.pending)
	r.syncPendingWakes()
}

func (r *Runner) syncPendingWakes() {
	next := durablePendingWakes(r.pending)
	if slices.Equal(next, r.persistedWakes) {
		return
	}
	r.update(func(s *RuntimeState) { s.PendingWakes = slices.Clone(next) })
	r.persistedWakes = next
}

func isReleaseWake(w Wake) bool {
	return w.flow == supervisorflows.ReleaseRunFlowName ||
		w.Source == "flow:"+supervisorflows.ReleaseRunFlowName ||
		strings.HasPrefix(w.kind, "release-")
}

func prunePendingWakes(pending []Wake) []Wake {
	durable := 0
	for _, w := range pending {
		if w.triageKey == "" {
			durable++
		}
	}
	for durable > maxPendingWakes {
		evict := slices.IndexFunc(pending, func(w Wake) bool { return w.triageKey == "" && !isReleaseWake(w) })
		if evict < 0 {
			evict = slices.IndexFunc(pending, func(w Wake) bool { return w.triageKey == "" })
		}
		if evict < 0 {
			break
		}
		pending = slices.Delete(pending, evict, evict+1)
		durable--
	}
	return pending
}

func durablePendingWakes(pending []Wake) []PendingWake {
	var out []PendingWake
	for _, w := range pending {
		if w.triageKey != "" {
			continue
		}
		out = append(out, PendingWake{
			Source:           w.Source,
			Summary:          w.Summary,
			Detail:           w.Detail,
			Flow:             w.flow,
			Kind:             w.kind,
			DedupKey:         w.dedupKey,
			TriageEscalation: w.triageEscalation,
			CreatedAt:        w.createdAt,
		})
	}
	return out
}

func effectiveTrimHigh(high, start int) int {
	if high <= 0 || start <= 0 {
		return high
	}
	return max(high, start+min(high/2, 60000))
}

func (r *Runner) resetSessionCounters() {
	r.inBootstrap = false
	r.sessionContextTokens = 0
	r.sessionStartTokens = 0
	r.sessionWakesWorked = 0
	r.turnIsWake = false
	r.recycleIsWatermark = false
	r.recycleIsOperator = false
	r.recycleIsRoutine = false
}

func (r *Runner) recordUnproductiveRecycle(ctx context.Context, reason string) {
	now := r.clock.Now()
	cutoff := now.Add(-r.cfg.RecycleLoopWindow)
	r.unproductiveRecycles = slices.DeleteFunc(r.unproductiveRecycles, func(ts time.Time) bool {
		return ts.Before(cutoff)
	})
	r.unproductiveRecycles = append(r.unproductiveRecycles, now)
	if len(r.unproductiveRecycles) < r.cfg.RecycleLoopThreshold {
		return
	}
	degradedReason := fmt.Sprintf("session recycle loop: %d consecutive sessions recycled within %s without completing a wake", len(r.unproductiveRecycles), r.cfg.RecycleLoopWindow)
	if reason != "" {
		degradedReason += fmt.Sprintf(" (last: %s)", reason)
	}
	r.update(func(s *RuntimeState) {
		s.Degraded = true
		s.DegradedReason = degradedReason
	})
	escStore := NewEscalationStore(r.cfg.Store, r.clock)
	fields := EscalationFields{
		Flow:           recycleLoopFlow,
		Kind:           EscalationKindRecycleLoop,
		Target:         r.cfg.SupervisorID,
		Summary:        fmt.Sprintf("Supervisor %s stuck in session recycle loop (%d sessions in %s without completing a wake)", r.cfg.SupervisorID, len(r.unproductiveRecycles), r.cfg.RecycleLoopWindow),
		Diagnosis:      degradedReason,
		Recommendation: "Inspect supervisor runtime-state.json and [supervisor.runtime] trim_high_tokens, then restart or recycle the supervisor.",
		AtRisk:         []string{supervisorflows.AtRiskProduction, supervisorflows.AtRiskRelease},
		Blocking:       true,
		Impact:         "Supervisor is recycling before working wakes; release reviews, failure diagnoses and fleet alerts are stalled.",
		Cause:          recycleLoopCause,
	}
	if _, _, err := escStore.Record(ctx, fields); err != nil {
		r.cfg.Logf("recording session-recycle-loop escalation failed: %v", err)
	}
}

func (r *Runner) clearRecycleLoop(_ context.Context, reason string) {
	r.unproductiveRecycles = nil
	r.update(func(s *RuntimeState) {
		if !s.Degraded && s.DegradedReason == "" && !slices.ContainsFunc(s.Escalations, func(x EscalationRecord) bool {
			return x.Flow == recycleLoopFlow && x.Kind == EscalationKindRecycleLoop && x.Target == r.cfg.SupervisorID
		}) {
			return
		}
		s.Degraded = false
		s.DegradedReason = ""
		closeEscalationsWhere(s, func(x EscalationRecord) (bool, string) {
			return x.Flow == recycleLoopFlow && x.Kind == EscalationKindRecycleLoop && x.Target == r.cfg.SupervisorID, reason
		}, true, r.clock.Now())
	})
}

// requestRecycle marks a routine recycle (idle or plugin fingerprint change)
// pending for reason (keeping the first reason) and runs it now when nothing
// blocks it.
func (r *Runner) requestRecycle(ctx context.Context, reason string) {
	r.requestRecycleWithFlags(ctx, reason, false, false, true)
}

func (r *Runner) requestRecycleWithFlags(ctx context.Context, reason string, watermark, operator, routine bool) {
	var alreadyPending bool
	r.update(func(s *RuntimeState) {
		alreadyPending = s.RecyclePending
		if !s.RecyclePending {
			s.RequestRecycle(reason)
		}
	})
	if !alreadyPending {
		r.recycleIsWatermark = watermark
		r.recycleIsOperator = operator
		r.recycleIsRoutine = routine
	} else if !watermark {
		// A non-watermark recycle (e.g. operator or plugin change) overrides
		// watermark deferral so it can proceed promptly.
		r.recycleIsWatermark = false
		if operator {
			r.recycleIsOperator = true
		}
	}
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
	if r.recycleIsWatermark && r.sessionWakesWorked == 0 && len(r.pending) > 0 {
		return
	}
	r.recycleSession(ctx, st, false)
}

// forceRecycle aborts a wedged active turn and starts a fresh session via the
// clean recycle path, resetting r.active so pending wakes can flush.
func (r *Runner) forceRecycle(ctx context.Context, reason string, operator bool) {
	if !r.driverUp {
		return
	}
	r.cfg.Logf("forcing session recycle: %s", reason)
	r.recycleIsWatermark = false
	r.recycleIsOperator = operator
	r.recycleIsRoutine = false
	st := r.update(func(s *RuntimeState) {
		s.RequestRecycle(reason)
	})
	if err := r.call(ctx, r.cfg.Driver.Abort); err != nil {
		r.cfg.Logf("forced recycle abort failed: %v", err)
		if errors.Is(err, ErrNotRunning) {
			r.update(func(s *RuntimeState) { s.ClearRecycle() })
			if r.restart == nil {
				r.scheduleRestart(ctx)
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
			r.scheduleRestart(ctx)
		}
		return
	}
	unproductive := !r.recycleIsOperator && r.sessionWakesWorked == 0 && (!r.recycleIsRoutine || len(r.pending) > 0)
	reason := st.RecycleReason
	r.resetTriageWakes()
	r.update(func(s *RuntimeState) {
		s.SessionGeneration++
		s.ClearRecycle()
		if r.cfg.Plugins != nil {
			applyPlugins(s, snap)
		}
	})
	r.resetSessionCounters()
	if unproductive {
		r.recordUnproductiveRecycle(ctx, reason)
	}
	if forced {
		r.awaitFreshSession = true
	}
	if boot != "" {
		r.inBootstrap = true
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
