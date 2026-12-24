package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Triggers say why a flow's Tick runs.
const (
	// TriggerPeriodic: the runner's cadence reached the flow's interval.
	TriggerPeriodic = "periodic"
	// TriggerExplicit: an operator, the Hub or the LLM asked for the flow.
	TriggerExplicit = "explicit"
)

// Errors the registry reports.
var (
	// ErrUnknownFlow: no flow is registered under that name.
	ErrUnknownFlow = errors.New("supervisorflows: unknown flow")
	// ErrFlowDisabled: the flow is registered but its config switch is off.
	ErrFlowDisabled = errors.New("supervisorflows: flow is disabled")
)

// Flow is one deterministic supervisor workflow. Tick does the routine work
// itself and returns only the exceptions that need LLM judgment; a quiet tick
// returns nil, nil and costs no LLM turn.
type Flow interface {
	Name() string
	Enabled(cfg config.Supervisor) bool
	// Interval is the periodic cadence; 0 means the flow runs only on an
	// explicit trigger.
	Interval(cfg config.Supervisor) time.Duration
	Tick(ctx context.Context, env Env) ([]WakeException, error)
}

// TimeoutFlow is an optional Flow capability: a flow whose one run legitimately
// outlasts the runner's default per-run bound reports its own.
type TimeoutFlow interface {
	RunTimeout() time.Duration
}

// LevelFlow is an optional Flow capability: it lists the exception kinds the
// flow re-emits on every tick while the condition holds. The runner closes the
// escalation of such a kind once a successful run stops emitting its key. A
// kind a flow re-emits every tick must be listed here; a self-deduping kind
// (one the flow emits only once per condition) must not be.
type LevelFlow interface {
	LevelKinds() []string
}

// FlowReport is the outcome of one successful flow run.
type FlowReport struct {
	// Wakes are the exceptions that are new since the flow last ran.
	Wakes []WakeException
	// Emitted holds every dedup key the run produced, including the repeats
	// that Wakes suppresses.
	Emitted map[string]bool
	// Unobserved holds what the run could not observe (Env.Unobserved): a
	// repository, or "" for the whole flow. Nil when it saw everything.
	Unobserved map[string]bool
	// Cleared holds the causes the run reported gone (Env.Clear), sorted and
	// without repeats; nil when none. A consumer closes the open escalations
	// whose Cause is listed (ClosesOnClear: an entry marked QuietCleared
	// closes no sev1).
	Cleared []string
	// Standing holds dedup key prefixes the run found still standing
	// although it did not emit them again: a flow that raises a condition
	// once (a release run that needs a human) lists what its stored state
	// still stands behind, so level pruning keeps those and closes the rest.
	// A key that starts with an entry counts as emitted.
	Standing []string
}

// Observed reports whether the run observed repo, so a level escalation of
// it that the run no longer emitted may be closed.
func (r FlowReport) Observed(repo string) bool {
	return !r.Unobserved[""] && !r.Unobserved[repo]
}

// Keeps reports whether flow's run r keeps an escalation of flow, with dedup
// key own and the keys merged into it, open by level: the run emitted one of
// its keys (or found it Standing), or a merged key belongs to another flow (DedupKeyFlow), whose run
// alone can tell that condition is gone.
func (r FlowReport) Keeps(flow, own string, merged []string) bool {
	return r.emitted(own) || slices.ContainsFunc(merged, func(k string) bool {
		return r.emitted(k) || DedupKeyFlow(k) != flow
	})
}

// emitted reports whether the run emitted key or found it standing.
func (r FlowReport) emitted(key string) bool {
	return r.Emitted[key] || slices.ContainsFunc(r.Standing, func(p string) bool { return p != "" && strings.HasPrefix(key, p) })
}

// DedupKeyFlow is the flow a dedup key belongs to: its first "|" field, the
// hub AlertsFlow's "alerts@hub" (AlertsHubDedupPrefix) read as AlertsFlowName.
func DedupKeyFlow(key string) string {
	flow, _, _ := strings.Cut(key, "|")
	return strings.TrimSuffix(flow, "@hub")
}

// Counters is the supervisor's persisted reset-counter map (runtime-state.json
// reset_counters), which bounds auto-clears and branch resets across
// restarts.
type Counters interface {
	// Get returns the counter for key, 0 when unset.
	Get(key string) int
	// Add adds delta to the counter for key and returns the new value.
	Add(key string, delta int) (int, error)
}

// Env is everything a flow may touch. A nil field means that capability is
// unavailable and the flow must degrade instead of dereferencing it.
type Env struct {
	Config config.Supervisor
	// Now is the time of this tick.
	Now time.Time
	// Trigger is TriggerPeriodic or TriggerExplicit.
	Trigger string
	// Forge is the supervisor-only gh wrapper.
	Forge supervisorforge.Client
	// RepoRoot is the checkout the forge runs gh in.
	RepoRoot string
	// Guardrails is the repo's [guardrails] table; a flow that acts unattended
	// refuses whatever it names.
	Guardrails config.Guardrails
	// Relay performs run, drain and pane actions on loops, local or remote.
	Relay    ActionRelay
	Counters Counters
	Logf     func(format string, args ...any)
	// Unobserved, set by RunReport, is told what a run that still succeeds
	// could not observe: a repository it could not read, or "" for the whole
	// flow (a rate-limit backoff). Level pruning never closes an escalation
	// on what the run did not see.
	Unobserved func(repo string)
	// Clear, set by RunReport, is told that a cause is gone: an alert
	// resolved, a check passed, a PR or bead closed. The cause uses the
	// format of Cause ("alert:<source>|<key>", "pr:#N", ...). A flow reports
	// only what it positively observed; it never clears a cause it could not
	// check. Unlike Unobserved it is not about absence: the run's report lists
	// the cause so the escalations it names close at once.
	Clear func(cause string)
}

