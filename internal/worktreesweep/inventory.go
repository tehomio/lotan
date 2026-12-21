// inventory.go lists what the sweep may act on — registered worktrees,
// scheduler sibling dirs and the .worktrees/ goal and scratch dirs — and maps
// each to the bead and run that own it. It only reads: nothing here moves,
// saves or removes anything.

package worktreesweep

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worktrees"
)

// Candidate kinds. Hidden refs are listed elsewhere.
const (
	kindSchedulerTree = "scheduler-tree"
	kindWorkflowTree  = "workflow-tree"
	kindGoalDir       = "goal-dir"
	kindScratch       = "scratch"
	kindUnmappedDir   = "unmapped-dir"
)

// Candidate details.
const (
	detailIdentityMismatch       = "identity mismatch"
	detailUnregisteredWorktree   = "unregistered worktree"
	detailUnregisteredQuarantine = "unregistered quarantine"
	detailNoRunRecord            = "no run record"
	detailGoalScratch            = "goal scratch"
	detailSharedScratch          = "shared scratch"
)

// quarantinePrefix is the name Apply gives a tree it moved aside.
const quarantinePrefix = ".lotan-sweep-"

// cutQuarantine returns name without the quarantine prefix and whether it had
// one.
func cutQuarantine(name string) (string, bool) {
	return strings.CutPrefix(name, quarantinePrefix)
}

// goalRootName is the directory under the repo root that holds goal dirs and
// shared scratch.
const goalRootName = ".worktrees"

// candidate is one tree or directory the sweep found, with what it maps to.
// BeadID names the bead the path belongs to (for goal-dir, workflow-tree and
// goal scratch, the goal bead); RunID is the run record that named the path;
// LiveRunID is set when a live run owns the path or its bead. Head, Branch and
// Detached come from git's registration, Branch falling back to the run
// record only for a tree git lists on no branch and not as detached. Empty is
// computed for unmapped-dir only. BlocksGoal marks what the sweep reports but
// must not delete with a goal dir: a registered tree failing its identity
// check, and an unregistered worktree or quarantine dir inside a goal dir.
type candidate struct {
	Kind          string
	Path          string
	BeadID        string
	RunID         string
	Branch        string
	Head          string
	Detail        string
	Registered    bool
	Detached      bool
	LiveRunID     string
	Empty         bool
	BlocksGoal    bool
	Retired       bool
	RetiredReason string
	// RetiredAt is when the newest matching retirement happened; zero when
	// any matching retirement has no readable time.
	RetiredAt time.Time
	// LiveViaBead marks a LiveRunID that came from a live run of the same
	// bead rather than one naming this path.
	LiveViaBead bool
}

// runRecord is one run's claim on a worktree path: a live run from the board
// or an archived run's summary.json.
type runRecord struct {
	path        string // canonical; "" when the record names no path
	beadID      string
	runID       string
	branch      string
	live        bool
	retired     bool
	retiredRoot string
	generation  int
	pkgPrefix   string
	retiredAt   string
}

// inventory lists every candidate in scope, sorted by Path with no path twice.
//
// Any failure to read an input the inventory depends on fails the whole
// inventory, since an incomplete inventory would read as "nothing there". One
// unreadable summary.json is skipped.
func inventory(cfg *config.Config, st *store.Store, runner process.Runner) ([]candidate, error) {
	if runner == nil {
		runner = process.Default
	}
	registered, err := worktrees.List(cfg, runner)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	records, err := loadRunRecords(cfg, st)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	siblingRoot, err := worktrees.SiblingRoot(cfg)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	nameMatch, err := templatePattern(cfg.Worktree.NameTemplate)
	if err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}

	inv := &inventoryPass{
		repo:        cfg.RepoRoot,
		goalRoot:    canonicalPath(filepath.Join(cfg.RepoRoot, goalRootName)),
		siblingRoot: canonicalPath(siblingRoot),
		nameMatch:   nameMatch,
		records:     records,
		byPath:      map[string]*candidate{},
	}
	if err := inv.addRegistered(registered, runner); err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	if err := inv.addSiblings(); err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	if err := inv.addGoalRoot(); err != nil {
		return nil, fmt.Errorf("worktreesweep: inventory: %w", err)
	}
	return inv.result(), nil
}

// inventoryPass is one inventory's working state.
type inventoryPass struct {
	repo        string
	goalRoot    string
	siblingRoot string
	nameMatch   *regexp.Regexp
	records     []runRecord
	byPath      map[string]*candidate
}

func (p *inventoryPass) add(c candidate) {
	if _, seen := p.byPath[c.Path]; seen {
		return
	}
	p.byPath[c.Path] = &c
}

