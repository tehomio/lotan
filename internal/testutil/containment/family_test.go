package containment

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// beadsFakePath is the base file of every synthetic module in this package's
// tests. It mirrors internal/beads/fake_containment_test.go's real-tree anchor
// of the same name; the synthetic modules only need a plausible fake.go path.
const beadsFakePath = "internal/beads/" + fakeFileName

// TestScanModuleFakeFamily proves the fake-family rule both ways: a fake.go
// plus its fake_*.go siblings are accepted as one fake, and everything that
// is not a family member is still flagged. It runs against synthetic
// fstest.MapFS modules, never against the real tree.
func TestScanModuleFakeFamily(t *testing.T) {
	const baseFakeGo = "package beads\n\n" +
		"type Fake struct{}\n\n" +
		"func (f *Fake) Ready() error { return nil }\n\n" +
		"func NewFake() *Fake { return &Fake{} }\n\n" +
		"func Bead(id string) string { return id }\n"

	cases := []struct {
		name       string
		files      map[string]string
		want       []string // "file:ref" in scanModule's sorted order; nil = none
		wantFamily []string // the internal/beads family's files, in order
	}{
		{
			// Red if isFakeFamilyFile accepts only fake.go.
			name: "F1_sibling_may_extend_and_name_its_family",
			files: map[string]string{
				"internal/beads/fake_store.go": "package beads\n\nfunc (f *Fake) Store() string { return Bead(\"x\") }\n",
			},
			want:       nil,
			wantFamily: []string{"internal/beads/fake.go", "internal/beads/fake_store.go"},
		},
		{
			// Red if the union drops sibling symbols.
			name: "F2_sibling_symbols_join_the_family",
			files: map[string]string{
				"internal/beads/fake_store.go": "package beads\n\n" +
					"func fakeSeed() *Fake { return NewFake() }\n\n" +
					"func NewSeeded() *Fake { return fakeSeed() }\n",
				"internal/beads/beads.go": "package beads\n\nvar seed = fakeSeed()\n",
				"cmd/shachar/main.go": "package main\n\n" +
					"import \"MODULE/internal/beads\"\n\n" +
					"var seeded = beads.NewSeeded()\n",
			},
			want:       []string{"cmd/shachar/main.go:beads.NewSeeded", "internal/beads/beads.go:fakeSeed"},
			wantFamily: []string{"internal/beads/fake.go", "internal/beads/fake_store.go"},
		},
		{
			// Red if *Fake receiver types are exempted (the rejected route).
			name: "F3_production_file_may_not_extend_the_fake",
			files: map[string]string{
				"internal/beads/beads.go": "package beads\n\nfunc (f *Fake) Extra() {}\n",
			},
			want:       []string{"internal/beads/beads.go:Fake"},
			wantFamily: []string{"internal/beads/fake.go"},
		},
		{
			// Red on a bare "fake" prefix.
			name: "F4_fakery_is_not_a_family_file",
			files: map[string]string{
				"internal/beads/fakery.go": "package beads\n\nfunc (f *Fake) Extra() {}\n",
			},
			want:       []string{"internal/beads/fakery.go:Fake"},
			wantFamily: []string{"internal/beads/fake.go"},
		},
		{
			// Red if the _test.go exclusion is dropped: the test file joins
			// the family and beads.go:OnlyInTests is reported.
			name: "F5_fake_prefixed_test_file_is_not_a_family_file",
			files: map[string]string{
				"internal/beads/fake_store_test.go": "package beads\n\nfunc OnlyInTests() {}\n",
				"internal/beads/beads.go":           "package beads\n\nvar probe = OnlyInTests\n",
			},
			want:       nil,
			wantFamily: []string{"internal/beads/fake.go"},
		},
		{
			// Red if fake_*.go is not discovered.
			name: "F6_family_file_in_package_main_is_flagged",
			files: map[string]string{
				"cmd/shachar/fake_cli.go": "package main\n\nfunc fakeCLI() {}\n",
			},
			want:       []string{"cmd/shachar/fake_cli.go:package main"},
			wantFamily: []string{"internal/beads/fake.go"},
		},
		{
			// Red if family files are skipped by NAME rather than by
			// membership, or if families are not keyed by directory.
			name: "F7_family_file_is_scanned_against_other_fakes",
			files: map[string]string{
				"internal/github/fake_store.go": "package github\n\n" +
					"import \"MODULE/internal/beads\"\n\n" +
					"var seed = beads.NewFake()\n",
			},
			want:       []string{"internal/github/fake_store.go:beads.NewFake"},
			wantFamily: []string{"internal/beads/fake.go"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"go.mod":      {Data: []byte("module " + modulePath + "\n\ngo 1.26\n")},
				beadsFakePath: {Data: []byte(baseFakeGo)},
			}
			replacer := strings.NewReplacer("MODULE", modulePath)
			for name, src := range tc.files {
				fsys[name] = &fstest.MapFile{Data: []byte(replacer.Replace(src))}
			}

			result := scanModule(t, fsys)

			// Fixture honesty: every non-test case file was really scanned,
			// and the internal/beads family is the one the case expects.
			for name := range tc.files {
				if strings.HasSuffix(name, "_test.go") {
					continue
				}
				if !slices.Contains(result.scanned, name) {
					t.Fatalf("fixture file %s was not scanned; scanned = %v", name, result.scanned)
				}
			}
			family := requireFakeDiscovered(t, result.fakes, beadsFakePath).files
			if !slices.Equal(family, tc.wantFamily) {
				t.Fatalf("internal/beads family = %v, want %v", family, tc.wantFamily)
			}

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

// TestScanModuleFakeFamilyForeignReceiver proves the RECEIVER rule both ways:
// a fake-family method on a type the family does not declare is reported at
// its declaration, and one on a type the family declares is not. It runs
// against synthetic fstest.MapFS modules, never against the real tree.
func TestScanModuleFakeFamilyForeignReceiver(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  []string // "file:ref" in scanModule's sorted order; nil = none
	}{
		{
			// Red if the RECEIVER rule is absent.
			name: "R1_bead_shape",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r Registry) dryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry struct{}\n\nvar live = Registry{}.dryRun()\n",
			},
			want: []string{"internal/github/fake.go:Registry.dryRun"},
		},
		{
			// Red if StarExpr is not unwrapped.
			name: "R2_pointer_receiver",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r *Registry) dryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry struct{}\n\nvar live = (&Registry{}).dryRun()\n",
			},
			want: []string{"internal/github/fake.go:Registry.dryRun"},
		},
		{
			// Red if ParenExpr is not unwrapped.
			name: "R3_parenthesized_receiver",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r (*Registry)) dryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry struct{}\n\nvar live = (&Registry{}).dryRun()\n",
			},
			want: []string{"internal/github/fake.go:Registry.dryRun"},
		},
		{
			// Red if IndexExpr is not unwrapped.
			name: "R4_generic_receiver",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r Registry[T]) dryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry[T any] struct{}\n",
			},
			want: []string{"internal/github/fake.go:Registry.dryRun"},
		},
		{
			// Red if IndexListExpr is not unwrapped.
			name: "R5_multi_param_generic_receiver",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r *Registry[K, V]) dryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry[K comparable, V any] struct{}\n",
			},
			want: []string{"internal/github/fake.go:Registry.dryRun"},
		},
		{
			// Red if the RECEIVER rule is absent; it also shows no call site is reported.
			name: "R6_exported_method_reached_cross_package",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n\nfunc (r Registry) DryRun() *Fake { return NewFake() }\n",
				"internal/github/github.go": "package github\n\ntype Registry struct{}\n",
				"cmd/shachar/main.go":       "package main\n\nimport \"MODULE/internal/github\"\n\nvar live = github.Registry{}.DryRun()\n",
			},
			want: []string{"internal/github/fake.go:Registry.DryRun"},
		},
		{
			// Red if only fake.go's methods are judged.
			name: "R7_method_in_sibling_family_file",
			files: map[string]string{
				"internal/github/fake.go":       "package github\n\ntype Fake struct{}\n",
				"internal/github/fake_store.go": "package github\n\nfunc (r Registry) seed() {}\n",
				"internal/github/github.go":     "package github\n\ntype Registry struct{}\n",
			},
			want: []string{"internal/github/fake_store.go:Registry.seed"},
		},
		{
			// Red if declared types are judged per member, not unioned.
			name: "R8_receiver_declared_in_sibling_family_file",
			files: map[string]string{
				"internal/github/fake.go":       "package github\n\nfunc (s *store) put() {}\n",
				"internal/github/fake_store.go": "package github\n\ntype store struct{}\n",
			},
			want: nil,
		},
		{
			// Red if a generic receiver is not resolved to its base name.
			name: "R9_generic_receiver_declared_in_family",
			files: map[string]string{
				"internal/github/fake.go": "package github\n\ntype Fake[T any] struct{}\n\ntype pair[K comparable, V any] struct{}\n\nfunc (f *Fake[T]) Ready() {}\n\nfunc (p pair[K, V]) get() {}\n",
			},
			want: nil,
		},
		{
			// Red if an alias counts as a declared type.
			name: "R10_alias_receiver_is_not_family_declared",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Fake struct{}\n\ntype view = Registry\n\nfunc (v view) dryRun() {}\n",
				"internal/github/github.go": "package github\n\ntype Registry struct{}\n",
			},
			want: []string{"internal/github/fake.go:view.dryRun"},
		},
		{
			// Red if the rule matched method NAMES instead of fake-family declarations (D4's method half).
			name: "R11_interface_named_method_on_real_implementation",
			files: map[string]string{
				"internal/github/fake.go":   "package github\n\ntype Client interface{ Ready() error }\n\ntype Fake struct{}\n\nfunc (f *Fake) Ready() error { return nil }\n\nvar _ Client = (*Fake)(nil)\n",
				"internal/github/github.go": "package github\n\ntype client struct{}\n\nfunc (c *client) Ready() error { return nil }\n\nvar ready = (&client{}).Ready()\n",
			},
			want: nil,
		},
		{
			// Red if violations are ordered by method name rather than by file then line.
			name: "R12_two_foreign_methods_out_of_name_order_across_members",
			files: map[string]string{
				"internal/github/fake.go":       "package github\n\ntype Fake struct{}\n\nfunc (r Registry) zeta() {}\n\nfunc (r Registry) alpha() {}\n",
				"internal/github/fake_store.go": "package github\n\nfunc (r Registry) seed() {}\n",
				"internal/github/github.go":     "package github\n\ntype Registry struct{}\n",
			},
			want: []string{
				"internal/github/fake.go:Registry.zeta",
				"internal/github/fake.go:Registry.alpha",
				"internal/github/fake_store.go:Registry.seed",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := familyModule(t, tc.files)

			for name := range tc.files {
				if strings.HasSuffix(name, "_test.go") {
					continue
				}
				if !slices.Contains(result.scanned, name) {
					t.Fatalf("fixture file %s was not scanned; scanned = %v", name, result.scanned)
				}
			}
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

// TestScanModuleFakeFamilyForeignReceiverWhy pins the receiver violation's
// why text for a two-member family, including the family label.
//
// Red if the why names only one member file, or drops the label.
func TestScanModuleFakeFamilyForeignReceiverWhy(t *testing.T) {
	result := familyModule(t, map[string]string{
		"internal/github/fake.go":       "package github\n\ntype Fake struct{}\n",
		"internal/github/fake_store.go": "package github\n\nfunc (r Registry) seed() {}\n",
		"internal/github/github.go":     "package github\n\ntype Registry struct{}\n",
	})
	if len(result.violations) != 1 {
		t.Fatalf("violations = %+v, want exactly one", result.violations)
	}
	want := "declares a method on Registry, a type " +
		"internal/github/fake.go + internal/github/fake_store.go" +
		" does not declare; it joins Registry's method set in every non-test build, " +
		"where a caller reaches it without naming a fake symbol"
	if got := result.violations[0].why; got != want {
		t.Fatalf("why = %q\nwant %q", got, want)
	}
}

// familyModule builds a synthetic module from files (see familyFS) and
// scans it.
func familyModule(t *testing.T, files map[string]string) scanResult {
	t.Helper()
	return scanModule(t, familyFS(files))
}

// familyFS builds a synthetic module from files, with "MODULE" in any source
// replaced by modulePath.
func familyFS(files map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		"go.mod": {Data: []byte("module " + modulePath + "\n\ngo 1.26\n")},
	}
	replacer := strings.NewReplacer("MODULE", modulePath)
	for name, src := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(replacer.Replace(src))}
	}
	return fsys
}

