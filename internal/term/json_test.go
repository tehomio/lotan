package term

import (
	"bytes"
	"encoding/json"
	"testing"
	"unicode"
	"unicode/utf8"
)

// TestEscapeJSONControlsEscapesDELC1AndFormat pins the escaped set at every
// boundary: DEL, both ends of C1 (and U+009B, the 8-bit CSI), the format
// (Cf) characters -- bidi controls, soft hyphen, zero-width, BOM, tag
// characters (as surrogate pairs) -- and the neighbours just outside each
// range left raw.
func TestEscapeJSONControlsEscapesDELC1AndFormat(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"bead example", "\"\x7f\u009b\u202e\"", `"\u007f\u009b\u202e"`},
		{"C1 ends", "\"\u0080\u009f\"", `"\u0080\u009f"`},
		{"bidi overrides ends", "\"\u202a\u202e\"", `"\u202a\u202e"`},
		{"bidi isolates ends", "\"\u2066\u2069\"", `"\u2066\u2069"`},
		{"neighbours stay raw", "\"~\u00a0\u00ac\u00ae\u200a\u2010\u2029\u202f\u205f\u2070\u00e9\u2014\ufefe\ufff0\"", "\"~\u00a0\u00ac\u00ae\u200a\u2010\u2029\u202f\u205f\u2070\u00e9\u2014\ufefe\ufff0\""},
		{"bead remainder: soft hyphen, zero-width, BOM", "\"\u00ad\u200b\u200c\u200d\u2060\ufeff\"", `"\u00ad\u200b\u200c\u200d\u2060\ufeff"`},
		{"other bidi controls", "\"\u061c\u200e\u200f\"", `"\u061c\u200e\u200f"`},
		{"invisible operators and deprecated formats", "\"\u2061\u2064\u206a\u206f\"", `"\u2061\u2064\u206a\u206f"`},
		{"tag characters as surrogate pairs", "\"\U000e0001\U000e0041\U000e007f\"", `"\udb40\udc01\udb40\udc41\udb40\udc7f"`},
		{"supplementary non-format stays raw", "\"\U0001f600\U000e0100\"", "\"\U0001f600\U000e0100\""},
		{"surrounding text kept", "{\"t\":\"a\x7fb\"}", `{"t":"a\u007fb"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(EscapeJSONControls([]byte(tc.in))); got != tc.want {
				t.Fatalf("EscapeJSONControls(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestEscapeJSONControlsIsParseEqual proves the rewrite changes spelling
// only: the escaped stdlib encoding decodes to the original value.
func TestEscapeJSONControlsIsParseEqual(t *testing.T) {
	value := map[string]string{"title": "x\x7f\u0085\u009b[2J\u202e\u2066y \u00e9 <&> \u00ad\u200b\ufeff\U000e0041 \U0001f600"}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		t.Fatal(err)
	}
	escaped := EscapeJSONControls(buf.Bytes())
	for _, raw := range []string{"\x7f", "\u0085", "\u009b", "\u202e", "\u2066", "\u00ad", "\u200b", "\ufeff", "\U000e0041"} {
		if bytes.Contains(escaped, []byte(raw)) {
			t.Fatalf("escaped output %q still carries raw %q", escaped, raw)
		}
	}
	var back map[string]string
	if err := json.Unmarshal(escaped, &back); err != nil {
		t.Fatalf("escaped output does not parse: %v (%q)", err, escaped)
	}
	if back["title"] != value["title"] {
		t.Fatalf("round trip = %q, want %q", back["title"], value["title"])
	}
}

// TestEscapeJSONControlsLeavesCleanInputAndInvalidBytesAlone pins the no-copy
// fast path and TRAP 3: a lone invalid byte is copied as itself, never
// rewritten as U+FFFD, even when the document also needs an escape.
func TestEscapeJSONControlsLeavesCleanInputAndInvalidBytesAlone(t *testing.T) {
	clean := []byte(`{"a":"plain \u00e9"}`)
	if got := EscapeJSONControls(clean); &got[0] != &clean[0] {
		t.Fatal("clean input was copied; want it returned as-is")
	}
	in := []byte("\"\xfe\x7f\xc2\"")
	if got, want := string(EscapeJSONControls(in)), "\"\xfe\\u007f\xc2\""; got != want {
		t.Fatalf("EscapeJSONControls(%q) = %q, want %q", in, got, want)
	}
}

// TestEscapeJSONControlsCoversEveryFormatCharacter walks the whole code
// space: every Cf code point, DEL and C1 must come out escaped, and the
// escaped document must decode back to that code point.
func TestEscapeJSONControlsCoversEveryFormatCharacter(t *testing.T) {
	for r := rune(0x7f); r <= unicode.MaxRune; r++ {
		if (r >= 0xd800 && r <= 0xdfff) || (r > 0x9f && !unicode.Is(unicode.Cf, r)) {
			continue
		}
		in := []byte(`"` + string(r) + `"`)
		out := EscapeJSONControls(in)
		if !utf8.Valid(out) || bytes.ContainsRune(out, r) {
			t.Fatalf("U+%04X left raw: %q", r, out)
		}
		var back string
		if err := json.Unmarshal(out, &back); err != nil || back != string(r) {
			t.Fatalf("U+%04X: %q decodes to %q (%v)", r, out, back, err)
		}
	}
}
