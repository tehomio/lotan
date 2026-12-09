package main

import (
	"bytes"
	"errors"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/term"
)

// focusHostile carries an OSC title-set, a BEL, an 8-bit CSI (U+009B) and a
// DEL: each is something a terminal would act on. focusHostileScrubbed is
// what term.ScrubTerminalText leaves of it.
const (
	focusHostile         = "\x1b]0;pwn\x07\u009b2J\x7f"
	focusHostileScrubbed = "]0;pwn2J"
)

// expectScrubbed fails when s still carries a character the terminal scrub
// removes.
func expectScrubbed(t *testing.T, stream, s string) {
	t.Helper()
	if term.ScrubTerminalText(s) != s {
		t.Fatalf("%s carries terminal control characters: %q", stream, s)
	}
}

// Every focus line that interpolates a tracker-supplied id or error, a
// journal value, or an operand goes through the repo's terminal scrub, as the
// board and status renderings do.
func TestFocusStderrScrubsTrackerSuppliedText(t *testing.T) {
	t.Run("a Show failure on the operand", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		w.showErrors["NEW"+focusHostile] = errors.New("boom" + focusHostile)
		expectDrainRefusalText(t, opts, "NEW"+focusHostileScrubbed+": boom"+focusHostileScrubbed+"\n", "add", "NEW"+focusHostile)
	})
	t.Run("a Show failure on a tracker-supplied ancestor id", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		parent := "P" + focusHostile
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"), beads.WithField("parent", parent))
		w.showErrors[parent] = errors.New("boom" + focusHostile)
		expectDrainRefusalText(t, opts, "P"+focusHostileScrubbed+": boom"+focusHostileScrubbed+"\n", "add", "NEW")
	})
	t.Run("a listing failure past the walk's bound", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "a", 40)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"), beads.WithField("parent", "a1"))
		mustDrain(t, opts, "add", "B")
		w.unfinishedErr = errors.New("boom" + focusHostile)
		expectDrainRefusalText(t, opts, "NEW: boom"+focusHostileScrubbed+"\n", "add", "NEW")
	})
	t.Run("a listing failure during --allow", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		mustDrain(t, opts, "add", "A")
		w.unfinishedErr = errors.New("boom" + focusHostile)
		expectDrainRefusalText(t, opts, "A: boom"+focusHostileScrubbed+"\n", "allow", "inA")
	})
	t.Run("an --allow operand outside every drain", func(t *testing.T) {
		opts := admissionOptions(t)
		focusDrainFake(t)
		mustDrain(t, opts, "add", "A")
		expectDrainRefusalText(t, opts, "stray"+focusHostileScrubbed+" is not inside any active drain (A)\n", "allow", "stray"+focusHostile)
	})
	t.Run("a tracker-supplied issue type", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		fake.Records["T"] = beads.Bead("T", "Task T", beads.WithField("issue_type", "task"+focusHostile))
		// drain add sends a non-epic down the one-bead path, so the epic
		// path's type refusal is driven through focusContext.set.
		var stdout, stderr bytes.Buffer
		ctx, code, ok := drainContext(opts, &stdout, &stderr)
		if !ok {
			t.Fatalf("drainContext = %d: %q", code, stderr.String())
		}
		if code := ctx.set("T", "", nil); code != exitError || stdout.Len() != 0 {
			t.Fatalf("set T = %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		expectScrubbed(t, "stderr", stderr.String())
	})
}

func TestFocusStdoutScrubsTrackerAndJournalText(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	fake.Records["A"] = beads.Bead("A", "Epic A"+focusHostile, beads.WithField("issue_type", "epic"))
	out := mustDrain(t, opts, "add", "--note", "why"+focusHostile, "A")
	expectScrubbed(t, "drain add stdout", out)
	expectScrubbed(t, "drain list stdout", mustDrain(t, opts, "list"))
	expectScrubbed(t, "drain allow stdout", mustDrain(t, opts, "allow", "inA"))
}
