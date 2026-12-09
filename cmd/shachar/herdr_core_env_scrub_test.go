package main

import (
	"os"
	"testing"
)

func TestMainScrubsHerdrCoreMarkers(t *testing.T) {
	for _, k := range []string{"HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HC_SCOPE"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Errorf("%s is set to %q at test start; TestMain must scrub every HC_* variable", k, v)
		}
	}
}
