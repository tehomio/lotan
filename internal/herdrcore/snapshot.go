package herdrcore

import (
	"sort"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// listEntry is the part of one `hc ls --json` entry this package reads. hc
// prints no labels here.
type listEntry struct {
	Address string `json:"address"`
	State   string `json:"state"`
}

// list runs `hc ls --json` plus extra arguments and returns its terminals and
// hidden_finished count. A reply without a terminals list, or with an entry
// that has no address, is refused.
func (c *CLI) list(extra ...string) ([]listEntry, int, error) {
	out, hcErr := c.run(append([]string{"ls", "--json"}, extra...)...)
	if hcErr != nil {
		return nil, 0, hcErr.err
	}
	var reply struct {
		HiddenFinished int          `json:"hidden_finished"`
		Terminals      *[]listEntry `json:"terminals"`
	}
	if err := decode("ls", out, &reply); err != nil {
		return nil, 0, err
	}
	if reply.Terminals == nil {
		return nil, 0, errs.HerdrCoref("hc ls returned no terminals list")
	}
	for _, entry := range *reply.Terminals {
		if entry.Address == "" {
			return nil, 0, errs.HerdrCoref("hc ls returned a terminal with no address")
		}
	}
	return *reply.Terminals, reply.HiddenFinished, nil
}

// local reports whether an address names a terminal of this machine's core;
// another machine's terminals are listed as "machine/t7" and never used.
func local(address string) bool {
	return !strings.Contains(address, "/")
}

// Snapshot lists every fleet, tab and worker from hc state: one `hc ls
// --json`, then `hc get --json` of the home terminal (when EnvTerminalID is
// set) and of every other live local terminal, because ls prints no labels.
// It keeps the home terminal and every live terminal carrying shachar.fleet,
// whatever the fleet, so a client that has not named its fleet yet still
// sees every fleet. A terminal that vanishes between ls and get is skipped.
// Finished terminals are never panes; when ls reports hidden finished ones,
// those labelled shachar.close_on_exit=1 that carry shachar.fleet and
// shachar.bead are removed, best effort (sweepFinished, which lists them with
// `hc ls --all --json --label=shachar.close_on_exit=1`).
func (c *CLI) Snapshot() (multiplexer.Snapshot, error) {
	entries, hidden, err := c.list()
	if err != nil {
		return multiplexer.Snapshot{}, err
	}
	var records []terminalRecord
	home := c.home()
	if home != "" {
		rec, found, err := c.get(home)
		if err != nil {
			return multiplexer.Snapshot{}, err
		}
		if found && rec.State == stateLive {
			records = append(records, rec)
		}
	}
	for _, entry := range entries {
		if entry.State != stateLive || entry.Address == home || !local(entry.Address) {
			continue
		}
		rec, found, err := c.get(entry.Address)
		if err != nil {
			return multiplexer.Snapshot{}, err
		}
		if !found || rec.State != stateLive || rec.Labels[LabelFleet] == "" {
			continue
		}
		records = append(records, rec)
	}
	if hidden > 0 {
		c.sweepFinished()
	}
	return c.build(records), nil
}

// sweepFinished removes finished terminals labelled shachar.close_on_exit=1
// that carry shachar.fleet and shachar.bead. Every error is ignored: the
// next Snapshot tries again, and a finished terminal is never a pane anyway.
func (c *CLI) sweepFinished() {
	var entries []listEntry
	for _, lotan := range []bool{true, false} {
		listed, _, err := c.list("--all", "--label="+labelArg(labelKey(lotan, LabelCloseOnExit), "1"))
		if err != nil {
			return
		}
		entries = append(entries, listed...)
	}
	for _, entry := range entries {
		if entry.State == stateLive || !local(entry.Address) {
			continue
		}
		rec, found, err := c.get(entry.Address)
		if err != nil || !found || rec.State == stateLive || !isFleetWorker(rec.Labels) ||
			rec.Labels[LabelCloseOnExit] != "1" {
			continue
		}
		_, _ = c.run("rm", "--json", "--", entry.Address)
	}
}

// isFleetWorker reports a terminal release may touch: it carries a non-empty
// shachar.fleet and a shachar.bead.
func isFleetWorker(labels map[string]string) bool {
	_, bead := labels[LabelBead]
	return labels[LabelFleet] != "" && bead
}

// homeName is a fleet name with its attention markers re-applied the way the
// scheduler writes them: the base, a space, the markers.
func homeName(fleet, attention string) string {
	if fleet == "" || attention == "" {
		return fleet
	}
	return fleet + " " + attention
}

// tabSeq parses a shachar.tab_seq value; anything unreadable is 0.
func tabSeq(value string) int64 {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// build turns the kept terminal records into a Snapshot and refreshes the
// client's pending and known tabs. Panes keep record order; tabs sort by
// sequence then id; groups sort by id, and Position is that order.
func (c *CLI) build(records []terminalRecord) multiplexer.Snapshot {
	home := c.home()
	attention := map[string]string{}
	for _, rec := range records {
		fleet := rec.Labels[LabelFleet]
		if _, worker := rec.Labels[LabelBead]; worker || fleet == "" {
			continue
		}
		if _, seen := attention[fleet]; !seen || rec.Address == home {
			attention[fleet] = strings.TrimSpace(rec.Labels[LabelAttention])
		}
	}

	var snap multiplexer.Snapshot
	fleets := map[string]bool{}
	tabs := map[multiplexer.TabID]knownTab{}
	for _, rec := range records {
		fleet := rec.Labels[LabelFleet]
		bead, worker := rec.Labels[LabelBead]
		pane := multiplexer.PaneInfo{
			PaneID: rec.Address, Title: bead, Group: groupFor(fleet), IsWorkerCandidate: worker,
		}
		if fleet != "" {
			fleets[fleet] = true
		}
		if !worker {
			pane.HomeName = homeName(fleet, attention[fleet])
		} else if id := multiplexer.TabID(rec.Labels[LabelTab]); id != "" && fleet != "" {
			if _, seen := tabs[id]; !seen {
				tabs[id] = knownTab{
					name: rec.Labels[LabelTabName], seq: tabSeq(rec.Labels[LabelTabSeq]), group: pane.Group,
				}
			}
			pane.TabID = id
			pane.TabName = tabs[id].name
		}
		snap.Panes = append(snap.Panes, pane)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.lotanPanes = map[string]bool{}
	for _, rec := range records {
		if rec.lotan {
			c.lotanPanes[rec.Address] = true
		}
	}
	groupNames := map[multiplexer.GroupID]string{}
	for fleet := range fleets {
		groupNames[groupFor(fleet)] = homeName(fleet, attention[fleet])
	}
	for group, name := range c.pendingGroups {
		if _, live := groupNames[group]; live {
			delete(c.pendingGroups, group)
			continue
		}
		groupNames[group] = name
	}
	for id, tab := range tabs {
		snap.Tabs = append(snap.Tabs, multiplexer.TabInfo{TabID: id, Name: tab.name, Position: tab.seq, Group: tab.group})
		c.maxSeq = max(c.maxSeq, tab.seq)
	}
	for id, tab := range c.pendingTabs {
		if _, live := tabs[id]; live {
			delete(c.pendingTabs, id)
			continue
		}
		snap.Tabs = append(snap.Tabs, multiplexer.TabInfo{TabID: id, Name: tab.name, Position: tab.seq, Group: tab.group})
		if _, ok := groupNames[tab.group]; !ok {
			fleet, _ := fleetOf(tab.group)
			groupNames[tab.group] = fleet
		}
	}
	c.tabs = tabs
	sort.Slice(snap.Tabs, func(i, j int) bool {
		a, b := snap.Tabs[i], snap.Tabs[j]
		if a.Position != b.Position {
			return a.Position < b.Position
		}
		return a.TabID < b.TabID
	})
	ids := make([]multiplexer.GroupID, 0, len(groupNames))
	for id := range groupNames {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i, id := range ids {
		snap.Groups = append(snap.Groups, multiplexer.GroupInfo{Group: id, Name: groupNames[id], Position: int64(i)})
	}
	return snap
}
