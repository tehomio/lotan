// Package drainstatus is the only drain measurement: how far each active drain
// has got and what stops it going further. It reproduces, number for number,
// the inline bd/jq snippet the drain-status skill used to carry, so no skill,
// formula or script recomputes it. The caller passes the folded drain entries
// (package drains), the selection mode and a beads.Client; the package reads
// nothing else, and returns a Report that renders as fixed text or as the
// versioned JSON document "lotan.drain.status/v1".
package drainstatus

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// Schema is the value of Report.Schema, the version of the JSON document.
const Schema = "lotan.drain.status/v1"

const (
	epicType        = "epic"
	labelNeedsHuman = "needs-human"
	labelNoAuto     = "no-auto"
	// unsetPriority ranks a bead bd reports no priority for last, as the
	// selection package reads it; bd always emits a priority in practice.
	unsetPriority = 99
)

// Report is the measurement of every active drain.
type Report struct {
	Schema  string  `json:"schema"`
	Mode    string  `json:"mode"`
	Entries []Entry `json:"entries"`
	// DeployAuth is the repository's active or held blanket deploy
	// authorization; nil (and omitted from JSON) when none is active or held,
	// so a report without one renders exactly as before.
	DeployAuth *DeployAuth `json:"deploy_auth,omitempty"`
	// IdleWaitingFor lists the owner-only decisions (pending questions,
	// human-gated parks, needs-human/no-auto/decision-blocked beads, or
	// needs-you escalations) holding an otherwise idle fleet; omitted when
	// workable or in-progress work exists or no decision reasons apply.
	IdleWaitingFor []string `json:"idle_waiting_for,omitempty"`
}

// Entry is the measurement of one drain. Entries of a Report are in Rank order.
type Entry struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Title       string    `json:"title"`
	Status      string    `json:"status"`
	Priority    int       `json:"priority"`
	Rank        int       `json:"rank"`
	MaxPriority *int      `json:"max_priority"`
	Note        string    `json:"note"`
	Total       int       `json:"total"`
	Closed      int       `json:"closed"`
	Workable    int       `json:"workable"`
	Blocked     []string  `json:"blocked"`
	NeedsHuman  []string  `json:"needs_human"`
	NoAuto      []string  `json:"no_auto"`
	PulledIn    []string  `json:"pulled_in"`
	Outside     []Blocker `json:"outside"`
	Done        bool      `json:"done"`
	// Closeout is the epic's closeout in flight; nil (and omitted from JSON)
	// when none, so a drain without one renders exactly as before.
	Closeout *Closeout `json:"closeout,omitempty"`
	// PostMerge names unfinished scope beads in selection.PostMergeSet; omitted
	// when empty so drains without post-merge work render unchanged.
	PostMerge []string `json:"post_merge,omitempty"`
	// Wedged reports an unfinished epic drain with zero non-withheld workable
	// beads, zero in_progress scope beads, and no actively progressing closeout.
	Wedged bool `json:"wedged,omitempty"`
	// WedgedReason is a deterministic one-line summary of what holds a wedged
	// drain; omitted when not wedged.
	WedgedReason string `json:"wedged_reason,omitempty"`
	// WaitingOn lists the unfinished blockers of the drain's own epic, sorted by id; while
	// non-empty nothing in the drain is workable. Omitted when empty.
	WaitingOn []Blocker `json:"waiting_on,omitempty"`
}

