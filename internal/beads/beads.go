// Package beads is the `bd` adapter — the only work-management system the
// scheduler talks to.
//
// There is DELIBERATELY no second queue, no local backlog file, no cache of
// "what I was going to work on next": the tracker IS the queue, and a tick
// re-asks it.
//
// The FakeBeads double lives in fake.go.
package beads

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

// Bin is the `bd` executable name every argv below starts with.
const Bin = "bd"

// BlockingDependency is the dependency type value that actually holds a bead
// up. `bd show --json` lists a bead's own dependencies with the relationship
// in dependency_type, and `bd list --json` in type; only "blocks" stops
// work — the softer kinds (related, parent-child, discovered-from) are
// CONTEXT, not a gate. Treating them as blockers would park half the backlog.
const BlockingDependency = "blocks"

// parentChildDependency is the dependency type that ties a child to its parent
// epic, the only edge FocusTree walks down.
const parentChildDependency = "parent-child"

// CausedByDependency is the non-blocking dependency type linking a defect or
// follow-up bead back to the epic or bead that caused it.
const CausedByDependency = "caused-by"

// DiscoveredFromDependency is the non-blocking dependency type linking a bead
// to the parent it was discovered from (a detached follow-up chore).
const DiscoveredFromDependency = "discovered-from"

// The four `bd` status values this package reads or writes. Named for the
// same reason Bin and BlockingDependency are: SatisfiedStatuses,
// WorkableStatuses, Release, Block, and Fake's status transitions all have
// to agree on these strings, and a bare literal at each site is how they'd
// silently drift apart from each other instead.
const (
	StatusOpen       = "open"
	StatusInProgress = "in_progress"
	StatusBlocked    = "blocked"
	StatusClosed     = "closed"
)

// ErrTransport marks a bd failure whose output names a tracker transport
// error (or a command killed at its timeout): the write may have landed.
var ErrTransport = errors.New("tracker transport error")

// ErrUnreachable marks a bd failure that never reached the tracker: bd could
// not open its database because the Dolt server refused or did not answer the
// connection ("Dolt server unreachable", "connection refused"). Nothing was
// read or written, so it is not ErrTransport (whose write may have landed); a
// read path matches it to say the tracker is down rather than report a fault
// of what it was reading.
var ErrUnreachable = errors.New("tracker unreachable")

// ErrNotFound marks a bead bd reports does not exist, as for a burned wisp:
// (*CLI).Show and ShowBounded match it when bd show returns an empty result
// or fails saying no issue was found. It is never a transport or other read
// failure, so a caller can tell a missing bead from a tracker that could not
// be read.
//
// Tests reproduce a missing bead by putting an error that wraps it,
// fmt.Errorf("%s: %w", id, beads.ErrNotFound), in Fake.ShowErrors.
var ErrNotFound = errors.New("bead not found")

// ErrClaimAdopted marks a transport-errored claim the re-read shows
// in_progress held by this actor: it committed and is ours.
var ErrClaimAdopted = errors.New("the claim committed despite the error and is adopted")

// claimRereadTimeout caps each command a transport-errored claim's re-read
// runs (bd show, bd config get actor, git config user.name). It sits above
// bd's own 10s read timeout, so bd reports first, and bounds the tick on a
// failing transport (as the scheduler's trackerIntervalCallTimeout does).
const claimRereadTimeout = 15 * time.Second

// SatisfiedStatuses holds the dependency statuses that no longer hold
// anything up.
var SatisfiedStatuses = map[string]struct{}{StatusClosed: {}}

// WorkableStatuses holds the statuses a bead the scheduler is holding may
// legitimately be in.
//
// "open" is a bead nobody has taken; "in_progress" is one a run holds right
// now (claim sets it). Anything else — "blocked", "in_review", whatever a
// person or a future `bd` adds — is a DECISION SOMEBODY ELSE MADE about the
// bead, and the scheduler must not overturn it by handing the bead back to
// "open". This is the complement SatisfiedStatuses does not give: "is it
// finished?" and "is it still ours to move?" are different questions, and
// reading the second as "not the first" is what silently reverts a human.
var WorkableStatuses = map[string]struct{}{StatusOpen: {}, StatusInProgress: {}}

// idShape is the one bead-id shape every caller that echoes or forwards a
// bead id checks: an ASCII letter or digit first, then letters, digits, '.',
// '_' or '-'. The alphanumeric first character is the point: an id starting
// with '-' would read as an option wherever it lands in an argv or in a
// command printed for a person to type.
var idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidID reports whether id has the bead-id shape: non-empty, alphanumeric
// first, and nothing but letters, digits, '.', '_' and '-' after it.
func ValidID(id string) bool {
	return idShape.MatchString(id)
}

