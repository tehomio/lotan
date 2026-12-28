// Package term holds the terminal- and name-safety scrubs: the functions that
// delete the control characters a terminal would ACT on, and the wider set a
// pane or tab name may not carry.
//
// It is a LEAF. Its only imports are the standard library (regexp, fmt and
// the unicode packages), and that is the point. What it holds is TWO POLICIES over the same text, the name-shaped
// one strictly stronger than the prose one: ScrubTerminalText keeps TAB and
// LF, because a tick report is multi-line prose and its layout is the point,
// while ScrubName keeps neither and strips the bidi controls besides, because
// a name has no line layout to preserve and must not be able to RENDER as
// something other than what it carries. ScrubName is COMPOSED from the same
// two building blocks ScrubTerminalText is — the control cascade and the
// orphan-C1 deletion — rather than repeating their ranges, which is what
// keeps the stronger policy from drifting off the weaker one. Housing both in a
// dependency-free leaf is what lets an argv boundary depend on them without
// depending on whatever rendered the text.
//
// Where each scrub is applied, and why one application site is not enough, is
// recorded where it can be kept true rather than here: at ScrubTerminalText's
// own doc comment below for report text, and in internal/zellij's package doc
// for the argv end.
//
// Head is the module's code-point truncation helper: it caps text by code
// points without re-encoding it, the same TRAP 3 rule the scrubs obey.
//
// The scrub functions below are written around invalid-UTF-8 input, which a Go
// string can hold (the context is on tevel-4vgko). Do not delete a scrub to
// "simplify" the pipeline.
//
// TRAP 3, inherited from internal/naming where these functions were written:
// a step that only REMOVES or COPIES text must not re-encode what it
// passes through — not via strings.Map, not via a []rune round trip, both of
// which rewrite an invalid UTF-8 byte as U+FFFD. The rule is stated here
// because it is why these functions are shaped the way they are; HOW each one
// obeys it is pinned at that function's own doc comment, which is where a
// reader can check it.
package term

import (
	"regexp"
	"unicode/utf8"
)

// terminalControl is every code point a terminal INTERPRETS rather than
// shows: the C0 block, DEL, and the C1 block (U+0080-U+009F, which several
// terminals still decode as control functions). Newline (U+000A) and tab
// (U+0009) are excluded ON PURPOSE — a tick report is multi-line prose and
// its layout is the point.
//
// The ranges are written with RE2's own \x{HH} CODE-POINT escape, in a raw
// (backtick) Go string literal — but the RAW STRING is the load-bearing
// choice here, not the brace syntax. That was checked directly, all four
// combinations, rather than assumed, because a comment that says "measured"
// has to be right at the boundary it names.
//
// In a raw string, Go's own lexer passes \x9f and \x{9f} straight through
// uninterpreted; RE2 parses either one as the same escape for the CODE
// POINT U+009F, and regexp.Compile accepts both cleanly. Only in a NON-raw
// (double-quoted) literal does \x9f become a Go BYTE escape instead: the
// lexer converts it into the raw byte 0x9F before regexp.Compile ever sees
// the pattern, and a lone 0x9F is not valid standalone UTF-8 (it is a
// continuation byte with no lead byte before it) — THAT is what makes
// regexp.MustCompile reject the pattern with "invalid UTF-8" at package
// init. \x{9f} in that same non-raw literal does not even get that far: Go
// itself rejects the "{" as an invalid character in a \x escape at COMPILE
// time, before the program runs at all. So this pattern would compile and
// match identically written as \x9f, as long as it stayed in a raw string;
// \x{HH} earns its place here for a different, still-true reason: it fails
// LOUDLY instead of silently if this pattern is ever copied into a non-raw
// literal. \x9f's meaning is CONTEXT-DEPENDENT — code point in a raw string,
// byte in a non-raw one — so that copy would silently reinterpret it and
// still compile; \x{9f} has no byte-escape reading at all, so the same copy
// fails at compile time instead of quietly changing what the pattern
// matches. ("Every byte stays plain printable ASCII" was cited here before,
// but that is equally true of \x9f and so does not distinguish the two.)
//
// EXACTLY ONE CODE POINT PER MATCH. That is a property of the pattern's
// SHAPE, readable on the var line below — a character class matches one code
// point and nothing longer — not a claim about which code points the ranges
// hold.
//
// ScrubTerminalText's cascade rests on it: that scan decides "does a match end
// here" by decoding the LAST rune, which stops being sufficient the moment
// this pattern can match a multi-rune sequence. If a future edit turns it into
// an alternation over sequences, that scan has to change with it. Pinned here,
// at the site of the property rather than only at the site that consumes it,
// and held by a test (TestTheCascadeClassesMatchExactlyOneCodePointPerMatch)
// rather than by this sentence.
var terminalControl = regexp.MustCompile(`[\x{00}-\x{08}\x{0b}-\x{1f}\x{7f}-\x{9f}]`)

