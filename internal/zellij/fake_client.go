package zellij

import (
	"slices"
	"strconv"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

// The Fake's Client behaviour that changes session state: dumps, spawns,
// renames, writes and closes. See fake.go for the type and its family rule.

// tabKey renders the RenameErrors key for a tab id.
func tabKey(tabID int64) string { return strconv.FormatInt(tabID, 10) }

// DumpScreen is what "zellij action dump-screen -p" would print for this
// pane, as a four-branch ladder whose ORDER is part of the contract.
//
//  1. An id in DumpErrors returns an error, and is NOT recorded in Dumped.
//     This is the ONLY way to get an error out of this method, because real
//     zellij 0.44.3 fails a dump only by EXITING NON-ZERO, never merely
//     because the id names a pane it does not have. It is checked FIRST so a
//     test can script a failure for a pane that also exists.
//  2. Every other id is recorded in Dumped.
//  3. An id in Vanished, OR an id this fake has never heard of, returns a
//     SINGLE NEWLINE and does NOT error — that is what real zellij does with
//     a well-formed id whose pane is gone. A fake that raised there would be
//     KINDER THAN THE WRAPPER IT STANDS IN FOR, and the next change would
//     ship green against a failure mode production has no way to produce.
//  4. Otherwise the next entry of Screens[paneID], ROTATED (popped from the
//     front and pushed to the back) so a pane set up as busy stays busy for
//     as many ticks as the test runs. A pane with NOTHING SCRIPTED is FROZEN,
//     returning the same text every time — the boring case every test that
//     does not care about screens wants, and the one the stall check exists
//     for.
func (f *Fake) DumpScreen(paneID string) (string, error) {
	if _, bad := f.DumpErrors[paneID]; bad {
		return "", errs.Zellijf("could not dump %s", paneID)
	}
	f.Dumped = append(f.Dumped, paneID)
	if _, gone := f.Vanished[paneID]; gone || !f.hasPane(paneID) {
		return "\n", nil
	}
	queued := f.Screens[paneID]
	if len(queued) == 0 {
		return paneID + ": frozen", nil
	}
	current := queued[0]
	f.Screens[paneID] = append(queued[1:], current)
	return current, nil
}

// NewTab creates a tab at the end of the bar AND ADDS A "bash" PANE to it —
// the console pane the real slaves tab keeps for its whole life, because
// zellij deletes a tab when its last pane closes. Without it, a test that
// reaped the final worker would see the tab evaporate here just as it would
// in a real session, and every test that did not model it would be modelling
// a session zellij cannot produce.
//
// cwd is accepted and ignored: nothing in an in-memory session has a working
// directory. It is recorded for a SPAWN (see NewPane), where a caller does
// assert on it.
//
// name is stored as term.ScrubName(name), exactly as the real CLI now sends
// it on argv (criterion 6 — see zellij.go's "Tracker text is scrubbed here
// too" section): tab.Name and the console pane's TabName are what a later
// Snapshot reports, so the double must model what a live session would
// actually show, the same reasoning already applied to RenamePane/RenameTab.
func (f *Fake) NewTab(name, cwd string) (int64, error) {
	_ = cwd
	tabID := f.nextTabID
	f.nextTabID++
	scrubbed := term.ScrubName(name)
	f.PutTab(TabInfo{TabID: tabID, Name: scrubbed, Position: int64(len(f.Tabs))})
	f.AddPane(tabID, "bash")
	return tabID, nil
}

// NewPane spawns a pane, REMEMBERING WHETHER ITS LIFE IS TIED TO ITS PROCESS.
//
// closeOnExit is RECORDED rather than accepted-and-ignored, and the
// terminate path reads it back: a fake that swallowed the flag would let the
// caller stop passing it with the whole suite still green, which is exactly
// how the flag and the wrapper's linger came apart once already. Here the two
// halves have to agree or a reap stops working.
//
// AN UNKNOWN TAB ID RETURNS A PHANTOM ID AND CREATES NOTHING. That is the real
// client's documented contract, quoted from CLI.NewPane: "new-pane --tab-id
// with a nonexistent tab id exits 0 and prints a pane id that never existed.
// The id is evidence the command was well-formed, not that a pane appeared."
// So the id comes back, the Spawn IS recorded — the command was issued, and
// Spawns records requests, not session state — and the next Snapshot genuinely
// omits the pane.
//
// This is the case a reconciler must be written against: a tab closed between
// a stale Snapshot and a spawn decision is an ordinary race, and a test
// asserting "the id NewPane returned appears in the next Snapshot" has to be
// able to FAIL here, because against a live session it is false. A fake that
// inserted the pane anyway passed that assertion unconditionally.
//
// Erroring here would be defensible, but the real client is neither loud nor
// absent — it is quietly successful and empty-handed, and that shape is the
// one with a reconciler bug hiding in it.
//
// AddPane, which this used to delegate to unconditionally, keeps the looser
// behaviour: it is a SEEDING helper, a different call site with no real-client
// contract to match. See its own doc comment.
//
// name is stored as term.ScrubName(name), exactly as the real CLI sends it
// on argv (criterion 6 — see zellij.go's "Tracker text is scrubbed here too"
// section). pane.Title is OBSERVABLE SESSION STATE a later Snapshot reports,
// so a Fake that stored the raw name would let a test assert a title the
// real session can never show.
func (f *Fake) NewPane(tabID int64, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	scrubbed := term.ScrubName(name)
	var paneID string
	if _, ok := f.Tab(tabID); ok {
		paneID = f.AddPane(tabID, scrubbed)
	} else {
		// The id is still CONSUMED: zellij prints one, and handing the same
		// number to the next real spawn would let a phantom and a live pane
		// share an id.
		paneID = TerminalPanePrefix + strconv.FormatInt(f.nextPaneID, 10)
		f.nextPaneID++
	}
	if closeOnExit {
		f.CloseOnExit[paneID] = struct{}{}
	}
	spawnArgv := make([]string, len(argv))
	copy(spawnArgv, argv)
	f.Spawns = append(f.Spawns, Spawn{
		PaneID:      paneID,
		TabID:       tabID,
		Argv:        spawnArgv,
		Cwd:         cwd,
		CloseOnExit: closeOnExit,
	})
	return paneID, nil
}

// RenamePane replaces the stored pane's title.
//
// An UNKNOWN pane id is a SILENT NO-OP returning nil, which is what the real
// CLI does: it shells out and gets a cheerful exit 0 from zellij. It is the
// SAME ANSWER DumpScreen already gives the SAME RACE, and that consistency is
// the reason it is written this way.
//
// The race is ordinary: a tick reads a Snapshot and then renames the panes in
// it, and a pane can vanish between the two — precisely the case Vanished
// exists to make testable. Erroring here would force the reconciler to grow
// handling for a condition the real client CANNOT SIGNAL, or let a test prove
// "the tick survives renaming a vanished pane" against something only the
// double can do. DumpScreen's own comment argues that out at length: a fake
// that raised would be KINDER THAN THE WRAPPER IT STANDS IN FOR.
//
// The double CAN tell whether a rename landed, but the real client cannot, so
// the double stays silent too: that is the half that actually reaches a
// reconciler.
//
// A rename CAN still fail, and RenameErrors is the only way to make it —
// modelling the one failure real zellij has, a non-zero exit.
//
// name is stored as term.ScrubName(name), exactly as the real CLI sends it
// on argv (criterion 6 — see zellij.go's "Tracker text is scrubbed here too"
// section): pane.Title is what a later Snapshot reports, so the double must
// model what a live session would actually show.
func (f *Fake) RenamePane(paneID, name string) error {
	if _, bad := f.RenameErrors[paneID]; bad {
		return errs.Zellijf("could not rename %s", paneID)
	}
	pane, ok := f.Pane(paneID)
	if !ok {
		return nil
	}
	pane.Title = term.ScrubName(name)
	f.PutPane(pane)
	return nil
}

// RenameTab replaces the stored tab's name AND updates TabName on every pane
// in that tab, because that is what a real list-panes reports afterwards — a
// fake that renamed only the tab would let a caller read a stale tab name off
// a pane and never notice.
//
// An unknown tab id is a silent no-op, and RenameErrors (keyed by tabKey) is
// the only way to make this fail — both for the reasons on RenamePane. A tab
// evaporates when its last pane closes, so "renamed a tab that is gone" is
// the same mid-tick race one level up.
//
// name is stored as term.ScrubName(name), exactly as the real CLI sends it
// on argv (criterion 6 — see zellij.go's "Tracker text is scrubbed here too"
// section): tab.Name and every pane's TabName are what a later Snapshot
// reports, so the double must model what a live session would actually show.
func (f *Fake) RenameTab(tabID int64, name string) error {
	key := tabKey(tabID)
	if _, bad := f.RenameErrors[key]; bad {
		return errs.Zellijf("could not rename tab %d", tabID)
	}
	tab, ok := f.Tab(tabID)
	if !ok {
		return nil
	}
	scrubbed := term.ScrubName(name)
	tab.Name = scrubbed
	f.PutTab(tab)
	for _, pane := range slices.Clone(f.Panes) {
		if pane.TabID == tabID {
			pane.TabName = scrubbed
			f.PutPane(pane)
		}
	}
	return nil
}

// FocusPane records the focus move.
func (f *Fake) FocusPane(paneID string) error {
	f.FocusCalls = append(f.FocusCalls, paneID)
	return nil
}

// WriteChars records (pane id, text) AS GIVEN — WHEN the real CLI would make
// a call at all. Two separate divergences from the real client live here on
// purpose, and they are not the same kind of divergence:
//
//   - WIRE-FORM (deliberate, kept): the real CLI collapses the text onto one
//     line and then scrubs it with term.ScrubName before it reaches argv
//     (see writeLine). This records the MESSAGE, not the wire form —
//     collapse and scrub together ARE the wire form, and a test that needs
//     to see them asserts against the CLI's recorded argv instead (see
//     zellij_test.go's briefing suite). The distinction that justifies not
//     adding a second recording field: a written line is CONSUMED by the
//     process in the pane and is never read back, so — unlike a pane title
//     or tab name, which becomes session state a later Snapshot reports —
//     there is nothing here for the double to model. Only a call to record.
//   - CALL/NO-CALL (not deliberate — matched to the real client here): the
//     real CLI now makes ZERO subprocess calls, and returns nil, for any
//     text that collapses-then-scrubs to nothing but whitespace — not only
//     whitespace-only input, but also content that SCRUBS away to nothing
//     (a lone escape, for instance). A Fake that recorded every call
//     regardless would be a false-green channel: a test asserting "a
//     content-free brief writes nothing" would be inexpressible against this
//     double and would stay green even if the real path regressed. So this
//     method asks writeLine — the very function CLI.WriteChars asks, not a
//     copy of it — and records nothing when it comes up empty, exactly
//     mirroring the real no-call outcome. Sharing the function rather than
//     the logic is what stops the two answers drifting apart unnoticed.
func (f *Fake) WriteChars(paneID, text string) error {
	if writeLine(text) == "" {
		return nil
	}
	f.Written = append(f.Written, [2]string{paneID, text})
	return nil
}

// ClosePane focuses the victim, DELETES THE PANE, records the close, and
// focuses back when asked.
//
// Deleting is the point. The real close-pane is a silent no-op with zero
// clients attached, so the only honest assertion a caller can make is that
// the pane is GONE FROM THE NEXT SNAPSHOT — and that is exactly the assertion
// this makes available. A fake that only appended to Closed would let a test
// pass on a reap that a live session never performed.
//
// A restore target EQUAL TO THE VICTIM is SKIPPED, matching the real client
// (`restoreFocusTo != "" && restoreFocusTo != paneID`, pinned there by
// TestARestoreTargetEqualToTheVictimIsNotFocusedBack).
//
// Focus sequence is something a caller does assert on — FocusCalls exists for
// it — so the two must agree or such a test says the opposite of what a live
// session would. And "focus back to the pane you just closed" is not a
// sequence to preserve faithfully; it is a no-op zellij would be asked to
// perform on something that is gone. The fake-side test of the same name
// (Fake-prefixed) pins it here, so this answer is a test rather than only a
// paragraph.
func (f *Fake) ClosePane(paneID, restoreFocusTo string) error {
	_ = f.FocusPane(paneID)
	f.RemovePane(paneID)
	f.Closed = append(f.Closed, paneID)
	if restoreFocusTo != "" && restoreFocusTo != paneID {
		_ = f.FocusPane(restoreFocusTo)
	}
	return nil
}