// Record is one `bd` JSON record — `bd show --json`, `bd ready --json`, `bd
// list --json`, each element — decoded by encoding/json into exactly the
// fields the scheduler reads. Every other bd field is ignored.
//
// Absent and JSON-null fields decode to the zero value BY EXPLICIT CHOICE:
// an empty string, a nil Priority (no priority — selection treats it as the
// lowest, 99), nil Labels. A field of the WRONG JSON type (a string labels
// value, a fractional priority) is not coerced: it fails the decode, and the
// adapter reports the bd call as errs.ErrBeads naming the command.
//
// Dependencies carries one of TWO shapes, depending on which command produced
// the record, and Dependency decodes both. `bd show --json` lists a bead's
// dependencies as {id, dependency_type, status}, which BlockersOf reads.
// `bd list --json --limit 0` (Unfinished) already emits them as {issue_id,
// depends_on_id, type, ...} (checked on this tracker), with no extra flag,
// which BlockingEdges reads. Each shape leaves the other's fields empty, so
// neither reader sees an edge from the other shape.
//
// Description and ExternalRef are decoded for ProseBlockers; like every string
// field, absent/null is "" and a non-string value fails the decode.
//
// Metadata is the one field whose wrong shape is NOT a decode error.
type Record struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Description is the bead's free-text body; ProseBlockers reads its dependency sections.
	Description string `json:"description"`
	// ExternalRef is the bead's External field (e.g. "gh-357"); empty for none.
	ExternalRef string `json:"external_ref"`
	// Notes is the bead's free-text notes field; a fallback home for
	// `openspec=<change>` tokens when Metadata is absent.
	Notes     string   `json:"notes"`
	Status    string   `json:"status"`
	IssueType string   `json:"issue_type"`
	Priority  *int     `json:"priority"`
	Labels    []string `json:"labels"`
	CreatedAt string   `json:"created_at"`
	// ClosedAt is when the bead closed, as `bd` reports it (RFC3339); empty
	// for a bead that is not closed.
	ClosedAt     string       `json:"closed_at"`
	Parent       string       `json:"parent"`
	Dependencies []Dependency `json:"dependencies"`
	// Metadata is the bead's free-form `bd` metadata, kept raw. It is
	// NEVER a decode error: absent and JSON-null are nil (decodeRecord
	// normalises null), and any other shape is carried as-is and read
	// leniently by DeployRun.
	Metadata json.RawMessage `json:"metadata"`
}

// DeployRunKey is the metadata key Build/direct stamp on a deploy bead they
// file. It names the owning scheduler run id when LOTAN_RUN is set,
// else the goal bead id. The scheduler skips the bead only when the value
// names a run in the active-run set it passes in; a goal-bead stamp from a
// human session matches no active scheduler run, so it is no owner and the
// ordinary gates decide the bead. A human-filed deploy bead is therefore
// never owned; Build files the one it is about to run itself `no-auto` until
// its deploy run ends instead.
const DeployRunKey = "deploy_run"

// DeployRun returns the string value of Metadata's deploy_run key, or "" when
// metadata is absent, null, not a JSON object, malformed, lacks the key, or
// the value is not a string.
func (r Record) DeployRun() string { return deployRunFrom(r.Metadata) }

// Dependency is one entry of a record's "dependencies" list, in either shape
// (see Record): ID, DependencyType and Status are the `bd show --json` shape;
// IssueID (the dependent), DependsOnID (the bead it depends on) and Type are
// the `bd list --json` shape.
type Dependency struct {
	ID             string `json:"id"`
	DependencyType string `json:"dependency_type"`
	Status         string `json:"status"`
	IssueID        string `json:"issue_id"`
	DependsOnID    string `json:"depends_on_id"`
	Type           string `json:"type"`
}

// BlockingEdges maps each record's id to its unsatisfied blockers, read from
// the `bd list --json` dependency shape the unfinished listing already holds,
// so it costs no tracker call. A blocker is the depends_on_id of a dependency
// whose type is "blocks"; it counts only when that id is itself one of
// records: a blocker absent from the unfinished listing has closed and is
// SATISFIED. Blockers keep their listing order. A record with no unsatisfied
// blocker has no key, and the `bd show` shape contributes no edge.
func BlockingEdges(records []Record) map[string][]string {
	listed := make(map[string]struct{}, len(records))
	for _, record := range records {
		listed[record.ID] = struct{}{}
	}
	edges := map[string][]string{}
	for _, record := range records {
		for _, dep := range record.Dependencies {
			if strings.ToLower(dep.Type) != BlockingDependency || dep.DependsOnID == "" {
				continue
			}
			if _, ok := listed[dep.DependsOnID]; !ok {
				continue
			}
			edges[record.ID] = append(edges[record.ID], dep.DependsOnID)
		}
	}
	return edges
}

// BlockersOf returns the ids of record's unsatisfied blocking dependencies —
// the ones a `bd show --json` record lists under "dependencies" with
// dependency_type "blocks" and a status not yet SatisfiedStatuses. A
// dependency with an empty id is skipped. The return is always a non-nil,
// possibly-empty slice.
func BlockersOf(record Record) []string {
	out := []string{}
	for _, dep := range record.Dependencies {
		if strings.ToLower(dep.DependencyType) != BlockingDependency {
			continue
		}
		if _, satisfied := SatisfiedStatuses[strings.ToLower(dep.Status)]; satisfied {
			continue
		}
		if dep.ID == "" {
			continue
		}
		out = append(out, dep.ID)
	}
	return out
}

