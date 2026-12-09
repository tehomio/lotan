// The flat summary record left beside a finished run's journal.
//
// The package doc comment lives in archive.go.

package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

// SummaryFilename is the name the summary always takes, inside whichever
// directory it is written to.
const SummaryFilename = "summary.json"

// Retirement metadata keys carried as summary extras.
const (
	SummaryKeyRetired        = "retired"
	SummaryKeyRetiredRoot    = "retired_root"
	SummaryKeyGeneration     = "generation"
	SummaryKeyNextGeneration = "next_generation"
)

// WriteSummaryWith writes the run's summary with extra keys merged into the
// payload after the fixed keys. A fixed key always wins: an extra whose name
// equals one of the fourteen fixed keys is ignored, so the fixed keys never
// change. nil or empty extra writes exactly WriteSummary's bytes.
//
// See WriteSummary for the specification of the fourteen fixed keys and the
// encoding contract.
func WriteSummaryWith(runDir string, run model.RunState, extra map[string]any) (string, error) {
	// A nil *int64 / *string / *PullRequest in an `any` encodes as null, which
	// is what makes the optional fields free here: the pointer goes into the
	// payload as it stands, and nothing has to branch on it.
	payload := map[string]any{
		"run_id":        run.RunID,
		"bead_id":       run.BeadID,
		"title":         run.Title,
		"stage":         run.Stage(),
		"lifecycle":     string(run.Lifecycle),
		"branch":        run.Branch,
		"domain":        run.Domain,
		"worktree":      run.Worktree,
		"exit_code":     run.ExitCode,
		"lost_reason":   run.LostReason,
		"archive_path":  run.ArchivePath,
		"pull_request":  summaryPullRequest(run.PR),
		"questions":     summaryQuestions(run.Questions),
		"last_event_ts": run.LastEventTS,
	}

	// Merge extras after the fixed keys; fixed keys always win.
	for k, v := range extra {
		if _, fixed := payload[k]; fixed {
			continue
		}
		payload[k] = v
	}

	body, err := encodeSummary(payload)
	if err != nil {
		return "", fmt.Errorf("write summary %s: %w", runDir, err)
	}

	// joinPath is filepath.Join (see archive.go), so runDir is cleaned like
	// every other archive path.
	path := joinPath(runDir, SummaryFilename)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return "", fmt.Errorf("write summary %s: %w", path, err)
	}
	return path, nil
}

