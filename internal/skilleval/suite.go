package skilleval

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/skillmeta"
	"github.com/tehomio/lotan/internal/skillstd"
)

// Suite schemas.
const (
	SuiteSchema      = "lotan.skill.eval.suite/v1"
	SuiteRunSchema   = "lotan.skill.eval.suite.run/v1"
	SuiteScoreSchema = "lotan.skill.eval.suite.score/v1"
)

// Suite selection modes.
const (
	SuiteModeAll      = "all"
	SuiteModeFilter   = "filter"
	SuiteModeAffected = "affected"
)

const (
	suiteFile    = "suite.json"
	planFile     = "plan.json"
	suiteSkills  = "skills"
	maxSuiteSize = 256
)

// SuiteOptions configures PrepareSuite: a corpus-mode prepare over the owned
// skills and workflows of a source root.
type SuiteOptions struct {
	// Root is the source root holding .lotan/{skills,workflows}/; empty is
	// the working directory.
	Root string
	// All selects every owned skill and workflow.
	All bool
	// Filters are path.Match globs over skill names; a skill matching any
	// is selected (alone), or kept (narrowing All or Affected).
	Filters []string
	// Affected is a git ref: select the blast radius of the changes since
	// it (see affectedSkills).
	Affected string
	// Catalog, when set, is the sibling catalog of every skill instead of
	// the automatic one (an advertised skill's advertised siblings).
	Catalog string
	// Out is the suite directory to create; empty creates
	// .lotan/eval-runs/suite-<ts>-<rand> under the working directory.
	Out     string
	Repeats int
	// NoReuse forces a full run: no earlier result is staged for reuse.
	NoReuse bool
	// ReuseFrom are earlier suite directories to reuse passing results
	// from; empty is every .lotan/eval-runs/*/ suite under the working
	// directory.
	ReuseFrom []string
	// EvidenceStore is the durable evidence store prepare also stages reuse
	// candidates from and backfills with every verifiable reuse source; ""
	// is none. NoReuse skips it.
	EvidenceStore string
	// Now is the clock for the default suite name; nil is time.Now.
	Now func() time.Time
}

// SuitePlan is suite.json: the frozen list of a suite's child plans.
type SuitePlan struct {
	Schema      string   `json:"schema"`
	Mode        string   `json:"mode"`
	Filter      []string `json:"filter,omitempty"`
	AffectedRef string   `json:"affected_ref,omitempty"`
	// MainRef and MainCommit name the origin/main an --affected selection
	// was narrowed against; ExcludedIdenticalToMain are the skills it
	// dropped because their content is identical to origin/main.
	MainRef                 string   `json:"main_ref,omitempty"`
	MainCommit              string   `json:"main_commit,omitempty"`
	ExcludedIdenticalToMain []string `json:"excluded_identical_to_main,omitempty"`
	// Commit is the source root's HEAD at prepare ("" outside git), Dirty
	// whether its work tree had changes.
	Commit      string            `json:"commit,omitempty"`
	Dirty       bool              `json:"dirty,omitempty"`
	Repeats     int               `json:"repeats"`
	Skills      []SuiteSkillEntry `json:"skills"`
	TotalCases  int               `json:"total_cases"`
	TotalTrials int               `json:"total_trials"`
}

// SuiteSkillEntry is one child plan, under skills/<name>/, and the SHA-256
// of its plan.json at prepare time.
type SuiteSkillEntry struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Dir        string `json:"dir"`
	Advertised bool   `json:"advertised"`
	Cases      int    `json:"cases"`
	Trials     int    `json:"trials"`
	PlanSHA256 string `json:"plan_sha256"`
	// ReuseCandidate is an earlier passing result staged under
	// reused/<name>/ that run may use instead of running this plan.
	ReuseCandidate *ReuseCandidate `json:"reuse_candidate,omitempty"`
}

// SuitePrepareResult describes a created suite.
type SuitePrepareResult struct {
	Dir string `json:"plan"`
	SuitePlan
}

// corpusSkill is one owned skill or workflow of a source root.
type corpusSkill struct {
	name, kind string
	pkg        skillPackage
	header     skillmeta.Header
	// links are the body's link destinations, for parent-router discovery.
	links []string
}

func (c corpusSkill) advertised() bool { return !c.header.DisableModelInvocation }