// CausedByIDs returns the target ids of record's non-blocking "caused-by"
// dependencies, supporting both the `bd list --json` shape (Type / DependsOnID)
// and the `bd show --json` shape (DependencyType / ID).
func CausedByIDs(rec Record) []string {
	out := []string{}
	for _, dep := range rec.Dependencies {
		switch {
		case strings.ToLower(dep.Type) == CausedByDependency && dep.DependsOnID != "":
			out = append(out, dep.DependsOnID)
		case strings.ToLower(dep.DependencyType) == CausedByDependency && dep.ID != "":
			out = append(out, dep.ID)
		}
	}
	return out
}

// Client is the surface the scheduler calls.
type Client interface {
	SetMetadata(beadID string, metadata json.RawMessage) error
	Ready() ([]Record, error)
	Show(beadID string) (Record, error)
	ShowBounded(beadID string) (Record, error)
	Blockers(beadID string) ([]string, error)
	Unfinished() ([]Record, error)
	FocusTree(roots []string) ([]Record, error)
	ClosedSince(since time.Time, labels []string) (int, error)
	ResearchGoals() (map[string]string, error)
	Subtree(root string) ([]Record, error)
	Children(beadID string) ([]Record, error)
	Claim(beadID string) error
	Release(beadID, reason string) error
	Block(beadID, reason string) error
	Close(beadID, reason string) error
	Note(beadID, text string) error
	AddLabel(beadID, label string) error
	RemoveLabel(beadID, label string) error
	Comment(beadID, text string) error
	StatusOf(beadID string) (string, error)
	// DetachChildToDiscoveredFrom converts childID's parent-child edge to
	// parentID into a non-blocking discovered-from edge, so parentID can close
	// without waiting on childID.
	DetachChildToDiscoveredFrom(childID, parentID string) error
}

var _ Client = (*CLI)(nil)

// CLI is the real Client: it shells out to `bd` through a process.Runner.
type CLI struct {
	runner process.Runner
	cwd    string
}

// NewCLI builds a CLI. A nil runner means process.Default. An empty cwd means the parent's own working
// directory.
func NewCLI(runner process.Runner, cwd string) *CLI {
	if runner == nil {
		runner = process.Default
	}
	return &CLI{runner: runner, cwd: cwd}
}

// NewCLIWithDir builds a CLI whose bd invocations run in trackerDir, the
// directory holding the bd workspace (.beads/): the checkout in committed mode,
// ~/.lotan/repos/<key>/tracker in stealth mode (assetroots.Roots.TrackerDir).
func NewCLIWithDir(runner process.Runner, trackerDir string) *CLI {
	return NewCLI(runner, trackerDir)
}

// Ready returns unblocked, undeferred beads — `bd`'s own view of what is
// workable.
//
// --limit 0 is LOAD-BEARING: `bd ready` defaults to 100, and this is the
// query that decides what may be SELECTED. A bead past the cut is not
// skipped with a reason — it never reaches the candidate pool at all, so the
// tick's skip-reason breakdown cannot account for it and the queue is short
// with nothing saying why. Under focus that reads as an epic permanently at
// 0 workable now.
func (c *CLI) Ready() ([]Record, error) {
	return c.json(beadArgv("ready", []string{"--json", "--limit", "0"}))
}

// Show returns the one record `bd show` reports for beadID. An empty result
// is reported as errs.ErrBeads ("<id>: not found"). A missing bead (an empty
// result, or a bd failure saying no issue was found, unless it classifies as
// transport) also matches ErrNotFound.
func (c *CLI) Show(beadID string) (Record, error) { return c.showWithin(beadID, 0) }

// ShowBounded is Show with each command capped at claimRereadTimeout: the
// read a claim whose outcome is unknown is settled by, which must not hold
// the tick for the default timeout on a failing transport.
func (c *CLI) ShowBounded(beadID string) (Record, error) {
	return c.showWithin(beadID, claimRereadTimeout)
}

func (c *CLI) showWithin(beadID string, timeout time.Duration) (Record, error) {
	records, err := c.classifiedJSONWithin(beadArgv("show", []string{"--json"}, beadID), timeout, true)
	if err != nil {
		return Record{}, err
	}
	if len(records) == 0 {
		return Record{}, &notFoundError{err: errs.Beadsf("%s: not found", beadID)}
	}
	return records[0], nil
}

// Blockers returns the open beads that must close before beadID may be
// worked.
//
// `bd ready` applies this itself, which is why the spawn path never needs it
// — but a run already in a pane outlives that check. A dependency added
// after the claim (or a blocker reopened) is invisible to everything else
// the scheduler polls, so it asks directly. Reads them out of ONE `bd show`
// — the tick asks this of every live run every time, so it must not fan out
// into several subprocesses.
func (c *CLI) Blockers(beadID string) ([]string, error) {
	record, err := c.Show(beadID)
	if err != nil {
		return nil, err
	}
	return BlockersOf(record), nil
}

