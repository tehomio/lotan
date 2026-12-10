// Price table types and loaders now live in internal/pricing. These aliases and
// wrappers keep the baseline API stable; behavior is unchanged.

package baseline

import "github.com/tehomio/lotan/internal/pricing"

// TokenCounts aliases pricing.TokenCounts.
type TokenCounts = pricing.TokenCounts

// PriceTable aliases pricing.PriceTable; Cost is inherited from it.
type PriceTable = pricing.PriceTable

// Price aliases pricing.Price.
type Price = pricing.Price

// parsePrices is kept as a backwards-compatible wrapper required by lotan-ziz.1 / design §3.1.
func parsePrices(data []byte) (PriceTable, error) { return pricing.ParsePrices(data) } //nolint:unused // backwards-compatible wrapper required by lotan-ziz.1 / design §3.1

// LoadPrices parses the embedded, versioned price table.
func LoadPrices() (PriceTable, error) { return pricing.LoadPrices() }
