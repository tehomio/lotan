// Package testutil (this file): in-process mutant construction ops.
//
// These ops exist so mutation rungs are constructed in-process from the
// pristine source at run time — no per-rung artifact files, no working-tree
// writes. A MutRung is applied to pristine bytes held in memory and the
// result is handed off (e.g. via the Go toolchain's -overlay flag), which
// does spill the mutant and its overlay JSON to a scratch directory
// (typically a t.TempDir() supplied by the caller) — but never to a path
// the rest of the build reads, and never against a shared review tree.
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md. The directive below is therefore no
// longer read either: reporoot.go's copy is the one that declares this
// package test-only to the containment guard.
//
//shachar:testonly

package testutil

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strings"
)

// mutOpKind distinguishes the kinds of mutation a MutOp can perform.
type mutOpKind int

const (
	mutOpReplaceDecl mutOpKind = iota
	mutOpDeleteDecl
	mutOpAppend
	mutOpReplaceOnce
)

// MutOp is one step of a MutRung's mutation pipeline.
type MutOp struct {
	kind mutOpKind
	name string // decl name for ReplaceDecl/DeleteDecl
	src  string // replacement/append source for ReplaceDecl/Append
	old  string // literal substring for ReplaceOnce
	new  string // replacement substring for ReplaceOnce
}

// MutReplaceDecl replaces the unique top-level declaration named name
// (including its doc comment, when present) with src. "Declaration" here is
// what mutSpliceDecl can recognize: a FuncDecl, or a GenDecl holding exactly
// one ValueSpec with one name or one TypeSpec — see mutSpliceDecl.
func MutReplaceDecl(name, src string) MutOp {
	return MutOp{kind: mutOpReplaceDecl, name: name, src: src}
}

// MutDeleteDecl deletes the unique top-level declaration named name
// (including its doc comment, when present), with the same restricted notion
// of "declaration" as MutReplaceDecl.
func MutDeleteDecl(name string) MutOp {
	return MutOp{kind: mutOpDeleteDecl, name: name}
}

// MutAppend appends src as new top-level declarations at EOF.
func MutAppend(src string) MutOp {
	return MutOp{kind: mutOpAppend, src: src}
}

// MutReplaceOnce replaces the single literal occurrence of old with new. It
// is an error for old to occur zero times or more than once.
func MutReplaceOnce(old, new string) MutOp {
	return MutOp{kind: mutOpReplaceOnce, old: old, new: new}
}

// MutRung is one named mutation: a sequence of MutOps applied in order to
// pristine source, plus the assertions the resulting (formatted) bytes must
// satisfy.
type MutRung struct {
	ID   string
	Note string // one-line description for failure output
	Ops  []MutOp

	MustContain    []string // literal substrings the mutant must contain
	MustNotContain []string
}

// ApplyMutRung applies r.Ops in order over pristine, producing a formatted
// mutant. It errors if the ops fail to parse/splice, if the result is byte-
// identical to pristine (a rung must change something), if the result does
// not gofmt-parse, or if a MustContain/MustNotContain assertion fails
// against the formatted result.
//
// "IDENTICAL TO PRISTINE" IS CHECKED TWICE, BEFORE AND AFTER FORMATTING, and
// the second check is the one that matters. What the gate and every
// predicate downstream see is the FORMATTED bytes, so an op whose only
// effect is whitespace or comment reindentation produces working != pristine
// yet formatted == pristine: a null mutant that builds, vets and passes every
// row, and would be recorded as a rung that survived the whole table. The
// pre-format check is kept because it names the cheaper, clearer case (ops
// that did nothing at all).
func ApplyMutRung(pristine []byte, r MutRung) ([]byte, error) {
	working := append([]byte(nil), pristine...)

	for _, op := range r.Ops {
		var err error
		switch op.kind {
		case mutOpReplaceDecl:
			working, err = mutSpliceDecl(working, op.name, op.src, false)
		case mutOpDeleteDecl:
			working, err = mutSpliceDecl(working, op.name, "", true)
		case mutOpAppend:
			working = mutAppendSrc(working, op.src)
		case mutOpReplaceOnce:
			working, err = mutReplaceOnce(working, op.old, op.new)
		default:
			err = fmt.Errorf("rung %s: unknown MutOp kind %d", r.ID, op.kind)
		}
		if err != nil {
			return nil, fmt.Errorf("rung %s: %w", r.ID, err)
		}
	}

	if bytes.Equal(working, pristine) {
		return nil, fmt.Errorf("rung %s: mutant bytes are identical to pristine bytes", r.ID)
	}

	formatted, err := format.Source(working)
	if err != nil {
		return nil, fmt.Errorf("rung %s: mutant does not parse: %w", r.ID, err)
	}

	// The gate is handed `formatted`, so equality has to be judged there too:
	// compare against pristine both as-is and gofmt-normalized, since a target
	// that is already gofmt-clean makes the two the same and one that is not
	// would otherwise let a pure-reformat rung slip through as a change.
	if bytes.Equal(formatted, pristine) {
		return nil, fmt.Errorf("rung %s: mutant bytes are identical to pristine bytes after gofmt (the ops changed only formatting)", r.ID)
	}
	if pristineFormatted, ferr := format.Source(pristine); ferr == nil && bytes.Equal(formatted, pristineFormatted) {
		return nil, fmt.Errorf("rung %s: mutant bytes are identical to pristine bytes after gofmt (the ops changed only formatting)", r.ID)
	}

	for _, want := range r.MustContain {
		if !bytes.Contains(formatted, []byte(want)) {
			return nil, fmt.Errorf("rung %s: mutant must contain %q but does not", r.ID, want)
		}
	}
	for _, unwanted := range r.MustNotContain {
		if bytes.Contains(formatted, []byte(unwanted)) {
			return nil, fmt.Errorf("rung %s: mutant must not contain %q but does", r.ID, unwanted)
		}
	}

	return formatted, nil
}

