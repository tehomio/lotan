package scheduler

import (
	"sync"

	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

var sharedLive struct {
	mu        sync.Mutex
	providers *telemetry.Providers
	live      *sessiontrace.Live
}

// SharedLive returns the Live for p, built once with sessiontrace.NewLive(p.Meter())
// and returned again for the same p. A production process installs exactly one
// Providers before building any scheduler (cmd/shachar/main.go), so this is once per
// process; a different p (tests installing fresh in-memory providers) gets a new
// Live, because gauges registered on a shut-down meter are never collected.
// nil p is telemetry.Disabled().
func SharedLive(p *telemetry.Providers) *sessiontrace.Live {
	if p == nil {
		p = telemetry.Disabled()
	}
	sharedLive.mu.Lock()
	defer sharedLive.mu.Unlock()
	if sharedLive.live != nil && sharedLive.providers == p {
		return sharedLive.live
	}
	sharedLive.providers = p
	sharedLive.live = sessiontrace.NewLive(p.Meter())
	return sharedLive.live
}
