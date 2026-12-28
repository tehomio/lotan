package specstd

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/researchstd"
)

func mustBuiltin(t *testing.T) *Standards {
	t.Helper()
	s, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan standards` cross-suite integrity and staleness subcommand family
// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestBuiltinHydratesCitedSourcesFromTheResearchCatalog(t *testing.T) {
	s := mustBuiltin(t)
	cat, err := researchstd.Load()
	if err != nil {
		t.Fatal(err)
	}
	hydrated := map[string]Source{}
	for _, src := range s.Sources {
		hydrated[src.ID] = src
	}
	for _, r := range s.Rules {
		for _, id := range r.Sources {
			want, _ := cat.Source(id)
			if got, ok := hydrated[id]; !ok || got.Title != want.Title || got.ReviewedAt != want.ReviewedAt {
				t.Errorf("rule %q cites %q: hydrated %+v, catalog %+v", r.ID, id, got, want)
			}
		}
	}
	if fs := researchstd.Check(cat, []researchstd.DomainSuite{s.Suite()}, time.Now()); researchstd.HasErrors(fs) {
		t.Errorf("embedded manifest fails the research integrity check: %+v", fs)
	}
	if len(s.Rubrics()) != 6 {
		t.Errorf("rubrics = %d, want 6", len(s.Rubrics()))
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Optional `.agents/spec-standards.toml` repository standards overlay
func TestOverlayMergeAppliesTighteningsAndWaiverCategories(t *testing.T) {
	overlay := `
schema_version = 1
waiver_categories = [
  "external-repo:",
  "ci-workflow:",
  "repro-or-container:",
  "skill-eval:",
  "meta-or-one-time-migration:",
]
[limits]
min_path_depth = 3
max_path_depth = 4
max_spec_lines = 400
max_requirements_per_spec = 25
max_requirement_chars = 400
max_readme_bytes = 12288
max_file_bytes = 524288
[[sources]]
id = "acme:spec-guide"
org = "Acme"
title = "Acme specification guide"
year = 2026
ref = "https://example.com/spec-guide"
[[rules]]
id = "repo-no-tbd"
category = "clarity"
mode = "machine"
severity = "warning"
summary = "No TBD placeholders in specifications."
sources = ["acme:spec-guide", "iso:29148"]
check = "regex-forbid"
[rules.params]
pattern = "TBD"
[[overrides]]
id = "rfc2119-keyword"
action = "error"
reason = "require explicit RFC 2119 keywords"
[[overrides]]
id = "readme-bloat"
action = "suppress"
reason = "legacy README trimmed in a later phase"
[[overrides]]
id = "sections-required"
action = "error"
reason = "restating a locked error is allowed"
`
	base := mustBuiltin(t)
	baseSources := len(base.Sources)
	baseCats := slices.Clone(base.WaiverCategories)
	s, err := Merge(base, []byte(overlay), OverlayRel)
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MinPathDepth != 3 || s.Limits.MaxPathDepth != 4 || s.Limits.MaxSpecLines != 400 ||
		s.Limits.MaxRequirementsPerSpec != 25 || s.Limits.MaxRequirementChars != 400 ||
		s.Limits.MaxReadmeBytes != 12288 || s.Limits.MaxFileBytes != 524288 {
		t.Errorf("limits: %+v", s.Limits)
	}
	if !slices.Equal(s.WaiverCategories, []string{"external-repo:", "ci-workflow:", "repro-or-container:", "skill-eval:", "meta-or-one-time-migration:"}) {
		t.Errorf("waiver_categories = %v", s.WaiverCategories)
	}
	if r, _ := s.Rule("rfc2119-keyword"); r.Severity != SeverityError {
		t.Errorf("rfc2119-keyword = %+v", r)
	}
	if r, _ := s.Rule("readme-bloat"); !r.Suppressed {
		t.Errorf("readme-bloat = %+v", r)
	}
	if _, ok := s.Rule("repo-no-tbd"); !ok {
		t.Error("repo-no-tbd missing")
	}
	if !hasSource(s, "acme:spec-guide") || !hasSource(s, "iso:29148") || len(s.Overrides) != 3 || s.Overlay != OverlayRel {
		t.Errorf("sources/overrides: %v / %v", s.Sources, s.Overrides)
	}
	if base.Limits.MaxSpecLines != 500 || !slices.Equal(base.WaiverCategories, baseCats) || len(base.Sources) != baseSources || base.Overlay != "" {
		t.Errorf("merge mutated its base: %+v", base)
	}
	// A second overlay keeps the first one's sources and can tighten further.
	s2, err := Merge(s, []byte("schema_version = 1\n[limits]\nmax_spec_lines = 300\n"), "o2.toml")
	if err != nil || s2.Limits.MaxSpecLines != 300 || !hasSource(s2, "acme:spec-guide") {
		t.Fatalf("second overlay: %+v, %v", s2, err)
	}
}

func hasSource(s *Standards, id string) bool {
	for _, src := range s.Sources {
		if src.ID == id {
			return true
		}
	}
	return false
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Optional `.agents/spec-standards.toml` repository standards overlay
func TestOverlayRefusesRelaxingInvalidTokensAndLockedRules(t *testing.T) {
	rule := func(extra string) string {
		return "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"clarity\"\nmode = \"rubric\"\nseverity = \"warning\"\nsummary = \"x\"\n" + extra
	}
	override := func(id, action string) string {
		return "schema_version = 1\n[[overrides]]\nid = \"" + id + "\"\naction = \"" + action + "\"\nreason = \"x\"\n"
	}
	for _, tc := range []struct{ name, overlay, want string }{
		{"unknown schema", "schema_version = 2\n", "schema_version 2"},
		{"unknown key", "schema_version = 1\nbogus = 1\n", "bogus"},
		{"negative limit", "schema_version = 1\n[limits]\nmax_spec_lines = -1\n", "can only tighten"},
		{"zero limit", "schema_version = 1\n[limits]\nmax_readme_bytes = 0\n", "can only tighten"},
		{"relax max_spec_lines", "schema_version = 1\n[limits]\nmax_spec_lines = 600\n", "can only tighten"},
		{"relax max_path_depth", "schema_version = 1\n[limits]\nmax_path_depth = 5\n", "can only tighten"},
		{"relax min_path_depth", "schema_version = 1\n[limits]\nmin_path_depth = 1\n", "can only tighten"},
		{"min exceeds max depth", "schema_version = 1\n[limits]\nmin_path_depth = 4\nmax_path_depth = 3\n", "must not exceed"},
		{"empty waiver_categories", "schema_version = 1\nwaiver_categories = []\n", "must not be empty"},
		{"invalid waiver category missing colon", "schema_version = 1\nwaiver_categories = [\"ci-workflow\"]\n", "must match <kebab>:"},
		{"invalid waiver category uppercase", "schema_version = 1\nwaiver_categories = [\"CI:\"]\n", "must match <kebab>:"},
		{"duplicate waiver category", "schema_version = 1\nwaiver_categories = [\"ci:\", \"ci:\"]\n", "listed twice"},
		{"suppress locked", override("sections-required", "suppress"), "\"sections-required\" is locked"},
		{"downgrade locked", override("secret-leak", "warn"), "\"secret-leak\" is locked"},
		{"downgrade rubric", override("ears-clarity", "warn"), "only suppress"},
		{"override without reason", "schema_version = 1\n[[overrides]]\nid = \"readme-bloat\"\naction = \"suppress\"\nreason = \" \"\n", "non-empty reason"},
		{"unknown override target", override("nope", "suppress"), "unknown rule"},
		{"add locked rule", rule("locked = true\n"), "locked rule"},
		{"redefine built-in rule", strings.Replace(rule(""), "\"mine\"", "\"path-leak\"", 1), "already exists"},
		{"custom machine check", strings.Replace(rule("check = \"shell\"\n"), "rubric", "machine", 1), "regex-forbid"},
		{"unknown source", rule("sources = [\"nobody:nothing\"]\n"), "unknown source"},
		{"source shadows the catalog", "schema_version = 1\n[[sources]]\nid = \"iso:29148\"\norg = \"x\"\ntitle = \"x\"\nyear = 2026\nref = \"x\"\n", "research catalog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Merge(mustBuiltin(t), []byte(tc.overlay), "o.toml")
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Optional `.agents/spec-standards.toml` repository standards overlay
func TestLoadAndResolveApplyRepoOverlayAndStopAtRepoRoot(t *testing.T) {
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	nested := filepath.Join(repo, "a", "b")
	for _, d := range []string{filepath.Join(repo, ".git"), nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := Load(""); err != nil || s.Overlay != "" || s.Limits.MaxSpecLines != 500 {
		t.Fatalf("Load empty: %+v, %v", s, err)
	}
	// An overlay above the repo root must never apply.
	writeFiles(t, outer, map[string]string{OverlayRel: "schema_version = 1\n[limits]\nmax_spec_lines = 100\n"})
	if s, err := Resolve(nested, ""); err != nil || s.Overlay != "" || s.Limits.MaxSpecLines != 500 {
		t.Fatalf("no repo overlay: %+v, %v", s, err)
	}
	writeFiles(t, repo, map[string]string{OverlayRel: "schema_version = 1\n[limits]\nmax_spec_lines = 350\n"})
	if s, err := Resolve(nested, ""); err != nil || s.Limits.MaxSpecLines != 350 || s.Overlay == "" {
		t.Fatalf("repo overlay: %+v, %v", s, err)
	}
	writeFiles(t, repo, map[string]string{OverlayRel: "schema_version = 1\n[[overrides]]\nid = \"path-leak\"\naction = \"suppress\"\nreason = \"x\"\n"})
	if _, err := Resolve(nested, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("locked-rule relaxation in repo overlay: %v", err)
	}
	if _, err := Load(filepath.Join(outer, "missing.toml")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing explicit overlay: %v", err)
	}
}
