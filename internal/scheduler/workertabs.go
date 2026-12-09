// The worker-tab set and the placer: which tabs hold this fleet's workers,
// and which one the next pane goes into.
//
// On zellij (Layout().WorkersPerTab == 0) the set is the one slaves tab,
// matched exactly as it always was, and the placer creates it eagerly. On
// herdr (WorkersPerTab > 0) the set is every "<slaves>-N" tab of the fleet's
// workspace, and the placer backfills the lowest tab with room before it
// creates the smallest unused number — lazily, only when a pane is actually
// being placed. Nothing here ever closes a tab: herdr closes a tab with its
// last pane.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/term"
)

// workerTabName is the name of worker tab N: "<slavesName>-N".
func workerTabName(slavesName string, n int) string {
	return slavesName + "-" + strconv.Itoa(n)
}

// workerTabNumber is N for a tab named "<slavesName>-N" (N a positive
// integer with no leading zero), attention markers ignored on both sides.
func workerTabNumber(tabName, slavesName string, known []string) (int, bool) {
	name := naming.StripMarkers(tabName, known)
	target := naming.StripMarkers(slavesName, known)
	rest, ok := strings.CutPrefix(name, target+"-")
	if !ok || rest == "" || rest[0] < '1' || rest[0] > '9' {
		return 0, false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil {
		return 0, false
	}
	return n, true
}

// workerTabPattern is the predicate that says whether a tab is one of this
// fleet's worker tabs.
func (s *Scheduler) workerTabPattern(slavesName string) func(multiplexer.TabInfo) bool {
	known := s.markers().Known()
	if s.Mux.Layout().WorkersPerTab == 0 {
		target := naming.StripMarkers(slavesName, known)
		return func(tab multiplexer.TabInfo) bool {
			return naming.StripMarkers(tab.Name, known) == target
		}
	}
	return func(tab multiplexer.TabInfo) bool {
		_, ok := workerTabNumber(tab.Name, slavesName, known)
		return ok
	}
}

// workerTabs is this fleet's worker tabs, in Position order. Single-tab
// layouts ignore group, exactly as matchTab always did.
func (s *Scheduler) workerTabs(snapshot multiplexer.Snapshot, group multiplexer.GroupID, slavesName string) []multiplexer.TabInfo {
	layout := s.Mux.Layout()
	if layout.WorkersPerTab == 0 {
		if tab, ok := s.matchTab(snapshot, slavesName); ok {
			return []multiplexer.TabInfo{tab}
		}
		return nil
	}
	if group == "" && layout.Grouped {
		return nil // no workspace yet
	}
	matches := s.workerTabPattern(slavesName)
	var tabs []multiplexer.TabInfo
	for _, tab := range snapshot.Tabs {
		if tab.Group == group && matches(tab) {
			tabs = append(tabs, tab)
		}
	}
	slices.SortStableFunc(tabs, func(a, b multiplexer.TabInfo) int {
		return cmp.Compare(a.Position, b.Position)
	})
	return tabs
}

// inWorkerTab reports whether id is one of tabs. The empty id never is.
func inWorkerTab(tabs []multiplexer.TabInfo, id multiplexer.TabID) bool {
	if id == "" {
		return false
	}
	return slices.ContainsFunc(tabs, func(tab multiplexer.TabInfo) bool { return tab.TabID == id })
}

// muxName is the backend word the grouped-path operator messages use:
// Scheduler.MuxName, or "herdr" when it is empty.
func (s *Scheduler) muxName() string {
	if s.MuxName == "" {
		return "herdr"
	}
	return s.MuxName
}

// muxGroupNoun is what those messages call a group of worker tabs:
// Scheduler.MuxGroupNoun, or "workspace" when it is empty.
func (s *Scheduler) muxGroupNoun() string {
	if s.MuxGroupNoun == "" {
		return "workspace"
	}
	return s.MuxGroupNoun
}

// muxInstance is the multiplexer server instance measured around one
// operation (see measureAround). id is "" when it was not measured or could
// not be; err says why it could not be (nil when not attempted, or when op
// failed and measureAround returned op's error instead).
type muxInstance struct {
	id  string
	err error
}

// measureAround runs op bracketed by two Mux.ServerInstance calls when
// adoption proof is in play (Layout().Grouped && MuxEndpoint != ""); otherwise
// it runs op alone and the instance is zero. op's error is returned as is, and
// then the after-call is not made. A ServerInstance error (either call), two
// different answers or an empty answer leave id "" with err set — never an
// error of measureAround's own: the instance only gates proof. what completes
// "the <backend> server changed while ...".
// The before-call may reuse what an earlier call learned (MayReuse); the
// after-call never does (AskServer), so it always asks the server — on herdr
// it re-checks that the server runs and re-reads the socket path. A failed op
// skips the after-call; the next bracket's after-call still asks.
func (s *Scheduler) measureAround(what string, op func() error) (muxInstance, error) {
	if !s.Mux.Layout().Grouped || s.MuxEndpoint == "" {
		return muxInstance{}, op()
	}
	before, beforeErr := s.Mux.ServerInstance(multiplexer.MayReuse)
	if err := op(); err != nil {
		return muxInstance{}, err
	}
	after, afterErr := s.Mux.ServerInstance(multiplexer.AskServer)
	switch {
	case beforeErr != nil:
		return muxInstance{err: beforeErr}, nil
	case afterErr != nil:
		return muxInstance{err: afterErr}, nil
	case before != after:
		return muxInstance{err: fmt.Errorf("the %s server changed while %s", s.muxName(), what)}, nil
	case before == "":
		return muxInstance{err: errors.New("the multiplexer reported no server instance")}, nil
	}
	return muxInstance{id: before}, nil
}

// measuredSnapshot is Mux.Snapshot measured by measureAround. A Snapshot error
// is returned as before.
func (s *Scheduler) measuredSnapshot() (multiplexer.Snapshot, muxInstance, error) {
	var snap multiplexer.Snapshot
	instance, err := s.measureAround("the snapshot was taken", func() error {
		var err error
		snap, err = s.Mux.Snapshot()
		return err
	})
	if err != nil {
		return multiplexer.Snapshot{}, muxInstance{}, err
	}
	return snap, instance, nil
}

// findGroup is the LOOKUP of the fleet's group (herdr workspace); it never
// creates one — placer.ensureGroup does, on the first placement. A pane's own
// group wins; otherwise the workspace labelled homeBase. When several carry
// the label (reported once per tick), the proven one is used if any is, else
// the lowest-positioned — so an operator workspace sharing the label cannot
// shadow the one this board created.
//
// The bool is "proven": orphan adoption may run in that group. A group found
// by label alone is proven only when the LATEST scheduler binding note for
// (homeBase, s.MuxEndpoint, the server instance this tick measured) names its
// id and no later revocation clears it (latestWorkspaceProof). Ids restart per
// herdr server and session, so the proof is bound to the label, the endpoint
// and the instance: a herdr server restart changes the instance, so proofs
// journalled under the previous server stop counting without a revocation.
// An instance that could not be measured proves nothing (reported when the
// label lookup finds a match). When the proven id is missing from the
// snapshot, or is there under a name that does not match homeBase
// (GroupInfo.NamedAs), a revocation is journalled and the id must be proven
// afresh. Notes without the label, endpoint or instance keys prove nothing.
// Adoption is gated on proven; placement only prefers it, and still goes to an
// unproven label match when no match is proven.
func (s *Scheduler) findGroup(
	snapshot multiplexer.Snapshot, instance muxInstance, homePaneID *string, homeBase string, report *TickReport,
) (multiplexer.GroupID, bool) {
	if !s.Mux.Layout().Grouped {
		return "", true
	}
	if group, ok := paneGroup(snapshot, homePaneID); ok {
		return group, true
	}
	markers := s.markers().Known()
	g, n := snapshot.GroupNamed(homeBase, markers)
	if s.MuxEndpoint != "" && homeBase != "" && instance.id == "" {
		return s.unmeasuredGroup(g, n, homeBase, instance, report)
	}
	proof, err := s.provenWorkspace(homeBase, instance.id)
	if err != nil {
		return unreadableJournalGroup(g, n, homeBase, err, report)
	}
	scope := workspaceScope{label: homeBase, instance: instance.id}
	s.revokeStaleProof(snapshot, scope, proof, markers, report)
	if n == 0 {
		return "", true
	}
	// The proof wins only when it is one of the n label matches, i.e. present
	// and NamedAs homeBase. A proof that is gone or relabelled (the one
	// revokeStaleProof revokes) is never a match, so it cannot become g.Group
	// whether or not its revocation was journalled.
	if pg, ok := groupByID(snapshot, proof); ok && pg.NamedAs(homeBase, markers) {
		g.Group = pg.Group
	}
	reportDuplicateGroups(report, homeBase, n, g.Group)
	return g.Group, proof == string(g.Group)
}

// paneGroup is the group of the home pane, when there is one and it has one.
func paneGroup(snapshot multiplexer.Snapshot, homePaneID *string) (multiplexer.GroupID, bool) {
	if homePaneID == nil {
		return "", false
	}
	pane, ok := snapshot.Pane(*homePaneID)
	if !ok || pane.Group == "" {
		return "", false
	}
	return pane.Group, true
}

// reportDuplicateGroups reports, when n > 1 workspaces carry the label, which
// one findGroup is using.
func reportDuplicateGroups(report *TickReport, homeBase string, n int, using multiplexer.GroupID) {
	if n > 1 {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"workspace %q is labelled on %d workspaces; using %s", homeBase, n, using))
	}
}

