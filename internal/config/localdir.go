// This file is the single definition of "a tracked entry this or another
// filesystem may resolve to <repoRoot>/LocalConfigRelDir". It is shared by
// Load's refusal of a tracked local layer and by the merge-time CI guard
// (internal/testutil), which run the same probe and listing argv and the same
// parsers so they cannot disagree (tevel-m9zu6.145, hardening finding N1 of
// tevel-m9zu6.138; parent components tevel-m9zu6.149).
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// LocalConfigProbeArgv is the argv (git first) whose stdout
// ParseLocalConfigProbe reads: whether repoRoot is inside a work tree, and,
// when it is, the path from repoRoot up to the work-tree top (`--show-cdup`,
// only `../` repeated) and repoRoot's path below that top (`--show-prefix`,
// raw bytes, `/`-terminated, empty at the top). Each call returns a fresh
// slice.
func LocalConfigProbeArgv(repoRoot string) []string {
	return []string{"git", "-C", repoRoot, "rev-parse", "--is-inside-work-tree", "--show-cdup", "--show-prefix"}
}

// LocalConfigProbe is the parsed stdout of LocalConfigProbeArgv.
type LocalConfigProbe struct {
	// InsideWorkTree is false when git answered anything but "true" (repoRoot
	// inside a git directory or a bare repository); CDUp and Prefix are then
	// empty.
	InsideWorkTree bool
	// CDUp is the `--show-cdup` line: "" at the top, else "../" repeated once
	// per component of Prefix.
	CDUp string
	// Prefix is repoRoot below the work-tree top, "/"-terminated; "" at the top.
	Prefix string
}

// ParseLocalConfigProbe parses the stdout of LocalConfigProbeArgv. ok is
// false when git said "true" but the remaining lines are not a consistent
// cdup/prefix pair -- a work tree whose position cannot be confirmed, which
// the caller must refuse rather than assume is the top.
//
// The prefix is everything after the cdup line minus its one terminating
// newline, so a directory name containing a newline survives; the cdup line
// cannot contain one.
func ParseLocalConfigProbe(stdout string) (probe LocalConfigProbe, ok bool) {
	first, rest, _ := strings.Cut(stdout, "\n")
	if first != "true" {
		return LocalConfigProbe{}, true
	}
	cdup, rest, found := strings.Cut(rest, "\n")
	if !found || !strings.HasSuffix(rest, "\n") {
		return LocalConfigProbe{}, false
	}
	prefix := strings.TrimSuffix(rest, "\n")
	depth := strings.Count(cdup, "../")
	if strings.Repeat("../", depth) != cdup || len(prefixComponents(prefix)) != depth {
		return LocalConfigProbe{}, false
	}
	if prefix != "" && (!strings.HasSuffix(prefix, "/") || slices.Contains(prefixComponents(prefix), "")) {
		return LocalConfigProbe{}, false
	}
	return LocalConfigProbe{InsideWorkTree: true, CDUp: cdup, Prefix: prefix}, true
}

// prefixComponents splits a "/"-terminated prefix into its components; nil
// for the empty prefix.
func prefixComponents(prefix string) []string {
	if prefix == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(prefix, "/"), "/")
}

// LocalConfigListingArgv is the argv (git first) whose stdout
// TrackedLocalConfigDirEntries reads: the whole index of the work tree
// containing repoRoot, NUL-separated, paths relative to the work-tree top.
// cdup is the probe's CDUp.
//
// It lists from the TOP, not from repoRoot (tevel-m9zu6.149): from a
// subdirectory, ls-files lists only entries under the exact-case prefix, so
// on a case-insensitive filesystem a tracked SUB/.scheduler/config.toml --
// the file Load would read as sub/.scheduler/config.toml -- went unseen.
// `-C <cdup>` reaches the top without passing its absolute path through a
// newline-delimited rev-parse line; an empty cdup (repoRoot is the top) adds
// no second `-C`, since `-C ""` is refused by git older than 2.23.
//
// There is deliberately no pathspec: git's `:(icase)` folds ASCII letters
// only (tevel-m9zu6.138 N1), so the fold happens in Go instead, and a `:(top)`
// pathspec is a literal path under GIT_LITERAL_PATHSPECS, which would list
// nothing and pass. `-z` disables core.quotePath quoting. Each call returns a
// fresh slice.
func LocalConfigListingArgv(repoRoot, cdup string) []string {
	if cdup == "" {
		return []string{"git", "-C", repoRoot, "ls-files", "-z"}
	}
	return []string{"git", "-C", repoRoot, "-C", cdup, "ls-files", "-z"}
}

