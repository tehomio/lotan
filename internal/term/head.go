package term

import "unicode/utf8"

// Head returns the first n CODE POINTS of s, not the first n bytes — slicing
// code points is the correct semantics for truncating text, while slicing bytes
// instead lands mid-encoding and corrupts the tail into invalid UTF-8.
//
// THE INVARIANT: Head(s, n) is a byte-exact prefix of s, for every s and
// every n. Invalid UTF-8 in s is copied through unchanged, on BOTH sides of
// the cap — the walk only measures an offset, and the single return slices
// the ORIGINAL string at it.
//
// The requirement is only that Go must not INVENT a rewrite — which
// string([]rune(s)[:n]) does, by writing U+FFFD back for every invalid byte.
// Counting is unaffected by that: utf8.DecodeRuneInString returns
// (utf8.RuneError, 1) for an invalid byte, so an invalid byte counts as
// exactly ONE code point. For a non-negative n the truncation point is the
// same code point for every input as it was under []rune; only the bytes
// kept changed. A negative n yields "" — a pinned behaviour rather than an
// accident.
//
// The end < len(s) bound is a real bound, not a correctness crutch. Without
// it, an n past the rune count leaves utf8.DecodeRuneInString reading an
// empty slice, which returns (utf8.RuneError, 0): end stops advancing and
// the answer is still s — correct, but after n iterations, every one past
// the rune count of s wasted. With it, the loop runs the shorter of n and the
// rune count.
//
// This function obeys the package's TRAP 3 rule: a step that only
// REMOVES or COPIES text must not re-encode what it passes through — not via
// strings.Map, not via a []rune round trip. Head holds this invariant by
// slicing the original string at the byte offset computed by the walk; no
// rune is ever decoded back into bytes.
func Head(s string, n int) string {
	end := 0
	for kept := 0; kept < n && end < len(s); kept++ {
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end]
}
