package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func globFixture(t *testing.T) string {
	t.Helper()
	root := realTmp(t)
	for _, f := range []string{"a.md", ".hidden.md", "sub/b.md", "sub/.h2.md", "sub/deep/c.md"} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "sub", filepath.Join(root, "link"))
	mustSymlink(t, "missing", filepath.Join(root, "dangling"))
	return root
}

func TestGlob(t *testing.T) {
	root := globFixture(t)
	cases := []struct {
		pat  string
		want []string
	}{
		{"*.md", []string{".hidden.md", "a.md"}},
		{"**/*.md", []string{".hidden.md", "a.md", "sub/.h2.md", "sub/b.md", "sub/deep/c.md"}},
		{"**", []string{".", "emptydir", "sub", "sub/deep"}},
		{"*/", []string{"emptydir", "link", "sub"}},
		{"link/*.md", []string{"link/.h2.md", "link/b.md"}},
		{"sub/**/*.md", []string{"sub/.h2.md", "sub/b.md", "sub/deep/c.md"}},
		{"dangling", []string{"dangling"}},
		{"[a].md", []string{"a.md"}},
		{"?.md", []string{"a.md"}},
		{"**/**/c.md", []string{"sub/deep/c.md"}},
	}
	for _, c := range cases {
		got, err := Glob(root, c.pat)
		if err != nil {
			t.Errorf("%q: %v", c.pat, err)
			continue
		}
		rel := []string{}
		for _, g := range got {
			r, err := filepath.Rel(root, g)
			if err != nil {
				t.Fatal(err)
			}
			rel = append(rel, r)
		}
		if !reflect.DeepEqual(rel, c.want) {
			t.Errorf("Glob(%q) = %v want %v", c.pat, rel, c.want)
		}
	}
}

func TestGlobDotDot(t *testing.T) {
	root := globFixture(t)
	got, err := Glob(filepath.Join(root, "sub"), "../a.md")
	want := []string{filepath.Join(root, "a.md")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v,%v want %v", got, err, want)
	}
}

func TestGlobErrors(t *testing.T) {
	root := globFixture(t)
	cases := []struct {
		pat  string
		want error
	}{
		{"a[.md", filepath.ErrBadPattern},
		{"x/a**b", errBadDoubleStar},
		{"/abs/*.md", errAbsolutePattern},
		{"", errEmptyPattern}, {".", errEmptyPattern}, {"./", errEmptyPattern}, {"././", errEmptyPattern},
	}
	for _, c := range cases {
		if _, err := Glob(root, c.pat); !errors.Is(err, c.want) {
			t.Errorf("Glob(%q) err = %v want %v", c.pat, err, c.want)
		}
	}
}

func TestGlobBadRoot(t *testing.T) {
	root := globFixture(t)
	for _, r := range []string{filepath.Join(root, "nope"), filepath.Join(root, "a.md")} {
		got, err := Glob(r, "*")
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("Glob(%q) = %#v,%v want empty non-nil", r, got, err)
		}
	}
}

func TestGlobSkipsUnreadableDir(t *testing.T) {
	root := globFixture(t)
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	got, err := Glob(root, "**/*.md")
	if err != nil || len(got) != 5 {
		t.Errorf("got %v,%v want 5 matches and no error", got, err)
	}
}

func TestValidatePattern(t *testing.T) {
	for _, p := range []string{"docs/*.md", "**/x.md", "a/**"} {
		if err := ValidatePattern(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	if err := ValidatePattern("a**"); !errors.Is(err, errBadDoubleStar) {
		t.Errorf("a**: %v", err)
	}
	if err := ValidatePattern("["); !errors.Is(err, filepath.ErrBadPattern) {
		t.Errorf("[: %v", err)
	}
}
