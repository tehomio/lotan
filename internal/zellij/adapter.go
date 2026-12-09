package zellij

import (
	"strconv"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// adapter presents a zellij Client as the backend-neutral
// multiplexer.Client: integer tab ids travel as decimal TabIDs, every
// tab is ungrouped, and the home name is the home pane's tab name.
type adapter struct{ c Client }

var _ multiplexer.Client = adapter{}

// Adapt wraps c as a multiplexer.Client.
func Adapt(c Client) multiplexer.Client { return adapter{c: c} }

// BoundSession is the session client works against when client is a zellij
// client Adapt built: the session its NewCLI resolved (see ResolveSession),
// which may be "" when neither a session nor $ZELLIJ_SESSION_NAME was known.
// ok is false for any other multiplexer.Client (herdr, or a wrapper).
func BoundSession(client multiplexer.Client) (session string, ok bool) {
	a, ok := client.(adapter)
	if !ok {
		return "", false
	}
	return a.c.Session(), true
}

// tabIDOf parses a decimal TabID back into a zellij tab id. Anything that is
// not plain decimal digits is refused before it can reach the zellij CLI argv.
func tabIDOf(id multiplexer.TabID) (int64, error) {
	n, ok := multiplexer.DecimalTabID(id)
	if !ok {
		return 0, errs.Zellijf("tab id %q is not a zellij tab id", id)
	}
	return n, nil
}

// tabIDString renders a zellij tab id as a decimal TabID.
func tabIDString(id int64) multiplexer.TabID {
	return multiplexer.TabID(strconv.FormatInt(id, 10))
}

// Inside reports whether this process runs inside a zellij pane.
func (a adapter) Inside() bool { return a.c.InsideZellij() }

// RequireInside refuses when this process is not inside zellij.
func (a adapter) RequireInside() error { return a.c.RequireInside() }

// HomePaneID returns the pane the scheduler itself occupies.
func (a adapter) HomePaneID() (string, error) { return a.c.HomePaneID() }

// PaneIDFromEnv names the pane env's ZELLIJ_PANE_ID points at, prefixed — only when env's
// ZELLIJ_SESSION_NAME is this client's session (see PaneIDFromEnvInSession).
func (a adapter) PaneIDFromEnv(env map[string]string) string {
	return PaneIDFromEnvInSession(env, a.c.Session())
}

// DumpScreen returns a pane's screen text without focusing it.
func (a adapter) DumpScreen(paneID string) (string, error) { return a.c.DumpScreen(paneID) }

// RenamePane retitles a pane.
func (a adapter) RenamePane(paneID, name string) error { return a.c.RenamePane(paneID, name) }

// FocusPane moves focus to a pane.
func (a adapter) FocusPane(paneID string) error { return a.c.FocusPane(paneID) }

// WriteChars types one line of text into a pane.
func (a adapter) WriteChars(paneID, text string) error { return a.c.WriteChars(paneID, text) }

// ClosePane closes a pane, then focuses restoreFocusTo.
func (a adapter) ClosePane(paneID, restoreFocusTo string) error {
	return a.c.ClosePane(paneID, restoreFocusTo)
}

// ServerInstance is empty: zellij has no server instance the scheduler binds
// proof to; it never runs a command, whatever reuse is.
func (a adapter) ServerInstance(reuse bool) (string, error) { return "", nil }

// Layout is zellij's shape: ungrouped, unbounded workers, tabs that
// survive their last worker because the console pane keeps them alive, and
// argv exec'd directly rather than typed into a shell.
func (a adapter) Layout() multiplexer.Layout {
	return multiplexer.Layout{
		Grouped: false, WorkersPerTab: 0, TabsCloseWithLastWorker: false, TypesLaunchIntoShell: false,
	}
}

// NewGroup always refuses: zellij has no workspaces, and it must not be
// called for an ungrouped layout.
func (a adapter) NewGroup(_, _ string) (multiplexer.GroupID, error) {
	return "", errs.Zellijf("zellij has no workspaces; NewGroup must not be called for an ungrouped layout")
}

// NewTab creates a tab; the group is ignored because zellij tabs are ungrouped.
func (a adapter) NewTab(_ multiplexer.GroupID, name, cwd string) (multiplexer.TabID, error) {
	id, err := a.c.NewTab(name, cwd)
	if err != nil {
		return "", err
	}
	return tabIDString(id), nil
}

// NewPane spawns argv in a pane of tabID. A refused tab id never reaches the
// client.
func (a adapter) NewPane(tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	id, err := tabIDOf(tabID)
	if err != nil {
		return "", err
	}
	return a.c.NewPane(id, name, argv, cwd, closeOnExit)
}

// RenameTab renames a tab. A refused tab id never reaches the client.
func (a adapter) RenameTab(tabID multiplexer.TabID, name string) error {
	id, err := tabIDOf(tabID)
	if err != nil {
		return err
	}
	return a.c.RenameTab(id, name)
}

// RenameHome renames the tab of the home pane, since on zellij the home name
// derives from the pane's tab.
func (a adapter) RenameHome(paneID, name string) error {
	snapshot, err := a.c.Snapshot()
	if err != nil {
		return err
	}
	pane, ok := snapshot.Pane(paneID)
	if !ok {
		return errs.Zellijf(multiplexer.ZellijUnknownHomePane, paneID)
	}
	return a.c.RenameTab(pane.TabID, name)
}

// Snapshot reads the session and converts it field by field: every pane and
// tab is ungrouped, Groups is nil, and HomeName is the tab name.
func (a adapter) Snapshot() (multiplexer.Snapshot, error) {
	s, err := a.c.Snapshot()
	if err != nil {
		return multiplexer.Snapshot{}, err
	}
	panes := make([]multiplexer.PaneInfo, 0, len(s.Panes))
	for _, p := range s.Panes {
		panes = append(panes, multiplexer.PaneInfo{
			PaneID:            p.PaneID,
			Title:             p.Title,
			TabID:             tabIDString(p.TabID),
			TabName:           p.TabName,
			Group:             "",
			HomeName:          p.TabName,
			IsWorkerCandidate: p.IsWorkerCandidate(),
		})
	}
	tabs := make([]multiplexer.TabInfo, 0, len(s.Tabs))
	for _, t := range s.Tabs {
		tabs = append(tabs, multiplexer.TabInfo{
			TabID:    tabIDString(t.TabID),
			Name:     t.Name,
			Position: t.Position,
			Active:   t.Active,
			Group:    "",
		})
	}
	return multiplexer.Snapshot{Panes: panes, Tabs: tabs, Groups: nil}, nil
}
