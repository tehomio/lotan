package term

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// T1: the discriminating case — code points, not bytes. "€" (U+20AC) is 3
// bytes in UTF-8, and 200 is not a multiple of 3, so a byte slice lands
// mid-encoding.
func TestHeadCodePointsNotBytes(t *testing.T) {
	in := strings.Repeat("€", 250)
	got := Head(in, 200)
	if utf8.RuneCountInString(got) != 200 {
		t.Fatalf("rune count = %d, want 200", utf8.RuneCountInString(got))
	}
	want := strings.Repeat("€", 200)
	if got != want {
		t.Fatalf("Head returned unexpected string")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("Head returned invalid UTF-8")
	}
}

// T2: shorter than n returns an equal value.
func TestHeadShorterThanN(t *testing.T) {
	if got := Head("abc", 200); got != "abc" {
		t.Fatalf("Head(%q, 200) = %q, want %q", "abc", got, "abc")
	}
	if got := Head("", 200); got != "" {
		t.Fatalf("Head(\"\", 200) = %q, want \"\"", got)
	}
	if got := Head("€€", 5); got != "€€" {
		t.Fatalf("Head(%q, 5) = %q, want %q", "€€", got, "€€")
	}
}

// T3: exact boundary — n+1 and n-1 truncation must both die.
func TestHeadExactBoundary(t *testing.T) {
	if got := Head("abcde", 5); got != "abcde" {
		t.Fatalf("Head(%q, 5) = %q, want %q", "abcde", got, "abcde")
	}
	if got := Head("abcde", 4); got != "abcd" {
		t.Fatalf("Head(%q, 4) = %q, want %q", "abcde", got, "abcd")
	}
	if got := Head("abcde", 0); got != "" {
		t.Fatalf("Head(%q, 0) = %q, want \"\"", "abcde", got)
	}
}

// T6: an invalid byte is exactly ONE code point, and the byte offset stays
// correct as the walk crosses one. utf8.DecodeRuneInString returns
// (utf8.RuneError, 1) for an invalid byte, which is what []rune counted it
// as, so the truncation point does not move.
func TestHeadCountsAnInvalidByteAsOneCodePoint(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
		want []byte
	}{
		{"all invalid", "\xff\xff\xffabc", 3, []byte{0xff, 0xff, 0xff}},
		{"cap between invalid bytes", "\xffa\xffb", 2, []byte{0xff, 'a'}},
		{"n past the rune count", "a\xffb", 100, []byte{'a', 0xff, 'b'}},
		{"multi-byte rune after an invalid byte", "ab\xff€cd", 4, []byte{'a', 'b', 0xff, 0xe2, 0x82, 0xac}},
		{"empty input", "", 5, []byte{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Head(tc.in, tc.n)
			if got != string(tc.want) {
				t.Errorf("Head(%v, %d) = %v, want %v", []byte(tc.in), tc.n, []byte(got), tc.want)
			}
		})
	}
}

// T7: a negative n yields "". This is NOT negative-index slicing,
// which this package deliberately does not implement. It is the consequence
// of dropping the []rune slice: []rune(s)[:n] used to panic on a negative n,
// and the counted walk simply runs zero times. Pinned here so it is behaviour
// rather than an accident.
//
// THE EMPTY STRING IS ASSERTED SEPARATELY, and it is worth being precise about
// what that buys, because it is NOT an independent branch of the current walk:
// kept < n is already false for a negative n, so end < len(s) never gets to
// matter and "" is reached by the same short-circuit "abc" is. Deleting the
// kept < n half is caught by the non-empty cases above, not by this one; and
// deleting the end < len(s) half is caught by NOTHING in this test, precisely
// because a negative n never reaches it.
//
// What it pins is the SHAPE THIS FUNCTION USED TO HAVE. The []rune spelling it
// replaced took an early return guarded by len(runes) <= n, which is FALSE for
// every negative n — so the empty string fell through to string(runes[:n]) and
// panicked exactly like "abc" did. There was no input length that made a
// negative n safe, and the empty string is precisely the input a reader assumes
// a length guard must already cover. Anyone reintroducing a length-guarded fast
// path here trips this case; that is the regression it exists to catch, and the
// reason this function pins Head("", -1) alongside Head("abcdef", -1).
func TestHeadNegativeNYieldsEmpty(t *testing.T) {
	if got := Head("abc", -1); got != "" {
		t.Errorf("Head(%q, -1) = %q, want \"\"", "abc", got)
	}
	if got := Head("abc", -100); got != "" {
		t.Errorf("Head(%q, -100) = %q, want \"\"", "abc", got)
	}
	if got := Head("", -1); got != "" {
		t.Errorf("Head(\"\", -1) = %q, want \"\"", got)
	}
}
