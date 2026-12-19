// This guard is an external test package so its helpers stay out of package
// cli's crowded test namespace; it reads source, never package cli's symbols.
package cli_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// seamModuleRoot is the module root, relative to this package.
const seamModuleRoot = "../.."

// seamSweepExemptions are the conductor.Seams fields deliberately left
// unbound in production, each with why its zero value is the production
// value. An entry that gains a binding, or names no field, is stale and
// fails the guard.
var seamSweepExemptions = map[string]string{
	"CgroupRoot": `the zero value is the production root: its readers apply "/" at the call site, and only tests inject another tree`,
	"Now":        "nil is time.Now, the production clock; only tests inject one",
}

// seamEntrypoints are the conductor functions internal/cli must reach only
// through a package-level seam variable that some non-test code calls, so a
// test can stand in for them and production cannot bypass the seams.
var seamEntrypoints = []string{"Run", "RotateOnce"}

// seamSweepLayout names where the sweep looks, so the anti-vacuity tests can
// point it at a synthetic module.
type seamSweepLayout struct {
	conductorDir, cliDir, conductorImport string
}

var realSeamLayout = seamSweepLayout{
	conductorDir:    "internal/conductor",
	cliDir:          "internal/cli",
	conductorImport: "github.com/tehomio/lotan/internal/conductor",
}

// seamSweep is what one sweep found.
type seamSweep struct {
	fields   []string        // every exported conductor.Seams field
	bound    map[string]bool // fields with a non-test binding in internal/cli
	problems []string
}

// TestSeamSweepBindsEveryConductorSeam fails when a conductor.Seams field
// has no non-test binding anywhere in internal/cli (fleet.go, conduct.go,
// usage_wiring.go, hub_*.go, ...), when an exemption is stale, when
// conductor.Run or conductor.RotateOnce is called other than through its
// package-level seam variable (or that variable has no caller), or when
// conductor.SchedulerFleet is never constructed. An unbound seam stays at
// its zero value, which the conductor reads as "off": every package-local
// test still passes while the binary silently drops the feature.
func TestSeamSweepBindsEveryConductorSeam(t *testing.T) {
	got, err := sweepSeams(os.DirFS(seamModuleRoot), realSeamLayout, seamSweepExemptions)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got.problems {
		t.Error(p)
	}
	// Anti-vacuity on the real tree: the sweep must have seen the struct and
	// the bindings the conductor cannot run without, through each binding
	// shape production uses (literal key in fleet.go, pointer assignment in
	// usage_wiring.go, local assignment in conduct.go).
	for _, f := range []string{"MakeScheduler", "Render", "Throttle", "AgyFallbackPath", "AgyCrossFamily", "CgroupRoot", "Now"} {
		if !slices.Contains(got.fields, f) {
			t.Errorf("the sweep did not find conductor.Seams.%s; is it reading the right struct?", f)
		}
	}
	for _, f := range []string{"MakeScheduler", "Throttle", "AgyFallbackPath", "AgyCrossFamily"} {
		if !got.bound[f] {
			t.Errorf("the sweep did not see the production binding of conductor.Seams.%s", f)
		}
	}
	if len(got.fields) < 20 {
		t.Errorf("the sweep found only %d conductor.Seams fields; want the whole struct", len(got.fields))
	}
}

// synthetic conductor and cli packages: every guarded binding shape, clean.
const (
	synthConductor = `package conductor

type Seams struct {
	Lit     func()
	Ptr     func()
	Local   func()
	Made    func()
	Aliased func()
	Exempt  string
	hidden  int
}

type SchedulerFleet struct{}

func Run(s Seams) error        { return nil }
func RotateOnce(s Seams) error { return nil }
`
	synthBuild = `package cli

import "example.com/m/internal/conductor"

func buildSeams() conductor.Seams {
	return conductor.Seams{Lit: func() {}}
}

var seamsFor = buildSeams

func applyPtr(seams *conductor.Seams) {
	seams.Ptr = func() {}
}

func fleet() any { return conductor.SchedulerFleet{} }
`
	synthConduct = `package cli

import "example.com/m/internal/conductor"

var (
	conductorRun        = conductor.Run
	conductorRotateOnce = conductor.RotateOnce
)

func conduct() error {
	var seams conductor.Seams
	seams.Local = func() {}
	made := buildSeams()
	made.Made = func() {}
	aliased := seamsFor()
	aliased.Aliased = func() {}
	applyPtr(&seams)
	if err := conductorRotateOnce(made); err != nil {
		return err
	}
	return conductorRun(aliased)
}
`
)

