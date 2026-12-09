package zellij

// Spawn is one NewPane call as the Fake remembers it.
type Spawn struct {
	PaneID      string
	TabID       int64
	Argv        []string
	Cwd         string
	CloseOnExit bool
}

// Fake is an in-memory zellij session with tabs, panes and focus.
//
// IT MODELS BEHAVIOUR, NOT CALLS. A test asserts "the pane is gone from the
// next Snapshot", not "ClosePane was called" — which is the same property the
// close-pane zero-exit caveat forces on the real client, so a test written
// against this double is a test that would still mean something against a
// live session. The call-recording fields below (Spawns, Written, FocusCalls,
// Closed, Dumped) exist for the handful of assertions that genuinely are
// about the request — what argv a worker was spawned with, what text it was
// briefed with — not as the default way to check anything.
//
// IT LIVES IN A NON-TEST FILE ON PURPOSE. Go cannot import a _test.go file
// across packages, and other packages' tests drive this fake.
//
// IT IS ONE FAKE IN THREE FILES. This file holds the type and its
// constructor plus the read-only Client answers; fake_client.go holds the
// Client behaviour that changes session state (dumps, spawns, renames,
// writes, closes); fake_store.go holds the FAKE-ONLY store helpers
// (lookups, Put/Remove, seeding). All three are its fake family.
//
// NO NON-TEST FILE OUTSIDE THAT FAMILY NAMES AN EXPORTED PACKAGE-LEVEL
// SYMBOL IT DECLARES — enforced by
// internal/beads/fake_containment_test.go, which scans every fake.go and
// fake_*.go family in the module. The family's UNEXPORTED package-level
// names are guarded too, but only within package zellij: tabKey stays
// green because nothing outside the family names it, not because it sits
// outside the guard's scope. Methods are outside every symbol set. Family
// files may name ALL the family's symbols freely, either half, for a
// different reason: the guard never scans a family against its own
// entry. The one exemption inside the scope is the blank compile-time
// assertion of *Fake in zellij.go's grouped var block, which asserts a
// type and constructs nothing.
type Fake struct {
	// Tabs holds the session's tabs in INSERTION ORDER; a tab's identity is
	// its TabID. Snapshot reports them positionally, so the order is
	// observable: a rename replaces in place, and removing a tab then
	// re-adding it appends. Use Tab/PutTab/RemoveTab rather than editing
	// the slice by hand.
	Tabs []TabInfo
	// Panes holds the session's panes in INSERTION ORDER; a pane's identity
	// is its PaneID. The same rules as Tabs apply: a rename replaces in
	// place, and removing then re-adding appends. Use Pane/PutPane/
	// RemovePane rather than editing the slice by hand.
	Panes []PaneInfo
	// Spawns records every NewPane, in order.
	Spawns []Spawn
	// CloseOnExit holds the panes spawned with closeOnExit, whose life
	// zellij ties to the process they run. Signalling that process removes
	// them. A pane NOT in here outlives its command, which is what every
	// pane did before the flag and what an adopted one still does.
	//
	// Keyed lookup only; never ranged — a plain Go map on purpose.
	CloseOnExit map[string]struct{}
	// Written is (pane id, text) for every line typed into a pane, in
	// order. The text is stored AS GIVEN, not collapsed: the real CLI
	// collapses it, and this records what the CALLER asked for.
	Written [][2]string
	// FocusCalls is every pane id focus was moved to, in order.
	FocusCalls []string
	// Closed is every pane id ClosePane was called for, in order.
	Closed []string
	// Screens maps a pane id to the frames DumpScreen returns for it, in
	// order, then cycling. A pane with nothing scripted is FROZEN.
	//
	// Keyed lookup only; never ranged — a plain Go map on purpose.
	Screens map[string][]string
	// Dumped is every pane id DumpScreen was actually called for.
	Dumped []string
	// DumpErrors holds the pane ids for which DumpScreen returns an error
	// instead of text. This is the ONLY way to get an error out of it: real
	// zellij 0.44.3 fails a dump only by exiting non-zero, never merely
	// because the id names a pane it does not have.
	//
	// Keyed lookup only; never ranged — a plain Go map on purpose.
	DumpErrors map[string]struct{}
	// RenameErrors holds the ids for which RenamePane and RenameTab return an
	// error instead of renaming. It is the ONLY way to get an error out of
	// either, for exactly the reason DumpErrors is the only way to get one out
	// of a dump: real zellij fails a rename only by EXITING NON-ZERO, never
	// merely because the id names something it does not have — an unknown id
	// gets a cheerful exit 0 (see RenamePane).
	//
	// ONE SET FOR BOTH because a pane id and a tab key cannot collide: pane
	// ids carry TerminalPanePrefix or PluginPanePrefix, tab keys are bare
	// decimal. A tab is named here by its tabKey, i.e. strconv of its id.
	//
	// Keyed lookup only; never ranged — a plain Go map on purpose.
	RenameErrors map[string]struct{}
	// Vanished holds the pane ids that dump the blank screen of a pane that
	// is gone even though they are STILL LISTED in Panes. An id that is not
	// in Panes already dumps blank without being named here; this set is for
	// the narrower case where zellij's listing and its dump disagree, which
	// is what a pane vanishing mid-tick looks like.
	//
	// Keyed lookup only; never ranged — a plain Go map on purpose.
	Vanished map[string]struct{}
	// HomePane is what HomePaneID answers. Settable so a two-scheduler test
	// can tick as either fleet: the two never tick concurrently, so one
	// client honestly models one session viewed from two different home
	// panes.
	HomePane string
	// SessionName is what Session answers. NewFake leaves it "", so an adapter over a fresh Fake ties no
	// pane from any environment until a test names the session.
	SessionName string

	nextPaneID int64
	nextTabID  int64
}

