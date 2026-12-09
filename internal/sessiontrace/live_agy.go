package sessiontrace

import (
	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/usage"
)

// SetAgyQuota adds the native quota source without replacing any Pi usage
// series. The source reevaluates age at collection time, not just on polls.
func (l *Live) SetAgyQuota(current func() (throttle.AgyQuota, bool)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.agyQuota = current
}

func (l *Live) liveObserveAgy(o metric.Observer, in *liveInstruments) {
	if l.agyQuota == nil {
		return
	}
	quota, healthy := l.agyQuota()
	var health int64
	if healthy {
		health = 1
	}
	o.ObserveInt64(in.agyHealth, health)
	for b := range usage.AgyBucketCount {
		limit := quota[b]
		var held int64
		if limit.Level == throttle.LevelHalted {
			held = 1
		}
		provider := liveTok(telemetry.AttrUsageProvider, b.Provider())
		window := liveTok(telemetry.AttrUsageWindow, b.ID())
		state := liveTok(telemetry.AttrUsageState, limit.State)
		o.ObserveInt64(in.agyHold, held, liveAttrs(provider, window, state))
		if limit.State != telemetry.UsageStateAbsent {
			o.ObserveFloat64(in.agyUsage, limit.Used/100, liveAttrs(provider, liveTok(telemetry.AttrAgyBucket, b.ID()), state))
		}
	}
}
