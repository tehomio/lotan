package evalcore

import (
	"fmt"
	"sort"
	"strings"
)

// HumanVerdicts is the human calibration file: a pass or fail per trial ID.
type HumanVerdicts struct {
	Verdicts map[string]string `json:"verdicts"`
}

// CalibrationTrial is one scored trial as calibration sees it.
type CalibrationTrial struct {
	// Valid is a trial that ran and was graded (status ok).
	Valid bool
	// Pass is the automated per-trial pass.
	Pass bool
	// Judged is a valid LLM judgment; JudgePass is its verdict.
	Judged, JudgePass bool
}

// CalibrateReport is Calibrate's result.
type CalibrateReport struct {
	Schema string `json:"schema"`
	// Automated compares humans with the automated per-trial pass.
	Automated Agreement `json:"automated"`
	// Judge compares humans with the LLM judge, on judged trials only.
	Judge *Agreement `json:"judge,omitempty"`
	// Skipped lists human-graded trials that are invalid or missing.
	Skipped []string `json:"skipped"`
}

// Agreement is how often two raters agree on pass/fail.
type Agreement struct {
	N         int       `json:"n"`
	Agreement float64   `json:"agreement"`
	Kappa     float64   `json:"kappa"`
	Confusion Confusion `json:"confusion"`
	Disagreed []string  `json:"disagreed"`
}

// Confusion is the 2x2 matrix with the human verdict as truth.
type Confusion struct {
	BothPass      int `json:"both_pass"`
	HumanPassOnly int `json:"human_pass_only"`
	OtherPassOnly int `json:"other_pass_only"`
	BothFail      int `json:"both_fail"`
}

// Calibrate compares human verdicts with the automated and LLM-judge
// verdicts of scored trials, offline: exact agreement, Cohen's kappa, the
// confusion matrix and the disagreed trial IDs. A human verdict for a trial
// not in trials, or a verdict other than pass or fail, is refused
// (ErrRefused).
func Calibrate(schema string, human HumanVerdicts, trials map[string]CalibrationTrial) (CalibrateReport, error) {
	ids := make([]string, 0, len(human.Verdicts))
	for id, v := range human.Verdicts {
		if _, ok := trials[id]; !ok {
			return CalibrateReport{}, Refusef("trial %q is not in the plan", id)
		}
		if v != "pass" && v != "fail" {
			return CalibrateReport{}, Refusef("trial %s verdict %q must be pass or fail", id, v)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := CalibrateReport{Schema: schema, Skipped: []string{}}
	var auto, judged []pairVerdict
	for _, id := range ids {
		t, h := trials[id], human.Verdicts[id] == "pass"
		if !t.Valid {
			out.Skipped = append(out.Skipped, id)
			continue
		}
		auto = append(auto, pairVerdict{id, h, t.Pass})
		if t.Judged {
			judged = append(judged, pairVerdict{id, h, t.JudgePass})
		}
	}
	out.Automated = agreement(auto)
	if len(judged) > 0 {
		a := agreement(judged)
		out.Judge = &a
	}
	return out, nil
}

type pairVerdict struct {
	id           string
	human, other bool
}

// agreement computes exact agreement and Cohen's kappa.
func agreement(ps []pairVerdict) Agreement {
	a := Agreement{N: len(ps), Disagreed: []string{}}
	c := &a.Confusion
	for _, p := range ps {
		switch {
		case p.human && p.other:
			c.BothPass++
		case p.human:
			c.HumanPassOnly++
		case p.other:
			c.OtherPassOnly++
		default:
			c.BothFail++
		}
		if p.human != p.other {
			a.Disagreed = append(a.Disagreed, p.id)
		}
	}
	if a.N == 0 {
		return a
	}
	n := float64(a.N)
	po := float64(c.BothPass+c.BothFail) / n
	humanPass, otherPass := float64(c.BothPass+c.HumanPassOnly)/n, float64(c.BothPass+c.OtherPassOnly)/n
	pe := humanPass*otherPass + (1-humanPass)*(1-otherPass)
	a.Agreement = po
	switch {
	case pe < 1:
		a.Kappa = (po - pe) / (1 - pe)
	case po == 1:
		a.Kappa = 1
	}
	return a
}

// Text renders the report for a terminal.
func (r CalibrateReport) Text() string {
	var b strings.Builder
	line := func(name string, a Agreement) {
		fmt.Fprintf(&b, "%s: n=%d agreement %.2f kappa %.2f (both pass %d, human only %d, %s only %d, both fail %d)\n",
			name, a.N, a.Agreement, a.Kappa, a.Confusion.BothPass, a.Confusion.HumanPassOnly, name, a.Confusion.OtherPassOnly, a.Confusion.BothFail)
		if len(a.Disagreed) > 0 {
			fmt.Fprintf(&b, "  disagreed: %s\n", strings.Join(a.Disagreed, " "))
		}
	}
	line("automated", r.Automated)
	if r.Judge != nil {
		line("judge", *r.Judge)
	}
	if len(r.Skipped) > 0 {
		fmt.Fprintf(&b, "skipped (invalid or missing): %s\n", strings.Join(r.Skipped, " "))
	}
	return b.String()
}