// NewFake builds the seeded session: tab 0 "Rust" at
// position 0, tab 2 "Agentic" at position 1 and ACTIVE, and one pane
// terminal_7 titled "scheduler" in tab 2. Fresh pane ids count up from 10 and
// fresh tab ids from 5, so a test can tell a seeded id from a spawned one at
// a glance.
//
// The seeded pane's id is built from TerminalPanePrefix, not the literal
// "terminal_7", at every one of its spellings below (HomePane, PaneID) — see TerminalPanePrefix's own doc comment for why a
// mismatched spelling is a pane the scheduler can never find.
func NewFake() *Fake {
	seededPane := TerminalPanePrefix + "7"
	f := &Fake{
		CloseOnExit:  map[string]struct{}{},
		Screens:      map[string][]string{},
		DumpErrors:   map[string]struct{}{},
		RenameErrors: map[string]struct{}{},
		Vanished:     map[string]struct{}{},
		HomePane:     seededPane,
		nextPaneID:   10,
		nextTabID:    5,
	}
	f.PutTab(TabInfo{TabID: 0, Name: "Rust", Position: 0})
	f.PutTab(TabInfo{TabID: 2, Name: "Agentic", Position: 1, Active: true})
	f.PutPane(PaneInfo{
		PaneID:  seededPane,
		Title:   "scheduler",
		TabID:   2,
		TabName: "Agentic",
		// SET EXPLICITLY: Go's zero value for IsSelectable is false. A
		// pane left at the zero value is not a worker candidate, which
		// would make this seeded session's only real pane invisible.
		IsSelectable: true,
	})
	return f
}

// InsideZellij is always true: this fake IS the session.
func (f *Fake) InsideZellij() bool { return true }

// RequireInside never refuses.
func (f *Fake) RequireInside() error { return nil }

// Session answers SessionName.
func (f *Fake) Session() string { return f.SessionName }

// HomePaneID answers HomePane.
func (f *Fake) HomePaneID() (string, error) { return f.HomePane, nil }

// Snapshot returns the panes and tabs in INSERTION ORDER, as non-nil copies:
// a caller that edits the returned slices does not change the Fake.
func (f *Fake) Snapshot() (Snapshot, error) {
	return Snapshot{Panes: append([]PaneInfo{}, f.Panes...), Tabs: append([]TabInfo{}, f.Tabs...)}, nil
}
