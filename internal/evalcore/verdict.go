package evalcore

import (
	"fmt"
	"strings"
)

// VerdictInput is what the verdict precedence decides on. The caller
// computes the regressions its domain knows of (per-mode pass-rate drops,
// efficiency limits, activation, boundary checks) as short phrases.
type VerdictInput struct {
	// Incomplete counts invalid or missing trials.
	Incomplete int
	// UnwaivedRefusals counts provider-refused trials that have no verified
	// human waiver.
	UnwaivedRefusals int
	// Paired is an old/new comparison where both arms carry the subject;
	// otherwise it is an ablation against an arm without it.
	Paired bool
	// Subject names what is evaluated in an ablation reason ("skill").
	Subject string
	// Improved is a paired comparison with at least one improving mode.
	Improved bool
	// Regressions are the regressed checks, in report order.
	Regressions []string
	// DeltaQuality, DeltaTokens and DeltaTurns are the ablation's
	// candidate-minus-baseline task quality pass rate and per-trial costs.
	DeltaQuality, DeltaTokens, DeltaTurns float64
	// KeepNote, when set, is appended to a keep reason of an ablation
	// (" and activation holding").
	KeepNote string
}

// Decide applies the mutually exclusive verdict precedence and returns the
// verdict and its reason: run-more on any invalid or missing trial; then for
// a paired comparison reject (regressions, nothing improving), revise
// (improvement with regressions), keep (improvement only) or run-more (no
// difference); and for an ablation reject (negative quality lift, or zero
// lift with a token or turn tax), run-more (zero lift at no cost), revise
// (positive lift with regressions) or keep.
func Decide(in VerdictInput) (string, string) {
	switch {
	case in.Incomplete > 0 && in.UnwaivedRefusals > 0:
		return VerdictRunMore, fmt.Sprintf("%d invalid or missing trials and %d unwaived provider-refused trials make the comparison incomplete (inspect and waive provider-refused trials instead of re-running)", in.Incomplete, in.UnwaivedRefusals)
	case in.Incomplete > 0:
		return VerdictRunMore, fmt.Sprintf("%d invalid or missing trials make the comparison incomplete", in.Incomplete)
	case in.UnwaivedRefusals > 0:
		return VerdictRunMore, fmt.Sprintf("%d unwaived provider-refused trials require human review and waiver", in.UnwaivedRefusals)
	}
	if in.Paired {
		switch {
		case len(in.Regressions) > 0 && !in.Improved:
			return VerdictReject, "the candidate regresses " + strings.Join(in.Regressions, ", ") + " with no mode improving"
		case in.Improved && len(in.Regressions) > 0:
			return VerdictRevise, "the candidate improves but regresses " + strings.Join(in.Regressions, ", ")
		case in.Improved:
			return VerdictKeep, "the candidate improves with no regression"
		}
		return VerdictRunMore, "no difference observed between the arms"
	}
	dq := Sign(in.DeltaQuality)
	tax := Sign(in.DeltaTokens) > 0 || Sign(in.DeltaTurns) > 0
	switch {
	case dq < 0:
		return VerdictReject, fmt.Sprintf("negative quality lift (%+.2f): the %s makes task results worse", in.DeltaQuality, in.Subject)
	case dq == 0 && tax:
		return VerdictReject, fmt.Sprintf("zero quality lift with a context cost (%+.0f tokens, %+.1f turns per trial)", in.DeltaTokens, in.DeltaTurns)
	case dq == 0:
		return VerdictRunMore, "zero quality lift at no extra cost"
	case len(in.Regressions) > 0:
		return VerdictRevise, fmt.Sprintf("positive quality lift (%+.2f) but %s regress", in.DeltaQuality, strings.Join(in.Regressions, ", "))
	}
	return VerdictKeep, fmt.Sprintf("positive quality lift (%+.2f) with no regression%s", in.DeltaQuality, in.KeepNote)
}
