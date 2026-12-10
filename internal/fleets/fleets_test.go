package fleets

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

func TestNormalizeDomainAccepts(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"uppercase lowered", "Rust", "rust"},
		{"surrounding whitespace trimmed", "  infra  ", "infra"},
		{"already normalized unchanged", "agentic", "agentic"},
		{"hyphen underscore dot preserved", "a-b_c.d", "a-b_c.d"},
		{"exactly MaxDomainLength bytes (boundary)", strings.Repeat("a", MaxDomainLength), strings.Repeat("a", MaxDomainLength)},
		{"NBSP padding trimmed", "infra\u00a0", "infra"},
		{"NEL padding trimmed", " \u0085infra\u0085 ", "infra"},
		// Go's simple case mapping: U+0130 folds to a plain "i".
		{"U+0130 folds to plain i (simple case mapping)", "\u0130", "i"},
		{"final sigma position still folds to the simple sigma", "ΟΔΟΣ", "οδοσ"},
		{"a non-final sigma folds to σ", "ΟΔΟΣΑ", "οδοσα"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeDomain(tt.input)
			if err != nil {
				t.Fatalf("NormalizeDomain(%q) returned error %v, want nil", tt.input, err)
			}
			if got != tt.want {
				t.Errorf("NormalizeDomain(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestNormalizeDomainRejects(t *testing.T) {
	// A 3-byte-per-rune domain that is under MaxDomainLength in RUNES but
	// over it in BYTES: 100 copies of "€" (U+20AC, 3 bytes in UTF-8) is 100
	// runes (well under the 236-rune count a wrongly rune-based check would
	// allow) but 300 bytes (over the 236-byte cap the byte-based check
	// enforces). This is the test that proves the byte-vs-character
	// distinction in MaxDomainLength's doc comment is real, not just
	// commentary.
	multiByteOverCap := strings.Repeat("€", 100)

	// Both over MaxDomainLength AND containing a path separator — proves
	// the SEPARATOR check (NormalizeDomain's doc-comment order, item 3)
	// wins over the LENGTH check (item 6), because it runs first. Without
	// this case, swapping those two checks would fail nothing: every OTHER
	// case here trips exactly one check. wantAbsent below is what makes the
	// order itself the assertion, not just "an error happened".
	overLengthWithSeparator := strings.Repeat("a", MaxDomainLength+10) + "/"

	// 119 copies of "é" (2 bytes each) are 238 bytes: over the byte cap
	// while far under it in runes.
	twoByteOverCap := strings.Repeat("\u00e9", 119)

	tests := []struct {
		name string
		// input is passed to NormalizeDomain verbatim.
		input string
		// wantContain lists reason substrings that MUST appear in
		// err.Error(), on top of the universal "message names the input"
		// check the loop below performs for every case (fleets.go builds
		// every NormalizeDomain message as "domain %q ...", domain — the
		// ORIGINAL argument). Together they distinguish "the right check
		// fired" from "some check fired".
		wantContain []string
		// wantAbsent lists reason substrings that must NOT appear — used
		// by the combined-condition case to prove check ORDER.
		wantAbsent []string
	}{
		{"empty", "", []string{"empty after normalizing"}, nil},
		{"whitespace only", "   ", []string{"empty after normalizing"}, nil},
		{"forward slash", "a/b", []string{"path separator"}, nil},
		{"backslash", "a\\b", []string{"path separator"}, nil},
		{"embedded NUL", "a\x00b", []string{"NUL byte"}, nil},
		{"dot", ".", []string{"path-traversal component"}, nil},
		{"dot dot", "..", []string{"path-traversal component"}, nil},
		// The message names the ORIGINAL argument (" . "), not the trimmed
		// ".") — the universal quoted-input check below pins that.
		{"whitespace-padded dot trims to path-traversal", " . ", []string{"path-traversal component"}, nil},
		{"237 ASCII bytes, one over the cap", strings.Repeat("a", MaxDomainLength+1), []string{"byte cap"}, nil},
		{"multi-byte: under rune cap, over byte cap", multiByteOverCap, []string{"byte cap"}, nil},
		{"invalid UTF-8", "a\xffb", []string{"not valid UTF-8"}, nil},
		{
			"combined: over length AND contains a separator — separator wins (fires first)",
			overLengthWithSeparator,
			[]string{"path separator"},
			[]string{"byte cap"},
		},
		// Ordering coverage: a domain containing BOTH a NUL byte and a path
		// separator proves the NUL check (doc-comment order, item 2) wins
		// over the SEPARATOR check (item 3) rather than the reverse. Every
		// check in this family is a terminal reject — a swap changes only
		// the reason string, never accept/reject. wantAbsent is what
		// makes the ORDER itself the assertion, matching every other
		// combined-condition case above and below.
		{
			"combined: NUL byte AND a separator — NUL wins (fires first)",
			"a\x00/b",
			[]string{"NUL byte"},
			[]string{"path separator"},
		},
		{"FS-wrapped '..' is refused as a control character", "\x1c..\x1c", []string{"contains a control character"}, nil},
		{"trailing FS", "infra\x1c", []string{"contains a control character"}, nil},
		{"interior C0", "in\x01fra", []string{"contains a control character"}, nil},
		{"trailing DEL", "infra\x7f", []string{"contains a control character"}, nil},
		{"interior C1 (NEL)", "in\u0085fra", []string{"contains a control character"}, nil},
		{"NUL keeps its own message", "in\x00fra", []string{"NUL byte"}, []string{"control character"}},
		{"NEL-only is empty after normalizing", " \u0085 ", []string{"empty after normalizing"}, nil},
		{"control character wins over a path separator", "a\x01/b", []string{"control character"}, []string{"path separator"}},
		// Bidi controls (tevel-m9zu6.164): both ends of each range
		// term.EscapeJSONControls escapes, plus the three Bidi_Control code
		// points outside them. The domain is written raw into the registry
		// and forms its filename, so none may reach it.
		{"bidi LRE (U+202A)", "in\u202afra", []string{"bidi control character"}, nil},
		{"bidi RLO (U+202E)", "in\u202efra", []string{"bidi control character"}, nil},
		{"bidi LRI (U+2066)", "in\u2066fra", []string{"bidi control character"}, nil},
		{"bidi PDI (U+2069)", "infra\u2069", []string{"bidi control character"}, nil},
		{"bidi ALM (U+061C)", "in\u061cfra", []string{"bidi control character"}, nil},
		{"bidi LRM (U+200E)", "\u200einfra", []string{"bidi control character"}, nil},
		{"bidi RLM (U+200F)", "in\u200ffra", []string{"bidi control character"}, nil},
		{"control character wins over a bidi control", "a\x01\u202eb", []string{"contains a control character"}, []string{"bidi"}},
		{"2-byte letters over the byte cap", twoByteOverCap, []string{"byte cap"}, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeDomain(tt.input)
			if err == nil {
				t.Fatalf("NormalizeDomain(%q) = %q, nil, want an error", tt.input, got)
			}
			if !errors.Is(err, ErrInvalidDomain) {
				t.Errorf("NormalizeDomain(%q): errors.Is(err, ErrInvalidDomain) = false, want true (err: %v)", tt.input, err)
			}
			if !errors.Is(err, errs.ErrScheduler) {
				t.Errorf("NormalizeDomain(%q): errors.Is(err, errs.ErrScheduler) = false, want true (err: %v)", tt.input, err)
			}
			if errors.Is(err, ErrInvalidRegistration) {
				t.Errorf("NormalizeDomain(%q): errors.Is(err, ErrInvalidRegistration) = true, want false — a domain error must not read as a registration error", tt.input)
			}

			msg := err.Error()
			// Every NormalizeDomain refusal is built as "domain %q ...",
			// domain (the pre-normalization argument) — assert that
			// verbatim so a message that dropped or mangled the input
			// would be caught, for every case, without hand-escaping
			// tricky inputs (NUL, backslash, invalid UTF-8) by hand.
			wantQuoted := fmt.Sprintf("%q", tt.input)
			if !strings.Contains(msg, wantQuoted) {
				t.Errorf("NormalizeDomain(%q) error = %q, want it to name the input via %s", tt.input, msg, wantQuoted)
			}
			for _, want := range tt.wantContain {
				if !strings.Contains(msg, want) {
					t.Errorf("NormalizeDomain(%q) error = %q, want it to contain %q", tt.input, msg, want)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(msg, absent) {
					t.Errorf("NormalizeDomain(%q) error = %q, want it to NOT contain %q (a later check must not have won)", tt.input, msg, absent)
				}
			}
		})
	}
}

func TestRequireTabBaseAccepts(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"simple word", "Rust"},
		{"non-leading hyphen", "Infra-2"},
		{"embedded space", "a b"},
		{"exactly MaxTabBaseLength ASCII runes (boundary)", strings.Repeat("a", MaxTabBaseLength)},
		{"exactly MaxTabBaseLength multi-byte runes (proves rune counting)", strings.Repeat("é", MaxTabBaseLength)},
		{"leading dot is fine — only a leading '-' is refused", ".hidden"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireTabBase(tt.input)
			if err != nil {
				t.Fatalf("RequireTabBase(%q) returned error %v, want nil", tt.input, err)
			}
			if got != tt.input {
				t.Errorf("RequireTabBase(%q) = %q, want it returned unchanged", tt.input, got)
			}
		})
	}
}

