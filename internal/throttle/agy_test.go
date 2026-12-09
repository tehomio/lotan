package throttle

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/usage"
)

func TestAgyAdmissionCapsBothWindowsAndWaitsForFreshResetEvidence(t *testing.T) {
	now := time.Now()
	sample := usage.AgySample{SampledAtMs: now.UnixMilli(), Buckets: map[string]usage.AgyReading{
		"gemini-5h":     {Remaining: .25, ResetAtMs: now.Add(time.Minute).UnixMilli()},
		"gemini-weekly": {Remaining: .05, ResetAtMs: now.Add(time.Hour).UnixMilli()},
		"3p-5h":         {Remaining: 1}, "3p-weekly": {Remaining: 1},
	}}
	limits := AgyLimits(sample, now, 5*time.Minute)
	if n, _ := limits.Allowance("gemini", 6, 0); n != 0 {
		t.Fatalf("exhausted weekly bucket admitted %d panes", n)
	}
	if n, _ := limits.Allowance("claude", 6, 1); n != 5 {
		t.Fatalf("Gemini quota reduced the healthy Claude budget to %d", n)
	}
	sample.Buckets["gemini-weekly"] = usage.AgyReading{Remaining: 1}
	limits = AgyLimits(sample, now, 5*time.Minute)
	if n, _ := limits.Allowance("gemini", 6, 3); n != 1 {
		t.Fatalf("75%% cap with three running gives %d slots; want 1", n)
	}
	limits = AgyLimits(sample, now.Add(time.Minute), 5*time.Minute)
	if n, reason := limits.Allowance("gemini", 6, 0); n != 0 || reason != "gemini-5h stale" {
		t.Fatalf("passed reset reopened without fresh evidence: %d, %s", n, reason)
	}
	limits = AgyLimits(sample, now.Add(6*time.Minute), 5*time.Minute)
	if n, _ := limits.Allowance("claude", 6, 0); n != 0 {
		t.Fatalf("stale full quota admitted %d panes", n)
	}
}
