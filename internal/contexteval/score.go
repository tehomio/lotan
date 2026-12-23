package contexteval

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
)

// ScoreReport is Score's result (schema lotan.context.eval.score/v1).
type ScoreReport struct {
	Schema  string               `json:"schema"`
	Kind    string               `json:"kind"`
	Targets []string             `json:"targets"`
	Verdict string               `json:"verdict"`
	Reason  string               `json:"reason"`
	Trials  int                  `json:"trials"`
	Invalid int                  `json:"invalid"`
	Missing int                  `json:"missing"`
	Arms    map[string]*ArmStats `json:"arms"`
	Lift    Lift                 `json:"lift"`
	Digests map[string]string    `json:"digests"`
	Results []TrialResult        `json:"results"`
	Repeats int                  `json:"repeats"`
	Rubrics map[string]string    `json:"rubric_digests"`
}

// TrialResult is one trial's blind grade, joined with its arm.
type TrialResult struct {
	Trial  string `json:"trial"`
	Case   string `json:"case"`
	Mode   string `json:"mode"`
	Arm    string `json:"arm"`
	Pair   int    `json:"pair"`
	Status string `json:"status"`
	// Quality is the outcome, process and style pillars; Efficiency the
	// efficiency pillar. Both are graded identically for every arm.
	Quality          bool      `json:"quality_pass"`
	Efficiency       bool      `json:"efficiency_pass"`
	Pass             bool      `json:"pass"`
	Failures         []Failure `json:"failures"`
	FirstFailingStep *Failure  `json:"first_failing_step,omitempty"`
	record           *Record
}

// ArmStats aggregates one arm.
type ArmStats struct {
	Context bool `json:"context"`
	// ContextFiles and ContextBytes size the context the arm carries into
	// every session.
	ContextFiles    int                   `json:"context_files"`
	ContextBytes    int                   `json:"context_bytes"`
	Model           string                `json:"model,omitempty"`
	Thinking        string                `json:"thinking,omitempty"`
	Runs            int                   `json:"runs"`
	Valid           int                   `json:"valid"`
	QualityPassRate float64               `json:"quality_pass_rate"`
	QualityCI95     [2]float64            `json:"quality_ci95"`
	PassRate        float64               `json:"pass_rate"`
	Modes           map[string]*ModeStats `json:"modes"`
	Efficiency      EfficiencyStats       `json:"efficiency"`
}

// ModeStats aggregates one arm's trials of one case mode.
type ModeStats struct {
	Runs            int       `json:"runs"`
	Valid           int       `json:"valid"`
	QualityPassRate float64   `json:"quality_pass_rate"`
	PassRate        float64   `json:"pass_rate"`
	PassAtK         []float64 `json:"pass_at_k"`
	PassPowK        []float64 `json:"pass_pow_k"`
}

// EfficiencyStats are per-trial means over an arm's valid trials.
type EfficiencyStats struct {
	PassRate       float64  `json:"pass_rate"`
	MeanWallMS     float64  `json:"mean_wall_ms"`
	MeanTokens     float64  `json:"mean_tokens"`
	MeanInput      float64  `json:"mean_input_tokens"`
	MeanCacheRead  float64  `json:"mean_cache_read_tokens"`
	MeanCacheWrite float64  `json:"mean_cache_write_tokens"`
	MeanTurns      float64  `json:"mean_turns"`
	CacheHitRatio  *float64 `json:"cache_hit_ratio,omitempty"`
}

// Lift compares the candidate arm with the baseline arm. DeltaContextBytes,
// DeltaInputTokens and DeltaCacheWriteTokens are the context cost: the
// always-loaded bytes, the uncached prompt tokens and the cache writes the
// candidate adds per trial.
type Lift struct {
	Candidate             string             `json:"candidate"`
	Baseline              string             `json:"baseline"`
	DeltaQualityPassRate  float64            `json:"delta_quality_pass_rate"`
	DeltaPassRate         map[string]float64 `json:"delta_pass_rate"`
	Wins                  int                `json:"wins"`
	Losses                int                `json:"losses"`
	Ties                  int                `json:"ties"`
	SignTestP             float64            `json:"sign_test_p"`
	DeltaContextBytes     int                `json:"delta_context_bytes"`
	DeltaTokens           float64            `json:"delta_tokens"`
	DeltaTurns            float64            `json:"delta_turns"`
	DeltaWallMS           float64            `json:"delta_wall_ms"`
	DeltaInputTokens      float64            `json:"delta_input_tokens"`
	DeltaCacheWriteTokens float64            `json:"delta_cache_write_tokens"`
	DeltaCacheHitRatio    *float64           `json:"delta_cache_hit_ratio,omitempty"`
	DeltaEfficiency       float64            `json:"delta_efficiency_pass_rate"`
}