// addRegistered lists every present registered tree except the primary.
func (p *inventoryPass) addRegistered(registered []worktrees.Registered, runner process.Runner) error {
	primary := canonicalPath(p.repo)
	for _, reg := range registered {
		path, listed, err := presentRegisteredPath(reg, primary)
		if err != nil {
			return err
		}
		if !listed {
			continue
		}
		verified, err := worktrees.VerifyIdentity(runner, p.repo, path)
		if err != nil {
			return err
		}
		c := candidate{Path: path, Registered: true, Head: reg.Head, Branch: reg.Branch, Detached: reg.Detached}
		p.classifyRegistered(&c, verified)
		p.add(c)
	}
	return nil
}

// presentRegisteredPath returns reg's placed path and whether the sweep lists
// it: not bare, not prunable, not the primary checkout, and present on disk. A
// stat failure other than a missing path is an error.
func presentRegisteredPath(reg worktrees.Registered, primary string) (string, bool, error) {
	if reg.Bare || reg.Prunable {
		return "", false, nil
	}
	path := placedPath(reg.Path)
	if canonicalPath(path) == primary {
		return "", false, nil
	}
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("stat registered worktree %s: %w", path, err)
	}
	return path, true, nil
}

// quarantineMapPath is the path a quarantined tree was moved aside from, or
// path itself when its name carries no quarantine prefix.
func quarantineMapPath(path string) string {
	if base, ok := cutQuarantine(filepath.Base(path)); ok && base != "" {
		return filepath.Join(filepath.Dir(path), base)
	}
	return path
}

// classifyRegistered sets the kind, detail and owner of the registered tree c,
// given whether git still identifies it as the checkout it registered.
func (p *inventoryPass) classifyRegistered(c *candidate, verified bool) {
	// A quarantined tree maps as the path it was moved aside from.
	mapAs := quarantineMapPath(c.Path)
	goal, inGoal := p.goalOf(mapAs)
	switch {
	case !verified:
		c.Kind, c.Detail, c.BlocksGoal = kindUnmappedDir, detailIdentityMismatch, true
		c.Empty = dirEmpty(c.Path)
		if inGoal {
			c.BeadID = goal
		}
	case inGoal:
		c.Kind, c.BeadID = kindWorkflowTree, goal
		p.applyRecord(c, mapAs)
	case p.applyRecord(c, mapAs):
		c.Kind = kindSchedulerTree
	default:
		c.Kind, c.Detail = kindUnmappedDir, detailNoRunRecord
		c.Empty = dirEmpty(c.Path)
	}
}

// goalOf reports the goal bead of a direct or generation-scoped child.
func (p *inventoryPass) goalOf(path string) (string, bool) {
	parent := filepath.Dir(path)
	if filepath.Dir(parent) == p.goalRoot {
		goal := filepath.Base(parent)
		return goal, beads.ValidID(goal)
	}
	if !isGenerationDir(filepath.Base(parent)) {
		return "", false
	}
	parent = filepath.Dir(parent)
	if filepath.Dir(parent) != p.goalRoot {
		return "", false
	}
	goal := filepath.Base(parent)
	return goal, beads.ValidID(goal)
}

// applyRecord fills c's bead, run and live owner from the first run record
// naming path (live records first), and its branch when git gave none and the
// tree is not detached. It reports whether a record matched.
func (p *inventoryPass) applyRecord(c *candidate, path string) bool {
	canon := canonicalPath(path)
	for _, r := range p.records {
		if r.path == "" || r.path != canon {
			continue
		}
		if c.BeadID == "" {
			c.BeadID = r.beadID
		}
		c.RunID = r.runID
		if r.live {
			c.LiveRunID = r.runID
		}
		if c.Branch == "" && !c.Detached {
			c.Branch = r.branch
		}
		return true
	}
	return false
}

// addSiblings lists the directories under the sibling root whose name matches
// name_template, and unregistered quarantine dirs of such a name. Nothing else
// there is listed.
func (p *inventoryPass) addSiblings() error {
	entries, err := readDirIfPresent(p.siblingRoot)
	if err != nil {
		return err
	}
	primary := canonicalPath(p.repo)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		path := filepath.Join(p.siblingRoot, name)
		if canonicalPath(path) == primary {
			continue
		}
		if base, ok := cutQuarantine(name); ok {
			if p.nameMatch.MatchString(base) {
				p.add(candidate{Kind: kindUnmappedDir, Path: path, Detail: detailUnregisteredQuarantine, Empty: dirEmpty(path)})
			}
			continue
		}
		if !p.nameMatch.MatchString(name) {
			continue
		}
		c := candidate{Path: path}
		if p.applyRecord(&c, path) {
			c.Kind = kindSchedulerTree
		} else {
			c.Kind, c.Detail, c.Empty = kindUnmappedDir, detailNoRunRecord, dirEmpty(path)
		}
		p.add(c)
	}
	return nil
}

