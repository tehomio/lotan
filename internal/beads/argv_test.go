package beads

import (
	"reflect"
	"testing"
)

// beadArgv is the one place the argv discipline lives: flags first, then a
// "--" terminator, then every positional, so a hyphen-leading bead id or note
// text never reaches bd's flag parser. The CLI tests pin each method's
// resulting argv; this pins the builder's own shape.
func TestBeadArgvPutsEveryPositionalAfterTheTerminator(t *testing.T) {
	tests := []struct {
		name        string
		sub         string
		flags       []string
		positionals []string
		want        []string
	}{
		{name: "flags and one positional", sub: "update", flags: []string{"--claim"}, positionals: []string{"tevel-x"},
			want: []string{"update", "--claim", "--", "tevel-x"}},
		{name: "hyphen-leading positionals stay positional", sub: "note", positionals: []string{"-abc", "--force"},
			want: []string{"note", "--", "-abc", "--force"}},
		{name: "a literal terminator as a positional", sub: "note", positionals: []string{"tevel-x", "--"},
			want: []string{"note", "--", "tevel-x", "--"}},
		{name: "no positionals, no terminator", sub: "ready", flags: []string{"--json", "--limit", "0"},
			want: []string{"ready", "--json", "--limit", "0"}},
		{name: "bare subcommand", sub: "list", want: []string{"list"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := beadArgv(tc.sub, tc.flags, tc.positionals...).words
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("beadArgv(%q, %q, %q) = %q, want %q", tc.sub, tc.flags, tc.positionals, got, tc.want)
			}
		})
	}
}

// The builder must copy its inputs: a caller reusing its flags slice after
// the call must not be able to rewrite an argv already built from it.
func TestBeadArgvDoesNotAliasItsFlags(t *testing.T) {
	flags := []string{"--status", "open"}
	got := beadArgv("update", flags, "tevel-x")
	flags[1] = "closed"
	want := []string{"update", "--status", "open", "--", "tevel-x"}
	if !reflect.DeepEqual(got.words, want) {
		t.Errorf("words = %q, want %q", got.words, want)
	}
}
