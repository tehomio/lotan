// WHY THIS FILE IS WHERE IT IS, AND WHY IT IS AN EXTERNAL TEST PACKAGE.
// The rule below is module-wide and belongs to no one package, so no package
// charter picks its home; internal/beads/fake_containment_test.go is
// module-wide in the same way and simply lives with the package it grew out
// of. internal/testutil is this module's test-support package, which makes it
// the least arbitrary of several arbitrary choices. Moving it is cheap and
// loud rather than free: the anti-vacuity list below names this file's own
// path, so a move fails with the line to fix. Being an EXTERNAL test package
// is the same call
// internal/process/options_env_guard_test.go makes, for the same stated
// reason and not a different one: go.mod records that this module
// is an active merge surface with PRs landing from parallel worktrees, so
// keeping package-level names out of testutil's compile unit removes a
// collision that costs nothing to avoid. That file declares some forty such
// names to this one's seven -- moduleRoot among them, which is exactly the
// collision-prone kind, since that file declares one too. Its own caveat -- do not read this as a standard
// to apply there -- names internal/events/delegation_guard_test.go; the
// reason recorded here rests on go.mod's merge-surface note, not on that
// file's precedent.
package testutil_test

import (
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/testutil/containment"
)

// moduleRoot locates the module root from this file, the way every other
// module-wide guard here does -- internal/beads/fake_containment_test.go,
// internal/process/options_env_guard_test.go and
// internal/events/delegation_guard_test.go all declare exactly this. An
// earlier draft used testutil.RepoRoot, which walks up to the repository;
// that tied a scan of Go source to the repository layout, and it was the only
// thing tying this file to the package it sits in.
const moduleRoot = "../.."

// TestNoRawInvisibleCodepointsInModuleSource fails when any .go file in this
// module contains a raw non-ASCII codepoint that renders as nothing: one in
// any of five Unicode categories -- Zs (space separators), Zl and Zp (line
// and paragraph separators), Cf (format characters) and Cc (controls) -- or
// one of the codepoints listed in listedBlanks below, which sit in categories
// too populous to forbid wholesale. Write them as \u escapes instead.
//
// THE FIVE CATEGORIES ARE AN APPROXIMATION OF "RENDERS AS NOTHING", NOT A
// DEFINITION OF IT, and listedBlanks is what closes the gap they leave
// (tevel-m9zu6.87): Hangul fillers are Lo, U+2800 BRAILLE PATTERN BLANK is
// So, and the variation selectors are Mn. Those categories are widened by a
// codepoint LIST rather than whole, because Lo, So and Mn are full of
// visible characters this module's corpora carry on purpose. The one
// carve-out inside the list is the emoji presentation pair -- see
// blankCategory.
//
// docs/scheduler.md carries the convention itself: why this module in
// particular is where it matters, what the rule leaves alone, and the one
// exception it acknowledges for backquoted literals. Read it there. What
// follows is only what a reader of THIS FILE needs and cannot get from that
// page.
//
// Cc IS IN THE SET BECAUSE LEAVING IT OUT WAS THE FIRST BUG THIS TEST HAD.
// U+0085 NEL is the codepoint that motivated the whole gate, and it is a
// CONTROL, not a separator -- an earlier draft listed the three Z categories
// and Cf, ran green against a corpus still holding a raw NEL, and was caught
// only by reverting a fixed file by hand to see whether the test could fail
// at all. TestScanFileDetectsEveryForbiddenCategory pins that now, one row
// per category. The r > unicode.MaxASCII test in scanFile is what keeps Cc
// from condemning every tab and newline in the tree, so the two are a pair:
// do not simplify either one away.
//
// THE WALK IS THE HALF THAT FAILS SILENTLY, so it is anchored rather than
// trusted. Against the real tree this test asserts an EMPTY violation list --
// and an empty list is equally what a walk that reads no file at all
// produces. Two mutations left this whole package green before the anchors
// below existed: a .go suffix filter that matches nothing, and a scanFile
// that reports only on the synthetic path its own unit test hands it. The
// named-file check kills the first; TestScanModuleWalksWhatItClaimsTo, which
// runs this same walk over a planted violation, kills the second.
// internal/beads/fake_containment_test.go states the general rule at length:
// a guard derived from a source walk owes a loud check that it found what it
// should have.
func TestNoRawInvisibleCodepointsInModuleSource(t *testing.T) {
	fsys := os.DirFS(moduleRoot)
	if _, err := fs.Stat(fsys, "go.mod"); err != nil {
		t.Fatalf("moduleRoot %q does not look like the module root (no go.mod found there): %v", moduleRoot, err)
	}

	result := scanModule(t, fsys)

	// Anti-vacuity first, before looking at a single violation. These four are
	// named rather than counted because a count drifts: three of them are the
	// corpora this gate exists for (now including internal/term with its escape-
	// heavy corpus), and the fourth is this file, the one that would still be
	// here if the module were emptied. A rename fails loudly and is meant to --
	// fix the path, do not delete the check.
	for _, want := range []string{
		"internal/model/runstate_test.go",
		"internal/journal/read_edge_test.go",
		"internal/term/term_test.go",
		"internal/testutil/source_hygiene_guard_test.go",
	} {
		if !result.scanned[want] {
			t.Fatalf("the walk never read %s, so this gate is checking less than it claims to (it read %d file(s) in total)",
				want, len(result.scanned))
		}
	}

	if len(result.violations) > 0 {
		t.Fatalf("raw invisible codepoints in module source -- write them as \\u escapes:\n\t%s",
			strings.Join(result.violations, "\n\t"))
	}
}

