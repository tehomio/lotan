package testutil

import (
	"reflect"
	"slices"
	"testing"
)

func fieldNames(n Node) []string {
	names := []string{}
	for _, f := range n.Fields {
		names = append(names, f.Name)
	}
	return names
}

func TestProjectStringKeyedMapIsAKeySortedDict(t *testing.T) {
	node := projectValue(reflect.ValueOf(map[string]int{"b": 2, "a": 1, "c": 3}))
	if node.Kind != "dict" {
		t.Fatalf("kind = %q, want dict", node.Kind)
	}
	if got := fieldNames(node); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("field names = %v, want [a b c]", got)
	}
	if node.Fields[1].Value.Scalar != "2" {
		t.Fatalf("b projected to %+v", node.Fields[1].Value)
	}
}

type renderFixture struct {
	Label   string
	Note    *string
	Tags    []string
	Empty   []int
	Counts  map[string]int
	Enabled bool
}

func (renderFixture) Shout(s string) string { return s + "!" }

// TestRenderPathsKeysEveryNodeByItsPath pins the golden rendering: one line per
// node, keyed by its full path, with containers, nil, quoted strings, dict keys
// and views each in their documented spelling.
func TestRenderPathsKeysEveryNodeByItsPath(t *testing.T) {
	value := renderFixture{
		Label:   "a \"b\"\nc",
		Tags:    []string{"x", "y"},
		Counts:  map[string]int{"z": 2, "a.b": 1},
		Enabled: true,
	}
	got := RenderPaths("pass[0]", ProjectWithViews(value, map[string]string{"shout": "hi"}))
	want := `pass[0] object renderFixture
pass[0].label str "a \"b\"\nc"
pass[0].note nil
pass[0].tags seq len=2
pass[0].tags[0] str "x"
pass[0].tags[1] str "y"
pass[0].empty seq len=0
pass[0].counts dict len=2
pass[0].counts["a.b"] int 1
pass[0].counts["z"] int 2
pass[0].enabled bool true
pass[0].shout() str "hi!"
`
	if got != want {
		t.Fatalf("RenderPaths:\n got:\n%s\nwant:\n%s", got, want)
	}
}