// Parser states of the escape-sequence scanner behind StripEscapeSequences.
const (
	stGround   = iota // not in a sequence
	stEscape          // after ESC: intermediates, then a final byte or an introducer
	stEscInter        // after ESC and an intermediate byte (nF): the next 0x30-0x7e byte is the final
	stCSI             // after ESC [ or U+009B: parameters, intermediates, a final byte
	stString          // after OSC/DCS/SOS/PM/APC: payload up to BEL or ST
)

// controlAt decodes the control-relevant value at text[i]: the code point, or,
// for a raw byte that is not valid UTF-8, that byte's own value, so an orphan
// 0x9b reads as the 8-bit CSI it is to a terminal in 8-bit mode. It never
// re-encodes anything: the caller only uses the value to classify and the size
// to skip (TRAP 3).
func controlAt(text string, i int) (rune, int) {
	r, size := utf8.DecodeRuneInString(text[i:])
	if r == utf8.RuneError && size == 1 {
		return rune(text[i]), 1
	}
	return r, size
}

// introducerState reports the state a sequence starts in when c is seen in
// ground state: ESC, the C1 CSI (U+009B), or a C1 string introducer
// (DCS U+0090, SOS U+0098, OSC U+009D, PM U+009E, APC U+009F).
func introducerState(c rune) int {
	switch c {
	case 0x1b:
		return stEscape
	case 0x9b:
		return stCSI
	case 0x90, 0x98, 0x9d, 0x9e, 0x9f:
		return stString
	}
	return stGround
}

// sequenceEnd returns the index just past the escape sequence whose body
// starts at text[i] in the given state, modelled on how an ECMA-48 / VT100
// parser reads it:
//
//   - a C0 control other than ESC, CAN and SUB (TAB, LF, CR, NUL, BEL, ...), DEL,
//     or a C1 control that introduces nothing is EXECUTED and the sequence goes
//     on, so "ESC [ TAB 3 1 m" and "ESC LF [ 3 1 m" are ONE sequence;
//   - CAN and SUB abort it (consumed with it);
//   - ESC or a C1 introducer restarts: the sequence so far ends BEFORE it and
//     the caller scans from there;
//   - BEL (strings only), ST (U+009C) or a final byte ends it;
//   - a character no state accepts ends it before that character.
//
// A string sequence with no terminator runs to the end of the input, which
// fails closed. ST spelled ESC \ needs no case of its own: ESC ends the string
// and the escape state reads "\" as a final byte.
func sequenceEnd(text string, i, state int) int {
	for i < len(text) {
		c, size := controlAt(text, i)
		switch {
		case c == 0x18 || c == 0x1a || c == 0x9c:
			return i + size
		case c == 0x1b || introducerState(c) != stGround:
			return i
		case c == 0x07 && state == stString:
			return i + size
		case c < 0x20 || c == 0x7f || (c >= 0x80 && c <= 0x9f):
			i += size
			continue
		}
		switch state {
		case stString:
		case stEscape:
			switch {
			case c >= 0x20 && c <= 0x2f:
				state = stEscInter
			case c == '[':
				state = stCSI
			case c == ']' || c == 'P' || c == 'X' || c == '^' || c == '_':
				state = stString
			case c >= 0x30 && c <= 0x7e:
				return i + size
			default:
				return i
			}
		case stEscInter:
			switch {
			case c >= 0x20 && c <= 0x2f:
			case c >= 0x30 && c <= 0x7e:
				return i + size
			default:
				return i
			}
		case stCSI:
			switch {
			case c >= 0x20 && c <= 0x3f:
			case c >= 0x40 && c <= 0x7e:
				return i + size
			default:
				return i
			}
		}
		i += size
	}
	return len(text)
}

// stripOnce deletes every escape sequence sequenceEnd delimits, in one scan.
func stripOnce(text string) string {
	var out []byte
	keep := 0 // start of the verbatim span not yet copied to out
	for i := 0; i < len(text); {
		c, size := controlAt(text, i)
		state := introducerState(c)
		if state == stGround {
			i += size
			continue
		}
		end := sequenceEnd(text, i+size, state)
		if out == nil {
			out = make([]byte, 0, len(text))
		}
		out = append(out, text[keep:i]...)
		keep = end
		i = end
	}
	if out == nil {
		return text
	}
	return string(append(out, text[keep:]...))
}

// StripEscapeSequences deletes every terminal escape sequence from text — CSI,
// OSC and the other string sequences, and ESC-introduced functions — together
// with every control interleaved inside one (see sequenceEnd for the parser
// model: only CAN and SUB abort a sequence, ESC restarts it, every other C0
// control, TAB, LF and CR included, is executed without interrupting it). It
// repeats until nothing is left so a sequence spliced into another cannot
// survive as a fusion. It only deletes, so the bytes it keeps are verbatim
// (TRAP 3), and it always terminates. Run it BEFORE credential redaction:
// removing just the ESC byte would leave "[31m" glued into a token. A lone
// control character outside a sequence is ScrubTerminalText's job.
func StripEscapeSequences(text string) string {
	for {
		stripped := stripOnce(text)
		if stripped == text {
			return text
		}
		text = stripped
	}
}

