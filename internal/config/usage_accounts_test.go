package config

import (
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageDiscoverAccountsDefaultsTrue(t *testing.T) {
	cfg, err := loadUsage(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Usage.DiscoverAccounts {
		t.Fatal("loaded default DiscoverAccounts = false, want true")
	}
	if !DefaultUsage().DiscoverAccounts {
		t.Fatal("DefaultUsage().DiscoverAccounts = false, want true")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageDiscoverAccountsMayBeSetInTheCommittedLayer(t *testing.T) {
	cfg, err := loadUsageLayer(t, NeutralConfigRelPath, "[usage]\ndiscover_accounts = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Usage.DiscoverAccounts {
		t.Fatal("DiscoverAccounts = true, want false")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestUsageAuthKeyPoolIsRefused(t *testing.T) {
	for _, key := range []string{"pool", " pool "} {
		t.Run(key, func(t *testing.T) {
			_, err := loadUsage(t, "[usage]\nauth_key = \""+key+"\"\n")
			if err == nil {
				t.Fatalf("accepted auth_key %q", key)
			}
			if !strings.Contains(err.Error(), `usage.auth_key must not be "pool"`) {
				t.Fatalf("error %q lacks the pool refusal", err)
			}
		})
	}
}
