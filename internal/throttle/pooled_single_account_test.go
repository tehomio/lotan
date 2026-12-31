package throttle

import (
	"reflect"
	"testing"
	"time"
)

// With one account, the pooled rule must collapse to the single-account rule:
// the same sample, fresh, yields the same state, decision and ledger records.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#A single account behaves as before
func TestAdvancePooledOneFreshAccountEqualsTheSingleAccountRule(t *testing.T) {
	now := pooledNow
	reset := now.Add(3 * time.Hour)
	for _, tc := range []struct {
		name string
		prev State
		pct  float64
	}{
		{"below every threshold", State{}, 40},
		{"80 percent level", State{}, 84},
		{"halt", State{}, 97},
		{"recovery from a held level", pooledPrev80(reset), 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pooled := PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: tc.pct, FreshReset: reset, AnyPct: tc.pct, AnyReset: reset, At: now}
			single := Observation{Known: true, Detected: true, Pct: tc.pct, ResetAt: reset, At: now}
			gs, gd, gr := AdvancePooled(tc.prev, pooled, 6, now)
			ws, wd, wr := Advance(tc.prev, single, 6, now)
			if !reflect.DeepEqual(gs, ws) || !reflect.DeepEqual(gd, wd) || !reflect.DeepEqual(gr, wr) {
				t.Fatalf("pooled = %+v %+v %+v\nsingle = %+v %+v %+v", gs, gd, gr, ws, wd, wr)
			}
		})
	}
}
