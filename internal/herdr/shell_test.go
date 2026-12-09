package herdr

import "testing"

// backslashInsideQuotes reports whether line has a backslash inside a
// single-quoted span, or ends inside one. Outside quotes a backslash escapes
// the next byte and a quote opens a span; inside, a quote closes it.
func backslashInsideQuotes(line string) bool {
	inside := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case inside && c == '\\':
			return true
		case inside && c == '\'':
			inside = false
		case !inside && c == '\\':
			i++
		case !inside && c == '\'':
			inside = true
		}
	}
	return inside
}

func TestShellQuote(t *testing.T) {
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"no elements", []string{}, ""},
		{"empty element", []string{""}, `''`},
		{"embedded quote", []string{"a", "b'c"}, `'a' 'b'\''c'`},
		{"spaces", []string{"a b"}, `'a b'`},
		{"newline", []string{"a\nb"}, "'a\nb'"},
		{"backslash", []string{`a\b`}, `'a'\\'b'`},
		{"exploit title", []string{`\'(touch /tmp/pwn)\'`}, `''\\''\''(touch /tmp/pwn)'\\''\'''`},
		{"non-ascii", []string{"é a b"}, `'é a b'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shellQuote(tc.argv)
			if got != tc.want {
				t.Fatalf("shellQuote(%q) = %q, want %q", tc.argv, got, tc.want)
			}
			if backslashInsideQuotes(got) {
				t.Fatalf("shellQuote(%q) = %q leaves a backslash inside a single-quoted span (or an open span)", tc.argv, got)
			}
		})
	}
	// The scanner itself must be able to fail.
	for _, bad := range []string{`'a\b'`, `'open`} {
		if !backslashInsideQuotes(bad) {
			t.Errorf("scanner accepts %q", bad)
		}
	}
}

func TestWriteLine(t *testing.T) {
	cases := map[string]string{
		"  hi\n there ": "hi there",
		"\x1b":          "",
		"\x1b hello":    "hello",
		"a \x1b b":      "a b",
		"a\x1cb":        "ab",
	}
	for in, want := range cases {
		if got := writeLine(in); got != want {
			t.Errorf("writeLine(%q) = %q, want %q", in, got, want)
		}
	}
}