// Unfinished returns every bead `bd` does not consider finished, each with
// its "parent".
//
// --limit 0 because `bd list` defaults to 50, and a truncated listing is
// worse than a failed one here: the beads past the cut are simply invisible,
// so a drain would report itself complete with work left under its epic.
// Closed beads are excluded by `bd list`'s own default, which is what lets
// Subtree answer "is there anything left?" as well as "what counts as this
// epic?".
func (c *CLI) Unfinished() ([]Record, error) {
	return c.json(beadArgv("list", []string{"--json", "--limit", "0"}))
}

// FocusTree returns each root's own record (when bd knows it, any status)
// followed by every descendant of every root at any depth, closed ones
// included, each with its "parent". This is what the console's drain progress
// and `shachar drain status` are counted from. A failing call fails the whole read (no partial tree).
//
// The number of bd calls is fixed, never a function of the number of roots,
// of nodes or of the depth of the trees: ONE `bd list --all --format` of the
// tracker's parent-child edges (two ids a line, about 1.7 MB and 10 s on a
// ~39k-bead server-mode tracker), walked down from the roots in memory, then
// ONE `bd list --json --all --id=` for the full records of every node found
// (split only past focusTreeBatch ids). bd 1.2.2 has no recursive or
// multi-parent descendant query: `--parent` takes one id, so the per-node
// `bd list --all --parent` walk this replaced cost 2-4 s per node, and one
// `bd list --json --all` of the whole tracker (~350 MB) overflows the
// runner's capture cap. The edge listing's template runs once per dependency
// edge, which is why it carries ids only and the records come from the
// second listing.
func (c *CLI) FocusTree(roots []string) ([]Record, error) {
	ids := uniqueIDs(roots)
	if len(ids) == 0 {
		return []Record{}, nil
	}
	children, err := c.parentEdges()
	if err != nil {
		return nil, err
	}
	parents, order := descendants(children, ids)
	listing := make([]Record, 0, len(order))
	for batch := range slices.Chunk(order, focusTreeBatch) {
		records, err := c.json(beadArgv("list", []string{"--json", "--limit", "0", "--all", "--id=" + strings.Join(batch, ",")}))
		if err != nil {
			return nil, err
		}
		for _, rec := range records {
			if parent, ok := parents[rec.ID]; ok {
				rec.Parent = parent
			}
			listing = append(listing, rec)
		}
	}
	return FocusTreeOf(listing, ids), nil
}

// focusTreeBatch is the most ids one FocusTree record listing carries, which
// keeps the --id= argument well inside the kernel's per-argument limit
// (128 KiB).
const focusTreeBatch = 500

// parentEdgesFormat is the Go template `bd list --format` runs once per
// dependency edge of every listed bead: it prints "<child> <parent>" for a
// parent-child edge and nothing for any other.
const parentEdgesFormat = `{{if eq .Type "` + parentChildDependency + `"}}{{.IssueID}} {{.DependsOnID}}{{end}}`

// parentEdges maps every parent in the tracker, any status, to the ids of its
// direct children, from one `bd list --all --format` of the parent-child
// edges. Blank lines (bd ends every edge's output with one) are skipped; any
// other line that is not exactly two ids is refused, as a malformed listing
// is everywhere, rather than read as "no children".
func (c *CLI) parentEdges() (map[string][]string, error) {
	args := beadArgv("list", []string{"--limit", "0", "--all", "--format", parentEdgesFormat})
	text, err := c.text(args)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		switch len(fields) {
		case 0:
		case 2:
			out[fields[1]] = append(out[fields[1]], fields[0])
		default:
			return nil, errs.Beadsf("bd %s printed a line that is not a child and a parent: %q",
				strings.Join(args.words, " "), term.Head(line, rawOutputCap))
		}
	}
	return out, nil
}

// descendants walks children down from roots, breadth-first, and returns
// every node reached: the parent each descendant was found under, and every
// id (roots first) in that order. An id is visited once, so a parent cycle
// ends the walk.
func descendants(children map[string][]string, roots []string) (parents map[string]string, order []string) {
	parents = map[string]string{}
	seen := map[string]struct{}{}
	for _, id := range roots {
		seen[id] = struct{}{}
	}
	order = slices.Clone(roots)
	for i := 0; i < len(order); i++ {
		parent := order[i]
		for _, id := range children[parent] {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			parents[id] = parent
			order = append(order, id)
		}
	}
	return parents, order
}