// unmeasuredGroup is findGroup's answer when the scheduler is bound to an
// endpoint but the tick could not measure the server instance: no label match
// means nothing to adopt into (proven); a match is used but never proven, and
// the measurement failure, if any, is reported after the duplicates note.
func (s *Scheduler) unmeasuredGroup(
	g multiplexer.GroupInfo, n int, homeBase string, instance muxInstance, report *TickReport,
) (multiplexer.GroupID, bool) {
	if n == 0 {
		return "", true
	}
	reportDuplicateGroups(report, homeBase, n, g.Group)
	if instance.err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"could not identify the %s server instance to check who created %s %q (id %s): %v",
			s.muxName(), s.muxGroupNoun(), homeBase, g.Group, instance.err))
	}
	return g.Group, false
}

// unreadableJournalGroup is findGroup's answer when the scheduler journal
// could not be read: like unmeasuredGroup, a match is used but never proven.
// The duplicates note comes before the journal error.
func unreadableJournalGroup(
	g multiplexer.GroupInfo, n int, homeBase string, err error, report *TickReport,
) (multiplexer.GroupID, bool) {
	reportDuplicateGroups(report, homeBase, n, g.Group)
	if n == 0 {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"could not read the scheduler journal to check workspace %q: %v", homeBase, err))
		return "", true
	}
	report.Errors = append(report.Errors, fmt.Sprintf(
		"could not read the scheduler journal to check who created workspace %q (id %s): %v",
		homeBase, g.Group, err))
	return g.Group, false
}

