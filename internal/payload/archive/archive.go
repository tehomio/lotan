// Package archive collects, builds and reads the bundled agent-asset payload:
// a gzip-compressed tar of the repository's neutral asset suite. It is pure
// (no go:embed), so the generator can run before the embedded artifact exists.
package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Roots are the repository-relative files and directories that make up the
// bundled asset suite (docs/scheduler-payload.md, "Roots and exclusions").
// Sorted here for readability only; Collect sorts the entries it returns.
//
// The Pi extension and native Antigravity plugin bundle are built from
// .lotan/harness/lotan, which is never bundled. Their generated JS is not
// committed; the plugin also carries its checked-in native manifests.
var Roots = []string{
	".beads/formulas",
	".lotan/adapters/adapter.toml",
	".lotan/adapters/agy-tiers.toml",
	".lotan/adapters/lifecycle.toml",
	".lotan/adapters/tiers.toml",
	".lotan/adapters/templates",
	".lotan/harness/gemini/plugins/lotan",
	".lotan/harness/pi/extensions/lotan",
	".lotan/personas",
	".lotan/schemas",
	".lotan/scripts",
	".lotan/skills",
	".lotan/workflows",
}

// FormulasRoot is the Roots entry holding formula files. It is a shared
// directory: bd loads every formula in it, and other suites may install their
// own there, so shachar owns only the names IsCoreFormula accepts.
const FormulasRoot = ".beads/formulas"

// IsCoreFormula reports whether a formula file base name is in the core
// namespace: prefix "lotan-" or "mol-lotan-". It is the ONE statement of the
// rule: checkPath refuses a payload entry under FormulasRoot outside it, and
// the installer owns only these names.
func IsCoreFormula(base string) bool {
	return strings.HasPrefix(base, "lotan-") || strings.HasPrefix(base, "mol-lotan-")
}

// isFileRoot reports whether root names a single file rather than a
// directory: by convention a file root has an extension and a directory root
// has none (collectRoot enforces the convention against the tree).
func isFileRoot(root string) bool { return path.Ext(root) != "" }

// IsFileRoot reports whether a Roots entry names a single file (it has an extension) rather than a directory.
func IsFileRoot(root string) bool { return isFileRoot(root) }

// IsSkippedDir reports whether a directory basename is a tool cache Collect never bundles
// (__pycache__, .venv, .pytest_cache, .ruff_cache, .mypy_cache).
func IsSkippedDir(name string) bool { return skipDirs[name] }

// UnderRoot reports whether p is one of roots' file roots itself or lies
// strictly beneath one of its directory roots. A directory root's own name is
// not an entry: it would create a file where the install expects a directory.
func UnderRoot(roots []string, p string) bool {
	for _, r := range roots {
		if (isFileRoot(r) && p == r) || (!isFileRoot(r) && strings.HasPrefix(p, r+"/")) {
			return true
		}
	}
	return false
}

// IsSkillTestPath reports whether rel (repository-relative, '/'-separated) is
// a skill or workflow package's evals or tests directory,
// .lotan/{skills,workflows}/<name>/{evals,tests}, or anything beneath one.
// Those are repository-side test assets that are never bundled. A top-level
// <name>.md source and a package's other directories (references/, scripts/)
// are not matched.
func IsSkillTestPath(rel string) bool {
	for _, root := range [...]string{".lotan/skills/", ".lotan/workflows/"} {
		if suffix, ok := strings.CutPrefix(rel, root); ok {
			parts := strings.Split(suffix, "/")
			return len(parts) >= 2 && (parts[1] == "evals" || parts[1] == "tests")
		}
	}
	return false
}

// skipDirs are tool-cache directory basenames never bundled.
var skipDirs = map[string]bool{
	"__pycache__":   true,
	".venv":         true,
	".pytest_cache": true,
	".ruff_cache":   true,
	".mypy_cache":   true,
}

// EntryMode is the one file mode every archived entry carries. Disk exec bits
// are not preserved, so a chmod on one machine cannot stale the artifact.
const EntryMode fs.FileMode = 0o644

// maxEntrySize bounds a single entry Read will load (the real tree is ~1 MB).
const maxEntrySize = 64 << 20

// Name length caps (bytes): a component longer than NAME_MAX (255 on every
// filesystem shachar targets) cannot be created, and the path cap keeps a
// joined target well under PATH_MAX. Real payload paths are under 100 bytes.
const (
	maxComponentLen = 255
	maxPathLen      = 1024
)

