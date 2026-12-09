package multiplexer_test

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
)

func TestTieEnvKeysReturnsAFreshSlice(t *testing.T) {
	first := multiplexer.TieEnvKeys()
	orig := first[0]
	first[0] = "MUTATED"
	if got := multiplexer.TieEnvKeys()[0]; got != orig {
		t.Fatalf("second call [0] = %q, want %q", got, orig)
	}
}

func TestTieEnvKeysExactOrder(t *testing.T) {
	want := []string{"ZELLIJ_PANE_ID", "ZELLIJ_SESSION_NAME", "HERDR_PANE_ID", "HERDR_SESSION",
		multiplexer.EnvHerdrCoreInside, multiplexer.EnvHerdrCoreSocket, multiplexer.EnvHerdrCoreScope}
	if got := multiplexer.TieEnvKeys(); !slices.Equal(got, want) {
		t.Fatalf("TieEnvKeys() = %v, want %v", got, want)
	}
}
