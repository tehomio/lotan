package closeout

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
)

// The OpenSpec change guard: a capability epic without a terminal gate stamp
// or with a merged-pr stamp stays open while its OpenSpec change is active on
// the base ref. It reads only git (ls-tree) and never fetches or writes, so
// a stale ref only keeps an epic open longer.

// openSpecChangeMetadataKey is the bead metadata key naming the OpenSpec
// change a capability epic implements.
const openSpecChangeMetadataKey = "openspec_change"

// terminalGateMetadataKey is the handoff stamp key written by handoff_modes.
const terminalGateMetadataKey = "terminal_gate"

// SafeOpenSpecChange is the change-name shape the guard will read. It is the
// same pattern as the OpenSpec finalizer's SAFE_CHANGE, so a name the
// finalizer would refuse is never turned into a git path here either.
var SafeOpenSpecChange = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// OpenSpecChangeOf returns the OpenSpec change rec names. The metadata comes
// first: it is present when the metadata is a JSON object whose
// openspec_change key holds a string that is non-empty after trimming
// whitespace. Without one, rec's notes are the fallback: the first
// `openspec=<name>` or `openspec_change=<name>` token whose name is a safe
// change name (SafeOpenSpecChange). Anything else is not present.
func OpenSpecChangeOf(rec beads.Record) (name string, present bool) {
	return openSpecChangeFrom(rec, epicMetadataFields(rec))
}

// openSpecChangeFrom is OpenSpecChangeOf over rec's already-decoded metadata.
func openSpecChangeFrom(rec beads.Record, fields map[string]json.RawMessage) (string, bool) {
	if name, ok := openSpecChangeName(fields); ok {
		return name, true
	}
	return openSpecChangeInNotes(rec.Notes)
}

// openSpecNotesToken is a notes token naming an OpenSpec change.
var openSpecNotesToken = regexp.MustCompile(`(?:^|\s)openspec(?:_change)?=([^\s,;'"()]+)`)

// openSpecChangeInNotes is the first safe change name a notes token names.
// An unsafe name is skipped, never turned into a git path.
func openSpecChangeInNotes(notes string) (string, bool) {
	for _, m := range openSpecNotesToken.FindAllStringSubmatch(notes, -1) {
		if SafeOpenSpecChange.MatchString(m[1]) {
			return m[1], true
		}
	}
	return "", false
}

func epicMetadataFields(rec beads.Record) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &fields); err != nil {
		return nil
	}
	return fields
}