// limits are the archive-wide caps Build and Read enforce, so a payload is
// bounded as a whole and not only per entry. The real payload is ~50 entries
// and ~1 MB; these leave orders of magnitude of headroom. A var, not consts,
// only so tests can shrink them.
var limits = struct {
	maxEntries   int
	maxTotalSize int64
}{maxEntries: 4096, maxTotalSize: 256 << 20}

// checkTotals enforces limits for an archive whose first n entries carry
// total content bytes.
func checkTotals(n int, total int64) error {
	switch {
	case n > limits.maxEntries:
		return fmt.Errorf("payload has more than %d entries", limits.maxEntries)
	case total > limits.maxTotalSize:
		return fmt.Errorf("payload total size exceeds the %d-byte cap", limits.maxTotalSize)
	}
	return nil
}

// foldSeen records each path under Unicode lower-case folding and refuses a
// second path that differs from an earlier one only by case: the two would
// collide on a case-insensitive filesystem.
type foldSeen map[string]string

func (f foldSeen) add(p string) error {
	k := strings.ToLower(p)
	if prev, ok := f[k]; ok {
		return fmt.Errorf("entry %q: paths %q and %q differ only by case", p, prev, p)
	}
	f[k] = p
	return nil
}

// Entry is one bundled file. Path is repository-relative and '/'-separated.
type Entry struct {
	Path    string
	Content []byte
}

// checkPath enforces the Path rules shared by Build and Read: a clean,
// relative, '/'-separated, valid UTF-8 path free of control, format and
// separator characters, within the length caps, a file root or strictly
// beneath a directory root of Roots, not under a skill evals/tests directory (IsSkillTestPath), not an alias formula in any case, and
// (under FormulasRoot) in shachar's formula namespace.
//
// These rules make Path safe to join lexically onto a target root; they say
// nothing about what is already on disk there. A consumer that writes entries
// (init/update) must still refuse symlinks and non-directories in every
// existing path component and write via temp file and rename, as
// install.Reconcile does.
func checkPath(p string) error {
	switch {
	case p == "":
		return errors.New("empty path")
	case !utf8.ValidString(p):
		return errors.New("path is not valid UTF-8")
	case len(p) > maxPathLen:
		return fmt.Errorf("path exceeds %d bytes", maxPathLen)
	case strings.HasPrefix(p, "/"):
		return errors.New("absolute path")
	case strings.Contains(p, "\\"):
		return errors.New("path contains a backslash")
	case strings.IndexFunc(p, isControl) >= 0:
		return errors.New("path contains a control character or an invisible format/separator character")
	case strings.HasPrefix(p, "./"):
		return errors.New("path has a leading ./")
	case strings.HasSuffix(p, "/"):
		return errors.New("path has a trailing /")
	case strings.Contains(p, "//"):
		return errors.New("path contains //")
	case strings.Contains(p, "/./") || strings.HasSuffix(p, "/."):
		return errors.New("path contains a . component")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return errors.New("path contains a parent (..) component")
		}
		if len(part) > maxComponentLen {
			return fmt.Errorf("path component exceeds %d bytes", maxComponentLen)
		}
	}
	switch {
	case path.Clean(p) != p:
		return errors.New("path is not clean")
	case IsSkillTestPath(p):
		return errors.New("path lies under an excluded skill test/eval directory")
	case !UnderRoot(Roots, p):
		return errors.New("path is under no payload root")
	case strings.HasPrefix(p, FormulasRoot+"/") && !IsCoreFormula(path.Base(p)):
		return errors.New(`formula is outside the lotan namespace (prefix "lotan-" or "mol-lotan-")`)
	}
	return nil
}

