package multiplexer

import "slices"

// Pane looks a stored pane up by id. FAKE-ONLY.
func (f *Fake) Pane(id string) (PaneInfo, bool) {
	for _, p := range f.Panes {
		if p.PaneID == id {
			return p, true
		}
	}
	return PaneInfo{}, false
}

// Tab looks a stored tab up by id. FAKE-ONLY.
func (f *Fake) Tab(id TabID) (TabInfo, bool) {
	for _, t := range f.Tabs {
		if t.TabID == id {
			return t, true
		}
	}
	return TabInfo{}, false
}

// Group looks a stored group up by id. FAKE-ONLY.
func (f *Fake) Group(id GroupID) (GroupInfo, bool) {
	for _, g := range f.Groups {
		if g.Group == id {
			return g, true
		}
	}
	return GroupInfo{}, false
}

// PutGroup replaces the group with the same id in place, else appends.
// FAKE-ONLY.
func (f *Fake) PutGroup(group GroupInfo) {
	for i := range f.Groups {
		if f.Groups[i].Group == group.Group {
			f.Groups[i] = group
			return
		}
	}
	f.Groups = append(f.Groups, group)
}

// PutTab replaces the tab with the same id in place, else appends. FAKE-ONLY.
func (f *Fake) PutTab(tab TabInfo) {
	for i := range f.Tabs {
		if f.Tabs[i].TabID == tab.TabID {
			f.Tabs[i] = tab
			return
		}
	}
	f.Tabs = append(f.Tabs, tab)
}

// PutPane replaces the pane with the same id in place, else appends.
// FAKE-ONLY.
func (f *Fake) PutPane(pane PaneInfo) {
	for i := range f.Panes {
		if f.Panes[i].PaneID == pane.PaneID {
			f.Panes[i] = pane
			return
		}
	}
	f.Panes = append(f.Panes, pane)
}

// AddPane seeds a (non-fresh) pane into a tab and returns its minted id; an
// unknown tab gets an ungrouped id. FAKE-ONLY.
func (f *Fake) AddPane(tabID TabID, title string) string {
	tab, _ := f.Tab(tabID)
	pid := fakePaneID(tab.Group, f.nextPane)
	f.nextPane++
	f.PutPane(PaneInfo{PaneID: pid, Title: title, TabID: tabID, IsWorkerCandidate: true})
	return pid
}

// RemovePane deletes a pane; a no-op when unknown. When Shape closes tabs
// with their last worker and no pane remains in the tab, the tab goes too.
// FAKE-ONLY.
func (f *Fake) RemovePane(id string) {
	pane, ok := f.Pane(id)
	if !ok {
		return
	}
	f.Panes = slices.DeleteFunc(f.Panes, func(p PaneInfo) bool { return p.PaneID == id })
	if f.fresh[pane.TabID] == id {
		delete(f.fresh, pane.TabID)
	}
	if f.Shape.TabsCloseWithLastWorker &&
		!slices.ContainsFunc(f.Panes, func(p PaneInfo) bool { return p.TabID == pane.TabID }) {
		f.RemoveTab(pane.TabID)
	}
}

// RemoveTab deletes a tab and every pane in it. FAKE-ONLY.
func (f *Fake) RemoveTab(id TabID) {
	f.Tabs = slices.DeleteFunc(f.Tabs, func(t TabInfo) bool { return t.TabID == id })
	f.Panes = slices.DeleteFunc(f.Panes, func(p PaneInfo) bool { return p.TabID == id })
	delete(f.fresh, id)
}

// SignalExit is the wrapper process of a closeOnExit pane exiting, which
// takes the pane with it. Any other pane outlives its process. FAKE-ONLY.
func (f *Fake) SignalExit(paneID string) {
	if _, ok := f.CloseOnExit[paneID]; ok {
		delete(f.CloseOnExit, paneID)
		f.RemovePane(paneID)
	}
}

// TabNamed returns the first tab with exactly this name. FAKE-ONLY.
func (f *Fake) TabNamed(name string) (TabInfo, bool) {
	for _, t := range f.Tabs {
		if t.Name == name {
			return t, true
		}
	}
	return TabInfo{}, false
}

// GroupNamed returns the first group with exactly this name. FAKE-ONLY.
func (f *Fake) GroupNamed(name string) (GroupInfo, bool) {
	for _, g := range f.Groups {
		if g.Name == name {
			return g, true
		}
	}
	return GroupInfo{}, false
}
