// Package pricing holds the versioned USD price table and computes report-time
// dollar equivalents from complete token counts. The embedded prices.toml is
// the source of the table; callers parse it with LoadPrices or ParsePrices.
package pricing

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"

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

// LoadPricesWithOverrides parses the embedded table, then overlays each of
// paths in order (the user's prices.toml under the private root — ~/.lotan, or
// the legacy ~/.shachar — then the repository's <private root>/repos/<key>/prices.toml). A row replaces the row of the same
// (provider, model); a row with a new pair is appended, which is how a
// Bedrock, Vertex, Azure or proxy model ID is priced. A path that does not
// exist is skipped; an unreadable or invalid file is an error naming it. An
// override file needs no version or currency, but a currency other than USD is
// refused. The embedded version is kept.
func LoadPricesWithOverrides(paths ...string) (PriceTable, error) {
	table, err := LoadPrices()
	if err != nil {
		return table, err
	}
	table.Prices = append([]Price(nil), table.Prices...)
	for _, path := range paths {
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return PriceTable{}, fmt.Errorf("read price overrides %s: %w", path, err)
		}
		var overlay PriceTable
		if _, err := toml.Decode(string(data), &overlay); err != nil {
			return PriceTable{}, fmt.Errorf("parse price overrides %s: %w", path, err)
		}
		if overlay.Currency != "" && overlay.Currency != "USD" {
			return PriceTable{}, fmt.Errorf("price overrides %s: currency must be USD", path)
		}
		for _, row := range overlay.Prices {
			if row.Provider == "" || row.Model == "" {
				return PriceTable{}, fmt.Errorf("price overrides %s: every price needs a provider and a model", path)
			}
			table.set(row)
		}
	}
	return table, nil
}

// set replaces the row for row's (provider, model) or appends it.
func (p *PriceTable) set(row Price) {
	for i, existing := range p.Prices {
		if existing.Provider == row.Provider && existing.Model == row.Model {
			p.Prices[i] = row
			return
		}
	}
	p.Prices = append(p.Prices, row)
}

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
