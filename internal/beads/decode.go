package beads

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/tracker"
)

// bdArgv is one `bd` argument list (without Bin), and text and json accept
// nothing else. It is a struct, not a named []string, ON PURPOSE: a []string
// literal is assignable to a named slice type, so only a struct makes a
// hand-written argv fail to compile and routes every call through beadArgv.
type bdArgv struct {
	words []string
}

// beadArgv builds `sub flags... -- positionals...`, the one argv shape every
// CLI method uses.
//
// flags are author-written literals only ("--json", "--status", StatusOpen).
// Anything a caller supplies — a bead id, note text — is a POSITIONAL, and
// every positional follows the "--" terminator, so one beginning with a
// hyphen stays an argument instead of reaching bd's flag parser. That is not
// a cosmetic risk: `bd update -abc --claim` exits 0 and updates a DIFFERENT
// bead. The terminator is omitted when there are no positionals, since there
// is then nothing for it to protect.
//
// The sanctioned exceptions: CLI.FocusTree (--id=), CLI.Children (--parent=)
// and CLI.ClosedSince (--label-any=) carry caller data in the flags slot, and
// only in the single-token --flag=value form. A leading hyphen then stays
// bound to its flag and never reaches bd's flag parser as a flag of its own.
// CLI.Close is the one two-token case (--reason <reason>): --reason is a
// string flag, so bd's parser takes the next word as its value whatever it
// begins with (`bd close --reason --force -- <id>` closes with the reason
// "--force"; it does not force), and the bead id still follows "--".
func beadArgv(sub string, flags []string, positionals ...string) bdArgv {
	words := make([]string, 0, 2+len(flags)+len(positionals))
	words = append(words, sub)
	words = append(words, flags...)
	if len(positionals) > 0 {
		words = append(words, "--")
		words = append(words, positionals...)
	}
	return bdArgv{words: words}
}

// text runs `bd` with args and returns its stdout. A checked (zero-valued
// Options) call: a *process.CommandFailed is translated into errs.ErrBeads
// carrying the failure's Describe() text, so the tool's STDERR reaches the
// caller.
func (c *CLI) text(args bdArgv) (string, error) { return c.textWithin(args, 0) }

// transportError is a bd failure classified as transport: same text as
// the errs.ErrBeads error it carries, and it also matches ErrTransport.
type transportError struct{ err error }

func (e *transportError) Error() string   { return e.err.Error() }
func (e *transportError) Unwrap() []error { return []error{e.err, ErrTransport} }

// notFoundError is a bd failure that says the bead does not exist: same
// text as the errs.ErrBeads error it carries, and it also matches
// ErrNotFound.
type notFoundError struct{ err error }

// unreachableError is a bd failure saying the tracker's server could not be
// reached: same text as the errs.ErrBeads error it carries, and it also
// matches ErrUnreachable.
type unreachableError struct{ err error }

func (e *unreachableError) Error() string   { return e.err.Error() }
func (e *unreachableError) Unwrap() []error { return []error{e.err, ErrUnreachable} }

// unreachableTexts are the phrases bd prints when it cannot connect to its
// Dolt server ("failed to open database: Dolt server unreachable at <addr>:
// dial tcp <addr>: connect: connection refused"), matched lower-cased.
var unreachableTexts = []string{"server unreachable", "connection refused"}

func (e *notFoundError) Error() string   { return e.err.Error() }
func (e *notFoundError) Unwrap() []error { return []error{e.err, ErrNotFound} }

// noIssueFoundTexts are the phrases bd show prints for a bead that does not
// exist, matched lower-cased: "Error: no issue found matching ..." and, on bd
// v1.3.4, the JSON error "no issues found matching the provided IDs".
var noIssueFoundTexts = []string{"no issue found", "no issues found"}

// issueNotFoundPattern matches bd v1.3.4's stderr line "Issue <id> not found".
// It is deliberately anchored on "issue <id>" so a bare "not found" (command,
// database or file not found) never classifies as a missing bead.
var issueNotFoundPattern = regexp.MustCompile(`\bissue \S+ not found\b`)

