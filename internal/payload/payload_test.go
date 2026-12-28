package payload

import "testing"

// The embedded payload carries a complete runtime bundle for every worker
// harness that has one, and an unknown harness has none.
func TestHarnessBundleOfTheEmbeddedPayload(t *testing.T) {
	for _, h := range []string{"pi", "agy"} {
		es, err := HarnessBundle(h)
		if err != nil || len(es) == 0 {
			t.Fatalf("%s: got %d entries, %v", h, len(es), err)
		}
	}
	if _, err := HarnessBundle("nope"); err == nil {
		t.Fatal("unknown harness accepted")
	}
}
