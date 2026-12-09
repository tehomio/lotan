package containment

import (
	"strings"
	"testing"
)

// TestScanModuleCompositeLiteralKeys pins how the intra-package scan treats a
// fake symbol in COMPOSITE-LITERAL KEY position (bead tevel-m9zu6.79). Go
// overloads that position: in a struct literal the key is a field name and
// is not a use, while in a map, array or slice literal the key is an ordinary
// expression and is a use. excludedIdents tells the two apart syntactically,
// by the literal's type as written. It runs against synthetic fstest.MapFS
// modules, never against the real tree.
func TestScanModuleCompositeLiteralKeys(t *testing.T) {
	const keysFakeGo = "package beads\n\n" +
		"type Fake struct{}\n\n" +
		"const fakeSlot = 3\n\n" +
		"func Bead(id string) string { return id }\n"

	cases := []struct {
		name  string
		files map[string]string
		want  []string // "file:ref" in scanModule's sorted order; nil = none
	}{
		{
			// The shape the bead reported: red while every key is excluded.
			name: "K1_map_literal_key_is_a_use",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar slots = map[int]string{fakeSlot: \"x\"}\n",
			},
			want: []string{"internal/beads/beads.go:fakeSlot"},
		},
		{
			// The exported half is missed the same way.
			name: "K2_exported_map_key_is_a_use",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar byName = map[string]int{Bead: 1}\n",
			},
			want: []string{"internal/beads/beads.go:Bead"},
		},
		{
			// An array or slice key is an index expression.
			name: "K3_array_and_slice_keys_are_uses",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\n" +
					"var arr = [...]string{fakeSlot: \"x\"}\n\n" +
					"var sl = []string{fakeSlot: \"y\"}\n",
			},
			want: []string{"internal/beads/beads.go:fakeSlot", "internal/beads/beads.go:fakeSlot"},
		},
		{
			// An elided inner literal takes its type from the outer one, so
			// its keys are uses when that element type is a map.
			name: "K4_elided_inner_map_literal_key_is_a_use",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar nested = []map[int]string{{fakeSlot: \"x\"}}\n",
			},
			want: []string{"internal/beads/beads.go:fakeSlot"},
		},
		{
			// Red if the key exclusion is dropped wholesale: a struct field
			// named like a fake symbol is a field name, not a use — both in
			// a named struct literal and in an anonymous one.
			name: "K5_struct_literal_field_key_is_not_a_use",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\n" +
					"type row struct{ Bead string }\n\n" +
					"var named = row{Bead: \"x\"}\n\n" +
					"var anon = struct{ Bead string }{Bead: \"y\"}\n\n" +
					"var rows = []row{{Bead: \"z\"}}\n\n" +
					"var byKey = map[string]row{\"k\": {Bead: \"w\"}}\n",
			},
		},
		{
			// A named type is not resolved: its key stays excluded whatever
			// the type turns out to be — the documented residual.
			name: "K6_named_map_type_key_is_the_residual",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\n" +
					"type slotNames map[int]string\n\n" +
					"var slots = slotNames{fakeSlot: \"x\"}\n",
			},
		},
		{
			// The VALUE side was always scanned; pinned so the key change
			// cannot regress it.
			name: "K7_struct_literal_value_is_a_use",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\n" +
					"type row struct{ n int }\n\n" +
					"var r = row{n: fakeSlot}\n",
			},
			want: []string{"internal/beads/beads.go:fakeSlot"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{beadsFakePath: keysFakeGo}
			for name, src := range tc.files {
				files[name] = src
			}
			result := familyModule(t, files)
			requireFakeSymbols(t, result.fakes, beadsFakePath, "Bead", "Fake")
			requireFakeUnexportedSymbols(t, result.fakes, beadsFakePath, "fakeSlot")

			var got []string
			for _, v := range result.violations {
				got = append(got, v.file+":"+v.ref)
			}
			if g, w := strings.Join(got, " | "), strings.Join(tc.want, " | "); g != w {
				t.Fatalf("violations = [%s], want [%s]", g, w)
			}
		})
	}
}
