package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// miniTree writes a tree covering every root, restricted to the test's needs.
func miniTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, r := range Roots {
		switch {
		case strings.HasSuffix(r, ".toml"):
			writeFile(t, root, r, "k = 1\n")
		case r == FormulasRoot:
			writeFile(t, root, r+"/lotan-seed.formula.toml", "seed "+r)
		default:
			writeFile(t, root, r+"/seed.md", "seed "+r)
		}
	}
	writeFile(t, root, ".lotan/skills/lotan-b.md", "b")
	writeFile(t, root, ".lotan/skills/a.md", "a")
	writeFile(t, root, ".lotan/scripts/__pycache__/x.pyc", "junk")
	writeFile(t, root, ".lotan/scripts/.venv/lib.py", "junk")
	return root
}

func assertSingleFileEntry(t *testing.T, entries []Entry, file, content string) {
	t.Helper()
	if len(entries) != 1 || entries[0].Path != file || !bytes.Equal(entries[0].Content, []byte(content)) {
		t.Fatalf("got %+v, want %q with bytes %q", entries, file, content)
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#The payload carries the default tier ladder
func TestCollectCopiesSyntheticFileRootBytes(t *testing.T) {
	oldRoots := Roots
	t.Cleanup(func() { Roots = oldRoots })
	const file = "fixtures/default.toml"
	Roots = []string{file}
	if !IsFileRoot(file) || IsFileRoot("fixtures/directory") {
		t.Fatal("file root classification is incorrect")
	}
	root := t.TempDir()
	for _, content := range []string{"first\n", "second\n"} {
		writeFile(t, root, file, content)
		entries, err := Collect(root)
		if err != nil {
			t.Fatal(err)
		}
		assertSingleFileEntry(t, entries, file, content)
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(file))); err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(root); err == nil || !strings.Contains(err.Error(), `payload root "fixtures/default.toml" is missing`) {
		t.Fatalf("want missing root error, got %v", err)
	}
}

func TestCollectSortsAcrossRootsAndSkipsToolCaches(t *testing.T) {
	entries, err := Collect(miniTree(t))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i, e := range entries {
		paths = append(paths, e.Path)
		if i > 0 && entries[i-1].Path >= e.Path {
			t.Fatalf("not strictly sorted: %q then %q", entries[i-1].Path, e.Path)
		}
		if strings.Contains(e.Path, "__pycache__") || strings.Contains(e.Path, ".venv") {
			t.Fatalf("tool cache bundled: %s", e.Path)
		}
	}
	for _, want := range []string{".lotan/skills/lotan-b.md", ".lotan/skills/a.md", ".lotan/adapters/adapter.toml"} {
		found := false
		for _, p := range paths {
			found = found || p == want
		}
		if !found {
			t.Fatalf("missing %s in %v", want, paths)
		}
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Skill `evals/` and `tests/` directories are excluded from the bundled payload and install verification
func TestCollectExcludesSkillEvalsAndTestsButBundlesReferences(t *testing.T) {
	root := miniTree(t)
	for _, rel := range []string{
		".lotan/skills/x/references/guide.md",
		".lotan/skills/x/SKILL.md",
		".lotan/skills/evals/notes.md", // a package named evals is not an evals dir
		".lotan/skills/x/evals/evals.json",
		".lotan/skills/x/evals/fixtures/bin/lotan",
		".lotan/skills/x/tests/test_grader.py",
		".lotan/workflows/w/evals/evals.json",
		".lotan/workflows/w/tests/test_a.py",
		".lotan/workflows/w/references/r.md",
	} {
		writeFile(t, root, rel, "x")
	}
	entries, err := Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Path] = true
	}
	for _, want := range []string{
		".lotan/skills/x/references/guide.md", ".lotan/skills/x/SKILL.md",
		".lotan/skills/evals/notes.md", ".lotan/workflows/w/references/r.md",
	} {
		if !have[want] {
			t.Errorf("%s was not bundled", want)
		}
	}
	excluded := []string{
		".lotan/skills/x/evals/evals.json",
		".lotan/skills/x/evals/fixtures/bin/lotan",
		".lotan/skills/x/tests/test_grader.py",
		".lotan/workflows/w/evals/evals.json",
		".lotan/workflows/w/tests/test_a.py",
	}
	for _, p := range excluded {
		if have[p] {
			t.Errorf("excluded path bundled: %s", p)
		}
	}
	gz, err := Build(entries)
	if err != nil {
		t.Fatalf("Build of collected entries: %v", err)
	}
	back, err := Read(gz)
	if err != nil {
		t.Fatalf("Read of built entries: %v", err)
	}
	read := map[string]bool{}
	for _, e := range back {
		read[e.Path] = true
	}
	for _, p := range excluded {
		if read[p] {
			t.Errorf("excluded path in round-tripped payload: %s", p)
		}
	}
	for _, p := range []string{
		".lotan/skills/x/references/guide.md", ".lotan/skills/x/SKILL.md",
		".lotan/skills/evals/notes.md", ".lotan/workflows/w/references/r.md",
	} {
		if !read[p] {
			t.Errorf("%s missing from round-tripped payload", p)
		}
	}
}

func TestCollectStillRefusesASymlinkNamedEvals(t *testing.T) {
	root := miniTree(t)
	writeFile(t, root, ".lotan/skills/x/SKILL.md", "x")
	if err := os.Symlink("SKILL.md", filepath.Join(root, ".lotan/skills/x/evals")); err != nil {
		t.Fatal(err)
	}
	_, err := Collect(root)
	if err == nil || !strings.Contains(err.Error(), ".lotan/skills/x/evals") {
		t.Fatalf("want an error naming the evals symlink, got %v", err)
	}
}

func TestCollectRefusesASymlink(t *testing.T) {
	root := miniTree(t)
	link := filepath.Join(root, ".lotan/skills/link.md")
	if err := os.Symlink("a.md", link); err != nil {
		t.Fatal(err)
	}
	_, err := Collect(root)
	if err == nil || !strings.Contains(err.Error(), ".lotan/skills/link.md") {
		t.Fatalf("want an error naming the symlink, got %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#The harness adapter bundle is generated at build time
func TestCollectRefusesAMissingRoot(t *testing.T) {
	for _, missing := range []string{".lotan/schemas", ".lotan/harness/pi/extensions/lotan"} {
		t.Run(missing, func(t *testing.T) {
			root := miniTree(t)
			if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(missing))); err != nil {
				t.Fatal(err)
			}
			_, err := Collect(root)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("payload root %q is missing", missing)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

var sample = []Entry{
	{Path: ".lotan/skills/two.md", Content: []byte("two")},
	{Path: ".beads/formulas/lotan-one.formula.toml", Content: []byte("one")},
	{Path: ".lotan/adapters/adapter.toml", Content: nil},
}

func TestBuildIsByteDeterministic(t *testing.T) {
	a, err := Build(sample)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Build(sample)
	perm := []Entry{sample[2], sample[0], sample[1]}
	c, _ := Build(perm)
	if !bytes.Equal(a, b) || !bytes.Equal(a, c) {
		t.Fatal("Build output differs across runs or input orders")
	}
}

func TestBuildNormalizesHeaders(t *testing.T) {
	gz, err := Build(sample)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	if !zr.ModTime.IsZero() || zr.Name != "" || zr.Comment != "" {
		t.Fatalf("gzip header not zero: %+v", zr.Header)
	}
	tr := tar.NewReader(zr)
	prev := ""
	n := 0
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		n++
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.ModTime.Unix() != 0 ||
			h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" {
			t.Fatalf("header not normalized: %+v", h)
		}
		if h.Name <= prev {
			t.Fatalf("names not ascending: %q after %q", h.Name, prev)
		}
		prev = h.Name
	}
	if n != len(sample) {
		t.Fatalf("got %d entries, want %d (no directories)", n, len(sample))
	}
}

func TestReadRoundTripsBuild(t *testing.T) {
	gz, _ := Build(sample)
	got, err := Read(gz)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{".beads/formulas/lotan-one.formula.toml", []byte("one")},
		{".lotan/adapters/adapter.toml", []byte{}},
		{".lotan/skills/two.md", []byte("two")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func rawTar(t *testing.T, hdrs ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Errorf("I/O: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Errorf("I/O: %v", err)
	}
	return buf.Bytes()
}

func TestReadRefusesNonNormalizedArchives(t *testing.T) {
	epoch := time.Unix(0, 0)
	reg := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, ModTime: epoch}
	}
	const a, b = ".lotan/skills/a.md", ".lotan/skills/b.md"
	withMTime := reg(a)
	withMTime.ModTime = time.Now()
	withMode := reg(a)
	withMode.Mode = 0o755
	dir := &tar.Header{Typeflag: tar.TypeDir, Name: "d/", Mode: 0o644, ModTime: epoch}
	cases := map[string]struct {
		hdrs []*tar.Header
		want string
	}{
		"mtime":    {[]*tar.Header{withMTime}, "mtime"},
		"mode":     {[]*tar.Header{withMode}, "mode"},
		"dir":      {[]*tar.Header{dir}, "regular file"},
		"unsorted": {[]*tar.Header{reg(b), reg(a)}, "strictly increasing"},
		"dup":      {[]*tar.Header{reg(a), reg(a)}, "strictly increasing"},
		"dotdot":   {[]*tar.Header{reg(".lotan/skills/../x")}, ".."},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Read(rawTar(t, c.hdrs...))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestBuildRefusesBadPathsAndDuplicates(t *testing.T) {
	for _, p := range []string{"", "/abs", "a\\b", "../x", "./x", "a/../b"} {
		if _, err := Build([]Entry{{Path: p}}); err == nil {
			t.Errorf("Build accepted path %q", p)
		}
	}
	const p = ".lotan/skills/a.md"
	if _, err := Build([]Entry{{Path: p}, {Path: p}}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("Build accepted duplicates: %v", err)
	}
}

// unsafePaths are the path shapes checkPath refuses beyond the original
// absolute/backslash/./.. set, each with the rule its error must name.
var unsafePaths = map[string]struct{ path, want string }{
	"double slash":     {".lotan/skills//x.md", "//"},
	"dot component":    {".lotan/skills/./x.md", ". component"},
	"trailing dot":     {".lotan/skills/.", ". component"},
	"trailing slash":   {".lotan/skills/x/", "trailing /"},
	"newline":          {".lotan/skills/x\n.md", "control character"},
	"nul":              {".lotan/skills/x\x00.md", "control character"},
	"skill evals":      {".lotan/skills/x/evals/evals.json", "excluded skill test/eval directory"},
	"workflow tests":   {".lotan/workflows/x/tests/test_a.py", "excluded skill test/eval directory"},
	"del":              {".lotan/skills/x\x7f.md", "control character"},
	"outside roots":    {"etc/passwd", "under no payload root"},
	"root sibling":     {".lotan/skillsx/a.md", "under no payload root"},
	"under file root":  {".lotan/adapters/adapter.toml/x", "under no payload root"},
	"adapters src":     {".lotan/adapters/src/x.py", "under no payload root"},
	"bare formula":     {".beads/formulas/stray.formula.toml", "outside the lotan namespace"},
	"infix lotan":      {".beads/formulas/xlotan-a.formula.toml", "outside the lotan namespace"},
	"nested bare base": {".beads/formulas/lotan-dir/a.formula.toml", "outside the lotan namespace"},
	// tevel-jeb8i L1: a directory root's own name is not a file entry.
	"formulas dir root": {".beads/formulas", "under no payload root"},
	// tevel-jeb8i L2: Unicode control/format/separator characters and
	// invalid UTF-8 are refused, not only ASCII control characters.
	"c1 next line":      {".lotan/skills/x\u0085.md", "control character"},
	"bidi override":     {".lotan/skills/x\u202e.md", "control character"},
	"zero width joiner": {".lotan/skills/x\u200d.md", "control character"},
	"byte order mark":   {".lotan/skills/\ufeffx.md", "control character"},
	"line separator":    {".lotan/skills/x\u2028.md", "control character"},
	"invalid utf8":      {".lotan/skills/x\xff.md", "UTF-8"},
}

// patchedTar writes one normalized USTAR regular-file header under a
// placeholder name of len(name) and then splices name into the raw header
// block, recomputing its checksum. It reaches names archive/tar's writer
// refuses to encode (a trailing '/') but a hostile archive can still carry.
func patchedTar(t *testing.T, name string) []byte {
	t.Helper()
	if len(name) > 100 || strings.ContainsRune(name, 0) {
		t.Fatalf("patchedTar cannot carry %q in a USTAR name field", name)
	}
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	hdr := &tar.Header{
		Typeflag: tar.TypeReg, Name: strings.Repeat("x", len(name)), Mode: 0o644,
		ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := raw.Bytes()
	copy(b[:len(name)], name)
	copy(b[148:156], "        ")
	sum := 0
	for _, c := range b[:512] {
		sum += int(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadRefusesUnsafeOrForeignPaths(t *testing.T) {
	for name, c := range unsafePaths {
		t.Run(name, func(t *testing.T) {
			if strings.ContainsRune(c.path, 0) {
				// archive/tar can neither write nor read a NUL in a name (USTAR
				// truncates there, PAX rejects the record); Build covers it.
				t.Skip("unreachable through a tar header")
			}
			_, err := Read(patchedTar(t, c.path))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Read(%q): want error containing %q, got %v", c.path, c.want, err)
			}
		})
	}
}

func TestBuildRefusesUnsafeOrForeignPaths(t *testing.T) {
	for name, c := range unsafePaths {
		t.Run(name, func(t *testing.T) {
			_, err := Build([]Entry{{Path: c.path}})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Build(%q): want error containing %q, got %v", c.path, c.want, err)
			}
		})
	}
}

func TestEveryRootAndAPrefixedFormulaPassTheRootCheck(t *testing.T) {
	for _, p := range []string{
		".lotan/adapters/adapter.toml",
		".lotan/adapters/templates/skill.md.tmpl",
		".beads/formulas/lotan-build.formula.toml",
		".beads/formulas/mol-lotan-build-package-arm.formula.toml",
	} {
		if err := checkPath(p); err != nil {
			t.Errorf("checkPath(%q) = %v, want nil", p, err)
		}
	}
}

// A bare formula outside the core namespace is bundled by Collect and then
// refused loudly by Build rather than being silently excluded.
func TestBuildRefusesABareFormula(t *testing.T) {
	root := miniTree(t)
	writeFile(t, root, ".beads/formulas/stray.formula.toml", "formula = \"stray\"\n")
	entries, err := Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Path] = true
	}
	if !have[".beads/formulas/stray.formula.toml"] {
		t.Error("a bare formula was silently excluded")
	}
	if _, err := Build(entries); err == nil || !strings.Contains(err.Error(), "stray.formula.toml") ||
		!strings.Contains(err.Error(), "outside the lotan namespace") {
		t.Fatalf("Build of a bare formula: want a namespace error naming it, got %v", err)
	}
}

func TestCollectRefusesARootOfTheWrongKind(t *testing.T) {
	root := miniTree(t)
	dir := filepath.Join(root, ".lotan/schemas")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, ".lotan/schemas", "now a file")
	_, err := Collect(root)
	if err == nil || !strings.Contains(err.Error(), `payload root ".lotan/schemas"`) {
		t.Fatalf("want a root-kind error, got %v", err)
	}
}

// tevel-jeb8i L4: name length caps, per component and per path. These names
// exceed USTAR's 100-byte field, so they travel through a PAX header.
func TestBuildAndReadRefuseOverlongNames(t *testing.T) {
	longComp := ".lotan/skills/" + strings.Repeat("x", maxComponentLen+1) + ".md"
	var deep strings.Builder
	deep.WriteString(".lotan/skills")
	for deep.Len() <= maxPathLen {
		deep.WriteString("/" + strings.Repeat("d", 200))
	}
	deep.WriteString("/x.md")
	cases := map[string]struct{ path, want string }{
		"component": {longComp, "path component exceeds"},
		"path":      {deep.String(), "path exceeds"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Build([]Entry{{Path: c.path}}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Build: want error containing %q, got %v", c.want, err)
			}
			hdr := &tar.Header{Typeflag: tar.TypeReg, Name: c.path, Mode: 0o644, ModTime: time.Unix(0, 0)}
			if _, err := Read(rawTar(t, hdr)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Read: want error containing %q, got %v", c.want, err)
			}
		})
	}
	ok := ".lotan/skills/" + strings.Repeat("x", maxComponentLen-3) + ".md"
	if err := checkPath(ok); err != nil {
		t.Fatalf("a component of exactly %d bytes must pass: %v", maxComponentLen, err)
	}
}

// tevel-jeb8i L3: two entries that differ only by case would collide on a
// case-insensitive filesystem, so neither Build nor Read accepts the pair.
func TestBuildAndReadRefuseCaseFoldCollisions(t *testing.T) {
	const upper, lower = ".lotan/skills/A.md", ".lotan/skills/a.md"
	if _, err := Build([]Entry{{Path: lower}, {Path: upper}}); err == nil || !strings.Contains(err.Error(), "differ only by case") {
		t.Fatalf("Build: want a case-collision error, got %v", err)
	}
	epoch := time.Unix(0, 0)
	reg := func(n string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: n, Mode: 0o644, ModTime: epoch}
	}
	if _, err := Read(rawTar(t, reg(upper), reg(lower))); err == nil || !strings.Contains(err.Error(), "differ only by case") {
		t.Fatalf("Read: want a case-collision error, got %v", err)
	}
}

// withLimits shrinks the archive-wide caps for one test.
func withLimits(t *testing.T, entries int, total int64) {
	t.Helper()
	saved := limits
	limits.maxEntries, limits.maxTotalSize = entries, total
	t.Cleanup(func() { limits = saved })
}

// Low from tevel-g0xvi.7 round 1: Read caps the entry count and total size.
func TestReadCapsEntryCountAndTotalSize(t *testing.T) {
	gz, err := Build(sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("entries", func(t *testing.T) {
		withLimits(t, len(sample)-1, 1<<20)
		if _, err := Read(gz); err == nil || !strings.Contains(err.Error(), "more than 2 entries") {
			t.Fatalf("want an entry-count error, got %v", err)
		}
	})
	t.Run("total size", func(t *testing.T) {
		withLimits(t, 100, 5) // sample carries 6 content bytes
		if _, err := Read(gz); err == nil || !strings.Contains(err.Error(), "total size exceeds") {
			t.Fatalf("want a total-size error, got %v", err)
		}
	})
	t.Run("at the caps", func(t *testing.T) {
		withLimits(t, len(sample), 6)
		if _, err := Read(gz); err != nil {
			t.Fatalf("an archive exactly at both caps must read: %v", err)
		}
	})
}

// Build refuses what Read would refuse, so it can never emit an artifact the
// binary then fails to load.
func TestBuildCapsEntryCountAndTotalSize(t *testing.T) {
	withLimits(t, len(sample)-1, 1<<20)
	if _, err := Build(sample); err == nil || !strings.Contains(err.Error(), "more than 2 entries") {
		t.Fatalf("want an entry-count error, got %v", err)
	}
	withLimits(t, 100, 5)
	if _, err := Build(sample); err == nil || !strings.Contains(err.Error(), "total size exceeds") {
		t.Fatalf("want a total-size error, got %v", err)
	}
}

func TestUnderRoot(t *testing.T) {
	roots := []string{"a/dir", "b/file.toml"}
	for _, c := range []struct {
		p    string
		want bool
	}{
		{"a/dir/x", true},
		{"a/dir", false},
		{"a/dirx/y", false},
		{"b/file.toml", true},
		{"b/file.toml/x", false},
		{"c/x", false},
	} {
		if got := UnderRoot(roots, c.p); got != c.want {
			t.Errorf("UnderRoot(%q) = %v, want %v", c.p, got, c.want)
		}
	}
}

func TestIsCoreFormulaAcceptsLotanPrefixesOnly(t *testing.T) {
	for base, want := range map[string]bool{
		"lotan-build.formula.toml":     true,
		"mol-lotan-arm.formula.toml":   true,
		"shachar-build.formula.toml":   false,
		"mol-shachar-arm.formula.toml": false,
		"xlotan-build.formula.toml":    false,
		"mol-other-arm.formula.toml":   false,
		"build.formula.toml":           false,
	} {
		if got := IsCoreFormula(base); got != want {
			t.Errorf("IsCoreFormula(%q) = %t, want %t", base, got, want)
		}
	}
}

func bundleFixture() []Entry {
	var es []Entry
	for _, b := range HarnessBundles {
		for _, name := range b.Required {
			es = append(es, Entry{Path: b.Dir + "/" + name, Content: []byte("x")})
		}
	}
	es = append(es, Entry{Path: ".lotan/personas/p.md", Content: []byte("p")})
	return es
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Payload runtime-bundle completeness check and `lotan verify` harness-bundle finding
func TestHarnessBundleFailsClosed(t *testing.T) {
	const (
		piIndex  = ".lotan/harness/pi/extensions/lotan/index.js"
		agyIndex = ".lotan/harness/gemini/plugins/lotan/index.cjs"
		agyHooks = ".lotan/harness/gemini/plugins/lotan/hooks.json"
	)
	drop := func(p string) func([]Entry) []Entry {
		return func(es []Entry) []Entry {
			var out []Entry
			for _, e := range es {
				if e.Path != p {
					out = append(out, e)
				}
			}
			return out
		}
	}
	empty := func(p string) func([]Entry) []Entry {
		return func(es []Entry) []Entry {
			out := append([]Entry(nil), es...)
			for i := range out {
				if out[i].Path == p {
					out[i].Content = nil
				}
			}
			return out
		}
	}
	tests := []struct {
		name    string
		mutate  func([]Entry) []Entry
		harness string
		wantErr []string // substrings; none means accepted
	}{
		{"complete pi", nil, HarnessPi, nil},
		{"complete agy", nil, HarnessAgy, nil},
		{"unknown harness", nil, "codex", []string{`harness "codex" has no runtime bundle`}},
		{"missing pi index.js", drop(piIndex), HarnessPi, []string{"pi runtime bundle", piIndex + " (missing)"}},
		{"missing agy index.cjs", drop(agyIndex), HarnessAgy, []string{"agy runtime bundle", agyIndex + " (missing)"}},
		{"empty agy index.cjs", empty(agyIndex), HarnessAgy, []string{agyIndex + " (empty)"}},
		{"names every missing agy file", func(es []Entry) []Entry { return drop(agyHooks)(drop(agyIndex)(es)) }, HarnessAgy, []string{agyIndex, agyHooks}},
		{"pi bundle does not need the agy files", drop(agyIndex), HarnessPi, nil},
		{"agy bundle does not need the pi files", drop(piIndex), HarnessAgy, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			es := bundleFixture()
			if tc.mutate != nil {
				es = tc.mutate(es)
			}
			got, err := HarnessBundle(es, tc.harness)
			if len(tc.wantErr) == 0 {
				if err != nil || len(got) == 0 {
					t.Fatalf("got %v, %v; want the bundle entries", got, err)
				}
				for _, e := range got {
					if !strings.Contains(e.Path, "/harness/") {
						t.Fatalf("bundle carries a foreign entry %q", e.Path)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted %v", got)
			}
			for _, w := range tc.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q lacks %q", err, w)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Payload runtime-bundle completeness check and `lotan verify` harness-bundle finding
func TestVerifyHarnessBundlesChecksEveryHarness(t *testing.T) {
	if err := VerifyHarnessBundles(bundleFixture()); err != nil {
		t.Fatal(err)
	}
	err := VerifyHarnessBundles([]Entry{{Path: ".lotan/personas/p.md", Content: []byte("p")}})
	if err == nil || !strings.Contains(err.Error(), "pi runtime bundle") || !strings.Contains(err.Error(), "agy runtime bundle") {
		t.Fatalf("want both harnesses named, got %v", err)
	}
}