// FocusTreeOf is FocusTree's walk over a listing that holds every bead, closed
// ones included: each root's own record found in listing, in roots order, then
// every descendant of each root, breadth-first, each record once however many
// roots reach it. Empty and repeated roots are dropped. Like SubtreeOf it is a
// free function: CLI.FocusTree orders what it read through it, and the Fake
// drives the same walk from its own listing. The walk's seen-set ends a parent
// cycle.
func FocusTreeOf(listing []Record, roots []string) []Record {
	ids := uniqueIDs(roots)
	out := []Record{}
	seen := map[string]struct{}{}
	for _, id := range ids {
		seen[id] = struct{}{}
	}
	for _, id := range ids {
		if i := slices.IndexFunc(listing, func(r Record) bool { return r.ID == id }); i >= 0 {
			out = append(out, listing[i])
		}
	}
	index := IndexChildren(listing)
	for _, id := range ids {
		for _, rec := range index.Subtree(id) {
			if _, dup := seen[rec.ID]; dup {
				continue
			}
			seen[rec.ID] = struct{}{}
			out = append(out, rec)
		}
	}
	return out
}

// uniqueIDs drops empty ids and repeats from roots, keeping first-occurrence
// order.
func uniqueIDs(roots []string) []string {
	var ids []string
	for _, id := range roots {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// ClosedSince counts the beads closed at or after since that carry ANY of
// labels, matched exactly and case-sensitively the way bd matches them, via
// `bd count`, so no record is transferred. With no non-empty label it answers
// 0 without calling bd (an unfiltered count would count every domain).
func (c *CLI) ClosedSince(since time.Time, labels []string) (int, error) {
	flags := []string{"--json", "--status", StatusClosed, "--closed-after", closedAfterArg(since)}
	n := 0
	for _, l := range labels {
		if l != "" {
			flags = append(flags, "--label-any="+l)
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	args := beadArgv("count", flags)
	text, err := c.text(args)
	if err != nil {
		return 0, err
	}
	raw := strings.TrimSpace(text)
	var parsed struct {
		Count *int `json:"count"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &parsed) != nil || parsed.Count == nil || *parsed.Count < 0 {
		return 0, jsonError(args.words, raw)
	}
	return *parsed.Count, nil
}

// closedAfterArg renders the --closed-after bound for since. Measured: bd's
// --closed-after is STRICTLY after, at whole-second precision (tevel-mol-ixnowz,
// closed 19:35:17Z, is counted for 19:35:16Z and not for 19:35:17Z). So the
// bound is since ceiled to the second, minus one second, which makes bd's
// strict comparison the console's inclusive `closed_at >= since`.
func closedAfterArg(since time.Time) string {
	s := since.Truncate(time.Second)
	if s.Before(since) {
		s = s.Add(time.Second)
	}
	return s.Add(-time.Second).UTC().Format(time.RFC3339)
}

// ResearchGoalMetadataKey is the Research root metadata key naming the goal
// bead the root plans for.
const ResearchGoalMetadataKey = "goal_bead"

// ResearchWorkflowMetadataField is the metadata filter that selects Research
// roots: research_lifecycle.py's `start` stamps a root with workflow=research
// and its goal_bead.
const ResearchWorkflowMetadataField = "workflow=research"

// ResearchGoals maps the goal bead of every Research root, open or closed, to
// the root's id. An abandoned root stays open and a published root is closed;
// either makes its goal bead ineligible for a new research request.
//
// The listing is held to the shape rules every other listing is (json): a
// scalar, malformed or mistyped record is refused, not read as no roots.
func (c *CLI) ResearchGoals() (map[string]string, error) {
	args := beadArgv("list", []string{"--json", "--limit", "0", "--all",
		"--has-metadata-key", ResearchGoalMetadataKey,
		"--metadata-field", ResearchWorkflowMetadataField})
	text, err := c.text(args)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(text)
	if raw == "" {
		return map[string]string{}, nil
	}
	var parsed json.RawMessage
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, jsonError(args.words, raw)
	}
	if _, err := recordsFrom(args.words, parsed, raw); err != nil {
		return nil, err
	}
	return researchGoalsFrom(parsed), nil
}

// researchGoalsFrom maps a listing recordsFrom already accepted (one object or
// an array) to goal bead -> root id. A root whose goal_bead is absent, empty or
// not a string names no goal and is skipped; two roots naming one goal keep the
// first listed. Non-object array elements are dropped, as recordsFrom drops
// them.
func researchGoalsFrom(parsed json.RawMessage) map[string]string {
	objects := []json.RawMessage{parsed}
	if firstByte(parsed) == '[' {
		objects = nil
		_ = json.Unmarshal(parsed, &objects) // recordsFrom already decoded this array
	}
	goals := map[string]string{}
	for _, object := range objects {
		id, goal := researchRootGoal(object)
		if _, seen := goals[goal]; id != "" && goal != "" && !seen {
			goals[goal] = id
		}
	}
	return goals
}

// researchRootGoal reads one listed root's id and trimmed goal_bead; either is
// "" when the object does not carry it as a string.
func researchRootGoal(object json.RawMessage) (id, goal string) {
	var root struct {
		ID       string         `json:"id"`
		Metadata map[string]any `json:"metadata"`
	}
	if firstByte(object) != '{' || json.Unmarshal(object, &root) != nil {
		return "", ""
	}
	goal, _ = root.Metadata[ResearchGoalMetadataKey].(string)
	return root.ID, strings.TrimSpace(goal)
}

// Subtree returns every unfinished descendant of root, at any depth.
//
// Resolved from the tracker rather than read off `bd ready`, because the two
// disagree in exactly the case focus exists for. `bd ready --json` carries a
// "parent" only on the beads that have one, and an epic with unfinished
// children is not itself ready — so an epic's grandchildren, whose
// intermediate sub-epic is absent from the ready batch, cannot be recognised
// as members from that batch alone.
//
// ONE query (Unfinished), then a walk in memory via SubtreeOf — not one `bd
// list --parent` per node. Per-node querying cost ~1.4s each against this
// database: a twenty-bead epic would then have spent a whole poll interval deciding what
// it was allowed to work.
func (c *CLI) Subtree(root string) ([]Record, error) {
	unfinished, err := c.Unfinished()
	if err != nil {
		return nil, err
	}
	return SubtreeOf(unfinished, root), nil
}

// Children returns beadID's unfinished direct children, read fresh from bd
// (`bd list --parent=<id>`, ONE level), each with its parent stamped. It is
// the per-epic re-read the epic close engine makes just before closing, so a
// child reparented under the epic after the tick's listing was taken still
// keeps it open. --limit 0 for the same reason as Unfinished: a truncated
// answer would read as "nothing left". Closed beads, records with no id and
// the epic itself are dropped whatever bd's own default returns.
func (c *CLI) Children(beadID string) ([]Record, error) {
	if strings.TrimSpace(beadID) == "" {
		return nil, errs.Beadsf("children: empty bead id")
	}
	listed, err := c.json(beadArgv("list", []string{"--json", "--limit", "0", "--parent=" + beadID}))
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(listed))
	for _, rec := range listed {
		if rec.ID == "" || rec.ID == beadID || strings.EqualFold(strings.TrimSpace(rec.Status), StatusClosed) {
			continue
		}
		if rec.Parent == "" {
			rec.Parent = beadID
		}
		out = append(out, rec)
	}
	return out, nil
}

// Lister is the one method of Client a Listing needs.
type Lister interface {
	Unfinished() ([]Record, error)
}

// Listing fetches the tracker's unfinished listing at most once, on first
// Get, and replays that result (records or error) on every later Get. A
// command or tick that resolves several subtrees shares one Listing and walks
// each in memory with SubtreeOf, rather than paying one full `bd list` per
// Subtree call. Not safe for concurrent use.
type Listing struct {
	client  Lister
	done    bool
	records []Record
	err     error
}

// NewListing returns a Listing that lists through client on first use.
func NewListing(client Lister) *Listing {
	return &Listing{client: client}
}

// Get returns the listing, calling Unfinished only the first time.
func (l *Listing) Get() ([]Record, error) {
	if !l.done {
		l.records, l.err = l.client.Unfinished()
		l.done = true
	}
	return l.records, l.err
}

// SubtreeOf walks unfinished breadth-first from root and returns every
// descendant reached, however deep. EXTRACTED as a free function on purpose:
// both CLI.Subtree and Fake.Subtree call this function so the fake drives
// the REAL walk from its own listing. Deliberately delegated rather than
// reimplemented: a fake with its own traversal would leave the production
// one — the part that actually has to handle depth and parent cycles —
// exercised by nothing that ticks.
//
// The walk is breadth-first WITH A SEEN-SET, so a parent cycle somebody
// managed to create terminates instead of hanging the tick.
func SubtreeOf(unfinished []Record, root string) []Record {
	return IndexChildren(unfinished).Subtree(root)
}

// ChildIndex groups records by Parent, each group in listing order. Build it
// once with IndexChildren to walk many roots of one listing: SubtreeOf
// rebuilds it on every call.
//
// It is a PLAIN Go map: it is only ever LOOKED UP by key, never ranged — the
// order Subtree returns comes from its queue and the per-parent slices, not
// from iterating this map.
type ChildIndex map[string][]Record

// IndexChildren groups records by Parent.
func IndexChildren(records []Record) ChildIndex {
	byParent := ChildIndex{}
	for _, record := range records {
		byParent[record.Parent] = append(byParent[record.Parent], record)
	}
	return byParent
}

// Subtree is SubtreeOf's walk over this index: every descendant of root
// reached breadth-first, however deep, with a seen-set so a parent cycle
// terminates.
func (byParent ChildIndex) Subtree(root string) []Record {
	seen := map[string]struct{}{root: {}}
	found := []Record{}
	queue := []string{root}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, record := range byParent[current] {
			id := record.ID
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			found = append(found, record)
			queue = append(queue, id)
		}
	}
	return found
}

// Claim atomically takes beadID. Idempotent when we already hold it. A
// transport-class failure is re-read (claimOutcome). Every returned error
// then matches ErrTransport, and one that landed for this actor also
// matches ErrClaimAdopted. Nothing is ever released here. The argv
// deliberately carries no --actor: the re-read's actor only decides same-tick adoption, and the
// scheduler's retry of an unresolved claim lets bd's own idempotent claim
// settle ownership.
func (c *CLI) Claim(beadID string) error {
	_, err := c.text(beadArgv("update", []string{"--claim"}, beadID))
	if err == nil || !errors.Is(err, ErrTransport) {
		return err
	}
	return c.claimOutcome(beadID, err)
}

// claimOutcome re-reads beadID after a transport-errored claim and folds
// what it finds into the returned error; failed is always wrapped so the
// result still matches ErrTransport.
func (c *CLI) claimOutcome(beadID string, failed error) error {
	status, assignee, rerr := c.holder(beadID)
	if rerr != nil {
		return fmt.Errorf("%w; claim outcome unknown, re-read failed: %v", failed, rerr)
	}
	if status != StatusInProgress {
		return fmt.Errorf("%w; re-read shows %s %s: the claim did not land", failed, beadID, status)
	}
	actor := c.actor()
	if actor == "" {
		return fmt.Errorf("%w; re-read shows %s in_progress held by %q but this actor could not be resolved: outcome unknown", failed, beadID, assignee)
	}
	if assignee != actor {
		return fmt.Errorf("%w; re-read shows %s in_progress held by %q, not this actor %q: left alone", failed, beadID, assignee, actor)
	}
	return fmt.Errorf("%w; re-read shows %s in_progress held by %q: %w", failed, beadID, actor, ErrClaimAdopted)
}

// holder reads beadID's status and assignee with one bounded `bd show`.
func (c *CLI) holder(beadID string) (status, assignee string, err error) {
	out, err := c.textWithin(beadArgv("show", []string{"--json"}, beadID), claimRereadTimeout)
	if err != nil {
		return "", "", err
	}
	body := strings.TrimSpace(out)
	if strings.HasPrefix(body, "{") {
		body = "[" + body + "]"
	}
	var rows []struct {
		Status   string          `json:"status"`
		Assignee json.RawMessage `json:"assignee"`
	}
	if jerr := json.Unmarshal([]byte(body), &rows); jerr != nil || len(rows) == 0 {
		return "", "", errs.Beadsf("%s: claim re-read returned unparseable output", beadID)
	}
	var a string
	_ = json.Unmarshal(rows[0].Assignee, &a)
	return rows[0].Status, strings.TrimSpace(a), nil
}

// actor is bd's default actor, resolved in bd's own order: its configured
// actor, $BEADS_ACTOR, git's user.name, $USER. Empty when none resolves.
// A failed (or unparseable) `bd config get actor` resolves nothing rather
// than falling through: a transport outage fails it together with the claim,
// and a fallback name is not one bd is known to have used. Only a read that
// succeeds with an empty value falls through.
func (c *CLI) actor() string {
	out, err := c.textWithin(beadArgv("config", []string{"get", "actor", "--json"}), claimRereadTimeout)
	if err != nil {
		return ""
	}
	var cfg struct {
		Value string `json:"value"`
	}
	if json.Unmarshal([]byte(out), &cfg) != nil {
		return ""
	}
	if v := strings.TrimSpace(cfg.Value); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("BEADS_ACTOR")); v != "" {
		return v
	}
	if res, err := c.runner.Run([]string{"git", "config", "user.name"}, process.Options{Cwd: c.cwd, Timeout: claimRereadTimeout}); err == nil {
		if v := strings.TrimSpace(res.Stdout); v != "" {
			return v
		}
	}
	return strings.TrimSpace(os.Getenv("USER"))
}

// Release hands beadID back so another tick (or a human) can take it. When
// reason is non-empty it is noted FIRST, so a bead that leaves the queue is
// never sitting there without the explanation of why. The assignee is cleared
// so a released bead never keeps a stale holder.
func (c *CLI) Release(beadID, reason string) error {
	if reason != "" {
		if err := c.Note(beadID, reason); err != nil {
			return err
		}
	}
	_, err := c.text(beadArgv("update", []string{"--status", StatusOpen, "--assignee", ""}, beadID))
	return err
}

// Block takes beadID out of the queue with reason recorded on it.
//
// The circuit breaker's other half: Release hands a bead back to "open" so
// the fleet retries it; this one says the retrying is over. "blocked" is a
// real `bd` status and selection's allowed statuses are ("open",), so a
// blocked bead leaves the pool with no extra selection rule — which is why
// this is a STATUS CHANGE and not a label.
//
// The note goes FIRST, exactly as in Release, so a bead that leaves the
// queue is never sitting there without the explanation of why.
func (c *CLI) Block(beadID, reason string) error {
	if reason != "" {
		if err := c.Note(beadID, reason); err != nil {
			return err
		}
	}
	_, err := c.text(beadArgv("update", []string{"--status", StatusBlocked, "--assignee", ""}, beadID))
	return err
}

// Close closes beadID with reason recorded as bd's close reason
// (bd close --reason <reason> -- <id>). The id is a positional after
// "--" so a hyphen-leading id never reaches bd's flag parser (same
// reasoning as Note); the reason is the value of --reason, so bd takes it
// as that flag's value whatever it begins with. A non-zero exit is an
// errs.ErrBeads error carrying bd's stderr, like every other text call.
//
// An empty or whitespace-only beadID is refused as errs.ErrBeads without
// running bd: given no id, bd closes the last touched issue instead.
func (c *CLI) Close(beadID, reason string) error {
	if strings.TrimSpace(beadID) == "" {
		return errs.Beadsf("close: empty bead id")
	}
	_, err := c.text(beadArgv("close", []string{"--reason", reason}, beadID))
	return err
}

// Note attaches text to beadID. Both are positionals, so beadArgv puts them
// after "--" even when either begins with a hyphen.
func (c *CLI) Note(beadID, text string) error {
	_, err := c.text(beadArgv("note", nil, beadID, text))
	return err
}

// AddLabel adds label to beadID (`bd label add -- <id> <label>`). "add" is
// bd's own sub-subcommand, an author-written literal, so it rides in the
// literal slot before "--"; the id and label are positionals after "--" so a
// leading hyphen never reaches bd's flag parser (same reasoning as Note).
// Adding a label the bead already carries exits 0 (bd 1.2.2), so callers may retry it.
func (c *CLI) AddLabel(beadID, label string) error {
	_, err := c.text(beadArgv("label", []string{"add"}, beadID, label))
	return err
}

// AddDep makes issueID depend on dependsOnID with edge type depType
// (`bd dep add --type=<type> -- <issue> <depends-on>`): "blocks",
// "parent-child" or the non-blocking "caused-by" and "discovered-from".
func (c *CLI) AddDep(issueID, dependsOnID, depType string) error {
	switch depType {
	case "blocks", parentChildDependency, CausedByDependency, DiscoveredFromDependency:
	default:
		return errs.Beadsf("add dep: unsupported dependency type %q", depType)
	}
	_, err := c.text(beadArgv("dep", []string{"add", "--type=" + depType}, issueID, dependsOnID))
	return err
}

// DetachChildToDiscoveredFrom converts childID's parent-child edge to parentID
// into a non-blocking discovered-from edge (`bd dep remove -- <child>
// <parent>` then `bd dep add --type=discovered-from -- <child> <parent>`), so
// the parent can close without waiting on the child. bd offers no single
// command for it, so when the add fails after the remove succeeded the
// parent-child edge is put back and the add error returned; if that restore
// fails too, the error says the child is left with neither edge.
func (c *CLI) DetachChildToDiscoveredFrom(childID, parentID string) error {
	childID, parentID = strings.TrimSpace(childID), strings.TrimSpace(parentID)
	if childID == "" || parentID == "" {
		return errs.Beadsf("detach child: empty bead id")
	}
	if childID == parentID {
		return errs.Beadsf("detach child: %s cannot be its own parent", childID)
	}
	if _, err := c.text(beadArgv("dep", []string{"remove"}, childID, parentID)); err != nil {
		return err
	}
	if err := c.AddDep(childID, parentID, DiscoveredFromDependency); err != nil {
		if restoreErr := c.AddDep(childID, parentID, parentChildDependency); restoreErr != nil {
			return errs.Wrap(errs.KindBeads, errors.Join(err, restoreErr),
				"detach child: %s left with no edge to %s: add discovered-from: %v; restore parent-child: %v", childID, parentID, err, restoreErr)
		}
		return err
	}
	return nil
}

// RemoveLabel removes label from beadID (`bd label remove -- <id> <label>`).
// "remove" is bd's own sub-subcommand literal, ahead of "--"; id and label are
// positionals after it (same reasoning as Note).
// Removing a label the bead does not carry exits 0 (bd 1.2.2), so callers may retry it.
func (c *CLI) RemoveLabel(beadID, label string) error {
	_, err := c.text(beadArgv("label", []string{"remove"}, beadID, label))
	return err
}

// Comment appends a comment to beadID (`bd comments add -- <id> <text>`).
// "add" is bd's own sub-subcommand literal, ahead of "--"; id and text are
// positionals after it, so hyphen-leading text stays text (same reasoning as
// Note).
func (c *CLI) Comment(beadID, text string) error {
	_, err := c.text(beadArgv("comments", []string{"add"}, beadID, text))
	return err
}

// StatusOf returns beadID's current status.
func (c *CLI) StatusOf(beadID string) (string, error) {
	record, err := c.Show(beadID)
	if err != nil {
		return "", err
	}
	return record.Status, nil
}

// SetMetadata replaces the bead's metadata with a JSON object.
func (c *CLI) SetMetadata(beadID string, metadata json.RawMessage) error {
	compact, err := compactMetadata(beadID, metadata)
	if err != nil {
		return err
	}
	_, err = c.text(beadArgv("update", []string{"--metadata=" + string(compact)}, beadID))
	return err
}
