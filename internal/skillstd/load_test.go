package skillstd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestOverlayMergeAppliesTightenings(t *testing.T) {
	overlay := `
schema_version = 1
[limits]
max_description_chars = 800
max_sibling_jaccard = 0.4
[structure]
optional_sections = ["examples"]
standalone_severity = "error"
[[rules]]
id = "repo-no-todo"
category = "context"
mode = "machine"
severity = "warning"
summary = "No TODOs."
check = "regex-forbid"
[rules.params]
pattern = "TODO"
[[rules]]
id = "repo-voice"
category = "discovery"
mode = "rubric"
severity = "warning"
summary = "Reads in the repo voice."
[[overrides]]
id = "description-concise"
action = "error"
reason = "descriptions are paid for every session"
[[overrides]]
id = "body-concise"
action = "suppress"
reason = "long runbooks are expected here"
`
	base := mustBuiltin(t)
	baseChars, baseRules := base.Limits.MaxDescriptionChars, len(base.Rules)
	s, err := Merge(base, []byte(overlay), "overlay.toml")
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MaxDescriptionChars != 800 || s.Limits.MaxSiblingJaccard != 0.4 {
		t.Errorf("limits: %+v", s.Limits)
	}
	if got := s.Structure.CanonicalOrder[len(s.Structure.CanonicalOrder)-1]; got != "examples" || s.Structure.StandaloneSeverity != SeverityError {
		t.Errorf("structure: %+v", s.Structure)
	}
	if r, _ := s.Rule("description-concise"); r.Severity != SeverityError {
		t.Errorf("description-concise = %+v", r)
	}
	if r, _ := s.Rule("body-concise"); !r.Suppressed {
		t.Errorf("body-concise = %+v", r)
	}
	if _, ok := s.Rule("repo-no-todo"); !ok || len(s.Overrides) != 2 || s.Overlay != "overlay.toml" {
		t.Errorf("rules/overrides/overlay: %v %v", s.Overrides, s.Overlay)
	}
	// The base manifest is untouched by the merge.
	if base.Limits.MaxDescriptionChars != baseChars || len(base.Rules) != baseRules || base.Overlay != "" {
		t.Errorf("merge mutated its base: %+v, %d rules (was %d chars, %d rules)", base.Limits, len(base.Rules), baseChars, baseRules)
	}
}

func TestOverlayRefusals(t *testing.T) {
	for _, tc := range []struct{ name, overlay, want string }{
		{"unknown schema", "schema_version = 2\n", "schema_version 2"},
		{"unknown nested key", "schema_version = 1\n[limits]\nbogus = 1\n", "limits.bogus"},
		{"relax body limit", "schema_version = 1\n[limits]\nmax_body_lines = 501\n", "can only tighten"},
		{"target past its maximum", "schema_version = 1\n[limits]\ntarget_body_lines_max = 900\n", "target_body_lines_max"},
		{"suppress locked", "schema_version = 1\n[[overrides]]\nid = \"path-leak\"\naction = \"suppress\"\nreason = \"x\"\n", "path-leak\" is locked"},
		{"downgrade locked", "schema_version = 1\n[[overrides]]\nid = \"links-valid\"\naction = \"warn\"\nreason = \"x\"\n", "links-valid\" is locked"},
		{"downgrade structure", "schema_version = 1\n[[overrides]]\nid = \"canonical-structure\"\naction = \"warn\"\nreason = \"x\"\n", "canonical-structure\" is an error rule"},
		{"override without reason", "schema_version = 1\n[[overrides]]\nid = \"body-concise\"\naction = \"suppress\"\nreason = \"  \"\n", "non-empty reason"},
		{"unknown override target", "schema_version = 1\n[[overrides]]\nid = \"nope\"\naction = \"suppress\"\nreason = \"x\"\n", "unknown rule"},
		{"bad action", "schema_version = 1\n[[overrides]]\nid = \"body-concise\"\naction = \"mute\"\nreason = \"x\"\n", "action \"mute\""},
		{"duplicate rule id", "schema_version = 1\n[[rules]]\nid = \"path-leak\"\ncategory = \"context\"\nmode = \"rubric\"\nseverity = \"warning\"\nsummary = \"x\"\n", "already exists"},
		{"overlay locked rule", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"rubric\"\nseverity = \"warning\"\nlocked = true\nsummary = \"x\"\n", "locked rule"},
		{"custom machine check", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"machine\"\nseverity = \"warning\"\nsummary = \"x\"\ncheck = \"shell\"\n", "regex-forbid"},
		{"bad regex", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"machine\"\nseverity = \"warning\"\nsummary = \"x\"\ncheck = \"regex-forbid\"\n[rules.params]\npattern = \"(\"\n", "RE2"},
		{"relax structure", "schema_version = 1\n[structure]\nallow_undeclared_top_level_tags = true\n", "relaxes"},
		{"redeclare tag", "schema_version = 1\n[structure]\nrequired_sections = [\"workflow\"]\n", "already declared"},
		{"bad tag name", "schema_version = 1\n[structure]\noptional_sections = [\"Bad Tag\"]\n", "not a valid tag name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Merge(mustBuiltin(t), []byte(tc.overlay), "o.toml")
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
}

func TestResolveFindsTheRepoOverlayAndStopsAtTheRepoRoot(t *testing.T) {
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	nested := filepath.Join(repo, "a", "b")
	for _, d := range []string{filepath.Join(repo, ".git"), nested, filepath.Join(repo, ".agents")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// An overlay above the repo root must never apply.
	write := func(p, c string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outer, ".agents", "skill-standards.toml"), "schema_version = 1\n[limits]\nmax_body_lines = 1\n")
	s, err := Resolve(nested, "")
	if err != nil || s.Overlay != "" || s.Limits.MaxBodyLines != 500 {
		t.Fatalf("no repo overlay: %+v, %v", s.Limits, err)
	}
	write(filepath.Join(repo, ".agents", "skill-standards.toml"), "schema_version = 1\n[limits]\nmax_body_lines = 300\n")
	s, err = Resolve(nested, "")
	if err != nil || s.Limits.MaxBodyLines != 300 || s.Overlay == "" {
		t.Fatalf("repo overlay: %+v, %v", s, err)
	}
	explicit := filepath.Join(outer, "explicit.toml")
	write(explicit, "schema_version = 1\n[limits]\nmax_body_lines = 100\n")
	if s, err = Resolve(nested, explicit); err != nil || s.Limits.MaxBodyLines != 100 {
		t.Fatalf("explicit overlay: %+v, %v", s, err)
	}
	if _, err = Resolve(nested, filepath.Join(outer, "missing.toml")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing explicit overlay: %v", err)
	}
}

func TestBuiltinSourcesAreHydratedFromResearchCatalog(t *testing.T) {
	s := mustBuiltin(t)
	cat, err := researchstd.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Sources) == 0 {
		t.Fatal("built-in standards expose no sources")
	}
	listed := map[string]bool{}
	for _, src := range s.Sources {
		want, ok := cat.Source(src.ID)
		if !ok {
			t.Fatalf("source %q is not in the research catalog", src.ID)
		}
		if src.Org != want.Org || src.Title != want.Title || src.Year != want.Year || src.Ref != want.Ref {
			t.Errorf("source %q = %+v, want catalog entry %+v", src.ID, src, want)
		}
		listed[src.ID] = true
	}
	for _, r := range s.Rules {
		for _, id := range r.Sources {
			if !listed[id] {
				t.Errorf("rule %q cites %q, which Sources does not list", r.ID, id)
			}
		}
	}
}