// workspaceScope is what a workspace-ownership proof is bound to besides the
// scheduler's endpoint: the workspace label and the measured server instance.
type workspaceScope struct {
	label    string
	instance string
}

// revokedLabelMax caps, in runes, the herdr-supplied workspace name quoted in
// a revocation's journal message and tick error. The name is %q-escaped, so
// it cannot inject anything; the cap only bounds the size an operator's (or a
// misbehaving server's) label can add to the journal on every revocation.
const revokedLabelMax = 80

// revokeStaleProof journals a revocation when proof is non-empty and the
// proven id is missing from snapshot or carries a name that does not match
// scope.label (GroupInfo.NamedAs). It is a side effect only: findGroup's label
// lookup already excludes such a proof, so the revocation changes what LATER
// ticks read from the journal, not this tick's answer. A failed journal write
// is reported in report.Errors and nothing else happens: the revocation is
// not persisted, so the next tick reads the same proof and retries it. Until
// one write succeeds, a workspace renamed back to scope.label in the meantime
// is still proven by its unrevoked creation note.
func (s *Scheduler) revokeStaleProof(
	snapshot multiplexer.Snapshot, scope workspaceScope, proof string, markers []string, report *TickReport,
) {
	if proof == "" {
		return
	}
	why := "is gone"
	if pg, ok := groupByID(snapshot, proof); ok {
		if pg.NamedAs(scope.label, markers) {
			return
		}
		why = fmt.Sprintf("is now labelled %q", term.Head(pg.Name, revokedLabelMax))
	}
	if err := s.revokeWorkspace(scope, proof, why); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"could not journal that workspace %q (id %s) %s: %v", scope.label, proof, why, err))
	}
}