var synthLayout = seamSweepLayout{
	conductorDir: "internal/conductor", cliDir: "internal/cli", conductorImport: "example.com/m/internal/conductor",
}

func synthModule(edits map[string]string) fstest.MapFS {
	files := map[string]string{
		"internal/conductor/conductor.go": synthConductor,
		"internal/cli/build.go":           synthBuild,
		"internal/cli/conduct.go":         synthConduct,
	}
	maps.Copy(files, edits)
	m := fstest.MapFS{}
	for p, s := range files {
		if s != "" {
			m[p] = &fstest.MapFile{Data: []byte(s)}
		}
	}
	return m
}

var synthExemptions = map[string]string{"Exempt": "synthetic"}

// TestSeamSweepTripsOnEveryRemovedBinding is the guard's anti-vacuity: the
// unmutated synthetic module passes clean, and removing each binding shape
// (or moving it into a _test.go) is reported by name.
func TestSeamSweepTripsOnEveryRemovedBinding(t *testing.T) {
	clean, err := sweepSeams(synthModule(nil), synthLayout, synthExemptions)
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.problems) != 0 || len(clean.fields) != 6 {
		t.Fatalf("clean synthetic module: fields %v problems %v; want 6 fields and none", clean.fields, clean.problems)
	}
	for _, tc := range []struct {
		name  string
		edits map[string]string
		want  string
	}{
		{"composite literal key", map[string]string{"internal/cli/build.go": strings.Replace(synthBuild, "conductor.Seams{Lit: func() {}}", "conductor.Seams{}", 1)}, "conductor.Seams.Lit"},
		{"pointer parameter assignment", map[string]string{"internal/cli/build.go": strings.Replace(synthBuild, "seams.Ptr = func() {}", "", 1)}, "conductor.Seams.Ptr"},
		{"declared local assignment", map[string]string{"internal/cli/conduct.go": strings.Replace(synthConduct, "seams.Local = func() {}", "", 1)}, "conductor.Seams.Local"},
		{"local from a Seams-returning function", map[string]string{"internal/cli/conduct.go": strings.Replace(synthConduct, "made.Made = func() {}", "", 1)}, "conductor.Seams.Made"},
		{"local from a package variable aliasing one", map[string]string{"internal/cli/conduct.go": strings.Replace(synthConduct, "aliased.Aliased = func() {}", "", 1)}, "conductor.Seams.Aliased"},
		{"binding only in a test file", map[string]string{
			"internal/cli/build.go":      strings.Replace(synthBuild, "seams.Ptr = func() {}", "", 1),
			"internal/cli/build_test.go": strings.Replace(synthBuild, "func buildSeams", "func buildSeamsT", 1)}, "conductor.Seams.Ptr"},
		{"assignment to an unrelated value", map[string]string{"internal/cli/build.go": strings.Replace(synthBuild, "seams.Ptr = func() {}", "var other struct{ Ptr func() }\n\tother.Ptr = func() {}", 1)}, "conductor.Seams.Ptr"},
		{"Run called directly", map[string]string{"internal/cli/conduct.go": strings.Replace(synthConduct, "return conductorRun(aliased)", "_ = conductor.Run(made)\n\treturn conductorRun(aliased)", 1)}, "conductor.Run"},
		{"RotateOnce seam variable never called", map[string]string{"internal/cli/conduct.go": strings.Replace(synthConduct, "conductorRotateOnce(made)", "error(nil)", 1)}, "conductorRotateOnce"},
		{"SchedulerFleet never constructed", map[string]string{"internal/cli/build.go": strings.Replace(synthBuild, "return conductor.SchedulerFleet{}", "return nil", 1)}, "SchedulerFleet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sweepSeams(synthModule(tc.edits), synthLayout, synthExemptions)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.problems) != 1 || !strings.Contains(got.problems[0], tc.want) {
				t.Fatalf("problems %q; want exactly one naming %s", got.problems, tc.want)
			}
		})
	}
}

