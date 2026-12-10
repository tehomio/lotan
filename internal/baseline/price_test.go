package baseline

import "testing"

func TestLoadPricesWrapper(t *testing.T) {
	table, err := LoadPrices()
	if err != nil || table.Version == "" {
		t.Fatal(table, err)
	}
	if _, err := parsePrices([]byte(`version = ""` + "\ncurrency = \"USD\"\n")); err == nil {
		t.Fatal("invalid table accepted")
	}
}