// Closeout is the surfaced part of an epic's closeout in flight: its
// integration PR into the default branch, then the release confirmation. The
// hub proto mirrors it as DrainCloseout, key for key.
type Closeout struct {
	Stage           string `json:"stage"`
	PRNumber        int    `json:"pr_number,omitempty"`
	PRURL           string `json:"pr_url,omitempty"`
	PRCI            string `json:"pr_ci,omitempty"`
	MergeSHA        string `json:"merge_sha,omitempty"`
	ReleaseMode     string `json:"release_mode,omitempty"`
	ReleasePRMerge  string `json:"release_pr_merge,omitempty"`
	ReleasePRNumber int    `json:"release_pr_number,omitempty"`
	ReleasePRURL    string `json:"release_pr_url,omitempty"`
	ReleaseRunID    string `json:"release_run_id,omitempty"`
	ReleaseRunURL   string `json:"release_run_url,omitempty"`
	ReleaseTag      string `json:"release_tag,omitempty"`
	Detail          string `json:"detail,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
}

// closeoutOf maps an epic closeout onto its surfaced form; nil stays nil.
func closeoutOf(c *model.EpicCloseout) *Closeout {
	if c == nil {
		return nil
	}
	out := NewCloseout(*c)
	return &out
}

// NewCloseout maps an epic closeout onto its surfaced form.
func NewCloseout(c model.EpicCloseout) Closeout {
	return Closeout{
		Stage:           string(c.Stage),
		PRNumber:        c.PRNumber,
		PRURL:           c.PRURL,
		PRCI:            c.PRCI,
		MergeSHA:        c.MergeSHA,
		ReleaseMode:     c.ReleaseMode,
		ReleasePRMerge:  c.ReleasePRMerge,
		ReleasePRNumber: c.ReleasePRNumber,
		ReleasePRURL:    c.ReleasePRURL,
		ReleaseRunID:    c.ReleaseRunID,
		ReleaseRunURL:   c.ReleaseRunURL,
		ReleaseTag:      c.ReleaseTag,
		Detail:          c.Detail,
		UpdatedAt:       c.UpdatedAt,
	}
}

// DeployAuth is the surfaced part of a repository's blanket deploy
// authorization: an active grant, or a deploy hold with or without one. The standalone `drain status`
// and `status` JSON carry it as deploy_auth; hub mode surfaces the hub's own
// HubDeployAuthStatus.
type DeployAuth struct {
	GrantID    string `json:"grant_id,omitempty"`
	GrantedBy  string `json:"granted_by,omitempty"`
	GrantedAt  string `json:"granted_at,omitempty"`
	ExpiresAt  string `json:"expires_at,omitempty"`
	NoExpiry   bool   `json:"no_expiry,omitempty"`
	Note       string `json:"note,omitempty"`
	Active     bool   `json:"active"`
	Effective  bool   `json:"effective"`
	Status     string `json:"status"`
	DeployHold bool   `json:"deploy_hold,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
}

// NewDeployAuth maps a folded grant onto its surfaced form as of now, with
// the repository's deploy hold (always false in standalone mode). It returns
// nil when the grant is inactive and the repository is not held; a hold with
// no active grant is still surfaced (without grant fields).
func NewDeployAuth(d *model.DeployAuth, now time.Time, hold bool, holdReason string) *DeployAuth {
	active := d.ActiveAt(now)
	if !active && !hold {
		return nil
	}
	out := &DeployAuth{
		Active: active, Effective: active && !hold, Status: d.StatusAt(now),
		DeployHold: hold, HoldReason: holdReason,
	}
	if active {
		out.GrantID, out.GrantedBy, out.GrantedAt, out.ExpiresAt = d.GrantID, d.GrantedBy, d.GrantedAt, d.ExpiresAt
		out.NoExpiry, out.Note = d.NoExpiry, d.Note
	}
	return out
}

// Blocker is an unfinished blocker: from outside a drain's scope (Outside, no
// Title) or of the drain's own epic (WaitingOn, with its Title).
type Blocker struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Priority int    `json:"priority"`
	Title    string `json:"title,omitempty"`
}

// Measure measures every drain in entries, ranks them by their bead's fresh bd
// priority (ties keep the order of entries) and returns the Report. A tracker
// failure returns an error naming the entry, never a partial Report; one that
// could not reach the tracker says the tracker is unreachable.
//
// The trees of every epic drain come from ONE FocusTree call, read before
// anything else and split per drain in memory, so the number of tracker
// listings does not grow with the number of drains or the size of their trees
// and a tracker that is down fails the first read rather than part-way through.
// What remains per drain is a `bd show` of its bead and of each blocker outside
// its tree.
func Measure(entries []drains.Entry, mode string, client beads.Client) (Report, error) {
	trees, err := readTrees(entries, client)
	if err != nil {
		return Report{}, err
	}
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		measured, err := measureEntry(e, client, trees)
		if err != nil {
			return Report{}, err
		}
		out = append(out, measured)
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return a.Priority - b.Priority })
	for i := range out {
		out[i].Rank = i + 1
	}
	return Report{Schema: Schema, Mode: mode, Entries: out}, nil
}