// scanResult is what one walk of a module found: every violation, and the set
// of files it actually read. The second half exists only so a caller can
// prove the first half was derived from something.
type scanResult struct {
	violations []string
	scanned    map[string]bool
}

// scanModule walks fsys and scans every .go file in it, skipping
// dot-directories and nested git checkouts. It takes an fs.FS rather than a
// path so that one code path serves both the real tree and a planted
// fstest.MapFS; the module's other guards are built this way for the same
// reason.
func scanModule(t *testing.T, fsys fs.FS) scanResult {
	t.Helper()

	result := scanResult{scanned: map[string]bool{}}
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(d.Name(), ".") || containment.IsNestedCheckout(fsys, path)) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		result.scanned[path] = true
		result.violations = append(result.violations, scanFile(path, src)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
	return result
}

// TestScanFileDetectsEveryForbiddenCategory pins that scanFile still FIRES,
// and on what. Its companion above proves the walk reaches real files; this
// one proves that what the walk hands over is actually judged. The first
// draft of this file had neither, and shipped with Cc missing from
// blankCategory's table and a raw U+0085 still sitting in the corpus the gate
// was written to protect -- caught by hand, by reverting a fixed file to see
// whether the gate could fail. One row per forbidden category, one per
// listedBlanks entry (both ends of a range), and one per hazard the rule
// deliberately leaves alone.
//
// The probes are \u escapes for the same reason the corpora are: a raw
// codepoint here would be invisible to the next reader AND would trip the
// very gate this file installs, which would make the test unwritable.
func TestScanFileDetectsEveryForbiddenCategory(t *testing.T) {
	// The probe sits on line 3 at rune column 10, so a report that hard-codes
	// the first line or the first column does not pass by accident.
	const (
		before   = "package p\n\nvar _ = \""
		after    = "\"\n"
		wantLine = 3
		wantCol  = 10
	)

	for _, tc := range []struct {
		name string
		r    rune
		// category is the name scanFile must report. Empty means the opposite
		// assertion: scanFile must stay SILENT about this codepoint.
		category string
	}{
		{name: "Zs/NO-BREAK SPACE", r: '\u00a0', category: "Zs"},
		{name: "Zs/IDEOGRAPHIC SPACE", r: '\u3000', category: "Zs"},
		{name: "Zl/LINE SEPARATOR", r: '\u2028', category: "Zl"},
		{name: "Zp/PARAGRAPH SEPARATOR", r: '\u2029', category: "Zp"},
		{name: "Cf/SOFT HYPHEN", r: '\u00ad', category: "Cf"},
		{name: "Cf/ZERO WIDTH NO-BREAK SPACE", r: '\ufeff', category: "Cf"},
		{name: "Cc/NEXT LINE", r: '\u0085', category: "Cc"},

		// listedBlanks, one row per entry and both ends of every range, so
		// deleting an entry or narrowing a range fails here.
		{name: "listed/COMBINING GRAPHEME JOINER", r: '\u034f', category: "Mn, listed"},
		{name: "listed/HANGUL CHOSEONG FILLER", r: '\u115f', category: "Lo, listed"},
		{name: "listed/HANGUL JUNGSEONG FILLER", r: '\u1160', category: "Lo, listed"},
		{name: "listed/KHMER VOWEL INHERENT AQ", r: '\u17b4', category: "Mn, listed"},
		{name: "listed/KHMER VOWEL INHERENT AA", r: '\u17b5', category: "Mn, listed"},
		{name: "listed/MONGOLIAN FREE VARIATION SELECTOR ONE", r: '\u180b', category: "Mn, listed"},
		{name: "listed/MONGOLIAN FREE VARIATION SELECTOR THREE", r: '\u180d', category: "Mn, listed"},
		{name: "listed/MONGOLIAN FREE VARIATION SELECTOR FOUR", r: '\u180f', category: "Mn, listed"},
		{name: "listed/BRAILLE PATTERN BLANK", r: '\u2800', category: "So, listed"},
		{name: "listed/HANGUL FILLER", r: '\u3164', category: "Lo, listed"},
		{name: "listed/VARIATION SELECTOR-1", r: '\ufe00', category: "Mn, listed"},
		{name: "listed/VARIATION SELECTOR-16 with no emoji before it", r: '\ufe0f', category: "Mn, listed"},
		{name: "listed/HALFWIDTH HANGUL FILLER", r: '\uffa0', category: "Lo, listed"},
		{name: "listed/VARIATION SELECTOR-17", r: '\U000e0100', category: "Mn, listed"},
		{name: "listed/VARIATION SELECTOR-256", r: '\U000e01ef', category: "Mn, listed"},

		// Left alone deliberately. These rows are why the rule can be stated
		// as "renders as nothing" rather than "is not ASCII": a diacritic and
		// a Greek letter are both perfectly visible.
		{name: "Mn/COMBINING ACUTE ACCENT renders as a visible diacritic", r: '\u0301'},
		{name: "Ll/GREEK SMALL LETTER ALPHA is the point of its row", r: '\u03b1'},
		{name: "Pd/EM DASH is the point of its row", r: '\u2014'},
		// The list widens Lo, So and Mn by codepoint, not wholesale: a CJK
		// ideograph, an emoji and a variation selector's neighbours stay legal.
		{name: "Lo/CJK ideograph is not listed", r: '\u65e5'},
		{name: "So/emoji is not listed", r: '\U0001f600'},
		{name: "Mn/just below VARIATION SELECTOR-1", r: '\ufdff'},
		{name: "Mn/just above VARIATION SELECTOR-16", r: '\ufe10'},

		// ASCII controls are category Cc too. What excludes them is scanFile's
		// r > unicode.MaxASCII test and not blankCategory, and condemning them
		// would condemn every tab and carriage return in the tree -- which is
		// exactly why that test and the Cc entry are a pair.
		{name: "Cc/TAB is below the ASCII cut", r: '\t'},
		{name: "Cc/CARRIAGE RETURN is below the ASCII cut", r: '\r'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanFile("f.go", []byte(before+string(tc.r)+after))

			if tc.category == "" {
				if len(got) != 0 {
					t.Fatalf("scanFile reported U+%04X, which this rule deliberately leaves alone: %s",
						tc.r, strings.Join(got, "; "))
				}
				return
			}

			want := fmt.Sprintf("f.go:%d:%d: raw U+%04X (%s)", wantLine, wantCol, tc.r, tc.category)
			if len(got) != 1 || got[0] != want {
				t.Fatalf("scanFile = %q, want exactly [%q]", got, want)
			}
		})
	}
}

