package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/testutil"
)

// tiersReportPersonas is the persona set of the synthetic manifest every
// fixture case runs against; each fixture ladder tiers all of them.
var tiersReportPersonas = []string{
	"architect", "build-orchestrator", "failure-triager", "infra-devops-engineer",
	"junior-engineer", "mid-engineer", "plan-architect", "principal-architect",
	"release-mechanic", "repair-verifier", "review-architect", "review-documenter",
	"review-junior-engineer", "review-sdet", "review-senior-engineer", "sdet",
	"security", "senior-engineer", "technical-writer", "verifier", "workflow-mechanic",
}

// syntheticAdapterManifest is an adapter manifest naming the given personas.
// Each [persona.pi.<name>] table keeps model and effort: the ladder loader
// reads them until they are retired, and ignores them afterwards.
func syntheticAdapterManifest(personas ...string) string {
	var b strings.Builder
	for _, name := range personas {
		fmt.Fprintf(&b, "[persona.pi.%s]\nmodel = \"anthropic/claude-sonnet-5-5\"\neffort = \"high\"\n\n", name)
	}
	return b.String()
}

// tiersReportCheckout builds a temporary checkout holding a synthetic adapter
// manifest (tiersReportPersonas) and the ladder layers of the named fixture case.
func tiersReportCheckout(t *testing.T, fixture string) string {
	t.Helper()
	root := t.TempDir()
	copyTiersFile := func(src, dst string) {
		t.Helper()
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		writeStatusTiersFile(t, root, dst, string(data))
	}
	writeStatusTiersFile(t, root, ".shachar/adapters/adapter.toml", syntheticAdapterManifest(tiersReportPersonas...))
	copyTiersFile(filepath.Join(fixture, "tiers.toml"), ".shachar/adapters/tiers.toml")
	if _, err := os.Stat(filepath.Join(fixture, "override.toml")); err == nil {
		copyTiersFile(filepath.Join(fixture, "override.toml"), ".agents/tiers.toml")
	}
	return root
}

func TestTiersReportGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		top  config.TopTier
		// wantError is true when the case must come out as the error form.
		wantError bool
		// check asserts what the golden alone would let drift.
		check func(t *testing.T, p *tiersPayload)
	}{
		{name: "two-tiers", top: config.TopTier{Tier: "frontier"}, check: func(t *testing.T, p *tiersPayload) {
			var top []string
			for _, row := range p.Personas {
				if row.Top {
					top = append(top, row.Persona)
				}
			}
			if strings.Join(top, ",") != "principal-architect,review-architect" {
				t.Errorf("top personas = %v, want exactly the frontier personas", top)
			}
		}},
		{name: "override", top: config.TopTier{Tier: "frontier"}},
		{name: "unknown-tier", top: config.TopTier{Tier: "frontier"}, wantError: true},
		{name: "bad-top-tier", top: config.TopTier{Tier: "missing"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := filepath.Join("testdata", "tiers-report", tc.name)
			p := buildTiersReport(tiersReportCheckout(t, fixture), tc.top)
			if p == nil {
				t.Fatal("buildTiersReport returned nil for a checkout with personas")
			}
			if (p.Error != "") != tc.wantError {
				t.Fatalf("Error = %q, want error: %v", p.Error, tc.wantError)
			}
			if tc.wantError && len(p.Personas) != 0 {
				t.Errorf("error form carries %d personas", len(p.Personas))
			}
			for _, row := range p.Personas {
				if row.Tier == "" {
					t.Errorf("persona %s has an empty tier", row.Persona)
				}
			}
			if tc.check != nil {
				tc.check(t, p)
			}
			js, err := json.MarshalIndent(p, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			testutil.Golden(t, filepath.Join(fixture, "want.json"), append(js, '\n'))
			testutil.Golden(t, filepath.Join(fixture, "want.txt"), []byte(strings.Join(renderTiersReport(p), "\n")+"\n"))
		})
	}
}

// A checkout with no adapter manifest and no ladder prints no table.
func TestTiersReportEmptyCheckout(t *testing.T) {
	if p := buildTiersReport(t.TempDir(), config.TopTier{Tier: "frontier"}); p != nil {
		t.Errorf("buildTiersReport of an empty checkout = %+v, want nil", p)
	}
	if got := renderTiersReport(nil); got != nil {
		t.Errorf("renderTiersReport(nil) = %q, want nil", got)
	}
}

// Values from committed files are untrusted on a terminal.
func TestTiersReportScrubs(t *testing.T) {
	p := &tiersPayload{
		TopTier: "fron\x1b[31mtier",
		Personas: []tiersPersonaPayload{{
			Persona: "arch\x1bitect",
			Tier:    "fron\x1b[31mtier",
			Top:     true,
			Bindings: []tiersBindingPayload{{
				Provider: "anthropic", Model: "claude\x1b]0;x\x07\nopus", Effort: "high", Check: "verified",
			}},
		}},
	}
	for _, q := range []*tiersPayload{p, {Error: "bad\x1b[2Jfile\nsecond"}} {
		out := strings.Join(renderTiersReport(q), "\n")
		if strings.ContainsAny(out, "\x1b\x07") {
			t.Errorf("rendered output holds a control byte: %q", out)
		}
		if got := len(renderTiersReport(q)); q.Error != "" && got != 1 {
			t.Errorf("error form rendered %d lines: %q", got, out)
		}
	}
	joined := strings.Join(renderTiersReport(p), "\n")
	for _, part := range []string{"arch", "itect", "claude", "opus", "anthropic"} {
		if !strings.Contains(joined, part) {
			t.Errorf("scrubbed output lost %q: %q", part, joined)
		}
	}
	for _, line := range renderTiersReport(p) {
		if strings.ContainsRune(line, '\n') {
			t.Errorf("a rendered line holds a newline: %q", line)
		}
	}
}
