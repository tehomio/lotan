package main

import "testing"

// The seam lotan accepts an absent or positive follow interval and refuses a
// value that is not a positive duration.
func TestSeamsRefuseBadFollowInterval(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if _, err := seams(getenv); err != nil {
		t.Fatalf("seams without %s: %v, want no error", envFollowInterval, err)
	}
	env[envFollowInterval] = "50ms"
	if _, err := seams(getenv); err != nil {
		t.Fatalf("seams with %s=50ms: %v, want no error", envFollowInterval, err)
	}
	for _, bad := range []string{"soon", "0s", "-1s"} {
		env[envFollowInterval] = bad
		if _, err := seams(getenv); err == nil {
			t.Errorf("seams with %s=%q: no error, want a refusal", envFollowInterval, bad)
		}
	}
}
