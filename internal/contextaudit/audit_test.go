package contextaudit

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/contextstd"
)

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// got lists findings as "severity path rule", sorted.
func got(r Report) []string {
	out := []string{}
	for _, f := range r.Findings {
		out = append(out, string(f.Severity)+" "+f.Path+" "+f.Rule)
	}
	sort.Strings(out)
	return out
}

func audit(t *testing.T, target string, opts Options) Report {
	t.Helper()
	r, err := Audit(target, opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func lines(n int) string { return strings.Repeat("- keep it short\n", n) }

// prose is a paragraph long enough to be compared for duplication.
const prose = "Release builds run through the reproducibility pipeline which rebuilds every artifact twice and compares checksums byte for byte before tagging."

func skill(name, desc string, hidden bool) string {
	s := "---\nname: " + name + "\ndescription: " + desc + "\n"
	if hidden {
		s += "disable-model-invocation: true\n"
	}
	return s + "---\n\nBody.\n"
}

func TestAuditMachineRules(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		// symlinks maps a link to its (relative) target.
		symlinks map[string]string
		overlay  string
		want     []string
	}{
		{
			name: "clean owned repository",
			files: map[string]string{
				"AGENTS.md":                   "# Repo\n\nSee [agent docs](.agents/docs/README.md).\n",
				".agents/docs/README.md":      "- [One](gotchas/one.md)\n- [Spec](../../openspec/specs/x/spec.md)\n",
				".agents/docs/gotchas/one.md": "# One\n",
				"openspec/specs/x/spec.md":    "# Spec\n",
			},
			want: []string{},
		},
		{
			name: "entrypoint and agent doc target sizes",
			files: map[string]string{
				"AGENTS.md":              lines(81),
				"pkg/AGENTS.md":          lines(80),
				".agents/docs/long.md":   lines(251),
				".agents/docs/README.md": "- [long](long.md)\n",
			},
			want: []string{
				"warning .agents/docs/long.md agent-doc-too-long",
				"warning AGENTS.md entrypoint-verbose",
			},
		},
		{
			name:  "hard entrypoint size from the linter",
			files: map[string]string{"AGENTS.md": lines(151)},
			want:  []string{"error AGENTS.md entrypoint-too-long"},
		},
		{
			name:    "overlay tightens the entrypoint limit",
			files:   map[string]string{"AGENTS.md": lines(60)},
			overlay: "schema_version = 1\n[limits]\nmax_entrypoint_lines = 50\ntarget_entrypoint_lines_max = 40\n",
			want:    []string{"error AGENTS.md entrypoint-too-long"},
		},
		{
			name: "instruction budget ceiling",
			files: map[string]string{
				"AGENTS.md":                       "# Repo with a long enough body\n",
				"CLAUDE.md":                       "AGENTS.md\n",
				".agents/instruction-budget.toml": "[files]\n\"AGENTS.md\" = 10\n\"CLAUDE.md\" = 100\n\"gone.md\" = 5\n",
			},
			want: []string{"error AGENTS.md instruction-budget-exceeded"},
		},
		{
			name: "invalid instruction budget",
			files: map[string]string{
				"AGENTS.md":                       "# Repo\n",
				".agents/instruction-budget.toml": "[files]\n\"../x\" = 10\n",
			},
			want: []string{"error .agents/instruction-budget.toml instruction-budget-invalid"},
		},
		{
			name: "broken links into docs and openspec",
			files: map[string]string{
				"AGENTS.md":              "[a](docs/gone.md) [b](openspec/specs/gone/spec.md) [c](docs/ok.md#nope)\n",
				"docs/ok.md":             "# OK\n",
				".agents/docs/README.md": "[spec](../../openspec/missing.md)\n",
			},
			want: []string{
				"error .agents/docs/README.md link-missing",
				"error AGENTS.md link-missing",
				"error AGENTS.md link-missing",
				"warning AGENTS.md anchor-missing",
			},
		},
		{
			name:  "path leak",
			files: map[string]string{"AGENTS.md": "Clone into /home/alice/src.\n"},
			want:  []string{"error AGENTS.md path-leak"},
		},
		{
			name: "harness copy and divergence",
			files: map[string]string{
				"AGENTS.md":         "# Repo\n\nRun make test.\n",
				"CLAUDE.md":         "# Repo\n\nRun make test.\n",
				"GEMINI.md":         "# Gemini\n\nRun npm test instead.\n",
				"svc/AGENTS.md":     "# Svc\n",
				"svc/CLAUDE.md":     "Follow AGENTS.md.\n" + lines(20),
				"other/CLAUDE.md":   "# A Claude-only directory is not divergence.\n",
				"thin/AGENTS.md":    "# Thin\n",
				"thin/.cursorrules": "Follow AGENTS.md in this directory.\n",
			},
			symlinks: map[string]string{"linked/CLAUDE.md": "AGENTS.md"},
			want: []string{
				"warning CLAUDE.md harness-copy",
				"warning GEMINI.md harness-diverges",
				"warning svc/CLAUDE.md harness-diverges",
			},
		},
		{
			name: "docs index health",
			files: map[string]string{
				"AGENTS.md":                    "# Repo\n",
				"docs/README.md":               "- [guide](guide.md)\n- [gone](gone.md)\n",
				"docs/guide.md":                "Details: [deep](deep/part.md).\n",
				"docs/deep/part.md":            "# Part\n",
				"docs/orphan.md":               "# Orphan\n",
				".agents/docs/README.md":       "- [one](one.md)\n",
				".agents/docs/one.md":          "# One\n",
				".agents/docs/gotchas/lost.md": "# Lost\n",
			},
			want: []string{
				"warning .agents/docs/README.md index-unlisted",
				"warning docs/README.md index-link-missing",
				"warning docs/README.md index-unlisted",
			},
		},
		{
			name: "doc duplication",
			files: map[string]string{
				"AGENTS.md":         "# Repo\n\nSee [release](docs/release.md).\n\n" + prose + "\n",
				"pkg/AGENTS.md":     "# Pkg\n\nSee [release](../docs/release.md); it rebuilds artifacts.\n",
				"docs/release.md":   "# Release\n\n" + prose + "\n\nMore detail follows here.\n",
				"docs/unrelated.md": "# Other\n\n" + prose + "\n",
			},
			want: []string{"warning AGENTS.md doc-duplicated"},
		},
		{
			name:    "overlay suppresses a warning rule and adds a regex rule",
			files:   map[string]string{"AGENTS.md": lines(90) + "TODO: tidy\n"},
			overlay: "schema_version = 1\n[[overrides]]\nid = \"entrypoint-target-size\"\naction = \"suppress\"\nreason = \"legacy\"\n[[rules]]\nid = \"no-todo\"\ncategory = \"context\"\nmode = \"machine\"\nseverity = \"error\"\nsummary = \"No TODOs.\"\ncheck = \"regex-forbid\"\nparams = { pattern = \"TODO\" }\n",
			want:    []string{"error AGENTS.md no-todo"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.files)
			for link, target := range tc.symlinks {
				p := filepath.Join(dir, filepath.FromSlash(link))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				write(t, dir, map[string]string{filepath.ToSlash(filepath.Join(filepath.Dir(link), "AGENTS.md")): "# Linked\n"})
				if err := os.Symlink(target, p); err != nil {
					t.Skip("symlinks unsupported:", err)
				}
			}
			opts := Options{}
			if tc.overlay != "" {
				p := filepath.Join(t.TempDir(), "overlay.toml")
				if err := os.WriteFile(p, []byte(tc.overlay), 0o644); err != nil {
					t.Fatal(err)
				}
				opts.StandardsPath = p
			}
			r := audit(t, dir, opts)
			if g := got(r); !slices.Equal(g, tc.want) {
				t.Errorf("findings =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan context` lifecycle subcommand family
func TestAuditBudgetRollupExcludesHiddenSkills(t *testing.T) {
	agents := "# Repo\n\nRun make test. Testing policy: [docs](docs/testing.md).\n"
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"AGENTS.md":                      agents,
		"docs/testing.md":                "# Testing\n",
		"CLAUDE.md":                      "AGENTS.md\n",
		".agents/skills/build/SKILL.md":  skill("build", "Build the project.", false),
		".agents/skills/secret/SKILL.md": skill("secret", "A hidden helper with a long description.", true),
		".claude/skills/build/SKILL.md":  skill("build", "Duplicate wrapper counted once.", false),
		".claude/skills/lint/SKILL.md":   skill("lint", "Lint it.", false),
		".claude/skills/broken/SKILL.md": "no frontmatter\n",
		".agents/agents/reviewer.md":     "---\nname: reviewer\ndescription: Reviews code.\nmodel: x\n---\nBody\n",
		".agents/agents/notes.txt":       "ignored\n",
		".claude/agents/planner.md":      "---\nname: planner\ndescription: Plans work.\n---\nBody\n",
	})
	std, err := contextstd.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	r := audit(t, dir, Options{})
	b := r.BudgetRollup
	if b == nil {
		t.Fatal("repository audit has no budget roll-up")
	}
	wantSkills := len("Build the project.") + len("Lint it.")
	wantPersonas := len("Reviews code.") + len("Plans work.")
	if b.Entrypoints != len(agents) || b.Skills != wantSkills || b.Personas != wantPersonas {
		t.Errorf("roll-up = entrypoints %d skills %d personas %d; want %d %d %d", b.Entrypoints, b.Skills, b.Personas, len(agents), wantSkills, wantPersonas)
	}
	if b.Total != b.Entrypoints+b.Skills+b.Personas || b.Limit != std.Limits.MaxAlwaysLoadedBytes {
		t.Errorf("total/limit = %d/%d", b.Total, b.Limit)
	}
	if !slices.Equal(b.HiddenSkills, []string{"secret"}) {
		t.Errorf("hidden skills = %v", b.HiddenSkills)
	}
	for _, it := range b.Items {
		if it.Name == "secret" {
			t.Errorf("hidden skill counted: %+v", it)
		}
	}
	if len(r.Findings) != 0 {
		t.Errorf("findings = %v", got(r))
	}

	var out struct {
		Schema string `json:"schema"`
		Rollup struct {
			Entrypoints, Skills, Personas, Total int
			Hidden                               []string `json:"hidden_skills"`
		} `json:"budget_rollup"`
	}
	data, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Schema != Schema || out.Rollup.Total != b.Total || out.Rollup.Skills != wantSkills || !slices.Equal(out.Rollup.Hidden, []string{"secret"}) {
		t.Errorf("JSON roll-up = %+v", out)
	}
	if strings.Contains(string(data), dir) {
		t.Error("JSON leaks the absolute repository path")
	}
}

func TestAuditAlwaysLoadedBudgetWarns(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"AGENTS.md":                  "# Repo\n",
		".agents/skills/a/SKILL.md":  skill("a", strings.Repeat("advertised ", 10), false),
		".agents/skills/b/SKILL.md":  skill("b", strings.Repeat("hidden ", 100), true),
		".agents/agents/reviewer.md": "---\nname: reviewer\ndescription: Reviews code.\n---\n",
	})
	// The hidden skill alone would exceed the limit; the advertised surfaces
	// stay under 200 bytes, then over 50.
	tight := func(limit string) Options {
		p := filepath.Join(t.TempDir(), "overlay.toml")
		if err := os.WriteFile(p, []byte("schema_version = 1\n[limits]\nmax_always_loaded_bytes = "+limit+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return Options{StandardsPath: p}
	}
	if r := audit(t, dir, tight("200")); len(r.Findings) != 0 {
		t.Errorf("under budget: findings = %v", got(r))
	}
	r := audit(t, dir, tight("50"))
	if g := got(r); !slices.Equal(g, []string{"warning AGENTS.md always-loaded-over-budget"}) {
		t.Errorf("over budget: findings = %v", g)
	}
	if r.HasErrors() {
		t.Error("an over-budget roll-up is advisory, not an error")
	}
}

func TestAuditSingleFileSkipsRepositoryRollups(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		".git/HEAD":                       "ref: refs/heads/main\n",
		"AGENTS.md":                       "# Repo\n",
		"CLAUDE.md":                       "# Diverging copy\n\nWith its own rules.\n",
		".agents/skills/a/SKILL.md":       skill("a", strings.Repeat("x", 200), false),
		".agents/docs/gotchas/foo.md":     "[gone](../../../docs/gone.md)\n" + lines(260),
		".agents/instruction-budget.toml": "[files]\n\"AGENTS.md\" = 1\n\".agents/docs/gotchas/foo.md\" = 10\n",
	})
	p := filepath.Join(dir, ".agents", "docs", "gotchas", "foo.md")
	r := audit(t, p, Options{StandardsPath: writeOverlay(t, "schema_version = 1\n[limits]\nmax_always_loaded_bytes = 1\n")})
	if r.BudgetRollup != nil {
		t.Error("a single-file audit has no budget roll-up")
	}
	want := []string{
		"error .agents/docs/gotchas/foo.md instruction-budget-exceeded",
		"error .agents/docs/gotchas/foo.md link-missing",
		"warning .agents/docs/gotchas/foo.md agent-doc-too-long",
	}
	if g := got(r); !slices.Equal(g, want) {
		t.Errorf("findings =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
}

func writeOverlay(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "overlay.toml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan context` lifecycle subcommand family
func TestAuditRefusesRelaxingOverlay(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"AGENTS.md": "# Repo\n"})
	_, err := Audit(dir, Options{StandardsPath: writeOverlay(t, "schema_version = 1\n[[overrides]]\nid = \"links-valid\"\naction = \"suppress\"\nreason = \"no\"\n")})
	if !errors.Is(err, contextstd.ErrInvalid) {
		t.Fatalf("err = %v; want ErrInvalid", err)
	}
}

func TestAuditRubricListsActiveCriteria(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"AGENTS.md": "# Repo\n"})
	std, err := contextstd.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	r := audit(t, dir, Options{Standards: std, Rubric: true})
	if len(r.Rubrics) != len(std.Rubrics()) || len(r.Rubrics) == 0 {
		t.Fatalf("rubrics = %d, want %d", len(r.Rubrics), len(std.Rubrics()))
	}
	for _, c := range r.Rubrics {
		if len(c.Sources) == 0 || c.Sources[0].Ref == "" {
			t.Errorf("criterion %s has unresolved citations", c.ID)
		}
	}
}
