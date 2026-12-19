package supervisorflows

import "testing"

func TestWakeRefs(t *testing.T) {
	for name, tc := range map[string]struct {
		e                 WakeException
		client, run, bead string
	}{
		"unblock exhaustion": {
			WakeException{Flow: UnblockFlowName, Kind: WakeNonTransientExhaustion, Target: "run-1", Facts: map[string]any{"client": "c1", "bead": "b-1"}},
			"c1", "run-1", "b-1",
		},
		"closeout epic": {
			WakeException{Flow: CloseoutFlowName, Kind: WakeReleaseFailed, Target: "v1.2.3", Facts: map[string]any{"epic": "e-9"}},
			"", "", "e-9",
		},
		"deploy unclosed": {
			WakeException{Flow: DeployFlowName, Kind: WakeDeployBeadUnclosed, Target: "d-3", Facts: map[string]any{"client": "c2"}},
			"c2", "", "d-3",
		},
		"no facts": {WakeException{Flow: "alerts", Kind: "new-alert", Target: "fp"}, "", "", ""},
	} {
		c, r, b := tc.e.Refs()
		if c != tc.client || r != tc.run || b != tc.bead {
			t.Errorf("%s: Refs = %q %q %q, want %q %q %q", name, c, r, b, tc.client, tc.run, tc.bead)
		}
	}
}
