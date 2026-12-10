package contexteval

import "github.com/tehomio/lotan/internal/evalcore"

const maxHumanBytes = 1 << 20

// The calibration types are evalcore's.
type (
	// HumanVerdicts is the human calibration file: a pass or fail per trial ID.
	HumanVerdicts = evalcore.HumanVerdicts
	// CalibrateReport is Calibrate's result (schema shachar.context.eval.calibrate/v1).
	CalibrateReport = evalcore.CalibrateReport
)

// Calibrate compares human verdicts with the automated and LLM-judge
// verdicts of a scored plan, offline. A human verdict for a trial the plan
// does not have, or a verdict other than pass or fail, is refused.
func Calibrate(planDir, humanPath string) (CalibrateReport, error) {
	var h HumanVerdicts
	if err := evalcore.ReadJSON(humanPath, maxHumanBytes, &h); err != nil {
		return CalibrateReport{}, refusef("--human: %v", err)
	}
	rep, err := Score(planDir)
	if err != nil {
		return CalibrateReport{}, err
	}
	byID := map[string]TrialResult{}
	for _, r := range rep.Results {
		byID[r.Trial] = r
	}
	trials := map[string]evalcore.CalibrationTrial{}
	for id := range h.Verdicts {
		r, ok := byID[id]
		if !ok {
			continue // evalcore refuses it
		}
		t := evalcore.CalibrationTrial{Valid: r.Status == StatusOK, Pass: r.Pass}
		if t.Valid {
			if j, err := readJudgment(planDir, id, rep.Rubrics[r.Case]); err == nil && j != nil && j.Status == StatusOK {
				t.Judged, t.JudgePass = true, j.Pass
			}
		}
		trials[id] = t
	}
	out, err := evalcore.Calibrate(CalibrateSchema, h, trials)
	if err != nil {
		return CalibrateReport{}, refusef("--human: %v", err)
	}
	return out, nil
}