// TrackedLocalConfigDirEntries returns the distinct entries of a
// `git ls-files -z` listing (paths relative to the work-tree top) that a
// filesystem may resolve to <prefix>LocalConfigRelDir, sorted in byte order;
// nil when there are none. prefix is the probe's Prefix: each of its
// components must fold onto the listed path's component at the same depth
// (foldsOntoComponent), and the next component must FoldsOntoLocalConfigDir.
// Each returned entry is the listed path up to and including that component.
func TrackedLocalConfigDirEntries(listing, prefix string) []string {
	parents := prefixComponents(prefix)
	var found []string
	for _, p := range strings.Split(listing, "\x00") {
		if p == "" {
			continue
		}
		comps := strings.SplitN(p, "/", len(parents)+2)
		if len(comps) <= len(parents) || !FoldsOntoLocalConfigDir(comps[len(parents)]) {
			continue
		}
		if componentsFoldOnto(comps, parents) {
			found = append(found, strings.Join(comps[:len(parents)+1], "/"))
		}
	}
	if len(found) == 0 {
		return nil
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// componentsFoldOnto reports whether each of parents folds onto the listed
// path component at the same depth; comps holds at least len(parents).
func componentsFoldOnto(comps, parents []string) bool {
	for i, parent := range parents {
		if !foldsOntoComponent(comps[i], parent) {
			return false
		}
	}
	return true
}

// FoldsOntoLocalConfigDir reports whether name -- ONE path component -- names
// LocalConfigRelDir on some filesystem shachar may run on.
//
// Which filesystems fold what: ext4/f2fs casefold (NFD plus casefold; older
// kernels also drop Default_Ignorable code points), APFS (canonical
// equivalence, case-insensitive), HFS+ (case-insensitive, drops a list of
// ignorables), and NTFS/exFAT/CIFS (upcase table, Win32 trailing dot/space
// stripping, the `:` alternate-data-stream suffix, and 8.3 short names).
//
// The steps, in order: strip ignorables (keeping the original bytes of
// everything else, so invalid UTF-8 is never re-encoded as U+FFFD); cut at the
// first `:`; trim trailing dots and spaces; then compare with
// strings.EqualFold or test for an 8.3 short name (regular or hash-style).
//
// strings.EqualFold is exactly right for this ASCII target. Measured against
// Unicode 15.0.0 (the Unicode version of Go 1.26's tables), under
// NFD plus casefold the only non-ASCII code point equal to a character of
// `.scheduler` is U+017F, which is in unicode.SimpleFold's s/S orbit; no
// canonical decomposition yields a bare ASCII letter.
//
// Documented non-goals: compatibility forms (NFKC: fullwidth, mathematical
// alphanumerics, modifier letters -- 285 code points) and cross-script
// homoglyphs (Cyrillic U+0435 and the like) are not folded by any filesystem,
// so they can never be the file Load reads; a backslash is a literal character
// on Linux filesystems.
//
// Hash-style 8.3 aliases -- the Windows hash-fallback short name and Samba's
// `mangled names = yes` (hash2) alias, which a CIFS mount without POSIX
// extensions resolves on lookup -- embed a hash that cannot be computed here,
// so any ASCII name of at most 8 bytes containing `~` is refused instead
// (isHashShortName, tevel-m9zu6.150).
//
// Over-stripping ignorables is the safe direction: it can only add refusals of
// names that are `.scheduler` once the invisible characters are removed.
func FoldsOntoLocalConfigDir(name string) bool {
	return foldsOntoComponent(name, LocalConfigRelDir)
}

// foldsOntoComponent reports whether name -- ONE path component -- names the
// component target on some filesystem shachar may run on, by the same steps
// FoldsOntoLocalConfigDir documents, applied to both sides. It is what
// TrackedLocalConfigDirEntries uses for every parent component between the
// work-tree top and repoRoot.
//
// For an arbitrary target, Unicode case equality is strings.EqualFold (simple
// folding), and the 8.3 rule takes target's characters with dots and spaces
// removed; an 8.3 alias carrying an extension (`LONGDI~1.EXT`) is a
// documented non-goal for parent components. The hash-style rule applies to
// every target that is not itself a valid 8.3 name (a name that is gets no
// alias). All three over-match rather than under-match where they are
// approximate, which only adds refusals.
func foldsOntoComponent(name, target string) bool {
	n, t := normalizeComponent(name), normalizeComponent(target)
	return strings.EqualFold(n, t) || isShortNameOf(n, t) || isHashShortName(n, t)
}

// normalizeComponent strips ignorables (keeping the original bytes of
// everything else, so invalid UTF-8 is never re-encoded as U+FFFD), cuts at
// the first `:`, and trims trailing dots and spaces.
func normalizeComponent(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		if (r == utf8.RuneError && size == 1) || !isLocalDirIgnorable(r) {
			b.WriteString(name[i : i+size])
		}
		i += size
	}
	n := b.String()
	if i := strings.IndexByte(n, ':'); i >= 0 {
		n = n[:i]
	}
	return strings.TrimRight(n, ". ")
}

// isLocalDirIgnorable is a superset of Default_Ignorable_Code_Point and of
// git's HFS+ ignorable list.
func isLocalDirIgnorable(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// isShortNameOf recognises the regular, deterministic 8.3 short name of
// target: an ASCII-case-insensitive prefix of target's characters with dots
// and spaces removed (`SCHEDULER` for LocalConfigRelDir) of 1-6 characters, a
// `~`, and a positive decimal with no leading zero, total length <= 8 (git's
// is_ntfs_dot_generic regular rule, with the ~1-4 tail widened to cover Linux
// vfat numtail). Hash-style aliases are isHashShortName's.
func isShortNameOf(n, target string) bool {
	if !isASCII(n) || len(n) > 8 {
		return false
	}
	i := strings.IndexByte(n, '~')
	base := strings.NewReplacer(".", "", " ", "").Replace(target)
	if i < 1 || i > 6 || i > len(base) {
		return false
	}
	return strings.EqualFold(n[:i], base[:i]) && isPositiveDecimal(n[i+1:])
}

// isHashShortName recognises a possible HASH-STYLE 8.3 alias of target: the
// Windows hash-fallback short name (`SC1A2B~1`) or a Samba hash2 mangled name
// (`_ABCDE~F` under `mangled names = yes`). Both embed a hash this package
// cannot compute, so any ASCII n of at most 8 bytes containing `~` matches,
// unless target is itself a valid 8.3 name and so is never given an alias.
// Over-matching is the safe direction: it only adds refusals.
func isHashShortName(n, target string) bool {
	return isASCII(n) && len(n) <= 8 && strings.Contains(n, "~") && !isValidEightDotThree(target)
}

// isValidEightDotThree reports whether name is already a valid 8.3 name
// (ASCII; a 1-8 byte base and an optional 1-3 byte extension after a single
// dot; none of the characters 8.3 forbids), so neither Windows nor Samba
// gives it a short alias. Letter case is ignored. Anything doubtful reports
// false, which only widens isHashShortName.
func isValidEightDotThree(name string) bool {
	if !isASCII(name) || strings.ContainsFunc(name, func(r rune) bool {
		return r < 0x20 || strings.ContainsRune(" \"*+,/:;<=>?[\\]|", r)
	}) {
		return false
	}
	base, ext, dotted := strings.Cut(name, ".")
	if len(base) < 1 || len(base) > 8 || strings.Contains(ext, ".") {
		return false
	}
	return !dotted || (len(ext) >= 1 && len(ext) <= 3)
}

// isASCII reports whether every byte of s is below utf8.RuneSelf.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// isPositiveDecimal reports whether s is a non-empty decimal with no leading
// zero.
func isPositiveDecimal(s string) bool {
	if s == "" || s[0] < '1' || s[0] > '9' {
		return false
	}
	for j := 1; j < len(s); j++ {
		if s[j] < '0' || s[j] > '9' {
			return false
		}
	}
	return true
}
