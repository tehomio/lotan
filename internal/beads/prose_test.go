package beads

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func prose(id, desc string, opts ...BeadOption) Record {
	return Bead(id, id, append([]BeadOption{WithField("description", desc)}, opts...)...)
}

func extRef(id, ref string, opts ...BeadOption) Record {
	return Bead(id, id, append([]BeadOption{WithField("external_ref", ref)}, opts...)...)
}

func assertProse(t *testing.T, got, want map[string][]string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ProseBlockers = %v, want %v", got, want)
	}
}

func TestProseBlockersDirectionalHeadingList(t *testing.T) { // T1
	ready := []Record{prose("tevel-a", "## Depends on\n\n- #357 (account)\n- tevel-b\n")}
	unf := []Record{extRef("tevel-z", "gh-357"), Bead("tevel-b", "b")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-b", "tevel-z"}})
}

func TestProseBlockersHeadingWithInlineRefs(t *testing.T) { // T2
	ready := []Record{prose("tevel-a", "## Depends on: #357, #358")}
	unf := []Record{extRef("tevel-x", "gh-357"), extRef("tevel-y", "gh-358")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-x", "tevel-y"}})
}

func TestProseBlockersClauseSectionDirection(t *testing.T) { // T3
	ready := []Record{prose("tevel-a", "## Dependencies\nBlocked by #335. Blocks #338.")}
	unf := []Record{extRef("tevel-c", "gh-335"), extRef("tevel-d", "gh-338")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-c"}})
}

func TestProseBlockersListClause(t *testing.T) { // T4
	ready := []Record{prose("tevel-a", "## Dependencies\nBlocked by:\n- tevel-b\n- tevel-c\n\nBlocks tevel-d")}
	unf := []Record{Bead("tevel-b", "b"), Bead("tevel-c", "c"), Bead("tevel-d", "d")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}})
}

func TestProseBlockersClosedAndUnknownAreSatisfied(t *testing.T) { // T5
	desc := "## Depends on\n- tevel-gone\n- #999\n- #appside\n- tevel-shut\n- #500\n"
	ready := []Record{prose("tevel-a", desc)}
	unf := []Record{Bead("tevel-shut", "s", WithStatus("closed")), extRef("tevel-ext", "gh-500", WithStatus("closed"))}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{})
}

func TestProseBlockersExistingEdgeSuppresses(t *testing.T) { // T6
	desc := "## Depends on\n- tevel-b\n"
	unf := []Record{Bead("tevel-b", "b")}

	got := ProseBlockers([]Record{prose("tevel-a", desc, WithBlockedBy("tevel-b"))}, unf)
	assertProse(t, got, map[string][]string{})

	show := prose("tevel-a", desc, WithField("dependencies", []Dependency{{ID: "tevel-b", DependencyType: "blocks"}}))
	assertProse(t, ProseBlockers([]Record{show}, unf), map[string][]string{})

	rel := prose("tevel-a", desc, WithField("dependencies", []Dependency{{ID: "tevel-b", DependencyType: "related"}}))
	assertProse(t, ProseBlockers([]Record{rel}, unf), map[string][]string{"tevel-a": {"tevel-b"}})
}

func TestProseBlockersSelfAndParentIgnored(t *testing.T) { // T7
	r := prose("tevel-a", "## Depends on\n- tevel-a\n- tevel-p\n", WithField("parent", "tevel-p"))
	assertProse(t, ProseBlockers([]Record{r}, []Record{Bead("tevel-p", "p")}), map[string][]string{})
}

func TestProseBlockersEveryAncestorIgnored(t *testing.T) { // T7b
	g := Bead("tevel-g", "g")
	s := Bead("tevel-s", "s", WithField("parent", "tevel-g"))
	child := func(parent string) Record {
		return prose("tevel-s.1", "## Depends on\n- tevel-g\n", WithField("parent", parent))
	}
	assertProse(t, ProseBlockers([]Record{child("tevel-s")}, []Record{g, s}), map[string][]string{})
	assertProse(t, ProseBlockers([]Record{child("")}, []Record{g, s}),
		map[string][]string{"tevel-s.1": {"tevel-g"}})

	x := prose("tevel-x", "## Depends on\n- tevel-y\n", WithField("parent", "tevel-y"))
	y := Bead("tevel-y", "y", WithField("parent", "tevel-x"))
	assertProse(t, ProseBlockers([]Record{x}, []Record{y}), map[string][]string{})
}

