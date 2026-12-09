package beads

import "testing"

func TestValidID(t *testing.T) {
	for _, id := range []string{"a", "0", "tevel-lmy8ju.120", "tevel-wisp-le76u", "x_y", "A.b-C_9"} {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "-x", "--allow", ".a", "_a", "a b", "a:b", "a`b", "a;b", "a\nb", "é"} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
	}
}