// groupByID finds the group whose id is id in snapshot. An empty id is never
// found.
func groupByID(snapshot multiplexer.Snapshot, id string) (multiplexer.GroupInfo, bool) {
	if id == "" {
		return multiplexer.GroupInfo{}, false
	}
	i := slices.IndexFunc(snapshot.Groups, func(gi multiplexer.GroupInfo) bool {
		return string(gi.Group) == id
	})
	if i < 0 {
		return multiplexer.GroupInfo{}, false
	}
	return snapshot.Groups[i], true
}

func stringKey(data map[string]any, key string) string {
	v, _ := data[key].(string)
	return v
}

// Data keys of the scheduler's workspace notes: placer.ensureGroup and
// revokeWorkspace write them, and latestWorkspaceProof reads them to prove a
// workspace is the fleet's own.
const (
	createdWorkspaceIDKey = "workspace_id"         // creation note: the workspace id
	workspaceLabelKey     = "workspace_label"      // binding notes: the label (homeBase)
	workspaceEndpointKey  = "herdr_endpoint"       // binding notes: Scheduler.MuxEndpoint
	revokedWorkspaceIDKey = "revoked_workspace_id" // revocation note: the id observed gone
	workspaceInstanceKey  = "herdr_instance"       // binding notes: the server instance (multiplexer.Client.ServerInstance)
)

// latestWorkspaceProof folds the scheduler's binding notes in journal order and
// returns the id the journal currently proves this board created under label on
// endpoint under the server instance, or "" (always "" when instance is "").
// Only events.Note by events.ActorScheduler whose workspace_label == label,
// herdr_endpoint == endpoint AND herdr_instance == instance (all string-typed,
// compared exactly) count. A note with a non-empty revoked_workspace_id is a
// revocation: it clears the proof iff it names the current proof id, and is
// otherwise ignored. Else a note with a non-empty workspace_id makes that id
// the proof (latest wins). Everything else is ignored — including legacy notes
// lacking the label, endpoint or instance keys.
func latestWorkspaceProof(records []events.Event, label, endpoint, instance string) string {
	if instance == "" {
		return ""
	}
	proof := ""
	for _, e := range records {
		if e.Event != events.Note || e.Actor != events.ActorScheduler {
			continue
		}
		if stringKey(e.Data, workspaceLabelKey) != label || stringKey(e.Data, workspaceEndpointKey) != endpoint {
			continue
		}
		if stringKey(e.Data, workspaceInstanceKey) != instance {
			continue
		}
		if revoked := stringKey(e.Data, revokedWorkspaceIDKey); revoked != "" {
			if revoked == proof {
				proof = ""
			}
			continue
		}
		if id := stringKey(e.Data, createdWorkspaceIDKey); id != "" {
			proof = id
		}
	}
	return proof
}

