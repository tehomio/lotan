package skilleval

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/skillstd"
)

// ActivationThreshold is the share of a skill-bearing arm's trigger (and
// anti-trigger) trials whose skill read must match the case's expectation
// for activation to hold.
const ActivationThreshold = 0.8

// Pillars. Activation is the skill-only pillar: whether a skill-bearing arm
// read the skill when the case expected it to.
const (
	PillarOutcome    = evalcore.PillarOutcome
	PillarProcess    = evalcore.PillarProcess
	PillarStyle      = evalcore.PillarStyle
	PillarEfficiency = evalcore.PillarEfficiency
	PillarActivation = "activation"
)

// Trial result statuses beyond StatusOK and StatusInvalid.
const StatusMissing = evalcore.StatusMissing

// ScoreReport is Score's result (schema lotan.skill.eval.score/v1).
type ScoreReport struct {
	Schema          string               `json:"schema"`
	Kind            string               `json:"kind"`
	Skill           string               `json:"skill"`
	Verdict         string               `json:"verdict"`
	Reason          string               `json:"reason"`
	Trials          int                  `json:"trials"`
	Invalid         int                  `json:"invalid"`
	Missing         int                  `json:"missing"`
	ProviderRefused int                  `json:"provider_refused"`
	Waived          int                  `json:"waived"`
	Arms            map[string]*ArmStats `json:"arms"`
	Lift            Lift                 `json:"lift"`
	Digests         map[string]string    `json:"digests"`
	Results         []TrialResult        `json:"results"`
	Catalog         []string             `json:"catalog"`
	Repeats         int                  `json:"repeats"`
	Rubrics         map[string]string    `json:"rubric_digests"`
}

// UnwaivedProviderRefused returns the number of provider-refused trials that
// do not carry a verified waiver.
func (r ScoreReport) UnwaivedProviderRefused() int {
	return r.ProviderRefused - r.Waived
}

// TrialResult is one trial's blind grade, joined with its arm.
type TrialResult struct {
	Trial         string       `json:"trial"`
	Case          string       `json:"case"`
	Mode          string       `json:"mode"`
	Arm           string       `json:"arm"`
	Pair          int          `json:"pair"`
	Status        string       `json:"status"`
	RefusalReason string       `json:"refusal_reason,omitempty"`
	Waived        bool         `json:"waived,omitempty"`
	Waiver        *TrialWaiver `json:"waiver,omitempty"`
	// Quality is task-comparable: outcome, style and the process
	// assertions other than skill_read, identical for every arm.
	Quality    bool `json:"quality_pass"`
	Efficiency bool `json:"efficiency_pass"`
	// Activation is whether the skill read matched the case's expectation;
	// nil when unchecked (a loaded case, or an arm without the skill).
	Activation *bool `json:"activation,omitempty"`
	// Pass is Quality, Efficiency and Activation (when checked) together.
	Pass             bool      `json:"pass"`
	SkillRead        bool      `json:"skill_read"`
	Failures         []Failure `json:"failures"`
	FirstFailingStep *Failure  `json:"first_failing_step,omitempty"`
	record           *Record
}

// Failure is one failed check. Step is the 1-based trajectory step it is
// attributed to; 0 means the final answer or the run as a whole.
type Failure = evalcore.Failure

// ArmStats aggregates one arm.
type ArmStats struct {
	Skill           bool                  `json:"skill"`
	Runs            int                   `json:"runs"`
	Valid           int                   `json:"valid"`
	QualityPassRate float64               `json:"quality_pass_rate"`
	QualityCI95     [2]float64            `json:"quality_ci95"`
	PassRate        float64               `json:"pass_rate"`
	ActivationRate  *float64              `json:"activation_rate,omitempty"`
	Modes           map[string]*ModeStats `json:"modes"`
	Efficiency      EfficiencyStats       `json:"efficiency"`
}