func openSpecChangeName(fields map[string]json.RawMessage) (name string, present bool) {
	raw, ok := fields[openSpecChangeMetadataKey]
	if !ok {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	return value, true
}

// terminalGatePolicy is how the epic's handoff stamp affects the archive check.
type terminalGatePolicy int

const (
	terminalGateCheckArchive terminalGatePolicy = iota
	terminalGateSkipArchive
	terminalGateInvalid
)

func terminalGatePolicyOf(fields map[string]json.RawMessage) terminalGatePolicy {
	raw, present := fields[terminalGateMetadataKey]
	if !present {
		return terminalGateCheckArchive // Legacy, unstamped epic.
	}
	// Match the stamp vocabulary exactly. A null decodes to the empty
	// string, which is not a gate.
	var gate string
	if err := json.Unmarshal(raw, &gate); err != nil {
		return terminalGateInvalid
	}
	switch gate {
	case "commit", "draft-pr", "ready-pr":
		return terminalGateSkipArchive
	case "merged-pr":
		return terminalGateCheckArchive
	default:
		return terminalGateInvalid
	}
}

// Verdict is the guard's reading of one change on the base ref.
type Verdict int

const (
	// VerdictArchived: the change directory is absent; the epic may close.
	VerdictArchived Verdict = iota
	// VerdictActive: the change directory is present; the epic is held.
	VerdictActive
	// VerdictUnreadable: the read failed or was refused; the epic is held.
	VerdictUnreadable
	// VerdictInvalid: the change name is not a safe change name; held.
	VerdictInvalid
)

// GuardFunc is the OpenSpec guard with its verdict exposed, so the closeout
// gate can tell an active change (which an integration branch may still
// archive) from an unreadable or invalid one.
type GuardFunc func(rec beads.Record) (cause string, verdict Verdict, held bool)

// NewOpenSpecGuard returns the OpenSpec change guard reading changes on ref
// of the git directory repo.
//
// A recognized non-merged gate skips the archive check. A present but invalid
// gate holds the epic and reports one error per epic. For a merged-pr or
// missing gate, an epic naming no openspec_change is not held; otherwise the
// guard reads the change directory on ref with
//
//	git -C <repo> ls-tree -d --name-only <ref> -- openspec/changes/<name>
//
// and holds the epic while the directory is present (the change is still
// active), releasing it once the directory is absent (archived).
//
// It fails closed: an unreadable ref, a ref that begins with '-', or an
// unsafe change name holds the epic and reports one error. The returned
// closure memoizes its verdict per change, so a change is read at most once
// per guard however many epics name it, and each error is reported once.
// addError may be nil.
func NewOpenSpecGuard(runner process.Runner, repo, ref string, addError func(string)) GuardFunc {
	if addError == nil {
		addError = func(string) {}
	}
	memo := map[string]Verdict{}
	badGates := map[string]bool{}
	return func(rec beads.Record) (string, Verdict, bool) {
		fields := epicMetadataFields(rec)
		switch terminalGatePolicyOf(fields) {
		case terminalGateSkipArchive:
			return "", VerdictArchived, false
		case terminalGateInvalid:
			const cause = "has an invalid terminal_gate stamp"
			if !badGates[rec.ID] {
				addError(fmt.Sprintf("epic %s: %s; held open", rec.ID, cause))
				badGates[rec.ID] = true
			}
			return cause, VerdictInvalid, true
		}
		name, ok := openSpecChangeFrom(rec, fields)
		if !ok {
			return "", VerdictArchived, false
		}
		verdict, seen := memo[name]
		if !seen {
			verdict = ReadOpenSpecChange(runner, repo, rec, name, ref, addError)
			memo[name] = verdict
		}
		switch verdict {
		case VerdictInvalid:
			return fmt.Sprintf("names an invalid openspec change %q", name), verdict, true
		case VerdictActive:
			return fmt.Sprintf("openspec change %s is still active on %s", name, ref), verdict, true
		case VerdictUnreadable:
			return fmt.Sprintf("openspec change %s could not be read from %s", name, ref), verdict, true
		default:
			return "", verdict, false
		}
	}
}

// ReadOpenSpecChange is one uncached guard read of name on ref, reporting
// any error through addError. It refuses an unsafe name or a dash-led ref
// before running anything.
func ReadOpenSpecChange(runner process.Runner, repo string, rec beads.Record, name, ref string, addError func(string)) Verdict {
	if !SafeOpenSpecChange.MatchString(name) {
		addError(fmt.Sprintf("epic %s: metadata openspec_change %q is not a valid change name; held open", rec.ID, name))
		return VerdictInvalid
	}
	path := "openspec/changes/" + name
	if strings.HasPrefix(ref, "-") {
		addError(fmt.Sprintf("epic close: cannot read %s on %s: base ref begins with '-'", path, ref))
		return VerdictUnreadable
	}
	if runner == nil {
		runner = process.Default
	}
	argv := []string{"git", "-C", repo, "ls-tree", "-d", "--name-only", ref, "--", path}
	result, err := runner.Run(argv, process.Options{NoCheck: true})
	if err != nil || result.ReturnCode != 0 {
		detail := strings.TrimSpace(result.Stderr)
		if detail == "" && err != nil {
			detail = err.Error()
		}
		if detail == "" {
			detail = fmt.Sprintf("exit %d", result.ReturnCode)
		}
		addError(fmt.Sprintf("epic close: cannot read %s on %s: %s", path, ref, detail))
		return VerdictUnreadable
	}
	if strings.TrimSpace(result.Stdout) == path {
		return VerdictActive
	}
	return VerdictArchived
}

// AwareHold wraps an OpenSpec guard for one close plan: an epic held only
// because its change is still active on the base ref is not held while its
// closeout is in flight (inFlight), or, for root, while epic/<root> is ahead
// of the base ref (ahead, asked at most once per epic), because the change is
// archived on the integration branch and lands with it. The gate holds such
// an epic behind its integration pull request instead, and the caller
// re-checks the guard fresh after the merge.
func AwareHold(
	guard GuardFunc, root string, inFlight func(id string) bool, ahead func(rec beads.Record) bool,
) selection.HoldFunc {
	pending := map[string]bool{}
	return func(rec beads.Record) (string, bool) {
		cause, verdict, held := guard(rec)
		if !held || verdict != VerdictActive {
			return cause, held
		}
		if inFlight(rec.ID) {
			return "", false
		}
		if rec.ID != root {
			return cause, held
		}
		pend, seen := pending[rec.ID]
		if !seen {
			pend = ahead(rec)
			pending[rec.ID] = pend
		}
		if pend {
			return "", false
		}
		return cause, held
	}
}