func TestProseBlockersOutsideSectionFenceOrOtherHeading(t *testing.T) { // T8
	desc := "Blocked by tevel-b\n\n## Notes\n```\n## Depends on\n- tevel-b\n```\n\n## Follow-up\n- tevel-b\n"
	assertProse(t, ProseBlockers([]Record{prose("tevel-a", desc)}, []Record{Bead("tevel-b", "b")}),
		map[string][]string{})
}

func TestProseBlockersReadyOnlyUniverse(t *testing.T) { // T9
	ready := []Record{prose("tevel-a", "## Depends on\n- tevel-b\n"), Bead("tevel-b", "b")}
	assertProse(t, ProseBlockers(ready, nil), map[string][]string{"tevel-a": {"tevel-b"}})
}

func TestProseBlockersVgg5Shape(t *testing.T) { // T10
	ready := []Record{prose("tevel-vgg.5", "## Dependencies\nBlocked by #367. The deletion is cutover-gated by #369.\n")}
	assertProse(t, ProseBlockers(ready, []Record{Bead("tevel-q", "q")}), map[string][]string{})
	unf := []Record{extRef("tevel-r", "gh-367"), extRef("tevel-s", "gh-369")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-vgg.5": {"tevel-r"}})
}

func TestProseBlockersIDsWithDots(t *testing.T) { // T11
	ready := []Record{prose("tevel-a", "## Dependencies\nBlocked by tevel-dpgpp.1, tevel-dpgpp.2, and tevel-dpgpp.3.\n")}
	unf := []Record{Bead("tevel-dpgpp.1", "1"), Bead("tevel-dpgpp.2", "2"), Bead("tevel-dpgpp.3", "3")}
	assertProse(t, ProseBlockers(ready, unf),
		map[string][]string{"tevel-a": {"tevel-dpgpp.1", "tevel-dpgpp.2", "tevel-dpgpp.3"}})
}

func TestProseBlockersUnifiMCPFamily(t *testing.T) { // T12
	ready := []Record{
		extRef("tevel-l61", "gh-358", WithField("description", "## Depends on\n\n- #357 (dedicated read-only local account)\n"),
			WithBlockedBy("tevel-zexm7", "tevel-7brd", "tevel-mol-epqq")),
		extRef("tevel-guw", "gh-359", WithField("description", "## Depends on\n\n- #357, #358\n"),
			WithBlockedBy("tevel-l61", "tevel-mol-bylv")),
		extRef("tevel-vgg.5", "gh-368", WithField("parent", "tevel-boqrv"),
			WithField("description", "## Dependencies\nBlocked by #367. The deletion is cutover-gated by #369.\n"),
			WithBlockedBy("tevel-lik", "tevel-4rr.9")),
	}
	assertProse(t, ProseBlockers(ready, nil), map[string][]string{})

	unf := []Record{extRef("tevel-0lr", "gh-357")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{
		"tevel-l61": {"tevel-0lr"},
		"tevel-guw": {"tevel-0lr"},
	})
}

func TestProseBlockersNormalisations(t *testing.T) { // PBP-1, PBP-2, PBP-4
	z357 := func() Record { return extRef("tevel-z", "gh-357") }
	b := func() Record { return Bead("tevel-b", "b") }
	cases := []struct {
		name  string
		ready []Record
		unf   []Record
		want  map[string][]string
	}{
		{"dedupe same bead named twice", []Record{prose("tevel-a", "## Depends on\n- #357\n- tevel-z")},
			[]Record{z357()}, map[string][]string{"tevel-a": {"tevel-z"}}},
		{"status case and whitespace", []Record{prose("tevel-a", "## Depends on\n- tevel-b")},
			[]Record{Bead("tevel-b", "b", WithStatus("Closed "))}, map[string][]string{}},
		{"external ref case and whitespace", []Record{prose("tevel-a", "## Depends on\n- #357")},
			[]Record{extRef("tevel-z", "GH-357 ")}, map[string][]string{"tevel-a": {"tevel-z"}}},
		{"tilde fence hides heading", []Record{prose("tevel-a", "## Depends on\n~~~\n## Notes\n~~~\n- tevel-b")},
			[]Record{b()}, map[string][]string{"tevel-a": {"tevel-b"}}},
		{"semicolon ends clause", []Record{prose("tevel-a", "## Dependencies\nBlocked by tevel-b; see tevel-c")},
			[]Record{b(), Bead("tevel-c", "c")}, map[string][]string{"tevel-a": {"tevel-b"}}},
		{"crlf descriptions", []Record{prose("tevel-a", "## Dependencies\r\nBlocked by:\r\n- tevel-b\r\n\r\nBlocks tevel-c\r\n")},
			[]Record{b(), Bead("tevel-c", "c")}, map[string][]string{"tevel-a": {"tevel-b"}}},
		{"crlf fence", []Record{prose("tevel-a", "## Depends on\r\n```\r\n## Notes\r\n```\r\n- tevel-b\r\n")},
			[]Record{b()}, map[string][]string{"tevel-a": {"tevel-b"}}},
		{"closing hashes on heading", []Record{prose("tevel-a", "## Depends on ##\n- tevel-b")},
			[]Record{b()}, map[string][]string{"tevel-a": {"tevel-b"}}},
		{"duplicate external ref first wins", []Record{prose("tevel-a", "## Depends on\n- #357")},
			[]Record{extRef("tevel-m", "gh-357"), extRef("tevel-n", "gh-357")}, map[string][]string{"tevel-a": {"tevel-m"}}},
		{"empty id record skipped as target", []Record{prose("tevel-a", "## Depends on\n- #357")},
			[]Record{extRef("", "gh-357"), z357()}, map[string][]string{"tevel-a": {"tevel-z"}}},
		{"empty id ready record skipped", []Record{prose("", "## Depends on\n- #357")},
			[]Record{z357()}, map[string][]string{}},
		{"star and plus list markers", []Record{prose("tevel-a", "## Dependencies\nBlocked by:\n* tevel-b\n+ tevel-c\n\nBlocks tevel-d")},
			[]Record{b(), Bead("tevel-c", "c"), Bead("tevel-d", "d")}, map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assertProse(t, ProseBlockers(tc.ready, tc.unf), tc.want) })
	}
}