func TestRequireTabBaseRejects(t *testing.T) {
	// Both starting with '-' AND containing a control character — proves
	// the CONTROL-CHARACTER check (RequireTabBase's doc-comment order,
	// bullet 2) wins over the LEADING-HYPHEN check (bullet 3), because the
	// rune loop runs to completion before the HasPrefix check is reached.
	leadingDashWithControlChar := "-\x1bxyz"

	// Both starting with '-' AND over MaxTabBaseLength, with no control
	// characters — proves the LEADING-HYPHEN check (bullet 3) wins over the
	// LENGTH check (bullet 4).
	leadingDashOverLength := "-" + strings.Repeat("a", MaxTabBaseLength+50)

	tests := []struct {
		name string
		// input is passed to RequireTabBase verbatim.
		input string
		// wantContain lists reason substrings that MUST appear in
		// err.Error(), on top of the universal "message names the input"
		// check the loop below performs for every case (fleets.go builds
		// every RequireTabBase message with %q around tabBase — the
		// ORIGINAL argument, never mutated by this function).
		wantContain []string
		// wantAbsent lists reason substrings that must NOT appear — used
		// by the two combined-condition cases to prove check ORDER, not
		// just that *a* check fired (every other case here trips exactly
		// one check, so a swap of two checks would fail nothing without
		// these).
		wantAbsent []string
	}{
		{"empty", "", []string{"must be a non-empty string"}, nil},
		// Invalid UTF-8: RequireTabBase used to have no guard for this at
		// all (unlike NormalizeDomain). Ranging over an invalid byte
		// decodes it as utf8.RuneError (U+FFFD, 0xFFFD), which is nowhere
		// near the '\x7f'..'\x9f' C1 range the control-character loop
		// checks, so the byte would silently clear that check and reach
		// `zellij action new-tab --name` as whatever raw bytes it was.
		{"invalid UTF-8: raw 0xFF byte", "tab\xffbase", []string{"not valid UTF-8"}, nil},
		{"invalid UTF-8: lone continuation byte 0x80", "\x80", []string{"not valid UTF-8"}, nil},
		{"leading hyphen alone", "-x", []string{"starts with '-'"}, nil},
		{"leading hyphen before a word", "-Hevil", []string{"starts with '-'"}, nil},
		// ESC (0x1B): the case that motivates this whole check — write_chars
		// passes it straight through to the terminal, which executes it as
		// an escape sequence instead of reading it as text.
		{"ESC control character", "a\x1bb", []string{"control character"}, nil},
		{"embedded NUL", "a\x00b", []string{"control character"}, nil},
		{"BEL control character", "a\x07b", []string{"control character"}, nil},
		{"DEL", "a\x7fb", []string{"control character"}, nil},
		// \u009f (not \x9f): a Go string literal's \xHH escape inserts a
		// raw byte, not the UTF-8 encoding of that code point, and the raw
		// byte 0x9F alone is not valid UTF-8. RequireTabBase iterates
		// decoded runes (matching how tab_base arrives from TOML), so the
		// C1 case has to be constructed as the actual code point U+009F,
		// via \u009f, to exercise the check honestly.
		{"C1 control character (U+009F)", "a\u009fb", []string{"control character"}, nil},
		// Bidi controls (tevel-m9zu6.164): they reorder how the tab bar and
		// the typed supervisor line render. Both ends of each range
		// term.EscapeJSONControls escapes, plus the three Bidi_Control code
		// points outside them, so the set matches term.ScrubName's.
		{"bidi LRE (U+202A)", "a\u202ab", []string{"bidi control character"}, nil},
		{"bidi RLO (U+202E)", "a\u202eb", []string{"bidi control character"}, nil},
		{"bidi LRI (U+2066)", "a\u2066b", []string{"bidi control character"}, nil},
		{"bidi PDI (U+2069)", "a\u2069b", []string{"bidi control character"}, nil},
		{"bidi ALM (U+061C)", "a\u061cb", []string{"bidi control character"}, nil},
		{"bidi LRM (U+200E)", "a\u200eb", []string{"bidi control character"}, nil},
		{"bidi RLM (U+200F)", "a\u200fb", []string{"bidi control character"}, nil},
		{"bidi wins over a leading '-'", "-a\u202eb", []string{"bidi control character"}, []string{"starts with '-'"}},
		{"73 runes, one over the cap", strings.Repeat("a", MaxTabBaseLength+1), []string{"character cap"}, nil},
		{
			"combined: leading '-' AND a control character — control character wins (fires first)",
			leadingDashWithControlChar,
			[]string{"control character"},
			[]string{"starts with '-'"},
		},
		{
			"combined: leading '-' AND over length — leading '-' wins (fires before length)",
			leadingDashOverLength,
			[]string{"starts with '-'"},
			[]string{"character cap"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireTabBase(tt.input)
			if err == nil {
				t.Fatalf("RequireTabBase(%q) = %q, nil, want an error", tt.input, got)
			}
			if !errors.Is(err, ErrInvalidRegistration) {
				t.Errorf("RequireTabBase(%q): errors.Is(err, ErrInvalidRegistration) = false, want true (err: %v)", tt.input, err)
			}
			if !errors.Is(err, errs.ErrScheduler) {
				t.Errorf("RequireTabBase(%q): errors.Is(err, errs.ErrScheduler) = false, want true (err: %v)", tt.input, err)
			}
			if errors.Is(err, ErrInvalidDomain) {
				t.Errorf("RequireTabBase(%q): errors.Is(err, ErrInvalidDomain) = true, want false — a registration error must not read as a domain error", tt.input)
			}

			msg := err.Error()
			// Every RequireTabBase refusal names tabBase itself via %q,
			// unmutated — assert that verbatim so a message that dropped
			// or mangled the input would be caught, for every case,
			// without hand-escaping tricky inputs (control chars) by hand.
			wantQuoted := fmt.Sprintf("%q", tt.input)
			if !strings.Contains(msg, wantQuoted) {
				t.Errorf("RequireTabBase(%q) error = %q, want it to name the input via %s", tt.input, msg, wantQuoted)
			}
			for _, want := range tt.wantContain {
				if !strings.Contains(msg, want) {
					t.Errorf("RequireTabBase(%q) error = %q, want it to contain %q", tt.input, msg, want)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(msg, absent) {
					t.Errorf("RequireTabBase(%q) error = %q, want it to NOT contain %q (a later check must not have won)", tt.input, msg, absent)
				}
			}
		})
	}
}

func TestDefaultTabBase(t *testing.T) {
	for in, want := range map[string]string{
		"infra": "Infra", "\u00e9mile": "\u00c9mile", "": "", "x-y": "X-y", "OPS": "Ops",
	} {
		if got := DefaultTabBase(in); got != want {
			t.Errorf("DefaultTabBase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRepoTabBase(t *testing.T) {
	for _, tc := range []struct{ root, domain, want string }{
		{"/home/a/projects/lotan", "shachar", "lotan"},
		{"/home/a/projects/zaphon/", "shachar", "zaphon"},
		{"", "shachar", "Shachar"},
		{"/", "shachar", "Shachar"},
		{"/home/a/-flag", "shachar", "Shachar"},
	} {
		if got := RepoTabBase(tc.root, tc.domain); got != tc.want {
			t.Errorf("RepoTabBase(%q, %q) = %q, want %q", tc.root, tc.domain, got, tc.want)
		}
	}
}
