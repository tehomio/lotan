package skilllint

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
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

func rules(r Report) []string {
	var out []string
	for _, f := range r.Findings {
		out = append(out, string(f.Severity)+" "+f.Path+" "+f.Rule)
	}
	sort.Strings(out)
	return out
}

const validSkill = "---\nname: demo\ndescription: Does X.\n---\n\n# Demo\n\nSee [the guide](references/guide.md#usage).\n"

func validPackage(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	write(t, dir, map[string]string{
		"SKILL.md":            validSkill,
		"references/guide.md": "# Guide\n\n## Usage\n\nRun it.\n",
	})
	return dir
}

func TestValidStandalonePackageIsCleanWithExactCost(t *testing.T) {
	dir := validPackage(t)
	for _, target := range []string{dir, filepath.Join(dir, "SKILL.md")} {
		r, err := Lint(target)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Findings) != 0 || r.HasErrors() {
			t.Fatalf("Lint(%s) findings = %v", target, rules(r))
		}
		want := Cost{Name: "demo", Chars: 7, Bytes: 7, Tokens: 2}
		if len(r.Costs) != 1 || r.Costs[0] != want {
			t.Fatalf("costs = %+v, want [%+v]", r.Costs, want)
		}
		if !strings.Contains(r.Text(), "0 errors, 0 warnings") {
			t.Errorf("text summary:\n%s", r.Text())
		}
	}
}

func TestStandaloneFindings(t *testing.T) {
	long := "---\nname: demo\ndescription: d\n---\n" + strings.Repeat("line\n", 500)
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"missing resource", map[string]string{"SKILL.md": validSkill + "[x](references/nope.md)\n"},
			[]string{"error SKILL.md link-missing"}},
		{"escaping link", map[string]string{"SKILL.md": validSkill + "[x](../other/SKILL.md)\n"},
			[]string{"error SKILL.md link-escape"}},
		{"unreachable resource", map[string]string{"references/orphan.md": "# Orphan\n"},
			[]string{"warning references/orphan.md resource-unreachable"}},
		{"resource only two hops away", map[string]string{
			"references/guide.md": "# Guide\n\n## Usage\n\n[deep](deep.md)\n", "references/deep.md": "# Deep\n"},
			[]string{"warning references/deep.md resource-deep"}},
		{"leaked home path", map[string]string{"SKILL.md": validSkill + "Edit /home/alice/notes.txt first.\n"},
			[]string{"error SKILL.md path-leak"}},
		{"placeholder path is no leak", map[string]string{"SKILL.md": validSkill + "Use `/home/<user>/x` and https://example.com/a.\n"},
			nil},
		{"links in code add nothing", map[string]string{"SKILL.md": validSkill + "```\n[x](missing.md)\n```\n"},
			nil},
		{"name mismatch", map[string]string{"SKILL.md": strings.Replace(validSkill, "name: demo", "name: other", 1)},
			[]string{"error SKILL.md name-mismatch"}},
		{"no frontmatter", map[string]string{"SKILL.md": "# Demo\n\n[g](references/guide.md#usage)\n"},
			[]string{"error SKILL.md frontmatter-missing"}},
		{"invalid frontmatter", map[string]string{"SKILL.md": "---\nname: demo\n---\n[g](references/guide.md)\n"},
			[]string{"error SKILL.md frontmatter-invalid"}},
		{"description over the limit", map[string]string{"SKILL.md": strings.Replace(validSkill, "Does X.", strings.Repeat("é", 1025), 1)},
			[]string{"error SKILL.md description-too-long"}},
		{"500-line body", map[string]string{"SKILL.md": long + "[g](references/guide.md#usage)\n"},
			[]string{"error SKILL.md body-too-long"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := validPackage(t)
			write(t, dir, tc.files)
			r, err := Lint(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := rules(r); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("findings = %q, want %q", got, tc.want)
			}
			wantErr := false
			for _, w := range tc.want {
				wantErr = wantErr || strings.HasPrefix(w, "error")
			}
			if r.HasErrors() != wantErr {
				t.Errorf("HasErrors = %v, want %v", r.HasErrors(), wantErr)
			}
		})
	}
}

func TestSymlinkOutOfThePackageIsNeverRead(t *testing.T) {
	dir := validPackage(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.md")
	write(t, filepath.Dir(dir), map[string]string{"secret.md": "/home/alice/secret\n"})
	if err := os.Symlink(outside, filepath.Join(dir, "references", "secret.md")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, map[string]string{"SKILL.md": validSkill + "[s](references/secret.md#x)\n"})
	r, err := Lint(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"error SKILL.md link-escape"}
	if got := rules(r); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings = %q, want %q", got, want)
	}
}

const wrapperFor = "---\nname: %s\ndescription: Adapter.\n---\n\nRead `.lotan/skills/%s.md` now.\n"

func ownedRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, root, map[string]string{
		"cmd/lotan/main.go":                    "module x\n",
		".lotan/workflows/flow.md":             "# Flow\n\nSee [docs](../../docs/a.md).\n",
		".agents/skills/flow/SKILL.md":         "---\nname: flow\ndescription: Flow.\n---\n\nRead `.lotan/workflows/flow.md`.\n",
		".lotan/skills/alpha.md":               "# Alpha\n\n[gone](./alpha/references/gone.md)\n",
		".agents/skills/alpha/SKILL.md":        strings.ReplaceAll(wrapperFor, "%s", "alpha"),
		".lotan/skills/beta.md":                "# Beta\n\n[ref](beta/references/one.md)\n",
		".lotan/skills/beta/references/one.md": "# One\n",
		".lotan/skills/beta/references/two.md": "# Two\n",
		".lotan/skills/openspec-x.md":          "# vendored, not owned\n[bad](nope.md)\n",
		"docs/a.md":                            "# A\n",
	})
	return root
}

func TestOwnedCorpusReportsEveryPair(t *testing.T) {
	root := ownedRoot(t)
	r, err := Lint(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"error .agents/skills/beta/SKILL.md wrapper-missing",
		"error .lotan/skills/alpha.md link-missing",
		"warning .lotan/skills/beta/references/two.md resource-unreachable",
	}
	if got := rules(r); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings = %q, want %q", got, want)
	}
	if len(r.Costs) != 2 {
		t.Errorf("costs = %+v, want alpha and flow", r.Costs)
	}
}

func TestOwnedSinglePairTargets(t *testing.T) {
	root := ownedRoot(t)
	for _, tc := range []struct{ target, want string }{
		{".agents/skills/alpha/SKILL.md", "error .lotan/skills/alpha.md link-missing"},
		{".lotan/skills/beta.md", "error .agents/skills/beta/SKILL.md wrapper-missing\nwarning .lotan/skills/beta/references/two.md resource-unreachable"},
		{".lotan/workflows/flow.md", ""},
	} {
		r, err := Lint(filepath.Join(root, filepath.FromSlash(tc.target)))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(rules(r), "\n"); got != tc.want || r.Kind != "owned pair" {
			t.Errorf("Lint(%s) = %s %q, want owned pair %q", tc.target, r.Kind, got, tc.want)
		}
	}
}

func TestUnresolvableTargetIsAnError(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"notes.md": "# x\n"})
	for _, target := range []string{filepath.Join(dir, "missing"), dir, filepath.Join(dir, "notes.md")} {
		if _, err := Lint(target); err == nil {
			t.Errorf("Lint(%s) succeeded", target)
		}
	}
}

// A rendered wrapper (the user render below the user core root, or a
// repository render below its repository home) or a user-scope Gemini plugin
// wrapper pairs with the canonical source its absolute pointer names; a
// rendered wrapper without one is standalone.
func TestRenderedWrapperResolvesTheOwnedPair(t *testing.T) {
	lotan := t.TempDir()
	core := filepath.Join(lotan, "user-assets")
	wrapper := "---\nname: alpha\ndescription: Alpha.\n---\n\nRead [`" + core + "/.lotan/skills/alpha.md`](" + core + "/.lotan/skills/alpha.md).\n"
	write(t, lotan, map[string]string{
		"user-assets/.lotan/skills/alpha.md":                  "# Alpha\n\n[ref](alpha/references/one.md)\n",
		"user-assets/.lotan/skills/alpha/references/one.md":   "# One\n",
		"user-assets/rendered/.agents/skills/alpha/SKILL.md":  wrapper,
		"repos/abc/rendered/.agents/skills/alpha/SKILL.md":    wrapper,
		".gemini/config/plugins/lotan/skills/alpha/SKILL.md":  wrapper,
		"user-assets/rendered/.agents/skills/orphan/SKILL.md": "---\nname: orphan\ndescription: Orphan.\n---\n\nNo source.\n",
	})
	for _, target := range []string{
		"user-assets/rendered/.agents/skills/alpha/SKILL.md",
		"repos/abc/rendered/.agents/skills/alpha/SKILL.md",
		".gemini/config/plugins/lotan/skills/alpha/SKILL.md",
		"user-assets/.lotan/skills/alpha.md",
	} {
		r, err := Lint(filepath.Join(lotan, filepath.FromSlash(target)))
		if err != nil {
			t.Fatal(err)
		}
		if r.Kind != "owned pair" || len(r.Findings) != 0 || len(r.Costs) != 1 {
			t.Errorf("Lint(%s) = %s %q costs %+v, want a clean owned pair", target, r.Kind, rules(r), r.Costs)
		}
	}
	r, err := Lint(filepath.Join(lotan, "user-assets/rendered/.agents/skills/orphan/SKILL.md"))
	if err != nil || r.Kind != "standalone" {
		t.Errorf("a rendered wrapper without a source: %s, %v; want a standalone lint", r.Kind, err)
	}
}

