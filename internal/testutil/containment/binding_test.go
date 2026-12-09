package containment

import (
	"strconv"
	"strings"
	"testing"
)

// TestScanModuleBindingPositionsAreNotUses pins bead tevel-m9zu6.80: a local
// that BINDS a name shared with a fake family's unexported helper is not a
// use of that helper, so the intra-package scan must not report it. The
// binding positions are a short variable declaration's left-hand side, a
// range clause's key and value under :=, a type switch's bound variable and
// a select case's received variable. A real reach on the right-hand side of
// any of them is still reported, and so is an assignment (=) that writes a
// fake's package-level variable, because that is a reach rather than a
// binding.
//
// Body READS of a shadowing local stay over-reported — every case below
// expects them — and that residual is stated on scanModule; it is out of this
// bead's scope.
func TestScanModuleBindingPositionsAreNotUses(t *testing.T) {
	const fakeGo = "package beads\n\n" +
		"type Fake struct{}\n\n" +
		"func hasPrefix(s string) bool { return s != \"\" }\n\n" +
		"func tabKey(i int) string { return \"\" }\n\n" +
		"var seen []string\n"

	cases := []struct {
		name string
		src  string   // internal/beads/beads.go
		want []string // "line:ref", nil = none
	}{
		{
			// Red if AssignStmt LHS under := is not excluded.
			name: "B1_short_var_decl_lhs_is_a_binding",
			src: "package beads\n\n" +
				"func f() int {\n" +
				"\thasPrefix := 1\n" +
				"\t_ = hasPrefix\n" +
				"\treturn 0\n" +
				"}\n",
			want: []string{"5:hasPrefix"}, // the body read (the stated residual), not the binding
		},
		{
			// Red if the multi-name := LHS is only partly excluded.
			name: "B2_multi_name_short_var_decl",
			src: "package beads\n\n" +
				"func f() (int, int) { return 1, 2 }\n\n" +
				"func g() {\n" +
				"\thasPrefix, tabKey := f()\n" +
				"\t_, _ = hasPrefix, tabKey\n" +
				"}\n",
			want: []string{"7:hasPrefix", "7:tabKey"},
		},
		{
			// Red if the exclusion swallows the right-hand side: a genuine
			// call of the fake's helper is still a reach.
			name: "B3_rhs_of_a_short_var_decl_is_still_a_reach",
			src: "package beads\n\n" +
				"func f() bool {\n" +
				"\tok := hasPrefix(\"x\")\n" +
				"\treturn ok\n" +
				"}\n",
			want: []string{"4:hasPrefix"},
		},
		{
			// Red if RangeStmt Key/Value under := are not excluded.
			name: "B4_range_key_and_value_are_bindings",
			src: "package beads\n\n" +
				"func f(xs []string) {\n" +
				"\tfor tabKey, hasPrefix := range xs {\n" +
				"\t\t_, _ = tabKey, hasPrefix\n" +
				"\t}\n" +
				"}\n",
			want: []string{"5:tabKey", "5:hasPrefix"},
		},
		{
			// Red if the range exclusion swallows the ranged expression.
			name: "B5_ranged_expression_is_still_a_reach",
			src: "package beads\n\n" +
				"func f() {\n" +
				"\tfor i, s := range seen {\n" +
				"\t\t_, _ = i, s\n" +
				"\t}\n" +
				"}\n",
			want: []string{"4:seen"},
		},
		{
			// Red if range key/value are excluded regardless of the token:
			// `for seen = range` WRITES the fake's package-level variable.
			name: "B6_range_assign_writes_a_fake_var_and_is_a_reach",
			src: "package beads\n\n" +
				"func f(m map[string]int) {\n" +
				"\tfor seen = range m {\n" +
				"\t}\n" +
				"}\n",
			want: []string{"4:seen"},
		},
		{
			// Red if the type switch's bound variable is not excluded.
			name: "B7_type_switch_binding",
			src: "package beads\n\n" +
				"func f(x any) {\n" +
				"\tswitch tabKey := x.(type) {\n" +
				"\tcase string:\n" +
				"\t\t_ = len(tabKey)\n" +
				"\t}\n" +
				"}\n",
			want: []string{"6:tabKey"},
		},
		{
			// Red if a select case's received variable is not excluded; it
			// is the same := AssignStmt shape as B1.
			name: "B8_select_receive_binding",
			src: "package beads\n\n" +
				"func f(ch chan int) {\n" +
				"\tselect {\n" +
				"\tcase tabKey := <-ch:\n" +
				"\t\t_ = tabKey\n" +
				"\t}\n" +
				"}\n",
			want: []string{"6:tabKey"},
		},
		{
			// Red if plain assignment (=) is excluded: writing the fake's
			// package-level variable is a reach.
			name: "B9_plain_assignment_is_still_a_reach",
			src: "package beads\n\n" +
				"func f() {\n" +
				"\tseen = nil\n" +
				"}\n",
			want: []string{"4:seen"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := familyModule(t, map[string]string{
				beadsFakePath:             fakeGo,
				"internal/beads/beads.go": tc.src,
			})
			requireFakeDiscovered(t, result.fakes, beadsFakePath)

			var got []string
			for _, v := range result.violations {
				if v.file != "internal/beads/beads.go" {
					t.Fatalf("unexpected violation outside the fixture: %+v", v)
				}
				got = append(got, strconv.Itoa(v.line)+":"+v.ref)
			}
			if g, w := strings.Join(got, " | "), strings.Join(tc.want, " | "); g != w {
				t.Fatalf("violations = [%s], want [%s]", g, w)
			}
		})
	}
}
