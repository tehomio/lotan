package evalcore

import (
	"math"
	"testing"
)

func TestCacheHitRatioCountsCacheWritesInTheDenominator(t *testing.T) {
	raw := []byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop",` +
		`"usage":{"input":100,"output":10,"cacheRead":300,"cacheWrite":600}}}` + "\n")
	tr := parseTranscript(raw, t.TempDir(), t.TempDir())
	if tr.usage.CacheHitRatio == nil || math.Abs(*tr.usage.CacheHitRatio-300.0/1000.0) > 1e-9 {
		t.Fatalf("cache hit ratio = %v, want 300/1000", tr.usage.CacheHitRatio)
	}
}