// PrepareSuite selects owned skills of a source root and prepares one
// ablation plan per skill under a suite directory, with suite.json freezing
// each child plan's digest. Every selected skill must carry valid
// evals/evals.json. Any refusal happens before the directory is created.
func PrepareSuite(opts SuiteOptions) (SuitePrepareResult, error) {
	if opts.Repeats == 0 {
		opts.Repeats = 1
	}
	if opts.Repeats < 1 || opts.Repeats > MaxRepeats {
		return SuitePrepareResult{}, refusef("--repeats must be between 1 and %d", MaxRepeats)
	}
	mode, err := suiteMode(opts)
	if err != nil {
		return SuitePrepareResult{}, err
	}
	root := opts.Root
	if root == "" {
		root = "."
	}
	if root, err = filepath.Abs(root); err != nil {
		return SuitePrepareResult{}, refusef("--root: %v", err)
	}
	corpus, err := discoverCorpus(root)
	if err != nil {
		return SuitePrepareResult{}, err
	}
	sel, err := selectSkills(root, corpus, opts)
	if err != nil {
		return SuitePrepareResult{}, err
	}
	selected := sel.skills
	var shared []skillPackage
	if opts.Catalog != "" {
		if shared, err = collectCatalog(opts.Catalog, map[string]bool{}); err != nil {
			return SuitePrepareResult{}, err
		}
	}
	suite := SuitePlan{Schema: SuiteSchema, Mode: mode, Filter: opts.Filters, AffectedRef: opts.Affected, Repeats: opts.Repeats,
		MainRef: sel.mainRef, MainCommit: sel.mainCommit, ExcludedIdenticalToMain: sel.excluded, Skills: []SuiteSkillEntry{}}
	suite.Commit, suite.Dirty = headState(root)
	var (
		sources []reuseSource
		store   string
	)
	if !opts.NoReuse {
		dirs := opts.ReuseFrom
		if len(dirs) == 0 {
			dirs = defaultReuseSources()
		}
		for _, d := range opts.ReuseFrom {
			if _, err := os.Lstat(filepath.Join(d, suiteFile)); err != nil {
				return SuitePrepareResult{}, refusef("--reuse-from %s is not a suite directory", d)
			}
		}
		abs := make([]string, 0, len(dirs))
		for _, d := range dirs {
			if a, err := filepath.Abs(d); err == nil {
				abs = append(abs, a)
			}
		}
		sources = loadReuseSources(abs)
		store = opts.EvidenceStore
	}
	plans := make([]staged, len(selected))
	for i, s := range selected {
		if err := validateSkillEvals(s); err != nil {
			return SuitePrepareResult{}, err
		}
		catalog := suiteCatalog(s, corpus, shared, opts.Catalog != "")
		if len(catalog) > maxCatalog {
			return SuitePrepareResult{}, refusef("%s: more than %d sibling skills in its catalog", s.name, maxCatalog)
		}
		if plans[i], err = stagePlan(s.pkg, nil, "", catalog, opts.Repeats); err != nil {
			return SuitePrepareResult{}, err
		}
		res := plans[i].result("")
		suite.Skills = append(suite.Skills, SuiteSkillEntry{Name: s.name, Kind: s.kind, Dir: suiteSkills + "/" + s.name,
			Advertised: s.advertised(), Cases: res.Cases, Trials: res.Trials})
		suite.TotalCases += res.Cases
		suite.TotalTrials += res.Trials
	}
	ingestSources(store, sources)
	out, err := planDir(PrepareOptions{Out: opts.Out, Now: opts.Now}, "suite")
	if err != nil {
		return SuitePrepareResult{}, err
	}
	if err := writeSuite(out, &suite, plans, sources, store); err != nil {
		_ = os.RemoveAll(out)
		return SuitePrepareResult{}, fmt.Errorf("skill eval prepare: %w", err)
	}
	return SuitePrepareResult{Dir: out, SuitePlan: suite}, nil
}

// suiteMode names the selection, refusing an empty or ambiguous one.
func suiteMode(opts SuiteOptions) (string, error) {
	for _, f := range opts.Filters {
		if _, err := path.Match(f, ""); err != nil || f == "" {
			return "", refusef("--filter %q is not a valid glob", f)
		}
	}
	switch {
	case opts.All && opts.Affected != "":
		return "", refusef("--all and --affected select differently; pass one (--filter narrows either)")
	case opts.Affected != "":
		return SuiteModeAffected, nil
	case opts.All:
		return SuiteModeAll, nil
	case len(opts.Filters) > 0:
		return SuiteModeFilter, nil
	}
	return "", refusef("corpus mode needs --all, --filter or --affected")
}