// Score grades a plan offline. It verifies the plan's frozen digests and
// every record's and judgment's digest, grades every trial blind, and only
// then joins private/mapping.json (whose arm context files it verifies too).
// A tampered plan, record or judgment is refused (ErrRefused); invalid or
// missing trials are reported, not refused.
func Score(planDir string) (ScoreReport, error) {
	plan, err := loadPlan(planDir)
	if err != nil {
		return ScoreReport{}, err
	}
	results, err := gradeBlind(planDir, plan)
	if err != nil {
		return ScoreReport{}, err
	}
	mapping, err := loadMapping(planDir, plan)
	if err != nil {
		return ScoreReport{}, err
	}
	if err := loadPrivate(planDir, mapping); err != nil {
		return ScoreReport{}, err
	}
	rep := ScoreReport{Schema: ScoreSchema, Kind: mapping.Kind, Targets: plan.Targets, Repeats: plan.Repeats,
		Arms: map[string]*ArmStats{}, Digests: map[string]string{}, Rubrics: plan.RubricDigests}
	for name, a := range mapping.Arms {
		rep.Arms[name] = &ArmStats{Context: a.Context, ContextFiles: len(a.Files), ContextBytes: a.bytes(),
			Model: a.Model, Thinking: a.Thinking, Modes: map[string]*ModeStats{}}
		if a.Context {
			rep.Digests[name] = a.SHA256
		}
	}
	for i := range results {
		r := &results[i]
		r.Arm = mapping.Trials[r.Trial]
		switch r.Status {
		case StatusMissing:
			rep.Missing++
		case StatusInvalid:
			rep.Invalid++
		}
	}
	rep.Results, rep.Trials = results, len(results)
	aggregate(&rep, plan)
	rep.Lift = lift(&rep)
	verdict(&rep)
	return rep, nil
}

// gradeBlind grades every trial's four pillars from plan.json, records and
// judgments only.
func gradeBlind(planDir string, plan *Plan) ([]TrialResult, error) {
	out := make([]TrialResult, 0, len(plan.Trials))
	for _, t := range plan.Trials {
		c, _ := plan.caseByID(t.Case)
		r := TrialResult{Trial: t.ID, Case: c.ID, Mode: c.Mode, Pair: t.Pair, Status: StatusOK, Failures: []Failure{}}
		rec, err := readRecord(planDir, t.ID)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			r.Status = StatusMissing
			out = append(out, r)
			continue
		case err != nil:
			return nil, refusef("record %s: %v", t.ID, err)
		case rec.Trial != t.ID || rec.Case != c.ID || rec.CaseDigest != plan.CaseDigests[c.ID]:
			return nil, refusef("record %s does not match the frozen case %s", t.ID, c.ID)
		}
		r.record = &rec
		if rec.Status != StatusOK {
			r.Status = StatusInvalid
			out = append(out, r)
			continue
		}
		var j *Judgment
		if c.Expect.Rubric != nil {
			if j, err = readJudgment(planDir, t.ID, plan.RubricDigests[c.ID]); err != nil {
				return nil, err
			}
			if j == nil || j.Status != StatusOK {
				r.Status = StatusInvalid
				out = append(out, r)
				continue
			}
		}
		r.Failures = evalcore.EvaluatePillars(c.Expect, &rec.TrialOutput, j)
		r.Quality, r.Efficiency = evalcore.PillarPass(r.Failures)
		r.Pass = r.Quality && r.Efficiency
		r.FirstFailingStep = evalcore.FirstFailingStep(r.Failures)
		out = append(out, r)
	}
	return out, nil
}

// readJudgment returns nil when the trial was not judged, and refuses a
// judgment of another trial or against another rubric.
func readJudgment(planDir, id, digest string) (*Judgment, error) {
	var j Judgment
	err := evalcore.ReadJSON(filepath.Join(planDir, "judgments", id+".json"), evalcore.MaxRecordBytes, &j)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, refusef("judgment %s: %v", id, err)
	}
	if j.Trial != id || j.RubricDigest != digest {
		return nil, refusef("judgment %s was not made against the frozen rubric", id)
	}
	return &j, nil
}