// TestScanModuleFakeFamilyEmptiness pins that the empty-symbols filter runs
// on the family UNION, after every member has been added, never per file.
func TestScanModuleFakeFamilyEmptiness(t *testing.T) {
	t.Run("a family empty in both halves is not registered", func(t *testing.T) {
		// Red if a family is registered without a symbol to match: every
		// name here is a method. Also red if the RECEIVER loop moves after
		// DeleteFunc.
		result := familyModule(t, map[string]string{
			"internal/github/fake.go":       "package github\n\nfunc (f *Client) Ready() {}\n",
			"internal/github/fake_store.go": "package github\n\nfunc (f *Client) Store() {}\n",
			"internal/github/github.go":     "package github\n\ntype Client struct{}\n",
		})
		if len(result.fakes) != 0 {
			t.Fatalf("fakes = %v, want none: a family declaring only methods has nothing to match", result.fakes)
		}
		var got []string
		for _, v := range result.violations {
			got = append(got, v.file+":"+v.ref)
		}
		want := []string{"internal/github/fake.go:Client.Ready", "internal/github/fake_store.go:Client.Store"}
		if !slices.Equal(got, want) {
			t.Fatalf("violations = %v, want %v", got, want)
		}
	})

	t.Run("an empty fake.go is kept when a sibling declares a symbol", func(t *testing.T) {
		// Red if emptiness is judged per member: fake.go alone declares
		// nothing, so a per-file filter would drop it from the family
		// (or drop the family) and the sibling's helper would go unguarded.
		result := familyModule(t, map[string]string{
			"internal/github/fake.go":       "package github\n",
			"internal/github/fake_store.go": "package github\n\nfunc seedStore() {}\n",
			"internal/github/github.go":     "package github\n\ntype Client struct{}\n\nvar probe = seedStore\n",
		})
		family := requireFakeDiscovered(t, result.fakes, "internal/github/fake.go")
		want := []string{"internal/github/fake.go", "internal/github/fake_store.go"}
		if !slices.Equal(family.files, want) {
			t.Fatalf("family = %v, want %v", family.files, want)
		}
		if len(result.violations) != 1 || result.violations[0].file != "internal/github/github.go" ||
			result.violations[0].ref != "seedStore" {
			t.Fatalf("violations = %+v, want exactly internal/github/github.go:seedStore", result.violations)
		}
	})
}