// TestScanFileExemptsEmojiPresentationSelectors pins blankCategory's one
// carve-out, and pins it narrowly. U+FE0E and U+FE0F ask the character
// IMMEDIATELY before them to be drawn as text or as an emoji, so after an So
// symbol they are part of a visible glyph and an emoji row carrying one must
// pass. Anywhere else -- after a letter, after another selector, at the start
// of a literal -- they are as invisible as every other listed codepoint, and
// the remaining selectors (U+FE00..FE0D) have no emoji role at all.
func TestScanFileExemptsEmojiPresentationSelectors(t *testing.T) {
	const (
		before   = "package p\n\nvar _ = \""
		after    = "\"\n"
		wantLine = 3
	)

	for _, tc := range []struct {
		name  string
		probe string
		// want is the expected report, column and codepoint included; empty
		// means scanFile must stay silent.
		want string
	}{
		{name: "WARNING SIGN + VS16 is an emoji", probe: "\u26a0\ufe0f"},
		{name: "HEAVY BLACK HEART + VS16 is an emoji", probe: "\u2764\ufe0f"},
		{name: "WHITE HEAVY CHECK MARK + VS16 is an emoji", probe: "\u2705\ufe0f"},
		{name: "HEAVY BLACK HEART + VS15 asks for text presentation", probe: "\u2764\ufe0e"},
		{name: "VS16 after an ASCII letter", probe: "a\ufe0f", want: "11: raw U+FE0F (Mn, listed)"},
		{name: "VS16 after a Greek letter", probe: "\u03b1\ufe0f", want: "11: raw U+FE0F (Mn, listed)"},
		{name: "VS16 after VS15, not after the emoji", probe: "\u2764\ufe0e\ufe0f", want: "12: raw U+FE0F (Mn, listed)"},
		{name: "VS1 after an emoji has no presentation role", probe: "\u2764\ufe00", want: "11: raw U+FE00 (Mn, listed)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scanFile("f.go", []byte(before+tc.probe+after))

			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("scanFile flagged an emoji presentation sequence: %s", strings.Join(got, "; "))
				}
				return
			}

			want := fmt.Sprintf("f.go:%d:%s", wantLine, tc.want)
			if len(got) != 1 || got[0] != want {
				t.Fatalf("scanFile = %q, want exactly [%q]", got, want)
			}
		})
	}
}