// ModeStats aggregates one arm's trials of one case mode.
type ModeStats struct {
	Runs            int       `json:"runs"`
	Valid           int       `json:"valid"`
	QualityPassRate float64   `json:"quality_pass_rate"`
	PassRate        float64   `json:"pass_rate"`
	ActivationRate  *float64  `json:"activation_rate,omitempty"`
	PassAtK         []float64 `json:"pass_at_k"`
	PassPowK        []float64 `json:"pass_pow_k"`
	activation      [2]int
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

// Lift compares the candidate arm with the baseline arm.
type Lift struct {
	Candidate            string             `json:"candidate"`
	Baseline             string             `json:"baseline"`
	DeltaQualityPassRate float64            `json:"delta_quality_pass_rate"`
	DeltaPassRate        map[string]float64 `json:"delta_pass_rate"`
	Wins                 int                `json:"wins"`
	Losses               int                `json:"losses"`
	Ties                 int                `json:"ties"`
	SignTestP            float64            `json:"sign_test_p"`
	DeltaTokens          float64            `json:"delta_tokens"`
	DeltaTurns           float64            `json:"delta_turns"`
	DeltaWallMS          float64            `json:"delta_wall_ms"`
	DeltaCacheHitRatio   *float64           `json:"delta_cache_hit_ratio,omitempty"`
	DeltaEfficiency      float64            `json:"delta_efficiency_pass_rate"`
}

// Score grades a plan offline. It verifies the plan's frozen digests and
// every record's and judgment's digest, grades every trial blind, and only
// then joins private/mapping.json. A tampered plan, record or judgment is
// refused (ErrRefused); invalid or missing trials are reported, not refused.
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
	rep := ScoreReport{Schema: ScoreSchema, Kind: mapping.Kind, Skill: plan.Skill, Repeats: plan.Repeats,
		Arms: map[string]*ArmStats{}, Digests: map[string]string{}, Rubrics: plan.RubricDigests, Catalog: []string{}}
	for arm, a := range mapping.Arms {
		rep.Arms[arm] = &ArmStats{Skill: a.Skill, Modes: map[string]*ModeStats{}}
		if a.Skill {
			rep.Digests[arm] = a.SHA256
		}
	}
	for _, c := range mapping.Catalog {
		rep.Catalog = append(rep.Catalog, c.Name)
	}
	for i := range results {
		r := &results[i]
		r.Arm = mapping.Trials[r.Trial]
		join(r, plan, mapping.Arms[r.Arm].Skill)
		switch r.Status {
		case StatusMissing:
			rep.Missing++
		case StatusInvalid:
			rep.Invalid++
		case StatusProviderRefused:
			rep.ProviderRefused++
			if r.Waived {
				rep.Waived++
			}
		}
	}
	rep.Results, rep.Trials = results, len(results)
	aggregate(&rep, plan)
	rep.Lift = lift(&rep)
	rep.Verdict, rep.Reason = verdict(&rep)
	return rep, nil
}

// gradeBlind grades every trial from plan.json, records, judgments, run.json
// and waivers only.
func gradeBlind(planDir string, plan *Plan) ([]TrialResult, error) {
	waivers, err := loadWaivers(planDir, plan)
	if err != nil {
		return nil, err
	}
	manifest, err := readRunManifest(planDir, plan)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if errors.Is(err, fs.ErrNotExist) {
		manifest = nil
	}
	if manifest == nil && len(waivers) > 0 {
		return nil, refusef("waivers require a valid run manifest")
	}
	out := make([]TrialResult, 0, len(plan.Trials))
	for _, t := range plan.Trials {
		c, _ := plan.caseByID(t.Case)
		r := TrialResult{Trial: t.ID, Case: c.ID, Mode: c.Mode, Pair: t.Pair, Status: StatusOK, Failures: []Failure{}}
		w, hasWaiver := waivers[t.ID]
		rec, err := readRecord(planDir, t.ID)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if hasWaiver {
				return nil, refusef("waiver %s: record is missing", t.ID)
			}
			if manifest != nil && manifest.Files["records/"+t.ID+".json"] != "" {
				return nil, refusef("record %s: missing from disk but present in run manifest", t.ID)
			}
			r.Status = StatusMissing
			out = append(out, r)
			continue
		case err != nil:
			return nil, refusef("record %s: %v", t.ID, err)
		case rec.Trial != t.ID || rec.Case != c.ID || rec.CaseDigest != plan.CaseDigests[c.ID]:
			return nil, refusef("record %s does not match the frozen case %s", t.ID, c.ID)
		}
		var recSum string
		if manifest != nil {
			recSum, err = verifyRecordAgainstManifest(planDir, manifest, t.ID)
			if err != nil {
				return nil, err
			}
		}
		r.record, r.SkillRead = &rec, rec.SkillRead
		if hasWaiver {
			if rec.Status != StatusProviderRefused {
				return nil, refusef("waiver %s: trial status is %q, not %q", t.ID, rec.Status, StatusProviderRefused)
			}
			if recSum != w.RecordSHA256 {
				return nil, refusef("waiver %s: record digest does not match waiver", t.ID)
			}
			r.Status = StatusProviderRefused
			r.RefusalReason = rec.RefusalReason
			r.Waived = true
			r.Waiver = &TrialWaiver{
				Reason:       w.Reason,
				Actor:        w.Actor,
				WaivedAt:     w.WaivedAt,
				RecordSHA256: w.RecordSHA256,
			}
			out = append(out, r)
			continue
		}
		if rec.Status == StatusProviderRefused {
			r.Status = StatusProviderRefused
			r.RefusalReason = rec.RefusalReason
			out = append(out, r)
			continue
		}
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
		out = append(out, r)
	}
	return out, nil
}

