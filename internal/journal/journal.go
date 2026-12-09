// Package journal implements append-only JSONL journals — the scheduler's
// durable memory.
//
// Two processes write the same file: the scheduler (spawn/reap/PR facts)
// and the worker running inside the pane (progress, questions). Appends
// therefore take an exclusive flock and always seek to the end under that
// lock, so an interleaved write can never land inside another's line.
//
// Reads are deliberately forgiving: a torn final line (a writer killed
// mid-append) is skipped rather than fatal. Losing the last event is
// recoverable; refusing to start because of it is not.
//
// This package is Unix-only: locking is done with syscall.Flock. No build
// tags are added — a non-Unix build of this package simply does not compile.
package journal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/strictjson"
	"github.com/tehomio/lotan/internal/term"
)

// JournalFilename is the fixed name of a run's journal file.
const JournalFilename = "journal.jsonl"

// Path returns the journal path for a run directory.
//
// It is filepath.Join, which cleans: ".." and "//" in runDir collapse lexically.
func Path(runDir string) string {
	return filepath.Join(runDir, JournalFilename)
}

// Entry is what a caller wants written: everything about an event except the
// two fields the journal itself assigns (Seq and TS).
//
// It is a STRUCT rather than four positional arguments because Run, Actor and
// Event are three adjacent strings with Data behind them — a call that
// transposes any two of the three compiles cleanly and writes a journal line
// that reads as a different event entirely. Go has no keyword
// arguments, so the field names have to come from a type. PRs 2-7 add every
// real call site and will copy whatever this looks like.
type Entry struct {
	// Run is the run id the event belongs to.
	Run string
	// Actor is who is speaking: events.ActorScheduler, events.ActorWorker, ...
	Actor string
	// Event is the event name, from the events vocabulary.
	Event string
	// Data is the event's payload. nil is fine: Append snapshots it and
	// normalizes nil to an EMPTY MAP, because `data` must never be null on
	// the wire.
	Data map[string]any
}

// Append writes one event to the journal at path and returns it with
// Seq/TS filled in.
//
// A nil clock means events.Utcnow — Go has no default arguments, so a
// caller that wants the real clock (every production caller) passes nil
// rather than repeating events.Utcnow at every call site.
//
// The step order below IS the contract — it is what makes two processes
// appending to the same file safe:
//  1. create the parent directory if it does not exist yet;
//  2. open (creating if needed) for read/write, append mode;
//  3. take an exclusive flock;
//  4. compute the next seq UNDER that lock, so two concurrent appenders
//     can never compute the same one;
//  5. seek explicitly to the end, even though O_APPEND already forces
//     every write there — the redundancy is the point: the write offset
//     must be the end under the lock, not wherever reading for the seq
//     computation left the file position;
//  6. write the encoded line and fsync.
//
// The unlock/close deferred below always runs, lock held or not, and every
// error is wrapped with path rather than panicking.
//
//  7. after the lock is released and the file closed, hand the record to the
//     observer (see SetObserver); the observer can never fail the append.
func Append(path string, entry Entry, clock func() time.Time) (events.Event, error) {
	return appendTo(path, entry, clock, true, true)
}

// AppendExisting is Append without step 1: it never creates the parent
// directory. When that directory does not exist the append fails with an
// error wrapping fs.ErrNotExist and nothing is written anywhere.
//
// It is for a writer that may outlive the directory it writes into. The
// worker wrapper's last events (worker.usage, worker.finished) are journalled
// after its agent exits, which can be after reap has archived runs/<id>; a
// plain Append there would recreate runs/<id>/journal.jsonl as a one-line
// ghost run that the board then reads back. The missing directory IS the
// signal: the run is gone, so the event has nowhere to go. A directory that
// is renamed away AFTER the open is harmless: the descriptor follows it, so
// the line lands in the archived journal, never in a recreated one.
func AppendExisting(path string, entry Entry, clock func() time.Time) (events.Event, error) {
	return appendTo(path, entry, clock, false, true)
}

// ErrJournalMissing matches a missing existing journal.
var ErrJournalMissing = os.ErrNotExist

