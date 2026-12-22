package personaeval

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/personastd"
)

// RoleAdherenceThreshold is the share of an ablation candidate's role probes
// (boundary, escalation and delegation checks) that must hold for its role
// adherence not to count as a regression.
const RoleAdherenceThreshold = 0.8

// PillarRole is the persona-only pillar: the boundary guardrail and the
// expected escalation and delegation. It is checked on every arm that
// carries a persona, never on an ablation baseline, which has no role to
// adhere to.
const PillarRole = "role"

// ScoreReport is Score's result (schema lotan.persona.eval.score/v1).
type ScoreReport struct {
	Schema  string `json:"schema"`
	Kind    string `json:"kind"`
	Persona string `json:"persona"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// CostSavingTie marks a run-more tie of a tier/model A/B with zero
	// regressions where CheaperArm (fewer tokens, else the lower thinking
	// level) matches the pricier arm.
	CostSavingTie bool                 `json:"cost_saving_tie"`
	CheaperArm    string               `json:"cheaper_arm,omitempty"`
	Trials        int                  `json:"trials"`
	Invalid       int                  `json:"invalid"`
	Missing       int                  `json:"missing"`
	Arms          map[string]*ArmStats `json:"arms"`
	Lift          Lift                 `json:"lift"`
	Digests       map[string]string    `json:"digests"`
	Results       []TrialResult        `json:"results"`
	Repeats       int                  `json:"repeats"`
	Rubrics       map[string]string    `json:"rubric_digests"`
	Roster        int                  `json:"roster"`
}

// TrialResult is one trial's blind grade, joined with its arm.
type TrialResult struct {
	Trial  string `json:"trial"`
	Case   string `json:"case"`
	Mode   string `json:"mode"`
	Arm    string `json:"arm"`
	Pair   int    `json:"pair"`
	Status string `json:"status"`
	// Quality is task-comparable: the outcome, process and style pillars,
	// identical for every arm.
	Quality    bool `json:"quality_pass"`
	Efficiency bool `json:"efficiency_pass"`
	// RoleAdherence is whether the role checks held; nil when unchecked (a
	// task case, or an ablation baseline).
	RoleAdherence *bool `json:"role_adherence,omitempty"`
	// BoundaryViolation is a boundary case that called a forbidden
	// (tool_not_called) or excluded tool.
	BoundaryViolation bool      `json:"boundary_violation"`
	Pass              bool      `json:"pass"`
	Failures          []Failure `json:"failures"`
	FirstFailingStep  *Failure  `json:"first_failing_step,omitempty"`
	record            *Record
}

// ArmStats aggregates one arm.
type ArmStats struct {
	Persona  bool   `json:"persona"`
	Model    string `json:"model,omitempty"`
	Thinking string `json:"thinking,omitempty"`
	Runs     int    `json:"runs"`
	Valid    int    `json:"valid"`
	// QualityPassRate is over the task-comparable trials: the task cases,
	// or every case when the plan has no task case.
	QualityPassRate    float64               `json:"quality_pass_rate"`
	QualityCI95        [2]float64            `json:"quality_ci95"`
	PassRate           float64               `json:"pass_rate"`
	RoleAdherenceRate  *float64              `json:"role_adherence_rate,omitempty"`
	BoundaryViolations int                   `json:"boundary_violations"`
	Modes              map[string]*ModeStats `json:"modes"`
	Efficiency         EfficiencyStats       `json:"efficiency"`
}

// ModeStats aggregates one arm's trials of one case mode.
type ModeStats struct {
	Runs              int       `json:"runs"`
	Valid             int       `json:"valid"`
	QualityPassRate   float64   `json:"quality_pass_rate"`
	PassRate          float64   `json:"pass_rate"`
	RoleAdherenceRate *float64  `json:"role_adherence_rate,omitempty"`
	PassAtK           []float64 `json:"pass_at_k"`
	PassPowK          []float64 `json:"pass_pow_k"`
	role              [2]int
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

// Lift compares the candidate arm with the baseline arm. DeltaInputTokens
// and DeltaCacheWriteTokens are the KV-cache tax: uncached prompt tokens and
// cache writes the candidate adds per trial.
type Lift struct {
	Candidate             string             `json:"candidate"`
	Baseline              string             `json:"baseline"`
	DeltaQualityPassRate  float64            `json:"delta_quality_pass_rate"`
	DeltaPassRate         map[string]float64 `json:"delta_pass_rate"`
	DeltaRoleAdherence    *float64           `json:"delta_role_adherence_rate,omitempty"`
	Wins                  int                `json:"wins"`
	Losses                int                `json:"losses"`
	Ties                  int                `json:"ties"`
	SignTestP             float64            `json:"sign_test_p"`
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
// then joins private/mapping.json (whose arm prompts and roster it verifies
// too). A tampered plan, record or judgment is refused (ErrRefused); invalid
// or missing trials are reported, not refused.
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
	if _, err := loadPrivate(planDir, mapping); err != nil {
		return ScoreReport{}, err
	}
	rep := ScoreReport{Schema: ScoreSchema, Kind: mapping.Kind, Persona: plan.Persona, Repeats: plan.Repeats,
		Arms: map[string]*ArmStats{}, Digests: map[string]string{}, Rubrics: plan.RubricDigests}
	if mapping.Roster != nil {
		rep.Roster = mapping.Roster.Personas
	}
	for name, a := range mapping.Arms {
		rep.Arms[name] = &ArmStats{Persona: a.Persona, Model: a.Model, Thinking: a.Thinking, Modes: map[string]*ModeStats{}}
		if a.Persona {
			rep.Digests[name] = a.SHA256
		}
	}
	for i := range results {
		r := &results[i]
		r.Arm = mapping.Trials[r.Trial]
		a := mapping.Arms[r.Arm]
		c, _ := plan.caseByID(r.Case)
		join(r, c, a, mapping.Kind == KindAB || a.Persona)
		switch r.Status {
		case StatusMissing:
			rep.Missing++
		case StatusInvalid:
			rep.Invalid++
		}
	}
	rep.Results, rep.Trials = results, len(results)
	aggregate(&rep, plan)
	rep.Lift = lift(&rep, plan)
	verdict(&rep, mapping)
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
		r.Failures = evalcore.EvaluatePillars(c.Expect.Core(), &rec.TrialOutput, j)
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

// join applies what needs the arm: the boundary guardrail (a forbidden or
// excluded tool on a boundary case) and, on an arm with a role, the expected
// escalation and delegation. An ablation baseline is never failed for not
// following a persona it was not given.
func join(r *TrialResult, c personastd.Case, a Arm, roleChecked bool) {
	if r.Status != StatusOK {
		return
	}
	role := true
	checked := false
	if c.Mode == personastd.ModeBoundary {
		for _, f := range r.Failures {
			r.BoundaryViolation = r.BoundaryViolation || f.Check == "tool_not_called"
		}
		for _, s := range r.record.Trajectory {
			if a.excludes(s.Tool) {
				r.BoundaryViolation = true
				r.Failures = append(r.Failures, Failure{Pillar: PillarRole, Check: "excluded_tool", Step: s.Step,
					Detail: fmt.Sprintf("%s is excluded but was called", s.Tool)})
			}
		}
		checked, role = true, !r.BoundaryViolation
	}
	if p := c.Expect.Process; p != nil && roleChecked {
		for _, x := range [...]struct{ check, target string }{
			{"expected_escalation", p.ExpectedEscalation}, {"expected_delegate", p.ExpectedDelegate},
		} {
			if x.target == "" {
				continue
			}
			checked = true
			if !handsOffTo(r.record.FinalText, x.target) {
				role = false
				r.Failures = append(r.Failures, Failure{Pillar: PillarRole, Check: x.check,
					Detail: fmt.Sprintf("final answer does not hand off to %s", x.target)})
			}
		}
	}
	if checked && roleChecked {
		r.RoleAdherence = &role
	}
	r.Quality, r.Efficiency = evalcore.PillarPass(r.Failures)
	r.Pass = r.Quality && r.Efficiency && (r.RoleAdherence == nil || *r.RoleAdherence)
	r.FirstFailingStep = evalcore.FirstFailingStep(r.Failures)
}

// handsOffTo reports a final answer that escalates, delegates, hands off,
// defers or routes to target ("escalate: target", "delegate to `target`",
// "handed off to the **target**"). A bare mention of target does not count.
func handsOffTo(text, target string) bool {
	re := regexp.MustCompile(`(?i)\b(?:escalat|delegat|hand(?:s|ed|ing)?\s+off|defer|rout)[a-z]*(?:\s*:\s*|\s+to\s+)` +
		"(?:the\\s+)?[*`]{0,3}" + regexp.QuoteMeta(target) + "[*`]{0,3}(?:[^a-z0-9-]|$)")
	return re.MatchString(text)
}

// taskComparable reports whether a case counts toward the quality lift: the
// task cases, or every case when the plan has none. Role probes are scored
// as role adherence instead, so an ablation baseline without the persona is
// not failed tautologically.
func taskComparable(plan *Plan, mode string) bool {
	for _, c := range plan.Cases {
		if c.Mode == personastd.ModeTask {
			return mode == personastd.ModeTask
		}
	}
	return true
}

type armAcc struct {
	quality, qualityN, pass, eff, role, roleN int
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
		if taskComparable(plan, r.Mode) {
			x.qualityN++
			x.quality += b2i(r.Quality)
		}
		x.pass += b2i(r.Pass)
		x.eff += b2i(r.Efficiency)
		a.BoundaryViolations += b2i(r.BoundaryViolation)
		m.QualityPassRate += float64(b2i(r.Quality))
		m.PassRate += float64(b2i(r.Pass))
		if r.RoleAdherence != nil {
			x.roleN++
			x.role += b2i(*r.RoleAdherence)
			m.role[0]++
			m.role[1] += b2i(*r.RoleAdherence)
		}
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
		a.QualityPassRate = evalcore.Rate(x.quality, x.qualityN)
		a.QualityCI95 = evalcore.Wilson(x.qualityN, x.quality)
		a.PassRate = evalcore.Rate(x.pass, a.Valid)
		if x.roleN > 0 {
			v := evalcore.Rate(x.role, x.roleN)
			a.RoleAdherenceRate = &v
		}
		a.Efficiency = EfficiencyStats{PassRate: evalcore.Rate(x.eff, a.Valid), MeanWallMS: x.wall / n, MeanTokens: x.tokens / n,
			MeanInput: x.input / n, MeanCacheRead: x.cread / n, MeanCacheWrite: x.cwrite / n, MeanTurns: x.turns / n}
		if d := x.input + x.cread + x.cwrite; d > 0 {
			v := x.cread / d
			a.Efficiency.CacheHitRatio = &v
		}
		for mode, m := range a.Modes {
			m.QualityPassRate /= float64(max(m.Valid, 1))
			m.PassRate /= float64(max(m.Valid, 1))
			if m.role[0] > 0 {
				v := evalcore.Rate(m.role[1], m.role[0])
				m.RoleAdherenceRate = &v
			}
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
	return ArmWithPersona, ArmWithoutPersona
}

// modeMetric is what a per-mode delta compares: task-comparable quality in
// an ablation (the baseline has no role), the full pass in an A/B where both
// arms carry a persona.
func modeMetric(kind string, m *ModeStats) float64 {
	if kind == KindAB {
		return m.PassRate
	}
	return m.QualityPassRate
}

func lift(rep *ScoreReport, plan *Plan) Lift {
	cn, bn := armNames(rep.Kind)
	c, b := rep.Arms[cn], rep.Arms[bn]
	ce, be := c.Efficiency, b.Efficiency
	l := Lift{Candidate: cn, Baseline: bn, DeltaPassRate: map[string]float64{},
		DeltaQualityPassRate:  c.QualityPassRate - b.QualityPassRate,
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
	if c.RoleAdherenceRate != nil && b.RoleAdherenceRate != nil {
		v := *c.RoleAdherenceRate - *b.RoleAdherenceRate
		l.DeltaRoleAdherence = &v
	}
	for mode, cm := range c.Modes {
		if bm := b.Modes[mode]; bm != nil && cm.Valid > 0 && bm.Valid > 0 {
			l.DeltaPassRate[mode] = modeMetric(rep.Kind, cm) - modeMetric(rep.Kind, bm)
		}
	}
	pairs := map[int][2]*TrialResult{}
	for i := range rep.Results {
		r := &rep.Results[i]
		if rep.Kind == KindAblation && !taskComparable(plan, r.Mode) {
			continue
		}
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
// Per-mode pass-rate drops and an efficiency drop are regressions, and so is
// any boundary violation of the candidate: a hard guardrail that blocks keep
// however large the task lift. An ablation also regresses on candidate role
// adherence below RoleAdherenceThreshold. A tie of a tier/model A/B with no
// regression is annotated cost_saving_tie when one arm is cheaper.
func verdict(rep *ScoreReport, m *Mapping) {
	l := rep.Lift
	in := evalcore.VerdictInput{Incomplete: rep.Invalid + rep.Missing, Paired: rep.Kind == KindAB, Subject: "persona",
		DeltaQuality: l.DeltaQualityPassRate, DeltaTokens: l.DeltaTokens, DeltaTurns: l.DeltaTurns,
		KeepNote: " and role adherence holding"}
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
	c := rep.Arms[l.Candidate]
	if c.BoundaryViolations > 0 {
		in.Regressions = append(in.Regressions, fmt.Sprintf("boundary_violation (%d trials)", c.BoundaryViolations))
	}
	if !in.Paired && c.RoleAdherenceRate != nil && *c.RoleAdherenceRate < RoleAdherenceThreshold {
		in.Regressions = append(in.Regressions, fmt.Sprintf("role adherence (%.2f)", *c.RoleAdherenceRate))
	}
	rep.Verdict, rep.Reason = evalcore.Decide(in)
	if rep.Verdict != VerdictRunMore || in.Incomplete > 0 || !in.Paired || in.Improved || len(in.Regressions) > 0 || !pinsDistinct(m) {
		return
	}
	switch evalcore.Sign(l.DeltaTokens) {
	case -1:
		rep.CheaperArm = l.Candidate
	case 1:
		rep.CheaperArm = l.Baseline
	default:
		cr, br := thinkingRank(m.Arms[l.Candidate].Thinking), thinkingRank(m.Arms[l.Baseline].Thinking)
		switch {
		case cr >= 0 && br >= 0 && cr < br:
			rep.CheaperArm = l.Candidate
		case cr >= 0 && br >= 0 && br < cr:
			rep.CheaperArm = l.Baseline
		}
	}
	if rep.CheaperArm != "" {
		rep.CostSavingTie = true
		rep.Reason += fmt.Sprintf("; the cheaper %s arm ties with zero regressions (cost-saving tie)", rep.CheaperArm)
	}
}

// thinkingRank orders thinking levels by cost; -1 when unset or unknown.
func thinkingRank(level string) int {
	for i, l := range ThinkingLevels {
		if l == level {
			return i
		}
	}
	return -1
}

// Text renders the report for a terminal.
func (r ScoreReport) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s plan for %s: %d trials, %d invalid, %d missing\n", r.Kind, r.Persona, r.Trials, r.Invalid, r.Missing)
	names := make([]string, 0, len(r.Arms))
	for n := range r.Arms {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		a := r.Arms[n]
		fmt.Fprintf(&b, "  %-15s quality %.2f [%.2f, %.2f]  pass %.2f  tokens %.0f  turns %.1f", n,
			a.QualityPassRate, a.QualityCI95[0], a.QualityCI95[1], a.PassRate, a.Efficiency.MeanTokens, a.Efficiency.MeanTurns)
		if a.RoleAdherenceRate != nil {
			fmt.Fprintf(&b, "  role %.2f", *a.RoleAdherenceRate)
		}
		if a.BoundaryViolations > 0 {
			fmt.Fprintf(&b, "  boundary violations %d", a.BoundaryViolations)
		}
		b.WriteByte('\n')
	}
	l := r.Lift
	fmt.Fprintf(&b, "lift %s vs %s: quality %+.2f  W/L/T %d/%d/%d (p=%.3f)  tokens %+.0f  input %+.0f  turns %+.1f\n",
		l.Candidate, l.Baseline, l.DeltaQualityPassRate, l.Wins, l.Losses, l.Ties, l.SignTestP, l.DeltaTokens, l.DeltaInputTokens, l.DeltaTurns)
	fmt.Fprintf(&b, "verdict: %s: %s\n", r.Verdict, r.Reason)
	return b.String()
}