// provenWorkspace reads the scheduler journal and returns
// latestWorkspaceProof(records, label, s.MuxEndpoint, instance). When
// s.MuxEndpoint, label or instance is "" it returns ("", nil) WITHOUT reading:
// an unbound scheduler, or an unmeasured instance, proves nothing. No
// in-memory state, so the answer survives a restart.
func (s *Scheduler) provenWorkspace(label, instance string) (string, error) {
	if s.MuxEndpoint == "" || label == "" || instance == "" {
		return "", nil
	}
	records, err := journal.Read(s.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		return "", err
	}
	return latestWorkspaceProof(records, label, s.MuxEndpoint, instance), nil
}

// revokeWorkspace journals that the proven workspace id no longer proves
// ownership (gone, or relabelled) under scope, so its creation note proves
// nothing there and the id must be proven afresh.
func (s *Scheduler) revokeWorkspace(scope workspaceScope, id, why string) error {
	_, err := s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
		"message": fmt.Sprintf("workspace %q (id %s) %s; its creation note no longer proves ownership",
			scope.label, id, why),
		revokedWorkspaceIDKey: id,
		workspaceLabelKey:     scope.label,
		workspaceEndpointKey:  s.MuxEndpoint,
		workspaceInstanceKey:  scope.instance,
	}, events.ActorScheduler)
	return err
}

// placer decides which tab each new pane goes into during one tick.
type placer struct {
	s          *Scheduler
	layout     multiplexer.Layout
	group      multiplexer.GroupID
	homeBase   string
	slavesName string
	tabs       []multiplexer.TabInfo
	counts     map[multiplexer.TabID]int
	// reserved holds the numbers of the tabs placer.failed dropped. The drop assumes
	// the multiplexer closed the tab, which it does only when NewPane claimed
	// the root pane and abandon's close of it succeeded (see placer.failed),
	// so the number stays taken for the rest of the tick and createWorkerTab
	// never mints a second tab of the same name. The next tick's snapshot
	// shows whether the tab survived.
	reserved map[int]bool
	// next is the index of the first tab in tabs not known to be full.
	next int
}

// newPlacer builds the placer over snapshot's worker tabs.
func (s *Scheduler) newPlacer(
	snapshot multiplexer.Snapshot, group multiplexer.GroupID, homeBase, slavesName string,
) *placer {
	p := &placer{
		s: s, layout: s.Mux.Layout(), group: group, homeBase: homeBase, slavesName: slavesName,
		tabs:     s.workerTabs(snapshot, group, slavesName),
		counts:   map[multiplexer.TabID]int{},
		reserved: map[int]bool{},
	}
	for _, tab := range p.tabs {
		// An unclaimed root pane is not a worker candidate, so it is not
		// counted. The next NewPane into the tab claims it rather than
		// splitting, so the count stays exact; after placed() it is one too
		// high only if the claim falls back to a split, which next tick's
		// snapshot corrects.
		p.counts[tab.TabID] = len(snapshot.PanesInTab(tab.TabID))
	}
	return p
}

