package skilleval

import (
	"context"
	"fmt"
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
	// Now is the clock for the default suite name; nil is time.Now.
	Now func() time.Time
}

// SuitePlan is suite.json: the frozen list of a suite's child plans.
type SuitePlan struct {
	Schema      string            `json:"schema"`
	Mode        string            `json:"mode"`
	Filter      []string          `json:"filter,omitempty"`
	AffectedRef string            `json:"affected_ref,omitempty"`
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
	selected, err := selectSkills(root, corpus, opts)
	if err != nil {
		return SuitePrepareResult{}, err
	}
	var shared []skillPackage
	if opts.Catalog != "" {
		if shared, err = collectCatalog(opts.Catalog, map[string]bool{}); err != nil {
			return SuitePrepareResult{}, err
		}
	}
	suite := SuitePlan{Schema: SuiteSchema, Mode: mode, Filter: opts.Filters, AffectedRef: opts.Affected, Repeats: opts.Repeats}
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
	out, err := planDir(PrepareOptions{Out: opts.Out, Now: opts.Now}, "suite")
	if err != nil {
		return SuitePrepareResult{}, err
	}
	if err := writeSuite(out, &suite, plans); err != nil {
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

// selectSkills applies --all or --affected, then narrows by --filter (which
// selects on its own when neither is set). It refuses an empty selection.
func selectSkills(root string, corpus []corpusSkill, opts SuiteOptions) ([]corpusSkill, error) {
	pick := map[string]bool{}
	switch {
	case opts.Affected != "":
		names, err := affectedSkills(root, opts.Affected, corpus)
		if err != nil {
			return nil, err
		}
		pick = names
	default:
		for _, s := range corpus {
			pick[s.name] = true
		}
	}
	var out []corpusSkill
	for _, s := range corpus {
		if pick[s.name] && matchesAny(opts.Filters, s.name) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, refusef("no owned skill matches the selection")
	}
	return out, nil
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

// writeSuite writes every child plan, then suite.json with their digests.
func writeSuite(out string, suite *SuitePlan, plans []staged) error {
	for _, d := range []string{out, filepath.Join(out, suiteSkills)} {
		if err := mkdirPrivate(d); err != nil {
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
	if s.Schema != SuiteSchema || len(s.Skills) == 0 || len(s.Skills) > maxSuiteSize {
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
	}
	return &s, nil
}

// SuiteRunSummary is RunSuite's result (schema lotan.skill.eval.suite.run/v1).
type SuiteRunSummary struct {
	Schema         string          `json:"schema"`
	Skills         int             `json:"skills"`
	Trials         int             `json:"trials"`
	Invalid        int             `json:"invalid"`
	Judged         int             `json:"judged"`
	JudgeInvalid   int             `json:"judge_invalid"`
	CostUSD        float64         `json:"cost_usd"`
	MaxCostUSD     float64         `json:"max_cost_usd"`
	BudgetExceeded bool            `json:"budget_exceeded"`
	BudgetReason   string          `json:"budget_reason,omitempty"`
	PerSkill       []SuiteSkillRun `json:"per_skill"`
}

// SuiteSkillRun is one child plan's share of a suite run.
type SuiteSkillRun struct {
	Name string `json:"name"`
	RunSummary
}

// Failed reports whether the suite run is not a clean, complete one.
func (s SuiteRunSummary) Failed() bool {
	return s.Invalid > 0 || s.JudgeInvalid > 0 || s.BudgetExceeded
}

// Text renders the summary for a terminal.
func (s SuiteRunSummary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d skills: %d trials, %d invalid, %d judged, %d judge invalid, $%.4f spent", s.Skills, s.Trials, s.Invalid, s.Judged, s.JudgeInvalid, s.CostUSD)
	if s.MaxCostUSD > 0 {
		fmt.Fprintf(&b, " of $%.4f", s.MaxCostUSD)
	}
	b.WriteByte('\n')
	if s.BudgetExceeded {
		fmt.Fprintf(&b, "budget exceeded: %s; unstarted trials are missing\n", s.BudgetReason)
	}
	return b.String()
}

// RunSuite runs every child plan of a suite once: all their trials share one
// RunParallel pool and one cost cap, then each child's rubric cases are
// judged. It refuses (ErrRefused) without approval, on a tampered suite or
// child plan and when any child has already run, before anything starts.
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
	units := make([]*runUnit, 0, len(suite.Skills))
	for _, e := range suite.Skills {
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
	prices, err := loadPrices(opts)
	if err != nil {
		return SuiteRunSummary{}, err
	}
	if err := createRecords(units, opts.JudgeOnly); err != nil {
		return SuiteRunSummary{}, err
	}
	b := &budget{max: opts.MaxCostUSD, prices: prices}
	err = execute(ctx, units, opts, b)
	sum := SuiteRunSummary{Schema: SuiteRunSchema, Skills: len(units), CostUSD: b.spent, MaxCostUSD: opts.MaxCostUSD,
		BudgetExceeded: b.exceeded, BudgetReason: b.reason, PerSkill: []SuiteSkillRun{}}
	for _, u := range units {
		sum.Trials += u.sum.Trials
		sum.Invalid += u.sum.Invalid
		sum.Judged += u.sum.Judged
		sum.JudgeInvalid += u.sum.JudgeInvalid
		sum.PerSkill = append(sum.PerSkill, SuiteSkillRun{Name: u.name, RunSummary: u.sum})
	}
	return sum, err
}

// SuiteScoreReport is ScoreSuite's result (schema
// lotan.skill.eval.suite.score/v1).
type SuiteScoreReport struct {
	Schema       string            `json:"schema"`
	Passed       bool              `json:"passed"`
	Skills       int               `json:"skills"`
	PassedSkills int               `json:"passed_skills"`
	FailedSkills int               `json:"failed_skills"`
	Trials       int               `json:"trials"`
	Invalid      int               `json:"invalid"`
	Missing      int               `json:"missing"`
	Results      []SuiteSkillScore `json:"results"`
}

// SuiteSkillScore is one child plan's blind score and whether it passes:
// no invalid or missing trial, every with_skill trial passing and no reject
// verdict.
type SuiteSkillScore struct {
	Name              string      `json:"name"`
	Passed            bool        `json:"passed"`
	Verdict           string      `json:"verdict"`
	Reason            string      `json:"reason"`
	Trials            int         `json:"trials"`
	Invalid           int         `json:"invalid"`
	Missing           int         `json:"missing"`
	WithSkillPassRate float64     `json:"with_skill_pass_rate"`
	FailingCases      []string    `json:"failing_cases"`
	Score             ScoreReport `json:"score"`
}

// ScoreSuite verifies the suite's frozen child digests, scores every child
// blind with Score and aggregates them. A tampered suite, child plan, record
// or judgment is refused (ErrRefused).
func ScoreSuite(suiteDir string) (SuiteScoreReport, error) {
	suite, err := loadSuite(suiteDir)
	if err != nil {
		return SuiteScoreReport{}, err
	}
	rep := SuiteScoreReport{Schema: SuiteScoreSchema, Skills: len(suite.Skills), Results: []SuiteSkillScore{}}
	for _, e := range suite.Skills {
		sr, err := Score(filepath.Join(suiteDir, filepath.FromSlash(e.Dir)))
		if err != nil {
			return SuiteScoreReport{}, err
		}
		s := SuiteSkillScore{Name: e.Name, Verdict: sr.Verdict, Reason: sr.Reason, Trials: sr.Trials,
			Invalid: sr.Invalid, Missing: sr.Missing, FailingCases: failingCases(sr), Score: sr}
		if a := sr.Arms[ArmWithSkill]; a != nil {
			s.WithSkillPassRate = a.PassRate
		}
		s.Passed = sr.Invalid == 0 && sr.Missing == 0 && sr.Arms[ArmWithSkill] != nil &&
			s.WithSkillPassRate == 1.0 && sr.Verdict != VerdictReject
		if s.Passed {
			rep.PassedSkills++
		} else {
			rep.FailedSkills++
		}
		rep.Trials += sr.Trials
		rep.Invalid += sr.Invalid
		rep.Missing += sr.Missing
		rep.Results = append(rep.Results, s)
	}
	sort.Slice(rep.Results, func(i, j int) bool { return rep.Results[i].Name < rep.Results[j].Name })
	rep.Passed = rep.FailedSkills == 0
	return rep, nil
}

// failingCases are the case IDs of with_skill trials that did not pass.
func failingCases(sr ScoreReport) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, r := range sr.Results {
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
	fmt.Fprintf(&b, "suite: %d skills, %d passed, %d failed; %d trials, %d invalid, %d missing\n",
		r.Skills, r.PassedSkills, r.FailedSkills, r.Trials, r.Invalid, r.Missing)
	for _, s := range r.Results {
		state := "pass"
		if !s.Passed {
			state = "FAIL"
		}
		fmt.Fprintf(&b, "  %-4s %-40s with_skill pass %.2f  verdict %s", state, s.Name, s.WithSkillPassRate, s.Verdict)
		if s.Invalid+s.Missing > 0 {
			fmt.Fprintf(&b, "  %d invalid, %d missing", s.Invalid, s.Missing)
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
