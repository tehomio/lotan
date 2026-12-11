package pricing

import (
	"os"
	"path/filepath"
	"testing"
)

func writePrices(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prices.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPriceOverridesLayerOverEmbeddedByProviderAndModel(t *testing.T) {
	user := writePrices(t, `[[price]]
provider = "corp-bedrock"
model = "arn:aws:bedrock:corp/claude"
input = 3.0
output = 15.0
cache_read = 0.3
cache_write = 3.75

[[price]]
provider = "anthropic"
model = "anthropic/claude-sonnet-5-5"
input = 1.0
output = 1.0
cache_read = 1.0
cache_write = 1.0
`)
	repo := writePrices(t, `[[price]]
provider = "anthropic"
model = "anthropic/claude-sonnet-5-5"
input = 0.5
output = 0.5
cache_read = 0.5
cache_write = 0.5
`)
	table, err := LoadPricesWithOverrides(user, filepath.Join(t.TempDir(), "absent.toml"), repo)
	if err != nil {
		t.Fatal(err)
	}
	million := int64(1_000_000)
	counts := TokenCounts{&million, &million, &million, &million, &million}
	if got, ok := table.Cost("corp-bedrock", "arn:aws:bedrock:corp/claude", counts); !ok || got != 3.0+15.0+0.3+3.75+15.0 {
		t.Errorf("enterprise model cost = %v, %v; want it priced from the user file", got, ok)
	}
	if got, ok := table.Cost("anthropic", "anthropic/claude-sonnet-5-5", counts); !ok || got != 2.5 {
		t.Errorf("sonnet cost = %v, %v; want the later (repo) override to win", got, ok)
	}
	if _, ok := table.Cost("anthropic", "anthropic/claude-opus-5-5", counts); !ok {
		t.Error("an embedded row the overrides do not mention must survive")
	}
	if embedded, _ := LoadPrices(); table.Version != embedded.Version {
		t.Errorf("version = %q, want the embedded %q", table.Version, embedded.Version)
	}
}

func TestPriceOverridesRefuseBadFiles(t *testing.T) {
	for name, body := range map[string]string{
		"not toml":    "this is = = not toml",
		"euro":        "currency = \"EUR\"\n",
		"no model":    "[[price]]\nprovider = \"p\"\n",
		"no provider": "[[price]]\nmodel = \"m\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadPricesWithOverrides(writePrices(t, body)); err == nil {
				t.Fatal("bad override accepted")
			}
		})
	}
}