// discoverCorpus snapshots every owned .lotan/{skills,workflows}/<name>.md
// source below root the way the adapter renderer discovers them.
func discoverCorpus(root string) ([]corpusSkill, error) {
	var out []corpusSkill
	seen := map[string]bool{}
	for _, kind := range []string{"skills", "workflows"} {
		dir := filepath.Join(root, fspath.AppDirName, kind)
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, refusef("--root %s: %v", root, trimPathErr(err))
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".md")
			if !ok || e.IsDir() || adapters.IsExcluded(name) {
				continue
			}
			pkg, err := collectSkill(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			if pkg.name != name || seen[name] {
				return nil, refusef("%s: skill name %q does not match its file or is a duplicate", pkg.source, pkg.name)
			}
			seen[name] = true
			h, body, err := skillmeta.Parse(pkg.files[skillFile].data)
			if err != nil {
				return nil, refusef("%s: frontmatter: %v", pkg.source, err)
			}
			var links []string
			for _, l := range mdstruct.Parse(body).Links {
				links = append(links, l.Destination)
			}
			out = append(out, corpusSkill{name: name, kind: kind, pkg: pkg, header: h, links: links})
		}
	}
	if len(out) == 0 {
		return nil, refusef("--root %s has no owned skills under %s/{skills,workflows}", root, fspath.AppDirName)
	}
	if len(out) > maxSuiteSize {
		return nil, refusef("--root %s has more than %d owned skills", root, maxSuiteSize)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

// selection is the resolved corpus selection and, for --affected, the
// origin/main narrowing applied to it.
type selection struct {
	skills     []corpusSkill
	mainRef    string
	mainCommit string
	excluded   []string
}

// selectSkills applies --all or --affected, then narrows by --filter (which
// selects on its own when neither is set). It refuses an empty selection,
// except an --affected one whose every --filter names a corpus skill: no
// owned skill differing from the ref (or from origin/main) is a valid,
// empty suite.
func selectSkills(root string, corpus []corpusSkill, opts SuiteOptions) (selection, error) {
	var sel selection
	pick := map[string]bool{}
	switch {
	case opts.Affected != "":
		for _, f := range opts.Filters {
			matched := false
			for _, s := range corpus {
				matched = matched || matchesAny([]string{f}, s.name)
			}
			if !matched {
				return sel, refusef("no owned skill matches the selection (--filter %q)", f)
			}
		}
		names, err := affectedSkills(root, opts.Affected, corpus)
		if err != nil {
			return sel, err
		}
		commit, excluded, err := mainExclusion(root, opts.Affected, corpus, names)
		if err != nil {
			return sel, err
		}
		if commit != "" {
			sel.mainRef, sel.mainCommit, sel.excluded = MainRef, commit, excluded
		}
		pick = names
	default:
		for _, s := range corpus {
			pick[s.name] = true
		}
	}
	for _, s := range corpus {
		if pick[s.name] && matchesAny(opts.Filters, s.name) {
			sel.skills = append(sel.skills, s)
		}
	}
	if len(sel.skills) == 0 && opts.Affected == "" {
		return sel, refusef("no owned skill matches the selection")
	}
	return sel, nil
}

// matchesAny reports whether name matches one of globs; no globs match all.
func matchesAny(globs []string, name string) bool {
	if len(globs) == 0 {
		return true
	}
	for _, g := range globs {
		if ok, _ := path.Match(g, name); ok {
			return true
		}
	}
	return false
}

// isParentRouter reports whether the advertised skill r routes to the hidden
// skill named hidden: hidden is named r-<suffix>, or r's body links directly
// to the sibling source ./<hidden>.md.
func isParentRouter(r corpusSkill, hidden string) bool {
	if r.name == hidden || !r.advertised() {
		return false
	}
	if strings.HasPrefix(hidden, r.name+"-") {
		return true
	}
	for _, dest := range r.links {
		if i := strings.IndexAny(dest, "#?"); i >= 0 {
			dest = dest[:i]
		}
		if dest != "" && path.Clean(dest) == hidden+".md" {
			return true
		}
	}
	return false
}

// validateSkillEvals refuses a selected skill whose evals/evals.json is
// missing or fails skillstd.ValidateEvals.
func validateSkillEvals(s corpusSkill) error {
	if s.pkg.root == "" {
		return refusef("%s has no evals/evals.json", s.pkg.source)
	}
	r, err := os.OpenRoot(s.pkg.root)
	if err != nil {
		return refusef("%s: %v", s.pkg.root, trimPathErr(err))
	}
	defer func() { _ = r.Close() }()
	_, probs, err := skillstd.ValidateEvals(r)
	if err != nil {
		return refusef("%s: %v", s.pkg.root, err)
	}
	if len(probs) > 0 {
		return refusef("%s/%s: %s", s.pkg.root, skillstd.EvalsRel, strings.Join(probs, "; "))
	}
	return nil
}

// suiteCatalog is a skill's sibling catalog: the explicit --catalog less
// the skill itself, else every other advertised skill for an advertised
// skill and none for a hidden one.
func suiteCatalog(s corpusSkill, corpus []corpusSkill, shared []skillPackage, explicit bool) []skillPackage {
	var out []skillPackage
	if explicit {
		for _, c := range shared {
			if c.name != s.name {
				out = append(out, c)
			}
		}
		return out
	}
	if !s.advertised() {
		return nil
	}
	for _, c := range corpus {
		if c.name != s.name && c.advertised() {
			out = append(out, c.pkg)
		}
	}
	return out
}

// writeSuite writes every child plan, stages reuse candidates from
// sources and the evidence store, then writes suite.json with their digests.
func writeSuite(out string, suite *SuitePlan, plans []staged, sources []reuseSource, store string) error {
	if err := mkdirPrivate(out); err != nil {
		return err
	}
	if len(suite.Skills) > 0 {
		if err := mkdirPrivate(filepath.Join(out, suiteSkills)); err != nil {
			return err
		}
	}
	for i := range suite.Skills {
		e := &suite.Skills[i]
		dir := filepath.Join(out, filepath.FromSlash(e.Dir))
		if err := plans[i].write(dir); err != nil {
			return err
		}
		sum, err := planDigest(dir)
		if err != nil {
			return err
		}
		e.PlanSHA256 = sum
	}
	if err := stageReuse(out, suite, sources, store); err != nil {
		return err
	}
	return writePrivateJSON(filepath.Join(out, suiteFile), suite)
}

// planDigest is the SHA-256 of a child's plan.json bytes.
func planDigest(dir string) (string, error) {
	p := filepath.Join(dir, planFile)
	info, err := os.Lstat(p)
	if err != nil {
		return "", refusef("%v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > maxPlanBytes {
		return "", refusef("%s: must be a regular file under %d bytes", p, maxPlanBytes)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", refusef("%v", trimPathErr(err))
	}
	return evalcore.DigestBytes(data), nil
}

// IsSuite reports whether dir is a suite plan (suite.json) rather than a
// single-skill plan (plan.json). A directory holding both is refused.
func IsSuite(dir string) (bool, error) {
	_, errSuite := os.Lstat(filepath.Join(dir, suiteFile))
	_, errPlan := os.Lstat(filepath.Join(dir, planFile))
	if errSuite == nil && errPlan == nil {
		return false, refusef("%s holds both %s and %s", dir, suiteFile, planFile)
	}
	return errSuite == nil, nil
}

// loadSuite reads suite.json and checks every child plan.json still matches
// its frozen digest: a suite or child plan edited after prepare is refused.
func loadSuite(dir string) (*SuitePlan, error) {
	var s SuitePlan
	if err := readJSON(filepath.Join(dir, suiteFile), maxPlanBytes, &s); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	emptyOK := s.Mode == SuiteModeAffected && s.TotalCases == 0 && s.TotalTrials == 0
	if s.Schema != SuiteSchema || (len(s.Skills) == 0 && !emptyOK) || len(s.Skills) > maxSuiteSize {
		return nil, refusef("%s: not a %s suite", dir, SuiteSchema)
	}
	seen := map[string]bool{}
	for _, e := range s.Skills {
		if !nameRE.MatchString(e.Name) || seen[e.Name] || e.Dir != suiteSkills+"/"+e.Name {
			return nil, refusef("%s: malformed suite skill %q", dir, e.Name)
		}
		seen[e.Name] = true
		sum, err := planDigest(filepath.Join(dir, filepath.FromSlash(e.Dir)))
		if err != nil {
			return nil, refusef("%s: skill %s: %v", dir, e.Name, err)
		}
		if sum != e.PlanSHA256 {
			return nil, refusef("%s: skill %s plan.json does not match its frozen plan_sha256", dir, e.Name)
		}
		if c := e.ReuseCandidate; c != nil && c.Dir != suiteReused+"/"+e.Name {
			return nil, refusef("%s: malformed reuse candidate of skill %q", dir, e.Name)
		}
	}
	return &s, nil
}

// SuiteRunSummary is RunSuite's result (schema lotan.skill.eval.suite.run/v1).
type SuiteRunSummary struct {
	Schema           string            `json:"schema"`
	Skills           int               `json:"skills"`
	Trials           int               `json:"trials"`
	Invalid          int               `json:"invalid"`
	ProviderRefused  int               `json:"provider_refused"`
	Judged           int               `json:"judged"`
	JudgeInvalid     int               `json:"judge_invalid"`
	CostUSD          float64           `json:"cost_usd"`
	MaxCostUSD       float64           `json:"max_cost_usd"`
	EstimatedCostUSD float64           `json:"estimated_cost_usd,omitempty"`
	EstimateBasis    string            `json:"estimate_basis,omitempty"`
	BudgetExceeded   bool              `json:"budget_exceeded"`
	BudgetReason     string            `json:"budget_reason,omitempty"`
	PerSkill         []SuiteSkillRun   `json:"per_skill"`
	Reused           []SuiteSkillReuse `json:"reused"`
}

// SuiteSkillRun is one child plan's share of a suite run.
type SuiteSkillRun struct {
	Name string `json:"name"`
	RunSummary
}

// SuiteSkillReuse is a suite skill that reused an earlier passing result
// instead of running, with that result's source suite and commit.
type SuiteSkillReuse struct {
	Name         string `json:"name"`
	SourceSuite  string `json:"source_suite"`
	SourceCommit string `json:"source_commit"`
}

// Failed reports whether the suite run is not a clean, complete one.
func (s SuiteRunSummary) Failed() bool {
	return s.Invalid > 0 || s.ProviderRefused > 0 || s.JudgeInvalid > 0 || s.BudgetExceeded
}

// Text renders the summary for a terminal.
func (s SuiteRunSummary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d skills (%d reused): %d trials, %d invalid, %d judged, %d judge invalid, $%.4f spent", s.Skills, len(s.Reused), s.Trials, s.Invalid, s.Judged, s.JudgeInvalid, s.CostUSD)
	if s.MaxCostUSD > 0 {
		fmt.Fprintf(&b, " of $%.4f", s.MaxCostUSD)
	}
	if s.ProviderRefused > 0 {
		fmt.Fprintf(&b, ", %d provider-refused", s.ProviderRefused)
	}
	if s.EstimateBasis != "" {
		if s.EstimateBasis == EstimateBasisUnknown {
			b.WriteString(", estimated unknown")
		} else {
			fmt.Fprintf(&b, ", estimated $%.4f (%s)", s.EstimatedCostUSD, s.EstimateBasis)
		}
	}
	b.WriteByte('\n')
	for _, r := range s.Reused {
		fmt.Fprintf(&b, "  reused %s from %s@%s\n", r.Name, r.SourceSuite, shortCommit(r.SourceCommit))
	}
	if s.BudgetExceeded {
		fmt.Fprintf(&b, "budget exceeded: %s; unstarted trials are missing\n", s.BudgetReason)
	}
	return b.String()
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	if c == "" {
		return "-"
	}
	return c
}

// RunSuite runs every child plan of a suite once: all their trials share one
// RunParallel pool and one cost cap, then each child's rubric cases are
// judged. A child whose staged reuse candidate re-verifies and was produced
// under this run's identity is reused instead: it runs no trial and spends
// nothing. Every other child runs all of its cases. It refuses (ErrRefused)
// without approval, on a tampered suite or child plan and when the suite
// has already run, before anything starts. An empty --affected suite is a
// no-op that calls no model.
func RunSuite(ctx context.Context, suiteDir string, opts RunOptions) (SuiteRunSummary, error) {
	if err := RequireApproval(opts.ApproveModelRun); err != nil {
		return SuiteRunSummary{}, err
	}
	if err := checkRunOptions(&opts); err != nil {
		return SuiteRunSummary{}, err
	}
	suiteDir, err := filepath.Abs(suiteDir)
	if err != nil {
		return SuiteRunSummary{}, refusef("--plan: %v", err)
	}
	suite, err := loadSuite(suiteDir)
	if err != nil {
		return SuiteRunSummary{}, err
	}
	empty := SuiteRunSummary{Schema: SuiteRunSchema, MaxCostUSD: opts.MaxCostUSD, PerSkill: []SuiteSkillRun{}, Reused: []SuiteSkillReuse{}}
	if len(suite.Skills) == 0 {
		return empty, runEmptySuite(suiteDir, suite, opts)
	}
	prior, err := readSuiteRun(suiteDir)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return SuiteRunSummary{}, err
	case prior != nil && !opts.JudgeOnly:
		return SuiteRunSummary{}, refusef("%s has already run; prepare a new suite to rerun", suiteDir)
	}
	units := make([]*runUnit, 0, len(suite.Skills))
	entries := map[string]SuiteSkillEntry{}
	for _, e := range suite.Skills {
		entries[e.Name] = e
		if d, ok := prior.decision(e.Name); opts.JudgeOnly && ok && d.Decision == DecisionReused {
			continue // judge-only leaves reused evidence alone
		}
		dir := filepath.Join(suiteDir, filepath.FromSlash(e.Dir))
		plan, mapping, err := loadForRun(dir)
		if err != nil {
			return SuiteRunSummary{}, err
		}
		units = append(units, &runUnit{name: e.Name, dir: dir, plan: plan, mapping: mapping})
	}
	if err := verifyRecords(units, opts.JudgeOnly); err != nil {
		return SuiteRunSummary{}, err
	}
	if err := preflightUnits(ctx, units, opts); err != nil {
		return SuiteRunSummary{}, err
	}
	id := runIdentity(ctx, opts)
	reused := map[string]bool{}
	sum := empty
	sum.Skills = len(suite.Skills)
	if !opts.JudgeOnly {
		for _, u := range units {
			if e := entries[u.name]; reusable(suiteDir, e, id) {
				reused[u.name] = true
				sum.Reused = append(sum.Reused, SuiteSkillReuse{Name: u.name, SourceSuite: e.ReuseCandidate.SourceSuite,
					SourceCommit: e.ReuseCandidate.SourceCommit})
			}
		}
	}
	run := units[:0:0]
	for _, u := range units {
		if !reused[u.name] {
			run = append(run, u)
		}
	}
	prices, err := loadPrices(opts)
	if err != nil {
		return SuiteRunSummary{}, err
	}
	est, capUSD, err := gatePreRun(run, opts, id, prices)
	if err != nil {
		return SuiteRunSummary{}, err
	}
	sum.MaxCostUSD = capUSD
	sum.EstimatedCostUSD, sum.EstimateBasis = est.USD, est.Basis
	if err := createRecords(run, opts.JudgeOnly); err != nil {
		return SuiteRunSummary{}, err
	}
	b := &budget{max: capUSD, prices: prices}
	err = execute(ctx, run, opts, b)
	sum.CostUSD, sum.BudgetExceeded, sum.BudgetReason = b.spent, b.exceeded, b.reason
	for _, u := range run {
		sum.Trials += u.sum.Trials
		sum.Invalid += u.sum.Invalid
		sum.ProviderRefused += u.sum.ProviderRefused
		sum.Judged += u.sum.Judged
		sum.JudgeInvalid += u.sum.JudgeInvalid
		sum.PerSkill = append(sum.PerSkill, SuiteSkillRun{Name: u.name, RunSummary: u.sum})
	}
	if opts.JudgeOnly {
		// New judgments no longer match any earlier run manifest, so those
		// children are never reuse candidates again.
		return sum, err
	}
	completed := time.Now().UTC().Format(time.RFC3339Nano)
	man := SuiteRunManifest{Schema: SuiteRunManifestSchema, Suite: filepath.Base(suiteDir), Commit: suite.Commit,
		Identity: id, Decisions: []RunDecision{}, CompletedAt: completed}
	var errs []error
	for _, e := range suite.Skills {
		d := RunDecision{Name: e.Name, Decision: DecisionRun}
		if reused[e.Name] {
			d = RunDecision{Name: e.Name, Decision: DecisionReused, SourceSuite: e.ReuseCandidate.SourceSuite,
				SourceCommit: e.ReuseCandidate.SourceCommit}
		}
		man.Decisions = append(man.Decisions, d)
	}
	published := run[:0:0]
	for _, u := range run {
		if werr := writeRunManifest(u, suiteDir, suite, id, completed); werr != nil {
			errs = append(errs, fmt.Errorf("skill eval run: %w", werr))
			continue
		}
		published = append(published, u)
	}
	if werr := writePrivateJSON(filepath.Join(suiteDir, runManifestFile), man); werr != nil {
		errs = append(errs, fmt.Errorf("skill eval run: %w", werr))
	}
	publishRun(opts.EvidenceStore, id, published, entries, opts)
	return sum, errors.Join(append([]error{err}, errs...)...)
}

// runEmptySuite records the no-op run of an empty --affected suite: no
// preflight, price table, trial or model call. A rerun rewrites it.
func runEmptySuite(suiteDir string, suite *SuitePlan, opts RunOptions) error {
	id := RunIdentity{Model: opts.Model, JudgeModel: opts.JudgeModel, Runner: opts.RunnerVersion,
		UnsafeNoSandbox: opts.UnsafeNoSandbox, TimeoutMS: opts.Timeout.Milliseconds(),
		PiFlags: evalcore.DigestJSON(PiFlags), Credentials: opts.Credentials}
	if id.JudgeModel == "" {
		id.JudgeModel = id.Model
	}
	id.Harness = "" // not probed: nothing can be reused from an empty run
	man := SuiteRunManifest{Schema: SuiteRunManifestSchema, Suite: filepath.Base(suiteDir), Commit: suite.Commit,
		Identity: id, Decisions: []RunDecision{}, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	p := filepath.Join(suiteDir, runManifestFile)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("skill eval run: %w", err)
	}
	if err := writePrivateJSON(p, man); err != nil {
		return fmt.Errorf("skill eval run: %w", err)
	}
	return nil
}

// SuiteScoreReport is ScoreSuite's result (schema
// lotan.skill.eval.suite.score/v1).
type SuiteScoreReport struct {
	Schema          string            `json:"schema"`
	Passed          bool              `json:"passed"`
	Skills          int               `json:"skills"`
	PassedSkills    int               `json:"passed_skills"`
	FailedSkills    int               `json:"failed_skills"`
	Trials          int               `json:"trials"`
	Invalid         int               `json:"invalid"`
	Missing         int               `json:"missing"`
	ProviderRefused int               `json:"provider_refused"`
	Waived          int               `json:"waived"`
	RunSkills       []string          `json:"run_skills"`
	ReusedSkills    []string          `json:"reused_skills"`
	Results         []SuiteSkillScore `json:"results"`
}

// SuiteSkillScore is one child plan's blind score and whether it passes:
// no invalid, missing, or unwaived provider-refused trial, every non-waived
// with_skill trial passing and no reject verdict.
type SuiteSkillScore struct {
	Name              string      `json:"name"`
	Passed            bool        `json:"passed"`
	Verdict           string      `json:"verdict"`
	Reason            string      `json:"reason"`
	Trials            int         `json:"trials"`
	Invalid           int         `json:"invalid"`
	Missing           int         `json:"missing"`
	ProviderRefused   int         `json:"provider_refused"`
	Waived            int         `json:"waived"`
	WithSkillPassRate float64     `json:"with_skill_pass_rate"`
	FailingCases      []string    `json:"failing_cases"`
	Evidence          Evidence    `json:"evidence"`
	Score             ScoreReport `json:"score"`
}

// Evidence is where a suite skill's scored trials come from: this suite's
// own run, or an earlier suite's passing result it reused.
type Evidence struct {
	// Source is DecisionRun or DecisionReused.
	Source string `json:"source"`
	// Suite is the producing suite directory's name, Commit its source
	// root's HEAD at prepare.
	Suite       string `json:"suite"`
	Commit      string `json:"commit"`
	CompletedAt string `json:"completed_at,omitempty"`
}

// ScoreSuite verifies the suite's frozen child digests, scores every child
// blind with Score and aggregates them. A reused skill is scored from its
// copied evidence after the same tamper checks as fresh trials plus its run
// manifest's digests; a producing run that differs from this suite's run
// fails the skill (reason reuse-identity-mismatch). A tampered suite, child
// plan, record, judgment or reused evidence is refused (ErrRefused).
func ScoreSuite(suiteDir string) (SuiteScoreReport, error) {
	suite, err := loadSuite(suiteDir)
	if err != nil {
		return SuiteScoreReport{}, err
	}
	run, err := readSuiteRun(suiteDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SuiteScoreReport{}, err
	}
	rep := SuiteScoreReport{Schema: SuiteScoreSchema, Skills: len(suite.Skills), Results: []SuiteSkillScore{},
		RunSkills: []string{}, ReusedSkills: []string{}}
	own := Evidence{Source: DecisionRun, Suite: filepath.Base(suiteDir), Commit: suite.Commit}
	if run != nil {
		own.CompletedAt = run.CompletedAt
	}
	for _, e := range suite.Skills {
		var s SuiteSkillScore
		if d, ok := run.decision(e.Name); ok && d.Decision == DecisionReused {
			if s, err = scoreReused(suiteDir, suite, e, run); err != nil {
				return SuiteScoreReport{}, err
			}
			rep.ReusedSkills = append(rep.ReusedSkills, e.Name)
		} else {
			sr, err := Score(filepath.Join(suiteDir, filepath.FromSlash(e.Dir)))
			if err != nil {
				return SuiteScoreReport{}, err
			}
			s = suiteSkillScore(e.Name, sr, own)
			rep.RunSkills = append(rep.RunSkills, e.Name)
		}
		if s.Passed {
			rep.PassedSkills++
		} else {
			rep.FailedSkills++
		}
		rep.Trials += s.Trials
		rep.Invalid += s.Invalid
		rep.Missing += s.Missing
		rep.ProviderRefused += s.ProviderRefused
		rep.Waived += s.Waived
		rep.Results = append(rep.Results, s)
	}
	sort.Slice(rep.Results, func(i, j int) bool { return rep.Results[i].Name < rep.Results[j].Name })
	sort.Strings(rep.RunSkills)
	sort.Strings(rep.ReusedSkills)
	rep.Passed = rep.FailedSkills == 0
	return rep, nil
}

func suiteSkillScore(name string, sr ScoreReport, ev Evidence) SuiteSkillScore {
	s := SuiteSkillScore{Name: name, Verdict: sr.Verdict, Reason: sr.Reason, Trials: sr.Trials,
		Invalid: sr.Invalid, Missing: sr.Missing, ProviderRefused: sr.ProviderRefused, Waived: sr.Waived,
		FailingCases: failingCases(sr), Evidence: ev, Score: sr}
	if a := sr.Arms[ArmWithSkill]; a != nil {
		s.WithSkillPassRate = a.PassRate
	}
	s.Passed = skillPasses(sr)
	return s
}

// scoreReused re-verifies and scores a reused skill's copied evidence.
func scoreReused(suiteDir string, suite *SuitePlan, e SuiteSkillEntry, run *SuiteRunManifest) (SuiteSkillScore, error) {
	dir, m, err := verifyReusedCopy(suiteDir, e)
	if err != nil {
		return SuiteSkillScore{}, err
	}
	sr, err := Score(dir)
	if err != nil {
		return SuiteSkillScore{}, err
	}
	s := suiteSkillScore(e.Name, sr, Evidence{Source: DecisionReused, Suite: m.Suite, Commit: m.SuiteCommit, CompletedAt: m.CompletedAt})
	match := m.Identity.known() && m.Identity == run.Identity && sameFreshModel(suiteDir, suite, run, dir)
	if !match {
		s.Passed, s.Reason = false, ReasonReuseIdentityMismatch
	}
	return s, nil
}

// sameFreshModel reports whether every fresh trial of this suite reported the
// same observed provider/model as the reused evidence. A suite with no fresh
// trials relies on the run identity match (both known and equal).
func sameFreshModel(suiteDir string, suite *SuitePlan, run *SuiteRunManifest, reusedDir string) bool {
	want, _, ok := candidateModels(reusedDir)
	if !ok {
		return false
	}
	for _, e := range suite.Skills {
		if d, _ := run.decision(e.Name); d.Decision != DecisionRun {
			continue
		}
		trial, _, err := observedModels(filepath.Join(suiteDir, filepath.FromSlash(e.Dir)))
		if err != nil {
			return false
		}
		for m := range trial {
			if m != want {
				return false
			}
		}
	}
	return true
}

// failingCases are the case IDs of with_skill trials that did not pass.
// Waived provider-refused trials are excluded.
func failingCases(sr ScoreReport) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, r := range sr.Results {
		if r.Status == StatusProviderRefused && r.Waived {
			continue
		}
		if r.Arm == ArmWithSkill && (r.Status != StatusOK || !r.Pass) && !seen[r.Case] {
			seen[r.Case] = true
			out = append(out, r.Case)
		}
	}
	sort.Strings(out)
	return out
}

