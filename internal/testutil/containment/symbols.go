package containment

import (
	"go/ast"
	"go/token"
)

// packageSymbols is a fake.go's package-level declarations, split by
// exportedness because the two halves are matched in DIFFERENT SCOPES:
// exported names are matched anywhere in the module, unexported names only
// inside the package that declares them. See declaredSymbols for why.
type packageSymbols struct {
	exported   map[string]bool
	unexported map[string]bool
}

// The four questions below are the ONLY ones a scan should ask of a symbol
// set, and they exist as named methods for the reason this guard was widened
// in the first place: the hole it closed was an "exported only" decision that
// lived spread across its consumers instead of in the type. Reaching into a
// half directly is how a later consumer picks the wrong scope with the suite
// still green — and the two emptiness questions in particular are different
// questions that read identically as a bare len(...) == 0.

// matchesInPackage reports whether name is a symbol of this fake as seen from
// its OWN package, where both halves are in scope.
func (s packageSymbols) matchesInPackage(name string) bool {
	return s.exported[name] || s.unexported[name]
}

// matchesAcrossPackages reports whether name is a symbol of this fake as seen
// from ANOTHER package, where only the exported half can be named.
func (s packageSymbols) matchesAcrossPackages(name string) bool {
	return s.exported[name]
}

// reachableAcrossPackages reports whether any import of this fake's package
// can reach a symbol of it at all — false for a fake.go that exports nothing,
// which no import, dot or otherwise, can name.
func (s packageSymbols) reachableAcrossPackages() bool {
	return len(s.exported) > 0
}

// empty reports whether this fake declares no package-level symbol in either
// half, i.e. there is nothing for any scan to match and no reason to register
// it. Distinct from reachableAcrossPackages: a fake that exports nothing is
// still matched inside its own package.
func (s packageSymbols) empty() bool {
	return len(s.exported) == 0 && len(s.unexported) == 0
}

// declaredSymbols returns the package-level names parsed declares, split
// into an exported and an unexported half.
//
// A method (FuncDecl.Recv != nil) is in NEITHER half — a fake's method names
// are its Client interface's names, borne by the real implementation too, so
// a symbol set holding them would describe the interface rather than the
// double. A method on a type its fake family does not declare is reported
// at its declaration instead — scanModule's RECEIVER rule (bead
// tevel-m9zu6.78).
//
// Matching only EXPORTED names is a cross-package argument: an unexported
// name in one package says nothing about an identically-spelled name in
// another. It is applied only to the scope it covers. exported is the only half
// crossPackageViolations and namesFakeSymbol consult, because across a
// package boundary an unexported name is unreachable by construction.
// unexported is consulted only by intraPackageViolations, because within ONE
// Go package an unexported package-level name resolves to exactly one
// declaration, so that cross-package collision cannot arise there.
func declaredSymbols(parsed *ast.File) packageSymbols {
	symbols := packageSymbols{exported: map[string]bool{}, unexported: map[string]bool{}}
	for _, decl := range parsed.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				keep(symbols, d.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				keepSpecNames(symbols, spec)
			}
		}
	}
	return symbols
}

// keepSpecNames adds a GenDecl spec's declared names to symbols.
func keepSpecNames(symbols packageSymbols, spec ast.Spec) {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		keep(symbols, s.Name.Name)
	case *ast.ValueSpec:
		for _, name := range s.Names {
			keep(symbols, name.Name)
		}
	case *ast.ImportSpec:
		// Not a declaration of this package's own symbols.
	}
}

// keep files name into symbols' exported or unexported half. Taking
// packageSymbols by value is fine: its maps are the things being written.
//
// The BLANK IDENTIFIER is rejected outright, and unlike the exported half it
// needs a check of its own: token.IsExported of the blank identifier is
// false, so "not exported" alone would file it as an unexported symbol.
// internal/beads/fake.go declares a package-level blank var for the
// compile-time interface assertion, and any sibling non-test file that
// discards a value writes a bare blank identifier — beads.go does so ten
// times — so the intra-package scan would report each one.
func keep(symbols packageSymbols, name string) {
	switch {
	case name == "_":
	case token.IsExported(name):
		symbols.exported[name] = true
	default:
		symbols.unexported[name] = true
	}
}

// addSymbols unions from into into, half by half — how a family's members
// become one symbol set.
func addSymbols(into, from packageSymbols) {
	for n := range from.exported {
		into.exported[n] = true
	}
	for n := range from.unexported {
		into.unexported[n] = true
	}
}

// familyMethod is one method a fake family member declares: where, on
// which receiver base type, and its name.
type familyMethod struct {
	file string // the declaring member, slash path relative to the module root
	line int    // the line of the method's name
	recv string // receiverBaseName of its receiver type
	name string
}

