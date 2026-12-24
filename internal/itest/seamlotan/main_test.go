package main

import "testing"

// The seam lotan passes no option without its variable, one for a positive
// follow interval, and refuses a value that is not one.
func TestSeamsFollowInterval(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if opts, err := seams(getenv); err != nil || len(opts) != 0 {
		t.Fatalf("seams without %s = %d options, %v; want none", envFollowInterval, len(opts), err)
	}
	env[envFollowInterval] = "50ms"
	if opts, err := seams(getenv); err != nil || len(opts) != 1 {
		t.Fatalf("seams with %s=50ms = %d options, %v; want one", envFollowInterval, len(opts), err)
	}
	for _, bad := range []string{"soon", "0s", "-1s"} {
		env[envFollowInterval] = bad
		if _, err := seams(getenv); err == nil {
			t.Errorf("seams with %s=%q: no error, want a refusal", envFollowInterval, bad)
		}
	}
}