type armAcc struct {
	quality, pass, eff                        int
	wall, tokens, input, cread, cwrite, turns float64
}

func aggregate(rep *ScoreReport, plan *Plan) {
	accs := map[string]*armAcc{}
	perCase := map[[2]string][2]int{} // arm, case -> valid, pass
	for _, r := range rep.Results {
		a := rep.Arms[r.Arm]
		if accs[r.Arm] == nil {
			accs[r.Arm] = &armAcc{}
		}
		x := accs[r.Arm]
		m := a.Modes[r.Mode]
		if m == nil {
			m = &ModeStats{}
			a.Modes[r.Mode] = m
		}
		a.Runs++
		m.Runs++
		if r.Status != StatusOK {
			continue
		}
		a.Valid++
		m.Valid++
		x.quality += b2i(r.Quality)
		x.pass += b2i(r.Pass)
		x.eff += b2i(r.Efficiency)
		m.QualityPassRate += float64(b2i(r.Quality))
		m.PassRate += float64(b2i(r.Pass))
		u := r.record.Usage
		x.wall += float64(r.record.WallMS)
		x.tokens += float64(u.TotalTokens)
		x.input += float64(u.Input)
		x.cread += float64(u.CacheRead)
		x.cwrite += float64(u.CacheWrite)
		x.turns += float64(r.record.Turns)
		k := [2]string{r.Arm, r.Case}
		v := perCase[k]
		perCase[k] = [2]int{v[0] + 1, v[1] + b2i(r.Pass)}
	}
	for name, a := range rep.Arms {
		x := accs[name]
		if x == nil {
			x = &armAcc{}
		}
		n := float64(max(a.Valid, 1))
		a.QualityPassRate = evalcore.Rate(x.quality, a.Valid)
		a.QualityCI95 = evalcore.Wilson(a.Valid, x.quality)
		a.PassRate = evalcore.Rate(x.pass, a.Valid)
		a.Efficiency = EfficiencyStats{PassRate: evalcore.Rate(x.eff, a.Valid), MeanWallMS: x.wall / n, MeanTokens: x.tokens / n,
			MeanInput: x.input / n, MeanCacheRead: x.cread / n, MeanCacheWrite: x.cwrite / n, MeanTurns: x.turns / n}
		if d := x.input + x.cread + x.cwrite; d > 0 {
			v := x.cread / d
			a.Efficiency.CacheHitRatio = &v
		}
		for mode, m := range a.Modes {
			m.QualityPassRate /= float64(max(m.Valid, 1))
			m.PassRate /= float64(max(m.Valid, 1))
			m.PassAtK, m.PassPowK = passK(plan, name, mode, perCase)
		}
	}
}

