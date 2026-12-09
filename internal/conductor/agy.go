package conductor

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/usage"
)

// AgyUsage owns the native probe loop for an elected conductor and drives
// telemetry, the private mixed cache, and cross-family review admission.
type AgyUsage struct {
	root        string
	publish     bool
	notify      func(string)
	poll, stale time.Duration
	now         func() time.Time
	mu          sync.Mutex
	sample      usage.AgySample
	healthy     bool
	cancel      context.CancelFunc
	done        chan struct{}
}

const initialAgyProbeTimeout = 5 * time.Second

func NewAgyUsage(cfg config.Config, notify func(string)) *AgyUsage {
	poll := time.Duration(cfg.Usage.PollSeconds * float64(time.Second))
	if poll <= 0 {
		poll = time.Duration(config.DefaultUsage().PollSeconds * float64(time.Second))
	}
	return &AgyUsage{
		root:    cfg.RepoRoot,
		publish: cfg.Antigravity.PublishMixedCache,
		notify:  notify,
		poll:    poll,
		stale:   time.Duration(min(max(0, cfg.Usage.StaleAfterSeconds), usage.MaxFreshFor.Seconds()) * float64(time.Second)),
		now:     time.Now,
	}
}

func (a *AgyUsage) nowTime() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// Current evaluates freshness against the caller's clock, even between probes.
func (a *AgyUsage) Current() (throttle.AgyQuota, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return throttle.AgyLimits(a.sample, a.nowTime(), a.stale), a.healthy
}

// CrossFamily reports whether both native Gemini windows are fresh with more
// than 5% headroom remaining. Unrelated 3p-* buckets do not restrict this.
func (a *AgyUsage) CrossFamily() bool {
	quota, _ := a.Current()
	room, _ := quota.Allowance("gemini", 1, 0)
	return room > 0
}

// agyGeminiBuckets are the native Gemini windows behind the
// antigravity-gemini throttle provider.
var agyGeminiBuckets = [...]usage.AgyBucket{usage.AgyGeminiFiveHour, usage.AgyGeminiWeekly}

// Observed reports whether a probe has ever read a gemini-5h or
// gemini-weekly window. It is the antigravity-gemini provider's Discovered
// seam: a machine whose agy never reported Gemini quota leaves that provider
// undiscovered, so its share moves to the other providers.
func (a *AgyUsage) Observed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, b := range agyGeminiBuckets {
		if _, ok := a.sample.Buckets[b.ID()]; ok {
			return true
		}
	}
	return false
}

// Observation is the antigravity-gemini provider's pooled observation at now.
// Before any Gemini window was read it is {Known: false}, keeping the
// persisted state. When both Gemini windows are fresh it is detected and
// fresh at the larger used percentage, its reset the latest reset among the
// windows at or above the binding threshold. When either window is stale or
// absent it is known but undetected, so the controller holds or halts the
// provider fail-closed.
func (a *AgyUsage) Observation(now time.Time) throttle.PooledObservation {
	if !a.Observed() {
		return throttle.PooledObservation{Known: false}
	}
	a.mu.Lock()
	sample := a.sample
	a.mu.Unlock()
	quota := throttle.AgyLimits(sample, now, a.stale)
	obs := throttle.PooledObservation{Known: true, At: time.UnixMilli(sample.SampledAtMs)}
	maxUsed := 0.0
	for _, b := range agyGeminiBuckets {
		if quota[b].State != "fresh" {
			return obs
		}
		maxUsed = max(maxUsed, quota[b].Used)
	}
	var reset time.Time
	for _, b := range agyGeminiBuckets {
		r := sample.Buckets[b.ID()]
		if quota[b].Used >= throttle.BindingThreshold(maxUsed) && r.ResetAtMs != 0 {
			if at := time.UnixMilli(r.ResetAtMs); at.After(reset) {
				reset = at
			}
		}
	}
	obs.Detected, obs.Fresh = true, true
	obs.FreshPct, obs.AnyPct = maxUsed, maxUsed
	obs.FreshReset, obs.AnyReset = reset, reset
	return obs
}

// Probe takes one reading and retains prior timestamps on total failure. A
// partial reading holds any missing window independently. The CLI's login
// environment is inherited unchanged. The result reports whether any quota was
// readable, which controls retry backoff independently of complete-probe health.
func (a *AgyUsage) Probe(ctx context.Context) bool {
	sample, err := usage.ProbeAgy(ctx, config.WorkerHarnessAgy)
	if ctx.Err() != nil {
		return false
	}
	healthy := err == nil && len(sample.Buckets) == int(usage.AgyBucketCount)
	a.mu.Lock()
	if err == nil {
		a.sample = sample
	}
	a.healthy = healthy
	a.mu.Unlock()
	if err == nil && a.publish {
		a.publishSample(sample)
	}
	return err == nil
}

func (a *AgyUsage) publishSample(sample usage.AgySample) {
	layout, err := config.ResolveLayout(a.root)
	if err != nil {
		if a.notify != nil {
			a.notify("Antigravity usage cache: could not resolve private Shachar layout")
		}
		return
	}
	// PublishAgy returns bounded snapshot sentinels, not CLI replies or path details.
	if err := usage.PublishAgy(filepath.Dir(layout.UsageSnapshotPath), sample, time.Now()); err != nil && a.notify != nil {
		a.notify("Antigravity usage cache: " + err.Error())
	}
}

// Start seeds one bounded initial probe before returning so tick 1 sees live
// Antigravity quota, then runs non-overlapping background probes with backoff
// up to 15 minutes (or the normal cadence if longer).
func (a *AgyUsage) Start() {
	if a.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.cancel, a.done = cancel, done
	initialCtx, initialCancel := context.WithTimeout(ctx, initialAgyProbeTimeout)
	readable := a.Probe(initialCtx)
	initialCancel()
	go func() {
		defer close(done)
		delay := a.poll
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if !readable {
				delay += min(delay, max(15*time.Minute, a.poll)-delay)
			}
			readable = a.Probe(ctx)
			if readable {
				delay = a.poll
			}
		}
	}()
}

func (a *AgyUsage) Stop() {
	if a.cancel != nil {
		a.cancel()
		<-a.done
		a.cancel, a.done = nil, nil
	}
}