// ScrubTerminalText strips the control characters a terminal would ACT on;
// keeps newlines and tabs. That is every control CODE POINT terminalControl
// matches, PLUS every ORPHAN C1 BYTE: a raw byte in 0x80-0x9f that is not
// part of any valid UTF-8 encoding. The second half is the 8-bit form of the
// same C1 block — a terminal in 8-bit C1 mode reads a lone 0x9b as CSI — and
// no code-point regexp can see it, because Go's regexp decodes an invalid
// byte as U+FFFD whatever its value. tevel-m9zu6.81 moved this function's
// contract from "code points" to "code points plus orphan C1 bytes" for that
// reason; deleteOrphanC1 carries the definition and the TRAP 3 argument.
//
// The scheduler's own strings are prose, but a report is not made only of
// them: bead titles and pending-question text are interpolated verbatim from
// the tracker (the one input that genuinely crosses a machine boundary), a
// tab base comes out of a registry file, and a rendered report is PERSISTED
// and replayed, minutes later, into every attached tab by a follower that
// never saw the fleet produce it. An OSC title sequence in any of those
// repaints the operator's title bar; a CSI erase wipes the report above it.
// For a headless fleet that stream is the operator's only view, so forging
// what it prints is forging the fleet's status.
//
// Applied at BOTH ends, deliberately: at render, so nothing this process
// prints or persists carries an escape, and again at a follower's print, so a
// report line written by anything other than this renderer is scrubbed on
// the way out too. Either alone leaves one half open.
//
// Stripping rather than escaping: these characters have no meaning in a
// report, and a visible escape would only be a second thing to explain.
//
// A FIXED POINT OF ITSELF, for EVERY input, invalid UTF-8 included, and for
// the strongest reason available: the output carries no control code point
// and no orphan C1 byte at all, so a second call finds nothing to delete.
// That property is the stronger claim of the two — a function whose output
// holds no control cannot emit a control its input did not contain either.
// ScrubTerminalText("\x61\xc2\x00\x9b\x58\x6d\x20\x62") is 61 58 6d 20 62 in
// ONE call (measured 2026-08-18). It used to be 61 c2 9b 58 6d 20 62, where
// c2 9b is U+009B — the 8-bit CSI — with a valid CSI FINAL byte (58, ECH)
// after it, so this function's own deletion manufactured a COMPLETE control
// function. That was tevel-m9zu6.86.
//
// THE ROUND IS THE CASCADE, THEN THE ORPHAN DELETION, and the function LOOPS
// over that round until it changes nothing. The order and the loop are both
// deliberate:
//
//   - The cascade runs FIRST so that every fusion it settles is settled
//     before anything is judged an orphan: ScrubTerminalText("\xd9\x00\x9b")
//     is still d9 9b (U+065B), and "\xc2\x1b\x80" is still "", exactly as
//     before tevel-m9zu6.81. Orphan deletion therefore changes the output
//     ONLY where a 0x80-0x9f byte survives the cascade as an orphan —
//     ScrubTerminalText("a\x9bb") is "ab", where it used to be 61 9b 62.
//   - The LOOP is there because deleting an orphan works on byte offsets
//     too, and CAN fuse: "\xe0\x80\xa0\xa0" becomes e0 a0 a0, U+0800, which
//     was never in the input. That no such fusion can produce a CONTROL is
//     an exhaustiveness argument over today's ranges (a lead byte that
//     rejects a 0x80-0x9f second byte is e0, f0 or f4, and every code point
//     those can complete is above U+07FF, past every terminalControl range)
//     — exactly the kind of argument tevel-m9zu6.75 refused to rest a fixed
//     point on, because widening a range breaks it with nothing going red.
//     So the fixed point rests on the loop instead, which is right for ANY
//     ranges; the exhaustiveness argument is used only for the COST below,
//     and TestScrubTerminalTextSettlesInOneChangingRound measures it rather
//     than trusting it.
//
// See scrubControls for why the cascade settles every fusion IT causes in a
// single left-to-right walk.
//
// COST: O(n) time, O(n) space per round, and with today's ranges a call runs
// at most TWO rounds — one that changes something and one that confirms
// nothing more changes. Input with neither a control nor an orphan C1 byte
// is returned WITHOUT a copy after one cascade scan and one orphan walk.
// BenchmarkScrubTerminalText, one machine, 2026-10-27, over 64 KiB inputs
// (65534, 65535 and 65536 bytes — the three are sized to be comparable):
// control-free 0.63 ms; text carrying one ESC 2.16 ms; the extremal family
// strings.Repeat("\xc2", k) + strings.Repeat("\x80", k) 2.89 ms — against
// 0.57, 1.47 and 2.83 ms for the cascade alone, measured in the same session
// on a loaded machine. The one-ESC case pays most, for a second round's
// regexp scan and orphan walk over a 64 KiB copy. That extremal family is
// the one that costs ~25 s at this size under a shape that re-runs the
// whole pass per fusion; here it is a single left-to-right walk.
//
// On VALID UTF-8 the result is byte-identical to the single
// terminalControl.ReplaceAllString this used to be — deleting whole runes from
// valid UTF-8 leaves the surviving rune boundaries intact, so nothing can
// fuse, and valid UTF-8 holds no orphan byte to delete. The behaviour changed
// only for invalid UTF-8.
//
// Fusion can still invent a NON-control character, and that stays out of scope
// because it is stable: ScrubTerminalText("\xd9\x00\x9b") is d9 9b = U+065B
// ARABIC VOWEL SIGN INVERTED SMALL V ABOVE, a character that was never in the
// input. This function makes text CONVERGENT, not FAITHFUL; do not read the
// fixed point as provenance.
func ScrubTerminalText(text string) string {
	for {
		scrubbed := deleteOrphanC1(scrubControls(text))
		if scrubbed == text {
			return scrubbed
		}
		text = scrubbed
	}
}