func TestReportJSONIsDeterministicAndCarriesCosts(t *testing.T) {
	dir := validPackage(t)
	write(t, dir, map[string]string{"SKILL.md": validSkill + "[x](references/nope.md)\n", "references/orphan.md": "# O\n"})
	r, err := Lint(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := r.JSON()
	if string(a) != string(b) || strings.Contains(string(a), dir) {
		t.Fatalf("JSON is not deterministic or leaks the absolute root:\n%s", a)
	}
	var got struct {
		Schema   string
		Kind     string
		Errors   int
		Warnings int
		Findings []struct{ Severity, Path, Rule string }
		Costs    []struct {
			Name      string
			Chars     int
			EstTokens int `json:"est_tokens"`
		}
	}
	if err := json.Unmarshal(a, &got); err != nil {
		t.Fatal(err)
	}
	if got.Schema != "lotan.skill.lint/v1" || got.Kind != "standalone" || got.Errors != 1 || got.Warnings != 1 ||
		len(got.Findings) != 2 || got.Findings[0].Rule != "link-missing" || got.Findings[1].Rule != "resource-unreachable" ||
		len(got.Costs) != 1 || got.Costs[0].Name != "demo" || got.Costs[0].EstTokens != 2 {
		t.Fatalf("JSON = %+v", got)
	}
	clean, _ := Report{Kind: "standalone"}.JSON()
	if !strings.Contains(string(clean), `"findings": []`) {
		t.Errorf("an empty report must render findings as []:\n%s", clean)
	}
}

func TestWrapperDisableModelInvocationMustMatchTheSource(t *testing.T) {
	const hidden = "---\nname: %s\ndescription: Hidden helper.\ndisable-model-invocation: true\n---\n\n# H\n"
	const wrapper = "---\nname: %s\ndescription: Hidden helper.\n%s---\n\nRead `.lotan/skills/%s.md`.\n"
	root := t.TempDir()
	write(t, root, map[string]string{
		"cmd/lotan/main.go":             "module x\n",
		".lotan/workflows/keep.txt":     "x\n",
		".lotan/skills/same.md":         strings.Replace(hidden, "%s", "same", 1),
		".agents/skills/same/SKILL.md":  fmt.Sprintf(wrapper, "same", "disable-model-invocation: true\n", "same"),
		".lotan/skills/drift.md":        strings.Replace(hidden, "%s", "drift", 1),
		".agents/skills/drift/SKILL.md": fmt.Sprintf(wrapper, "drift", "", "drift"),
		".lotan/skills/plain.md":        "# Plain\n",
		".agents/skills/plain/SKILL.md": fmt.Sprintf(wrapper, "plain", "", "plain"),
		".lotan/skills/loud.md":         "# Loud\n",
		".agents/skills/loud/SKILL.md":  fmt.Sprintf(wrapper, "loud", "disable-model-invocation: true\n", "loud"),
	})
	r, err := Lint(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"error .agents/skills/drift/SKILL.md wrapper-disable-model-invocation-mismatch",
		"error .agents/skills/loud/SKILL.md wrapper-disable-model-invocation-mismatch",
	}
	if got := rules(r); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings = %q, want %q", got, want)
	}
}

func TestOwnedSourceFrontmatterIsNotBodyAndOffsetsLineNumbers(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{
		"cmd/lotan/main.go":             "module x\n",
		".lotan/workflows/keep.txt":     "x\n",
		".lotan/skills/fm.md":           "---\nname: fm\ndescription: Has frontmatter.\n---\n\n# Fm\n\n[gone](nope.md)\n",
		".agents/skills/fm/SKILL.md":    fmt.Sprintf(wrapperFor, "fm", "fm"),
		".lotan/skills/badfm.md":        "---\nname: [\n---\n",
		".agents/skills/badfm/SKILL.md": fmt.Sprintf(wrapperFor, "badfm", "badfm"),
	})
	r, err := Lint(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"error .lotan/skills/badfm.md frontmatter-invalid", "error .lotan/skills/fm.md link-missing"}
	if got := rules(r); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings = %q, want %q", got, want)
	}
	for _, f := range r.Findings {
		if f.Rule == "link-missing" && f.Line != 8 {
			t.Errorf("link-missing at line %d, want 8 (the file line, frontmatter included)", f.Line)
		}
	}
	for _, s := range r.Skills {
		if s.Name == "fm" && (strings.Contains(string(s.Body), "description:") || s.BodyOffset != 4 || s.Package != ".lotan/skills/fm") {
			t.Errorf("skill = %+v", s)
		}
	}
}

func TestResourceReachabilityCoversScriptsAndAssetsButNotEvals(t *testing.T) {
	dir := validPackage(t)
	write(t, dir, map[string]string{
		"SKILL.md":            validSkill + "[run](scripts/run.sh)\n",
		"scripts/run.sh":      "echo hi\n",
		"scripts/extra.sh":    "echo extra\n",
		"assets/logo.txt":     "logo\n",
		"evals/evals.json":    "{}\n",
		"evals/fixtures/a.md": "# not a resource\n",
	})
	r, err := Lint(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"warning assets/logo.txt resource-unreachable",
		"warning scripts/extra.sh resource-unreachable",
	}
	if got := rules(r); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings = %q, want %q", got, want)
	}
}
