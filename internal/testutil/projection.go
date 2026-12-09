// The canonical PROJECTION the golden tests marshal: one reflective rendering
// of the value under test, in a shape that is stable to write to a golden
// file. The corpus the goldens replay lives in
// internal/testutil/corpus, which can import internal/config and
// internal/events where this package cannot; what is here is the mechanism
// alone.
//
// WHY THE PROJECTION IS REFLECTIVE. "Field for field" is only a real claim if
// the field LIST is discovered rather than typed: a hand-written projection
// covers the fields somebody remembered, so a field added by a later PR is not
// a failure, it is a silent hole. So the walk uses `reflect`, and a new field
// shows up as a golden diff. The same argument applies to the derived views,
// which are enumerated by reflect.Type.Method rather than listed.
//
// THE CANONICAL SHAPE is Node:
//
//   - NUMBERS ARE DECIMAL TEXT, never JSON numbers. A projection that went
//     through float64 would render 2**53+1 as 2**53, which the corpus carries
//     on purpose.
//   - NIL IS ITS OWN KIND, distinct from "". Question.Answer's nil-versus-empty
//     distinction is load-bearing (`pending` is `answer is nil`), so it must
//     survive the projection.
//   - AN EMPTY SEQUENCE AND AN ABSENT ONE ARE THE SAME.
//   - A DICT IS A STRING-KEYED GO MAP, projected in ascending key order as a
//     list of name/value pairs rather than a JSON object, so the rendering is
//     stable however the map happened to be built.
//   - AN ENUM IS ITS VALUE, rendered from the Go named-string type.
//   - A SHAPE THE WALK CANNOT RENDER IS AN `unprojectable:` KIND rather than a
//     silent omission, so it can never compare equal to anything by accident.
//
// THE GOLDEN RENDERING is RenderPaths: one line per node, keyed by the node's
// full path from the root. A golden mismatch then names the field that moved
// (`pass[1].owned_by() bool true`) rather than a line of nested JSON whose
// owner is twenty lines up.
//
// The blank line below keeps this header out of package-doc position:
// reporoot.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package testutil