// scrubControls is ScrubTerminalText's control cascade: it deletes every
// code point terminalControl matches, INCLUDING every one its own deletions
// fuse, in a single left-to-right walk. It leaves orphan C1 bytes alone —
// that is deleteOrphanC1's job, and ScrubName runs the two with its own
// deletions between them.
//
// ONE PASS OF A PLAIN ReplaceAllString WAS NOT ENOUGH because deletion works
// on BYTE OFFSETS: removing a control brings two previously non-adjacent bytes
// together, and the new pair can decode as a control the scan never saw.
//
// WHY THE SCAN HOLDS IT — four steps, each checkable against cascadeDelete's
// body just below, which is that scan:
//
//  1. The invariant is that out never contains a match. Appending one byte can
//     only complete a match that ENDS at that byte, because any match not
//     containing the new byte was already absent, so testing the end of out is
//     enough.
//  2. "Does a match end here" is decided by decoding the LAST rune.
//     terminalControl matches exactly one code point per match (a property of
//     its shape, pinned at its own site), and utf8.DecodeLastRune returns
//     exactly the valid encoding ending at the end — or RuneError with size 1
//     when there is none, in which case that 1-byte window is not valid UTF-8
//     and cannot match either.
//  3. Truncating exposes a new last byte, which may itself end a match, so the
//     cascade is a `for` and not an `if`. It terminates because out strictly
//     shortens on every turn — and in fact one turn is always enough, for a
//     reason that needs only step 1: the buffer held no match ANYWHERE, and
//     deleting the single match the appended byte exposed leaves a PREFIX of
//     that buffer, which therefore holds none either. That rests on the
//     invariant rather than on the class, so it outlives even the U+FFFD range
//     edit the paragraph below names as breaking step 2 — run it and the
//     cascade depth is still 1. Measured for the shipped class too:
//     term_test.go finds a depth of 1 over an exhaustive corpus. The `for`
//     is kept because it states the invariant directly — delete until no match
//     ends here — where an `if` is correct only in company with that lemma,
//     and would go quietly wrong if the pattern's SHAPE ever changed. It is
//     not free, and the price is worth stating plainly: the extra turn re-runs
//     DecodeLastRune and the class test, and the class test is a regexp call
//     rather than a comparison. One of those per DELETION, not per byte, since
//     only a truncation sends the loop round again. On the extremal family
//     below, which is all deletions, an `if` in its place measures about HALF
//     the figure recorded there; on control-free and one-ESC input the two
//     shapes measure the same, because neither deletes more than once.
//  4. TRAP 3 holds BY CONSTRUCTION, which is stronger than the old appeal to
//     regexp working on byte offsets: every byte of the output was appended
//     verbatim from text[i], and the only other operation is truncation. The
//     decoded rune goes to the blank identifier and is DISCARDED — only its
//     byte length is used, and the class test runs on the ORIGINAL bytes. So
//     nothing is ever re-encoded and U+FFFD can never be invented. Do not
//     rewrite that test as MatchString(string(r)): re-encoding is precisely
//     what strings.Map gets wrong (fleet memory
//     go-tolower-sanitizes-invalid-utf8), and it allocates besides. The
//     requirement is that this function must not INVENT a rewrite of the
//     bytes it keeps.
//
// Those four steps rest on UTF-8's lead/continuation split rather than on an
// inventory of the ranges — with ONE range-dependent assumption, which steps 2
// and 4 gesture at and which is better named than left implicit: U+FFFD has to
// stay OUT of the class. Go's regexp decodes an invalid byte as RuneError, so
// adding \x{fffd} — a pure range edit, no shape change — makes terminalControl
// match a lone 0xd9, and step 2's "that 1-byte window cannot match either"
// stops holding. That edit fails LOUDLY —
// TestScrubTerminalTextAgreesWithTheIterateReference among the tests that go
// red. Range edits a reader
// would actually make (U+2028, U+2029, any real control above U+00FF) leave
// every step standing — checked by running them, not assumed.
//
// COST: O(n) time, O(n) space. Input with no match at all is returned WITHOUT
// a copy — one regexp scan. Input carrying a control costs a class test per
// byte from the first match onward, plus the extra confirming turn step 3
// accounts for — a small constant per byte either way, rather than a whole
// pass per fusion.
func scrubControls(text string) string {
	return cascadeDelete(terminalControl, text)
}

