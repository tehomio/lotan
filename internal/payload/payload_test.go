package payload

import (
	"slices"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/payload/spec.md#The harness adapter bundle is generated at build time
func TestEmbeddedPayloadCarriesGeneratedHarnessBundle(t *testing.T) {
	entries, err := Entries()
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	const bundlePath = ".lotan/harness/pi/extensions/lotan/index.js"
	for _, e := range entries {
		if e.Path == bundlePath {
			if len(e.Content) == 0 {
				t.Fatalf("embedded %s is empty", bundlePath)
			}
			return
		}
	}
	t.Fatalf("embedded payload lacks generated harness bundle %s", bundlePath)
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#The payload carries the default tier ladder
func TestEmbeddedPayloadCarriesDefaultTierLadder(t *testing.T) {
	const defaultTiers = ".lotan/adapters/tiers.toml"
	if !slices.Contains(Roots(), defaultTiers) {
		t.Fatalf("Roots() = %v; want %s included", Roots(), defaultTiers)
	}
	entries, err := Entries()
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	for _, e := range entries {
		if e.Path == defaultTiers {
			if !strings.Contains(string(e.Content), "default_provider") {
				t.Fatalf("embedded %s lacks default_provider", defaultTiers)
			}
			return
		}
	}
	t.Fatalf("embedded payload lacks %s", defaultTiers)
}