// ensureGroup creates the workspace the first time a pane is placed on a
// grouped layout that has none yet, and makes its root tab the scheduler
// console (see nameConsole). If the note cannot be journalled the workspace is
// closed again (closeGroup), so it is not left behind unprovable; if that close
// fails too it stays, and the error says to close it by hand. The note carries
// the server instance measured around NewGroup (measureAround). When that
// cannot be measured the workspace is still created and used, but its note
// proves nothing, so it is never adopted from; the tick reports that, and
// closing it lets the next placement re-create and prove it.
func (p *placer) ensureGroup(report *TickReport) (multiplexer.GroupID, error) {
	if !p.layout.Grouped || p.group != "" {
		return p.group, nil
	}
	var id multiplexer.GroupID
	instance, err := p.s.measureAround("the workspace was created", func() error {
		var err error
		id, err = p.s.Mux.NewGroup(p.homeBase, p.s.Config.RepoRoot)
		return err
	})
	if err != nil {
		return "", err
	}
	report.Add("workspace-created", "", p.homeBase)
	if _, err := p.s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
		"message":             fmt.Sprintf("created workspace %q (id %s)", p.homeBase, id),
		createdWorkspaceIDKey: string(id),
		workspaceLabelKey:     p.homeBase,
		workspaceEndpointKey:  p.s.MuxEndpoint,
		workspaceInstanceKey:  instance.id,
	}, events.ActorScheduler); err != nil {
		if closeErr := p.closeGroup(id); closeErr != nil {
			return "", fmt.Errorf("created workspace %q (id %s) but could not journal it (%w), "+
				"and could not close it again (%v): close it by hand, or no scheduler will ever adopt panes in it",
				p.homeBase, id, err, closeErr)
		}
		return "", fmt.Errorf("created workspace %q (id %s) but could not journal it, "+
			"so it was closed again for the next tick to recreate: %w", p.homeBase, id, err)
	}
	p.group = id
	if instance.err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"could not identify the %s server instance that created %s %q (id %s), "+
				"so it is never proven and no orphan pane in it is adopted; "+
				"close it and the next placement re-creates it: %v",
			p.s.muxName(), p.s.muxGroupNoun(), p.homeBase, id, instance.err))
	}
	p.nameConsole(id, report)
	return id, nil
}