// readTrees reads the trees of every epic drain in entries with one FocusTree
// call and indexes them by parent. With no epic drain it reads nothing.
func readTrees(entries []drains.Entry, client beads.Client) (beads.ChildIndex, error) {
	var roots []string
	for _, e := range entries {
		if e.Kind != drains.KindBead {
			roots = append(roots, e.ID)
		}
	}
	if len(roots) == 0 {
		return beads.ChildIndex{}, nil
	}
	tree, err := client.FocusTree(roots)
	if err != nil {
		return nil, readFailure(err, "drain status %s: read the drain trees", strings.Join(roots, ", "))
	}
	return beads.IndexChildren(tree), nil
}

// readFailure wraps a failed tracker read as a scheduler error. A failure that
// never reached the tracker or broke in transit (beads.ErrUnreachable,
// beads.ErrTransport) leads with the tracker being unreachable, so a down
// tracker reads as that, not as a fault of the drain.
func readFailure(err error, format string, a ...any) error {
	if errors.Is(err, beads.ErrUnreachable) || errors.Is(err, beads.ErrTransport) {
		format = "tracker unreachable, no drain measured (retry once bd reaches its server): " + format
	}
	return errs.Wrap(errs.KindScheduler, err, format, a...)
}

func measureEntry(e drains.Entry, client beads.Client, trees beads.ChildIndex) (Entry, error) {
	root, err := client.Show(e.ID)
	if err != nil {
		return Entry{}, readFailure(err, "drain status %s: read the drain bead", e.ID)
	}
	entry := Entry{
		ID:         e.ID,
		Kind:       string(e.Kind),
		Title:      root.Title,
		Status:     root.Status,
		Priority:   priorityOf(root),
		Note:       e.Note,
		Blocked:    []string{},
		NeedsHuman: []string{},
		NoAuto:     []string{},
		PulledIn:   []string{},
		Outside:    []Blocker{},
		Closeout:   closeoutOf(e.Closeout),
	}
	if e.Kind == drains.KindBead {
		err = measureBead(&entry, root, client)
	} else {
		if e.MaxPriority != nil {
			ceiling := *e.MaxPriority
			entry.MaxPriority = &ceiling
		}
		err = measureEpic(&entry, root, trees.Subtree(e.ID), client)
	}
	if err != nil {
		return Entry{}, readFailure(err, "drain status %s", e.ID)
	}
	// A drain with a closeout in flight is not finished: its PR and release remain.
	entry.Done = entry.Total == entry.Closed && entry.Closeout == nil
	return entry, nil
}

// measureBead measures a one-bead drain: the scope is the bead itself, and
// every blocker of it is from outside.
func measureBead(entry *Entry, root beads.Record, client beads.Client) error {
	entry.Total = 1
	if root.Status == beads.StatusClosed {
		entry.Closed = 1
	} else {
		if root.Status == beads.StatusBlocked {
			entry.Blocked = append(entry.Blocked, root.ID)
		}
		if slices.Contains(root.Labels, labelNeedsHuman) {
			entry.NeedsHuman = append(entry.NeedsHuman, root.ID)
		}
		if slices.Contains(root.Labels, labelNoAuto) {
			entry.NoAuto = append(entry.NoAuto, root.ID)
		}
	}
	shown, err := showAll(blockerIDs(root), client)
	if err != nil {
		return err
	}
	if root.Status == beads.StatusOpen && blockersClosed(root, func(id string) string { return shown[id].Status }) {
		entry.Workable = 1
	}
	entry.Outside = unfinishedBlockers(shown)
	if entry.Closed < entry.Total && entry.Workable == 0 && root.Status != beads.StatusInProgress && len(entry.Outside) == 0 {
		entry.Wedged = true
		entry.WedgedReason = wedgedReason(*entry)
	}
	return nil
}

