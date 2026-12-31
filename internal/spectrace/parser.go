// parser.go scans test files for spec bindings: language-agnostic comment
// annotations, and in Go, itest.Register SpecRefs and itaudit drift
// acknowledgements read through go/ast. doc.go owns this package's doc
// comment; the blank line below keeps this header out of package-doc
// position.

package spectrace

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strconv"
	"strings"
)

// Binding kinds.
const (
	kindRef    = "ref"
	kindWaiver = "waiver"
)

var (
	// annotationLine is a comment line carrying an annotation: a line or
	// block comment marker (or a block comment's continuation) at the start
	// of the line.
	annotationLine = regexp.MustCompile(`^\s*(?://+!?|#+|/\*+|\*+|--+|<!--)?\s*@spec-(ref|waiver|drift-reviewed):(.*)$`)
	// markerLine is annotationLine's marker requirement outside a block
	// comment.
	markerLine = regexp.MustCompile(`^\s*(?://|#|/\*|\*|--|<!--)`)
	// itauditAck is the Go integration suite's drift acknowledgement.
	itauditAck = regexp.MustCompile(`itaudit:drift-reviewed=(\S*)`)
)

// binding is one test-side reference or waiver.
type binding struct {
	Kind   string
	File   string
	Line   int
	Raw    string // the reference as written
	Reason string // waivers only
}

// problem is a malformed annotation found while scanning.
type problem struct {
	Rule    string
	File    string
	Line    int
	Ref     string
	Message string
}

// testScan is everything read from one test file.
type testScan struct {
	Bindings []binding
	// DriftReviewed is true when the file carries a non-empty drift review.
	DriftReviewed bool
	Problems      []problem
}

// scanTestFile reads one test file's bindings. Go files are parsed so only
// real comments count; anything else is scanned line by line.
func scanTestFile(file string, src []byte) (testScan, error) {
	if strings.HasSuffix(file, ".go") {
		return scanGo(file, src)
	}
	var s testScan
	if err := s.scanLines(file, 1, string(src)); err != nil {
		return testScan{}, err
	}
	return s, nil
}

// scanLines scans text starting at line first for annotations, tracking
// /* */ and <!-- --> block comments so their continuation lines count.
func (s *testScan) scanLines(file string, first int, text string) error {
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	closer := "" // the open block comment's terminator
	for line := first; sc.Scan(); line++ {
		raw := sc.Text()
		inBlock := closer != ""
		closer = blockState(raw, closer)
		if !inBlock && !markerLine.MatchString(raw) {
			continue
		}
		m := annotationLine.FindStringSubmatch(raw)
		if m == nil {
			continue
		}
		value := strings.TrimSpace(m[2])
		for _, end := range []string{"*/", "-->"} {
			if i := strings.Index(value, end); i >= 0 {
				value = strings.TrimSpace(value[:i])
			}
		}
		s.annotate(file, line, m[1], value)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("scan %s: %w", file, err)
	}
	return nil
}

// blockState is the block-comment terminator still open after line, given
// the one open before it ("" for none).
func blockState(line, closer string) string {
	for {
		if closer != "" {
			i := strings.Index(line, closer)
			if i < 0 {
				return closer
			}
			line, closer = line[i+len(closer):], ""
			continue
		}
		c, h := strings.Index(line, "/*"), strings.Index(line, "<!--")
		switch {
		case c < 0 && h < 0:
			return ""
		case h < 0 || (c >= 0 && c < h):
			line, closer = line[c+2:], "*/"
		default:
			line, closer = line[h+4:], "-->"
		}
	}
}

// annotate records one annotation.
func (s *testScan) annotate(file string, line int, kind, value string) {
	switch kind {
	case "ref":
		s.Bindings = append(s.Bindings, binding{Kind: kindRef, File: file, Line: line, Raw: value})
	case "waiver":
		ref, reason, ok := strings.Cut(value, "|")
		ref, reason = strings.TrimSpace(ref), strings.TrimSpace(reason)
		if !ok || reason == "" {
			s.Problems = append(s.Problems, problem{Rule: RuleInvalidWaiver, File: file, Line: line, Ref: ref,
				Message: "@spec-waiver needs `<spec-file>#<Title> | <reason>` with a non-empty reason"})
			return
		}
		s.Bindings = append(s.Bindings, binding{Kind: kindWaiver, File: file, Line: line, Raw: ref, Reason: reason})
	case "drift-reviewed":
		s.review(file, line, value, "@spec-drift-reviewed")
	}
}