func TestProseBlockersDirectionalPrefixesAndTriggers(t *testing.T) { // PBP-3
	unf := []Record{Bead("tevel-b", "b")}
	want := map[string][]string{"tevel-a": {"tevel-b"}}
	for _, h := range []string{"Depends on", "Blocked by", "Blocked on", "Prerequisite", "Prerequisites", "Requires"} {
		t.Run("heading "+h, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", "## "+h+"\n- tevel-b")}, unf), want)
		})
	}
	for _, trig := range []string{"depends on", "blocked by", "blocked on", "requires"} {
		t.Run("trigger "+trig, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", "## Dependencies\nThis "+trig+" tevel-b.")}, unf), want)
		})
	}
}

func TestProseBlockersBlankLineEndsListClause(t *testing.T) {
	ready := []Record{prose("tevel-a", "## Dependencies\nBlocked by:\n- tevel-b\n\nBlocks:\n- tevel-d")}
	unf := []Record{Bead("tevel-b", "b"), Bead("tevel-d", "d")}
	assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-b"}})
}

func TestProseBlockersFencedTextNotCounted(t *testing.T) {
	unf := []Record{Bead("tevel-p", "p"), Bead("tevel-q", "q")}
	cases := []struct {
		name string
		desc string
		want map[string][]string
	}{
		{"directional body fenced ref", "## Depends on\ntevel-p\n```\ntevel-q\n```",
			map[string][]string{"tevel-a": {"tevel-p"}}},
		{"directional body unfenced twin", "## Depends on\ntevel-p\n\ntevel-q\n",
			map[string][]string{"tevel-a": {"tevel-p", "tevel-q"}}},
		{"clause trigger fenced", "## Dependencies\n```\ndepends on tevel-p\n```",
			map[string][]string{}},
		{"clause trigger unfenced twin", "## Dependencies\n\ndepends on tevel-p\n",
			map[string][]string{"tevel-a": {"tevel-p"}}},
		{"tilde fence directional", "## Depends on\n~~~\ntevel-q\n~~~\n- tevel-p",
			map[string][]string{"tevel-a": {"tevel-p"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", tc.desc)}, unf), tc.want)
		})
	}
}

func TestProseBlockersOppositeDirectionCut(t *testing.T) {
	unf := []Record{
		Bead("tevel-p", "p"), Bead("tevel-q", "q"), Bead("tevel-blocks", "bl"), Bead("tevel-r", "r"),
		extRef("tevel-c", "gh-335"), extRef("tevel-d", "gh-338"),
	}
	cases := []struct {
		name string
		desc string
		want map[string][]string
	}{
		{"directional body sentence", "## Blocked by\n#335. Blocks #338.",
			map[string][]string{"tevel-a": {"tevel-c"}}},
		{"directional body twin without blocks", "## Blocked by\n#335. Also #338.",
			map[string][]string{"tevel-a": {"tevel-c", "tevel-d"}}},
		{"inline clause", "## Dependencies\nDepends on tevel-p and blocks tevel-q.",
			map[string][]string{"tevel-a": {"tevel-p"}}},
		{"inline clause twin without blocks", "## Dependencies\nDepends on tevel-p and tevel-q.",
			map[string][]string{"tevel-a": {"tevel-p", "tevel-q"}}},
		{"directional list item", "## Depends on\n- tevel-p (blocks tevel-q)",
			map[string][]string{"tevel-a": {"tevel-p"}}},
		{"directional cut is per line", "## Depends on\n- tevel-p (blocks tevel-q)\n- tevel-r",
			map[string][]string{"tevel-a": {"tevel-p", "tevel-r"}}},
		{"list clause item", "## Dependencies\nBlocked by:\n- tevel-p (Blocks tevel-q)\n- tevel-r",
			map[string][]string{"tevel-a": {"tevel-p", "tevel-r"}}},
		{"blocked by heading is not blocks", "## Blocked by\n- tevel-p\n- tevel-q",
			map[string][]string{"tevel-a": {"tevel-p", "tevel-q"}}},
		{"blocks inside an id is not the word", "## Depends on\n- tevel-blocks\n- tevel-p",
			map[string][]string{"tevel-a": {"tevel-blocks", "tevel-p"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", tc.desc)}, unf), tc.want)
		})
	}
}

func TestProseBlockersClauseTriggerAfterBlocksNotCounted(t *testing.T) {
	unf := []Record{Bead("tevel-p", "p"), Bead("tevel-q", "q")}
	cut := []Record{prose("tevel-a", "## Dependencies\nBlocks tevel-q, which depends on tevel-p.")}
	assertProse(t, ProseBlockers(cut, unf), map[string][]string{})
	twin := []Record{prose("tevel-a", "## Dependencies\nThis depends on tevel-p.")}
	assertProse(t, ProseBlockers(twin, unf), map[string][]string{"tevel-a": {"tevel-p"}})
}

func TestProseBlockersOppositeDirectionWords(t *testing.T) {
	unf := []Record{Bead("tevel-p", "p"), Bead("tevel-q", "q")}
	for _, word := range []string{"unblocks", "blocking", "Unblocks", "BLOCKING"} {
		ready := []Record{prose("tevel-a", "## Depends on\n- tevel-p ("+word+" tevel-q)")}
		assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-p"}})
	}
	// Twin: the words that must NOT cut keep tevel-q.
	for _, word := range []string{"blocked by", "blocked on", "Blocked", "blockingly"} {
		ready := []Record{prose("tevel-a", "## Depends on\n- tevel-p ("+word+" tevel-q)")}
		assertProse(t, ProseBlockers(ready, unf), map[string][]string{"tevel-a": {"tevel-p", "tevel-q"}})
	}
}

// allocatedBy returns the bytes f allocates on the heap.
func allocatedBy(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestProseBlockersAdversarialDescriptionIsLinear(t *testing.T) {
	// Each shape once cost tens of seconds and gigabytes at 64 KiB: every
	// trigger re-scanned (and re-split) the rest of its section. Quadrupling
	// the input must at most ~quadruple the bytes allocated (a quadratic parse
	// gives ~16x); a ratio, unlike an absolute limit, survives -race
	// instrumentation. The result is asserted too, so the parse is not empty.
	unf := []Record{extRef("tevel-z", "gh-1"), Bead("tevel-b", "b")}
	want := map[string][]string{"tevel-a": {"tevel-z"}}
	cases := []struct {
		name  string
		build func(size int) string
	}{
		{"list items ending in a trigger", func(n int) string {
			return "## Dependencies\n" + strings.Repeat("- #1 requires\n", n/14)
		}},
		{"bare triggers", func(n int) string { return "## Dependencies\nRequires #1.\n" + strings.Repeat("requires\n", n/9) }},
		{"one line of triggers", func(n int) string { return "## Dependencies\nRequires #1 " + strings.Repeat("requires ", n/9) }},
		{"blank lines after triggers", func(n int) string {
			return "## Dependencies\nRequires #1.\n" + strings.Repeat("requires:\n\n\n", n/12)
		}},
	}
	parse := func(t *testing.T, desc string) (uint64, time.Duration) {
		t.Helper()
		var got map[string][]string
		start := time.Now()
		n := allocatedBy(func() { got = ProseBlockers([]Record{prose("tevel-a", desc)}, unf) })
		elapsed := time.Since(start)
		assertProse(t, got, want)
		return n, elapsed
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			small, _ := parse(t, tc.build(maxProseBytes/4))
			large, elapsed := parse(t, tc.build(maxProseBytes))
			if large > 8*small {
				t.Errorf("64 KiB allocated %d bytes, 16 KiB %d: ratio %.1f, want <= 8 (linear)",
					large, small, float64(large)/float64(small))
			}
			if elapsed > 5*time.Second { // milliseconds expected; generous for -race and loaded CI
				t.Errorf("64 KiB took %v", elapsed)
			}
		})
	}
	t.Run("beyond the cap costs no more", func(t *testing.T) {
		build := cases[1].build
		capped, _ := parse(t, build(maxProseBytes))
		huge, _ := parse(t, build(1<<24))
		if huge > 2*capped {
			t.Errorf("16 MiB allocated %d bytes, 64 KiB %d: want <= 2x", huge, capped)
		}
	})
}

func BenchmarkProseBlockersTriggerDenseLine(b *testing.B) {
	unf := []Record{extRef("tevel-z", "gh-1")}
	for _, size := range []int{16 << 10, 32 << 10, 64 << 10} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			desc := "## Dependencies\nRequires #1 " + strings.Repeat("requires ", (size-32)/9)
			ready := []Record{prose("tevel-a", desc)}
			b.SetBytes(int64(len(desc)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ProseBlockers(ready, unf)
			}
		})
	}
}

