// Package retry computes exponential backoff delays.
package retry

import (
	"math"
	"time"
)

// Backoff returns how long to wait before retry number attempt (1-based): base
// for the first retry, doubling for each later one and never more than max.
// It returns 0 for an attempt below 1 or a non-positive base.
func Backoff(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 || base <= 0 {
		return 0
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max {
			break
		}
		if d > math.MaxInt64/2 {
			d = max
			break
		}
		d *= 2
	}
	return clamp(d, max)
}

// clamp limits d to max.
func clamp(d, max time.Duration) time.Duration {
	if d > max {
		return max
	}
	return d
}
