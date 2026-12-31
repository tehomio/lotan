package watchdog

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestAssess(t *testing.T) {
	policy := Policy{StaleAfter: 10 * time.Minute, CrashGrace: time.Minute}
	cases := []struct {
		name string
		obs  Observation
		want State
	}{
		{"fresh heartbeat", Observation{HeartbeatSeen: true, HeartbeatAt: t0.Add(-time.Minute)}, Healthy},
		{"heartbeat without a readable stamp", Observation{HeartbeatSeen: true}, Healthy},
		{"stale heartbeat", Observation{HeartbeatSeen: true, HeartbeatAt: t0.Add(-11 * time.Minute)}, Unresponsive},
		{"stale heartbeat, recent journal", Observation{
			HeartbeatSeen: true, HeartbeatAt: t0.Add(-time.Hour), LastActivity: t0.Add(-time.Minute),
		}, Healthy},
		{"stale heartbeat, rate limited", Observation{
			HeartbeatSeen: true, HeartbeatAt: t0.Add(-time.Hour), RateLimited: true,
		}, Healthy},
		{"no heartbeat is not judged", Observation{LastActivity: t0.Add(-time.Hour)}, Healthy},
		{"process gone past grace", Observation{ProcessGone: true, LastActivity: t0.Add(-2 * time.Minute)}, Crashed},
		{"process gone within grace", Observation{ProcessGone: true, LastActivity: t0.Add(-10 * time.Second)}, Healthy},
		{"process gone, no clock", Observation{ProcessGone: true}, Healthy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.obs.Now = t0
			got := Assess(tc.obs, policy)
			if got.State != tc.want {
				t.Fatalf("state = %q (%s), want %q", got.State, got.Reason, tc.want)
			}
			if tc.want != Healthy && got.Reason == "" {
				t.Error("an unhealthy verdict carries no reason")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestAssessZeroThresholdsSwitchChecksOff(t *testing.T) {
	obs := Observation{
		Now: t0, ProcessGone: true, LastActivity: t0.Add(-time.Hour),
		HeartbeatSeen: true, HeartbeatAt: t0.Add(-time.Hour),
	}
	if got := Assess(obs, Policy{}); got.State != Healthy {
		t.Fatalf("state with no thresholds = %q, want healthy", got.State)
	}
	obs.ProcessGone = false
	if got := Assess(obs, Policy{CrashGrace: time.Minute}); got.State != Healthy {
		t.Fatalf("state with only a crash grace = %q, want healthy", got.State)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
func TestDecideBoundsReplacements(t *testing.T) {
	bad := Verdict{State: Unresponsive}
	policy := Policy{MaxReplacements: 2}
	for replacements, want := range map[int]Action{0: Replace, 1: Replace, 2: GiveUp, 5: GiveUp} {
		if got := Decide(bad, replacements, policy); got != want {
			t.Errorf("Decide(replacements=%d) = %q, want %q", replacements, got, want)
		}
	}
	if got := Decide(Verdict{State: Healthy}, 9, policy); got != None {
		t.Errorf("healthy verdict = %q, want none", got)
	}
	if got := Decide(bad, DefaultMaxReplacements, Policy{}); got != GiveUp {
		t.Errorf("default budget not applied: %q", got)
	}
}