// review records a drift-review note; an empty id is a problem.
func (s *testScan) review(file string, line int, id, marker string) {
	if fields := strings.Fields(id); len(fields) > 0 {
		s.DriftReviewed = true
		return
	}
	s.Problems = append(s.Problems, problem{Rule: RuleInvalidAnnotation, File: file, Line: line,
		Message: marker + " needs a change or PR id"})
}

// scanGo reads a Go file's comments for annotations and, in a test file, its
// Register(t, Scenario{SpecRefs: ...}) literals.
func scanGo(file string, src []byte) (testScan, error) {
	var s testScan
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		s.Problems = append(s.Problems, problem{Rule: RuleParse, File: file, Message: err.Error()})
		return s, nil
	}
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			line := fset.Position(c.Pos()).Line
			if err := s.scanLines(file, line, c.Text); err != nil {
				return testScan{}, err
			}
			lines := bytes.Split([]byte(c.Text), []byte("\n"))
			for i, l := range lines {
				for _, m := range itauditAck.FindAllSubmatch(l, -1) {
					s.review(file, line+i, string(m[1]), "itaudit:drift-reviewed=")
				}
			}
		}
	}
	if strings.HasSuffix(file, "_test.go") {
		s.scanRegister(fset, f, file)
	}
	return s, nil
}

// scanRegister binds the SpecRefs of every Register(t, Scenario{...}) or
// <pkg>.Register(t, <pkg>.Scenario{...}) call.
func (s *testScan) scanRegister(fset *token.FileSet, f *ast.File, file string) {
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 || !namedRegister(call.Fun) {
			return true
		}
		arg := call.Args[1]
		if u, ok := arg.(*ast.UnaryExpr); ok && u.Op == token.AND {
			arg = u.X
		}
		lit, ok := arg.(*ast.CompositeLit)
		if !ok || !typeNamed(lit.Type, "Scenario") {
			return true
		}
		for _, el := range lit.Elts {
			kv, ok := el.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "SpecRefs" {
				continue
			}
			s.specRefs(fset, file, kv.Value)
		}
		return true
	})
}

// specRefs binds each string literal of a SpecRefs []string{...} value.
func (s *testScan) specRefs(fset *token.FileSet, file string, v ast.Expr) {
	refs, ok := v.(*ast.CompositeLit)
	if !ok {
		s.Problems = append(s.Problems, problem{Rule: RuleInvalidAnnotation, File: file, Line: fset.Position(v.Pos()).Line,
			Message: "Scenario SpecRefs must be a []string{...} literal"})
		return
	}
	for _, el := range refs.Elts {
		line := fset.Position(el.Pos()).Line
		bl, ok := el.(*ast.BasicLit)
		var ref string
		var err error
		if ok && bl.Kind == token.STRING {
			ref, err = strconv.Unquote(bl.Value)
		}
		if !ok || bl.Kind != token.STRING || err != nil {
			s.Problems = append(s.Problems, problem{Rule: RuleInvalidAnnotation, File: file, Line: line,
				Message: "each Scenario SpecRef must be a string literal"})
			continue
		}
		s.Bindings = append(s.Bindings, binding{Kind: kindRef, File: file, Line: line, Raw: ref})
	}
}

// namedRegister reports whether fun is Register or <x>.Register.
func namedRegister(fun ast.Expr) bool {
	switch fn := fun.(type) {
	case *ast.Ident:
		return fn.Name == "Register"
	case *ast.SelectorExpr:
		_, ok := fn.X.(*ast.Ident)
		return ok && fn.Sel.Name == "Register"
	}
	return false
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