// passK averages per-case pass@k and pass^k over the mode's cases that have
// at least k valid runs, for k = 1..repeats.
func passK(plan *Plan, arm, mode string, perCase map[[2]string][2]int) ([]float64, []float64) {
	at, pow := make([]float64, plan.Repeats), make([]float64, plan.Repeats)
	for k := 1; k <= plan.Repeats; k++ {
		cases := 0
		for _, c := range plan.Cases {
			v := perCase[[2]string{arm, c.ID}]
			if c.Mode != mode || v[0] < k {
				continue
			}
			cases++
			at[k-1] += evalcore.PassAtK(v[0], v[1], k)
			pow[k-1] += evalcore.PassPowK(v[0], v[1], k)
		}
		if cases > 0 {
			at[k-1] /= float64(cases)
			pow[k-1] /= float64(cases)
		}
	}
	return at, pow
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func armNames(kind string) (cand, base string) {
	if kind == KindAB {
		return ArmNew, ArmOld
	}
	return ArmWithContext, ArmWithoutContext
}

// modeMetric is what a per-mode delta compares: the quality pillars in an
// ablation, the full pass (efficiency included) in an A/B.
func modeMetric(kind string, m *ModeStats) float64 {
	if kind == KindAB {
		return m.PassRate
	}
	return m.QualityPassRate
}

func lift(rep *ScoreReport) Lift {
	cn, bn := armNames(rep.Kind)
	c, b := rep.Arms[cn], rep.Arms[bn]
	ce, be := c.Efficiency, b.Efficiency
	l := Lift{Candidate: cn, Baseline: bn, DeltaPassRate: map[string]float64{},
		DeltaQualityPassRate:  c.QualityPassRate - b.QualityPassRate,
		DeltaContextBytes:     c.ContextBytes - b.ContextBytes,
		DeltaTokens:           ce.MeanTokens - be.MeanTokens,
		DeltaTurns:            ce.MeanTurns - be.MeanTurns,
		DeltaWallMS:           ce.MeanWallMS - be.MeanWallMS,
		DeltaInputTokens:      ce.MeanInput - be.MeanInput,
		DeltaCacheWriteTokens: ce.MeanCacheWrite - be.MeanCacheWrite,
		DeltaEfficiency:       ce.PassRate - be.PassRate,
	}
	if ce.CacheHitRatio != nil && be.CacheHitRatio != nil {
		v := *ce.CacheHitRatio - *be.CacheHitRatio
		l.DeltaCacheHitRatio = &v
	}
	for mode, cm := range c.Modes {
		if bm := b.Modes[mode]; bm != nil && cm.Valid > 0 && bm.Valid > 0 {
			l.DeltaPassRate[mode] = modeMetric(rep.Kind, cm) - modeMetric(rep.Kind, bm)
		}
	}
	pairs := map[int][2]*TrialResult{}
	for i := range rep.Results {
		r := &rep.Results[i]
		p := pairs[r.Pair]
		if r.Arm == cn {
			p[0] = r
		} else {
			p[1] = r
		}
		pairs[r.Pair] = p
	}
	for _, p := range pairs {
		if p[0] == nil || p[1] == nil || p[0].Status != StatusOK || p[1].Status != StatusOK {
			continue
		}
		cv, bv := p[0].Quality, p[1].Quality
		if rep.Kind == KindAB {
			cv, bv = p[0].Pass, p[1].Pass
		}
		switch {
		case cv && !bv:
			l.Wins++
		case bv && !cv:
			l.Losses++
		default:
			l.Ties++
		}
	}
	l.SignTestP = evalcore.SignTest(l.Wins, l.Losses)
	return l
}

// verdict applies evalcore's mutually exclusive precedence: run-more on any
// invalid or missing trial, then reject, revise, keep, and run-more on a tie.
// A per-mode pass-rate drop and an efficiency drop are regressions. An
// ablation rejects a context edit with no positive lift that still costs
// tokens or turns.
func verdict(rep *ScoreReport) {
	l := rep.Lift
	in := evalcore.VerdictInput{Incomplete: rep.Invalid + rep.Missing, Paired: rep.Kind == KindAB, Subject: "context",
		DeltaQuality: l.DeltaQualityPassRate, DeltaTokens: l.DeltaTokens, DeltaTurns: l.DeltaTurns}
	modes := make([]string, 0, len(l.DeltaPassRate))
	for mode := range l.DeltaPassRate {
		modes = append(modes, mode)
	}
	sort.Strings(modes)
	for _, mode := range modes {
		switch evalcore.Sign(l.DeltaPassRate[mode]) {
		case -1:
			in.Regressions = append(in.Regressions, mode+" pass rate")
		case 1:
			in.Improved = true
		}
	}
	if evalcore.Sign(l.DeltaEfficiency) < 0 {
		in.Regressions = append(in.Regressions, "efficiency limits")
	}
	rep.Verdict, rep.Reason = evalcore.Decide(in)
}

// Text renders the report for a terminal.
func (r ScoreReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s plan for %s: %d trials, %d invalid, %d missing\n", r.Kind, strings.Join(r.Targets, ", "), r.Trials, r.Invalid, r.Missing)
	names := make([]string, 0, len(r.Arms))
	for n := range r.Arms {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := r.Arms[n]
		fmt.Fprintf(&b, "  %-15s quality %.2f [%.2f, %.2f]  pass %.2f  context %d B  tokens %.0f  turns %.1f\n", n,
			a.QualityPassRate, a.QualityCI95[0], a.QualityCI95[1], a.PassRate, a.ContextBytes, a.Efficiency.MeanTokens, a.Efficiency.MeanTurns)
	}
	l := r.Lift
	fmt.Fprintf(&b, "lift %s vs %s: quality %+.2f  W/L/T %d/%d/%d (p=%.3f)  context %+d B  tokens %+.0f  input %+.0f  turns %+.1f\n",
		l.Candidate, l.Baseline, l.DeltaQualityPassRate, l.Wins, l.Losses, l.Ties, l.SignTestP, l.DeltaContextBytes, l.DeltaTokens, l.DeltaInputTokens, l.DeltaTurns)
	fmt.Fprintf(&b, "verdict: %s: %s\n", r.Verdict, r.Reason)
	return b.String()
}
