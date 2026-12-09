// This file is the report journal a conductor writes and a follower tails —
// AppendReport, TailReports and the line parsing between them. See the
// package doc comment in election.go for the winner/follower shape both
// halves exist to serve.
//
// The blank line below keeps this header out of package-doc position:
// election.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package election

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/strictjson"
	"github.com/tehomio/lotan/internal/term"
)

// DefaultMaxBytes is AppendReport's rotation threshold when a caller has no
// stronger opinion — generous enough that
// rotation is rare in normal operation, small enough that a report file
// never grows unbounded across a long-lived conductor.
const DefaultMaxBytes int64 = 5 * 1024 * 1024

// AppendReport appends one compact, sorted-key JSON line to path, rotating
// first if the file has already grown past maxBytes.
//
// Only the conductor ever writes a given domain's report file — a
// promotion only happens after the previous writer has died — so, unlike
// internal/journal, no flock is needed here: there is never a second
// writer to interleave with, AS LONG AS THAT INVARIANT HOLDS. Two
// concurrent appenders are out of contract, and violating it fails in two
// different ways depending on rotation: without rotation it is quietly
// harmless (O_APPEND plus one Write per line keeps each record whole no
// matter how the two processes interleave); with rotation it is loud
// instead of silent — both writers can pass the size check, the first
// os.Rename wins, and the second's os.Rename returns a not-exist error
// with records rotated away mid-race. Loud-and-crashing beats silent
// corruption, but it means the single-writer invariant is load-bearing for
// LIVENESS, not merely tidiness — a second writer doesn't corrupt the
// stream, it can take the whole conductor down. Rotation keeps a single
// prior generation at "<path>.1", overwriting any older one; that bound is
// intentional, this is an operator-facing tail stream, not an audit log.
//
// Guarantees every report starts on its own line. If the file already has
// content and its last byte isn't a newline — the signature of a writer
// that died mid-append, orphaning an unterminated line — a terminating
// newline is written first, before this call's own line. Without that, the
// next append glues onto the dangling tail and produces a line
// TailReports can't parse, which loses not just the orphan but the
// FOLLOWING report too — and the report immediately after a promotion is
// the one telling a watching operator the fleet recovered, the worst one
// to lose. The check is a single-byte seek from the end, not a read of the
// whole file.
//
// The rotation check and the leading-newline check each re-derive whether
// the file exists and its size rather than sharing one stat call.
//
// Created 0600, via os.OpenFile rather than a mode-less create (matching
// what fleets' atomic write already gets for free from its temp file).
// Every tick report a fleet ever produces lands here — bead ids and
// titles, PENDING QUESTION TEXT, PR numbers, blocked and exhausted
// reasons — where before it existed only on a stdout whose destination the
// operator chose. The mode is set at creation only: an existing stream
// keeps whatever mode it has, since OpenFile ignores the mode argument for
// a file that already exists.
//
// The payload is encoded as ONE compact, sorted-key JSON line — see
// encodeReportLine — and the leading newline (if any) and the line itself
// are joined into a SINGLE Write call: one write() syscall is strictly
// fewer tear windows than two, so it makes the single-writer-violation
// failure mode above LESS likely to land mid-line.
//
// A NaN or +/-Infinity FLOAT VALUE ANYWHERE IN payload MAKES THIS RETURN
// AN ERROR AND WRITE NOTHING: encoding/json's refusal is retained rather than
// emitting non-standard JSON. A line carrying a bare NaN/Infinity token is
// likewise not valid JSON, so the read side drops it like any other
// undecodable line; TestNaNReportsAreDroppedOnReadAndRefusedOnWrite pins both.
func AppendReport(path string, payload map[string]any, maxBytes int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("election: append report %s: create parent directory: %w", path, err)
	}

	if isFile, err := fspath.IsRegularFile(path); err != nil {
		return fmt.Errorf("election: append report %s: stat: %w", path, err)
	} else if isFile {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("election: append report %s: stat: %w", path, err)
		}
		if info.Size() > maxBytes {
			rotated := path + ".1"
			if err := os.Rename(path, rotated); err != nil {
				return fmt.Errorf("election: append report %s: rotate to %s: %w", path, rotated, err)
			}
		}
	}

	needsLeadingNewline := false
	if isFile, err := fspath.IsRegularFile(path); err != nil {
		return fmt.Errorf("election: append report %s: stat: %w", path, err)
	} else if isFile {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("election: append report %s: stat: %w", path, err)
		}
		if info.Size() > 0 {
			last, err := readLastByte(path)
			if err != nil {
				return fmt.Errorf("election: append report %s: read last byte: %w", path, err)
			}
			needsLeadingNewline = last != '\n'
		}
	}

	line, err := encodeReportLine(payload)
	if err != nil {
		return fmt.Errorf("election: append report %s: encode: %w", path, err)
	}
	if needsLeadingNewline {
		line = append([]byte("\n"), line...)
	}

	fd, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("election: append report %s: open: %w", path, err)
	}
	defer func() { _ = fd.Close() }()

	if _, err := fd.Write(line); err != nil {
		return fmt.Errorf("election: append report %s: write: %w", path, err)
	}
	return nil
}

