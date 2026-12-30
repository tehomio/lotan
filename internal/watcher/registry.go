package watcher

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Registry is a concurrency-safe lookup table for watcher plugins across all
// seven neutral plugin capabilities.
type Registry struct {
	mu          sync.RWMutex
	probes      map[string]ProbePlugin
	logs        map[string]LogQueryPlugin
	metrics     map[string]MetricQueryPlugin
	silences    map[string]SilencePlugin
	changes     map[string]ChangeProvider
	remediators map[string]RemediationPlugin
	notifiers   map[string]NotifierPlugin
	runnerOnly  map[string]bool
	names       map[string]struct{}
}

// NewRegistry constructs an empty plugin registry.
func NewRegistry() *Registry {
	return &Registry{
		probes:      make(map[string]ProbePlugin),
		logs:        make(map[string]LogQueryPlugin),
		metrics:     make(map[string]MetricQueryPlugin),
		silences:    make(map[string]SilencePlugin),
		changes:     make(map[string]ChangeProvider),
		remediators: make(map[string]RemediationPlugin),
		notifiers:   make(map[string]NotifierPlugin),
		runnerOnly:  make(map[string]bool),
		names:       make(map[string]struct{}),
	}
}

// Register adds plugin under its Name() for every watcher plugin interface it
// implements. It fails if plugin is nil, has an empty name, implements none of
// the watcher plugin interfaces, or collides with an existing registration for
// the same capability.
func (r *Registry) Register(plugin Plugin) error {
	if plugin == nil {
		return errors.New("watcher: cannot register nil plugin")
	}
	name := strings.TrimSpace(plugin.Name())
	if name == "" {
		return errors.New("watcher: plugin name must not be empty")
	}

	probe, isProbe := plugin.(ProbePlugin)
	logQ, isLog := plugin.(LogQueryPlugin)
	metricQ, isMetric := plugin.(MetricQueryPlugin)
	silence, isSilence := plugin.(SilencePlugin)
	change, isChange := plugin.(ChangeProvider)
	remed, isRemed := plugin.(RemediationPlugin)
	notify, isNotify := plugin.(NotifierPlugin)

	if !isProbe && !isLog && !isMetric && !isSilence && !isChange && !isRemed && !isNotify {
		return fmt.Errorf("watcher: plugin %q implements no watcher capabilities", name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if isProbe {
		if _, exists := r.probes[name]; exists {
			return fmt.Errorf("watcher: probe plugin %q already registered", name)
		}
	}
	if isLog {
		if _, exists := r.logs[name]; exists {
			return fmt.Errorf("watcher: log_query plugin %q already registered", name)
		}
	}
	if isMetric {
		if _, exists := r.metrics[name]; exists {
			return fmt.Errorf("watcher: metric_query plugin %q already registered", name)
		}
	}
	if isSilence {
		if _, exists := r.silences[name]; exists {
			return fmt.Errorf("watcher: silence plugin %q already registered", name)
		}
	}
	if isChange {
		if _, exists := r.changes[name]; exists {
			return fmt.Errorf("watcher: change_query plugin %q already registered", name)
		}
	}
	if isRemed {
		if _, exists := r.remediators[name]; exists {
			return fmt.Errorf("watcher: remediate plugin %q already registered", name)
		}
	}
	if isNotify {
		if _, exists := r.notifiers[name]; exists {
			return fmt.Errorf("watcher: notify plugin %q already registered", name)
		}
	}

	if isProbe {
		r.probes[name] = probe
	}
	if isLog {
		r.logs[name] = logQ
	}
	if isMetric {
		r.metrics[name] = metricQ
	}
	if isSilence {
		r.silences[name] = silence
	}
	if isChange {
		r.changes[name] = change
	}
	if isRemed {
		r.remediators[name] = remed
	}
	if isNotify {
		r.notifiers[name] = notify
	}
	if IsRunnerOnly(plugin) {
		r.runnerOnly[name] = true
	}
	r.names[name] = struct{}{}
	return nil
}

// Probe returns the named ProbePlugin, if registered.
func (r *Registry) Probe(name string) (ProbePlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.probes[name]
	return p, ok
}

// LogQuery returns the named LogQueryPlugin, if registered.
func (r *Registry) LogQuery(name string) (LogQueryPlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.logs[name]
	return p, ok
}

// MetricQuery returns the named MetricQueryPlugin, if registered.
func (r *Registry) MetricQuery(name string) (MetricQueryPlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.metrics[name]
	return p, ok
}

// Silence returns the named SilencePlugin, if registered.
func (r *Registry) Silence(name string) (SilencePlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.silences[name]
	return p, ok
}

// ChangeProvider returns the named ChangeProvider, if registered.
func (r *Registry) ChangeProvider(name string) (ChangeProvider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.changes[name]
	return p, ok
}

// Remediation returns the named RemediationPlugin, if registered.
func (r *Registry) Remediation(name string) (RemediationPlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.remediators[name]
	return p, ok
}

// Notifier returns the named NotifierPlugin, if registered.
func (r *Registry) Notifier(name string) (NotifierPlugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.notifiers[name]
	return p, ok
}

// IsRunnerOnly reports whether the named plugin is marked runner-only.
func (r *Registry) IsRunnerOnly(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.runnerOnly[name]
}

// Capabilities returns the sorted list of capabilities registered under name.
func (r *Registry) Capabilities(name string) []Capability {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var caps []Capability
	if _, ok := r.probes[name]; ok {
		caps = append(caps, CapProbe)
	}
	if _, ok := r.logs[name]; ok {
		caps = append(caps, CapLogQuery)
	}
	if _, ok := r.metrics[name]; ok {
		caps = append(caps, CapMetricQuery)
	}
	if _, ok := r.changes[name]; ok {
		caps = append(caps, CapChangeQuery)
	}
	if _, ok := r.silences[name]; ok {
		caps = append(caps, CapSilence)
	}
	if _, ok := r.remediators[name]; ok {
		caps = append(caps, CapRemediate)
	}
	if _, ok := r.notifiers[name]; ok {
		caps = append(caps, CapNotify)
	}
	return caps
}

// PluginNames returns the sorted list of all registered plugin names.
func (r *Registry) PluginNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.names))
	for name := range r.names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