// isNoIssueFound reports whether lowered bd output says the bead is missing.
func isNoIssueFound(lowered string) bool {
	return slices.ContainsFunc(noIssueFoundTexts, func(text string) bool { return strings.Contains(lowered, text) }) ||
		issueNotFoundPattern.MatchString(lowered)
}

// textWithin is text with an explicit timeout (0 = process.DefaultTimeout).
// A failure is classified as transport on the command's Stdout/Stderr (or a
// kill at its timeout) only, never on the argv: note text there must not
// classify.
func (c *CLI) textWithin(args bdArgv, timeout time.Duration) (string, error) {
	return c.classifiedTextWithin(args, timeout, false)
}

// classifiedTextWithin is textWithin that, when notFound is set (the show
// path only), also reports a non-transport failure whose Stdout/Stderr says
// no issue was found as matching ErrNotFound. Transport classification wins,
// then a failure saying the server could not be reached (ErrUnreachable, on
// every path).
func (c *CLI) classifiedTextWithin(args bdArgv, timeout time.Duration, notFound bool) (string, error) {
	argv := append([]string{Bin}, args.words...)
	result, err := c.runner.Run(argv, process.Options{Cwd: c.cwd, Timeout: timeout})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			inner := errs.Beadsf("%s", failed.Result.Describe())
			output := failed.Result.Stdout + "\n" + failed.Result.Stderr
			if failed.Result.TimedOutAfter > 0 || tracker.TransportOutput(output) {
				return "", &transportError{err: inner}
			}
			lowered := strings.ToLower(output)
			if slices.ContainsFunc(unreachableTexts, func(text string) bool { return strings.Contains(lowered, text) }) {
				return "", &unreachableError{err: inner}
			}
			if notFound && isNoIssueFound(lowered) {
				return "", &notFoundError{err: inner}
			}
			return "", inner
		}
		return "", err
	}
	return result.Stdout, nil
}

// json runs `bd` with args and decodes its stdout into Records.
//
// Empty (after strings.TrimSpace) stdout is an empty result with no error. A
// top-level JSON OBJECT becomes a one-element slice; a top-level ARRAY
// becomes its elements that are objects, with anything else in the array
// dropped; a top-level STRING yields an empty result. A parse failure is
// reported as errs.ErrBeads carrying the first rawOutputCap CODE POINTS of
// the raw output.
//
// The whole text is validated with json.Unmarshal into a json.RawMessage
// first, and json.Unmarshal — unlike a bare json.Decoder.Decode — rejects
// TRAILING DATA after the first value. That matters: `{"id":"a"} {"id":"b"}`
// read by a streaming Decode would silently drop the second bead, and this
// is the scheduler's only source of work.
//
// A top-level NUMBER, BOOL, or NULL is reported as errs.ErrBeads rather than
// folded into the empty-result case: an empty result is a plausible-but-wrong
// domain value here — a silently-empty work queue, indistinguishable at the
// call site from a real one — so the raise-point rule
// refuses it.
//
// Each object is decoded into a typed Record (see its doc comment). A record
// whose field has the wrong JSON type is NOT coerced: the whole call fails
// with errs.ErrBeads naming the bd command.
func (c *CLI) json(args bdArgv) ([]Record, error) { return c.jsonWithin(args, 0) }

// jsonWithin is json with an explicit timeout (0 = process.DefaultTimeout).
func (c *CLI) jsonWithin(args bdArgv, timeout time.Duration) ([]Record, error) {
	return c.classifiedJSONWithin(args, timeout, false)
}

// classifiedJSONWithin is jsonWithin with classifiedTextWithin's notFound
// flag.
func (c *CLI) classifiedJSONWithin(args bdArgv, timeout time.Duration, notFound bool) ([]Record, error) {
	text, err := c.classifiedTextWithin(args, timeout, notFound)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(text)
	if raw == "" {
		return []Record{}, nil
	}

	var parsed json.RawMessage
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, jsonError(args.words, raw)
	}
	return recordsFrom(args.words, parsed, raw)
}

