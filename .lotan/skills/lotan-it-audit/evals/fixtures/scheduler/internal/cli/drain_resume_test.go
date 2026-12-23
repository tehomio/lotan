package cli

import "testing"

// TestDrainResumeOldestParkedEndToEnd boots an in-process scheduler, parks two
// beads and resumes the drain; IT-DRN-01 now covers the same journey against
// the real binary.
func TestDrainResumeOldestParkedEndToEnd(t *testing.T) {
	s := bootScheduler(t)
	s.park("a-1", "a-2")
	s.resume()
	if got := s.next(); got != "a-1" {
		t.Fatalf("next = %s, want a-1", got)
	}
}
