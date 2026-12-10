package personastd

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
max_description_chars = 400
max_persona_files = 16
max_sibling_jaccard = 0.4
[structure]
optional_sections = ["examples"]
standalone_severity = "error"
[escalation]
non_persona_targets = ["ops-pager"]
[[rules]]
id = "repo-no-todo"
category = "context"
mode = "machine"
severity = "warning"
summary = "No TODOs."
check = "regex-forbid"
[rules.params]
pattern = "TODO"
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
	if base.Limits.MaxPersonaFiles != 0 {
		t.Fatalf("product default roster cap = %d, want unlimited", base.Limits.MaxPersonaFiles)
	}
	baseTargets := len(base.Escalation.NonPersonaTargets)
	s, err := Merge(base, []byte(overlay), ".agents/persona-standards.toml")
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MaxDescriptionChars != 400 || s.Limits.MaxPersonaFiles != 16 || s.Limits.MaxSiblingJaccard != 0.4 {
		t.Errorf("limits: %+v", s.Limits)
	}
	if got := s.Structure.CanonicalOrder[len(s.Structure.CanonicalOrder)-1]; got != "examples" || s.Structure.StandaloneSeverity != SeverityError {
		t.Errorf("structure: %+v", s.Structure)
	}
	if !s.Escalation.NonPersona("ops-pager") || !s.Escalation.NonPersona("human") {
		t.Errorf("escalation targets: %v", s.Escalation.NonPersonaTargets)
	}
	if r, _ := s.Rule("description-concise"); r.Severity != SeverityError {
		t.Errorf("description-concise = %+v", r)
	}
	if r, _ := s.Rule("body-concise"); !r.Suppressed {
		t.Errorf("body-concise = %+v", r)
	}
	if _, ok := s.Rule("repo-no-todo"); !ok || len(s.Overrides) != 2 {
		t.Errorf("rules/overrides: %v", s.Overrides)
	}
	if base.Limits.MaxPersonaFiles != 0 || len(base.Escalation.NonPersonaTargets) != baseTargets || base.Overlay != "" {
		t.Errorf("merge mutated its base: %+v", base)
	}
}

func TestOverlayRefusals(t *testing.T) {
	capped := "schema_version = 1\n[limits]\nmax_persona_files = 16\n"
	for _, tc := range []struct{ name, overlay, want string }{
		{"unknown schema", "schema_version = 2\n", "schema_version 2"},
		{"unknown top-level key", "schema_version = 1\nbogus = 1\n", "bogus"},
		{"relax body limit", "schema_version = 1\n[limits]\nmax_body_lines = 201\n", "can only tighten"},
		{"relax description limit", "schema_version = 1\n[limits]\nmax_description_chars = 900\n", "can only tighten"},
		{"negative roster cap", "schema_version = 1\n[limits]\nmax_persona_files = -1\n", "must not be negative"},
		{"target past its maximum", "schema_version = 1\n[limits]\ntarget_body_lines_max = 900\n", "target_body_lines_max"},
		{"suppress locked", "schema_version = 1\n[[overrides]]\nid = \"tool-boundary-compliance\"\naction = \"suppress\"\nreason = \"x\"\n", "tool-boundary-compliance\" is locked"},
		{"downgrade locked", "schema_version = 1\n[[overrides]]\nid = \"escalation-target-valid\"\naction = \"warn\"\nreason = \"x\"\n", "escalation-target-valid\" is locked"},
		{"downgrade structure", "schema_version = 1\n[[overrides]]\nid = \"canonical-structure\"\naction = \"warn\"\nreason = \"x\"\n", "canonical-structure\" is an error rule"},
		{"override without reason", "schema_version = 1\n[[overrides]]\nid = \"body-concise\"\naction = \"suppress\"\nreason = \"  \"\n", "non-empty reason"},
		{"unknown override target", "schema_version = 1\n[[overrides]]\nid = \"nope\"\naction = \"suppress\"\nreason = \"x\"\n", "unknown rule"},
		{"overlay locked rule", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"rubric\"\nseverity = \"warning\"\nlocked = true\nsummary = \"x\"\n", "locked rule"},
		{"custom machine check", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"machine\"\nseverity = \"warning\"\nsummary = \"x\"\ncheck = \"shell\"\n", "regex-forbid"},
		{"bad regex", "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"machine\"\nseverity = \"warning\"\nsummary = \"x\"\ncheck = \"regex-forbid\"\n[rules.params]\npattern = \"(\"\n", "RE2"},
		{"relax structure", "schema_version = 1\n[structure]\nallow_undeclared_top_level_tags = true\n", "relaxes"},
		{"redeclare tag", "schema_version = 1\n[structure]\nrequired_sections = [\"workflow\"]\n", "already declared"},
		{"relisted escalation target", "schema_version = 1\n[escalation]\nnon_persona_targets = [\"human\"]\n", "already listed"},
		{"bad escalation target", "schema_version = 1\n[escalation]\nnon_persona_targets = [\"Not A Name\"]\n", "not a valid target name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Merge(mustBuiltin(t), []byte(tc.overlay), "o.toml")
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
	// A cap, once set, can be lowered but never lifted.
	capBase, err := Merge(mustBuiltin(t), []byte(capped), "o.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, lift := range []string{"0", "17"} {
		_, err := Merge(capBase, []byte("schema_version = 1\n[limits]\nmax_persona_files = "+lift+"\n"), "o2.toml")
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "can only tighten") {
			t.Errorf("max_persona_files = %s: err = %v", lift, err)
		}
	}
	if s, err := Merge(capBase, []byte("schema_version = 1\n[limits]\nmax_persona_files = 10\n"), "o2.toml"); err != nil || s.Limits.MaxPersonaFiles != 10 {
		t.Errorf("lowering the cap: %+v, %v", s, err)
	}
}

func TestResolveFindsTheRepoOverlayAndStopsAtTheRepoRoot(t *testing.T) {
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	nested := filepath.Join(repo, "a", "b")
	for _, d := range []string{filepath.Join(repo, ".git"), nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, c string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An overlay above the repo root must never apply.
	write(filepath.Join(outer, ".agents", "persona-standards.toml"), "schema_version = 1\n[limits]\nmax_persona_files = 1\n")
	s, err := Resolve(nested, "")
	if err != nil || s.Overlay != "" || s.Limits.MaxPersonaFiles != 0 {
		t.Fatalf("no repo overlay: %+v, %v", s.Limits, err)
	}
	write(filepath.Join(repo, ".agents", "persona-standards.toml"), "schema_version = 1\n[limits]\nmax_persona_files = 16\n")
	s, err = Resolve(nested, "")
	if err != nil || s.Limits.MaxPersonaFiles != 16 || s.Overlay == "" {
		t.Fatalf("repo overlay: %+v, %v", s, err)
	}
	explicit := filepath.Join(outer, "explicit.toml")
	write(explicit, "schema_version = 1\n[limits]\nmax_persona_files = 4\n")
	if s, err = Resolve(nested, explicit); err != nil || s.Limits.MaxPersonaFiles != 4 {
		t.Fatalf("explicit overlay: %+v, %v", s.Limits, err)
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