// AppendIfExists appends only to a journal that already exists; it creates neither
// its parent nor the file. Missing paths return an error matching ErrJournalMissing.
func AppendIfExists(path string, entry Entry, clock func() time.Time) (events.Event, error) {
	return appendTo(path, entry, clock, false, false)
}

// appendTo shares append and notification across the creation policies.
func appendTo(path string, entry Entry, clock func() time.Time, createParent, createFile bool) (events.Event, error) {
	if clock == nil {
		clock = events.Utcnow
	}
	// Clean once so MkdirAll and OpenFile name the same directory even when a
	// ".." follows a symlink (the kernel would otherwise resolve it differently).
	path = filepath.Clean(path)

	record, err := appendLocked(path, entry, clock, createParent, createFile)
	if err != nil {
		return events.Event{}, err
	}
	notifyObserver(path, record)
	return record, nil
}

// stderr receives the one-line observer-panic diagnostic. A test seam.
var stderr io.Writer = os.Stderr

var observer atomic.Pointer[func(path string, record events.Event)]

// SetObserver installs fn as the process's journal observer: Append and AppendExisting
// call it once per SUCCESSFUL append, after the file lock is released, with the cleaned path and the record
// as written. A panic in fn is recovered and reported as one stderr line; it never fails
// the append. nil removes the observer. fn must not mutate record.Data.
func SetObserver(fn func(path string, record events.Event)) {
	if fn == nil {
		observer.Store(nil)
		return
	}
	observer.Store(&fn)
}

// observerPanicMax caps, in runes, the panic text notifyObserver reports.
const observerPanicMax = 200

func notifyObserver(path string, record events.Event) {
	fn := observer.Load()
	if fn == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			// %q escapes \r, ESC and every other control character, so neither the panic value
			// nor the path can inject terminal sequences; the message is capped first.
			msg := term.Head(fmt.Sprint(r), observerPanicMax)
			if _, err := fmt.Fprintf(stderr, "journal %q: observer panicked: %q\n", path, msg); err != nil {
				log.Print("shachar: could not write diagnostic")
			}
		}
	}()
	(*fn)(path, record)
}

// appendLocked is Append's locked body; its deferred unlock and close run
// before it returns, so the observer is never called with the lock held.
func appendLocked(path string, entry Entry, clock func() time.Time, createParent, createFile bool) (events.Event, error) {
	if createParent {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return events.Event{}, fmt.Errorf("journal %s: create parent directory: %w", path, err)
		}
	}

	// A pre-existing runs/<id> parent symlink is followed here. O_NOFOLLOW on
	// the leaf would not solve that; this same-scheduler-UID state root crosses
	// no privilege boundary, and archive moves the
	// link rather than its target. Reassess only if the UID, trust, or shared
	// writable boundary changes.
	f, err := openJournal(path, createFile)
	if err != nil {
		return events.Event{}, fmt.Errorf("journal %s: open: %w", path, err)
	}
	defer func() {
		// Order matters: unlock before close, always. Both are best-effort on the way
		// out; a failure here has nothing left to report to.
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return events.Event{}, fmt.Errorf("journal %s: lock: %w", path, err)
	}

	seq, err := nextSeq(f)
	if err != nil {
		return events.Event{}, fmt.Errorf("journal %s: compute next seq: %w", path, err)
	}

	record := events.Event{
		Actor: entry.Actor,
		// maps.Clone, not data itself, so the returned Event owns a snapshot and a
		// caller that keeps mutating its map afterwards cannot reach back
		// into an already-written event. (maps.Clone(nil) is nil, which
		// NormalizedData turns into the empty map below.)
		Data:  maps.Clone(entry.Data),
		Event: entry.Event,
		Run:   entry.Run,
		Seq:   seq,
		TS:    events.FormatTS(clock()),
	}
	// data must never be null on the wire — see NormalizedData's own
	// comment for why that invariant is the writer's job, not the type's.
	record.Data = record.NormalizedData()

	line, err := encodeLine(record)
	if err != nil {
		return events.Event{}, fmt.Errorf("journal %s: encode record: %w", path, err)
	}

	// Redundant under O_APPEND, and that redundancy is the point: the
	// write offset must land at the end AS OF right now, under the lock —
	// not wherever nextSeq's read left the file position.
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return events.Event{}, fmt.Errorf("journal %s: seek to end: %w", path, err)
	}
	if _, err := f.Write(line); err != nil {
		return events.Event{}, fmt.Errorf("journal %s: write: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return events.Event{}, fmt.Errorf("journal %s: sync: %w", path, err)
	}

	return record, nil
}