// cascadeDelete is the scan scrubControls' doc comment derives, over any
// class that matches exactly one code point per match and excludes U+FFFD:
// it deletes every match of class in text, INCLUDING every one its own
// deletions fuse, in a single left-to-right walk. scrubControls runs it over
// terminalControl and scrubNameOnce over bidiControl;
// TestTheCascadeClassesMatchExactlyOneCodePointPerMatch holds both classes to
// that precondition. The four steps above are written about terminalControl
// but use nothing of it beyond the precondition.
func cascadeDelete(class *regexp.Regexp, text string) string {
	first := class.FindStringIndex(text)
	if first == nil {
		return text
	}
	out := make([]byte, 0, len(text))
	out = append(out, text[:first[0]]...)
	for i := first[0]; i < len(text); i++ {
		out = append(out, text[i])
		for len(out) > 0 {
			_, size := utf8.DecodeLastRune(out)
			if !class.Match(out[len(out)-size:]) {
				break
			}
			out = out[:len(out)-size]
		}
	}
	return string(out)
}

// deleteOrphanC1 deletes every ORPHAN C1 BYTE: a byte in 0x80-0x9f that is
// not part of any valid UTF-8 encoding in text. It is the 8-bit spelling of a
// C1 control — 0x9b is CSI to a terminal in 8-bit C1 mode — and the one form
// of a control that terminalControl, a code-point class, can never match.
// It is the same byte internal/multiplexer's hasLaunchControl refuses at the
// herdr launch boundary; there it refuses, here it deletes, for the reason
// ScrubName's own doc comment gives for the deletion remedy.
//
// "Not part of any valid encoding" is decided by the forward decode below,
// and that decode is exact rather than heuristic: a valid encoding always
// starts on a non-continuation byte, so no valid encoding can overlap another
// and the decoder reaches the first byte of every one of them. Wherever it
// stops on a byte in 0x80-0x9f, that byte is a CONTINUATION byte standing at a
// position no lead byte claimed — so it is an orphan, and the only orphans
// are bytes it stops on. That is what keeps a LEGITIMATE rune whose
// continuation byte happens to lie in 0x80-0x9f intact: "\xd9\x9b" is
// U+065B and survives, where a naive byte-range delete would eat its 9b.
//
// TRAP 3 holds by construction: the output is the input's own bytes, copied
// verbatim in spans, minus the orphans. The decoded rune goes to the blank
// identifier; only its byte length is used, so nothing is re-encoded and no
// U+FFFD is ever written. Do not swap this for strings.Map or a []rune round
// trip — both would REWRITE every other invalid byte as U+FFFD on the way
// (fleet memory go-tolower-sanitizes-invalid-utf8).
//
// Input holding no orphan is returned WITHOUT a copy.
func deleteOrphanC1(text string) string {
	var out []byte
	span := 0 // start of the verbatim span not yet copied to out
	for i := 0; i < len(text); {
		_, size := utf8.DecodeRuneInString(text[i:])
		// A byte in 0x80-0x9f can never START a valid encoding, so when the
		// decoder stops on one, size is 1 and the byte is an orphan.
		if b := text[i]; b >= 0x80 && b <= 0x9f {
			if out == nil {
				out = make([]byte, 0, len(text))
			}
			out = append(out, text[span:i]...)
			span = i + 1
		}
		i += size
	}
	if out == nil {
		return text
	}
	return string(append(out, text[span:]...))
}

// nameControl matches exactly the two code points ScrubTerminalText
// deliberately keeps: TAB (U+0009) and LINE FEED (U+000A). ScrubName
// composes this with ScrubTerminalText rather than writing a second copy of
// the C0/C1/DEL ranges, so between them the two regexps cover the full
// control-character set with no range written twice and nothing to drift.
var nameControl = regexp.MustCompile(`[\x{09}\x{0a}]`)

// bidiControl matches the twelve code points of unicode.Bidi_Control:
// U+061C, U+200E, U+200F, U+202A-U+202E and U+2066-U+2069, the class
// that REORDERS how the text after it renders.
//
// Written out as a literal RE2 class because RE2 has no
// \p{Bidi_Control} — Go's regexp resolves \p{...} against
// unicode.Categories and unicode.Scripts only, and
// regexp.Compile of \p{Bidi_Control} fails with "invalid character
// class range" (measured 2026-08-18, go1.26.5, unicode.Version 15.0.0).
//
// The literal is therefore a COPY of a stdlib table, and
// TestBidiControlRangeIsExactlyUnicodeBidiControl holds the copy
// against its original across the whole code-point space. That test is
// why it is safe to write it out: a Unicode revision that adds a bidi
// control makes the test FAIL rather than silently leaving the new code
// point unscrubbed. Building the pattern from unicode.Bidi_Control at
// init instead would absorb such a revision automatically, but that
// table's entries carry STRIDES — U+061C to U+200E is one entry with a
// stride of 6642 — so the builder would have to walk strides rather
// than emit ranges, and none of it would be visible here, where the
// covered set is what a reader came to check.
//
// Escapes are \x{HH} in a raw string, for the reason terminalControl's
// own comment gives.
//
// A CASCADE CLASS, like terminalControl: scrubNameOnce deletes it through
// cascadeDelete, which needs exactly one code point per match and U+FFFD
// outside the class. Keep it a single character class;
// TestTheCascadeClassesMatchExactlyOneCodePointPerMatch holds that.
var bidiControl = regexp.MustCompile(`[\x{061c}\x{200e}\x{200f}\x{202a}-\x{202e}\x{2066}-\x{2069}]`)

