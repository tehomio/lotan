// parser.go scans internal/itest's Go source for scenario registrations,
// quarantines and sleeps. doc.go owns this package's doc comment; the blank
// line below keeps this header out of package-doc position.

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Source layout the audit reads.
const (
	itestDir    = "internal/itest"
	liveDir     = "internal/itest/live"
	testdataDir = "internal/itest/testdata"
	// harnessFile and waitForFunc are the one place a sleep is allowed: the
	// WaitFor poll helper.
	harnessFile = "internal/itest/harness_test.go"
	waitForFunc = "WaitFor"
)

// ackPattern is the drift-review acknowledgement a Register call may carry.
var ackPattern = regexp.MustCompile(`itaudit:drift-reviewed=(\S*)`)

// scenario is one itest.Register call's literal metadata.
type scenario struct {
	File      string
	Line      int
	Tier      int // 1 (internal/itest) or 2 (internal/itest/live)
	ID        string
	Boundary  string
	SpecRefs  []string
	Invariant string
	Bead      string
	// Acks are the itaudit:drift-reviewed values commented on the call.
	Acks []string
	// problems are metadata the audit could not read as literals.
	problems []string
}

// quarantine is one itest.Quarantine call's literal spec.
type quarantine struct {
	File                  string
	Line                  int
	Bead, Expires, Reason string
	problems              []string
}

// sleep is one reference to time.Sleep.
type sleep struct {
	File string
	Line int
	Func string // enclosing function declaration, "" at package level
}

// itestScan is everything the audit read from internal/itest.
type itestScan struct {
	Scenarios   []scenario
	Quarantines []quarantine
	Sleeps      []sleep
	// TestSources are the *_test.go sources, for fixture references.
	TestSources map[string][]byte
	ParseErrors []Finding
}

// scanItest walks internal/itest (testdata excluded). A missing directory is
// an empty scan.
func scanItest(fsys fs.FS) (itestScan, error) {
	scan := itestScan{TestSources: map[string][]byte{}}
	if _, err := fs.Stat(fsys, itestDir); err != nil {
		return scan, nil
	}
	err := fs.WalkDir(fsys, itestDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		isTest := strings.HasSuffix(p, "_test.go")
		if isTest {
			scan.TestSources[p] = src
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, p, src, parser.ParseComments|parser.SkipObjectResolution)
		if perr != nil {
			scan.ParseErrors = append(scan.ParseErrors, Finding{
				Severity: SeverityError, Rule: RuleParse, File: p, Message: perr.Error(),
			})
			return nil
		}
		scan.Sleeps = append(scan.Sleeps, findSleeps(fset, f, p)...)
		dir := path.Dir(p)
		if !isTest || (dir != itestDir && dir != liveDir) {
			return nil
		}
		tier := 1
		if dir == liveDir {
			tier = 2
		}
		s, q := findCalls(fset, f, p, tier)
		scan.Scenarios = append(scan.Scenarios, s...)
		scan.Quarantines = append(scan.Quarantines, q...)
		return nil
	})
	return scan, err
}

// importName is the local name file f binds an import path to: its alias, or
// the path's last element; "" when f does not import it. match picks the path.
func importName(f *ast.File, match func(string) bool) string {
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || !match(p) {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return path.Base(p)
	}
	return ""
}

// findSleeps reports every time.Sleep reference in f, called or not (a
// function value smuggles a sleep as well as a call does).
func findSleeps(fset *token.FileSet, f *ast.File, file string) []sleep {
	timeName := importName(f, func(p string) bool { return p == "time" })
	if timeName == "" || timeName == "_" || timeName == "." {
		return nil
	}
	var out []sleep
	visit := func(fn string) func(ast.Node) bool {
		return func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Sleep" {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == timeName {
				out = append(out, sleep{File: file, Line: fset.Position(sel.Pos()).Line, Func: fn})
			}
			return true
		}
	}
	for _, decl := range f.Decls {
		name := ""
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Recv == nil {
			name = fd.Name.Name
		}
		ast.Inspect(decl, visit(name))
	}
	return out
}

