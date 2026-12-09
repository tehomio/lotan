package multiplexer

import (
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

// Spawn is one NewPane call as the Fake remembers it.
type Spawn struct {
	PaneID      string
	TabID       TabID
	Argv        []string
	Cwd         string
	CloseOnExit bool
}

// Fake is an in-memory multiplexer session with groups, tabs and panes.
//
// IT MODELS BEHAVIOUR, NOT CALLS. A test asserts "the pane is gone from the
// next Snapshot", not "ClosePane was called". The call-recording fields
// (Spawns, Written, FocusCalls, Closed, Dumped) exist for the few assertions
// that are genuinely about the request, not as the default way to check
// anything. It follows internal/zellij.Fake, made neutral: Shape picks the
// zellij world (ungrouped, unbounded) or the herdr one (grouped, tabs close
// with their last pane).
//
// IT LIVES IN A NON-TEST FILE ON PURPOSE. Go cannot import a _test.go file
// across packages, and the adapters' and scheduler's tests drive it.
//
// IT IS ONE FAKE IN TWO FILES. This file holds the type, its constructor and
// the Client behaviour; fake_store.go holds the FAKE-ONLY store helpers
// (lookups, Put/Remove, seeding, SignalExit). Both are its fake family.
//
// NO NON-TEST FILE OUTSIDE THAT FAMILY NAMES A PACKAGE-LEVEL SYMBOL IT
// DECLARES, exported or unexported — enforced by
// internal/beads/fake_containment_test.go, which scans every fake.go and
// fake_*.go family. Every unexported package-level name here is prefixed
// "fake" so it cannot collide with one in multiplexer.go or detect.go. The
// one exemption is the blank compile-time assertion of *Fake in multiplexer.go.
type Fake struct {
	// Shape is what Layout answers; settable. NewFake leaves the zellij shape.
	// (It is not called Layout because Client already has a Layout method.)
	Shape Layout
	// Groups, Tabs and Panes are in INSERTION ORDER; use the Put/Remove
	// helpers rather than editing them by hand. A pane's TabName, Group and
	// HomeName are DERIVED at Snapshot time.
	Groups []GroupInfo
	Tabs   []TabInfo
	Panes  []PaneInfo
	// Spawns records every NewPane, in order.
	Spawns []Spawn
	// CloseOnExit holds panes spawned with closeOnExit; SignalExit removes
	// them. Keyed lookup only; never ranged.
	CloseOnExit map[string]struct{}
	// Written is (pane id, text) for every line typed, AS GIVEN.
	Written [][2]string
	// FocusCalls is every pane id FocusPane was called for.
	FocusCalls []string
	// Closed is every pane id ClosePane was called for.
	Closed []string
	// Screens maps a pane id to the frames DumpScreen cycles through.
	Screens map[string][]string
	// Dumped is every pane id DumpScreen actually ran for.
	Dumped []string
	// DumpErrors holds the pane ids for which DumpScreen fails.
	DumpErrors map[string]struct{}
	// WriteErrors maps a pane id to the error WriteChars returns for it. Keyed lookup only; never ranged.
	WriteErrors map[string]error
	// Vanished holds listed pane ids that nevertheless dump blank.
	Vanished map[string]struct{}
	// HomePane is what HomePaneID answers.
	HomePane string
	// Instance is what ServerInstance answers; change it to model a server restart.
	Instance string
	// InstanceErr, when non-nil, makes ServerInstance return ("", InstanceErr).
	InstanceErr error
	// InstanceCalls counts ServerInstance calls.
	InstanceCalls int
	// InstanceReuse is the reuse argument of every ServerInstance call, in call order.
	InstanceReuse []bool
	// PaneEnvKey is the variable PaneIDFromEnv reads, verbatim; "" (the
	// zero value) names no variable, so PaneIDFromEnv answers "".
	PaneEnvKey string

	fresh                        map[TabID]string // tab -> its unclaimed fresh root pane id
	nextGroup, nextTab, nextPane int64
}

// fakeWriteLine is a copy of writeLine in internal/zellij/zellij.go: collapse
// whitespace, scrub, collapse again.
func fakeWriteLine(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	scrubbed := term.ScrubName(collapsed)
	return strings.Join(strings.Fields(scrubbed), " ")
}

func fakeTabID(group GroupID, n int64) TabID {
	if group == "" {
		return TabID("t" + strconv.FormatInt(n, 10))
	}
	return TabID(string(group) + ":t" + strconv.FormatInt(n, 10))
}

func fakePaneID(group GroupID, n int64) string {
	if group == "" {
		return "p" + strconv.FormatInt(n, 10)
	}
	return string(group) + ":p" + strconv.FormatInt(n, 10)
}

// NewFake builds the seeded session: group g1, its tab g1:t1 (active) and
// pane g1:p1, which is the home pane. Fresh ids count up from 2 (global
// counters, never reused). Shape is the zero (zellij) Layout.
func NewFake() *Fake {
	f := &Fake{
		CloseOnExit: map[string]struct{}{},
		Screens:     map[string][]string{},
		DumpErrors:  map[string]struct{}{},
		WriteErrors: map[string]error{},
		Vanished:    map[string]struct{}{},
		fresh:       map[TabID]string{},
		HomePane:    "g1:p1",
		Instance:    FakeServerInstance,
		nextGroup:   2,
		nextTab:     2,
		nextPane:    2,
	}
	f.PutGroup(GroupInfo{Group: "g1", Name: "", Position: 1})
	f.PutTab(TabInfo{TabID: "g1:t1", Name: "", Position: 1, Active: true, Group: "g1"})
	f.PutPane(PaneInfo{PaneID: "g1:p1", Title: "", TabID: "g1:t1", IsWorkerCandidate: true})
	return f
}

// Inside is always true: this fake IS the session.
func (f *Fake) Inside() bool { return true }

// RequireInside never refuses.
func (f *Fake) RequireInside() error { return nil }

// ServerInstance answers Instance, or InstanceErr when that is set, whatever reuse is.
func (f *Fake) ServerInstance(reuse bool) (string, error) {
	f.InstanceCalls++
	f.InstanceReuse = append(f.InstanceReuse, reuse)
	if f.InstanceErr != nil {
		return "", f.InstanceErr
	}
	return f.Instance, nil
}

// HomePaneID answers HomePane.
func (f *Fake) HomePaneID() (string, error) { return f.HomePane, nil }

// PaneIDFromEnv answers env[PaneEnvKey], or "" when PaneEnvKey is unset.
func (f *Fake) PaneIDFromEnv(env map[string]string) string {
	if f.PaneEnvKey == "" {
		return ""
	}
	return env[f.PaneEnvKey]
}

// Layout answers Shape.
func (f *Fake) Layout() Layout { return f.Shape }

// Snapshot returns non-nil copies, with each pane's TabName, Group and
// HomeName derived from its tab (and, when Grouped, its group). When Grouped,
// a tab's unclaimed fresh root pane that is still untitled is reported with
// IsWorkerCandidate=false, mirroring herdr.CLI.Snapshot; only the returned
// copy changes, the stored pane stays a candidate. An ungrouped (zellij)
// shape reports it as a candidate, as the zellij console pane is.
func (f *Fake) Snapshot() (Snapshot, error) {
	panes := make([]PaneInfo, 0, len(f.Panes))
	for _, p := range f.Panes {
		if tab, ok := f.Tab(p.TabID); ok {
			p.TabName = tab.Name
			p.Group = tab.Group
			p.HomeName = f.homeNameOf(tab)
		}
		if f.Shape.Grouped && f.fresh[p.TabID] == p.PaneID && p.Title == "" {
			p.IsWorkerCandidate = false
		}
		panes = append(panes, p)
	}
	return Snapshot{
		Panes:  panes,
		Tabs:   append([]TabInfo{}, f.Tabs...),
		Groups: append([]GroupInfo{}, f.Groups...),
	}, nil
}

// homeNameOf is the group's name when the layout is Grouped and the tab's
// group exists, otherwise the tab's own name.
func (f *Fake) homeNameOf(tab TabInfo) string {
	if !f.Shape.Grouped {
		return tab.Name
	}
	if g, ok := f.Group(tab.Group); ok {
		return g.Name
	}
	return tab.Name
}

// DumpScreen is a ladder whose ORDER is part of the contract:
//
//  1. An id in DumpErrors errors and is NOT recorded in Dumped.
//  2. Every other id is recorded in Dumped.
//  3. An id in Vanished, or one never heard of, is ("", nil): the neutral
//     contract says a gone pane is "" on BOTH backends.
//  4. Otherwise the next Screens entry, rotated; nothing scripted is FROZEN
//     (id + ": frozen").
func (f *Fake) DumpScreen(paneID string) (string, error) {
	if _, bad := f.DumpErrors[paneID]; bad {
		return "", errs.Herdrf("could not dump %s", paneID)
	}
	f.Dumped = append(f.Dumped, paneID)
	_, gone := f.Vanished[paneID]
	if _, listed := f.Pane(paneID); gone || !listed {
		return "", nil
	}
	queued := f.Screens[paneID]
	if len(queued) == 0 {
		return paneID + ": frozen", nil
	}
	current := queued[0]
	f.Screens[paneID] = append(queued[1:], current)
	return current, nil
}

// NewGroup creates a group (under any Shape) at the end, plus its fresh root
// tab, exactly as NewTab(id, "", cwd) would.
func (f *Fake) NewGroup(name, cwd string) (GroupID, error) {
	id := GroupID("g" + strconv.FormatInt(f.nextGroup, 10))
	f.nextGroup++
	pos := int64(1)
	for _, g := range f.Groups {
		pos = max(pos, g.Position+1)
	}
	f.PutGroup(GroupInfo{Group: id, Name: term.ScrubName(name), Position: pos})
	if _, err := f.newTab(id, "", cwd, true); err != nil {
		return "", err
	}
	return id, nil
}

// NewTab creates a tab with a fresh root pane; cwd is ignored. Ungrouped
// shapes ignore group; a grouped one refuses an unknown group. While the root
// is untitled a grouped Snapshot reports it as a non-candidate; renaming it
// to a non-empty title makes it a candidate again (the fresh record stays,
// as herdr's in-memory one does).
func (f *Fake) NewTab(group GroupID, name, cwd string) (TabID, error) {
	return f.newTab(group, name, cwd, f.Shape.Grouped)
}

// newTab is NewTab with the group-checking decided by the caller, so NewGroup
// can build its root tab under any Shape.
func (f *Fake) newTab(group GroupID, name, cwd string, grouped bool) (TabID, error) {
	_ = cwd
	if !grouped {
		group = ""
	} else if _, ok := f.Group(group); !ok {
		return "", errs.Herdrf("workspace %q not found", string(group))
	}
	id := fakeTabID(group, f.nextTab)
	f.nextTab++
	pos := int64(1)
	for _, t := range f.Tabs {
		if t.Group == group {
			pos = max(pos, t.Position+1)
		}
	}
	f.PutTab(TabInfo{TabID: id, Name: term.ScrubName(name), Position: pos, Group: group})
	pid := fakePaneID(group, f.nextPane)
	f.nextPane++
	f.PutPane(PaneInfo{PaneID: pid, TabID: id, IsWorkerCandidate: true})
	f.fresh[id] = pid
	return id, nil
}

// NewPane spawns a pane. The first NewPane into a tab CLAIMS its fresh root
// pane (retitling it, which makes it a candidate in a grouped Snapshot);
// later ones add panes. An unknown tab is an error when
// Grouped (no spawn recorded); otherwise it returns a PHANTOM id — consumed
// from the counter, inserted nowhere, the Spawn still recorded — as the
// zellij client does.
func (f *Fake) NewPane(tabID TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	title := term.ScrubName(name)
	var pid string
	if tab, ok := f.Tab(tabID); ok {
		if root, claim := f.fresh[tabID]; claim {
			delete(f.fresh, tabID)
			pid = root
			pane, _ := f.Pane(pid)
			pane.Title = title
			f.PutPane(pane)
		} else {
			pid = fakePaneID(tab.Group, f.nextPane)
			f.nextPane++
			f.PutPane(PaneInfo{PaneID: pid, Title: title, TabID: tabID, IsWorkerCandidate: true})
		}
	} else if f.Shape.Grouped {
		return "", errs.Herdrf("tab %q not found", string(tabID))
	} else {
		pid = fakePaneID("", f.nextPane)
		f.nextPane++
	}
	if closeOnExit {
		f.CloseOnExit[pid] = struct{}{}
	}
	f.Spawns = append(f.Spawns, Spawn{
		PaneID:      pid,
		TabID:       tabID,
		Argv:        slices.Clone(argv),
		Cwd:         cwd,
		CloseOnExit: closeOnExit,
	})
	return pid, nil
}

// RenamePane retitles a pane; an unknown id is a silent no-op.
func (f *Fake) RenamePane(paneID, name string) error {
	pane, ok := f.Pane(paneID)
	if !ok {
		return nil
	}
	pane.Title = term.ScrubName(name)
	f.PutPane(pane)
	return nil
}

// RenameTab renames a tab; an unknown id is a silent no-op.
func (f *Fake) RenameTab(tabID TabID, name string) error {
	tab, ok := f.Tab(tabID)
	if !ok {
		return nil
	}
	tab.Name = term.ScrubName(name)
	f.PutTab(tab)
	return nil
}

// RenameHome renames the group of the pane's tab when Grouped, else the
// tab. An unknown pane is REFUSED, as both real backends refuse it, with
// the real backend's own error: errs.Herdrf when Grouped (the herdr
// client's message), errs.Zellijf otherwise (the zellij adapter's). A
// known pane whose tab or group is missing is a silent no-op.
func (f *Fake) RenameHome(paneID, name string) error {
	pane, ok := f.Pane(paneID)
	if !ok {
		if f.Shape.Grouped {
			return errs.Herdrf(HerdrUnknownHomePane, paneID)
		}
		return errs.Zellijf(ZellijUnknownHomePane, paneID)
	}
	tab, ok := f.Tab(pane.TabID)
	if !ok {
		return nil
	}
	if f.Shape.Grouped {
		if g, ok := f.Group(tab.Group); ok {
			g.Name = term.ScrubName(name)
			f.PutGroup(g)
		}
		return nil
	}
	return f.RenameTab(tab.TabID, name)
}

// FocusPane records the focus move.
func (f *Fake) FocusPane(paneID string) error {
	f.FocusCalls = append(f.FocusCalls, paneID)
	return nil
}

// WriteChars records (pane id, text) AS GIVEN, but only when the real client
// would make a call at all: text that collapses and scrubs to nothing is
// dropped, exactly as in the real writeLine. A pane id in WriteErrors fails
// with that error and nothing is recorded.
func (f *Fake) WriteChars(paneID, text string) error {
	if err := f.WriteErrors[paneID]; err != nil {
		return err
	}
	if fakeWriteLine(text) == "" {
		return nil
	}
	f.Written = append(f.Written, [2]string{paneID, text})
	return nil
}

// ClosePane deletes the pane and records the close. It NEVER focuses:
// herdr closes by id, so restoreFocusTo is ignored.
func (f *Fake) ClosePane(paneID, restoreFocusTo string) error {
	_ = restoreFocusTo
	f.Closed = append(f.Closed, paneID)
	f.RemovePane(paneID)
	return nil
}

// FakeServerInstance is what NewFake's ServerInstance answers until a test changes Instance.
const FakeServerInstance = "fake-instance-1"
