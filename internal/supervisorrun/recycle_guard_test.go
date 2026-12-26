package supervisorrun

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func releaseReviewWake(runID string) supervisorflows.WakeException {
	return supervisorflows.WakeException{
		Schema:   supervisorflows.WakeSchema,
		Flow:     supervisorflows.ReleaseRunFlowName,
		Kind:     "release-review-needed",
		Severity: supervisorflows.WakeActionable,
		Repo:     "tehomio/lotan",
		Target:   runID,
		Summary:  "Combined-change review needed for release run " + runID,
		DedupKey: fmt.Sprintf("release_run|release-review-needed|tehomio/lotan|%s", runID),
	}
}

func TestBootstrapBaselineAllowsQueuedReleaseWakeBeforeRecycle(t *testing.T) {
	t.Run("start-up above trim_high_tokens delivers release wake and raises effective watermark", func(t *testing.T) {
		g := newRig(t, func(c *RunnerConfig) {
			c.Runtime.Harness = config.SupervisorHarnessAgy
			c.Runtime.TrimHighTokens = 70000
		})
		ctx := context.Background()
		g.prompt() // bootstrap turn active

		// Queue an actionable release-review-needed wake while bootstrap is reading skills.
		we := releaseReviewWake("9d2abcf1")
		if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
			t.Fatal(err)
		}

		// Start-up reading alone crosses trim_high_tokens (72510 > 70000).
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 72510, TrimHighTokens: 70000},
		}
		eventually(t, "bootstrap context stats persisted", func() bool {
			return g.state().Context.EstimatedTokens == 72510
		})

		// Bootstrap ends: must NOT recycle before working the queued release wake.
		g.drv.emit(EventAgentEnd)
		wakePrompt := g.prompt()
		if !strings.Contains(wakePrompt, "release-review-needed") || !strings.Contains(wakePrompt, "9d2abcf1") {
			t.Fatalf("wake prompt = %q, want queued release-review-needed wake for 9d2abcf1", wakePrompt)
		}
		select {
		case boot := <-g.drv.newSessions:
			t.Fatalf("recycled before working queued release wake: %q", boot)
		default:
		}

		// Effective watermark is start + min(high/2, 60000) = 72510 + 35000 = 107510.
		eventually(t, "effective trim high persisted", func() bool {
			c := g.state().Context
			return c.BaselineTokens == 72510 && c.TrimHighTokens == 107510
		})

		// Working tokens below 107510 do not schedule a recycle.
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 100000, TrimHighTokens: 70000},
		}
		eventually(t, "working context stats persisted", func() bool {
			return g.state().Context.EstimatedTokens == 100000
		})
		if s := g.state(); s.RecyclePending {
			t.Fatalf("RecyclePending set at 100000 below effective high 107510: %q", s.RecycleReason)
		}

		// Crossing 107510 schedules a recycle, which runs once the wake turn settles.
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 110000, TrimHighTokens: 70000},
		}
		eventually(t, "watermark recycle pending above effective high", func() bool {
			return g.state().RecyclePending
		})
		g.drv.emit(EventAgentEnd)
		boot := mustReceive(t, g.drv.newSessions, "post-wake watermark recycle")
		if !strings.Contains(boot, "110000") || !strings.Contains(boot, "107510") {
			t.Errorf("bootstrap = %q, want effective watermark 107510 in reason", boot)
		}
	})

	t.Run("watermark recycle defers while session has worked zero wakes and a wake is pending", func(t *testing.T) {
		g := newRig(t, func(c *RunnerConfig) {
			c.Runtime.Harness = config.SupervisorHarnessAgy
			c.Runtime.TrimHighTokens = 70000
		})
		ctx := context.Background()
		g.prompt() // bootstrap active

		// Start-up tokens (~30000) stay below trim_high_tokens (70000); effective high stays 70000.
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 30000, TrimHighTokens: 70000},
		}
		eventually(t, "bootstrap 30000 persisted", func() bool {
			return g.state().Context.EstimatedTokens == 30000
		})
		g.drv.emit(EventAgentEnd)
		eventually(t, "bootstrap baseline persisted", func() bool {
			return g.state().Context.BaselineTokens == 30000
		})

		// A non-wake turn runs before any wake has been worked (sessionWakesWorked == 0).
		// Queue a wake and cross the effective limit (75000 > 70000) while that turn is active.
		g.drv.emit(EventAgentStart)
		g.sync()
		we := releaseReviewWake("defer-1")
		if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "pending wake persisted", func() bool {
			return len(g.state().PendingWakes) == 1
		})
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 75000, TrimHighTokens: 70000},
		}
		eventually(t, "watermark recycle pending", func() bool {
			return g.state().RecyclePending
		})

		// When the non-wake turn ends with sessionWakesWorked==0 && len(pending)>0,
		// maybeRecycle defers the watermark recycle so the queued wake is worked first.
		g.drv.emit(EventAgentEnd)
		if p := g.prompt(); !strings.Contains(p, "defer-1") {
			t.Fatalf("wake prompt = %q, want defer-1", p)
		}
		select {
		case boot := <-g.drv.newSessions:
			t.Fatalf("recycled before working queued wake: %q", boot)
		default:
		}

		// Once the wake turn finishes (sessionWakesWorked == 1), the deferred recycle runs.
		g.drv.emit(EventAgentEnd)
		boot := mustReceive(t, g.drv.newSessions, "post-wake deferred watermark recycle")
		if !strings.Contains(boot, "75000") || !strings.Contains(boot, "70000") {
			t.Errorf("bootstrap = %q, want 75000 and 70000 in reason", boot)
		}
	})

	t.Run("start-up exceeding hard ceiling still force-recycles during bootstrap", func(t *testing.T) {
		g := newRig(t, func(c *RunnerConfig) {
			c.Runtime.Harness = config.SupervisorHarnessAgy
			c.Runtime.TrimHighTokens = 70000
		})
		g.prompt() // bootstrap active

		// Soft watermark is suppressed during bootstrap, but hard ceiling (2x = 140000) still fires.
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 145000, TrimHighTokens: 70000},
		}
		mustReceive(t, g.drv.aborts, "bootstrap hard ceiling abort")
		boot := mustReceive(t, g.drv.newSessions, "bootstrap hard ceiling new session")
		if !strings.Contains(boot, "hard ceiling") {
			t.Errorf("bootstrap = %q, want hard ceiling reason", boot)
		}
	})
}