// measureEpic measures an epic's subtree the way the retired snippet did:
// tree is every descendant at any depth, closed ones included; then one Show
// for each blocker that sits outside the subtree.
//
// Like bd ready, it does not count a bead workable while an ancestor epic (the
// drained root included) has an unfinished blocker. The root's blockers become
// entry.WaitingOn; ancestors above the root are not considered.
func measureEpic(entry *Entry, root beads.Record, tree []beads.Record, client beads.Client) error {
	inside, all := collectSubtree(tree, entry.ID)
	shown, err := showAll(outsideBlockerIDs(all, inside), client)
	if err != nil {
		return err
	}
	statusOf := func(id string) string {
		if rec, ok := inside[id]; ok {
			return rec.Status
		}
		return shown[id].Status
	}
	waiting, err := waitingOn(root, inside, client)
	if err != nil {
		return err
	}
	entry.WaitingOn = waiting
	gated := selection.GatedByAncestor(all, func(id string) bool {
		if id == entry.ID {
			return len(entry.WaitingOn) > 0
		}
		rec, ok := inside[id]
		return ok && rec.Status != beads.StatusClosed && !blockersClosed(rec, statusOf)
	})

	scope, unfinishedBeads := classifyScope(entry, all)
	postMerge := selection.PostMergeSet(entry.ID, all)
	inProgress := tallyScope(entry, scope, postMerge, gated, statusOf)
	entry.Blocked = sortedIDs(entry.Blocked)
	entry.NeedsHuman = sortedIDs(entry.NeedsHuman)
	entry.NoAuto = sortedIDs(entry.NoAuto)
	if len(entry.PostMerge) > 0 {
		entry.PostMerge = sortedIDs(entry.PostMerge)
	}
	entry.PulledIn = pulledInIDs(scope, unfinishedBeads)
	entry.Outside = unfinishedBlockers(shown)
	// A drain waiting on its own epic's blockers resumes by itself when they close.
	if entry.Total > entry.Closed && entry.Workable == 0 && inProgress == 0 && closeoutNotProgressing(entry.Closeout) && len(entry.WaitingOn) == 0 {
		entry.Wedged = true
		entry.WedgedReason = wedgedReason(*entry)
	}
	return nil
}

// waitingOn returns the unfinished blockers of the drained epic root, sorted by
// id, nil when none. A blocker inside the subtree is read from its tree record;
// any other is read fresh. A root with no blockers costs no tracker call.
func waitingOn(root beads.Record, inside map[string]beads.Record, client beads.Client) ([]Blocker, error) {
	var out []string
	recs := map[string]beads.Record{}
	for _, id := range blockerIDs(root) {
		if rec, ok := inside[id]; ok {
			recs[id] = rec
		} else {
			out = append(out, id)
		}
	}
	shown, err := showAll(out, client)
	if err != nil {
		return nil, err
	}
	maps.Copy(recs, shown)
	var waiting []Blocker
	for _, b := range unfinishedBlockers(recs) {
		b.Title = recs[b.ID].Title
		waiting = append(waiting, b)
	}
	return waiting, nil
}

// collectSubtree indexes the focus tree by id, skipping the root, blank ids and
// duplicates, and returns that index with the records in first-seen order.
func collectSubtree(tree []beads.Record, rootID string) (map[string]beads.Record, []beads.Record) {
	inside := map[string]beads.Record{}
	var all []beads.Record
	for _, rec := range tree {
		if rec.ID == "" || rec.ID == rootID {
			continue
		}
		if _, dup := inside[rec.ID]; dup {
			continue
		}
		inside[rec.ID] = rec
		all = append(all, rec)
	}
	return inside, all
}

