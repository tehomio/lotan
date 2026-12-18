package supervisorrun

import (
	"context"
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Flow scheduling (design deterministic-supervisor-flows §3). Flows run in Go
// off the orchestrator goroutine; a tick that finds nothing to escalate
// records its metrics and nothing else, so a quiet tick wakes the LLM never.

const (
	// FlowPollInterval is how often the runner checks which periodic flows
	// are due.
	FlowPollInterval = 10 * time.Second
	// DefaultFlowTimeout bounds one flow run.
	DefaultFlowTimeout = 10 * time.Minute

	// maxFlowErrorBytes caps the error text kept in runtime-state.json.
	maxFlowErrorBytes = 256
)

// Control actions that run a flow on demand, by the flow each one triggers.
var controlFlows = map[string]string{
	"self_release": "self_release",
}

type flowResult struct {
	name    string
	trigger string
	wakes   []supervisorflows.WakeException
	err     error
}

// stateCounters backs supervisorflows.Counters with the reset_counters map of
// runtime-state.json.
type stateCounters struct{ store *Store }

func (c stateCounters) Get(key string) int {
	s, err := c.store.Load()
	if err != nil {
		return 0
	}
	return s.ResetCounters[key]
}

func (c stateCounters) Add(key string, delta int) (int, error) {
	var n int
	_, err := c.store.Update(func(s *RuntimeState) {
		if s.ResetCounters == nil {
			s.ResetCounters = map[string]int{}
		}
		s.ResetCounters[key] += delta
		n = s.ResetCounters[key]
	})
	return n, err
}

// onFlowPoll starts every periodic flow whose interval has elapsed.
func (r *Runner) onFlowPoll() {
	now := r.clock.Now()
	for _, pf := range r.cfg.Flows.Periodic(r.cfg.FlowEnv.Config) {
		last, ran := r.flowLast[pf.Name]
		if ran && now.Sub(last) < pf.Interval {
			continue
		}
		r.startFlow(pf.Name, supervisorflows.TriggerPeriodic)
	}
}

// startFlow runs one tick of the named flow in the background, single-flight
// per flow, and reports whether it started.
func (r *Runner) startFlow(name, trigger string) bool {
	if r.flowBusy[name] {
		r.cfg.Logf("flow %s is still running; %s trigger skipped", name, trigger)
		return false
	}
	r.flowBusy[name] = true
	env := r.cfg.FlowEnv
	env.Now = r.clock.Now()
	env.Trigger = trigger
	env.Counters = stateCounters{store: r.cfg.Store}
	if env.Logf == nil {
		env.Logf = r.cfg.Logf
	}
	r.flowLast[name] = env.Now
	parent := r.flowCtx
	r.flowWG.Add(1)
	go func() {
		defer r.flowWG.Done()
		ctx, cancel := context.WithTimeout(parent, r.flowTimeout(name))
		defer cancel()
		wakes, err := r.cfg.Flows.Run(ctx, name, env)
		select {
		case r.flowResults <- flowResult{name: name, trigger: trigger, wakes: wakes, err: err}:
		case <-parent.Done():
		}
	}()
	return true
}

// flowTimeout is the bound on one run of the named flow: the flow's own when it
// declares one, else the runner's FlowTimeout.
func (r *Runner) flowTimeout(name string) time.Duration {
	if f, ok := r.cfg.Flows.Get(name); ok {
		if tf, ok := f.(supervisorflows.TimeoutFlow); ok && tf.RunTimeout() > r.cfg.FlowTimeout {
			return tf.RunTimeout()
		}
	}
	return r.cfg.FlowTimeout
}

// onFlowResult records a finished flow run and queues its exceptions as wakes.
func (r *Runner) onFlowResult(res flowResult) {
	delete(r.flowBusy, res.name)
	errText := ""
	if res.err != nil {
		errText = supervisorflows.Scrub(res.err.Error(), maxFlowErrorBytes)
		r.cfg.Logf("flow %s (%s): %s", res.name, res.trigger, errText)
	}
	now := r.clock.Now()
	r.update(func(s *RuntimeState) {
		if s.Flows == nil {
			s.Flows = map[string]FlowStatus{}
		}
		st := s.Flows[res.name]
		st.LastRunAt, st.LastTrigger, st.LastError = now, res.trigger, errText
		st.Runs++
		st.Wakes += len(res.wakes)
		s.Flows[res.name] = st
	})
	for _, e := range res.wakes {
		w := Wake{
			Source: "flow:" + res.name,
			// Only the flow-chosen kind rides outside the envelope: every
			// other field can carry external text and stays framed.
			Summary: fmt.Sprintf("%s exception (%s)", e.Kind, e.Severity),
			Detail:  e.Prompt(),
		}
		r.pending = append(r.pending, w)
		r.notify(w)
	}
	if res.err != nil && res.trigger == supervisorflows.TriggerExplicit {
		// The operator asked for this run; silence would hide that it failed.
		w := Wake{Source: "operator", Summary: fmt.Sprintf("explicit run of flow %s failed: %s", res.name, errText)}
		r.pending = append(r.pending, w)
		r.notify(w)
	}
	if res.name == supervisorflows.DeployFlowName {
		r.rerunDeploy(res.wakes)
	}
}

// rerunDeploy runs the deploy flow again when a card approved during the tick
// that just finished was not dispatched by it. A card that tick dispatched
// already has its deploy-exec wake: a second tick right away would see it
// dispatched before any subagent runs and report it finished unclosed.
func (r *Runner) rerunDeploy(wakes []supervisorflows.WakeException) {
	if len(r.deployRerun) == 0 {
		return
	}
	for _, w := range wakes {
		if w.Kind != supervisorflows.WakeDeployExec {
			continue
		}
		if id, ok := w.Facts["card_id"].(string); ok {
			delete(r.deployRerun, id)
		}
	}
	if len(r.deployRerun) == 0 {
		return
	}
	// One rerun answers every remaining approval: it reads them all.
	clear(r.deployRerun)
	r.startFlow(supervisorflows.DeployFlowName, supervisorflows.TriggerPeriodic)
}

// controlFlow runs the flow an operator control action names. A runner with no
// such flow, or one that is already running it, says so instead of dropping
// the request.
func (r *Runner) controlFlow(action string) {
	name := controlFlows[action]
	if r.cfg.Flows != nil {
		if _, ok := r.cfg.Flows.Get(name); ok {
			if !r.startFlow(name, supervisorflows.TriggerExplicit) {
				r.operatorWake(fmt.Sprintf("%s requested but flow %s is already running", action, name))
			}
			return
		}
	}
	r.operatorWake(fmt.Sprintf("%s requested but flow %s is not registered on this supervisor", action, name))
}

func (r *Runner) operatorWake(summary string) {
	w := Wake{Source: "operator", Summary: summary}
	r.pending = append(r.pending, w)
	r.notify(w)
}
