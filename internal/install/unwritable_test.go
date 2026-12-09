package install

import (
	"os"
	"reflect"
	"testing"
)

// TestUnwritableMatchesWhatInstallRefuses pins which judged assets Unwritable calls
// certain refusals, and that its Modified cases are exactly what Install refuses.
// Mutations: dropping any disjunct, or either State check (the detail checked under
// the other state), turns a row red.
func TestUnwritableMatchesWhatInstallRefuses(t *testing.T) {
	for _, tc := range []struct {
		a    Asset
		want bool
	}{
		{Asset{State: Modified}, false},
		{Asset{State: Modified, Detail: detailNotRegular}, true},
		{Asset{State: Modified, Detail: detailSymlinkInPath}, true},
		{Asset{State: Missing, Detail: detailNotDirInPath}, true},
		{Asset{State: Missing, Detail: detailHarnessUnresolved}, true},
		{Asset{State: Missing}, false},
		{Asset{State: Missing, Detail: detailNotRegular}, false},
		{Asset{State: Missing, Detail: detailSymlinkInPath}, false},
		{Asset{State: Modified, Detail: detailNotDirInPath}, false},
		{Asset{State: Modified, Detail: detailHarnessUnresolved}, false},
		{Asset{State: Unexpected, Detail: "not a directory"}, false},
		{Asset{State: Unexpected, Detail: detailNotDirInPath}, false},
		{Asset{State: Unexpected, Detail: detailHarnessUnresolved}, false},
		{Asset{State: Unexpected, Detail: detailNotRegular}, false},
		{Asset{State: Unexpected, Detail: "symlink"}, false},
		{Asset{State: Matches}, false},
	} {
		if got := Unwritable(tc.a); got != tc.want {
			t.Errorf("Unwritable(%+v) = %v, want %v", tc.a, got, tc.want)
		}
	}

	tg, entries := newInstall(t)
	// A directory where a payload file belongs, and a symlinked directory above others.
	leaf := entryAt(t, entries, ".shachar/")[0].Path
	if err := os.Remove(tg.Path(leaf)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(leaf), 0o755); err != nil {
		t.Fatal(err)
	}
	skills := tg.Path(".shachar/skills")
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), skills); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	before := map[string]bool{}
	for _, a := range rep.Assets {
		if Unwritable(a) {
			before[a.Path] = true
		}
	}
	r, err := Install(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string]bool{}
	for _, f := range r.Refused {
		refused[f.Path] = true
	}
	if len(before) < 2 || !reflect.DeepEqual(before, refused) {
		t.Fatalf("Unwritable paths %v != Install refusals %v", before, refused)
	}
}

// TestUnwritableAgreesWithReconcile pins that, for every payload entry, Unwritable is
// true exactly when Reconcile refuses it, with a non-regular leaf, a symlinked directory,
// a regular file in a directory position and an unresolved harness directory all present.
// Mutation: removing any one Unwritable disjunct turns it red (and the vacuity guard
// names the detail).
func TestUnwritableAgreesWithReconcile(t *testing.T) {
	tg, entries := newInstall(t)
	if err := os.RemoveAll(tg.Path(".beads/formulas")); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(".beads/formulas"), []byte("file"))
	tg.Harness = HarnessDirs{}
	leaf := firstUnder(t, entries, ".shachar/personas/")
	if err := os.Remove(tg.Path(leaf.Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(leaf.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	movedBehindLink(t, tg.Path(".shachar/skills"), "skills")
	before := mustVerify(t, tg, entries)
	rep := mustReconcile(t, tg, entries)
	refused := map[string]bool{}
	for _, f := range rep.Refused {
		refused[f.Path] = true
	}
	byPath := map[string]bool{}
	for _, e := range entries {
		byPath[e.Path] = true
	}
	seen := map[string]bool{}
	for _, a := range before.Assets {
		if !byPath[a.Path] {
			continue
		}
		if Unwritable(a) {
			seen[a.Detail] = true
		}
		if got := Unwritable(a); got != refused[a.Path] {
			t.Errorf("%+v: Unwritable %v, refused %v", a, got, refused[a.Path])
		}
	}
	for _, d := range []string{"not a regular file", "symlink in path", "not a directory in path", "harness directory not resolved"} {
		if !seen[d] {
			t.Errorf("fixture vacuous: no Unwritable asset with detail %q", d)
		}
	}
}