func TestProseBlockersDescriptionCap(t *testing.T) {
	unf := []Record{Bead("tevel-b", "b")}
	head := "## Depends on\n"
	ref := "- tevel-b"
	pad := func(n int) string { return strings.Repeat("x\n", n/2) + strings.Repeat("\n", n%2) }

	within := head + pad(maxProseBytes-len(head)-len(ref)) + ref
	if len(within) != maxProseBytes {
		t.Fatalf("fixture: len %d", len(within))
	}
	assertProse(t, ProseBlockers([]Record{prose("tevel-a", within)}, unf), map[string][]string{"tevel-a": {"tevel-b"}})

	beyond := head + pad(maxProseBytes-len(head)) + ref
	assertProse(t, ProseBlockers([]Record{prose("tevel-a", beyond)}, unf), map[string][]string{})
}

func TestCapProseCutsOnRuneBoundary(t *testing.T) {
	straddling := strings.Repeat("a", maxProseBytes-1) + "é" // é is 2 bytes; ends past the cap
	if got := capProse(straddling); len(got) != maxProseBytes-1 || !utf8.ValidString(got) {
		t.Errorf("capProse(straddling) len %d valid %v", len(got), utf8.ValidString(got))
	}
	fits := strings.Repeat("a", maxProseBytes-2) + "é"
	if got := capProse(fits); got != fits {
		t.Errorf("capProse(fits) len %d, want %d", len(got), len(fits))
	}
}

