package zellij

import (
	"slices"
	"strconv"
)

// The Fake's FAKE-ONLY store: lookups, Put/Remove, seeding helpers. See
// fake.go for the type and its family rule.

// Pane looks a pane up by id.
func (f *Fake) Pane(paneID string) (PaneInfo, bool) {
	for _, pane := range f.Panes {
		if pane.PaneID == paneID {
			return pane, true
		}
	}
	return PaneInfo{}, false
}

// PutPane replaces the pane with the same PaneID in place, or appends it when
// there is none. FAKE-ONLY, for tests that seed or edit a session.
func (f *Fake) PutPane(pane PaneInfo) {
	for i := range f.Panes {
		if f.Panes[i].PaneID == pane.PaneID {
			f.Panes[i] = pane
			return
		}
	}
	f.Panes = append(f.Panes, pane)
}

// RemovePane deletes the pane with this id; a no-op when there is none.
func (f *Fake) RemovePane(paneID string) {
	f.Panes = slices.DeleteFunc(f.Panes, func(p PaneInfo) bool { return p.PaneID == paneID })
}

// Tab looks a tab up by id.
func (f *Fake) Tab(tabID int64) (TabInfo, bool) {
	for _, tab := range f.Tabs {
		if tab.TabID == tabID {
			return tab, true
		}
	}
	return TabInfo{}, false
}

// PutTab replaces the tab with the same TabID in place, or appends it when
// there is none. FAKE-ONLY, for tests that seed or edit a session.
func (f *Fake) PutTab(tab TabInfo) {
	for i := range f.Tabs {
		if f.Tabs[i].TabID == tab.TabID {
			f.Tabs[i] = tab
			return
		}
	}
	f.Tabs = append(f.Tabs, tab)
}

// RemoveTab deletes the tab with this id; a no-op when there is none. It does
// not touch the tab's panes (CloseTab does).
func (f *Fake) RemoveTab(tabID int64) {
	f.Tabs = slices.DeleteFunc(f.Tabs, func(t TabInfo) bool { return t.TabID == tabID })
}

// CloseTab deletes a tab and every pane in it — what zellij does, and what
// lets a test model the tab evaporating when its last pane goes.
//
// FAKE-ONLY: the real CLI has no such method, because the scheduler never
// closes a tab. It exists so a test can set up a session that lost one.
func (f *Fake) CloseTab(tabID int64) {
	f.RemoveTab(tabID)
	for _, pane := range slices.Clone(f.Panes) {
		if pane.TabID == tabID {
			f.RemovePane(pane.PaneID)
		}
	}
}

// AddPane inserts a pane into a tab and returns its fresh id. FAKE-ONLY: it
// is how a test seeds a session that already has workers in it.
//
// An UNKNOWN tab id yields a pane with an empty TabName rather than an error,
// because the return type is the pane id and every caller in this package
// passes a tab it just created or read.
//
// THIS DIVERGES FROM THE REAL CLIENT, AND THE CALL SITE IS WHY. The real
// client has no AddPane at all, and the nearest thing
// it has — new-pane with a nonexistent tab id — creates NOTHING and returns a
// phantom id. Neither answer is right for a seeding helper: a test writing
// `f.AddPane(2, "worker")` is DECLARING a session, not exercising zellij, and
// the only useful reading of a bad tab there is a typo in the fixture, which
// the empty TabName shows up as immediately.
//
// The distinction is per-call-site, not per-behaviour: NewPane no longer
// routes an unknown tab through here precisely because IT does stand in for
// the real command and must match its contract. See NewPane.
func (f *Fake) AddPane(tabID int64, title string) string {
	paneID := TerminalPanePrefix + strconv.FormatInt(f.nextPaneID, 10)
	f.nextPaneID++
	tab, _ := f.Tab(tabID)
	f.PutPane(PaneInfo{
		PaneID:  paneID,
		Title:   title,
		TabID:   tabID,
		TabName: tab.Name,
		// See NewFake for why this is set explicitly rather than left at
		// the zero value.
		IsSelectable: true,
	})
	return paneID
}

// TabNamed returns the first tab with this name, in insertion order.
// FAKE-ONLY: the scheduler finds its tab by name through a Snapshot.
func (f *Fake) TabNamed(name string) (TabInfo, bool) {
	for _, tab := range f.Tabs {
		if tab.Name == name {
			return tab, true
		}
	}
	return TabInfo{}, false
}

// hasPane reports whether a pane with this id is listed.
func (f *Fake) hasPane(paneID string) bool {
	_, ok := f.Pane(paneID)
	return ok
}
