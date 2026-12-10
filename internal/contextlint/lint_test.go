package contextlint

import (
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

func files(r Report) []string {
	out := []string{}
	for _, f := range r.Files {
		out = append(out, f.Kind+" "+f.Path)
	}
	return out
}

func mustLint(t *testing.T, target string) Report {
	t.Helper()
	r, err := Lint(target)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLintDiscoversContextFilesPerMode(t *testing.T) {
	cases := []struct {
		name      string
		files     map[string]string
		wantScope string
		want      []string
	}{
		{
			name: "standalone",
			files: map[string]string{
				"AGENTS.md":                       "# Repo\n",
				"CLAUDE.md":                       "See AGENTS.md.\n",
				"GEMINI.md":                       "See AGENTS.md.\n",
				".cursorrules":                    "See AGENTS.md.\n",
				"svc/api/AGENTS.md":               "# API\n",
				"node_modules/x/AGENTS.md":        "# ignored\n",
				".worktrees/feature/AGENTS.md":    "# ignored\n",
				"vendor/lib/CLAUDE.md":            "# ignored\n",
				"docs/guide.md":                   "# not a context file\n",
				"svc/api/notes/agents-history.md": "# not a context file\n",
			},
			wantScope: contextstd.ScopeStandalone,
			want: []string{
				"harness .cursorrules", "entrypoint AGENTS.md", "harness CLAUDE.md", "harness GEMINI.md",
				"entrypoint svc/api/AGENTS.md",
			},
		},
		{
			name: "owned",
			files: map[string]string{
				"AGENTS.md":                       "# Repo\n",
				".agents/docs/README.md":          "- [Gotcha](./gotchas/one.md)\n",
				".agents/docs/gotchas/one.md":     "# One\n",
				".agents/docs/gotchas/script.txt": "not markdown\n",
			},
			wantScope: contextstd.ScopeOwned,
			want: []string{
				"agent-doc .agents/docs/README.md", "agent-doc .agents/docs/gotchas/one.md", "entrypoint AGENTS.md",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.files)
			r := mustLint(t, dir)
			if r.Kind != ReportRepository || r.Scope != tc.wantScope {
				t.Errorf("kind/scope = %s/%s, want %s/%s", r.Kind, r.Scope, ReportRepository, tc.wantScope)
			}
			if g := files(r); !slices.Equal(g, tc.want) {
				t.Errorf("files =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(tc.want, "\n"))
			}
			if len(r.Findings) != 0 {
				t.Errorf("want no findings, got %v", got(r))
			}
		})
	}
}

func TestLintRefusesDirectoryWithoutContextFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"README.md": "# Hi\n"})
	if _, err := Lint(dir); err == nil {
		t.Fatal("want an error for a directory without context files")
	}
}

func TestLintFindings(t *testing.T) {
	long := strings.Repeat("line\n", contextstd.HardMaxEntrypointLines+1)
	wide := strings.Repeat("x", contextstd.HardMaxEntrypointBytes+1) + "\n"
	cases := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name: "links into docs and openspec resolve",
			files: map[string]string{
				"AGENTS.md":                    "See [testing](docs/testing.md) and [spec](openspec/specs/x/spec.md#scope).\n",
				"docs/testing.md":              "# Testing\n",
				"openspec/specs/x/spec.md":     "# Spec\n\n## Scope\n",
				".agents/docs/README.md":       "Policy: [testing](../../docs/testing.md).\n",
				".agents/docs/gotchas/deep.md": "Spec: [x](../../../openspec/specs/x/spec.md).\n",
			},
			want: []string{},
		},
		{
			name: "broken links into docs and openspec",
			files: map[string]string{
				"AGENTS.md":                    "See [testing](docs/missing.md) and [spec](openspec/specs/gone/spec.md).\n",
				".agents/docs/gotchas/deep.md": "Spec: [x](../../../openspec/nope.md) and [abs](/etc/passwd).\n",
			},
			want: []string{
				"error .agents/docs/gotchas/deep.md link-absolute",
				"error .agents/docs/gotchas/deep.md link-missing",
				"error AGENTS.md link-missing",
				"error AGENTS.md link-missing",
			},
		},
		{
			name:  "entrypoint over the hard line limit",
			files: map[string]string{"AGENTS.md": long, "nested/CLAUDE.md": long, ".agents/docs/long.md": long},
			want:  []string{"error AGENTS.md entrypoint-too-long", "error nested/CLAUDE.md entrypoint-too-long"},
		},
		{
			name:  "entrypoint over the hard byte limit",
			files: map[string]string{"GEMINI.md": wide},
			want:  []string{"error GEMINI.md entrypoint-too-large"},
		},
		{
			name: "machine-local path leak",
			files: map[string]string{
				"AGENTS.md":    "Run from /home/alice/src/repo.\n",
				".cursorrules": "Config lives in /Users/bob/.config/x.\n",
			},
			want: []string{"error .cursorrules path-leak", "error AGENTS.md path-leak"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, tc.files)
			r := mustLint(t, dir)
			if g := got(r); !slices.Equal(g, tc.want) {
				t.Errorf("findings =\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(tc.want, "\n"))
			}
			if r.HasErrors() != (len(tc.want) > 0) {
				t.Errorf("HasErrors = %v", r.HasErrors())
			}
		})
	}
}

func TestLintSingleFileResolvesLinksFromRepositoryRoot(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{
		".git/HEAD":                   "ref: refs/heads/main\n",
		"AGENTS.md":                   "[broken](docs/missing.md)\n",
		"docs/testing.md":             "# Testing\n",
		".agents/docs/gotchas/foo.md": "[ok](../../../docs/testing.md) [bad](../../../openspec/missing.md)\n",
	})
	r := mustLint(t, filepath.Join(dir, ".agents", "docs", "gotchas", "foo.md"))
	if r.Kind != ReportFile || r.Scope != contextstd.ScopeOwned {
		t.Errorf("kind/scope = %s/%s", r.Kind, r.Scope)
	}
	if g := files(r); !slices.Equal(g, []string{"agent-doc .agents/docs/gotchas/foo.md"}) {
		t.Errorf("files = %v; want only the target", g)
	}
	if g := got(r); !slices.Equal(g, []string{"error .agents/docs/gotchas/foo.md link-missing"}) {
		t.Errorf("findings = %v; the root AGENTS.md must not be linted", g)
	}
}

func TestLintRefusesSymlinkOutsideRepository(t *testing.T) {
	outside := t.TempDir()
	write(t, outside, map[string]string{"secret.md": "# secret\n"})
	dir := t.TempDir()
	write(t, dir, map[string]string{"AGENTS.md": "# Repo\n"})
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(dir, "CLAUDE.md")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	r := mustLint(t, dir)
	if g := got(r); !slices.Equal(g, []string{"error CLAUDE.md unreadable"}) {
		t.Errorf("findings = %v", g)
	}
}