// WriteSummary writes a flat, greppable record of how the run ended, next to
// its journal, and returns the path it wrote. It is WriteSummaryWith with no
// extras.
//
// It does NOT create runDir. Writing the summary into a missing directory is an
// error, and the difference from journal.Append (which does MkdirAll) is the
// reason this is spelled out: the summary is written into a run directory that
// already holds the journal it sits beside, so a missing one means the caller
// has the wrong path, not that a directory is owed.
//
// # The payload
//
// Fourteen keys, with the two enums flattened to their wire strings ("merged",
// "success"). `lifecycle` is the same flattening for the same reason, and —
// like those two — is BELT-AND-BRACES: a Go defined string type marshals as its
// underlying string, so `run.Lifecycle` in place of `string(run.Lifecycle)` is
// byte-for-byte identical and NO test in this package can catch its removal.
// Verified, not assumed, exactly as for the pull request's pair — see
// summaryPullRequest for the full argument, which covers all three conversions.
// pull_request is null when there is no PR, exit_code and a question's answer
// are null when unset, and both questions and a question's options render as []
// rather than null when empty — see summaryQuestions.
//
// # The encoding, which is a wire format and not a style choice
//
// The document is JSON with sorted keys, two-space indent and one trailing
// newline, and the bytes are the contract: readers of an existing .scheduler/
// must keep working across versions. Three properties of encoding/json have to
// be steered to produce them:
//
//   - HTML ESCAPING OFF. Go escapes <, > and & by default to the SIX-CHARACTER
//     sequences \u003c, \u003e and \u0026 — not to HTML entities, which is worth
//     spelling out because a test looking for `&lt;` would pass against an
//     escaping encoder and prove nothing. json.Marshal of "a <b> & c" is
//     "a \u003cb\u003e \u0026 c". json.MarshalIndent cannot turn that off at
//     all, which is why this goes through an Encoder. journal.go's encodeLine
//     made the identical call for the identical reason.
//   - THE INDENT AND THE TRAILING NEWLINE COME FROM THE ENCODER. SetIndent("",
//     "  ") is a two-space indent, and Encode appends exactly one '\n', so
//     nothing else adds a second. Separators are "," with no trailing space and
//     ": " after a key, and an empty container collapses to {} / [] on one line.
//   - SORTED KEYS COME FROM USING MAPS, NOT STRUCTS. encoding/json sorts map
//     keys at every depth and emits STRUCT fields in declaration order, so
//     building the payload as map[string]any all the way down makes the
//     sorting free and takes the ordering hazard away entirely — there is no
//     field order here to get wrong. Keys compare as UTF-8 bytes, which is
//     code-point order: on a key set mixing "Z_upper", "_under" and
//     "a_empty_obj" — where '_' (0x5F) sits between them — that is the exact
//     sequence emitted.
//
// NON-ASCII CHARACTERS ARE WRITTEN AS LITERAL UTF-8, not escaped to \uXXXX.
// (An accented e is its UTF-8 bytes, and U+1F600 is written literally rather
// than as the surrogate pair \ud83d\ude00.) summary.json is on the BYTE-WISE
// side of the razor, not the parsed one, and this is a SPELLING choice only —
// any JSON reader accepts both forms and no parsed value differs at any
// codepoint. Do NOT "fix" it to escape non-ASCII, apart from the
// terminal-control set described below. TestWriteSummaryPinsTheBytes pins the
// bytes for ASCII payloads; no test pins the non-ASCII shape.
// (U+2028 and U+2029 are the one non-ASCII pair that IS escaped: Go escapes
// those two unconditionally, escapeHTML or not, so the file carries the literal
// six characters \u2028.)
//
// TERMINAL CONTROLS ARE ESCAPED: the encoded document is passed through
// term.EscapeJSONControls, which rewrites DEL (U+007F), the C1 block
// (U+0080-U+009F) and every Unicode format character (Cf: the bidi
// controls, zero-width, BOM, soft hyphen, tag characters; tevel-n9umc) as
// lowercase \uXXXX, because title, lost_reason and question
// text are worker-controlled and the file is read on a terminal
// (tevel-m9zu6.163). TestWriteSummaryEscapesTerminalControls pins the escaped
// bytes, DEL included. Every C0 character is escaped by encoding/json itself:
// \b, \f, \n, \r and \t as the two-character escapes and everything else as
// lowercase \u00XX, U+001C-U+001F included.
//
// NOTHING IS TRIMMED, LOWERCASED OR OTHERWISE NORMALIZED HERE, and that is a
// decision about THIS site rather than a habit carried over from a neighbouring
// one: each field is interpolated straight out of the RunState, so there is no
// trim and no lower anywhere in it. RunState.attributed and RunState.owned_by
// DO trim and lower, which is exactly why this is written down — U+001C-U+001F
// are ordinary non-space characters throughout this package
// (fleets.NormalizeDomain refuses them outright, as it does every control
// character), but sites still differ in whether they trim, and the answer for a
// site that trims nothing is that a title of "  A\x1c  " reaches the file as
// "  A\x1c  ". TestWriteSummaryPinsTheBytes' "verbatim" case pins it.
//
// The file mode is 0o644, the literal journal.Append already uses for the file
// that sits beside this one. It is kept narrower than a 0o666-minus-umask
// create deliberately: nothing rewrites a summary, so the group- and
// world-write bits have no reader, and under umask 000 a default-mode create
// would produce 0o666. No test pins the mode, so a change to WriteSummaryWith's
// 0o644 literal would widen it unnoticed.
func WriteSummary(runDir string, run model.RunState) (string, error) {
	return WriteSummaryWith(runDir, run, nil)
}

// encodeSummary renders payload as sorted-key JSON with a two-space indent and
// one trailing newline.
//
// See WriteSummary for why this is an Encoder with escaping off rather than
// json.MarshalIndent, and why the '\n' is not appended here. The encoded
// document is then passed through term.EscapeJSONControls (see WriteSummary).
func encodeSummary(payload map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return term.EscapeJSONControls(buf.Bytes()), nil
}

// summaryPullRequest renders the pull request as a plain map, or nil when there
// is none.
//
// It returns an UNTYPED nil for a missing PR — an `any` holding a typed
// (*model.PullRequest)(nil) would encode as null too, but returning the map's
// value type rather than a pointer keeps every value in the payload a plain
// JSON shape.
//
// STATE AND CI ARE THE STRING VALUES, not the enum type: string(...) here is
// that flattening. The seven keys are PullRequest's seven fields; nothing is
// added and nothing is dropped.
//
// BOTH CONVERSIONS ARE BELT-AND-BRACES, MEASURED, and saying so is the point:
// encoding/json already emits "merged" for a PrState because a defined string
// type marshals as its underlying string. So no test in this package can catch
// the conversion being dropped — a mutant that removes it survives the whole
// file, verified rather than assumed. It stays because it states the wire
// contract explicitly, and because it is the one line that would keep this
// honest if PrState ever grew a MarshalJSON.
//
// WriteSummary's `string(run.Lifecycle)` is the THIRD member of that class, not
// a separate case: the same argument applies verbatim to Lifecycle, and
// dropping that conversion also survives the whole file. All three are listed
// here so a reader who finds one un-catchable conversion does not conclude the
// other two are catchable.
func summaryPullRequest(pr *model.PullRequest) any {
	if pr == nil {
		return nil
	}
	return map[string]any{
		"number":          pr.Number,
		"url":             pr.URL,
		"state":           string(pr.State),
		"ci":              string(pr.CI),
		"head_sha":        pr.HeadSHA,
		"review_decision": pr.ReviewDecision,
		"is_draft":        pr.IsDraft,
	}
}