func TestRecycleLoopRaisesSev1EscalationAndDegradedUntilWakeFinishes(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Harness = config.SupervisorHarnessAgy
		c.Runtime.TrimHighTokens = 70000
		c.Runtime.IdleRecycleMinutes = 1
		c.RecycleLoopWindow = 10 * time.Minute
		c.RecycleLoopThreshold = 3
	})
	ctx := context.Background()
	g.prompt() // session 0 bootstrap

	// Operator-initiated recycle with 0 wakes worked must NOT count toward the loop.
	g.settle()
	if err := g.runner.Send(ctx, Input{Kind: InputControl, Action: "recycle"}); err != nil {
		t.Fatal(err)
	}
	mustReceive(t, g.drv.newSessions, "operator recycle")
	g.drv.emit(EventAgentStart)

	// 3 automatic unproductive recycles (via hard ceiling during bootstrap) within 10m.
	for i := range 3 {
		g.clock.Advance(time.Minute)
		g.drv.events <- DriverEvent{
			Kind:    EventContextStats,
			Context: &ContextMeter{EstimatedTokens: 150000, TrimHighTokens: 70000},
		}
		mustReceive(t, g.drv.aborts, fmt.Sprintf("auto recycle %d abort", i+1))
		mustReceive(t, g.drv.newSessions, fmt.Sprintf("auto recycle %d new session", i+1))
		g.drv.emit(EventAgentStart)
	}

	eventually(t, "supervisor marked degraded with sev1 escalation", func() bool {
		s := g.state()
		return s.Degraded && s.DegradedReason != "" && len(s.Escalations) == 1
	})
	st := g.state()
	esc := st.Escalations[0]
	if esc.Flow != "runtime" || esc.Kind != EscalationKindRecycleLoop || esc.Target != "host:default" {
		t.Fatalf("escalation identity = %+v, want flow=runtime kind=%s target=host:default", esc, EscalationKindRecycleLoop)
	}
	if esc.Severity != supervisorflows.Sev1 || !esc.Blocking || esc.Cause != "supervisor:recycle-loop" {
		t.Fatalf("escalation classification = sev:%s blocking:%v cause:%q, want sev1 blocking cause=supervisor:recycle-loop", esc.Severity, esc.Blocking, esc.Cause)
	}
	if !slices.Contains(esc.AtRisk, supervisorflows.AtRiskProduction) || !slices.Contains(esc.AtRisk, supervisorflows.AtRiskRelease) {
		t.Fatalf("escalation at_risk = %v, want production and release", esc.AtRisk)
	}
	if esc.Summary == "" || esc.Diagnosis == "" {
		t.Fatalf("escalation summary/diagnosis must be populated: %+v", esc)
	}
	// RuntimeStateProto must carry Degraded and DegradedReason.
	pb := RuntimeStateProto(st, false)
	if !pb.GetDegraded() || pb.GetDegradedReason() != st.DegradedReason {
		t.Fatalf("RuntimeStateProto degraded = (%v, %q), want (true, %q)", pb.GetDegraded(), pb.GetDegradedReason(), st.DegradedReason)
	}

	// Recording the recycle-loop escalation must NOT wake the looping session.
	g.settle()
	g.noPrompt()

	// Once a wake is delivered and finishes, degraded state and escalation clear.
	we := releaseReviewWake("recover-1")
	if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
		t.Fatal(err)
	}
	if p := g.prompt(); !strings.Contains(p, "recover-1") {
		t.Fatalf("wake prompt = %q, want recover-1", p)
	}
	g.settle()
	eventually(t, "degraded cleared and escalation closed after wake finishes", func() bool {
		s := g.state()
		return !s.Degraded && s.DegradedReason == "" && len(s.Escalations) == 0 && len(s.RecentlyClosed) == 1
	})
}