// TestScanModuleFakeFamilyViolationNamesTheFamily pins the text a reader
// actually sees: a violation of a sibling-declared symbol names the WHOLE
// family (label()), member files joined by " + " in sorted order, in both the
// intra-package and the cross-package why.
func TestScanModuleFakeFamilyViolationNamesTheFamily(t *testing.T) {
	result := familyModule(t, map[string]string{
		beadsFakePath: "package beads\n\ntype Fake struct{}\n",
		"internal/beads/fake_store.go": "package beads\n\n" +
			"func fakeSeed() *Fake { return &Fake{} }\n\n" +
			"func NewSeeded() *Fake { return fakeSeed() }\n",
		"internal/beads/beads.go": "package beads\n\nvar seed = fakeSeed()\n",
		"cmd/shachar/main.go": "package main\n\n" +
			"import \"MODULE/internal/beads\"\n\n" +
			"var seeded = beads.NewSeeded()\n",
	})

	const label = "internal/beads/fake.go + internal/beads/fake_store.go"
	want := []violation{
		{
			file: "cmd/shachar/main.go", line: 5, ref: "beads.NewSeeded",
			why: "names " + label + "'s NewSeeded from a non-test file",
			fix: containmentFix,
		},
		{
			file: "internal/beads/beads.go", line: 3, ref: "fakeSeed",
			why: "names " + label + "'s fakeSeed from a non-test file in its own package",
			fix: intraPackageFix,
		},
	}
	if !slices.Equal(result.violations, want) {
		t.Fatalf("violations =\n%+v\nwant\n%+v", result.violations, want)
	}
}