// TestSeamSweepReportsStaleExemptions: an exemption whose field gained a
// binding, or that names no field, fails the guard.
func TestSeamSweepReportsStaleExemptions(t *testing.T) {
	bound := synthModule(map[string]string{"internal/cli/build.go": strings.Replace(synthBuild, "seams.Ptr = func() {}", "seams.Ptr = func() {}\n\tseams.Exempt = \"x\"", 1)})
	for _, tc := range []struct {
		name string
		fsys fs.FS
		ex   map[string]string
		want string
	}{
		{"exempt field now bound", bound, synthExemptions, "stale exemption Exempt"},
		{"exemption naming no field", synthModule(nil), map[string]string{"Exempt": "x", "Gone": "x"}, "stale exemption Gone"},
		{"unexempted unbound field", synthModule(nil), nil, "conductor.Seams.Exempt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sweepSeams(tc.fsys, synthLayout, tc.ex)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.problems) != 1 || !strings.Contains(got.problems[0], tc.want) {
				t.Fatalf("problems %q; want exactly one naming %q", got.problems, tc.want)
			}
		})
	}
	if _, err := sweepSeams(synthModule(map[string]string{"internal/conductor/conductor.go": "package conductor\n"}), synthLayout, nil); err == nil {
		t.Error("a conductor package without type Seams swept clean; want an error")
	}
}

// parseNonTest parses dir's non-test .go files.
func parseNonTest(fsys fs.FS, dir string) ([]*ast.File, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	var files []*ast.File
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		src, err := fs.ReadFile(fsys, path.Join(dir, n))
		if err != nil {
			return nil, err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path.Join(dir, n), src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// sweepSeams runs the guard over fsys.
func sweepSeams(fsys fs.FS, layout seamSweepLayout, exemptions map[string]string) (seamSweep, error) {
	sweep := seamSweep{bound: map[string]bool{}}
	conductorFiles, err := parseNonTest(fsys, layout.conductorDir)
	if err != nil {
		return sweep, err
	}
	for _, f := range conductorFiles {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "Seams" {
				return true
			}
			if st, ok := ts.Type.(*ast.StructType); ok {
				for _, field := range st.Fields.List {
					for _, name := range field.Names {
						if name.IsExported() {
							sweep.fields = append(sweep.fields, name.Name)
						}
					}
				}
			}
			return false
		})
	}
	if len(sweep.fields) == 0 {
		return sweep, fmt.Errorf("%s: no exported fields in type Seams", layout.conductorDir)
	}
	cliFiles, err := parseNonTest(fsys, layout.cliDir)
	if err != nil {
		return sweep, err
	}

	s := &seamSweeper{layout: layout, producers: map[string]bool{}, entryVars: map[string]string{}, called: map[string]bool{}, bound: sweep.bound}
	s.collectProducers(cliFiles)
	for _, f := range cliFiles {
		s.sweepFile(f)
	}

	for _, field := range sweep.fields {
		_, exempt := exemptions[field]
		switch {
		case exempt && sweep.bound[field]:
			sweep.problems = append(sweep.problems, fmt.Sprintf("stale exemption %s: conductor.Seams.%s is now bound in %s; drop it from seamSweepExemptions", field, field, layout.cliDir))
		case !exempt && !sweep.bound[field]:
			sweep.problems = append(sweep.problems, fmt.Sprintf("conductor.Seams.%s has no non-test binding in %s: bind it, or exempt it with the reason its zero value is the production value", field, layout.cliDir))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(exemptions)) {
		if !slices.Contains(sweep.fields, name) {
			sweep.problems = append(sweep.problems, fmt.Sprintf("stale exemption %s: conductor.Seams has no such field", name))
		}
	}
	for _, entry := range seamEntrypoints {
		v, ok := s.entryVars[entry]
		switch {
		case !ok:
			sweep.problems = append(sweep.problems, fmt.Sprintf("conductor.%s has no package-level seam variable in %s", entry, layout.cliDir))
		case !s.called[v]:
			sweep.problems = append(sweep.problems, fmt.Sprintf("seam variable %s (conductor.%s) has no non-test caller in %s", v, entry, layout.cliDir))
		}
	}
	sweep.problems = append(sweep.problems, s.direct...)
	if !s.fleetBuilt {
		sweep.problems = append(sweep.problems, fmt.Sprintf("conductor.SchedulerFleet is never constructed in %s", layout.cliDir))
	}
	return sweep, nil
}

// seamSweeper is one sweep's state over internal/cli.
type seamSweeper struct {
	layout seamSweepLayout
	// conductor is the current file's local name for the conductor import.
	conductor string
	// producers are package-level functions (and variables aliasing them)
	// that return conductor.Seams.
	producers map[string]bool
	// entryVars maps an entrypoint (Run) to its package-level variable.
	entryVars map[string]string
	called    map[string]bool
	bound     map[string]bool
	direct    []string
	// fleetBuilt is whether a conductor.SchedulerFleet literal exists.
	fleetBuilt bool
}

func (s *seamSweeper) conductorName(f *ast.File) string {
	for _, imp := range f.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == s.layout.conductorImport {
			if imp.Name != nil {
				return imp.Name.Name
			}
			return path.Base(p)
		}
	}
	return ""
}