import (
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// --- the canonical shape --------------------------------------------------

// Node is one projected value, built directly by the reflective walk below and
// rendered for the golden tests by RenderPaths.
//
// Kind is the discriminator, so a nil where an empty string was expected reads
// as a kind change rather than as two values that happen to render differently.
type Node struct {
	// Kind is one of: nil, str, bool, int, float, seq, dict, struct, object,
	// or an "unprojectable:<reason>" marker.
	Kind string
	// Name is the declaring type's name, for struct and object only. Compared,
	// so a Question in a PullRequest's slot is a named failure.
	Name string
	// Scalar is the value's canonical text: the string itself for str, "true"/
	// "false" for bool, decimal digits for int, shortest round-trip text for float.
	Scalar string
	// Fields holds a struct's declared fields IN DECLARATION ORDER, or a dict's
	// entries IN ASCENDING KEY ORDER. One field for both because the rendering is
	// identical: an ordered list of named values.
	Fields []Field
	// Items holds a sequence's elements in order.
	Items []Node
	// Views holds the derived views of an object, by name, sorted. Sorted rather
	// than declaration-ordered because a property's declaration order is not
	// observable behaviour, unlike a struct field's.
	Views []Field
}

// Field is one named value inside a struct, a dict or a view set.
type Field struct {
	Name  string
	Value Node
}

// --- the golden rendering ------------------------------------------------

// RenderPaths renders node as text, one line per node in depth-first order,
// each line keyed by the node's full path from root:
//
//	<path> <kind>[ <detail>]
//
// A struct field appends `.name`, a view appends `.name()`, a dict entry appends
// `["key"]` (Go-quoted, so any key is unambiguous) and a sequence element
// appends `[i]`. The detail is the Go-quoted text for str, the canonical text
// for bool/int/float, the declaring type's name for struct/object, and the
// length for seq/dict; nil and unprojectable kinds carry none.
//
// A CONTAINER GETS ITS OWN LINE as well as its leaves, so an empty sequence or
// dict still appears, and a changed struct Name or length is still compared.
// Every line ends in a newline.
func RenderPaths(root string, node Node) string {
	var out strings.Builder
	renderPaths(&out, root, node)
	return out.String()
}

func renderPaths(out *strings.Builder, path string, node Node) {
	out.WriteString(path)
	out.WriteByte(' ')
	out.WriteString(node.Kind)
	switch node.Kind {
	case "str":
		out.WriteString(" " + strconv.Quote(node.Scalar))
	case "bool", "int", "float":
		out.WriteString(" " + node.Scalar)
	case "struct", "object":
		out.WriteString(" " + node.Name)
	case "seq":
		out.WriteString(" len=" + strconv.Itoa(len(node.Items)))
	case "dict":
		out.WriteString(" len=" + strconv.Itoa(len(node.Fields)))
	}
	out.WriteByte('\n')
	for i, item := range node.Items {
		renderPaths(out, path+"["+strconv.Itoa(i)+"]", item)
	}
	for _, field := range node.Fields {
		if node.Kind == "dict" {
			renderPaths(out, path+"["+strconv.Quote(field.Name)+"]", field.Value)
		} else {
			renderPaths(out, path+"."+field.Name, field.Value)
		}
	}
	for _, view := range node.Views {
		renderPaths(out, path+"."+view.Name+"()", view.Value)
	}
}

// --- the reflective walk -------------------------------------------------

// projectValue renders an arbitrary Go value into the canonical shape, walking
// exported struct fields by reflection.
//
// It does NOT project methods: ProjectWithViews does that, for the object under
// test only. A view's own result is projected with this, which is also what
// keeps the walk finite — Board.ForDomain returns a Board, and projecting that
// one's views again would not terminate.
//
// There is deliberately no exported wrapper for it: callers outside this
// package go through ProjectWithViews, and an exported field-only projection
// with no caller is surface a reader has to rule out rather than a seam
// anything uses.
func projectValue(rv reflect.Value) Node {
	if !rv.IsValid() {
		return Node{Kind: "nil"}
	}
	switch rv.Kind() {
	case reflect.Interface, reflect.Pointer:
		if rv.IsNil() {
			return Node{Kind: "nil"}
		}
		return projectValue(rv.Elem())
	case reflect.String:
		return Node{Kind: "str", Scalar: rv.String()}
	case reflect.Bool:
		return Node{Kind: "bool", Scalar: strconv.FormatBool(rv.Bool())}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return Node{Kind: "int", Scalar: strconv.FormatInt(rv.Int(), 10)}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return Node{Kind: "int", Scalar: strconv.FormatUint(rv.Uint(), 10)}
	case reflect.Float32, reflect.Float64:
		// Defensive: no model field is a float today. Go's shortest
		// round-trip text is stable for every finite value a fold could produce;
		// inf/nan deserve a look if a float field arrives here later.
		return Node{Kind: "float", Scalar: strconv.FormatFloat(rv.Float(), 'g', -1, 64)}
	case reflect.Slice, reflect.Array:
		items := make([]Node, 0, rv.Len())
		for i := range rv.Len() {
			items = append(items, projectValue(rv.Index(i)))
		}
		return Node{Kind: "seq", Items: items}
	case reflect.Struct:
		return projectStruct(rv)
	case reflect.Map:
		// A STRING-KEYED MAP IS A DICT, in ascending key order: iteration order
		// is randomized, so sorting is what makes the comparison stable. Any
		// other key type is refused rather than guessed at.
		if rv.Type().Key().Kind() != reflect.String {
			return Node{Kind: "unprojectable:go-map"}
		}
		keys := make([]string, 0, rv.Len())
		byName := make(map[string]reflect.Value, rv.Len())
		for _, key := range rv.MapKeys() {
			keys = append(keys, key.String())
			byName[key.String()] = key
		}
		sort.Strings(keys)
		fields := make([]Field, 0, len(keys))
		for _, k := range keys {
			fields = append(fields, Field{Name: k, Value: projectValue(rv.MapIndex(byName[k]))})
		}
		return Node{Kind: "dict", Fields: fields}
	default:
		return Node{Kind: "unprojectable:" + rv.Kind().String()}
	}
}

// projectStruct renders a struct by the declared-field walk.
func projectStruct(rv reflect.Value) Node {
	t := rv.Type()
	// time.Time has only unexported fields yet is a plain scalar instant: render
	// it as its UTC RFC 3339 text (the zero Time is 0001-01-01T00:00:00Z) rather
	// than reporting an opaque struct.
	if t == reflect.TypeOf(time.Time{}) {
		return Node{Kind: "str", Scalar: rv.Interface().(time.Time).UTC().Format(time.RFC3339Nano)}
	}
	fields := []Field{}
	for i := range t.NumField() {
		if !t.Field(i).IsExported() {
			continue
		}
		fields = append(fields, Field{
			Name:  GoSnake(t.Field(i).Name),
			Value: projectValue(rv.Field(i)),
		})
	}
	if len(fields) == 0 {
		// An opaque struct — every field unexported. Reported rather than rendered as an empty struct, which would
		// read the same as any other empty struct.
		return Node{Kind: "unprojectable:opaque-struct:" + t.Name()}
	}
	return Node{Kind: "struct", Name: t.Name(), Fields: fields}
}

// ProjectWithViews renders a value's declared fields AND every exported method
// it carries, which is what makes the comparison total over the derived views
// as well as the state.
//
// args supplies the argument for each single-string-argument view, keyed by the
// view's snake_case name (`owned_by`, `for_domain`, …) as GoSnake derives it. A view whose signature this cannot drive is rendered
// as an `unprojectable:` marker naming why, so it fails loudly rather than
// dropping out of the comparison — a view added later with a shape nobody
// declared an argument for must not go unchecked.
func ProjectWithViews(value any, args map[string]string) Node {
	rv := reflect.ValueOf(value)
	node := projectValue(rv)
	node.Kind = "object"
	node.Views = make([]Field, 0, rv.NumMethod())
	for i := range rv.Type().NumMethod() {
		name := GoSnake(rv.Type().Method(i).Name)
		method := rv.Method(i)
		node.Views = append(node.Views, Field{Name: name, Value: callView(method, name, args)})
	}
	sort.Slice(node.Views, func(i, j int) bool { return node.Views[i].Name < node.Views[j].Name })
	return node
}

func callView(method reflect.Value, name string, args map[string]string) Node {
	t := method.Type()
	if t.NumOut() != 1 {
		return Node{Kind: "unprojectable:view-returns-" + strconv.Itoa(t.NumOut()) + "-values"}
	}
	var in []reflect.Value
	switch {
	case t.NumIn() == 0:
	case t.NumIn() == 1 && t.In(0).Kind() == reflect.String:
		arg, declared := args[name]
		if !declared {
			return Node{Kind: "unprojectable:no-argument-declared-for-" + name}
		}
		in = []reflect.Value{reflect.ValueOf(arg).Convert(t.In(0))}
	default:
		return Node{Kind: "unprojectable:view-signature-" + t.String()}
	}
	return projectValue(method.Call(in)[0])
}

// GoSnake is the snake_case name of a Go identifier:
// CamelCase split at each capital that starts a new word, lower-cased, joined
// with "_".
//
// A CAPITAL STARTS A WORD when the character before it is not a capital
// ("HeadSha" -> head_sha) or the character after it is lower-case
// ("PRState" -> pr_state), which is what makes a run of capitals one segment:
// "HeadSHA" -> head_sha, "LastWorkerEventTS" -> last_worker_event_ts,
// "RunID" -> run_id, "PR" -> pr.
//
// It is derived rather than read from a tag — the model types deliberately
// carry none (nothing marshals them).
func GoSnake(name string) string {
	var out strings.Builder
	runes := []rune(name)
	for i, r := range runes {
		if unicode.IsUpper(r) && i > 0 {
			previousLower := !unicode.IsUpper(runes[i-1])
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if previousLower || nextLower {
				out.WriteRune('_')
			}
		}
		out.WriteRune(unicode.ToLower(r))
	}
	return out.String()
}