func TestUndeliveredReleaseWakeSurvivesRecycleForcedRecycleAndRestart(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Harness = config.SupervisorHarnessAgy
		c.Runtime.TrimHighTokens = 70000
	})
	ctx := context.Background()
	g.prompt() // bootstrap active

	// Enqueue an actionable release wake while bootstrap is active.
	we := releaseReviewWake("survive-9d2abcf1")
	if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "pending wake persisted in runtime-state.json", func() bool {
		s := g.state()
		return len(s.PendingWakes) == 1 && s.PendingWakes[0].Kind == "release-review-needed" && s.PendingWakes[0].DedupKey == we.DedupKey
	})

	// Duplicate wake with same DedupKey must not create a second entry.
	if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
		t.Fatal(err)
	}
	g.sync()
	if got := len(g.state().PendingWakes); got != 1 {
		t.Fatalf("PendingWakes after duplicate = %d, want 1", got)
	}

	// 1. Survives clean recycle (operator recycle while turn is active -> runs on settle).
	if err := g.runner.Send(ctx, Input{Kind: InputControl, Action: "recycle"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "operator recycle pending", func() bool { return g.state().RecyclePending })
	g.drv.emit(EventAgentEnd)
	mustReceive(t, g.drv.newSessions, "clean recycle new session")
	if got := len(g.state().PendingWakes); got != 1 {
		t.Fatalf("PendingWakes after clean recycle = %d, want 1", got)
	}

	// 2. Survives forced recycle (hard ceiling during new bootstrap).
	g.drv.events <- DriverEvent{
		Kind:    EventContextStats,
		Context: &ContextMeter{EstimatedTokens: 150000, TrimHighTokens: 70000},
	}
	mustReceive(t, g.drv.aborts, "forced recycle abort")
	mustReceive(t, g.drv.newSessions, "forced recycle new session")
	if got := len(g.state().PendingWakes); got != 1 {
		t.Fatalf("PendingWakes after forced recycle = %d, want 1", got)
	}

	// 3. Survives full Runner restart on the same Store.
	g.stop()
	g.drv = newFakeDriver()
	g.start(func(c *RunnerConfig) {
		c.Runtime.Harness = config.SupervisorHarnessAgy
		c.Runtime.TrimHighTokens = 70000
	})
	g.prompt() // restarted runner's bootstrap turn
	if got := len(g.state().PendingWakes); got != 1 {
		t.Fatalf("PendingWakes during restarted bootstrap = %d, want 1", got)
	}

	// After restarted bootstrap settles, the wake is delivered and cleared from PendingWakes.
	g.drv.emit(EventAgentEnd)
	delivered := g.prompt()
	if !strings.Contains(delivered, "survive-9d2abcf1") {
		t.Fatalf("delivered prompt = %q, want survive-9d2abcf1", delivered)
	}
	eventually(t, "PendingWakes cleared after delivery", func() bool {
		return len(g.state().PendingWakes) == 0
	})
}