// isConductor reports whether e is conductor.<name>.
func (s *seamSweeper) isConductor(e ast.Expr, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && s.conductor != "" && x.Name == s.conductor
}

// isSeamsType reports whether e is conductor.Seams or *conductor.Seams.
func (s *seamSweeper) isSeamsType(e ast.Expr) bool {
	if star, ok := e.(*ast.StarExpr); ok {
		e = star.X
	}
	return s.isConductor(e, "Seams")
}

func (s *seamSweeper) collectProducers(files []*ast.File) {
	for _, f := range files {
		s.conductor = s.conductorName(f)
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Type.Results != nil &&
				len(fd.Type.Results.List) == 1 && s.isSeamsType(fd.Type.Results.List[0].Type) {
				s.producers[fd.Name.Name] = true
			}
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if id, ok := vs.Values[i].(*ast.Ident); ok && s.producers[id.Name] {
							s.producers[name.Name] = true
						}
					}
				}
			}
		}
	}
}

// producesSeams reports whether e evaluates to a conductor.Seams (or a
// pointer to one) the sweep can follow.
func (s *seamSweeper) producesSeams(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.UnaryExpr:
		return v.Op == token.AND && s.producesSeams(v.X)
	case *ast.CompositeLit:
		return s.isSeamsType(v.Type)
	case *ast.CallExpr:
		id, ok := v.Fun.(*ast.Ident)
		return ok && s.producers[id.Name]
	}
	return false
}

func (s *seamSweeper) sweepFile(f *ast.File) {
	// No early return when f does not import conductor: its functions can
	// still bind seams through package-level producers and seam variables;
	// isConductor already refuses an empty package name.
	s.conductor = s.conductorName(f)
	// Package-level seam variables for the entrypoints.
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				for _, entry := range seamEntrypoints {
					if i < len(vs.Values) && s.isConductor(vs.Values[i], entry) {
						s.entryVars[entry] = name.Name
					}
				}
			}
		}
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		s.sweepFunc(fd)
	}
}

// sweepFunc finds the bindings inside one function declaration, including
// its function literals. Variable resolution is by name within the
// declaration, which is all the binders here need.
func (s *seamSweeper) sweepFunc(fd *ast.FuncDecl) {
	seamsVars := map[string]bool{}
	addParams := func(ft *ast.FuncType) {
		if ft.Params == nil {
			return
		}
		for _, p := range ft.Params.List {
			if s.isSeamsType(p.Type) {
				for _, n := range p.Names {
					seamsVars[n.Name] = true
				}
			}
		}
	}
	addParams(fd.Type)
	// First pass: every name that holds a Seams.
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.FuncLit:
			addParams(v.Type)
		case *ast.ValueSpec:
			for i, name := range v.Names {
				if (v.Type != nil && s.isSeamsType(v.Type)) || (i < len(v.Values) && s.producesSeams(v.Values[i])) {
					seamsVars[name.Name] = true
				}
			}
		case *ast.AssignStmt:
			if len(v.Lhs) == len(v.Rhs) {
				for i, lhs := range v.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && s.producesSeams(v.Rhs[i]) {
						seamsVars[id.Name] = true
					}
				}
			}
		}
		return true
	})
	// Second pass: bindings, entrypoint calls and fleet construction.
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CompositeLit:
			if s.isSeamsType(v.Type) {
				for _, el := range v.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok {
							s.bound[k.Name] = true
						}
					}
				}
			}
			if s.isConductor(v.Type, "SchedulerFleet") {
				s.fleetBuilt = true
			}
		case *ast.AssignStmt:
			for _, lhs := range v.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok {
					continue
				}
				if x, ok := sel.X.(*ast.Ident); ok && seamsVars[x.Name] {
					s.bound[sel.Sel.Name] = true
				}
			}
		case *ast.CallExpr:
			if id, ok := v.Fun.(*ast.Ident); ok {
				s.called[id.Name] = true
			}
			for _, entry := range seamEntrypoints {
				if s.isConductor(v.Fun, entry) {
					s.direct = append(s.direct, fmt.Sprintf("%s calls conductor.%s directly; call it through its package-level seam variable", fd.Name.Name, entry))
				}
			}
		}
		return true
	})
}