// closeGroup closes every pane of workspace id, which closes the workspace:
// ensureGroup's undo when the note proving it cannot be journalled. It closes
// worker candidates and non-candidates alike: the new workspace's root pane is
// a recorded unclaimed root, which a snapshot reports as a non-candidate.
func (p *placer) closeGroup(id multiplexer.GroupID) error {
	if id == "" {
		return errors.New("no workspace id to close")
	}
	snapshot, err := p.s.Mux.Snapshot()
	if err != nil {
		return err
	}
	for _, tab := range snapshot.TabsInGroup(id) {
		for _, pane := range snapshot.Panes {
			if pane.TabID != tab.TabID {
				continue
			}
			if err := p.s.Mux.ClosePane(pane.PaneID, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// nameConsole names the root tab a new workspace comes with, and its one
// shell pane, ConsolePaneName. That tab is never a worker tab and is never
// typed into: like the console pane of zellij's slaves tab, its idle shell
// is what keeps the workspace alive, since herdr closes a workspace with its
// last pane (measured, herdr 0.9.5) and every worker tab closes with its
// last worker. Naming it is display only, so a failure is reported and the
// placement goes on. It names every pane of the tab, worker candidate or not:
// the root pane is a recorded unclaimed root and is reported as a non-candidate.
func (p *placer) nameConsole(group multiplexer.GroupID, report *TickReport) {
	fail := func(err error) {
		report.Errors = append(report.Errors, fmt.Sprintf("could not name the console tab of workspace %q: %v", p.homeBase, err))
	}
	snapshot, err := p.s.Mux.Snapshot()
	if err != nil {
		fail(err)
		return
	}
	for _, tab := range snapshot.TabsInGroup(group) {
		if err := p.s.Mux.RenameTab(tab.TabID, ConsolePaneName); err != nil {
			fail(err)
			return
		}
		for _, pane := range snapshot.Panes {
			if pane.TabID != tab.TabID {
				continue
			}
			if err := p.s.Mux.RenamePane(pane.PaneID, ConsolePaneName); err != nil {
				fail(err)
				return
			}
		}
	}
}

// place is the tab the next pane goes into, creating it when it must.
func (p *placer) place(report *TickReport) (multiplexer.TabID, error) {
	if p.layout.WorkersPerTab == 0 {
		return p.placeSingle(report)
	}
	if _, err := p.ensureGroup(report); err != nil {
		return "", err
	}
	for p.next < len(p.tabs) {
		id := p.tabs[p.next].TabID
		if p.counts[id] < p.layout.WorkersPerTab {
			return id, nil
		}
		p.next++
	}
	return p.createWorkerTab(report)
}

// placeSingle is the single-tab layout's placement: the one slaves tab,
// created if absent.
func (p *placer) placeSingle(report *TickReport) (multiplexer.TabID, error) {
	var existing multiplexer.TabID
	if len(p.tabs) > 0 {
		existing = p.tabs[0].TabID
	}
	id, err := p.s.ensureSlavesTab(existing, p.slavesName, report)
	if err != nil {
		return "", err
	}
	if existing == "" {
		p.tabs = append(p.tabs, multiplexer.TabInfo{TabID: id, Name: p.slavesName, Group: p.group})
	}
	return id, nil
}

// nextWorkerTabNumber is the smallest positive N neither an existing worker
// tab uses nor placer.failed has reserved.
func (p *placer) nextWorkerTabNumber() int {
	known := p.s.markers().Known()
	used := map[int]bool{}
	for _, tab := range p.tabs {
		if n, ok := workerTabNumber(tab.Name, p.slavesName, known); ok {
			used[n] = true
		}
	}
	n := 1
	for used[n] || p.reserved[n] {
		n++
	}
	return n
}

// createWorkerTab creates the next worker tab, journals it, and makes it the
// placer's current tab.
func (p *placer) createWorkerTab(report *TickReport) (multiplexer.TabID, error) {
	label := workerTabName(p.slavesName, p.nextWorkerTabNumber())
	id, err := p.s.Mux.NewTab(p.group, label, p.s.Config.RepoRoot)
	if err != nil {
		return "", err
	}
	report.Add("tab-created", "", label)
	if _, err := p.s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
		"message": fmt.Sprintf("created tab %q (id %s)", label, id),
	}, events.ActorScheduler); err != nil {
		return "", err
	}
	p.tabs = append(p.tabs, multiplexer.TabInfo{TabID: id, Name: label, Group: p.group})
	p.next = len(p.tabs) - 1
	return id, nil
}

// placed records that a pane now lives in tab id.
func (p *placer) placed(id multiplexer.TabID) { p.counts[id]++ }

// failed records that a NewPane into tab id failed after a successful place.
// On a layout whose tabs close with their last worker, a tab holding no
// worker (count 0, which includes a tab whose only pane is an unclaimed
// root) is forgotten, and the next place backfills another tab or creates a
// new one. The tab is gone only when NewPane claimed the tab's root pane
// and abandon's close of it succeeded: herdr then closes the tab with its
// last pane. Any other failure leaves the tab in place: one refused before
// a pane was chosen (the launch line is unsafe or too long, the tab's
// group cannot be resolved, the fresh-root state cannot be read or
// updated, the verifying pane list fails), one on a split beside the root,
// and one whose close failed (the root's fresh-root record is already
// removed and the root may already be renamed). So the forgotten tab's
// number stays reserved (see placer.reserved) and the next tick's snapshot
// shows whether the tab survived. Single-tab layouts never take this path.
func (p *placer) failed(id multiplexer.TabID) {
	if !p.layout.TabsCloseWithLastWorker || p.counts[id] != 0 {
		return
	}
	i := slices.IndexFunc(p.tabs, func(tab multiplexer.TabInfo) bool { return tab.TabID == id })
	if i < 0 {
		return
	}
	if n, ok := workerTabNumber(p.tabs[i].Name, p.slavesName, p.s.markers().Known()); ok {
		p.reserved[n] = true
	}
	p.tabs = slices.Delete(p.tabs, i, i+1)
	delete(p.counts, id)
	if p.next > i {
		p.next--
	}
	p.next = min(p.next, len(p.tabs))
}

// prepare is the single-tab layout's eager slaves-tab creation; the multi-tab layout creates lazily, in place.
func (p *placer) prepare(report *TickReport) error {
	if p.layout.WorkersPerTab > 0 {
		return nil
	}
	_, err := p.place(report)
	return err
}
