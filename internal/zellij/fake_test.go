package zellij

import "testing"

func snapshotOf(t *testing.T, f *Fake) Snapshot {
	t.Helper()
	snapshot, err := f.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return snapshot
}

// -- argv scrubbing (M3, tevel-m9zu6.27) -------------------------------------

// TestFakeScrubsESCFromNamesTheSameWayTheCLIDoes is acceptance_tests row 7
// (criterion 6): whichever side scrubs, the Fake must record what a caller
// would really observe. NewPane, RenamePane and RenameTab each get the same
// ESC-bearing name, and the next Snapshot must show the scrubbed "ab" that
// the real CLI puts on its argv. A Fake that stored the raw name would let a
// test assert a title the real session can never show.
func TestFakeScrubsESCFromNamesTheSameWayTheCLIDoes(t *testing.T) {
	const withESC = "a\x1bb"
	const want = "ab"

	f := NewFake()
	paneID, err := f.NewPane(2, withESC, []string{"true"}, "", false)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	pane, ok := snapshotOf(t, f).Pane(paneID)
	if !ok || pane.Title != want {
		t.Fatalf("pane after NewPane = %+v, want Title %q", pane, want)
	}

	if err := f.RenamePane(paneID, withESC); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}
	pane, _ = snapshotOf(t, f).Pane(paneID)
	if pane.Title != want {
		t.Fatalf("pane after RenamePane = %+v, want Title %q", pane, want)
	}

	tabID, err := f.NewTab("tab", "")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if err := f.RenameTab(tabID, withESC); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}
	snapshot := snapshotOf(t, f)
	tab, ok := snapshot.Tab(&tabID)
	if !ok || tab.Name != want {
		t.Fatalf("tab after RenameTab = %+v, want Name %q", tab, want)
	}
	// RenameTab also updates every pane's TabName, exactly as a real
	// list-panes would report — see TestFakeRenameTabUpdatesEveryPanesTabName.
	for _, p := range snapshot.PanesInTab(tabID) {
		if p.TabName != want {
			t.Fatalf("pane %s TabName = %q, want %q", p.PaneID, p.TabName, want)
		}
	}
}