// recordsFrom maps json's validated top-level value onto Records: an OBJECT
// becomes a one-element slice, an ARRAY becomes its object elements
// (anything else in the array dropped), and a STRING yields an empty result.
// EVERY OTHER value is the loud "bare top-level scalar" error — see json's own
// doc comment above. The refusal is the DEFAULT arm on purpose, so a shape
// nobody enumerated is refused rather than read as an empty queue.
func recordsFrom(args []string, parsed json.RawMessage, raw string) ([]Record, error) {
	switch firstByte(parsed) {
	case '{':
		record, err := decodeRecord(args, parsed)
		if err != nil {
			return nil, err
		}
		return []Record{record}, nil
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(parsed, &items); err != nil {
			return nil, jsonError(args, raw)
		}
		out := []Record{}
		for _, item := range items {
			if firstByte(item) != '{' {
				continue
			}
			record, err := decodeRecord(args, item)
			if err != nil {
				return nil, err
			}
			out = append(out, record)
		}
		return out, nil
	case '"':
		return []Record{}, nil
	default:
		return nil, errs.Beadsf("bd %s returned a bare top-level %s, not an object or array: %q",
			strings.Join(args, " "), jsonScalarKind(parsed), term.Head(raw, rawOutputCap))
	}
}

// decodeRecord decodes one JSON object into a Record, reporting a field of
// the wrong type as errs.ErrBeads naming the bd command. Metadata is never a
// decode error: JSON null is normalised to nil, any other shape is kept raw.
func decodeRecord(args []string, obj json.RawMessage) (Record, error) {
	var record Record
	if err := json.Unmarshal(obj, &record); err != nil {
		return Record{}, errs.Beadsf("bd %s returned a record shachar cannot read: %v",
			strings.Join(args, " "), err)
	}
	if firstByte(record.Metadata) == 'n' {
		record.Metadata = nil // JSON null: zero value, like every other field
	}
	return record, nil
}

// deployRunFrom is Record.DeployRun's lenient reader; see its doc comment.
func deployRunFrom(metadata json.RawMessage) string {
	if firstByte(metadata) != '{' {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(metadata, &fields); err != nil {
		return ""
	}
	raw, ok := fields[DeployRunKey]
	if !ok {
		return ""
	}
	var run string
	if err := json.Unmarshal(raw, &run); err != nil {
		return ""
	}
	return run
}

// firstByte returns v's first non-whitespace byte, or 0 when there is none.
// The JSON whitespace set is exactly space, tab, newline and carriage return.
func firstByte(v json.RawMessage) byte {
	for _, b := range v {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return b
		}
	}
	return 0
}

// rawOutputCap caps, in CODE POINTS, the raw bd stdout quoted into a decode
// error. This package's own policy: it bounds untrusted subprocess text on its
// way into an error message, and is free to diverge from any other package's
// cap that happens to share the value.
const rawOutputCap = 200

// jsonError renders the "did not return JSON" message this package's tests
// assert on, truncating raw to its first rawOutputCap CODE POINTS via
// term.Head.
// Every bd read that refuses stdout it cannot take as the expected JSON builds
// its error here (json and recordsFrom above, and readers in beads.go), so the
// asserted text has one home however many callers it has.
func jsonError(args []string, raw string) error {
	return errs.Beadsf("bd %s did not return JSON: %q", strings.Join(args, " "), term.Head(raw, rawOutputCap))
}

// jsonScalarKind names the top-level JSON scalar shape behind the "bare
// top-level" error above, for the message only, from the value's first
// byte: 'n' is null, 't'/'f' a bool, anything else a number.
func jsonScalarKind(v json.RawMessage) string {
	switch firstByte(v) {
	case 'n':
		return "null"
	case 't', 'f':
		return "bool"
	default:
		return "number"
	}
}