func TestProseBlockersListClauseShapes(t *testing.T) {
	unf := []Record{Bead("tevel-b", "b"), Bead("tevel-c", "c"), Bead("tevel-d", "d"), Bead("tevel-e", "e")}
	cases := []struct {
		name string
		desc string
		want map[string][]string
	}{
		{"ordered list markers", "## Dependencies\nBlocked by:\n1. tevel-b\n2) tevel-c\n\nBlocks tevel-d",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"number without marker ends the list", "## Dependencies\nBlocked by:\n1. tevel-b\n2024 tevel-c\n1.5 tevel-d",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"blank lines before the first item", "## Dependencies\nBlocked by:\n\n\n- tevel-b\n- tevel-c",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"blank lines then prose is no list", "## Dependencies\nBlocked by:\n\nSee tevel-b",
			map[string][]string{}},
		{"nested list", "## Dependencies\nBlocked by:\n- tevel-b\n  - tevel-c\n    1. tevel-d\n\n- tevel-e",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c", "tevel-d"}}},
		{"trigger inside a list item", "## Dependencies\nBlocked by:\n- tevel-b, which requires\n- tevel-c",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"trigger ending a list opens the next", "## Dependencies\nBlocked by:\n- tevel-b, which requires\n\n- tevel-c",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"trigger ending a list twin", "## Dependencies\nBlocked by:\n- tevel-b\n\n- tevel-c",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"second trigger in an inline clause", "## Dependencies\nDepends on tevel-b, which depends on tevel-c.",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"bare trigger ending an inline clause opens a list", "## Dependencies\nDepends on tevel-b, which requires:\u2003\n- tevel-c\n\n- tevel-d",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"inline trigger does not open following list", "## Dependencies\nDepends on tevel-b, which requires tevel-c.\n- tevel-d",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
		{"directional nested list", "## Depends on\n- tevel-b\n  - tevel-c",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-c"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", tc.desc)}, unf), tc.want)
		})
	}
}

