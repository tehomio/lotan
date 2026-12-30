package supervisorrun

import (
	"context"
	"fmt"
	"slices"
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

func (r *Runner) flowPollInterval() time.Duration {
	if r.cfg.FlowPollInterval > 0 {
		return r.cfg.FlowPollInterval
	}
	return FlowPollInterval
}

// Control actions that run a flow on demand, by the flow each one triggers.
var controlFlows = map[string]string{
	"self_release": "self_release",
}

type flowResult struct {
	name    string
	trigger string
	wakes   []supervisorflows.WakeException
	report  supervisorflows.FlowReport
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
		rep, err := r.cfg.Flows.RunReport(ctx, name, env)
		select {
		case r.flowResults <- flowResult{name: name, trigger: trigger, wakes: rep.Wakes, report: rep, err: err}:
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

// onFlowResult records a finished flow run, closes the escalations whose
// cause the run reported cleared or whose level key it stopped emitting, and
// queues its exceptions as wakes. A non-actionable exception, and a sev1 one
// whatever its wake severity, opens (or merges into) its escalation. One on a
// subject the operator answered whose state did not get worse is quiet: it
// is logged and never reaches the LLM.
func (r *Runner) onFlowResult(res flowResult) {
	delete(r.flowBusy, res.name)
	errText := ""
	if res.err != nil {
		errText = supervisorflows.Scrub(res.err.Error(), maxFlowErrorBytes)
		r.cfg.Logf("flow %s (%s): %s", res.name, res.trigger, errText)
	}
	now := r.clock.Now()
	policy := r.digestPolicy()
	var pruned, cleared []EscalationRecord
	var clearedDigest []DigestEntry
	seeded := make([]seedResult, len(res.wakes))
	batched := make([]bool, len(res.wakes))
	digestResults := make([]digestEnqueueResult, len(res.wakes))
	state := r.update(func(s *RuntimeState) {
		if s.Flows == nil {
			s.Flows = map[string]FlowStatus{}
		}
		fs := s.Flows[res.name]
		fs.LastRunAt, fs.LastTrigger, fs.LastError = now, res.trigger, errText
		fs.Runs++
		fs.Wakes += len(res.wakes)
		s.Flows[res.name] = fs
		clearedDigest = clearDigestCauses(s, res.name, res.report.Cleared)
		cleared = clearCauses(s, res.name, res.report.Cleared, now)
		if res.err == nil {
			pruned = pruneEscalations(s, res.name, res.report, now)
		}
		for i, e := range res.wakes {
			if e.Flow == "" {
				e.Flow = res.name
			}
			if policy.ShouldBatch(e) {
				batched[i] = true
				digestResults[i] = enqueueDigestEntry(s, e, now)
				continue
			}
			if seedsEscalation(e) {
				seeded[i] = seedEscalation(s, e, r.flowTracks(res.name, e.Kind), now, time.Time{})
			}
		}
	})
	for _, d := range clearedDigest {
		r.cfg.Logf("flow %s: digest item %s (%s) removed: cause cleared", res.name, d.ID, d.Kind)
	}
	for _, c := range cleared {
		r.cfg.Logf("flow %s: escalation %s closed: %s", res.name, c.ID, c.CloseReason)
	}
	for _, c := range pruned {
		r.cfg.Logf("flow %s: escalation %s closed: condition no longer holds", res.name, c.ID)
	}
	for i, e := range res.wakes {
		if batched[i] {
			if digestResults[i].Quiet {
				r.cfg.Logf("flow %s: %s on an answered subject (escalation %s) did not get worse; kept quiet", res.name, e.Kind, digestResults[i].ID)
			} else {
				r.cfg.Logf("flow %s: %s routed to daily ops digest (%d queued)", res.name, e.Kind, digestResults[i].Count)
			}
			if digestResults[i].Dropped > 0 {
				r.cfg.Logf("digest: queue cap (%d) exceeded; dropped %d oldest item(s)", maxDigestEntries, digestResults[i].Dropped)
			}
			continue
		}
		if seeded[i].Quiet {
			r.cfg.Logf("flow %s: %s on an answered subject (escalation %s) did not get worse; kept quiet", res.name, e.Kind, seeded[i].ID)
			continue
		}
		if supervisorflows.IsOwnerDecisionKind(e.Flow, e.Kind, wakeSuggestedAction(e)) {
			r.cfg.Logf("flow %s: %s (escalation %s) requires an owner decision; not waking the LLM", res.name, e.Kind, seeded[i].ID)
			continue
		}
		w := Wake{
			Source: "flow:" + res.name,
			// Only the flow-chosen kind rides outside the envelope: every
			// other field can carry external text and stays framed.
			Summary:  fmt.Sprintf("%s exception (%s)", e.Kind, e.Severity),
			Detail:   e.Prompt(),
			flow:     res.name,
			kind:     e.Kind,
			dedupKey: e.DedupKey,
		}
		if id := seeded[i].ID; id != "" && slices.ContainsFunc(state.Escalations, func(x EscalationRecord) bool { return x.ID == id }) {
			// The id is hex-safe, so it may ride outside the envelope.
			w.Summary += " [escalation " + id + "]"
			if seeded[i].WhatChanged != "" {
				w.Summary += " [worsened]"
			}
		}
		r.enqueueWake(w)
		r.notify(w)
	}
	if res.err != nil && res.trigger == supervisorflows.TriggerExplicit {
		// The operator asked for this run; silence would hide that it failed.
		w := Wake{Source: "operator", Summary: fmt.Sprintf("explicit run of flow %s failed: %s", res.name, errText)}
		r.enqueueWake(w)
		r.notify(w)
	}
	if len(state.DigestQueue) >= maxDigestEntries {
		r.reconcileDigest()
	}
	if res.name == supervisorflows.DeployFlowName {
		r.rerunDeploy(res.wakes)
	}
}

// seedsEscalation reports whether exception e opens an escalation: every
// non-actionable one, and a sev1 one even when actionable (a sev1 is raised
// at once).
func seedsEscalation(e supervisorflows.WakeException) bool {
	if e.Severity != supervisorflows.WakeActionable {
		return true
	}
	if supervisorflows.IsOwnerDecisionKind(e.Flow, e.Kind, wakeSuggestedAction(e)) {
		return true
	}
	sev, _, _ := supervisorflows.Classify(e.Flow, e.Kind, e.Severity, e.Facts)
	return sev == supervisorflows.Sev1
}

// flowTracks reports whether the named flow re-emits kind every tick, so an
// escalation of it can close when the key stops being emitted.
func (r *Runner) flowTracks(name, kind string) bool {
	f, ok := r.cfg.Flows.Get(name)
	if !ok {
		return false
	}
	lf, ok := f.(supervisorflows.LevelFlow)
	return ok && slices.Contains(lf.LevelKinds(), kind)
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
	r.enqueueWake(w)
	r.notify(w)
}