func TestPendingWakesCapPrefersRelease(t *testing.T) {
	// Hold bootstrap open and enqueue one release wake plus 40 non-release
	// wakes: durable cap is maxPendingWakes and the release wake is never
	// evicted in favor of non-release wakes.
	g := newRig(t, nil)
	ctx := context.Background()
	g.prompt() // hold bootstrap turn open

	rel := releaseReviewWake("run-1")
	if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &rel}); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		we := supervisorflows.WakeException{
			Schema:   supervisorflows.WakeSchema,
			Flow:     "status",
			Kind:     "status-anomaly",
			Severity: supervisorflows.WakeActionable,
			Repo:     "tehomio/lotan",
			Target:   fmt.Sprintf("a-%d", i),
			Summary:  fmt.Sprintf("status anomaly %d", i),
			DedupKey: fmt.Sprintf("status|a-%d", i),
		}
		if err := g.runner.Send(ctx, Input{Kind: InputWake, Exception: &we}); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "all 40 non-release wakes processed", func() bool {
		return slices.ContainsFunc(g.state().PendingWakes, func(w PendingWake) bool {
			return w.DedupKey == "status|a-39"
		})
	})

	st := g.state()
	if len(st.PendingWakes) != maxPendingWakes {
		t.Fatalf("len(PendingWakes) = %d, want %d", len(st.PendingWakes), maxPendingWakes)
	}
	if !slices.ContainsFunc(st.PendingWakes, func(w PendingWake) bool { return w.DedupKey == rel.DedupKey }) {
		t.Fatalf("release wake evicted from PendingWakes: %+v", st.PendingWakes)
	}
}

func TestIdleAndPluginRecyclesWithoutPendingWakesNeverDegrade(t *testing.T) {
	plugins := &fakePlugins{fp: "fp-0"}
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Harness = config.SupervisorHarnessAgy
		c.Runtime.IdleRecycleMinutes = 3
		c.RecycleLoopWindow = 10 * time.Minute
		c.RecycleLoopThreshold = 3
		c.Plugins = plugins
	})
	g.prompt() // session 0 bootstrap

	// 3 consecutive idle recycles with no waiting wakes must not degrade.
	for i := range 3 {
		g.settle()
		g.clock.waitForCount(3*time.Minute, i+1)
		g.clock.Advance(3 * time.Minute)
		mustReceive(t, g.drv.newSessions, fmt.Sprintf("idle recycle %d", i+1))
	}
	// 2 plugin-fingerprint recycles with no waiting wakes must not degrade either.
	for i := range 2 {
		g.settle()
		plugins.set(fmt.Sprintf("fp-%d", i+1))
		g.clock.waitFor(PluginPollInterval)
		g.clock.Advance(PluginPollInterval)
		mustReceive(t, g.drv.newSessions, fmt.Sprintf("plugin recycle %d", i+1))
	}
	g.settle()
	st := g.state()
	if st.Degraded || st.DegradedReason != "" || len(st.Escalations) != 0 {
		t.Fatalf("quiet supervisor after idle/plugin recycles = degraded:%v reason:%q escalations:%d, want healthy",
			st.Degraded, st.DegradedReason, len(st.Escalations))
	}
}

func TestRepeatedStartFailuresMarkDegradedAndEscalate(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.Harness = config.SupervisorHarnessAgy
		c.BackoffMin = time.Second
		c.BackoffMax = 5 * time.Second
		c.RecycleLoopWindow = 10 * time.Minute
		c.RecycleLoopThreshold = 3
		d := c.Driver.(*fakeDriver)
		d.failStart(1, errBoom)
		d.failStart(2, errBoom)
		d.failStart(3, errBoom)
	})

	// 1st start fails at startup -> 1s backoff -> 2nd fails -> 2s backoff -> 3rd fails.
	g.clock.waitFor(time.Second)
	g.clock.Advance(time.Second)
	g.clock.waitFor(2 * time.Second)
	g.clock.Advance(2 * time.Second)

	eventually(t, "repeated start failures mark degraded with sev1 escalation", func() bool {
		s := g.state()
		return s.Degraded && s.DegradedReason != "" && len(s.Escalations) == 1
	})
	st := g.state()
	esc := st.Escalations[0]
	if esc.Kind != EscalationKindRecycleLoop || esc.Severity != supervisorflows.Sev1 {
		t.Fatalf("escalation = kind:%s sev:%s, want %s sev1", esc.Kind, esc.Severity, EscalationKindRecycleLoop)
	}
}