// readLastByte returns the file's final byte, exactly the way
// AppendReport's dangling-newline check does: open, seek one byte back
// from the end, read one byte. Caller has already established the file is
// non-empty.
func readLastByte(path string) (byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(-1, io.SeekEnd); err != nil {
		return 0, err
	}
	var buf [1]byte
	if _, err := f.Read(buf[:]); err != nil {
		return 0, err
	}
	return buf[0], nil
}

// encodeReportLine renders payload as one compact, sorted-key JSON line
// terminated by exactly one '\n' — the same
// mechanism as internal/journal's encodeLine.
//
// json.Encoder, not json.Marshal: Go's encoding/json HTML-escapes <, > and
// & by default and json.Marshal cannot turn that off. Encoder already emits compact JSON (no
// space after ':' or ','), and sorts map[string]any keys — at every depth —
// automatically. That key order and compact byte format are what the tests
// pin.
//
// THE EXACT BYTES ARE PINNED ONLY FOR A NARROW PAYLOAD CLASS (see
// TestReportLineBytesForASCIIPayload, which pins exactly this class and no
// wider):
//
//   - Floats use Go's shortest-form formatting ({"a":1.0} is written
//     {"a":1}; {"a":1e-07} is written {"a":1e-7}). Integers are unaffected —
//     this is specifically about json.Number/float64 values.
//   - Non-ASCII text is written as literal UTF-8 rather than \uXXXX
//     escapes; the code points the escape pass below rewrites (DEL, C1,
//     bidi) are the exception.
//
// Both are real payload shapes this stream carries — a tick count is a
// plausible float, prose text is not always ASCII — so a caller comparing
// bytes for a REAL report, not a picked corpus, should not rely on a byte
// layout beyond the pinned class.
//
// The encoded line is then passed through term.EscapeJSONControls, which
// rewrites DEL, the C1 block (including the 8-bit CSI U+009B) and every
// Unicode format character (bidi controls, zero-width, BOM, soft hyphen,
// tag characters; tevel-n9umc) as \uXXXX. This stream carries
// worker-controlled text (titles, question text, blocked/exhausted
// reasons — see AppendReport) and an operator tails reports.jsonl on a
// terminal. The rewrite is parse-equal: TailReports and a follower's
// re-emit read the same values.
func encodeReportLine(payload map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	// Encoder.Encode already appended exactly one trailing '\n'.
	return term.EscapeJSONControls(buf.Bytes()), nil
}

