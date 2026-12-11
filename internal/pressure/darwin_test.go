//go:build darwin

package pressure

import "testing"

// TestProbeDarwinReadsTheHost checks the real sysctl/vm_stat probe on macOS.
// Only plausibility is asserted: the host's actual memory state is not ours.
func TestProbeDarwinReadsTheHost(t *testing.T) {
	snap := Probe("", "")
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot on macOS")
	}
	if snap.TotalMB == nil || *snap.TotalMB <= 0 {
		t.Fatalf("TotalMB = %v, want a positive value", snap.TotalMB)
	}
	if snap.AvailableMB != nil && *snap.AvailableMB > *snap.TotalMB {
		t.Fatalf("AvailableMB %v exceeds TotalMB %v", *snap.AvailableMB, *snap.TotalMB)
	}
}
