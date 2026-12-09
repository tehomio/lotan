package baseline

import "testing"

func TestPrice(t *testing.T) {
	table, err := parsePrices([]byte(`version = "2026-01-01.1"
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
}