// addGoalRoot lists <RepoRoot>/.worktrees: each goal dir with its children,
// and each child of a shared scratch dir.
func (p *inventoryPass) addGoalRoot() error {
	entries, err := readDirIfPresent(p.goalRoot)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(p.goalRoot, e.Name())
		if _, registered := p.byPath[dir]; registered {
			continue
		}
		if beads.ValidID(e.Name()) {
			err = p.addGoalDir(dir, e.Name())
		} else {
			err = p.addSharedScratch(dir)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// addGoalDir lists a goal dir and every child registration did not already
// list: a .git-holding child dir is an unregistered worktree that blocks the
// goal, an unregistered quarantine dir likewise, and anything else is goal
// scratch.
func (p *inventoryPass) addGoalDir(dir, goal string) error {
	children, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read goal dir %s: %w", dir, err)
	}
	p.add(candidate{Kind: kindGoalDir, Path: dir, BeadID: goal})
	for _, child := range children {
		path := filepath.Join(dir, child.Name())
		if child.IsDir() && isGenerationDir(child.Name()) {
			nested, err := os.ReadDir(path)
			if err != nil {
				return fmt.Errorf("read generation dir %s: %w", path, err)
			}
			if len(nested) == 0 {
				p.add(candidate{Kind: kindUnmappedDir, Path: path, BeadID: goal, Empty: true})
			}
			for _, sub := range nested {
				p.addGoalChild(path, goal, sub)
			}
			continue
		}
		p.addGoalChild(dir, goal, child)
	}

	return nil
}

func (p *inventoryPass) addGoalChild(dir, goal string, child os.DirEntry) {
	path := filepath.Join(dir, child.Name())
	if _, listed := p.byPath[path]; listed {
		return
	}
	c := candidate{Kind: kindScratch, Path: path, BeadID: goal, Detail: detailGoalScratch}
	if child.IsDir() {
		switch {
		case isQuarantined(child.Name()):
			c.Kind, c.Detail, c.BlocksGoal = kindUnmappedDir, detailUnregisteredQuarantine, true
			c.Empty = dirEmpty(path)
		case holdsGitEntry(path):
			c.Kind, c.Detail, c.BlocksGoal = kindUnmappedDir, detailUnregisteredWorktree, true
			c.Empty = dirEmpty(path)
		}
	}
	p.add(c)
}

// isGenerationDir accepts canonical decimal generations from g2 onward.
func isGenerationDir(name string) bool {
	digits, ok := strings.CutPrefix(name, "g")
	if !ok || digits == "" || digits[0] == '0' {
		return false
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return len(digits) > 1 || digits[0] >= '2'
}

// retiredIndex collects retirement protection independently of live ownership.
type retiredIndex []runRecord

func indexRetired(records []runRecord) retiredIndex {
	var index retiredIndex
	for _, r := range records {
		if r.retired {
			index = append(index, r)
		}
	}
	return index
}

func (index retiredIndex) match(c candidate, goalRoot string) (retirement, bool) {
	var ret retirement
	for _, r := range index {
		if retiredMatch(c, r, goalRoot) {
			ret = ret.with(r)
		}
	}
	return ret, ret.matched
}

// retirement is what every retirement record matching one path says: the
// first match's reason and when the newest retirement happened. at is zero
// when any match has no readable retirement time, so an unknown time is
// never hidden by a known one.
type retirement struct {
	matched bool
	why     string
	at      time.Time
	unknown bool
}

// with folds one more matching record into ret.
func (ret retirement) with(r runRecord) retirement {
	if !ret.matched {
		ret.matched, ret.why = true, retiredReason(r)
	}
	at, ok := parseRetiredAt(r.retiredAt)
	switch {
	case !ok:
		ret.unknown, ret.at = true, time.Time{}
	case !ret.unknown && at.After(ret.at):
		ret.at = at
	}
	return ret
}

// merge folds another path's retirement into ret.
func (ret retirement) merge(other retirement) retirement {
	if !other.matched {
		return ret
	}
	if !ret.matched {
		return other
	}
	if ret.unknown || other.unknown {
		ret.unknown, ret.at = true, time.Time{}
		return ret
	}
	if other.at.After(ret.at) {
		ret.at = other.at
	}
	return ret
}

// parseRetiredAt reads a retirement time: RFC 3339, fractional seconds
// allowed.
func parseRetiredAt(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, s)
	return at, err == nil
}

// retiredMatch applies the same retirement rules to every source.
func retiredMatch(c candidate, r runRecord, goalRoot string) bool {
	path := canonicalPath(quarantineMapPath(c.Path))
	return retiredPathMatch(path, r) || retiredBranchMatch(c.Branch, r.branch) || retiredGenerationMatch(c, r, path, goalRoot)
}

func retiredPathMatch(path string, r runRecord) bool {
	if r.path != "" && path == r.path {
		return true
	}
	prefix := recordPath(r.pkgPrefix)
	return prefix != "" && (path == prefix || strings.HasPrefix(path, prefix+string(filepath.Separator)) || (strings.HasSuffix(filepath.Base(prefix), "pkg-") && strings.HasPrefix(path, prefix)))
}

func retiredBranchMatch(branch, retired string) bool {
	return branch != "" && retired != "" && (branch == retired || strings.HasPrefix(branch, retired+"--"))
}

func retiredGenerationMatch(c candidate, r runRecord, path, goalRoot string) bool {
	if r.beadID == "" {
		return false
	}
	gen := r.generation
	if gen < 2 {
		gen = 1
	}
	dir := filepath.Join(goalRoot, r.beadID)
	if gen >= 2 {
		dir = filepath.Join(dir, fmt.Sprintf("g%d", gen))
	}
	if strings.HasPrefix(path, filepath.Join(dir, "pkg-")) {
		return true
	}
	if gen >= 2 && ((c.Kind == kindScratch && strings.HasPrefix(path, dir+string(filepath.Separator))) || (c.Kind == kindUnmappedDir && path == dir)) {
		return true
	}
	return false
}

func retiredReason(r runRecord) string {
	gen := r.generation
	if gen < 2 {
		gen = 1
	}
	root := r.retiredRoot
	if root == "" {
		root = r.beadID
	}
	if root == "" {
		root = r.path
	}
	if root == "" {
		root = r.branch
	}
	if root == "" {
		root = r.pkgPrefix
	}
	return fmt.Sprintf("Retired root %s generation %d", root, gen)
}

// addSharedScratch lists each top-level child of a non-goal dir as its own
// scratch candidate.
func (p *inventoryPass) addSharedScratch(dir string) error {
	children, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read scratch dir %s: %w", dir, err)
	}
	for _, child := range children {
		p.add(candidate{Kind: kindScratch, Path: filepath.Join(dir, child.Name()), Detail: detailSharedScratch})
	}
	return nil
}

