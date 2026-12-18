package herdrcore

import (
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/herdrapp"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// removeAttempts and removePause bound ClosePane's wait for a killed
// terminal to finish: hc refuses to remove a live terminal (kind "live").
const (
	removeAttempts = 5
	removePause    = 200 * time.Millisecond
)

// checkValue refuses a label value the adapter cannot write faithfully: an
// empty one (hc reads key= as removal) or one carrying a newline.
func checkValue(what, value string) error {
	if value == "" {
		return errs.HerdrCoref("%s is empty", what)
	}
	if strings.Contains(value, "\n") {
		return errs.HerdrCoref("%s contains a newline, which an hc label cannot carry", what)
	}
	return nil
}

// NewGroup records a pending fleet group named name and returns its id,
// "fleet:" + name. It runs no command: the group exists in hc once a worker
// carries the fleet's label. cwd is unused.
func (c *CLI) NewGroup(name, _ string) (multiplexer.GroupID, error) {
	if err := checkValue("the fleet name", name); err != nil {
		return "", err
	}
	group := groupFor(name)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pendingGroups[group] = name
	return group, nil
}

// NewTab records a pending tab named name in a fleet group and returns its
// fresh id. It runs no command: the tab exists in hc once a terminal carries
// its herdr.tab label. cwd is unused; NewPane takes its own.
func (c *CLI) NewTab(group multiplexer.GroupID, name, _ string) (multiplexer.TabID, error) {
	if _, ok := fleetOf(group); !ok {
		return "", errs.HerdrCoref("group %q is not an hc fleet group", group)
	}
	if err := checkValue("the tab name", name); err != nil {
		return "", err
	}
	id, err := c.newTabID()
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.maxSeq++
	c.pendingTabs[multiplexer.TabID(id)] = pendingTab{name: name, seq: c.maxSeq, group: group}
	return multiplexer.TabID(id), nil
}

// tabFor is what NewPane labels a terminal of tabID with, and whether the tab
// is still pending. An unknown tab is looked for in a fresh Snapshot.
func (c *CLI) tabFor(tabID multiplexer.TabID) (knownTab, bool, error) {
	if tab, pending, ok := c.lookupTab(tabID); ok {
		return tab, pending, nil
	}
	if _, err := c.Snapshot(); err != nil {
		return knownTab{}, false, err
	}
	if tab, pending, ok := c.lookupTab(tabID); ok {
		return tab, pending, nil
	}
	return knownTab{}, false, errs.HerdrCoref("tab %s is not an hc worker tab", tabID)
}

func (c *CLI) lookupTab(tabID multiplexer.TabID) (knownTab, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tab, ok := c.pendingTabs[tabID]; ok {
		return knownTab(tab), true, true
	}
	tab, ok := c.tabs[tabID]
	return tab, false, ok
}

// homeSpace is the home terminal's herdr.space label: "" when there is no
// home terminal, it is gone, or it carries none.
func (c *CLI) homeSpace() (string, error) {
	home := c.home()
	if home == "" {
		return "", nil
	}
	rec, found, err := c.get(home)
	if err != nil || !found {
		return "", err
	}
	return rec.Labels[LabelSpace], nil
}

// resolveSpace returns the herdr.space id to attach to a newly spawned worker
// or supervisor terminal: explicit configured space (WithSpace), else the live
// home terminal's herdr.space label (homeSpace), else EnvSpace
// (LOTAN_HERDR_SPACE). Empty when none provides one.
func (c *CLI) resolveSpace() (string, error) {
	if c.space != "" {
		if err := checkValue("the herdr space", c.space); err != nil {
			return "", err
		}
		if space := strings.TrimSpace(c.space); space != "" {
			return space, nil
		}
	}
	space, err := c.homeSpace()
	if err != nil {
		return "", err
	}
	if space != "" {
		return space, nil
	}
	if raw := c.env[EnvSpace]; raw != "" {
		if err := checkValue(EnvSpace, raw); err != nil {
			return "", err
		}
		if envSpace := strings.TrimSpace(raw); envSpace != "" {
			return envSpace, nil
		}
	}
	return "", nil
}

// NewPane starts argv in a new detached hc terminal of tabID and returns its
// address:
//
//	hc run --bg --json --name=<name> [--cwd=<cwd>] --no-parent --no-notify
//	  --label=lotan.fleet=<fleet> --label=lotan.bead=<name arg>
//	  --label=herdr.tab=<tab> --label=lotan.tab_name=<tab name>
//	  --label=lotan.tab_seq=<seq> [--label=herdr.space=<home's>]
//	  --label=task=<name arg> [--label=lotan.close_on_exit=1] -- argv...
//
// The name argument is the pane title, written verbatim; an empty one or one
// with a newline is refused, as is an empty argv. The terminal name is
// "sh-" + 12 random hex digits; a name another live terminal holds is retried
// once with a fresh one. When this is a pending tab's first terminal, the tab
// is named in herdr-app, best effort.
func (c *CLI) NewPane(tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	if err := checkValue("the pane title", name); err != nil {
		return "", err
	}
	if len(argv) == 0 {
		return "", errs.HerdrCoref("no command to run in tab %s", tabID)
	}
	tab, pending, err := c.tabFor(tabID)
	if err != nil {
		return "", err
	}
	fleet, ok := fleetOf(tab.group)
	if !ok {
		return "", errs.HerdrCoref("tab %s is in no fleet", tabID)
	}
	space, err := c.resolveSpace()
	if err != nil {
		return "", err
	}
	labels := []string{
		labelArg(LabelFleet, fleet), labelArg(LabelBead, name), labelArg(LabelTab, string(tabID)),
		labelArg(LabelTabName, tab.name), labelArg(LabelTabSeq, strconv.FormatInt(tab.seq, 10)),
	}
	if space != "" {
		labels = append(labels, labelArg(LabelSpace, space))
	}
	labels = append(labels, labelArg(LabelTask, name))
	if closeOnExit {
		labels = append(labels, labelArg(LabelCloseOnExit, "1"))
	}

	var address string
	for attempt := 0; ; attempt++ {
		terminalName, err := c.newName()
		if err != nil {
			return "", err
		}
		args := []string{"run", "--bg", "--json", "--name=" + terminalName}
		if cwd != "" {
			args = append(args, "--cwd="+cwd)
		}
		args = append(args, "--no-parent", "--no-notify")
		for _, label := range labels {
			args = append(args, "--label="+label)
		}
		args = append(append(args, "--"), argv...)
		out, hcErr := c.run(args...)
		if hcErr != nil {
			if hcErr.kind == kindNameTaken && attempt == 0 {
				continue
			}
			return "", hcErr.err
		}
		var rec terminalRecord
		if err := decode("run", out, &rec); err != nil {
			return "", err
		}
		if rec.Address == "" {
			return "", errs.HerdrCoref("hc run returned no terminal address")
		}
		address = rec.Address
		break
	}

	if pending {
		c.mu.Lock()
		delete(c.pendingTabs, tabID)
		c.tabs[tabID] = tab
		c.mu.Unlock()
		c.nameInHerdrApp(tabID, tab.name)
	}
	return address, nil
}

// nameInHerdrApp names a herdr-app tab, ignoring every error: naming is best
// effort and never fails the operation it decorates. herdr-app inherits the
// process environment.
func (c *CLI) nameInHerdrApp(tabID multiplexer.TabID, name string) {
	_ = herdrapp.NewClient(c.runner, nil).RenameTab(string(tabID), name)
}

// fleetWorker reads a terminal and refuses one that is not a fleet worker
// (isFleetWorker). found is false when hc reports it gone.
func (c *CLI) fleetWorker(verb, paneID string) (terminalRecord, bool, error) {
	rec, found, err := c.get(paneID)
	if err != nil || !found {
		return rec, found, err
	}
	if !isFleetWorker(rec.Labels) {
		return rec, true, errs.HerdrCoref("hc terminal %s is not a fleet worker (it lacks %s or %s); refusing to %s it",
			paneID, LabelFleet, LabelBead, verb)
	}
	return rec, true, nil
}

// RenamePane retitles a worker terminal: lotan.bead and task become name.
// A terminal that is gone or is not a fleet worker is refused.
func (c *CLI) RenamePane(paneID, name string) error {
	if err := checkValue("the pane title", name); err != nil {
		return err
	}
	_, found, err := c.fleetWorker("rename", paneID)
	if err != nil || !found {
		if err == nil {
			err = errs.HerdrCoref("hc terminal %s is gone", paneID)
		}
		return err
	}
	_, hcErr := c.run("label", "--json", "--", paneID, labelArg(LabelBead, name), labelArg(LabelTask, name))
	if hcErr != nil {
		return hcErr.err
	}
	return nil
}

// RenameTab renames a tab: a pending tab's record, or lotan.tab_name on
// every live worker terminal carrying its herdr.tab id (from a fresh
// Snapshot). It then names the herdr-app tab, best effort.
func (c *CLI) RenameTab(tabID multiplexer.TabID, name string) error {
	if err := checkValue("the tab name", name); err != nil {
		return err
	}
	c.mu.Lock()
	if tab, ok := c.pendingTabs[tabID]; ok {
		tab.name = name
		c.pendingTabs[tabID] = tab
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	snap, err := c.Snapshot()
	if err != nil {
		return err
	}
	panes := snap.PanesInTab(tabID)
	if len(panes) == 0 {
		return errs.HerdrCoref("tab %s has no live hc terminal", tabID)
	}
	for _, pane := range panes {
		if _, hcErr := c.run("label", "--json", "--", pane.PaneID, labelArg(LabelTabName, name)); hcErr != nil {
			return hcErr.err
		}
	}
	c.mu.Lock()
	if tab, ok := c.tabs[tabID]; ok {
		tab.name = name
		c.tabs[tabID] = tab
	}
	c.mu.Unlock()
	c.nameInHerdrApp(tabID, name)
	return nil
}

// RenameHome names the fleet of the home terminal paneID, found in a fresh
// Snapshot (a terminal not in it is refused). name splits into a base and
// trailing attention markers, using only the markers NewCLI received. The
// base must be non-empty. When the base differs from the terminal's
// lotan.fleet, every live terminal of the old fleet is relabelled first;
// then the home terminal gets lotan.fleet=<base> and lotan.attention set
// to the markers, or removed when there are none.
func (c *CLI) RenameHome(paneID, name string) error {
	snap, err := c.Snapshot()
	if err != nil {
		return err
	}
	pane, ok := snap.Pane(paneID)
	if !ok {
		return errs.HerdrCoref("hc terminal %s is not in the snapshot; cannot name its fleet", paneID)
	}
	trimmed := strings.TrimSpace(name)
	base := stripMarkers(trimmed, c.markers)
	attention := strings.TrimSpace(trimmed[len(base):])
	if err := checkValue("the fleet name", base); err != nil {
		return err
	}
	if old, ok := fleetOf(pane.Group); ok && old != base {
		for _, p := range snap.Panes {
			if p.Group != pane.Group || p.PaneID == paneID {
				continue
			}
			if _, hcErr := c.run("label", "--json", "--", p.PaneID, labelArg(LabelFleet, base)); hcErr != nil {
				return hcErr.err
			}
		}
		// The old fleet's tabs, pending or live, now belong to the new
		// base, so a later NewPane in one of them labels the right fleet.
		c.mu.Lock()
		for id, tab := range c.pendingTabs {
			if tab.group == pane.Group {
				tab.group = groupFor(base)
				c.pendingTabs[id] = tab
			}
		}
		for id, tab := range c.tabs {
			if tab.group == pane.Group {
				tab.group = groupFor(base)
				c.tabs[id] = tab
			}
		}
		c.mu.Unlock()
	}
	_, hcErr := c.run("label", "--json", "--", paneID, labelArg(LabelFleet, base), labelArg(LabelAttention, attention))
	if hcErr != nil {
		return hcErr.err
	}
	return nil
}

// DumpScreen returns `hc read`'s text for a terminal, verbatim. A gone
// terminal is ("", nil).
func (c *CLI) DumpScreen(paneID string) (string, error) {
	out, hcErr := c.run("read", "--", paneID)
	if hcErr != nil {
		if hcErr.kind == kindNotFound {
			return "", nil
		}
		return "", hcErr.err
	}
	return out, nil
}

// FocusPane does nothing: hc has no focus.
func (c *CLI) FocusPane(string) error {
	return nil
}

// WriteChars pastes text into a terminal and presses Enter (`hc send`). The
// terminal is read first: one that is gone, or that carries neither a
// non-empty lotan.fleet (a fleet worker or home) nor a non-empty
// lotan.supervisor (a supervisor session's terminal), is refused, and the
// text goes to the address that read returned.
func (c *CLI) WriteChars(paneID, text string) error {
	rec, found, err := c.get(paneID)
	if err != nil {
		return err
	}
	if !found {
		return errs.HerdrCoref("hc terminal %s is gone", paneID)
	}
	if rec.Labels[LabelFleet] == "" && rec.Labels[LabelSupervisor] == "" {
		return errs.HerdrCoref("hc terminal %s is in no fleet and is no supervisor (it lacks %s and %s); refusing to type into it",
			paneID, LabelFleet, LabelSupervisor)
	}
	if _, hcErr := c.run("send", "--json", "--", rec.Address, text); hcErr != nil {
		return hcErr.err
	}
	return nil
}

// SetSupervisorLabel marks a terminal as a supervisor session's terminal
// (`hc label -- <paneID> lotan.supervisor=<id>`), which lets WriteChars type
// into it. An empty supervisorID clears the label. The id is never empty
// otherwise and carries no newline.
func (c *CLI) SetSupervisorLabel(paneID, supervisorID string) error {
	if supervisorID != "" {
		if err := checkValue("the supervisor id", supervisorID); err != nil {
			return err
		}
	}
	if _, hcErr := c.run("label", "--json", "--", paneID, labelArg(LabelSupervisor, supervisorID)); hcErr != nil {
		return hcErr.err
	}
	return nil
}

// ClosePane releases a worker: `hc kill` (skipped once it has finished),
// then `hc rm`, retried while hc still reports it live. A terminal that is
// already gone is success; one that is not a fleet worker is refused and
// left alone. restoreFocusTo is ignored.
func (c *CLI) ClosePane(paneID, _ string) error {
	rec, found, err := c.fleetWorker("close", paneID)
	if err != nil || !found {
		return err
	}
	return c.killAndRemove(paneID, rec.State)
}

// killAndRemove is `hc kill` (skipped unless state is live), then `hc rm`,
// retried while hc still reports the terminal live. A terminal that vanishes
// meanwhile is success. Callers decide whether the terminal may be closed.
func (c *CLI) killAndRemove(paneID, state string) error {
	if state == stateLive {
		if _, hcErr := c.run("kill", "--json", "--", paneID); hcErr != nil {
			if hcErr.kind == kindNotFound {
				return nil
			}
			return hcErr.err
		}
	}
	for attempt := 1; ; attempt++ {
		_, hcErr := c.run("rm", "--json", "--", paneID)
		switch {
		case hcErr == nil, hcErr.kind == kindNotFound:
			return nil
		case hcErr.kind != kindLive || attempt == removeAttempts:
			return hcErr.err
		}
		c.pause(removePause)
	}
}

// LaunchSupervisor starts argv in a new detached hc terminal for a supervisor
// session and returns its address:
//
//	hc run --bg --no-parent --no-notify --json --cwd=<cwd>
//	  --label=lotan.supervisor=<id> --label=task=<name>
//	  [--label=herdr.space=<space>] --label=herdr.tab=<tab-id> -- argv...
//
// An empty or newline-carrying id or name is refused, as is an empty argv.
// The supervisor's tab is named in herdr-app, best effort.
func (c *CLI) LaunchSupervisor(supervisorID, name string, argv []string, cwd string) (string, error) {
	if err := checkValue("the supervisor id", supervisorID); err != nil {
		return "", err
	}
	if err := checkValue("the supervisor task name", name); err != nil {
		return "", err
	}
	if len(argv) == 0 {
		return "", errs.HerdrCoref("no command to run for supervisor %s", supervisorID)
	}
	space, err := c.resolveSpace()
	if err != nil {
		return "", err
	}
	tabID, err := c.newTabID()
	if err != nil {
		return "", err
	}
	args := []string{"run", "--bg", "--no-parent", "--no-notify", "--json"}
	if cwd != "" {
		args = append(args, "--cwd="+cwd)
	}
	args = append(args, "--label="+labelArg(LabelSupervisor, supervisorID), "--label="+labelArg(LabelTask, name))
	if space != "" {
		args = append(args, "--label="+labelArg(LabelSpace, space))
	}
	args = append(args, "--label="+labelArg(LabelTab, tabID), "--")
	out, hcErr := c.run(append(args, argv...)...)
	if hcErr != nil {
		return "", hcErr.err
	}
	var rec terminalRecord
	if err := decode("run", out, &rec); err != nil {
		return "", err
	}
	if rec.Address == "" {
		return "", errs.HerdrCoref("hc run returned no terminal address")
	}
	c.nameInHerdrApp(multiplexer.TabID(tabID), name)
	return rec.Address, nil
}

// SupervisorLive reports whether paneID is a terminal hc still has running.
// A terminal that is gone or has finished is (false, nil).
func (c *CLI) SupervisorLive(paneID string) (bool, error) {
	rec, found, err := c.get(paneID)
	if err != nil {
		return false, err
	}
	return found && rec.State == stateLive, nil
}

// CloseSupervisor releases a supervisor's terminal like ClosePane does a
// worker. A terminal that is already gone is success; one without a
// lotan.supervisor label is refused and left alone.
func (c *CLI) CloseSupervisor(paneID string) error {
	rec, found, err := c.get(paneID)
	if err != nil || !found {
		return err
	}
	if rec.Labels[LabelSupervisor] == "" {
		return errs.HerdrCoref("hc terminal %s is not a supervisor terminal (it lacks %s); refusing to close it",
			paneID, LabelSupervisor)
	}
	return c.killAndRemove(paneID, rec.State)
}

// ServerInstance is core.id + "/" + holder.instance from `hc server status
// --json`. Every call takes and clears the cached answer; with reuse it
// returns that answer when there was one, and otherwise it asks hc and
// caches the answer for one later reuse. A failed command, a missing field
// or unreadable output is an error, never ("", nil).
func (c *CLI) ServerInstance(reuse bool) (string, error) {
	c.mu.Lock()
	cached := c.instance
	c.instance = ""
	c.mu.Unlock()
	if reuse && cached != "" {
		return cached, nil
	}
	out, hcErr := c.run("server", "status", "--json")
	if hcErr != nil {
		return "", hcErr.err
	}
	var reply struct {
		Core *struct {
			ID string `json:"id"`
		} `json:"core"`
		Holder *struct {
			Instance string `json:"instance"`
		} `json:"holder"`
	}
	if err := decode("server status", out, &reply); err != nil {
		return "", err
	}
	if reply.Core == nil || reply.Core.ID == "" || reply.Holder == nil || reply.Holder.Instance == "" {
		return "", errs.HerdrCoref("hc server status returned no core.id or holder.instance")
	}
	instance := reply.Core.ID + "/" + reply.Holder.Instance
	c.mu.Lock()
	c.instance = instance
	c.mu.Unlock()
	return instance, nil
}