// TestScanModuleFullRecordForEveryOtherViolationKind pins the whole violation
// record (file, line, ref, why, fix) for the four kinds the test above does
// not reach: the declaration-site package clause, the dot import, the
// test-only import, and the foreign-receiver method. The table tests compare
// file:ref alone, so without this a wrong line, a blanked why, or a fix
// naming the wrong remedy stays green.
func TestScanModuleFullRecordForEveryOtherViolationKind(t *testing.T) {
	result := familyModule(t, map[string]string{
		beadsFakePath:         "package beads\n\ntype Fake struct{}\n",
		"cmd/shachar/fake.go": "package main\n\nfunc fakeCLI() {}\n",
		"internal/helper/helper.go": "// Package helper is test support.\n//\n" +
			testOnlyMarker + "\npackage helper\n",
		"internal/github/github.go": "package github\n\n" +
			"import (\n" +
			"\t. \"MODULE/internal/beads\"\n" +
			"\t\"MODULE/internal/helper\"\n" +
			")\n\n" +
			"var _ = helper.X\n\n" +
			"var _ = Fake{}\n",
		"internal/zellij/fake.go":   "package zellij\n\nfunc (r *Registry) dryRun() int { return 0 }\n",
		"internal/zellij/zellij.go": "package zellij\n\ntype Registry struct{}\n",
	})

	want := []violation{
		{
			file: "cmd/shachar/fake.go", line: 1, ref: "package main",
			why: "declares a fake in a package nothing can import, where a _test.go would serve; " +
				fakeFileName + " is only justified where a sibling package's tests must import the double",
			fix: declarationSiteFix,
		},
		{
			file: "internal/github/github.go", line: 4, ref: ". " + modulePath + "/internal/beads",
			why: "dot-imports the package declaring " + beadsFakePath +
				"; the guard cannot resolve its symbols through a dot-import",
			fix: containmentFix,
		},
		{
			file: "internal/github/github.go", line: 5, ref: modulePath + "/internal/helper",
			why: "imports internal/helper, a package declared test-only by " + testOnlyMarker +
				" in internal/helper/helper.go, from a non-test file",
			fix: testOnlyFix,
		},
		{
			file: "internal/zellij/fake.go", line: 3, ref: "Registry.dryRun",
			why: "declares a method on Registry, a type internal/zellij/fake.go does not declare; " +
				"it joins Registry's method set in every non-test build, where a caller reaches it without naming a fake symbol",
			fix: receiverFix,
		},
	}
	if !slices.Equal(result.violations, want) {
		t.Fatalf("violations =\n%+v\nwant\n%+v", result.violations, want)
	}
}