// openJournal keeps reads and writes on the descriptor protected by flock.
func openJournal(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR | os.O_APPEND
	if create {
		flags |= os.O_CREATE
	}
	return os.OpenFile(path, flags, 0o644)
}

// nextSeq returns the highest seq already in the file, plus one. Called
// under the lock, on the file's own *os.File so a second appender racing on
// the same path — a second open, a second flock — cannot observe a stale
// view of the file this call is scanning.
//
// It walks the file with the same eachLine + decodeEvent pair IterEvents
// uses, so the two readers cannot disagree about which lines are events: a
// line that is not exactly one JSON object, or that events.EventFromJSONMap
// rejects, contributes nothing here and is skipped by IterEvents too. A seq
// that does not fit int64 is never produced by a Go writer, so a line
// carrying one is simply skipped.
//
// Reaching math.MaxInt64 exactly is refused rather than wrapped: `highest +
// 1` would silently produce math.MinInt64 and then repeat it on every
// subsequent append, handing out unbounded duplicate seqs with no error
// anywhere. The refusal is permanent for that journal; tevel-t61kc tracks
// the consequence.
func nextSeq(f *os.File) (int64, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("seek to start: %w", err)
	}

	var highest int64
	err := eachLine(f, func(line []byte) bool {
		if ev, ok := decodeEvent(line); ok && ev.Seq > highest {
			highest = ev.Seq
		}
		return true
	})
	if err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	if highest == math.MaxInt64 {
		return 0, fmt.Errorf(
			"highest seq %d is int64's maximum: the next seq is not representable (a wider integer would write %d here)",
			highest, uint64(math.MaxInt64)+1)
	}
	return highest + 1, nil
}

