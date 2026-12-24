// The binding table that `shachar verify` and `shachar status` both print:
// which model and effort each persona runs on every provider, under which tier.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/tiers"
)

// tiersBindingPayload is one provider's binding of a persona. Check is set by
// verify only: verified, unverified, clamped, refused or not-in-use.
type tiersBindingPayload struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	Check    string `json:"check,omitempty"`
}

// tiersPersonaPayload is one persona's row: its tier, whether that is the top
// tier, and its binding on every provider the ladder binds, sorted by provider.
// Every row of a built report names a tier.
type tiersPersonaPayload struct {
	Persona  string                `json:"persona"`
	Tier     string                `json:"tier"`
	Top      bool                  `json:"top"`
	Bindings []tiersBindingPayload `json:"bindings"`
}

// tiersCheckCounts tallies the catalog check per binding. Verify sets it.
type tiersCheckCounts struct {
	Verified   int `json:"verified"`
	Unverified int `json:"unverified"`
	Clamped    int `json:"clamped"`
	Refused    int `json:"refused"`
}

// tiersPayload is the binding table. TopTier is empty when the ladder defines
// no tier; Personas are in tiers.Ladder.PersonaNames order.
type tiersPayload struct {
	TopTier  string                `json:"top_tier"`
	Personas []tiersPersonaPayload `json:"personas"`
	Error    string                `json:"error,omitempty"`
	Checks   *tiersCheckCounts     `json:"checks,omitempty"`
}

// buildTiersReport loads the ladder under root and returns the binding table. A
// ladder or top-tier refusal comes back as the Error form with no personas, as
// does a persona the ladder loader returned with no tier (an untiered persona
// is a configuration error, never a row). A checkout with no persona returns
// nil: it prints no table and carries no tiers key.
func buildTiersReport(root string, top config.TopTier) *tiersPayload {
	return buildTiersReportFrom(tiers.LoadOptions{CoreRoot: root, RepoRoot: root}, top)
}

// tierOptionsFor is the four-layer ladder stack of cfg's repository: the core
// ladder from its asset roots (the source checkout, or ~/.lotan/user-assets in
// a consumer repository), the user-global ~/.lotan/overlay layer, the
// committed layer and the per-repository ~/.lotan/overlay/repos/<key> layer.
func tierOptionsFor(cfg config.Config) tiers.LoadOptions {
	roots, _ := assetroots.Load(cfg) // a layout failure yields the checkout's roots
	return roots.TierLoadOptions()
}

// buildTiersReportFrom is buildTiersReport over the layered ladder opts names
// (tiers.LoadLayered).
func buildTiersReportFrom(opts tiers.LoadOptions, top config.TopTier) *tiersPayload {
	failed := func(err error) *tiersPayload {
		return &tiersPayload{Personas: []tiersPersonaPayload{}, Error: err.Error()}
	}
	l, err := tiers.LoadLayered(opts)
	if err != nil {
		return failed(err)
	}
	names := l.PersonaNames()
	if len(names) == 0 {
		return nil
	}
	for _, name := range names {
		if p, _ := l.Persona(name); p.Tier == "" {
			return failed(errs.Configf("persona %q has no tier: assign it one in %s or %s", name, tiers.DefaultPath, tiers.OverridePath))
		}
	}
	topTier, err := config.ResolveTopTier(top, l)
	if err != nil {
		return failed(err)
	}
	out := &tiersPayload{TopTier: topTier, Personas: make([]tiersPersonaPayload, 0, len(names))}
	for _, name := range names {
		p, _ := l.Persona(name)
		providers := make([]string, 0, len(p.Bindings))
		for provider := range p.Bindings {
			providers = append(providers, provider)
		}
		sort.Strings(providers)
		row := tiersPersonaPayload{
			Persona:  name,
			Tier:     p.Tier,
			Top:      p.Tier == topTier,
			Bindings: make([]tiersBindingPayload, 0, len(providers)),
		}
		for _, provider := range providers {
			b := p.Bindings[provider]
			row.Bindings = append(row.Bindings, tiersBindingPayload{Provider: provider, Model: b.Model, Effort: b.Effort})
		}
		out.Personas = append(out.Personas, row)
	}
	return out
}

// renderTiersReport renders the table as lines: nil for no table, one error
// line for the Error form, otherwise the top-tier line and one line per persona.
// Every value comes from a committed file, so each is scrubbed for the terminal.
func renderTiersReport(p *tiersPayload) []string {
	if p == nil {
		return nil
	}
	if p.Error != "" {
		return []string{"tiers: error: " + term.ScrubTerminalText(p.Error)}
	}
	top := term.ScrubName(p.TopTier)
	if top == "" {
		top = "none"
	}
	lines := []string{"tiers: top tier " + top}

	names := make([]string, len(p.Personas))
	tierCols := make([]string, len(p.Personas))
	nameWidth, tierWidth := 0, 0
	for i, row := range p.Personas {
		names[i] = term.ScrubName(row.Persona)
		tierCols[i] = tierColumn(row)
		nameWidth = max(nameWidth, utf8.RuneCountInString(names[i]))
		tierWidth = max(tierWidth, utf8.RuneCountInString(tierCols[i]))
	}
	for i, row := range p.Personas {
		bindings := make([]string, len(row.Bindings))
		for j, b := range row.Bindings {
			bindings[j] = renderTiersBinding(b)
		}
		line := fmt.Sprintf("  %-*s  %-*s  %s", nameWidth, names[i], tierWidth, tierCols[i], strings.Join(bindings, "; "))
		lines = append(lines, strings.TrimRight(line, " "))
	}
	return lines
}

// tierColumn is a persona's tier cell: "<tier> (top)" or "<tier>".
func tierColumn(row tiersPersonaPayload) string {
	tier := term.ScrubName(row.Tier)
	if row.Top {
		return tier + " (top)"
	}
	return tier
}

// renderTiersBinding renders "<provider>: <model> / <effort>" and, when the
// binding was checked, " [<check>]".
func renderTiersBinding(b tiersBindingPayload) string {
	s := fmt.Sprintf("%s: %s / %s", term.ScrubName(b.Provider), term.ScrubName(b.Model), term.ScrubName(b.Effort))
	if b.Check != "" {
		s += " [" + term.ScrubName(b.Check) + "]"
	}
	return s
}
