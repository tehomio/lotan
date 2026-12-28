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
	observed    map[string]bool // per-family latch: a probe has ever read one of the family's windows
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
		publish: cfg.Antigravity.PublishMixedCache || cfg.Worker.HasHarness(config.WorkerHarnessAgy),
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

// agyBucketsForFamily are the native quota windows behind one agy family's
// throttle provider: "gemini" (gemini-5h, gemini-weekly) and "claude" (3p-5h,
// 3p-weekly). Any other family has none.
func agyBucketsForFamily(family string) []usage.AgyBucket {
	var out []usage.AgyBucket
	for b := range usage.AgyBucketCount {
		if b.Family() == family {
			out = append(out, b)
		}
	}
	return out
}

// Observed reports whether a probe has ever read a gemini-5h or
// gemini-weekly window; it is ObservedFamily("gemini").
func (a *AgyUsage) Observed() bool { return a.ObservedFamily("gemini") }

// ObservedFamily reports whether a probe has ever read a window of family
// (a latch set by Probe and never cleared, so a later partial probe that
// omits the family does not unobserve it)
// ("gemini" or "claude"). It is that family's provider's Discovered seam: a
// machine whose agy never reported the family's quota leaves its provider
// undiscovered, so its share moves to the other providers.
func (a *AgyUsage) ObservedFamily(family string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.observed[family]
}

// Observation is the antigravity-gemini provider's pooled observation at
// now; it is ObservationForFamily("gemini", now).
func (a *AgyUsage) Observation(now time.Time) throttle.PooledObservation {
	return a.ObservationForFamily("gemini", now)
}

// ObservationForFamily is family's provider's pooled observation at now.
// Before any of the family's windows was read it is {Known: false}, keeping
// the persisted state. When both windows are fresh it is detected and fresh
// at the larger used percentage, its reset the latest reset among the windows
// at or above the binding threshold. When either window is stale or absent it
// is known but undetected, so the controller holds or halts the provider
// fail-closed. Families are independent: another family's windows never
// affect it.
func (a *AgyUsage) ObservationForFamily(family string, now time.Time) throttle.PooledObservation {
	a.mu.Lock()
	known, sample := a.observed[family], a.sample
	a.mu.Unlock()
	if !known {
		return throttle.PooledObservation{Known: false}
	}
	buckets := agyBucketsForFamily(family)
	quota := throttle.AgyLimits(sample, now, a.stale)
	obs := throttle.PooledObservation{Known: true, At: time.UnixMilli(sample.SampledAtMs)}
	maxUsed := 0.0
	for _, b := range buckets {
		if quota[b].State != "fresh" {
			return obs
		}
		maxUsed = max(maxUsed, quota[b].Used)
	}
	var reset time.Time
	for _, b := range buckets {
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
		for _, family := range []string{"gemini", "claude"} {
			for _, b := range agyBucketsForFamily(family) {
				if _, ok := sample.Buckets[b.ID()]; ok {
					if a.observed == nil {
						a.observed = make(map[string]bool)
					}
					a.observed[family] = true
				}
			}
		}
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
