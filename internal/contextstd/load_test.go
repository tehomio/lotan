package contextstd

import (
	"errors"
	"os"
	"path/filepath"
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
}

func TestOverlayMergeAppliesTightenings(t *testing.T) {
	overlay := `
schema_version = 1
[limits]
max_entrypoint_lines = 120
max_always_loaded_bytes = 16000
max_doc_jaccard = 0.4
[[sources]]
id = "acme:handbook"
org = "Acme"
title = "Acme agent handbook"
year = 2026
ref = "https://example.com/handbook"
[[rules]]
id = "repo-no-todo"
category = "context"
mode = "machine"
severity = "warning"
summary = "No TODOs in context files."
sources = ["acme:handbook", "liu:lost-in-the-middle"]
check = "regex-forbid"
[rules.params]
pattern = "TODO"
[[overrides]]
id = "harness-divergence"
action = "error"
reason = "one contract for every harness"
[[overrides]]
id = "doc-duplication"
action = "suppress"
reason = "generated mirrors are expected here"
[[overrides]]
id = "entrypoint-size"
action = "error"
reason = "restating a locked error is allowed"
`
	base := mustBuiltin(t)
	baseSources := len(base.Sources)
	s, err := Merge(base, []byte(overlay), OverlayRel)
	if err != nil {
		t.Fatal(err)
	}
	if s.Limits.MaxEntrypointLines != 120 || s.Limits.TargetEntrypointLinesMax > 120 ||
		s.Limits.MaxAlwaysLoadedBytes != 16000 || s.Limits.MaxDocJaccard != 0.4 {
		t.Errorf("limits: %+v", s.Limits)
	}
	if r, _ := s.Rule("harness-divergence"); r.Severity != SeverityError {
		t.Errorf("harness-divergence = %+v", r)
	}
	if r, _ := s.Rule("doc-duplication"); !r.Suppressed {
		t.Errorf("doc-duplication = %+v", r)
	}
	if r, ok := s.Rule("repo-no-todo"); !ok || !r.AppliesToScope(ScopeStandalone) {
		t.Errorf("repo-no-todo = %+v", r)
	}
	if !hasSource(s, "acme:handbook") || !hasSource(s, "liu:lost-in-the-middle") || len(s.Overrides) != 3 || s.Overlay != OverlayRel {
		t.Errorf("sources/overrides: %v / %v", s.Sources, s.Overrides)
	}
	if base.Limits.MaxEntrypointLines != HardMaxEntrypointLines || len(base.Sources) != baseSources || base.Overlay != "" {
		t.Errorf("merge mutated its base: %+v", base)
	}
	// A second overlay keeps the first one's sources and can tighten further.
	s2, err := Merge(s, []byte("schema_version = 1\n[limits]\nmax_entrypoint_lines = 100\n"), "o2.toml")
	if err != nil || s2.Limits.MaxEntrypointLines != 100 || !hasSource(s2, "acme:handbook") {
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

func TestOverlayRefusesRelaxingAndLockedRules(t *testing.T) {
	rule := func(extra string) string {
		return "schema_version = 1\n[[rules]]\nid = \"mine\"\ncategory = \"context\"\nmode = \"rubric\"\nseverity = \"warning\"\nsummary = \"x\"\n" + extra
	}
	override := func(id, action string) string {
		return "schema_version = 1\n[[overrides]]\nid = \"" + id + "\"\naction = \"" + action + "\"\nreason = \"x\"\n"
	}
	for _, tc := range []struct{ name, overlay, want string }{
		{"unknown schema", "schema_version = 2\n", "schema_version 2"},
		{"unknown key", "schema_version = 1\nbogus = 1\n", "bogus"},
		{"relax entrypoint lines", "schema_version = 1\n[limits]\nmax_entrypoint_lines = 151\n", "can only tighten"},
		{"relax entrypoint bytes", "schema_version = 1\n[limits]\nmax_entrypoint_bytes = 9000\n", "can only tighten"},
		{"relax always-loaded budget", "schema_version = 1\n[limits]\nmax_always_loaded_bytes = 30000\n", "can only tighten"},
		{"relax jaccard", "schema_version = 1\n[limits]\nmax_doc_jaccard = 0.9\n", "can only tighten"},
		{"target past its maximum", "schema_version = 1\n[limits]\ntarget_entrypoint_lines_max = 200\n", "target_entrypoint_lines_max"},
		{"suppress locked", override("entrypoint-size", "suppress"), "\"entrypoint-size\" is locked"},
		{"downgrade locked", override("links-valid", "warn"), "\"links-valid\" is locked"},
		{"downgrade rubric", override("signal-density", "warn"), "only suppress"},
		{"override without reason", "schema_version = 1\n[[overrides]]\nid = \"doc-duplication\"\naction = \"suppress\"\nreason = \" \"\n", "non-empty reason"},
		{"unknown override target", override("nope", "suppress"), "unknown rule"},
		{"add locked rule", rule("locked = true\n"), "locked rule"},
		{"redefine built-in rule", strings.Replace(rule(""), "\"mine\"", "\"path-leak\"", 1), "already exists"},
		{"custom machine check", strings.Replace(rule("check = \"shell\"\n"), "rubric", "machine", 1), "regex-forbid"},
		{"unknown source", rule("sources = [\"nobody:nothing\"]\n"), "unknown source"},
		{"source shadows the catalog", "schema_version = 1\n[[sources]]\nid = \"openai:agents-md\"\norg = \"x\"\ntitle = \"x\"\nyear = 2026\nref = \"x\"\n", "research catalog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Merge(mustBuiltin(t), []byte(tc.overlay), "o.toml")
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
}

func TestResolveAppliesTheRepoOverlayAndStopsAtTheRepoRoot(t *testing.T) {
	outer := t.TempDir()
	repo := filepath.Join(outer, "repo")
	nested := filepath.Join(repo, "a", "b")
	for _, d := range []string{filepath.Join(repo, ".git"), nested} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// An overlay above the repo root must never apply.
	writeFiles(t, outer, map[string]string{OverlayRel: "schema_version = 1\n[limits]\nmax_entrypoint_lines = 10\n"})
	if s, err := Resolve(nested, ""); err != nil || s.Overlay != "" || s.Limits.MaxEntrypointLines != HardMaxEntrypointLines {
		t.Fatalf("no repo overlay: %+v, %v", s, err)
	}
	writeFiles(t, repo, map[string]string{OverlayRel: "schema_version = 1\n[limits]\nmax_entrypoint_lines = 90\n"})
	if s, err := Resolve(nested, ""); err != nil || s.Limits.MaxEntrypointLines != 90 || s.Overlay == "" {
		t.Fatalf("repo overlay: %+v, %v", s, err)
	}
	writeFiles(t, repo, map[string]string{OverlayRel: "schema_version = 1\n[[overrides]]\nid = \"path-leak\"\naction = \"suppress\"\nreason = \"x\"\n"})
	if _, err := Resolve(nested, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("locked-rule relaxation in the repo overlay: %v", err)
	}
	if _, err := Resolve(nested, filepath.Join(outer, "missing.toml")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing explicit overlay: %v", err)
	}
}

func TestLoadBudgetParsesCeilingsAndRefusesMalformedFiles(t *testing.T) {
	open := func(t *testing.T, files map[string]string) *os.Root {
		t.Helper()
		dir := t.TempDir()
		writeFiles(t, dir, files)
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = root.Close() })
		return root
	}
	b, err := LoadBudget(open(t, map[string]string{BudgetRel: "# ceilings\n[files]\n\"AGENTS.md\" = 9775\n\".agents/overlay/skills/x.md\" = 4831\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := b.Ceiling("AGENTS.md"); !ok || c != 9775 {
		t.Errorf("AGENTS.md ceiling = %d, %v", c, ok)
	}
	if _, ok := b.Ceiling("CLAUDE.md"); ok {
		t.Error("unlisted file has a ceiling")
	}
	if _, err := LoadBudget(open(t, nil)); !errors.Is(err, ErrNoBudget) {
		t.Errorf("absent budget: %v", err)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"zero ceiling", "[files]\n\"AGENTS.md\" = 0\n", "must be positive"},
		{"absolute path", "[files]\n\"/etc/AGENTS.md\" = 10\n", "relative"},
		{"escaping path", "[files]\n\"../AGENTS.md\" = 10\n", "leaves the repository"},
		{"misspelt table", "[file]\n\"AGENTS.md\" = 10\n", "unknown keys"},
		{"not toml", "[files\n", "instruction-budget.toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadBudget(open(t, map[string]string{BudgetRel: tc.body}))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalid containing %q", err, tc.want)
			}
		})
	}
}