// TestListedBlanksAreWhatTheyClaim keeps listedBlanks honest as a TABLE:
// every codepoint it lists carries the category its entry names (so a report
// never mislabels one), none is already caught by the five categories (so an
// entry is never dead weight), and the entries are sorted and disjoint (so a
// reader can audit the list by eye).
func TestListedBlanksAreWhatTheyClaim(t *testing.T) {
	if len(listedBlanks) == 0 {
		t.Fatal("listedBlanks is empty")
	}
	var prevHi rune = -1
	for _, e := range listedBlanks {
		if e.lo > e.hi || e.lo <= prevHi {
			t.Fatalf("entry U+%04X..U+%04X is inverted, unsorted or overlaps the one before it", e.lo, e.hi)
		}
		prevHi = e.hi
		table, ok := unicode.Categories[e.category]
		if !ok {
			t.Fatalf("entry U+%04X..U+%04X names unknown category %q", e.lo, e.hi, e.category)
		}
		for r := e.lo; r <= e.hi; r++ {
			if !unicode.Is(table, r) {
				t.Errorf("U+%04X is listed as %s but is not in that category", r, e.category)
			}
			// blankCategory tries the five categories first, so a codepoint
			// they already catch never reports as listed.
			if got, _ := blankCategory(-1, r); got != e.category+", listed" {
				t.Errorf("U+%04X is listed but blankCategory reports %q: the five categories already forbid it", r, got)
			}
		}
	}
}

