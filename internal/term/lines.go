package term

import (
	"strings"
	"unicode/utf8"
)

// IsLineBreak reports whether r ends a line for a terminal or a reader, not
// just for a byte scanner: the code points
// \n, \v, \f, \r, U+001C-U+001E, NEL U+0085, U+2028 and U+2029.
//
// Cutting text at "\n" alone leaves a lone "\r", a NEL or a U+2028 inside
// the "one line" a caller hands an operator, and each of those starts a new
// visual line (or rewinds the current one) wherever it is rendered
// (tevel-m9zu6.178).
func IsLineBreak(r rune) bool {
	switch r {
	case '\n', '\v', '\f', '\r', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// FirstLine is text up to its first IsLineBreak code point, or all of it
// when it has none. The text is not trimmed or scrubbed.
func FirstLine(text string) string {
	if i := strings.IndexFunc(text, IsLineBreak); i >= 0 {
		return text[:i]
	}
	return text
}

// LastLine is text after its last IsLineBreak code point, or all of it when
// it has none. The text is not trimmed or scrubbed.
func LastLine(text string) string {
	i := strings.LastIndexFunc(text, IsLineBreak)
	if i < 0 {
		return text
	}
	_, size := utf8.DecodeRuneInString(text[i:])
	return text[i+size:]
}
