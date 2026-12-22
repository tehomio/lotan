package pricing

import "testing"

func TestPrice(t *testing.T) {
	table, err := ParsePrices([]byte(`version = "2026-01-01.1"
currency = "USD"
[[price]]
provider = "p"
model = "m"
input = 1.0
output = 2.0
cache_read = 0.1
cache_write = 1.25
`))
	if err != nil {
		t.Fatal(err)
	}
	one := int64(1000000)
	zero := int64(0)
	c := TokenCounts{&one, &one, &one, &one, &one}
	got, ok := table.Cost("p", "m", c)
	if !ok || got != 6.35 {
		t.Fatal(got, ok)
	}
	c.Input = &zero
	got, ok = table.Cost("p", "m", c)
	if !ok || got != 5.35 {
		t.Fatal(got, ok)
	}
	c.Input = nil
	if _, ok = table.Cost("p", "m", c); ok {
		t.Fatal("absent")
	}
	if _, ok = table.Cost("p", "unknown", TokenCounts{&one, &one, &one, &one, &one}); ok {
		t.Fatal("unknown")
	}
	embedded, err := LoadPrices()
	if err != nil || embedded.Version == "" {
		t.Fatal(embedded, err)
	}
	for _, model := range []string{"anthropic/claude-opus-5-6", "anthropic/claude-sonnet-5-6", "anthropic/claude-fable-5-2"} {
		if _, ok := embedded.Cost("anthropic", model, TokenCounts{&one, &one, &one, &one, &one}); !ok {
			t.Fatalf("embedded table does not price %s", model)
		}
	}
}

func TestParsePricesRejectsInvalid(t *testing.T) {
	for name, src := range map[string]string{
		"empty version": "version = \"\"\ncurrency = \"USD\"\n",
		"non-USD":       "version = \"2026-01-01.1\"\ncurrency = \"EUR\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParsePrices([]byte(src)); err == nil {
				t.Fatal("invalid table accepted")
			}
		})
	}
}