// findCalls reports the Register and Quarantine calls in f: the qualified
// itest.Register / itest.Quarantine (whatever the import is named) and the
// unqualified Register / Quarantine taking a Scenario / QuarantineSpec
// literal. A qualified call whose argument is not a literal is reported with
// a problem: the audit reads metadata from source, so it must be literal.
func findCalls(fset *token.FileSet, f *ast.File, file string, tier int) ([]scenario, []quarantine) {
	itestName := importName(f, func(p string) bool { return strings.HasSuffix(p, "/"+itestDir) })
	var scenarios []scenario
	var quarantines []quarantine
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		name, qualified := calleeName(call.Fun, itestName)
		lit := compositeArg(call.Args[1])
		line := fset.Position(call.Pos()).Line
		switch name {
		case "Register":
			if lit == nil || !typeNamed(lit.Type, "Scenario") {
				if qualified {
					scenarios = append(scenarios, scenario{File: file, Line: line, Tier: tier,
						problems: []string{"the Scenario argument must be an itest.Scenario{...} literal"}})
				}
				return true
			}
			s := readScenario(lit)
			s.File, s.Line, s.Tier = file, line, tier
			s.Acks = acksFor(fset, f, call)
			scenarios = append(scenarios, s)
		case "Quarantine":
			if lit == nil || !typeNamed(lit.Type, "QuarantineSpec") {
				if qualified {
					quarantines = append(quarantines, quarantine{File: file, Line: line,
						problems: []string{"the QuarantineSpec argument must be an itest.QuarantineSpec{...} literal"}})
				}
				return true
			}
			q := readQuarantine(lit)
			q.File, q.Line = file, line
			quarantines = append(quarantines, q)
		}
		return true
	})
	return scenarios, quarantines
}

// calleeName is the called function's name and whether it was qualified by
// the itest import; "" for anything else.
func calleeName(fun ast.Expr, itestName string) (string, bool) {
	switch fn := fun.(type) {
	case *ast.Ident:
		return fn.Name, false
	case *ast.SelectorExpr:
		if x, ok := fn.X.(*ast.Ident); ok && itestName != "" && x.Name == itestName {
			return fn.Sel.Name, true
		}
	}
	return "", false
}

// compositeArg unwraps T{...} or &T{...}.
func compositeArg(e ast.Expr) *ast.CompositeLit {
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		e = u.X
	}
	lit, _ := e.(*ast.CompositeLit)
	return lit
}

// typeNamed reports whether t is name or <pkg>.name.
func typeNamed(t ast.Expr, name string) bool {
	switch tt := t.(type) {
	case *ast.Ident:
		return tt.Name == name
	case *ast.SelectorExpr:
		return tt.Sel.Name == name
	}
	return false
}

// keyed iterates lit's key: value elements by field name; a positional
// element is reported as a problem.
func keyed(lit *ast.CompositeLit, problems *[]string, each func(key string, v ast.Expr)) {
	for _, el := range lit.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			*problems = append(*problems, "positional (unkeyed) fields cannot be audited; key every field")
			continue
		}
		if k, ok := kv.Key.(*ast.Ident); ok {
			each(k.Name, kv.Value)
		}
	}
}

// stringLit reads a string literal, recording a problem for anything else.
func stringLit(field string, v ast.Expr, problems *[]string) string {
	if bl, ok := v.(*ast.BasicLit); ok && bl.Kind == token.STRING {
		if s, err := strconv.Unquote(bl.Value); err == nil {
			return s
		}
	}
	*problems = append(*problems, field+" must be a string literal")
	return ""
}

func readScenario(lit *ast.CompositeLit) scenario {
	var s scenario
	keyed(lit, &s.problems, func(key string, v ast.Expr) {
		switch key {
		case "ID":
			s.ID = stringLit(key, v, &s.problems)
		case "Boundary":
			s.Boundary = stringLit(key, v, &s.problems)
		case "Invariant":
			s.Invariant = stringLit(key, v, &s.problems)
		case "RegressionBead":
			s.Bead = stringLit(key, v, &s.problems)
		case "SpecRefs":
			refs, ok := v.(*ast.CompositeLit)
			if !ok {
				s.problems = append(s.problems, "SpecRefs must be a []string{...} literal")
				return
			}
			for _, el := range refs.Elts {
				if ref := stringLit("each SpecRef", el, &s.problems); ref != "" {
					s.SpecRefs = append(s.SpecRefs, ref)
				}
			}
		}
	})
	return s
}

func readQuarantine(lit *ast.CompositeLit) quarantine {
	var q quarantine
	keyed(lit, &q.problems, func(key string, v ast.Expr) {
		switch key {
		case "Bead":
			q.Bead = stringLit(key, v, &q.problems)
		case "Expires":
			q.Expires = stringLit(key, v, &q.problems)
		case "Reason":
			q.Reason = stringLit(key, v, &q.problems)
		}
	})
	return q
}

// acksFor collects the itaudit:drift-reviewed values in the comments on
// call: the comment group directly above it, inside it, or trailing its last
// line. An acknowledgement with an empty value is returned as "".
func acksFor(fset *token.FileSet, f *ast.File, call *ast.CallExpr) []string {
	start, end := fset.Position(call.Pos()).Line, fset.Position(call.End()).Line
	var acks []string
	for _, cg := range f.Comments {
		first, last := fset.Position(cg.Pos()).Line, fset.Position(cg.End()).Line
		if last < start-1 || first > end {
			continue
		}
		for _, c := range cg.List {
			for _, m := range ackPattern.FindAllStringSubmatch(c.Text, -1) {
				acks = append(acks, m[1])
			}
		}
	}
	return slices.Compact(acks)
}
