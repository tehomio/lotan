// The [selection] mode switch: which admission regime a configuration selects,
// the one-fleet identity a drains-mode configuration resolves to, and the
// normalisation that retires the multi-fleet keys in that mode.

package config

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// SelectionMode is the admission regime [selection] mode names.
type SelectionMode string

const (
	// SelectionModeLegacy is the retired label-selection admission. Load
	// resolves "legacy" and an unset mode to drains; only a Config that never
	// passed through Load (the zero Config, DefaultConfig) still reports it.
	SelectionModeLegacy SelectionMode = "legacy"
	// SelectionModeDrains is epic-only prioritized drains over one fleet.
	SelectionModeDrains SelectionMode = "drains"
)

// UnmarshalText accepts "legacy" and "drains", ignoring case and surrounding
// space; anything else, the empty string included, is a config error. An unset
// mode is expressed by omitting the key.
func (m *SelectionMode) UnmarshalText(b []byte) error {
	raw := string(b)
	switch v := SelectionMode(strings.ToLower(strings.TrimSpace(raw))); v {
	case SelectionModeLegacy, SelectionModeDrains:
		*m = v
		return nil
	}
	return errs.Configf("[selection] mode: must be \"legacy\" or \"drains\", got %q", raw)
}

// SelectionMode is the resolved admission regime: [selection] mode, or legacy
// when it is unset. A Config produced by Load never leaves it unset (Load
// resolves it to drains); only a zero Config or DefaultConfig reports legacy.
func (c Config) SelectionMode() SelectionMode {
	if c.Selection.Mode == "" {
		return SelectionModeLegacy
	}
	return c.Selection.Mode
}

// DrainsMode reports whether the configuration selects the drains regime. It
// is the one mode predicate callers read.
func (c Config) DrainsMode() bool {
	return c.SelectionMode() == SelectionModeDrains
}

// SingleFleet is the one fleet per repository. Domain is always "": the fleet
// owns every run on the board and stamps none, as an un-scoped fleet does
// today.
type SingleFleet struct {
	Domain string
}

// SingleFleet returns the one fleet the configuration resolves to; ok is true
// exactly in drains mode.
func (c Config) SingleFleet() (SingleFleet, bool) {
	return SingleFleet{}, c.DrainsMode()
}

// retiredKey is a retired key a layer set: path is the layer, key the dotted
// key.
type retiredKey struct {
	path, key string
}

// retiredKeyWarnings receives the retired-key warnings; tests replace it.
var retiredKeyWarnings io.Writer = os.Stderr

// retiredSelectionKeys are the dotted keys that drains mode retires, in
// warning order. "fleets" and "fleet" are top-level tables.
var retiredSelectionKeys = []string{
	"selection.include_labels",
	"selection.domain",
	"selection.domain_dimension",
	"selection.require_domain",
	"fleets",
	"fleet",
}

// recordRetiredKeys appends to cfg.retired every retired key md defines in the
// layer at path that is not recorded yet, so each key keeps its first layer.
func recordRetiredKeys(cfg *Config, md toml.MetaData, path string) {
	for _, key := range retiredSelectionKeys {
		if !md.IsDefined(strings.Split(key, ".")...) {
			continue
		}
		recorded := false
		for _, r := range cfg.retired {
			if r.key == key {
				recorded = true
				break
			}
		}
		if !recorded {
			cfg.retired = append(cfg.retired, retiredKey{path: path, key: key})
		}
	}
}

// normalizeDrains warns once per recorded retired key not yet warned about
// (naming the key and its layer, never the value), then resets the values the
// drains regime ignores. DomainDimension is kept: domain:* labels stay data
// labels.
func normalizeDrains(cfg *Config) {
	for _, r := range cfg.retired {
		if cfg.retiredWarned[r.key] {
			continue
		}
		if cfg.retiredWarned == nil {
			cfg.retiredWarned = map[string]bool{}
		}
		cfg.retiredWarned[r.key] = true
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(retiredKeyWarnings, "%s: warning: %s is retired by [selection] mode = \"drains\" and ignored\n", r.path, r.key)
	}
	cfg.Selection.IncludeLabels = nil
	cfg.Selection.Domain = ""
	cfg.Selection.RequireDomain = false
	cfg.Fleets = nil
	cfg.Fleet = DefaultFleetSlice()
}
