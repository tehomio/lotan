package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
func (r *Registry) Run(ctx context.Context, name string, env Env) (wakes []WakeException, err error) {
	f, ok := r.flows[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownFlow, name)
	}
	if !f.Enabled(env.Config) {
		return nil, fmt.Errorf("%w: %s", ErrFlowDisabled, name)
	}
	defer func() {
		if p := recover(); p != nil {
			wakes, err = nil, fmt.Errorf("supervisorflows: flow %s panicked: %v", name, p)
		}
	}()
	excs, err := f.Tick(ctx, env)
	if err != nil {
		return nil, err
	}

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
			wakes = append(wakes, e)
		}
	}
	r.woken[name] = cur
	return wakes, nil
}
