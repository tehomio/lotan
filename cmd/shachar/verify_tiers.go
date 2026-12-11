// The harness-catalog half of `shachar verify`: it checks every binding
// of a provider in use against `pi --list-models`.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/catalog"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/tiers"
)

// tiersProbeTimeout bounds the one pi --list-models run verify makes.
const tiersProbeTimeout = 20 * time.Second

// tiersPiBinary is the harness binary the catalog probe runs.
const tiersPiBinary = "pi"

// The Check values checkTiersCatalog writes into tiersBindingPayload.Check.
const (
	tiersCheckVerified   = "verified"
	tiersCheckUnverified = "unverified"
	tiersCheckClamped    = "clamped"
	tiersCheckRefused    = "refused"
	tiersCheckNotInUse   = "not-in-use"
)

// tiersCheck is the outcome of the catalog check: the lines verify prints after
// the binding table, and whether a binding was refused (verify then exits 1).
type tiersCheck struct {
	lines   []string
	refused bool
}

// checkTiersCatalog checks every binding of p against cat, setting each
// binding's Check and p.Checks, and returns the lines to print. inUse is the
// sorted list of providers in use. It does no I/O. A nil or errored p returns
// the zero tiersCheck: the caller handles those.
func checkTiersCatalog(p *tiersPayload, inUse []string, cat catalog.Catalog, catErr error) tiersCheck {
	if p == nil || p.Error != "" {
		return tiersCheck{}
	}
	var counts tiersCheckCounts
	var refusedLines, clampedLines []string
	unverified := map[string]bool{}
	for i := range p.Personas {
		row := &p.Personas[i]
		for j := range row.Bindings {
			b := &row.Bindings[j]
			line := classifyTiersBinding(row, b, inUse, cat, catErr)
			switch b.Check {
			case tiersCheckUnverified:
				counts.Unverified++
				unverified[b.Provider] = true
			case tiersCheckRefused:
				counts.Refused++
				refusedLines = append(refusedLines, line)
			case tiersCheckClamped:
				counts.Clamped++
				clampedLines = append(clampedLines, line)
			case tiersCheckVerified:
				counts.Verified++
			}
		}
	}
	p.Checks = &counts
	lines := append(refusedLines, clampedLines...)
	lines = append(lines, unverifiedTiersLines(inUse, unverified, catErr)...)
	lines = append(lines, fmt.Sprintf("tiers: %d verified, %d unverified, %d clamped, %d refused", counts.Verified, counts.Unverified, counts.Clamped, counts.Refused))
	return tiersCheck{lines: lines, refused: counts.Refused > 0}
}

// classifyTiersBinding sets b.Check for one binding of row and returns its
// refused or clamped line; every other classification has no line and returns
// the empty string.
func classifyTiersBinding(row *tiersPersonaPayload, b *tiersBindingPayload, inUse []string, cat catalog.Catalog, catErr error) string {
	if !slices.Contains(inUse, b.Provider) {
		b.Check = tiersCheckNotInUse
		return ""
	}
	if catErr != nil || !cat.LoggedIn(b.Provider) {
		b.Check = tiersCheckUnverified
		return ""
	}
	where := fmt.Sprintf("persona %s tier %s provider %s", term.ScrubName(row.Persona), term.ScrubName(row.Tier), term.ScrubName(b.Provider))
	m, ok := cat.Lookup(b.Provider, b.Model)
	switch {
	case !ok:
		b.Check = tiersCheckRefused
		return fmt.Sprintf("refused: %s: model %s is not in the harness catalog", where, term.ScrubName(b.Model))
	case !m.Thinking && b.Effort != "off":
		b.Check = tiersCheckClamped
		return fmt.Sprintf("clamped: %s: effort %s is clamped by pi (model %s does not support thinking)", where, term.ScrubName(b.Effort), term.ScrubName(b.Model))
	}
	b.Check = tiersCheckVerified
	return ""
}

// unverifiedTiersLines is one line per provider in use that has an unverified
// binding, in inUse order.
func unverifiedTiersLines(inUse []string, unverified map[string]bool, catErr error) []string {
	var lines []string
	for _, provider := range inUse {
		if !unverified[provider] {
			continue
		}
		reason := "not logged in to pi"
		if catErr != nil {
			reason = "pi --list-models failed: " + term.ScrubTerminalText(catErr.Error())
		}
		lines = append(lines, fmt.Sprintf("unverified: provider %s is in use but %s", term.ScrubName(provider), reason))
	}
	return lines
}

// tiersInUse is the sorted intersection of the ladder's provider set and the
// fleet's provider list (the scheduler's [usage] auth_keys): the providers in use.
func tiersInUse(ladderProviders, authKeys []string) []string {
	inUse := []string{}
	for _, provider := range ladderProviders {
		if slices.Contains(authKeys, provider) && !slices.Contains(inUse, provider) {
			inUse = append(inUse, provider)
		}
	}
	slices.Sort(inUse)
	return inUse
}

// runVerifyTiers builds the binding table of the repo scope and checks it
// against the harness catalog. cfg and cfgErr are the read-only resolution
// verify already made; a configuration refusal comes back as the Error form
// with refused set, as does a ladder refusal. pi runs only when some tiered
// persona has a binding of a provider in use.
func runVerifyTiers(cfg config.Config, cfgErr error) (*tiersPayload, tiersCheck) {
	if cfgErr != nil {
		return &tiersPayload{Personas: []tiersPersonaPayload{}, Error: cfgErr.Error()}, tiersCheck{refused: true}
	}
	opts := tierOptionsFor(cfg)
	p := buildTiersReportFrom(opts, cfg.TopTier)
	if p == nil {
		return nil, tiersCheck{}
	}
	if p.Error != "" {
		return p, tiersCheck{refused: true}
	}
	l, err := tiers.LoadLayered(opts)
	if err != nil {
		// buildTiersReport just loaded this ladder; a failure here is a race.
		p.Error = err.Error()
		return p, tiersCheck{refused: true}
	}
	inUse := tiersInUse(l.Providers(), cfg.Usage.AuthKeys)
	var cat catalog.Catalog
	var catErr error
	if tieredBindingInUse(p, inUse) {
		ctx, cancel := context.WithTimeout(context.Background(), tiersProbeTimeout)
		defer cancel()
		cat, catErr = catalog.Probe(ctx, tiersPiBinary)
	}
	return p, checkTiersCatalog(p, inUse, cat, catErr)
}

// tieredBindingInUse reports whether some persona has a binding whose provider
// is in use: the only case that needs the catalog.
func tieredBindingInUse(p *tiersPayload, inUse []string) bool {
	for _, row := range p.Personas {
		for _, b := range row.Bindings {
			if slices.Contains(inUse, b.Provider) {
				return true
			}
		}
	}
	return false
}
