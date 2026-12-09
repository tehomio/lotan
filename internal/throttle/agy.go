package throttle

import (
	"time"

	"github.com/tehomio/lotan/internal/usage"
)

// AgyBucketLimit is an admission-only limit. It never produces a force cap
// or handoff target. A stale reading is retained for metrics, not headroom.
type AgyBucketLimit struct {
	Used  float64 // percent
	Level Level
	State string // fresh, stale, absent
}

// AgyQuota is a point-in-time view of native quotas, independent of Pi orders.
type AgyQuota [usage.AgyBucketCount]AgyBucketLimit

func AgyLimits(sample usage.AgySample, now time.Time, staleAfter time.Duration) AgyQuota {
	var q AgyQuota
	for b := range usage.AgyBucketCount {
		r, ok := sample.Buckets[b.ID()]
		if !ok {
			q[b] = AgyBucketLimit{Level: LevelHalted, State: "absent"}
			continue
		}
		// Round away subtraction noise at policy boundaries (e.g. 0.05
		// remaining). Do not infer headroom from a reset that passed.
		used := (1 - r.Remaining) * 100
		at, reset := time.UnixMilli(sample.SampledAtMs), time.UnixMilli(r.ResetAtMs)
		if now.Before(at) || now.Sub(at) > staleAfter || (r.ResetAtMs != 0 && !now.Before(reset)) {
			q[b] = AgyBucketLimit{Used: used, Level: LevelHalted, State: "stale"}
			continue
		}
		level := LevelFull
		for _, threshold := range []struct {
			remaining float64
			level     Level
		}{
			{0.05, LevelHalted}, {0.10, Level90}, {0.20, Level80}, {0.25, Level75},
		} {
			if r.Remaining <= threshold.remaining {
				level = threshold.level
				break
			}
		}
		q[b] = AgyBucketLimit{Used: used, Level: level, State: "fresh"}
	}
	return q
}

// Allowance is the room left under both windows, with a bounded reason for
// an admission hold. Only a fresh observation can lift a quota/reset hold.
func (q AgyQuota) Allowance(family string, width, running int) (int, string) {
	room := width
	matched := false
	for b := range usage.AgyBucketCount {
		limit := q[b]
		if b.Family() != family {
			continue
		}
		matched = true
		if limit.State != "fresh" {
			return 0, b.ID() + " " + limit.State
		}
		if limit.Level == LevelHalted {
			return 0, b.ID() + " quota backoff"
		}
		room = min(room, Cap(limit.Level, width))
	}
	if !matched {
		return 0, "no quota bucket for family"
	}
	if room <= running {
		return 0, "agy-" + family + " quota cap reached"
	}
	return room - running, ""
}