// declaredTypes returns the names of parsed's package-level DEFINED types
// (TypeSpec with Assign == token.NoPos). An alias is not a type the file
// declares: a method on it lands on the aliased type.
func declaredTypes(parsed *ast.File) map[string]bool {
	types := map[string]bool{}
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			if s, ok := spec.(*ast.TypeSpec); ok && !s.Assign.IsValid() {
				types[s.Name.Name] = true
			}
		}
	}
	return types
}

// declaredMethods returns every method parsed declares, in source order.
func declaredMethods(parsed *ast.File, fset *token.FileSet, file string) []familyMethod {
	var methods []familyMethod
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
			continue
		}
		methods = append(methods, familyMethod{
			file: file,
			line: fset.Position(fn.Name.Pos()).Line,
			recv: receiverBaseName(fn.Recv.List[0].Type),
			name: fn.Name.Name,
		})
	}
	return methods
}

// receiverBaseName returns the type name a receiver expression names,
// unwrapping a pointer, parentheses and type arguments:
// T, *T, (*T), T[A], *T[A, B] all give "T". Anything else gives "", which
// is not compilable Go and which no family declares.
func receiverBaseName(expr ast.Expr) string {
	for {
		switch e := expr.(type) {
		case *ast.Ident:
			return e.Name
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return ""
		}
	}
}

// exemptNodes collects the type expressions of Go's compile-time
// interface-assertion idiom: a blank-named package-level var holding a
// conversion of a typed nil, e.g. var _ Client = (*Fake)(nil). That
// expression reaches a fake symbol without constructing anything, which is
// why it is the one shape this guard exempts. Two live non-test files rely
// on it — internal/github/github.go and internal/zellij/zellij.go, each
// asserting its own package's Fake inside a grouped var block.
//
// The exemption is exactly this shape and nothing wider, and each narrowing
// condition excludes a real shape: var _ = NewFake() is blank-named too but
// runs the constructor at package init; a NAMED var holding the same typed
// nil is not blank; a conversion of a real value is not a typed nil. The
// one-argument check is the exception — a conversion never carries a second
// argument, so no compilable Go tells it apart from a check for at least one.
//
// The spec's declared TYPE — the Client in var _ Client = (*Fake)(nil) — is
// exempt too, because a fake.go may declare the interface as well as the
// double, and the assertion would otherwise light up on its own left-hand
// side (tevel-m9zu6.63). The type is exempt only when the spec has at least
// one value and EVERY value is a typed-nil conversion: a constructor beside
// it, or no value at all, is not the assertion shape, and the type stays
// reported with it.
func exemptNodes(file *ast.File) map[ast.Node]bool {
	exempt := map[ast.Node]bool{}
	for _, spec := range blankVarSpecs(file) {
		allTypedNil := len(spec.Values) > 0
		for _, value := range spec.Values {
			target := typedNilTarget(value)
			if target == nil {
				allTypedNil = false
				continue
			}
			exempt[target] = true
		}
		if allTypedNil && spec.Type != nil {
			exempt[spec.Type] = true
		}
	}
	return exempt
}

// blankVarSpecs returns file's package-level var specs whose every declared
// name is blank.
func blankVarSpecs(file *ast.File) []*ast.ValueSpec {
	var specs []*ast.ValueSpec
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if ok && allNamesBlank(value.Names) {
				specs = append(specs, value)
			}
		}
	}
	return specs
}

// allNamesBlank reports whether every name is the blank identifier.
func allNamesBlank(names []*ast.Ident) bool {
	for _, name := range names {
		if name.Name != "_" {
			return false
		}
	}
	return true
}

// typedNilTarget returns the type expression of a (*T)(nil) conversion, or
// nil if value is any other expression. The shape is literal on purpose: the
// call takes exactly one argument, that argument is the identifier nil, and
// the called expression is a parenthesized pointer type. NewFake() fails
// every one of those.
func typedNilTarget(value ast.Expr) ast.Expr {
	call, ok := value.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil
	}
	if arg, ok := call.Args[0].(*ast.Ident); !ok || arg.Name != "nil" {
		return nil
	}
	paren, ok := call.Fun.(*ast.ParenExpr)
	if !ok {
		return nil
	}
	star, ok := paren.X.(*ast.StarExpr)
	if !ok {
		return nil
	}
	return star.X
}