// TailReports yields each report appended to path after this call starts
// being CONSUMED — never history.
//
// This is a range-over-func iterator specifically so the "subscribe at
// current EOF" laziness is preserved by construction: nothing in the
// returned iter.Seq runs until a caller actually ranges over it (`for
// report := range TailReports(...)`): the body — including the very first stat of path — does not
// execute until the first iteration. A caller that constructs the
// iterator early and only starts consuming it later has a blind window that
// runs to the FIRST iteration, not to the call to TailReports: any report
// written in that gap is skipped too, on top of history. Never a leak in
// the other direction — it only ever suppresses more, never shows
// something written before subscription.
//
// Tolerates the same failure shapes internal/journal does, and for the
// same reason: a follower must not die because the conductor was killed
// mid-append. AppendReport guarantees every report it writes starts on its
// own line, so the only way a trailing line is torn here is a writer
// caught mid-Write — a narrower window than before that guarantee existed,
// but not zero, since a single write() syscall is not atomic for an
// arbitrarily large payload. A torn trailing line costs exactly the one
// report it belongs to. This reads BYTES and decodes one complete line at
// a time (parseReportLines) for exactly that reason: decoding the whole
// buffer as UTF-8 at once would make one dead line's bytes poison every
// report appended after it, for every later poll, until the file rotated
// past maxBytes — see parseReportLines for the containment this buys.
//
// A rotation (AppendReport replacing path once it outgrows maxBytes) is
// also tolerated: if the file has shrunk or its inode changed since the
// last read, this reopens from the start of the new file rather than
// seeking to a now-nonexistent offset. The inode check is what
// AppendReport itself ever triggers, since os.Rename always mints a new
// inode; the size-shrink check is defensive against a rewrite that
// AppendReport never performs — a human or an editor truncating and
// rewriting the file in place, which keeps the inode but shrinks the size.
//
// Stops once stop() reports true — but only AFTER one last read, so a
// report already fully written is always delivered before stopping.
// stop() is evaluated at the top of a cycle and acted on at the bottom,
// with the read in between, so everything appended before stop() flipped
// is on disk by the time that read happens. Checking it and leaving
// immediately would drop exactly the reports that motivate stopping — a
// conductor's final report, appended in the instant before it died and
// released the flock a follower is about to win.
//
// The consumer's own early exit is honoured too: yield's bool return is
// respected, so breaking out of a `for range` over this Seq stops the
// underlying read/sleep loop rather than continuing it in the background.
func TailReports(path string, sleep func(float64), pollSeconds float64, stop func() bool) iter.Seq[map[string]any] {
	return func(yield func(map[string]any) bool) {
		var offset int64
		var inode uint64
		haveInode := false
		var partial []byte

		if isFile, err := fspath.IsRegularFile(path); err == nil && isFile {
			if info, err := os.Stat(path); err == nil {
				offset = info.Size()
				if ino, ok := statIno(info); ok {
					inode = ino
					haveInode = true
				}
			}
		}

		for {
			stopping := stop()

			isFile, err := fspath.IsRegularFile(path)
			// A fspath.IsRegularFile error (e.g. EACCES) is treated the
			// same as "not present yet" rather than propagated, since this
			// signature carries no error return and a follower dying on a
			// transient stat failure is exactly the crash this package
			// exists to avoid.
			if err != nil || !isFile {
				if stopping {
					return
				}
				sleep(pollSeconds)
				continue
			}

			info, err := os.Stat(path)
			if err != nil {
				// Vanished between IsFile and Stat — a TOCTOU race.
				// Skip this cycle rather than resetting tracked state on a
				// transient failure.
				if stopping {
					return
				}
				sleep(pollSeconds)
				continue
			}

			curIno, haveCurIno := statIno(info)
			if !haveInode || (haveCurIno && curIno != inode) || info.Size() < offset {
				// Rotated (or truncated) out from under us — start over
				// from the beginning of what is now a different file.
				offset = 0
				partial = nil
				inode = curIno
				haveInode = haveCurIno
			}

			chunk, newOffset, readErr := readFrom(path, offset)
			if readErr == nil {
				offset = newOffset
				if len(chunk) > 0 {
					partial = append(partial, chunk...)
					var reports []map[string]any
					partial, reports = parseReportLines(partial)
					for _, report := range reports {
						if !yield(report) {
							return
						}
					}
				}
			}
			// A read error here is the same TOCTOU race as above (the file
			// existed a moment ago and is gone now); tolerated the same
			// way, without disturbing offset/inode/partial.

			if stopping {
				return
			}
			sleep(pollSeconds)
		}
	}
}