// summaryQuestions renders each question as a plain map.
//
// BOTH SLICES ARE BUILT WITH make, NEVER LEFT NIL, and that is the one place a
// natural-looking Go implementation silently goes wrong: encoding/json renders
// a nil slice as `null` and a zero-length non-nil slice as `[]`.
// RunState.Questions and Question.Options are nil on any run that never had
// one — which is most runs — so passing them through would put
// `"questions": null` in the file, and a reader doing `for q in
// payload["questions"]` would stop working.
//
// The answer keeps its nil/"" distinction: Answer is a pointer, nil for an
// unanswered question and a pointer to "" for one answered with nothing,
// exactly as Question.Pending reads it.
func summaryQuestions(questions []model.Question) []any {
	payload := make([]any, 0, len(questions))
	for _, question := range questions {
		options := make([]string, 0, len(question.Options))
		options = append(options, question.Options...)
		payload = append(payload, map[string]any{
			"id":          question.ID,
			"text":        question.Text,
			"actor":       question.Actor,
			"options":     options,
			"asked_at":    question.AskedAt,
			"answer":      question.Answer,
			"answered_at": question.AnsweredAt,
		})
	}
	return payload
}

// maxSummaryBytes caps how much of a summary.json LatestSummary will read. A
// written summary is well under 2 KiB (fourteen short keys plus the Go-only
// extras); the cap leaves room for a run with many long questions while
// keeping a planted oversize file — or a symlink to an endless source, which
// is refused before it is read anyway — from being read without bound.
const maxSummaryBytes = 64 << 10

// LatestSummary returns the parsed summary.json of runID's newest archive under
// archiveRoot: the entries whose names IsArchiveOf(name, runID) accepts, sorted by name,
// last one wins. ok is false when archiveRoot is missing or holds no archive of runID.
// An unreadable, unparseable or non-object summary.json in that archive is an error.
//
// A summary.json that is not a regular file (a symlink, a FIFO, a device) or is
// larger than maxSummaryBytes is NO USABLE SUMMARY: ok is false and err is nil.
// The archive is worker-writable, and this is read on the scheduler's tick path
// (the previous-session link of every claim), so a planted FIFO must not block
// the tick and a planted huge file must not be read whole. See readSummaryFile.
func LatestSummary(archiveRoot, runID string) (map[string]any, bool, error) {
	names, err := ListArchives(archiveRoot, runID)
	if err != nil {
		return nil, false, fmt.Errorf("latest summary %s: %w", archiveRoot, err)
	}
	if len(names) == 0 {
		return nil, false, nil
	}
	path := joinPath(joinPath(archiveRoot, names[len(names)-1]), SummaryFilename)
	out, ok, err := decodeSummaryFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("latest summary %s: %w", path, err)
	}
	return out, ok, nil
}

// AllSummaries reads all usable summaries, ignoring damaged entries.
func AllSummaries(archiveRoot, runID string) ([]map[string]any, error) {
	names, err := ListArchives(archiveRoot, runID)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	for _, name := range names {
		out, ok, err := decodeSummaryFile(joinPath(joinPath(archiveRoot, name), SummaryFilename))
		if err == nil && ok {
			result = append(result, out)
		}
	}
	return result, nil
}

func decodeSummaryFile(path string) (map[string]any, bool, error) {
	body, usable, err := readSummaryFile(path)
	if err != nil || !usable {
		return nil, false, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, false, err
	}
	if out == nil {
		return nil, false, errors.New("not a JSON object")
	}
	return out, true, nil
}

// readSummaryFile reads path when it is a regular file of at most
// maxSummaryBytes. It opens once with O_NOFOLLOW|O_NONBLOCK and then requires
// the descriptor to be a regular file — worker.readUsageFile's pattern — so a
// symlink cannot redirect the read, a FIFO cannot block it, and there is no
// Lstat/Open race. usable is false (with a nil error) for a symlink, any
// non-regular file, or an oversize one; any other open or read failure,
// a missing file included, is returned.
func readSummaryFile(path string) (body []byte, usable bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	body, err = io.ReadAll(io.LimitReader(f, maxSummaryBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxSummaryBytes {
		return nil, false, nil
	}
	return body, true, nil
}