// outsideBlockerIDs lists the blockers of the subtree records that are not
// themselves in the subtree.
func outsideBlockerIDs(all []beads.Record, inside map[string]beads.Record) []string {
	var ids []string
	for _, rec := range all {
		for _, id := range blockerIDs(rec) {
			if _, in := inside[id]; !in {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// classifyScope splits the subtree into the beads inside the priority ceiling
// (the scope) and sub-epics, which only contribute their unfinished no-auto
// ids to entry. It also returns the ids of every unfinished non-epic bead.
func classifyScope(entry *Entry, all []beads.Record) ([]beads.Record, map[string]struct{}) {
	var scope []beads.Record
	unfinishedBeads := map[string]struct{}{}
	for _, rec := range all {
		if rec.IssueType == epicType {
			if rec.Status != beads.StatusClosed && slices.Contains(rec.Labels, labelNoAuto) {
				entry.NoAuto = append(entry.NoAuto, rec.ID)
			}
			continue
		}
		if rec.Status != beads.StatusClosed {
			unfinishedBeads[rec.ID] = struct{}{}
		}
		if entry.MaxPriority == nil || priorityOf(rec) <= *entry.MaxPriority {
			scope = append(scope, rec)
		}
	}
	return scope, unfinishedBeads
}

// tallyScope counts each scope bead into entry's totals and its blocked,
// needs-human, no-auto and post-merge lists, and returns the count of
// in_progress scope beads. Unfinished PostMergeSet beads are withheld from
// Workable until the epic enters CloseoutPostMerge, and gated beads (see
// selection.GatedByAncestor) are never workable.
func tallyScope(entry *Entry, scope []beads.Record, postMerge, gated map[string]struct{}, statusOf func(string) string) int {
	integrated := entry.Closeout != nil && entry.Closeout.Stage == string(model.CloseoutPostMerge)
	inProgress := 0
	for _, rec := range scope {
		entry.Total++
		if rec.Status == beads.StatusClosed {
			entry.Closed++
			continue
		}
		_, isPostMerge := postMerge[rec.ID]
		if isPostMerge {
			entry.PostMerge = append(entry.PostMerge, rec.ID)
		}
		withheld := isPostMerge && !integrated
		_, isGated := gated[rec.ID]
		if rec.Status == beads.StatusOpen && blockersClosed(rec, statusOf) && !withheld && !isGated {
			entry.Workable++
		}
		if rec.Status == beads.StatusInProgress {
			inProgress++
		}
		if rec.Status == beads.StatusBlocked {
			entry.Blocked = append(entry.Blocked, rec.ID)
		}
		if slices.Contains(rec.Labels, labelNeedsHuman) {
			entry.NeedsHuman = append(entry.NeedsHuman, rec.ID)
		}
		if slices.Contains(rec.Labels, labelNoAuto) {
			entry.NoAuto = append(entry.NoAuto, rec.ID)
		}
	}
	return inProgress
}

// closeoutNotProgressing reports whether an epic's closeout is not actively
// moving forward on its own (absent, release-failed, or post-merge).
func closeoutNotProgressing(c *Closeout) bool {
	if c == nil {
		return true
	}
	return c.Stage == string(model.CloseoutReleaseFailed) || c.Stage == string(model.CloseoutPostMerge)
}

// FleetIdleCandidate reports whether entries could represent an idle fleet
// waiting on decisions: at least one unfinished drain exists, total Workable is
// 0, and no closeout is actively progressing on its own.
func FleetIdleCandidate(entries []Entry) bool {
	unfinished := 0
	for _, e := range entries {
		if !closeoutNotProgressing(e.Closeout) {
			return false
		}
		if e.Workable > 0 {
			return false
		}
		if !e.Done {
			unfinished++
		}
	}
	return unfinished > 0
}

// IdleWaitReasons returns the deduplicated owner-decision reasons holding an
// idle fleet, combining extraDecisions (pending worker questions, human-gated
// parks, needs-you escalations) with unfinished drains' NeedsHuman, NoAuto, and
// Blocked bead IDs. It returns nil whenever workable work exists, an active
// non-blocked run is in progress, a closeout is actively progressing, no
// unfinished drain exists, or no decision reasons apply.
func IdleWaitReasons(entries []Entry, activeInProgress bool, extraDecisions []string) []string {
	if activeInProgress || !FleetIdleCandidate(entries) {
		return nil
	}
	var reasons []string
	seenText := map[string]bool{}
	addReason := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seenText[s] {
			return
		}
		seenText[s] = true
		reasons = append(reasons, s)
	}
	for _, d := range extraDecisions {
		addReason(d)
	}

	coveredByExtra := func(id string) bool {
		for _, d := range reasons {
			if d == id || strings.HasPrefix(d, id+":") || strings.HasPrefix(d, id+" ") {
				return true
			}
		}
		return false
	}

	seenBead := map[string]bool{}
	addBead := func(id, label string) {
		id = strings.TrimSpace(id)
		if id == "" || seenBead[id] || coveredByExtra(id) {
			return
		}
		seenBead[id] = true
		addReason(fmt.Sprintf("%s (%s)", id, label))
	}
	for _, e := range entries {
		if e.Done {
			continue
		}
		for _, id := range e.NeedsHuman {
			addBead(id, labelNeedsHuman)
		}
		for _, id := range e.NoAuto {
			addBead(id, labelNoAuto)
		}
		for _, id := range e.Blocked {
			addBead(id, "blocked")
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	return reasons
}

// wedgedReason builds a deterministic one-line summary of the held beads on a
// wedged epic drain.
func wedgedReason(e Entry) string {
	var parts []string
	if len(e.Blocked) > 0 {
		parts = append(parts, "blocked: "+strings.Join(e.Blocked, ", "))
	}
	if len(e.NeedsHuman) > 0 {
		parts = append(parts, "needs-human: "+strings.Join(e.NeedsHuman, ", "))
	}
	if len(e.NoAuto) > 0 {
		parts = append(parts, "no-auto: "+strings.Join(e.NoAuto, ", "))
	}
	if len(e.PostMerge) > 0 {
		parts = append(parts, "post-merge: "+strings.Join(e.PostMerge, ", "))
	}
	if len(e.Outside) > 0 {
		outIDs := make([]string, len(e.Outside))
		for i, o := range e.Outside {
			outIDs[i] = o.ID
		}
		parts = append(parts, "outside: "+strings.Join(outIDs, ", "))
	}
	if len(e.PulledIn) > 0 {
		parts = append(parts, "pulled-in: "+strings.Join(e.PulledIn, ", "))
	}
	if len(parts) == 0 {
		return "0 workable, 0 in_progress; remaining beads held"
	}
	return fmt.Sprintf("0 workable, 0 in_progress; remaining beads held (%s)", strings.Join(parts, "; "))
}

// pulledInIDs returns the unfinished beads that unfinished scope beads
// depend on but that sit outside the scope, sorted.
func pulledInIDs(scope []beads.Record, unfinishedBeads map[string]struct{}) []string {
	inScope := map[string]struct{}{}
	for _, rec := range scope {
		inScope[rec.ID] = struct{}{}
	}
	pulled := map[string]struct{}{}
	for _, rec := range scope {
		if rec.Status == beads.StatusClosed {
			continue
		}
		for _, id := range blockerIDs(rec) {
			_, scoped := inScope[id]
			_, unfinished := unfinishedBeads[id]
			if !scoped && unfinished {
				pulled[id] = struct{}{}
			}
		}
	}
	return sortedIDs(slices.Collect(maps.Keys(pulled)))
}

// blockerIDs returns the ids rec depends on through a blocks dependency, in
// either bd dependency shape, unique and sorted.
func blockerIDs(rec beads.Record) []string {
	var ids []string
	for _, dep := range rec.Dependencies {
		kind, id := dep.Type, dep.DependsOnID
		if kind == "" {
			kind, id = dep.DependencyType, dep.ID
		}
		if strings.ToLower(kind) == beads.BlockingDependency && id != "" {
			ids = append(ids, id)
		}
	}
	return sortedIDs(ids)
}

// blockersClosed reports whether every blocker of rec is closed; a blocker the
// measurement has no status for counts as unfinished.
func blockersClosed(rec beads.Record, statusOf func(string) string) bool {
	for _, id := range blockerIDs(rec) {
		if statusOf(id) != beads.StatusClosed {
			return false
		}
	}
	return true
}

// showAll reads each distinct id once, fresh.
func showAll(ids []string, client beads.Client) (map[string]beads.Record, error) {
	shown := map[string]beads.Record{}
	for _, id := range sortedIDs(ids) {
		rec, err := client.Show(id)
		if err != nil {
			return nil, err
		}
		shown[id] = rec
	}
	return shown, nil
}

// unfinishedBlockers lists the not-closed records, sorted by id.
func unfinishedBlockers(shown map[string]beads.Record) []Blocker {
	out := []Blocker{}
	for _, id := range slices.Sorted(maps.Keys(shown)) {
		if rec := shown[id]; rec.Status != beads.StatusClosed {
			out = append(out, Blocker{ID: id, Status: rec.Status, Priority: priorityOf(rec)})
		}
	}
	return out
}

// sortedIDs returns ids sorted, without repeats, and never nil.
func sortedIDs(ids []string) []string {
	out := slices.Clone(ids)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func priorityOf(rec beads.Record) int {
	if rec.Priority == nil {
		return unsetPriority
	}
	return *rec.Priority
}