// statIno extracts the inode number from an os.FileInfo on platforms whose
// Sys() is a *syscall.Stat_t (every Unix this package already requires for
// flock).
func statIno(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Ino, true
}

// readFrom reads path from offset to EOF: open a fresh handle, seek, read the rest, and report the
// new offset as wherever that read left the handle. Binary throughout, so
// offset is a byte count that agrees with a stat's size and a partially
// written multibyte character can never raise out of the read — decoding
// happens per complete line, in parseReportLines.
func readFrom(path string, offset int64) ([]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, offset, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, err
	}
	chunk, err := io.ReadAll(f)
	if err != nil {
		return nil, offset, err
	}
	return chunk, offset + int64(len(chunk)), nil
}

// parseReportLines splits off every COMPLETE line in buffered and returns
// the tail plus the parsed reports.
//
// Takes and returns BYTES. The returned tail is whatever follows the last
// newline — either nil or an unterminated line a later poll may complete —
// and must be fed back in next time. Holding it as bytes is what makes a
// tear that lands mid-character survivable: it is simply an incomplete
// line, no different from a tear mid-object, and it decodes on the poll
// that completes it.
//
// Each complete line is decoded on its own, and a line that fails to
// decode is dropped exactly like one that fails to parse. That is the
// containment: decoding the whole buffer at once would make one dead
// line's bytes raise forever, taking every report appended after it down
// too. A line that is not valid UTF-8, not valid JSON, or valid JSON but
// not an object, is dropped for the same reason: none of the three can
// ever become a report, and a follower must not die on a writer caught
// mid-Write.
//
// A line carrying a bare NaN/Infinity token is not valid JSON, so strictjson.Decode
// refuses it and the line is dropped like any other undecodable line;
// AppendReport still refuses non-finite floats on write.
func parseReportLines(buffered []byte) ([]byte, []map[string]any) {
	lines := bytes.Split(buffered, []byte("\n"))
	partial := lines[len(lines)-1] // last element: nil or an unterminated tail
	lines = lines[:len(lines)-1]

	var reports []map[string]any
	for _, raw := range lines {
		line := stripASCIIWhitespace(raw)
		if len(line) == 0 {
			continue
		}
		// UTF-8 validity is checked explicitly, BEFORE parsing, because
		// json.Unmarshal/json.Decoder do NOT reject invalid UTF-8 inside a
		// JSON string value — they silently REPLACE it with U+FFFD instead
		// (measured: json.Unmarshal(`{"a":"x\xffy"}`) succeeds with
		// a == "x�y", err == nil). Such a line is
		// dropped; checking validity first is what keeps Go from silently laundering a torn
		// or corrupt report into a well-formed one — the same class of
		// trap as strings.ToLower repairing invalid UTF-8 before a
		// validity check placed after it can ever fire.
		if !utf8.Valid(line) {
			continue
		}
		parsed, err := strictjson.Decode(string(line))
		if err != nil {
			continue
		}
		if report, ok := parsed.(map[string]any); ok {
			reports = append(reports, report)
		}
	}
	return partial, reports
}

// stripASCIIWhitespace trims b" \t\n\r\x0b\x0c" and NOTHING else.
//
// This is deliberately NOT strings.TrimSpace or bytes.TrimSpace
// (unicode.IsSpace, which also trims NBSP, NEL and the Unicode spaces). Those
// are STRING predicates for decoded text; this operates on
// BYTES, before decoding, and the ASCII-only whitespace set is the contract.
// The four C0 separators U+001C-U+001F are not in it and stay in place on
// both ends.
func stripASCIIWhitespace(b []byte) []byte {
	isSpace := func(c byte) bool {
		switch c {
		case ' ', '\t', '\n', '\r', '\v', '\f':
			return true
		}
		return false
	}
	start := 0
	for start < len(b) && isSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}