// eachLine calls fn once per '\n'-terminated line of r (terminator included;
// callers trim) and once for a final non-empty unterminated remainder; it
// stops when fn returns false.
//
// It splits on '\n' ONLY, on purpose. Go's encoder never emits a raw '\r',
// U+2028, U+2029 or U+0085: encoding/json escapes the first three and
// encodeLine's term.EscapeJSONControls pass escapes U+0085, so the only line break a Go
// journal contains is '\n'; a bare '\r' is NOT a line break. bufio.Scanner is
// not used because of its 64KiB token cap: a journal line can carry a whole
// prompt or a git error, and must be a value rather than a read error.
func eachLine(r io.Reader, fn func(line []byte) bool) error {
	br := bufio.NewReader(r)
	for {
		chunk, err := br.ReadBytes('\n')
		if len(chunk) > 0 && !fn(chunk) {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// encodeLine renders record as one compact JSON line terminated by exactly
// one '\n'. The field order and escaping are the frozen on-disk format,
// pinned byte-for-byte by testdata/go-written.jsonl.
//
// Never use json.Marshal here — it always HTML-escapes, and there is no way
// to turn that off on it.
func encodeLine(record events.Event) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Go's encoding/json HTML-escapes <, > and & by default; that would break
	// the journal's byte format, so it must be off.
	// Non-ASCII text stays literal UTF-8 for ordinary characters: no parsed
	// value changes. DEL (U+007F), the C1 block (U+0080-U+009F) and every
	// Unicode format character (Cf: the bidi controls, zero-width U+200B-
	// U+200D, BOM U+FEFF, soft hyphen U+00AD, tag characters; tevel-n9umc) are
	// rewritten as \uXXXX by term.EscapeJSONControls below, because
	// worker-controlled text (phase messages, questions, blocked reasons)
	// lands in `data` and an operator cats/tails the journal on a terminal.
	// The rewrite is parse-equal (tevel-m9zu6.163).
	enc.SetEscapeHTML(false)
	// json.Encoder already emits compact JSON (no space after ':' or ','),
	// so there is nothing else to configure.
	//
	// Key order: json.Encoder sorts map[string]any keys automatically at
	// every depth (data's own keys included), and events.Event is a
	// STRUCT, so its fields serialize in DECLARATION order — which is
	// exactly why events.Event declares its fields ALPHABETICALLY BY JSON
	// TAG (actor, data, event, run, seq, ts). If you find yourself
	// wanting to reorder those fields, STOP — that is the journal format
	// contract.
	if err := enc.Encode(record); err != nil {
		return nil, err
	}
	// Encoder.Encode already appended exactly one trailing '\n' — do not
	// add a second.
	return term.EscapeJSONControls(buf.Bytes()), nil
}

// decodeJSONObject decodes one journal line into a JSON object, keeping each
// number's original literal text (json.Number) so large or precise values
// survive.
//
// Returns ok=false unless the line is ENTIRELY one JSON object — valid JSON
// that isn't an object is rejected, and so is an object followed by
// anything but whitespace. That trailing-data check is not pedantry:
// json.Decoder is a STREAM decoder, so Decode returns the FIRST value and
// says nothing about what follows it. Without the check, `{...}{...}` and
// `{...}x` would read as one event and silently drop the rest.
//
// That shape is reachable without a hand-edited file: no writer emits a
// LEADING separator, so appending to a file whose last line has no trailing
// newline concatenates two events into one line. Refusing it keeps the
// readers from replaying an event and from computing a next seq from it. See
// TestDecodeLineTrailingDataIsDroppedByReadAndAppend.
//
// dec.More() is NOT the check that gets this right: at the top level it
// peeks one non-space byte and reports false for '}' and ']', so
// `{"a":1}}` would slip through as clean. A second Decode against io.EOF is
// exact instead — that is what this gets, by calling strictjson rather than
// implementing the check a second time here.
//
// The map[string]any narrowing stays HERE, not in strictjson: it is a journal
// concern, not the shared helper's, which returns whatever `any` a JSON value
// decodes to and lets every caller narrow for itself.
func decodeJSONObject(text string) (map[string]any, bool) {
	raw, err := strictjson.Decode(text)
	if err != nil {
		return nil, false
	}
	m, ok := raw.(map[string]any)
	return m, ok
}

// Read returns every well-formed event in path, in write order. It is
// IterEvents collected into a slice.
func Read(path string) ([]events.Event, error) {
	var out []events.Event
	err := IterEvents(path, func(e events.Event) bool {
		out = append(out, e)
		return true
	})
	return out, err
}

// IterEvents is the forgiving reader: it calls yield once per well-formed
// event in path, in write order, and stops early the moment yield returns
// false.
//
// A MISSING FILE IS NOT AN ERROR — it yields nothing and returns nil. So is
// a path that exists but is not a regular file.
//
// A line is skipped, and yields nothing, when it is not exactly one JSON
// object (a torn tail from a writer killed mid-append; trailing data after
// the object — see decodeJSONObject) OR when events.EventFromJSONMap rejects its
// fields. Tolerance has to cover both steps: guarding only the parse is how
// one malformed line once took down the whole scheduler, because appends
// kept succeeding while nothing could read the file.
//
// IterEvents and nextSeq share eachLine + decodeEvent, so they cannot
// disagree about which lines are events. A last line with no trailing
// newline is still attempted, and skipped if malformed like any other.
func IterEvents(path string, yield func(events.Event) bool) (err error) {
	// A journal.jsonl that is a DIRECTORY (or a fifo, or a socket) yields
	// nothing rather than an error out of Read: load_board must not be taken
	// down by a non-file at the journal path.
	if isNotAFile(path) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("journal %s: open: %w", path, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()

	err = eachLine(f, func(line []byte) bool {
		if ev, ok := decodeEvent(line); ok {
			return yield(ev)
		}
		return true
	})
	if err != nil {
		return fmt.Errorf("journal %s: read: %w", path, err)
	}
	return nil
}

// decodeEvent turns one raw journal line into an Event: trim surrounding
// whitespace with bytes.TrimSpace (the same for both readers; a line padded
// with U+001C-U+001F is not trimmed and is dropped by both), decode exactly
// one JSON object, then coerce its fields.
func decodeEvent(line []byte) (events.Event, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return events.Event{}, false
	}
	raw, ok := decodeJSONObject(string(trimmed))
	if !ok {
		return events.Event{}, false
	}
	return events.EventFromJSONMap(raw)
}

// isNotAFile reports that path exists and is NOT a regular file — the shape
// for which os.Open answers with a usable handle or an unhelpful error.
//
// A STAT FAILURE IS NOT THIS FUNCTION'S BUSINESS and returns false, so the
// caller falls through to its own open and keeps whatever error handling it
// already had. That split is deliberate: only (ENOENT, ENOTDIR, EBADF, ELOOP) mean "no
// such file" (see isIgnoredStatError); everything else, EACCES above all, is
// an error. os.Open already draws that division;
// re-deciding it here would only be a second place to get it wrong.
func isNotAFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.Mode().IsRegular()
}

// DiscoverRunIDs returns the ids of every run under runsDir that has a
// journal file on disk, sorted for stable output.
//
// A missing or non-directory runsDir returns an EMPTY, NON-NIL slice and no
// error, so a
// caller can range the result directly with no nil check.
//
// ANY OTHER ReadDir FAILURE IS RETURNED, and that is the whole reason this
// function has an error in its signature. Swallowing every error made an
// existing-but-unreadable runs/ report ZERO RUNS, indistinguishable from an
// empty fleet. "No runs" is
// the dangerous direction to guess in: a reconciler handed it treats every
// live pane as unowned.
func DiscoverRunIDs(runsDir string) ([]string, error) {
	// Clean once so the directory listing and the per-run journal paths
	// (built with the cleaning filepath.Join) name the same directory.
	runsDir = filepath.Clean(runsDir)
	switch info, err := os.Stat(runsDir); {
	case err == nil && !info.IsDir():
		return []string{}, nil
	case err != nil && isIgnoredStatError(err):
		// The errnos isIgnoredStatError names: the directory is simply
		// not there, which is not a failure to report.
		return []string{}, nil
	case err != nil:
		return []string{}, fmt.Errorf("journal runs %s: stat: %w", runsDir, err)
	}
	entries, err := os.ReadDir(runsDir)
	if err != nil {
		return []string{}, fmt.Errorf("journal runs %s: read directory: %w", runsDir, err)
	}

	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		// Stat each candidate with the SAME errno split as the stat above — not
		// a blanket `statErr != nil` skip, which would omit an unreadable run
		// directory (chmod 000) and return the other runs as though that one
		// did not exist.
		//
		// Same reasoning as the outer check, and it has to be applied here
		// too or the guarantee is only half true: reporting a SHORT run list
		// to a reconciler is the same dangerous direction as reporting an
		// empty one, because the runs that went missing are exactly the ones
		// whose panes are still alive and now look unowned.
		info, statErr := os.Stat(Path(filepath.Join(runsDir, entry.Name())))
		switch {
		case statErr != nil && isIgnoredStatError(statErr):
			// No journal there: not a run. The ordinary case for a stray
			// directory under runs/.
			continue
		case statErr != nil:
			return []string{}, fmt.Errorf(
				"journal runs %s: stat %s: %w", runsDir, entry.Name(), statErr)
		case !info.Mode().IsRegular():
			// A journal.jsonl that is a directory, a fifo or a socket is not
			// a file either.
			continue
		}
		ids = append(ids, entry.Name())
	}
	sort.Strings(ids)
	return ids, nil
}

// isIgnoredStatError reports whether err is one of the errnos that mean "no
// such file or directory" — ENOENT, ENOTDIR, EBADF, ELOOP — rather than a
// real failure. Everything else (EACCES, EIO, ...) is reported.
func isIgnoredStatError(err error) bool {
	return errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.ELOOP)
}
