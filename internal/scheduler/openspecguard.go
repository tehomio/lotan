// The OpenSpec change guard: a capability epic without a terminal gate stamp
// or with a merged-pr stamp stays open while its OpenSpec change is active on
// the base ref. The finished-epic classifier (selection.FinishedEpics)
// consults the guard only for an epic it would otherwise close.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
)

// openSpecChangeMetadataKey is the bead metadata key naming the OpenSpec
// change a capability epic implements.
const openSpecChangeMetadataKey = "openspec_change"

// terminalGateMetadataKey is the handoff stamp key written by handoff_modes.
const terminalGateMetadataKey = "terminal_gate"

// safeOpenSpecChange is the change-name shape the guard will read. It is the
// same pattern as the OpenSpec finalizer's SAFE_CHANGE, so a name the
// finalizer would refuse is never turned into a git path here either.
var safeOpenSpecChange = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// openSpecChangeOf returns the OpenSpec change rec names. The metadata comes
// first: it is present when the metadata is a JSON object whose
// openspec_change key holds a string that is non-empty after trimming
// whitespace. Without one, rec's notes are the fallback: the first
// `openspec=<name>` or `openspec_change=<name>` token whose name is a safe
// change name (safeOpenSpecChange). Anything else is not present.
func openSpecChangeOf(rec beads.Record) (name string, present bool) {
	return openSpecChangeFrom(rec, epicMetadataFields(rec))
}

// openSpecChangeFrom is openSpecChangeOf over rec's already-decoded metadata.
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
		if safeOpenSpecChange.MatchString(m[1]) {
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

// guardVerdict is the guard's reading of one change on the base ref.
type guardVerdict int

const (
	// verdictArchived: the change directory is absent; the epic may close.
	verdictArchived guardVerdict = iota
	// verdictActive: the change directory is present; the epic is held.
	verdictActive
	// verdictUnreadable: the read failed or was refused; the epic is held.
	verdictUnreadable
	// verdictInvalid: the change name is not a safe change name; held.
	verdictInvalid
)

// openSpecHold returns the OpenSpec change guard as a selection.HoldFunc.
//
// A recognized non-merged gate skips the archive check. A present but invalid
// gate holds the epic and adds one error per epic to the tick report. For a
// merged-pr or missing gate, an epic naming no openspec_change is not held;
// otherwise the guard reads the change directory on the configured base ref with
//
//	git -C <RepoRoot> ls-tree -d --name-only <BaseRef> -- openspec/changes/<name>
//
// and holds the epic while the directory is present (the change is still
// active), releasing it once the directory is absent (archived).
//
// It never fetches, never writes and never invokes openspec: the read is a
// plain ls-tree of whatever the base ref last fetched, so a stale ref only
// keeps an epic open longer. It fails closed: an unreadable ref, a base ref
// that begins with '-', or an unsafe change name holds the epic and adds one
// error to report. The returned closure memoizes its verdict per change, so a
// change is read at most once per call to openSpecHold (one tick's lifetime)
// however many epics name it, and each error is reported once.
//
// For merge-gated handoffs the archive is part of finishing the capability;
// non-merged handoffs have no consolidation child and leave the change active.
func (s *Scheduler) openSpecHold(report *TickReport) selection.HoldFunc {
	guard := s.openSpecGuard(report)
	return func(rec beads.Record) (string, bool) {
		cause, _, held := guard(rec)
		return cause, held
	}
}

// openSpecGuardFunc is openSpecHold's guard with its verdict exposed, so the
// closeout gate can tell an active change (which an integration branch may
// still archive) from an unreadable or invalid one.
type openSpecGuardFunc func(rec beads.Record) (cause string, verdict guardVerdict, held bool)

// openSpecGuard is openSpecHold with each hold's verdict; see openSpecHold.
// A bad terminal_gate stamp answers verdictInvalid.
func (s *Scheduler) openSpecGuard(report *TickReport) openSpecGuardFunc {
	memo := map[string]guardVerdict{}
	badGates := map[string]bool{}
	addError := func(msg string) {
		if report != nil {
			report.Errors = append(report.Errors, msg)
		}
	}
	return func(rec beads.Record) (string, guardVerdict, bool) {
		fields := epicMetadataFields(rec)
		switch terminalGatePolicyOf(fields) {
		case terminalGateSkipArchive:
			return "", verdictArchived, false
		case terminalGateInvalid:
			const cause = "has an invalid terminal_gate stamp"
			if !badGates[rec.ID] {
				addError(fmt.Sprintf("epic %s: %s; held open", rec.ID, cause))
				badGates[rec.ID] = true
			}
			return cause, verdictInvalid, true
		}
		name, ok := openSpecChangeFrom(rec, fields)
		if !ok {
			return "", verdictArchived, false
		}
		ref := s.Config.Worktree.BaseRef
		verdict, seen := memo[name]
		if !seen {
			verdict = s.readOpenSpecChange(rec, name, ref, addError)
			memo[name] = verdict
		}
		switch verdict {
		case verdictInvalid:
			return fmt.Sprintf("names an invalid openspec change %q", name), verdict, true
		case verdictActive:
			return fmt.Sprintf("openspec change %s is still active on %s", name, ref), verdict, true
		case verdictUnreadable:
			return fmt.Sprintf("openspec change %s could not be read from %s", name, ref), verdict, true
		default:
			return "", verdict, false
		}
	}
}

// readOpenSpecChange is one uncached guard read of name on ref, reporting
// any error through addError. It refuses an unsafe name or a dash-led ref
// before running anything.
func (s *Scheduler) readOpenSpecChange(rec beads.Record, name, ref string, addError func(string)) guardVerdict {
	if !safeOpenSpecChange.MatchString(name) {
		addError(fmt.Sprintf("epic %s: metadata openspec_change %q is not a valid change name; held open", rec.ID, name))
		return verdictInvalid
	}
	path := "openspec/changes/" + name
	if strings.HasPrefix(ref, "-") {
		addError(fmt.Sprintf("epic close: cannot read %s on %s: base ref begins with '-'", path, ref))
		return verdictUnreadable
	}
	runner := s.Runner
	if runner == nil {
		runner = process.Default
	}
	argv := []string{"git", "-C", s.Config.RepoRoot, "ls-tree", "-d", "--name-only", ref, "--", path}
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
		return verdictUnreadable
	}
	if strings.TrimSpace(result.Stdout) == path {
		return verdictActive
	}
	return verdictArchived
}