// scanFile reports every offending codepoint in src, anchored by line and by
// rune column. Both are 1-based. The column counts RUNES, not bytes -- unlike
// the Go compiler and most Go tooling, which report byte columns. Whoever
// reads this report is hunting a character they cannot see, so a character
// count is the more useful of the two; just do not expect it to agree with a
// compiler error on the same line.
func scanFile(rel string, src []byte) []string {
	var out []string
	line, col := 1, 1
	// prev is the rune decoded just before this one, which is all
	// blankCategory's emoji carve-out needs to see.
	prev := rune(-1)
	for i := 0; i < len(src); {
		r, size := utf8.DecodeRune(src[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			// Go source must be valid UTF-8, so the compiler never lets one of
			// these reach a build -- but a file this test can read is a file it
			// should report on rather than silently walk past.
			out = append(out, fmt.Sprintf("%s:%d:%d: invalid UTF-8 byte %#02x", rel, line, col, src[i]))
		case r == '\n':
			line, col = line+1, 0
		case r > unicode.MaxASCII:
			if name, blank := blankCategory(prev, r); blank {
				out = append(out, fmt.Sprintf("%s:%d:%d: raw U+%04X (%s)", rel, line, col, r, name))
			}
		}
		prev = r
		i += size
		col++
	}
	return out
}

// blankCategory names the category that makes r render as nothing, and
// reports whether any did. Answering both at once is deliberate: a separate
// predicate would either duplicate this table or leave the name lookup with a
// fallthrough that its only caller could never reach.
//
// Zs carries U+00A0 and U+3000; Cf carries U+00AD SOFT HYPHEN and U+FEFF; Cc
// is meaningful only for r above ASCII, where it is the C1 block and carries
// U+0085 NEL. Callers owe that ASCII test -- see scanFile.
//
// A listedBlanks hit is reported as its category plus ", listed", because
// that category is NOT forbidden as a whole and the report should not read as
// though it were. prev is the rune immediately before r: U+FE0E and U+FE0F
// after an So symbol are an emoji presentation sequence -- how an emoji asks
// to be drawn in colour, or as text -- so they render as part of a visible
// glyph and are left alone there. Nowhere else.
func blankCategory(prev, r rune) (string, bool) {
	for _, c := range fiveBlankCategories {
		if unicode.Is(c.table, r) {
			return c.name, true
		}
	}
	for _, e := range listedBlanks {
		if r < e.lo || r > e.hi {
			continue
		}
		if (r == '\ufe0e' || r == '\ufe0f') && unicode.Is(unicode.So, prev) {
			return "", false
		}
		return e.category + ", listed", true
	}
	return "", false
}

// fiveBlankCategories are the Unicode categories forbidden whole: every
// codepoint in them above ASCII renders as nothing, or as a line break a
// reader cannot see.
var fiveBlankCategories = []struct {
	name  string
	table *unicode.RangeTable
}{
	{"Zs", unicode.Zs}, {"Zl", unicode.Zl}, {"Zp", unicode.Zp},
	{"Cf", unicode.Cf}, {"Cc", unicode.Cc},
}

// listedBlanks are the codepoints that render as nothing from categories too
// populous to forbid whole -- Lo, So and Mn hold the CJK, emoji and
// diacritics this module's corpora carry on purpose. Sorted and disjoint;
// each entry names its real category, and TestListedBlanksAreWhatTheyClaim
// checks both. It is a list of known blanks, so a codepoint missing from it
// is a gap to add here rather than a hole in the reasoning.
var listedBlanks = []struct {
	category string
	lo, hi   rune
}{
	{"Mn", '\u034f', '\u034f'},         // COMBINING GRAPHEME JOINER
	{"Lo", '\u115f', '\u1160'},         // HANGUL CHOSEONG FILLER, HANGUL JUNGSEONG FILLER
	{"Mn", '\u17b4', '\u17b5'},         // KHMER VOWEL INHERENT AQ, AA
	{"Mn", '\u180b', '\u180d'},         // MONGOLIAN FREE VARIATION SELECTOR ONE..THREE
	{"Mn", '\u180f', '\u180f'},         // MONGOLIAN FREE VARIATION SELECTOR FOUR (U+180E is Cf)
	{"So", '\u2800', '\u2800'},         // BRAILLE PATTERN BLANK
	{"Lo", '\u3164', '\u3164'},         // HANGUL FILLER
	{"Mn", '\ufe00', '\ufe0f'},         // VARIATION SELECTOR-1..16 (FE0E/FE0F: see blankCategory)
	{"Lo", '\uffa0', '\uffa0'},         // HALFWIDTH HANGUL FILLER
	{"Mn", '\U000e0100', '\U000e01ef'}, // VARIATION SELECTOR-17..256
}

// TestScanModuleSkipsANestedCheckout pins bead tevel-k9ta3 on this walk: a
// plainly-named directory holding a .git entry -- a linked worktree's file or
// a clone's directory -- is another checkout, and its source is not policed
// here. Every planted file carries the same raw violation, so a skip shows as
// a missing scan and a missing violation, and the kept file anchors that the
// walk did work at all.
func TestScanModuleSkipsANestedCheckout(t *testing.T) {
	const leak = "package p\n\nvar _ = \"\u00a0\"\n"
	fsys := fstest.MapFS{
		"kept.go":                {Data: []byte(leak)},
		"worktree/.git":          {Data: []byte("gitdir: /elsewhere/.git/worktrees/worktree\n")},
		"worktree/leak.go":       {Data: []byte(leak)},
		"clone/.git/HEAD":        {Data: []byte("ref: refs/heads/main\n")},
		"clone/leak.go":          {Data: []byte(leak)},
		"plain/leak.go":          {Data: []byte(leak)},
		"plain/sub/.git/x/y.txt": {Data: []byte("not a checkout root of plain\n")},
	}

	result := scanModule(t, fsys)

	for file, want := range map[string]bool{
		"kept.go":          true,
		"worktree/leak.go": false,
		"clone/leak.go":    false,
		// plain is not a checkout: the .git entry belongs to plain/sub.
		"plain/leak.go": true,
	} {
		if result.scanned[file] != want {
			t.Errorf("scanned %s = %v, want %v; scanned = %v", file, result.scanned[file], want, result.scanned)
		}
	}
	if len(result.violations) != 2 {
		t.Errorf("violations = %v, want exactly kept.go and plain/leak.go", result.violations)
	}
}