// excludedIdents is a pointer-identity set of identifiers that are not uses
// of a package-level symbol: a field or method selector, a struct-literal
// field key, a struct field/parameter/result name, a declaration's own name,
// a label, or a local BINDING. It exists so the intra-package bare-identifier
// scan does not flag a declaration or field of the same name as a use of it.
//
// Without this set, a struct field, a struct-literal key and a selector all
// named Bead would be reported as uses of the fake's Bead. Which
// composite-literal keys are field names is structKeys' call.
//
// The binding positions (bead tevel-m9zu6.80) are the left-hand side of a
// short variable declaration (x := ...) and a range clause's key and value
// under :=. A type switch's bound variable (switch v := x.(type)) and a
// select case's received variable (case v := <-ch) are := assignments in the
// AST, so the same arm covers them. Each such identifier is a function-scope
// local, never a package-level symbol, so excluding it loses no real reach:
// the right-hand side and the ranged expression are still walked. Only the
// := token qualifies; a plain = may write a fake's package-level variable,
// and that is a reach. A body READ of the shadowing local is still matched,
// the over-report scanModule states.
func excludedIdents(file *ast.File) map[*ast.Ident]bool {
	excluded := map[*ast.Ident]bool{}
	one := func(id *ast.Ident) {
		if id != nil {
			excluded[id] = true
		}
	}
	many := func(ids []*ast.Ident) {
		for _, id := range ids {
			one(id)
		}
	}
	elided := map[*ast.CompositeLit]ast.Expr{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			one(node.Sel)
		case *ast.CompositeLit:
			structKeys(node, elided, one)
		case *ast.Field:
			many(node.Names)
		case *ast.FuncDecl:
			one(node.Name)
		case *ast.TypeSpec:
			one(node.Name)
		case *ast.ValueSpec:
			many(node.Names)
		case *ast.ImportSpec:
			one(node.Name)
		case *ast.LabeledStmt:
			one(node.Label)
		case *ast.BranchStmt:
			one(node.Label)
		case *ast.AssignStmt:
			if node.Tok == token.DEFINE {
				for _, lhs := range node.Lhs {
					id, _ := lhs.(*ast.Ident)
					one(id)
				}
			}
		case *ast.RangeStmt:
			if node.Tok == token.DEFINE {
				key, _ := node.Key.(*ast.Ident)
				one(key)
				value, _ := node.Value.(*ast.Ident)
				one(value)
			}
		}
		return true
	})
	return excluded
}

// structKeys excludes lit's identifier keys when they may be FIELD NAMES, and
// records the type each elided inner literal inherits, so that literal's own
// visit can make the same call. ast.Inspect visits an outer literal before
// its elements, which is what lets elided carry the type downward.
//
// Go overloads the key position (bead tevel-m9zu6.79): in a struct literal
// the key is a field name and not a use, while in a map, array or slice
// literal it is an ordinary expression and IS one — map[int]string{fakeSlot:
// "x"} names fakeSlot. The guard has no go/types, so it decides by the
// literal's type AS WRITTEN: a map or array/slice type expression, directly or
// inherited by an elided inner literal, scans its keys; anything else keeps
// them excluded. That deliberately includes a NAMED type. slotNames{fakeSlot:
// "x"}, with type slotNames map[int]string, is still missed: telling it apart
// from a named struct needs type resolution, and the reverse error — a struct
// field sharing a fake symbol's name reported as a use — is the worse one.
func structKeys(lit *ast.CompositeLit, elided map[*ast.CompositeLit]ast.Expr, exclude func(*ast.Ident)) {
	typ := lit.Type
	if typ == nil {
		typ = elided[lit]
	}
	keyType, elemType, keysAreExprs := literalElementTypes(typ)
	for _, elt := range lit.Elts {
		value := elt
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			value = kv.Value
			if key, ok := kv.Key.(*ast.Ident); ok && !keysAreExprs {
				exclude(key)
			}
			if inner, ok := kv.Key.(*ast.CompositeLit); ok && inner.Type == nil {
				elided[inner] = keyType
			}
		}
		if inner, ok := value.(*ast.CompositeLit); ok && inner.Type == nil {
			elided[inner] = elemType
		}
	}
}

// literalElementTypes reads a composite literal's type as written — nil when
// it is unknown — and returns the type an elided key and an elided element
// inherit, plus whether its keys are expressions rather than field names.
// Parentheses and the pointer an elided &T{} implies are looked through; any
// type that is not syntactically a map or an array/slice answers nil, nil,
// false.
func literalElementTypes(typ ast.Expr) (key, elem ast.Expr, keysAreExprs bool) {
	for {
		switch t := typ.(type) {
		case *ast.ParenExpr:
			typ = t.X
		case *ast.StarExpr:
			typ = t.X
		case *ast.MapType:
			return t.Key, t.Value, true
		case *ast.ArrayType:
			return nil, t.Elt, true
		default:
			return nil, nil, false
		}
	}
}