// Text renders the report for a terminal.
func (r SuiteScoreReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "suite: %d skills, %d passed, %d failed; %d trials, %d invalid, %d missing",
		r.Skills, r.PassedSkills, r.FailedSkills, r.Trials, r.Invalid, r.Missing)
	if r.ProviderRefused > 0 {
		fmt.Fprintf(&b, ", %d provider-refused (%d waived)", r.ProviderRefused, r.Waived)
	}
	b.WriteByte('\n')
	for _, s := range r.Results {
		state := "pass"
		if !s.Passed {
			state = "FAIL"
		}
		fmt.Fprintf(&b, "  %-4s %-40s with_skill pass %.2f  verdict %s", state, s.Name, s.WithSkillPassRate, s.Verdict)
		if s.Evidence.Source == DecisionReused {
			fmt.Fprintf(&b, "  reused %s@%s", s.Evidence.Suite, shortCommit(s.Evidence.Commit))
		}
		if s.Reason == ReasonReuseIdentityMismatch {
			b.WriteString("  " + ReasonReuseIdentityMismatch)
		}
		if s.Invalid+s.Missing > 0 {
			fmt.Fprintf(&b, "  %d invalid, %d missing", s.Invalid, s.Missing)
		}
		if s.ProviderRefused > 0 {
			fmt.Fprintf(&b, "  %d provider-refused (%d waived)", s.ProviderRefused, s.Waived)
		}
		if len(s.FailingCases) > 0 {
			fmt.Fprintf(&b, "  failing: %s", strings.Join(s.FailingCases, ", "))
		}
		b.WriteByte('\n')
	}
	if r.Passed {
		b.WriteString("passed\n")
	} else {
		b.WriteString("failed\n")
	}
	return b.String()
}
