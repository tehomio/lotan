package config

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Top tier deprecated alias
func TestRetiredTopTierPersonaPerLayer(t *testing.T) {
	for _, tc := range []struct {
		name, policy, local, want string
		warnings                  int
	}{
		{"invalid string ignored", "[top_tier]\nfrontier_persona = \"secret_BAD\"\n", "", "frontier", 1},
		{"integer and two layers", "[top_tier]\nfrontier_persona = 987654\n", "[top_tier]\ntier = \"efficient\"\nfrontier_persona = \"secret_BAD\"\n", "efficient", 2},
		{"no retired key", "", "[top_tier]\ntier = \"efficient\"\n", "efficient", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := tierRepo(t, tierTestLadder, tc.policy)
			if tc.local != "" {
				write(t, repo, LocalConfigRelPath, tc.local)
			}
			var warnings bytes.Buffer
			old := RetiredKeyWarnings
			RetiredKeyWarnings = &warnings
			t.Cleanup(func() { RetiredKeyWarnings = old })
			cfg, err := Load(repo, "")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TopTier.Tier != tc.want {
				t.Fatalf("tier = %q, want %q", cfg.TopTier.Tier, tc.want)
			}
			lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
			if warnings.Len() == 0 {
				lines = nil
			}
			if len(lines) != tc.warnings {
				t.Fatalf("warnings = %q", warnings.String())
			}
			layout, err := ResolveLayout(repo)
			if err != nil {
				t.Fatalf("ResolveLayout(%s): %v", repo, err)
			}
			for i, line := range lines {
				path := NeutralConfigRelPath
				if i == 1 {
					path = layout.LocalConfigPath
				}
				fullPath := path
				if !filepath.IsAbs(fullPath) {
					fullPath = filepath.Join(layout.RepoRoot, fullPath)
				}
				withoutPath := strings.ReplaceAll(line, fullPath, "")
				if !strings.Contains(line, fullPath) || !strings.Contains(line, "frontier_persona") || !strings.Contains(line, "ignored") || strings.Contains(withoutPath, "secret_BAD") || strings.Contains(withoutPath, "987654") {
					t.Errorf("unexpected warning %q", line)
				}
			}
		})
	}
}
