package term

import (
	"fmt"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// EscapeJSONControls rewrites, inside an already-encoded JSON document, every
// raw code point a terminal would INTERPRET, or that reorders or hides what
// it shows, as its \uXXXX escape. The document parses to exactly the same values
// afterwards; only the spelling of those code points changes.
//
// WHY IT EXISTS. stdlib encoding/json escapes the C0 block, U+2028/U+2029 and
// invalid UTF-8, but writes these RAW:
//
//   - DEL (U+007F) and the C1 block (U+0080-U+009F), which includes U+009B,
//     the single-code-point CSI. Several terminals decode C1 as control
//     functions; terminalControl in term.go treats the same range as dangerous
//     for the human renderer.
//   - every Unicode FORMAT character (general category Cf). That set holds
//     the bidi controls (U+061C, U+200E/U+200F, the embeddings/overrides
//     U+202A-U+202E and the isolates U+2066-U+2069), the "trojan source"
//     set, which reorder what an operator sees without changing what is
//     there; and the INVISIBLE ones, which hide text an operator never sees:
//     the soft hyphen U+00AD, the zero-width U+200B-U+200D and U+2060-U+2064,
//     the BOM U+FEFF, and the tag characters U+E0001 and U+E0020-U+E007F
//     ("ASCII smuggling"). Taking the whole category rather than a hand
//     list is what keeps a newly assigned format character from arriving
//     raw (tevel-n9umc).
//
// A code point above U+FFFF (the tag characters, for one) is written as its
// UTF-16 surrogate pair, \uD8xx\uDCxx in lowercase hex, the only \u spelling
// JSON has for it.
//
// Worker-agent-controlled text (bead titles, blocked/exhausted reasons,
// questions) reaches shachar's --json output, and an operator reads it on a
// terminal. This is a SECURITY escape over the
// stdlib encoder's output: it touches nothing else, and everything outside this set keeps the stdlib's spelling.
//
// WHY A BYTE PASS AFTER ENCODING IS SOUND. JSON structure is ASCII, so every
// non-ASCII code point and every DEL in an encoded document sits inside a
// string literal, where \uXXXX is a valid spelling of that same code point.
// None of these code points can be part of an existing escape, either: an
// escape's own bytes are ASCII, and DEL is not one of them.
//
// TRAP 3 (see the package comment) holds: bytes outside the set are copied
// verbatim, and an invalid UTF-8 byte (which encoding/json never emits) is
// copied as itself rather than rewritten as U+FFFD. A document with nothing
// to escape is returned as-is, without a copy.
func EscapeJSONControls(encoded []byte) []byte {
	first := -1
	for i := 0; i < len(encoded); {
		r, size := utf8.DecodeRune(encoded[i:])
		if jsonControl(r, size) {
			first = i
			break
		}
		i += size
	}
	if first < 0 {
		return encoded
	}

	out := make([]byte, 0, len(encoded)+16)
	out = append(out, encoded[:first]...)
	for i := first; i < len(encoded); {
		r, size := utf8.DecodeRune(encoded[i:])
		if jsonControl(r, size) {
			out = appendEscape(out, r)
		} else {
			out = append(out, encoded[i:i+size]...)
		}
		i += size
	}
	return out
}

// jsonControl reports whether the rune DecodeRune returned (with its byte
// size) is one EscapeJSONControls rewrites. size guards the RuneError case:
// a lone invalid byte decodes as U+FFFD with size 1 and is never in the set.
func jsonControl(r rune, size int) bool {
	if r == utf8.RuneError && size <= 1 {
		return false
	}
	return (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r)
}

// appendEscape appends r's JSON \u spelling: one \uXXXX for a BMP code point,
// the UTF-16 surrogate pair for one above U+FFFF.
func appendEscape(out []byte, r rune) []byte {
	if r > 0xffff {
		hi, lo := utf16.EncodeRune(r)
		return fmt.Appendf(out, `\u%04x\u%04x`, hi, lo)
	}
	return fmt.Appendf(out, `\u%04x`, r)
}
