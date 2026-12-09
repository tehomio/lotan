package containment

import (
	"strings"
	"testing"
)

// TestScanModuleAssertionExemptsItsInterfaceType pins the LEFT-hand side of
// the compile-time assertion exemption (bead tevel-m9zu6.63). When a fake.go
// declares the interface as well as the double, the bare interface name in
// var _ Iface = (*Fake)(nil) is a fake symbol too, and the assertion must stay
// exempt as a whole — while every narrowing condition exemptNodes documents
// still holds for the type, exactly as it does for the value. It runs against
// synthetic fstest.MapFS modules, never against the real tree.
func TestScanModuleAssertionExemptsItsInterfaceType(t *testing.T) {
	const ifaceFakeGo = "package beads\n\n" +
		"type Client interface{ Ready() error }\n\n" +
		"type Fake struct{}\n\n" +
		"func (f *Fake) Ready() error { return nil }\n\n" +
		"func NewFake() *Fake { return &Fake{} }\n"

	cases := []struct {
		name  string
		files map[string]string
		want  []string // "file:ref" in scanModule's sorted order; nil = none
	}{
		{
			// Red if exemptNodes covers only the right-hand side.
			name: "A1_intra_package_assertion_on_a_fake_declared_interface",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar _ Client = (*Fake)(nil)\n",
			},
		},
		{
			// The grouped block is the shape the real tree uses.
			name: "A2_grouped_var_block",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar (\n\t_ Client = (*Fake)(nil)\n)\n",
			},
		},
		{
			// Red if the type is exempted only as a bare identifier: across
			// a package boundary the type is a qualified selector.
			name: "A3_cross_package_assertion",
			files: map[string]string{
				"internal/github/github.go": "package github\n\n" +
					"import \"MODULE/internal/beads\"\n\n" +
					"var _ beads.Client = (*beads.Fake)(nil)\n",
			},
		},
		{
			// Red if the type is exempted whatever the value: a constructor
			// call is not the assertion shape, so neither side is exempt.
			name: "A4_constructor_value_exempts_neither_side",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar _ Client = NewFake()\n",
			},
			want: []string{"internal/beads/beads.go:Client", "internal/beads/beads.go:NewFake"},
		},
		{
			// Red if one typed-nil value exempts a type shared with a
			// constructor call in the same spec.
			name: "A5_mixed_values_keep_the_type_reported",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar _, _ Client = (*Fake)(nil), NewFake()\n",
			},
			want: []string{"internal/beads/beads.go:Client", "internal/beads/beads.go:NewFake"},
		},
		{
			// Red if the blank-name condition is dropped for the type.
			name: "A6_named_var_is_not_exempt",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar probe Client = (*Fake)(nil)\n",
			},
			want: []string{"internal/beads/beads.go:Client", "internal/beads/beads.go:Fake"},
		},
		{
			// Red if the widening reached a value-less blank var: it holds
			// no assertion at all.
			name: "A7_blank_var_without_a_value_is_not_exempt",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nvar _ Client\n",
			},
			want: []string{"internal/beads/beads.go:Client"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{beadsFakePath: ifaceFakeGo}
			for name, src := range tc.files {
				files[name] = src
			}
			result := familyModule(t, files)
			requireFakeSymbols(t, result.fakes, beadsFakePath, "Client", "Fake", "NewFake")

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
