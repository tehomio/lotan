// Package pricing holds the versioned USD price table and computes report-time
// dollar equivalents from complete token counts. The embedded prices.toml is
// the source of the table; callers parse it with LoadPrices or ParsePrices.
package pricing

import (
	_ "embed"
	"fmt"

	"github.com/BurntSushi/toml"
)

//go:embed prices.toml
var pricesData []byte

// TokenCounts holds nullable token counts; a pointer to zero is present.
type TokenCounts struct{ Input, Output, CacheRead, CacheWrite, Reasoning *int64 }

// PriceTable is a versioned table of USD prices per million tokens.
type PriceTable struct {
	Version  string  `toml:"version"`
	Currency string  `toml:"currency"`
	Prices   []Price `toml:"price"`
}

// Price describes a provider/model's USD rates per million tokens.
type Price struct {
	Provider   string   `toml:"provider"`
	Model      string   `toml:"model"`
	Input      float64  `toml:"input"`
	Output     float64  `toml:"output"`
	CacheRead  float64  `toml:"cache_read"`
	CacheWrite float64  `toml:"cache_write"`
	Reasoning  *float64 `toml:"reasoning"`
}

// ParsePrices decodes and validates a price table from TOML data.
func ParsePrices(data []byte) (PriceTable, error) {
	var p PriceTable
	if _, err := toml.Decode(string(data), &p); err != nil {
		return p, err
	}
	if p.Version == "" || p.Currency != "USD" {
		return p, fmt.Errorf("invalid price table version or currency")
	}
	return p, nil
}

// LoadPrices parses the embedded, versioned price table.
func LoadPrices() (PriceTable, error) { return ParsePrices(pricesData) }

// Cost computes the report-time cost; ok is false for unknown models or any
// absent or negative count. Zero counts remain valid.
func (p PriceTable) Cost(provider, model string, t TokenCounts) (dollars float64, ok bool) {
	counts := []*int64{t.Input, t.Output, t.CacheRead, t.CacheWrite, t.Reasoning}
	for _, v := range counts {
		if v == nil || *v < 0 {
			return 0, false
		}
	}
	for _, row := range p.Prices {
		if row.Provider == provider && row.Model == model {
			reasoning := row.Output
			if row.Reasoning != nil {
				reasoning = *row.Reasoning
			}
			return (float64(*t.Input)*row.Input + float64(*t.Output)*row.Output + float64(*t.CacheRead)*row.CacheRead + float64(*t.CacheWrite)*row.CacheWrite + float64(*t.Reasoning)*reasoning) / 1e6, true
		}
	}
	return 0, false
}