// isControl reports a rune unsafe to carry in a path or show to a person:
// any Unicode control character (C0, DEL, C1 such as U+0085 NEL), any format
// character (Cf: bidi overrides like U+202E, zero-width joiners, the BOM), and
// the line/paragraph separators U+2028/U+2029.
func isControl(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// Collect gathers every file under Roots, relative to repoRoot, sorted by
// Path, skipping materialised overlay formulas. A missing
// root, a symlink or a non-regular file is an error.
//
// A materialised overlay formula is a file under FormulasRoot that is
// untracked by git and is exactly the marker line plus the bytes of the
// overlay source the line names; it is generated, never committed, and overlay
// content never enters the payload. A tracked path is always bundled whatever
// its first line says, and so is a marked file that differs from its source.
// .agents/overlay is under no root, so nothing beneath it is ever bundled.
func Collect(repoRoot string) ([]Entry, error) {
	var out []Entry
	seen := map[string]bool{}
	tracked := &trackedFormulas{repoRoot: repoRoot}
	add := func(rel string, content []byte) error {
		if strings.HasPrefix(rel, FormulasRoot+"/") {
			if _, ok := materialisedSource(repoRoot, content); ok {
				isTracked, err := tracked.has(rel)
				if err != nil {
					return err
				}
				if !isTracked {
					return nil
				}
			}
		}
		if seen[rel] {
			return fmt.Errorf("duplicate payload path %q", rel)
		}
		seen[rel] = true
		out = append(out, Entry{Path: rel, Content: content})
		return nil
	}
	for _, root := range Roots {
		if err := collectRoot(repoRoot, root, add); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// collectRoot adds the single file, or every file under the directory, at root.
func collectRoot(repoRoot, root string, add func(string, []byte) error) error {
	abs := filepath.Join(repoRoot, filepath.FromSlash(root))
	info, err := os.Lstat(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("payload root %q is missing", root)
		}
		return err
	}
	if info.IsDir() != !isFileRoot(root) {
		return fmt.Errorf("payload root %q: a file root has an extension, a directory root none", root)
	}
	if info.IsDir() {
		return filepath.WalkDir(abs, walkPayload(repoRoot, abs, add))
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("payload root %q is not a regular file or directory", root)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return err
	}
	return add(root, b)
}

// walkPayload returns the WalkDir callback for the directory root abs.
func walkPayload(repoRoot, abs string, add func(string, []byte) error) fs.WalkDirFunc {
	return func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			return fmt.Errorf("payload path %q is a symlink or non-regular file", rel)
		}
		if d.IsDir() {
			if path != abs && (skipDirs[d.Name()] || IsSkillTestPath(rel)) {
				return fs.SkipDir
			}
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return add(rel, b)
	}
}

// Build writes gzip(tar) of entries.
//
// Determinism contract: entries are copied and sorted byte-wise by Path;
// duplicates and unsafe paths are errors. Every tar header is normalized to
// Typeflag=TypeReg, Mode=0644, ModTime=Unix epoch (UTC), Uid=Gid=0, empty
// Uname/Gname, Format=PAX; there are no directory entries. The gzip header is
// zero (no ModTime, Name or Comment) at BestCompression.
//
// The contract is on DECOMPRESSED content: flate output is not a constant
// across Go versions, so nothing may compare compressed bytes across
// toolchains. Within one toolchain Build is byte-deterministic.
func Build(entries []Entry) ([]byte, error) {
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	folded := foldSeen{}
	var total int64
	for i, e := range sorted {
		if err := checkPath(e.Path); err != nil {
			return nil, fmt.Errorf("entry %q: %w", e.Path, err)
		}
		if i > 0 && sorted[i-1].Path == e.Path {
			return nil, fmt.Errorf("entry %q: duplicate path", e.Path)
		}
		if err := folded.add(e.Path); err != nil {
			return nil, err
		}
		if int64(len(e.Content)) > maxEntrySize {
			return nil, fmt.Errorf("entry %q: size exceeds the 64 MiB cap", e.Path)
		}
		total += int64(len(e.Content))
		if err := checkTotals(i+1, total); err != nil {
			return nil, fmt.Errorf("entry %q: %w", e.Path, err)
		}
	}
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gz.Header = gzip.Header{}
	tw := tar.NewWriter(gz)
	for _, e := range sorted {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     e.Path,
			Mode:     int64(EntryMode),
			Size:     int64(len(e.Content)),
			ModTime:  time.Unix(0, 0).UTC(),
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.Content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Read decodes a gzip(tar) produced by Build, refusing anything that is not in
// the normalized form (see Build) or whose path breaks checkPath (unclean,
// outside Roots, an alias formula, a formula outside the namespace), two paths
// differing only by case, or an archive over the entry-count or total-size
// cap: each violation names the entry and rule. The caps are checked against
// header sizes before any content is read.
func Read(gz []byte) ([]Entry, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, fmt.Errorf("payload is not gzip: %w", err)
	}
	tr := tar.NewReader(zr)
	var out []Entry
	prev := ""
	folded := foldSeen{}
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("payload tar: %w", err)
		}
		name := hdr.Name
		if err := checkHeader(hdr); err != nil {
			return nil, err
		}
		if err := checkPath(name); err != nil {
			return nil, fmt.Errorf("entry %q: %w", name, err)
		}
		if len(out) > 0 && name <= prev {
			return nil, fmt.Errorf("entry %q: names must be strictly increasing (sorted, unique)", name)
		}
		prev = name
		if err := folded.add(name); err != nil {
			return nil, err
		}
		total += hdr.Size
		if err := checkTotals(len(out)+1, total); err != nil {
			return nil, fmt.Errorf("entry %q: %w", name, err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("entry %q: %w", name, err)
		}
		out = append(out, Entry{Path: name, Content: b})
	}
	return out, nil
}

// checkHeader enforces the normalized tar header form (see Build).
func checkHeader(hdr *tar.Header) error {
	bad := func(rule string) error { return fmt.Errorf("entry %q: %s", hdr.Name, rule) }
	switch {
	case hdr.Typeflag != tar.TypeReg:
		return bad("must be a regular file (no directories or links)")
	case hdr.Mode != int64(EntryMode):
		return bad(fmt.Sprintf("mode must be %04o, got %04o", int64(EntryMode), hdr.Mode))
	case hdr.ModTime.Unix() != 0:
		return bad("mtime must be the Unix epoch")
	case hdr.Uid != 0 || hdr.Gid != 0:
		return bad("uid and gid must be 0")
	case hdr.Uname != "" || hdr.Gname != "":
		return bad("uname and gname must be empty")
	case hdr.Size > maxEntrySize:
		return bad("size exceeds the 64 MiB cap")
	}
	return nil
}

// Worker harness names the bundle table below is keyed by. They are the
// config.WorkerHarnessPi and config.WorkerHarnessAgy spellings; archive stays
// pure and imports no config, so the literals are repeated here.
const (
	HarnessPi  = "pi"
	HarnessAgy = "agy"
)

// RuntimeBundle is one worker harness's runtime bundle: the payload directory
// it installs from and the files inside it a worker run cannot start without.
type RuntimeBundle struct {
	Harness  string   // worker harness name (HarnessPi, HarnessAgy)
	Dir      string   // payload root directory holding the bundle
	Required []string // file names directly under Dir that must be present and non-empty
}

// HarnessBundles is the ONE declaration of every worker harness's required
// runtime bundle entries. The Pi extension entry and the agy (Antigravity)
// plugin's generated index.cjs are built from .lotan/harness/lotan and never
// committed; the plugin's plugin.json and hooks.json are checked in. A payload
// missing or carrying an empty one of these would dispatch a worker to a
// harness with a broken runtime, so gen and the verify path refuse it.
var HarnessBundles = []RuntimeBundle{
	{Harness: HarnessPi, Dir: ".lotan/harness/pi/extensions/lotan", Required: []string{"index.js"}},
	{Harness: HarnessAgy, Dir: ".lotan/harness/gemini/plugins/lotan", Required: []string{"plugin.json", "hooks.json", "index.cjs"}},
}

// HarnessBundle returns the entries of harness's runtime bundle, every entry
// lying beneath its directory sorted as in entries, after checking that each
// required file is present with non-empty content. It fails closed: an
// unknown harness, or a bundle missing or emptying a required file, is an
// error naming the harness and every offending path.
func HarnessBundle(entries []Entry, harness string) ([]Entry, error) {
	for _, b := range HarnessBundles {
		if b.Harness == harness {
			return b.entries(entries)
		}
	}
	return nil, fmt.Errorf("harness %q has no runtime bundle (known: %s)", harness, strings.Join(bundleHarnesses(), ", "))
}

// VerifyHarnessBundles checks the runtime bundle of every worker harness in
// HarnessBundles (see HarnessBundle) and reports all failures together.
func VerifyHarnessBundles(entries []Entry) error {
	var errs []error
	for _, b := range HarnessBundles {
		if _, err := b.entries(entries); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func bundleHarnesses() []string {
	names := make([]string, len(HarnessBundles))
	for i, b := range HarnessBundles {
		names[i] = b.Harness
	}
	return names
}

func (b RuntimeBundle) entries(entries []Entry) ([]Entry, error) {
	var out []Entry
	have := map[string]int{}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, b.Dir+"/") {
			out = append(out, e)
			have[e.Path] = len(e.Content)
		}
	}
	var bad []string
	for _, name := range b.Required {
		p := b.Dir + "/" + name
		switch n, ok := have[p]; {
		case !ok:
			bad = append(bad, p+" (missing)")
		case n == 0:
			bad = append(bad, p+" (empty)")
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("incomplete %s runtime bundle: %s", b.Harness, strings.Join(bad, ", "))
	}
	return out, nil
}