// readJudgment returns nil when the trial was not judged, and refuses a
// judgment of another trial or against another rubric.
func readJudgment(planDir, id, digest string) (*Judgment, error) {
	var j Judgment
	err := readJSON(filepath.Join(planDir, "judgments", id+".json"), maxRecordBytes, &j)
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

// join applies what needs the arm: the skill_read activation check, only on
// an arm that carries the skill. A baseline without the skill is never
// failed for not reading it.
func join(r *TrialResult, plan *Plan, skill bool) {
	if r.Status != StatusOK {
		return
	}
	c, _ := plan.caseByID(r.Case)
	if want := c.ExpectedSkillRead(); skill && want != nil {
		ok := r.SkillRead == *want
		r.Activation = &ok
		if !ok {
			r.Failures = append(r.Failures, Failure{Pillar: PillarActivation, Check: "skill_read",
				Detail: fmt.Sprintf("skill read %t, expected %t", r.SkillRead, *want)})
		}
	}
	r.Quality, r.Efficiency = evalcore.PillarPass(r.Failures)
	r.Pass = r.Quality && r.Efficiency && (r.Activation == nil || *r.Activation)
	r.FirstFailingStep = evalcore.FirstFailingStep(r.Failures)
}

func aggregate(rep *ScoreReport, plan *Plan) {
	type acc struct {
		quality, pass, eff, act, actN           int
		wall, tokens, input, cread, cwrite, trn float64
	}
	accs := map[string]*acc{}
	perCase := map[[2]string][2]int{} // arm, case -> valid, pass
	for _, r := range rep.Results {
		a := rep.Arms[r.Arm]
		if accs[r.Arm] == nil {
			accs[r.Arm] = &acc{}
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
		if r.Activation != nil {
			x.actN++
			x.act += b2i(*r.Activation)
			m.activation[0]++
			m.activation[1] += b2i(*r.Activation)
		}
		u := r.record.Usage
		x.wall += float64(r.record.WallMS)
		x.tokens += float64(u.TotalTokens)
		x.input += float64(u.Input)
		x.cread += float64(u.CacheRead)
		x.cwrite += float64(u.CacheWrite)
		x.trn += float64(r.record.Turns)
		k := [2]string{r.Arm, r.Case}
		v := perCase[k]
		perCase[k] = [2]int{v[0] + 1, v[1] + b2i(r.Pass)}
	}
	for arm, a := range rep.Arms {
		x := accs[arm]
		if x == nil {
			x = &acc{}
		}
		n := float64(max(a.Valid, 1))
		a.QualityPassRate = evalcore.Rate(x.quality, a.Valid)
		a.QualityCI95 = evalcore.Wilson(a.Valid, x.quality)
		a.PassRate = evalcore.Rate(x.pass, a.Valid)
		if x.actN > 0 {
			v := evalcore.Rate(x.act, x.actN)
			a.ActivationRate = &v
		}
		a.Efficiency = EfficiencyStats{PassRate: evalcore.Rate(x.eff, a.Valid), MeanWallMS: x.wall / n, MeanTokens: x.tokens / n,
			MeanInput: x.input / n, MeanCacheRead: x.cread / n, MeanCacheWrite: x.cwrite / n, MeanTurns: x.trn / n}
		if d := x.input + x.cread + x.cwrite; d > 0 {
			v := x.cread / d
			a.Efficiency.CacheHitRatio = &v
		}
		for mode, m := range a.Modes {
			m.QualityPassRate /= float64(max(m.Valid, 1))
			m.PassRate /= float64(max(m.Valid, 1))
			if m.activation[0] > 0 {
				v := evalcore.Rate(m.activation[1], m.activation[0])
				m.ActivationRate = &v
			}
			m.PassAtK, m.PassPowK = passK(plan, arm, mode, perCase)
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

func arms(kind string) (cand, base string) {
	if kind == KindAB {
		return ArmNew, ArmOld
	}
	return ArmWithSkill, ArmWithoutSkill
}

// modeMetric is what a per-mode delta compares: task-comparable quality in
// an ablation (the baseline cannot read a skill it lacks), the full pass in
// an A/B where both arms carry the skill.
func modeMetric(kind string, m *ModeStats) float64 {
	if kind == KindAB {
		return m.PassRate
	}
	return m.QualityPassRate
}

func lift(rep *ScoreReport) Lift {
	cn, bn := arms(rep.Kind)
	c, b := rep.Arms[cn], rep.Arms[bn]
	l := Lift{Candidate: cn, Baseline: bn, DeltaPassRate: map[string]float64{}}
	if c.Valid > 0 && b.Valid > 0 {
		l.DeltaQualityPassRate = c.QualityPassRate - b.QualityPassRate
		l.DeltaTokens = c.Efficiency.MeanTokens - b.Efficiency.MeanTokens
		l.DeltaTurns = c.Efficiency.MeanTurns - b.Efficiency.MeanTurns
		l.DeltaWallMS = c.Efficiency.MeanWallMS - b.Efficiency.MeanWallMS
		l.DeltaEfficiency = c.Efficiency.PassRate - b.Efficiency.PassRate
	}
	if c.Efficiency.CacheHitRatio != nil && b.Efficiency.CacheHitRatio != nil {
		v := *c.Efficiency.CacheHitRatio - *b.Efficiency.CacheHitRatio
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
// invalid or missing trial, reject, revise, keep, then run-more on a tie.
// Per-mode pass-rate drops and an efficiency drop are regressions; an
// ablation also regresses on trigger or anti-trigger activation below
// ActivationThreshold.
func verdict(rep *ScoreReport) (string, string) {
	l := rep.Lift
	in := evalcore.VerdictInput{Incomplete: rep.Invalid + rep.Missing, UnwaivedRefusals: rep.UnwaivedProviderRefused(),
		Paired: rep.Kind == KindAB, Subject: "skill",
		DeltaQuality: l.DeltaQualityPassRate, DeltaTokens: l.DeltaTokens, DeltaTurns: l.DeltaTurns,
		KeepNote: " and activation holding"}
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
	if !in.Paired {
		if c := rep.Arms[l.Candidate]; c != nil {
			for _, mode := range []string{skillstd.ModeTrigger, skillstd.ModeAntiTrigger} {
				if m := c.Modes[mode]; m != nil && m.ActivationRate != nil && *m.ActivationRate < ActivationThreshold {
					in.Regressions = append(in.Regressions, fmt.Sprintf("%s activation (%.2f)", mode, *m.ActivationRate))
				}
			}
		}
	}
	return evalcore.Decide(in)
}

// Text renders the report for a terminal.
func (r ScoreReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s plan for %s: %d trials, %d invalid, %d missing", r.Kind, r.Skill, r.Trials, r.Invalid, r.Missing)
	if r.ProviderRefused > 0 {
		fmt.Fprintf(&b, ", %d provider-refused (%d waived)", r.ProviderRefused, r.Waived)
	}
	b.WriteByte('\n')
	names := make([]string, 0, len(r.Arms))
	for n := range r.Arms {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := r.Arms[n]
		fmt.Fprintf(&b, "  %-13s quality %.2f [%.2f, %.2f]  pass %.2f  tokens %.0f  turns %.1f", n,
			a.QualityPassRate, a.QualityCI95[0], a.QualityCI95[1], a.PassRate, a.Efficiency.MeanTokens, a.Efficiency.MeanTurns)
		if a.ActivationRate != nil {
			fmt.Fprintf(&b, "  activation %.2f", *a.ActivationRate)
		}
		b.WriteByte('\n')
	}
	l := r.Lift
	fmt.Fprintf(&b, "lift %s vs %s: quality %+.2f  W/L/T %d/%d/%d (p=%.3f)  tokens %+.0f  turns %+.1f\n",
		l.Candidate, l.Baseline, l.DeltaQualityPassRate, l.Wins, l.Losses, l.Ties, l.SignTestP, l.DeltaTokens, l.DeltaTurns)
	fmt.Fprintf(&b, "verdict: %s: %s\n", r.Verdict, r.Reason)
	return b.String()
}