// mutSpliceDecl parses working, locates the unique top-level declaration
// named name, and replaces its byte span (extended to include a preceding
// doc comment, when present) with src. When del is true, src is ignored and
// the span is removed entirely.
//
// ONLY TWO DECL SHAPES ARE RECOGNIZED: an *ast.FuncDecl (method receivers
// are not considered, so methods are matched by their bare name too), and an
// *ast.GenDecl carrying EXACTLY ONE spec that is either a single-name
// ValueSpec or a TypeSpec. A grouped `const (...)`/`var (...)`/`type (...)`
// block, or a multi-name spec such as `var a, b = 1, 2`, is skipped
// entirely, so a name declared only inside one reports `decl %q not found`
// rather than being spliced. Widen this deliberately if a rung ever needs
// it; do not assume it already works.
func mutSpliceDecl(working []byte, name, src string, del bool) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "mutant.go", working, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse working bytes: %w", err)
	}

	var match ast.Decl
	var matchDoc *ast.CommentGroup
	matches := 0

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil && d.Name.Name == name {
				matches++
				match = d
				matchDoc = d.Doc
			}
		case *ast.GenDecl:
			if len(d.Specs) != 1 {
				continue
			}
			var declName string
			switch spec := d.Specs[0].(type) {
			case *ast.ValueSpec:
				if len(spec.Names) == 1 {
					declName = spec.Names[0].Name
				}
			case *ast.TypeSpec:
				declName = spec.Name.Name
			}
			if declName == name {
				matches++
				match = d
				matchDoc = d.Doc
			}
		}
	}

	if matches == 0 {
		return nil, fmt.Errorf("decl %q not found", name)
	}
	if matches > 1 {
		return nil, fmt.Errorf("decl %q matches %d top-level declarations", name, matches)
	}

	start := fset.Position(match.Pos()).Offset
	if matchDoc != nil {
		start = fset.Position(matchDoc.Pos()).Offset
	}
	end := fset.Position(match.End()).Offset

	var replacement string
	if !del {
		replacement = "\n" + src + "\n"
	}

	var buf bytes.Buffer
	buf.Write(working[:start])
	buf.WriteString(replacement)
	buf.Write(working[end:])
	return buf.Bytes(), nil
}

// mutAppendSrc appends src as new top-level declarations at EOF.
func mutAppendSrc(working []byte, src string) []byte {
	var buf bytes.Buffer
	buf.Write(working)
	buf.WriteString("\n")
	buf.WriteString(src)
	buf.WriteString("\n")
	return buf.Bytes()
}

// mutReplaceOnce replaces the single literal occurrence of old with new,
// erroring unless old occurs exactly once in working.
func mutReplaceOnce(working []byte, old, new string) ([]byte, error) {
	count := strings.Count(string(working), old)
	if count == 0 {
		return nil, fmt.Errorf("ReplaceOnce: %q not found", old)
	}
	if count > 1 {
		return nil, fmt.Errorf("ReplaceOnce: %q matches %d times, want exactly 1", old, count)
	}
	return bytes.Replace(working, []byte(old), []byte(new), 1), nil
}