// unobserved reports a gap in this run's observation; see Env.Unobserved.
func (e Env) unobserved(repo string) {
	if e.Unobserved != nil {
		e.Unobserved(repo)
	}
}

// ClearCause reports that cause is gone; see Env.Clear. It is a no-op when
// Clear is unset or cause is empty, so a flow calls it without a nil check.
func (e Env) ClearCause(cause string) {
	if e.Clear != nil && cause != "" {
		e.Clear(cause)
	}
}

// Registry holds the flows and suppresses repeat wakes. It is safe for
// concurrent use.
type Registry struct {
	mu    sync.Mutex
	flows map[string]Flow
	// woken is, per flow, the dedup keys its last successful run emitted.
	woken map[string]map[string]bool
}

// NewRegistry registers flows; a nil flow, an empty name or a duplicate name
// is an error.
func NewRegistry(flows ...Flow) (*Registry, error) {
	r := &Registry{flows: map[string]Flow{}, woken: map[string]map[string]bool{}}
	for _, f := range flows {
		if f == nil || f.Name() == "" {
			return nil, errors.New("supervisorflows: a flow needs a name")
		}
		if _, dup := r.flows[f.Name()]; dup {
			return nil, fmt.Errorf("supervisorflows: flow %q registered twice", f.Name())
		}
		r.flows[f.Name()] = f
	}
	return r, nil
}

// Get returns the flow registered under name.
func (r *Registry) Get(name string) (Flow, bool) {
	f, ok := r.flows[name]
	return f, ok
}

// Names lists the registered flows in name order.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.flows))
	for n := range r.flows {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Periodic lists the enabled flows that run on a cadence under cfg, with
// their intervals, in name order.
func (r *Registry) Periodic(cfg config.Supervisor) []PeriodicFlow {
	var out []PeriodicFlow
	for _, n := range r.Names() {
		f := r.flows[n]
		if !f.Enabled(cfg) {
			continue
		}
		if d := f.Interval(cfg); d > 0 {
			out = append(out, PeriodicFlow{Name: n, Interval: d})
		}
	}
	return out
}

// PeriodicFlow is one flow with a cadence.
type PeriodicFlow struct {
	Name     string
	Interval time.Duration
}

// Run ticks the named flow once. It returns the exceptions that are new since
// the flow last ran: an exception whose DedupKey the flow also emitted on its
// previous successful run is suppressed, and a key the flow no longer emits is
// forgotten so it can wake again if it returns. A failed or panicking Tick
// changes no dedup state. Every returned exception is normalized.
func (r *Registry) Run(ctx context.Context, name string, env Env) ([]WakeException, error) {
	rep, err := r.RunReport(ctx, name, env)
	return rep.Wakes, err
}

// RunReport is Run that also reports every dedup key the run emitted. A failed
// run reports nothing.
func (r *Registry) RunReport(ctx context.Context, name string, env Env) (rep FlowReport, err error) {
	f, ok := r.flows[name]
	if !ok {
		return FlowReport{}, fmt.Errorf("%w: %s", ErrUnknownFlow, name)
	}
	if !f.Enabled(env.Config) {
		return FlowReport{}, fmt.Errorf("%w: %s", ErrFlowDisabled, name)
	}
	defer func() {
		if p := recover(); p != nil {
			rep, err = FlowReport{}, fmt.Errorf("supervisorflows: flow %s panicked: %v", name, p)
		}
	}()
	var (
		gapsMu sync.Mutex
		gaps   map[string]bool
	)
	outer := env.Unobserved
	env.Unobserved = func(repo string) {
		gapsMu.Lock()
		if gaps == nil {
			gaps = map[string]bool{}
		}
		gaps[repo] = true
		gapsMu.Unlock()
		if outer != nil {
			outer(repo)
		}
	}
	var (
		clearedMu sync.Mutex
		cleared   map[string]bool
	)
	outerClear := env.Clear
	env.Clear = func(cause string) {
		if cause != "" {
			clearedMu.Lock()
			if cleared == nil {
				cleared = map[string]bool{}
			}
			cleared[cause] = true
			clearedMu.Unlock()
		}
		if outerClear != nil {
			outerClear(cause)
		}
	}
	excs, err := f.Tick(ctx, env)
	if err != nil {
		return FlowReport{}, err
	}
	gapsMu.Lock()
	rep.Unobserved = maps.Clone(gaps)
	gapsMu.Unlock()
	clearedMu.Lock()
	if len(cleared) > 0 {
		rep.Cleared = slices.Sorted(maps.Keys(cleared))
	}
	clearedMu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	prev := r.woken[name]
	cur := make(map[string]bool, len(excs))
	for _, e := range excs {
		e = e.Normalize(name, env.Now)
		if cur[e.DedupKey] {
			continue
		}
		cur[e.DedupKey] = true
		if !prev[e.DedupKey] {
			rep.Wakes = append(rep.Wakes, e)
		}
	}
	r.woken[name] = cur
	rep.Emitted = maps.Clone(cur)
	return rep, nil
}