func TestProseBlockersAncestorAboveClosedParentReported(t *testing.T) {
	// Ancestors are walked through non-closed records only: the closed parent
	// tevel-s is absent from the universe, so its open parent tevel-g is not
	// known to be an ancestor and is reported.
	child := prose("tevel-s.1", "## Depends on\n- tevel-g\n", WithField("parent", "tevel-s"))
	g := Bead("tevel-g", "g")
	closed := Bead("tevel-s", "s", WithField("parent", "tevel-g"), WithStatus("closed"))
	assertProse(t, ProseBlockers([]Record{child}, []Record{g, closed}), map[string][]string{"tevel-s.1": {"tevel-g"}})

	open := Bead("tevel-s", "s", WithField("parent", "tevel-g"))
	assertProse(t, ProseBlockers([]Record{child}, []Record{g, open}), map[string][]string{})
}

func TestProseBlockersMirroredIssueShapes(t *testing.T) {
	unf := []Record{
		Bead("tevel-b", "b"), Bead("tevel-q", "q"), Bead("tevel-x", "x"),
		extRef("tevel-c", "gh-335"), extRef("tevel-d", "gh-338"),
	}
	cases := []struct {
		name string
		desc string
		want map[string][]string
	}{
		// Known false positive, pinned: headings are directional by prefix, so
		// a heading that merely starts with a directional word counts.
		{"heading starting with requires", "## Requires approval\n- tevel-b",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"heading starting with requires twin", "## Approval\n- tevel-b",
			map[string][]string{}},
		{"heading starting with prerequisite", "## Prerequisite check results\nAll green; tevel-b passed",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"heading starting with prerequisite twin", "## Check results\nAll green; tevel-b passed",
			map[string][]string{}},
		// Known false positive, pinned: any trigger word opens a clause.
		{"ordinary sentence under dependencies", "## Dependencies\nThis requires care, see tevel-x",
			map[string][]string{"tevel-a": {"tevel-x"}}},
		{"ordinary sentence twin without trigger", "## Dependencies\nThis needs care, see tevel-x",
			map[string][]string{}},
		{"unclosed fence swallows the rest", "## Depends on\n- tevel-b\n```\n- tevel-q\n## Depends on\n- tevel-x",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"closed fence twin", "## Depends on\n- tevel-b\n```\nx\n```\n- tevel-q\n## Depends on\n- tevel-x",
			map[string][]string{"tevel-a": {"tevel-b", "tevel-q", "tevel-x"}}},
		{"four-space indent is not a heading", "    ## Depends on\n- tevel-b",
			map[string][]string{}},
		{"three-space indent twin", "   ## Depends on\n- tevel-b",
			map[string][]string{"tevel-a": {"tevel-b"}}},
		{"heading with trailing clause", "## Dependencies — Blocked by #335. Blocks #338.",
			map[string][]string{"tevel-a": {"tevel-c"}}},
		{"heading with trailing clause twin", "## Notes — Blocked by #335. Blocks #338.",
			map[string][]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertProse(t, ProseBlockers([]Record{prose("tevel-a", tc.desc)}, unf), tc.want)
		})
	}
}

func TestProseBlockersIDsResolveWithinOwnPrefix(t *testing.T) {
	// By design a bead id resolves only within the naming bead's own prefix;
	// "#N" resolves across prefixes through the external ref.
	unf := []Record{Bead("app-x", "x"), extRef("app-y", "gh-7"), Bead("tevel-x", "tx")}
	cross := []Record{prose("tevel-a", "## Depends on\n- app-x\n- #7")}
	assertProse(t, ProseBlockers(cross, unf), map[string][]string{"tevel-a": {"app-y"}})
	same := []Record{prose("tevel-a", "## Depends on\n- tevel-x\n- #7")}
	assertProse(t, ProseBlockers(same, unf), map[string][]string{"tevel-a": {"app-y", "tevel-x"}})
}