// result protects retired candidates, marks the rest with their live owner,
// and returns them sorted by Path.
func (p *inventoryPass) result() []candidate {
	liveByBead := map[string]string{}
	for _, r := range p.records {
		if r.live && r.beadID != "" {
			if _, seen := liveByBead[r.beadID]; !seen {
				liveByBead[r.beadID] = r.runID
			}
		}
	}
	index := indexRetired(p.records)
	out := make([]candidate, 0, len(p.byPath))
	for _, c := range p.byPath {
		ret, retired := index.match(*c, p.goalRoot)
		c.Retired, c.RetiredReason, c.RetiredAt = retired, ret.why, ret.at
		if !c.Retired && c.LiveRunID == "" && c.BeadID != "" {
			c.LiveRunID = liveByBead[c.BeadID]
			c.LiveViaBead = c.LiveRunID != ""
		}
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// loadRunRecords returns live runs, journal retirements, and every archived
// summary, ordered by run ID and archive name.
func loadRunRecords(cfg *config.Config, st *store.Store) ([]runRecord, error) {
	board, err := st.LoadBoard()
	if err != nil {
		return nil, err
	}
	var records []runRecord
	for _, id := range slices.Sorted(maps.Keys(board.Runs)) {
		run := board.Runs[id]
		records = append(records, runRecord{
			path:   recordPath(run.Worktree),
			beadID: run.BeadID,
			runID:  run.RunID,
			branch: run.Branch,
			live:   true,
		})
	}
	for _, retired := range board.RetiredMolecules {
		records = append(records, runRecord{path: recordPath(retired.Worktree), beadID: retired.Bead, branch: retired.Branch, retired: true, retiredRoot: retired.Root, generation: retired.Generation, retiredAt: retired.RetiredAt})
	}
	archived, err := archivedRecords(cfg.ArchiveDir())
	if err != nil {
		return nil, err
	}
	return append(records, archived...), nil
}

// archivedRecords reads every usable summary of each run archived under root.
// An unreadable or unusable summary is skipped.
func archivedRecords(root string) ([]runRecord, error) {
	entries, err := readDirIfPresent(root)
	if err != nil {
		return nil, err
	}
	runIDs := map[string]struct{}{}
	for _, e := range entries {
		for _, id := range archiveRunIDs(e.Name()) {
			runIDs[id] = struct{}{}
		}
	}
	var records []runRecord
	for _, id := range slices.Sorted(maps.Keys(runIDs)) {
		summaries, err := archive.AllSummaries(root, id)
		if err != nil {
			return nil, err
		}
		for _, summary := range summaries {
			retired, _ := summary[archive.SummaryKeyRetired].(bool)
			generation := 0
			if n, ok := summary[archive.SummaryKeyGeneration].(json.Number); ok {
				generation, _ = strconv.Atoi(string(n))
			}
			records = append(records, runRecord{path: recordPath(summaryString(summary, "worktree")), beadID: summaryString(summary, "bead_id"), runID: summaryString(summary, "run_id"), branch: summaryString(summary, "branch"), retired: retired, retiredRoot: summaryString(summary, archive.SummaryKeyRetiredRoot), generation: generation, pkgPrefix: summaryString(summary, "package_worktree_prefix"), retiredAt: summaryRetiredAt(summary)})
		}
	}
	return records, nil
}

// archiveRunIDs returns every run id that archive.IsArchiveOf accepts name
// for: name cut at each '-'.
func archiveRunIDs(name string) []string {
	var ids []string
	for i := 1; i < len(name); i++ {
		if name[i] == '-' && archive.IsArchiveOf(name, name[:i]) {
			ids = append(ids, name[:i])
		}
	}
	return ids
}

// summaryRetiredAt is an archived retirement's time: its retired_at extra
// when present, otherwise the run's last journal timestamp, which an archive
// records as the run finished.
func summaryRetiredAt(summary map[string]any) string {
	if at := summaryString(summary, summaryKeyRetiredAt); at != "" {
		return at
	}
	return summaryString(summary, "last_event_ts")
}

// summaryKeyRetiredAt is the optional summary extra naming when a run's
// molecule was retired.
const summaryKeyRetiredAt = "retired_at"

func summaryString(summary map[string]any, key string) string {
	s, _ := summary[key].(string)
	return s
}

// recordPath is a run record's worktree, canonical, or "" when it names no
// absolute path.
func recordPath(path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return ""
	}
	return canonicalPath(path)
}

// placedPath is path with its parent directory symlink-resolved and its own
// last element kept as named, so a symlink standing at path is listed as the
// link, never as what it points to.
func placedPath(path string) string {
	clean := filepath.Clean(path)
	return filepath.Join(canonicalPath(filepath.Dir(clean)), filepath.Base(clean))
}

// canonicalPath is path cleaned and symlink-resolved; a path that cannot be
// resolved stays merely cleaned. Run records are matched on it.
func canonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// readDirIfPresent is os.ReadDir with a missing directory read as empty.
func readDirIfPresent(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	return entries, nil
}

// dirEmpty reports whether dir is a readable directory with no entries.
func dirEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

// holdsGitEntry reports whether dir has a .git entry of any type.
func holdsGitEntry(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// isQuarantined reports a name carrying a quarantine prefix.
func isQuarantined(name string) bool {
	_, ok := cutQuarantine(name)
	return ok
}

// templatePattern compiles name_template into an anchored pattern in which
// {slug}, {bead}, {external_ref} and {external_slug} each match one or more
// characters; "{{" and "}}" are
// literal braces, and any other placeholder or a lone brace is an error.
func templatePattern(tmpl string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(tmpl); {
		switch {
		case strings.HasPrefix(tmpl[i:], "{{"):
			b.WriteString(regexp.QuoteMeta("{"))
			i += 2
		case strings.HasPrefix(tmpl[i:], "}}"):
			b.WriteString(regexp.QuoteMeta("}"))
			i += 2
		case tmpl[i] == '{':
			end := strings.IndexByte(tmpl[i:], '}')
			if end == -1 {
				return nil, fmt.Errorf("name_template %q: unbalanced '{'", tmpl)
			}
			field := tmpl[i+1 : i+end]
			if !slices.Contains([]string{"slug", "bead", "external_ref", "external_slug"}, field) {
				return nil, fmt.Errorf("name_template %q: unknown placeholder %q", tmpl, field)
			}
			b.WriteString(".+")
			i += end + 1
		case tmpl[i] == '}':
			return nil, fmt.Errorf("name_template %q: unbalanced '}'", tmpl)
		default:
			b.WriteString(regexp.QuoteMeta(tmpl[i : i+1]))
			i++
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