// TestScanModuleFakeFamilyPackageNameIsNotDirName pins pkgName through a
// sibling-declared symbol: the directory is hyphenated, so the unaliased
// qualifier is the package clause, never path.Base(dir). Red if pkgName is
// guessed from the directory, or taken from a member that does not carry the
// sibling's symbols.
func TestScanModuleFakeFamilyPackageNameIsNotDirName(t *testing.T) {
	result := familyModule(t, map[string]string{
		"internal/multi-plex/fake.go":       "package multiplex\n\ntype Fake struct{}\n",
		"internal/multi-plex/fake_store.go": "package multiplex\n\nfunc NewStore() *Fake { return &Fake{} }\n",
		"cmd/shachar/main.go": "package main\n\n" +
			"import \"MODULE/internal/multi-plex\"\n\n" +
			"var store = multiplex.NewStore()\n",
	})

	family := requireFakeDiscovered(t, result.fakes, "internal/multi-plex/fake_store.go")
	if family.pkgName != "multiplex" {
		t.Fatalf("pkgName = %q, want %q (the package clause, not the directory)", family.pkgName, "multiplex")
	}
	var got []string
	for _, v := range result.violations {
		got = append(got, v.file+":"+v.ref)
	}
	if w := []string{"cmd/shachar/main.go:multiplex.NewStore"}; !slices.Equal(got, w) {
		t.Fatalf("violations = %v, want %v", got, w)
	}
}

// TestScanModuleRejectsInitInAFakeFamily pins the NO INIT rule field by
// field: a package-level init() in fake.go or in a fake_*.go sibling is a
// violation of its own, even though nothing outside the family names a fake
// symbol — that is exactly the reach the containment scans cannot see. Red
// if the rule is dropped, if it reaches only fake.go, if it reports a method
// named init, or if it reaches an init() in a non-fake file.
func TestScanModuleRejectsInitInAFakeFamily(t *testing.T) {
	result := familyModule(t, map[string]string{
		beadsFakePath: "package beads\n\ntype Fake struct{}\n\n" +
			"func (f *Fake) init() {}\n\n" +
			"func init() { wired = true }\n",
		"internal/beads/fake_store.go": "package beads\n\nfunc init() { wired = true }\n",
		"internal/beads/beads.go":      "package beads\n\nvar wired bool\n\nfunc init() { wired = false }\n",
	})

	why := "declares a package-level init() in a fake family, which runs in every build linking the package and can wire the double into non-test code without naming a fake symbol"
	want := []violation{
		{file: beadsFakePath, line: 7, ref: "func init", why: why, fix: initFix},
		{file: "internal/beads/fake_store.go", line: 3, ref: "func init", why: why, fix: initFix},
	}
	if !slices.Equal(result.violations, want) {
		t.Fatalf("violations =\n%+v\nwant\n%+v", result.violations, want)
	}
}
