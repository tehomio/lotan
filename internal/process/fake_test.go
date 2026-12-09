package process

import (
	"errors"
	"testing"
)

func TestRecordingRunnerLaterRegistrationWins(t *testing.T) {
	runner := &RecordingRunner{}
	runner.Register([]string{"bd", "show"}, "broad-default", 0)
	runner.Register([]string{"bd", "show", "tevel-1"}, "specific", 0)

	result, err := runner.Run([]string{"bd", "show", "tevel-1"}, Options{})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if result.Stdout != "specific" {
		t.Errorf("Stdout = %q, want %q (the later, more specific registration must win)", result.Stdout, "specific")
	}

	// A call the specific registration does not match still falls through
	// to the broad one.
	result, err = runner.Run([]string{"bd", "show", "tevel-2"}, Options{})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if result.Stdout != "broad-default" {
		t.Errorf("Stdout = %q, want %q", result.Stdout, "broad-default")
	}
}

func TestRecordingRunnerRegisteredNonZeroReturnCodeHonoursNoCheck(t *testing.T) {
	runner := &RecordingRunner{}
	runner.Register([]string{"git", "worktree", "add"}, "", 128)

	_, err := runner.Run([]string{"git", "worktree", "add", "/x"}, Options{})
	var failed *CommandFailed
	if !errors.As(err, &failed) {
		t.Fatalf("zero-valued Options: err = %v, want *CommandFailed", err)
	}
	if failed.Result.ReturnCode != 128 {
		t.Errorf("failed.Result.ReturnCode = %d, want 128", failed.Result.ReturnCode)
	}

	result, err := runner.Run([]string{"git", "worktree", "add", "/x"}, Options{NoCheck: true})
	if err != nil {
		t.Fatalf("Options{NoCheck: true}: err = %v, want nil", err)
	}
	if result.ReturnCode != 128 {
		t.Errorf("result.ReturnCode = %d, want 128", result.ReturnCode)
	}
}

// --- Register / Calls copy their argv, not alias it -------------------------

// --- CallsMatching's non-nil contract ---------------------------------------

// --- CallOptions: the Options counterpart of Calls -------------------------

// This unkeyed literal is what stops the per-field Options assertions in
// TestOptionsMatchingFiltersByPrefixAndReturnsNonNilWhenNothingMatches below
// from silently checking less than they claim to. It does not make those
// assertions fail; it makes THIS LINE fail to compile, which takes the
// package's test build with it, so the gap is reported before any assertion
// runs. (`go build` still succeeds — nothing outside a test compiles this
// file — but `mise run go:test` and `mise run go:lint` both catch it.)
//
// That test asserts field by field rather than with reflect.DeepEqual, for the
// reason its own comment gives at the loop below. What the per-field form gave
// up is the one property a whole-struct comparison had for free: DeepEqual
// compared a field added later whether or not anybody remembered to extend the
// test. A hand-rolled loop only checks the fields it names, so a fifth field
// would leave the loop green while nothing asserted anything about it — the
// gap bead tevel-b8wq4 was filed for.
//
// An unkeyed composite literal restores that coupling for the cost of one
// declaration: Go rejects one whose element count does not match the struct.
// ADDING OR REMOVING a field is what it reliably catches, and that is the case
// it was written for. It is not a general shape check: a rename slips through
// entirely, and whether a REORDERING trips it depends on whether the zero
// constants below still fit their new positions — every transposition of
// today's four fields happens to fail, but `0` fits any numeric field, so that
// stops being true as soon as one is added. Treat it as a prompt to revisit
// the loop, not a proof the loop is right.
//
// go vet is content with it: the composites check reports unkeyed literals
// only for types imported from another package, and Options is local here.
//
// WHEN THIS LINE STOPS COMPILING, two edits are owed, not one: extend the
// per-field assertions below to cover the new field, THEN extend this
// literal's zero values to match. Only the literal fails to compile; the loop
// goes on compiling while checking nothing about the new field, which is the
// whole reason this line exists.
//
// DO NOT KEY THIS LITERAL to make the error go away. Options{Cwd: "", ...}
// accepts any number of fields, so it compiles green against the very change
// it exists to catch, and nothing else in the tree would notice. Keying it is
// the first thing a reader who skipped this comment will reach for.
//
// DO NOT restore a bare reflect.DeepEqual over Options either. That is a
// separate rule and a separate mechanism — it would not retire this tripwire,
// but rule 2 of options_env_guard_test.go fails `go test ./...` module-wide if
// a whole Options reaches a PRINTING call, which is what the `%+v` in such an
// assertion's failure branch would do.
var _ = Options{"", nil, 0, false}
