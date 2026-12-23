// This guard is an external test package: it reads the module's source and
// never needs supervisorforge's own symbols.
package supervisorforge_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// patModuleRoot is the module root, relative to this package.
const patModuleRoot = "../.."

// forbiddenPATField is the GitHub GraphQL field a fine-grained PAT cannot
// read: it needs checks:read, which GitHub does not grant to fine-grained
// tokens, so any query naming it fails for every operator on one. CI state
// is read from `gh run list --commit` and commit statuses instead. Lowercase,
// because the scan folds case.
const forbiddenPATField = "statuscheckrollup"

// TestNoStatusCheckRollupInModuleGoCode fails when any non-test .go file in
// the module names statusCheckRollup in code: a string literal (a gh --json
// field list, a query, a struct tag) or an identifier. Comments explaining
// why the field is avoided are not code and are ignored, as are tests (which
// assert its absence) and Markdown prose.
//
// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestNoStatusCheckRollupInModuleGoCode(t *testing.T) {
	violations, scanned, err := scanForStatusCheckRollup(os.DirFS(patModuleRoot))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Errorf("%s: statusCheckRollup needs checks:read, which fine-grained PATs lack; read CI from `gh run list --commit` and commit statuses", v)
	}
	// Anti-vacuity: the scan must have reached both forges' CI readers and
	// the module at large, not an empty or misrooted tree.
	for _, anchor := range []string{"internal/supervisorforge/github.go", "internal/github/github.go"} {
		if !slices.Contains(scanned, anchor) {
			t.Errorf("the scan did not read %s; is patModuleRoot still the module root?", anchor)
		}
	}
	if len(scanned) < 200 {
		t.Errorf("the scan read only %d Go files; want the whole module", len(scanned))
	}
}

// TestStatusCheckRollupScanTripsOnCodeAndSparesComments is the guard's
// anti-vacuity on a synthetic module: each code shape is reported with its
// file and line, and comments, tests, testdata and prose are not.
func TestStatusCheckRollupScanTripsOnCodeAndSparesComments(t *testing.T) {
	clean := "package forge\n\n// We never request statusCheckRollup: it needs checks:read.\n/* statusCheckRollup */\nfunc Fields() []string { return []string{\"number\", \"headRefOid\"} }\n"
	for _, tc := range []struct{ name, src, want string }{
		{"gh --json field list", "package forge\n\nfunc Fields() string {\n\treturn \"number,statusCheckRollup\"\n}\n", "forge/gh.go:4"},
		{"raw string query", "package forge\n\nconst q = `query { pr { statusCheckRollup { state } } }`\n", "forge/gh.go:3"},
		{"struct tag", "package forge\n\ntype PR struct {\n\tChecks []string `json:\"statusCheckRollup\"`\n}\n", "forge/gh.go:4"},
		{"identifier", "package forge\n\ntype PR struct {\n\tStatusCheckRollup []string\n}\n", "forge/gh.go:4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"forge/gh.go":         {Data: []byte(tc.src)},
				"forge/clean.go":      {Data: []byte(clean)},
				"forge/gh_test.go":    {Data: []byte("package forge\n\nvar banned = \"statusCheckRollup\"\n")},
				"forge/testdata/x.go": {Data: []byte("package x\n\nvar s = \"statusCheckRollup\"\n")},
				"docs/forge.md":       {Data: []byte("Never use `statusCheckRollup`.\n")},
			}
			violations, scanned, err := scanForStatusCheckRollup(fsys)
			if err != nil {
				t.Fatal(err)
			}
			if len(violations) != 1 || !strings.HasPrefix(violations[0], tc.want) {
				t.Fatalf("violations %q; want exactly one at %s", violations, tc.want)
			}
			if !slices.Equal(scanned, []string{"forge/clean.go", "forge/gh.go"}) {
				t.Errorf("scanned %q; want only the two non-test files outside testdata", scanned)
			}
		})
	}
}

// scanForStatusCheckRollup parses every non-test .go file in fsys without
// comments (mode 0) and reports each string literal or identifier naming
// the forbidden field, case-folded. It skips the directories the go tool
// ignores (testdata, and names starting with "." or "_") and node_modules.
func scanForStatusCheckRollup(fsys fs.FS) (violations, scanned []string, err error) {
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != "." && (name == "testdata" || name == "node_modules" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			return err
		}
		scanned = append(scanned, p)
		ast.Inspect(f, func(n ast.Node) bool {
			text := ""
			switch v := n.(type) {
			case *ast.BasicLit:
				if v.Kind != token.STRING {
					return true
				}
				text = v.Value
				if s, err := strconv.Unquote(v.Value); err == nil {
					text = s
				}
			case *ast.Ident:
				text = v.Name
			default:
				return true
			}
			if strings.Contains(strings.ToLower(text), forbiddenPATField) {
				violations = append(violations, fmt.Sprintf("%s:%d", p, fset.Position(n.Pos()).Line))
			}
			return true
		})
		return nil
	})
	return violations, scanned, err
}