// ScrubName strips what a name-shaped value may not carry: every
// control character — ScrubTerminalText's ranges PLUS the two code
// points that function deliberately keeps for prose — every orphan C1
// byte, as ScrubTerminalText does, and the Unicode bidi controls.
//
// A name is not prose: a pane or tab name has no line layout to
// preserve, so a newline or tab inside one corrupts the row zellij
// paints it into rather than formatting anything.
//
// The bidi controls are here for the SAME reason the control
// characters are, not a wider one. A pane title is the operator's only
// view of a headless fleet, and U+202E RIGHT-TO-LEFT OVERRIDE reverses
// the rendering order of everything after it, so a title can be made
// to READ as a different bead id or a different status than the one it
// carries. The covered set is unicode.Bidi_Control and nothing else;
// bidiControl's own comment carries how that copy is held against the
// stdlib table.
//
// NOT WIDENED to the zero-width class, deliberately. U+200C ZWNJ and
// U+200D ZWJ are required in ordinary text — an emoji ZWJ sequence and
// an Arabic ZWNJ pair both arrive here as plain tracker title text —
// and no Unicode property separates the zero-width characters that
// only hide from the ones that join. That is a SCOPING decision and not
// a claim that hiding is harmless: a zero-width code point inside a bead
// id makes the rendered title and BeadIDFromTitle disagree about which
// bead a pane is working, and widening this function would not close
// that — ZWNJ reproduces it and has to stay, so the remedy belongs at
// the id pattern, not here. That half, and homoglyphs with it, stay on
// tevel-dlauf.
//
// The three ranges are pairwise disjoint, so no step deletes what
// another would — TestTheThreeScrubRangesArePairwiseDisjoint walks the
// whole code-point space and holds that. The ORDER inside
// scrubNameOnce is still load-bearing, not merely a reading aid:
// terminalControl runs FIRST, so a c2 8x pair that nameControl fuses by
// deleting a TAB or LF survives the pass it was fused in — that is what
// the one-pass results tabulated below record — while swapping the two
// would delete it in that same pass. bidiControl runs LAST for the
// mirror reason: a bidi control that the two steps before it FUSE is
// then deleted in the pass that fused it rather than the pass after.
// Both seams are held by asserted pass COUNTS in term_test.go, so
// neither is left to this comment; each fixture says at its own site
// which seam its count pins.
//
// CORRECTION, 2026-08-19: that last sentence used to name
// TestScrubNameStripsABidiControlThatFusionInvented alone, and it was
// half true. Every fusing fixture in the file fused on an ESC, a
// terminalControl byte, so the fusion happened inside
// ScrubTerminalText's own scan and bidiControl caught it in the same
// pass from either side of nameControl: swapping nameControl and
// bidiControl left the whole suite green, so the bidiControl-last half
// really was left to this comment. A fixture that fuses on a TAB or LF
// instead now pins it, and that fixture carries the derivation.
//
// Inherits TRAP 3 from ScrubTerminalText: every step here works on BYTES and
// only DELETES — nameControl replaces on byte offsets, scrubControls and
// cascadeDelete (over bidiControl) append and truncate the input's own bytes, and
// deleteOrphanC1 copies the input's own bytes in spans. Nothing is
// ever RE-ENCODED, so
// a byte that survives survives verbatim and no U+FFFD is ever invented. The
// claim is that no byte is rewritten, NOT that every invalid byte survives:
// a pair that FUSES into a C1 control once the byte between them is deleted
// is itself deleted on a later pass, for the reasons recorded below.
//
// Replacement is the EMPTY STRING — deletion, never a space — for three
// reasons: ScrubTerminalText's own stated doctrine is stripping rather than
// escaping; fleets.RequireTabBase treats a name carrying any control
// character as simply invalid rather than substitutable; and deletion is
// what a BeadIDFromTitle round-trip needs — a bead id of "te" + ESC +
// "vel-1" deletes to "tevel-1" and parses back whole. A space substitution
// would instead introduce a character that was never in the tracker's own
// text, and whether the caller-configured id pattern treats that inserted
// space as a token boundary is not something this function controls;
// deletion never adds a character for that pattern to trip over.
//
// This matches an existing precedent rather than inventing a new policy:
// fleets.RequireTabBase refuses the same character set outright — the
// control characters and the Unicode bidi controls (tevel-m9zu6.164) — for
// a value that reaches "zellij action new-tab --name". The difference there
// is the remedy, not the character set — a tab base comes from a registry
// an operator can fix, so a loud refusal is actionable; a bead title comes
// from the tracker and cannot be fixed by the fleet, so refusing it would
// let anyone who can set a bead title stop the pane lifecycle. Same policy,
// different remedy.
//
// ONE PASS IS NOT A FIXED POINT, which is why this function LOOPS. Deleting
// on byte offsets can bring two previously non-adjacent bytes together, and
// the new pair can decode as a control character the pass before never saw.
//
// This paragraph counts CHANGING passes, because its subject is what deletion
// does; TERMINATION AND ITS COST below counts every pass the loop RUNS, the
// final confirming one included, because its subject is what the loop costs.
// The same input is 1 changing and 2 run — "\xc2\x1b\x80" appears under both
// numbers, and they do not disagree. On the title tevel-m9zu6.75 was reported
// against, deletion took two changing passes:
//
//	in  e2 80 a0 c2 a0 e2 80 a0 c2 1b 80 fe 20 20
//	p1  e2 80 a0 c2 a0 e2 80 a0 c2 80 fe 20 20   ESC gone; c2 and 80 now adjacent
//	p2  e2 80 a0 c2 a0 e2 80 a0 fe 20 20         c2 80 is U+0080, a C1 control
//
// That trace is the account of the original defect, not a current
// measurement: the same input now settles in ONE pass, because the ESC is
// terminalControl's own and ScrubTerminalText's cascade finishes the fusion
// in the scan that starts it (scrubNameOnce returns p2's bytes directly,
// measured 2026-08-18).
//
// internal/naming's package doc comment holds the invariant that a rendered
// name is a FIXED POINT of this scrub; that invariant was false for the input
// above, and a name that is not a fixed point is renamed on EVERY TICK,
// FOREVER. So scrubNameOnce is applied until it stops changing anything — and
// the seam below is where a second pass is still genuinely needed.
//
// The loop wraps the COMPOSITION and cannot be pushed down into
// ScrubTerminalText, because the seam BETWEEN terminalControl and nameControl
// is a second production site: TAB and LF are deliberately excluded from
// terminalControl and are deleted by nameControl instead. What ONE pass leaves
// behind, measured:
//
//	scrubNameOnce("\xc2\x1b\x80") -> ""      (ESC, terminalControl)
//	scrubNameOnce("\xc2\x09\x80") -> c2 80   (TAB, nameControl)
//	scrubNameOnce("\xc2\x0a\x80") -> c2 80   (LF,  nameControl)
//
// The ESC row is the CONTROL in that experiment: its fusion happens inside
// terminalControl's own scan, and ScrubTerminalText's cascade settles it
// there, so one pass suffices. The other two fuse under nameControl, AFTER
// that scan has run, so one pass leaves a C1 control standing; the next pass
// deletes it, and ScrubName returns "" for all three. Those two rows are why
// this function still needs its loop even though ScrubTerminalText IS now a
// fixed point of itself (tevel-m9zu6.86): a fix one layer down never sees the
// seam.
//
// Iterating was CHOSEN because its correctness does not depend on the
// CONTENTS of any regexp here: "delete until nothing changes" is right for any
// character set, and the ranges are the part of this function most likely to
// move.
//
// ORPHAN C1 BYTES ARE DELETED LAST IN EACH PASS (tevel-m9zu6.81), after
// nameControl and bidiControl, and that placement is why scrubNameOnce is
// built from scrubControls and deleteOrphanC1 rather than from
// ScrubTerminalText itself. Run the orphan deletion BEFORE nameControl —
// which is what composing ScrubTerminalText would do — and the 80 in
// "\xc2\x09\x80" is judged an orphan while the TAB still separates it from
// its c2, so ScrubName would return c2 where it returns "" today. Run it
// last, and every fusion the three regexps make is settled before anything
// is judged an orphan, so the only outputs that change are ones where a
// 0x80-0x9f byte survives everything else as an orphan:
// ScrubName("a\x9bb") is now "ab", where it was 61 9b 62.
//
// THE LOOP DOES NOT COLLAPSE TO ONE PASS with this change, though the bead
// that asked for it expected it might. Orphan deletion closes no fusion seam:
// the TAB and LF rows above fuse c2 with an 80 that is NOT an orphan once the
// separator is gone, and still need the next pass. (A bidi control fused by
// deleting another bidi control — e2 81 + U+200E + a6 makes U+2066 — was a
// second such seam until tevel-ig97i ran bidiControl through the same
// cascade as terminalControl; that deletes the fused U+2066 in the pass that
// fused it.)
//
// REJECTED — delete orphan bytes INSTEAD of iterating, as a spelling of
// "scrub so fusion cannot happen". tevel-m9zu6.75 rejected it because its
// correctness argument is an EXHAUSTIVENESS PROOF over the ranges as they
// stand — move or widen a range and the proof breaks silently, with no test
// failing. That reason still holds, and the paragraph above shows the
// premise was false besides. tevel-m9zu6.81 took the OTHER half of that
// fork — the contract change from code points to code points PLUS orphan C1
// bytes — on its own merits, as a policy change in its own right rather
// than as a ride-along on a bug fix, and kept the loop.
//
// REJECTED — replace rather than delete. It fights the deletion-not-
// substitution decision recorded above, which this change is not reopening.
//
// REJECTED — narrow the documented invariant to well-formed input. What that
// concedes is a pane renamed on every tick forever, for tracker text this
// package says outright it can never refuse, and the fix is five lines.
// Narrowing is what you write when the fix is expensive.
//
// TERMINATION AND ITS COST, measured 2026-08-18 rather than asserted. Every
// pass that changes anything strictly SHORTENS the string, so the loop ends.
// Pass 1 deletes every single-byte control and every orphan C1 byte wherever
// it sits, so no byte in {00-1f, 7f} and no orphan survives it, and every
// later changing pass deletes at least two bytes — deletion never CREATES a
// byte, so no single-byte match can appear after pass 1, and no orphan C1
// byte can either: every 0x80-0x9f byte left after pass 1 sits inside a
// valid encoding, later passes delete only whole encodings, and a valid
// encoding starts on a non-continuation byte, so no deletion before it can
// re-segment it. Counting passes the way the loop itself does — every pass it
// RUNS, including the final confirming one that changes nothing — that is at
// most len(text)/2 + 2. The + 2 rather than + 1 counts the two passes the
// halving does not: the final confirming one, and pass 1, which may delete
// as little as a single byte. Both show up on short odd input — "\x1b" is
// one byte and costs 2 passes.
//
// The bound is O(n^2). No input known today gets near it (a length-60
// hill-climb finds 3 passes at most), but the bound, not the search, is what
// is promised. The inputs that drove it are gone. tevel-m9zu6.86: terminalControl now settles a fusion chain
// inside the pass that started it, so strings.Repeat("\xc2", k) +
// strings.Repeat("\x80", k) costs 2 passes for every k, where it used to cost
// k+1 and 64 KiB of it cost 32769 passes and ~25 s. bidiControl's code points
// are multi-byte too, and under a plain ReplaceAllString a chain of bidi
// controls that fuse as the one inside them is deleted cost a pass per level
// (tevel-ig97i, measured on #674); orphan C1 deletion (tevel-m9zu6.81) then
// cut those chains to three passes only by the COINCIDENCE that every bidi
// encoding carries a 0x80-0x9f byte. bidiControl now runs through the same
// cascade (cascadeDelete), so a bidi chain is consumed inside the pass that
// starts it whatever the ranges hold — TestBidiFusingChainsSettleInTwoPasses.
// The bound above holds either way.
//
// That cost is ACCEPTED, not mitigated: input with no control character at all
// costs ONE pass — exactly the pre-loop cost; input with a control but no
// fusion costs two, which covers all legitimate tracker text; and only a
// genuinely adversarial byte pattern iterates further. The honest remedies — a
// byte-level one-pass scrub, or a length bound at the CALL SITE — were parked
// on tevel-m9zu6.81 with these numbers; the c2/80 family they were measured
// on is now 2 passes (tevel-m9zu6.86), and so are the bidi chains
// (tevel-ig97i). An iteration CAP is not one of them:
// a cap silently emits a non-fixed-point, which is this bug wearing a bound.
//
// The raw 8-bit CSI the tevel-m9zu6.58 security review rated LOW — an orphan
// 0x9b with no lead byte to fuse to, which no code-point regexp can match —
// is CLOSED by the orphan deletion above (tevel-m9zu6.81):
// ScrubName("a\x9bb") is "ab". A 0x9b that is the second byte of a valid
// rune is not an orphan and stays: ScrubName("\xd9\x9b") is U+065B,
// unchanged.
//
// Fusion can also invent a character none of the three regexps above
// would have deleted, and it stays: ScrubName("\xc2\x1b\xa0") is c2 a0
// = U+00A0 NO-BREAK SPACE, which was never in the input. NBSP is ONE
// EXAMPLE and the dismissal reaches no further than it. What fusion can
// invent is not a class anything here enumerates, and it is not
// uniformly harmless: the bidi controls are reachable exactly this way
// and are stripped, because "stable" says only that the fixed point
// holds, never that the character is safe to show. This function makes
// a name CONVERGENT, not FAITHFUL; do not read the fixed point as
// provenance.
//
// Deletion can also MOVE a character to the FRONT. A control character
// standing between the start of the name and a hyphen is deleted, and the
// hyphen becomes the first character: ScrubName("\xc2\x1b\x80-p") is "-p",
// where ONE pass is "\xc2\x80-p" and leads with U+0080 instead. Still a
// scrub, still a fixed point, and no byte is rewritten. It matters only where
// the result becomes an argv word, because a leading hyphen is what a CLI
// parser reads as a flag; internal/zellij handles it there, at its own argv
// boundary, and says why in its package doc comment.
func ScrubName(text string) string {
	for {
		scrubbed := scrubNameOnce(text)
		if scrubbed == text {
			return scrubbed
		}
		text = scrubbed
	}
}

// scrubNameOnce is ONE pass of ScrubName's composition. It exists so the pass
// count is countable from a test — the termination bound above is a MEASURED
// claim, and this is what makes it checkable rather than prose. Orphan C1
// bytes go LAST; ScrubName's doc comment says why it is not
// ScrubTerminalText that runs first.
func scrubNameOnce(text string) string {
	stripped := nameControl.ReplaceAllString(scrubControls(text), "")
	return deleteOrphanC1(cascadeDelete(bidiControl, stripped))
}
