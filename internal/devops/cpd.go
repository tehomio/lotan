package devops

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// Direction is the sense of a metric shift. A regression is a shift in the
// series' bad direction: latency increases, cache hit ratio decreases.
type Direction string

const (
	DirectionIncrease Direction = "increase"
	DirectionDecrease Direction = "decrease"
)

// Regression kinds: the closed set of series a caller scores. Kind feeds the
// fingerprint and DefaultCPDOptions; it is not otherwise interpreted.
const (
	KindCILatency       = "ci_latency"
	KindCIQueue         = "ci_queue"
	KindJobLatency      = "job_latency"
	KindSuiteLatency    = "suite_latency"
	KindTestLatency     = "test_latency"
	KindCacheHit        = "cache_hit"
	KindFactoryVelocity = "factory_velocity"
)

// Default MinAbsoluteDelta per series family.
const (
	MinAbsoluteDeltaCIMS       = 5000.0
	MinAbsoluteDeltaTestMS     = 500.0
	MinAbsoluteDeltaCacheRatio = 0.15
)

// Severities of a change point (hub_devops_regressions.severity).
const (
	SeverityWarn     = "warn"
	SeverityCritical = "critical"
)

// recoveryTolerance is how close (relative) a later opposite shift must
// return to the regression's before value to auto-resolve it.
const recoveryTolerance = 0.10

// Sample is one observation of a commit/completion-ordered series.
type Sample struct {
	CommitSHA string
	RunID     string
	Timestamp time.Time
	Value     float64
}

// Series is a named, ordered series. Samples must already be in commit (or
// completion) order, oldest first; DetectChangePoints never reorders them.
type Series struct {
	Repo    string
	Kind    string
	Subject string
	Samples []Sample
}

// CPDOptions tune change-point detection. Zero WindowSize, MinSegmentSize,
// MaxPValue, MinRelativeDelta, MaxDepth or Direction take the defaults (50,
// 5, 0.005, 0.15, 5, DirectionIncrease); MinAbsoluteDelta 0 disables the
// absolute guard, so start from DefaultCPDOptions.
type CPDOptions struct {
	// WindowSize keeps only the newest samples (10..200).
	WindowSize int
	// MinSegmentSize is the fewest samples on each side of a split (5..50).
	MinSegmentSize int
	// MaxPValue is the Welch's t-test significance bound (0.0001..0.05).
	MaxPValue float64
	// MinRelativeDelta is the smallest |after-before|/|before| (0.05..2.0).
	MinRelativeDelta float64
	// MinAbsoluteDelta is the smallest |after-before| in series units (>= 0).
	MinAbsoluteDelta float64
	// Direction is the regression direction.
	Direction Direction
	// MaxDepth bounds the binary segmentation recursion (1..10).
	MaxDepth int
}

// DefaultCPDOptions returns the documented defaults for a series kind:
// 5000 ms absolute delta for CI/workflow/job/factory series, 500 ms for
// suites and tests, and 0.15 with DirectionDecrease for cache hit ratio.
func DefaultCPDOptions(kind string) CPDOptions {
	o := CPDOptions{
		WindowSize:       50,
		MinSegmentSize:   5,
		MaxPValue:        0.005,
		MinRelativeDelta: 0.15,
		MinAbsoluteDelta: MinAbsoluteDeltaCIMS,
		Direction:        DirectionIncrease,
		MaxDepth:         5,
	}
	switch kind {
	case KindSuiteLatency, KindTestLatency:
		o.MinAbsoluteDelta = MinAbsoluteDeltaTestMS
	case KindCacheHit:
		o.MinAbsoluteDelta = MinAbsoluteDeltaCacheRatio
		o.Direction = DirectionDecrease
	}
	return o
}

func (o CPDOptions) withDefaults() CPDOptions {
	d := DefaultCPDOptions("")
	if o.WindowSize == 0 {
		o.WindowSize = d.WindowSize
	}
	if o.MinSegmentSize == 0 {
		o.MinSegmentSize = d.MinSegmentSize
	}
	if o.MaxPValue == 0 {
		o.MaxPValue = d.MaxPValue
	}
	if o.MinRelativeDelta == 0 {
		o.MinRelativeDelta = d.MinRelativeDelta
	}
	if o.MaxDepth == 0 {
		o.MaxDepth = d.MaxDepth
	}
	if o.Direction == "" {
		o.Direction = d.Direction
	}
	return o
}

// Validate reports the first out-of-bounds option (after defaulting).
func (o CPDOptions) Validate() error {
	o = o.withDefaults()
	switch {
	case o.WindowSize < 10 || o.WindowSize > 200:
		return fmt.Errorf("devops: cpd window_size %d outside 10..200", o.WindowSize)
	case o.MinSegmentSize < 5 || o.MinSegmentSize > 50:
		return fmt.Errorf("devops: cpd min_segment_size %d outside 5..50", o.MinSegmentSize)
	case !(o.MaxPValue >= 0.0001 && o.MaxPValue <= 0.05):
		return fmt.Errorf("devops: cpd max_p_value %g outside 0.0001..0.05", o.MaxPValue)
	case !(o.MinRelativeDelta >= 0.05 && o.MinRelativeDelta <= 2.0):
		return fmt.Errorf("devops: cpd min_relative_delta %g outside 0.05..2.0", o.MinRelativeDelta)
	case !(o.MinAbsoluteDelta >= 0) || math.IsInf(o.MinAbsoluteDelta, 0):
		return fmt.Errorf("devops: cpd min_absolute_delta %g must be a finite value >= 0", o.MinAbsoluteDelta)
	case o.Direction != DirectionIncrease && o.Direction != DirectionDecrease:
		return fmt.Errorf("devops: cpd direction %q must be %q or %q", o.Direction, DirectionIncrease, DirectionDecrease)
	case o.MaxDepth < 1 || o.MaxDepth > 10:
		return fmt.Errorf("devops: cpd max_depth %d outside 1..10", o.MaxDepth)
	}
	return nil
}

// ChangePoint is a confirmed, attributed shift in a series. Index is the
// first-bad sample's index in Series.Samples.
type ChangePoint struct {
	Kind    string
	Subject string
	Index   int
	// Direction is this shift's sense; Regression is true when it matches
	// CPDOptions.Direction (an opposite shift is an improvement/recovery).
	Direction  Direction
	Regression bool
	// FirstBadSHA is the commit of the first sample after the shift;
	// LastGoodSHA is the nearest earlier sample with a different commit.
	FirstBadSHA   string
	LastGoodSHA   string
	FirstBadRunID string
	FirstBadAt    time.Time
	BeforeMean    float64
	AfterMean     float64
	BeforeP50     float64
	AfterP50      float64
	// DeltaPct is 100*(after-before)/|before|, or 0 when before is 0.
	DeltaPct float64
	PValue   float64
	// Severity is SeverityCritical when the relative shift is at least twice
	// MinRelativeDelta, else SeverityWarn.
	Severity    string
	Fingerprint string
}

// Fingerprint is the deterministic regression identity:
// hex(sha256(repo|kind|subject|first_bad_sha))[:16].
func Fingerprint(repo, kind, subject, firstBadSHA string) string {
	sum := sha256.Sum256([]byte(repo + "|" + kind + "|" + subject + "|" + firstBadSHA))
	return hex.EncodeToString(sum[:])[:16]
}

// DetectChangePoints finds every confirmed shift, in either direction, in the
// newest WindowSize samples of s, ordered by Index. Stage 1 picks the exact
// E-Divisive energy-distance argmax split (earliest on ties, no randomness);
// stage 2 confirms it with Welch's t-test; stage 3 applies the p-value,
// relative and absolute delta guards and recurses into both halves up to
// MaxDepth. Splits are then re-tested against their neighbouring change
// points and the weakest is dropped until all hold. Fewer than
// max(10, 2*MinSegmentSize) samples yields none.
func DetectChangePoints(s Series, opts CPDOptions) ([]ChangePoint, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	opts = opts.withDefaults()
	samples := s.Samples
	offset := 0
	if len(samples) > opts.WindowSize {
		offset = len(samples) - opts.WindowSize
		samples = samples[offset:]
	}
	x := make([]float64, len(samples))
	for i, smp := range samples {
		if math.IsNaN(smp.Value) || math.IsInf(smp.Value, 0) {
			return nil, fmt.Errorf("devops: cpd sample %d has non-finite value", offset+i)
		}
		x[i] = smp.Value
	}
	m := opts.MinSegmentSize
	if len(x) < max(10, 2*m) {
		return nil, nil
	}

	var taus []int
	var split func(l, r, depth int)
	split = func(l, r, depth int) {
		if depth > opts.MaxDepth || r-l < 2*m {
			return
		}
		tau := bestSplit(x, l, r, m)
		if _, ok := confirm(x[l:tau], x[tau:r], opts); !ok {
			return
		}
		taus = append(taus, tau)
		split(l, tau, depth+1)
		split(tau, r, depth+1)
	}
	split(0, len(x), 1)
	slices.Sort(taus)

	// Re-test each split against its neighbours; drop the weakest until all
	// hold. Merging segments only lengthens them, so this terminates.
	for {
		worst, worstP := -1, -1.0
		for i, tau := range taus {
			l, r := 0, len(x)
			if i > 0 {
				l = taus[i-1]
			}
			if i+1 < len(taus) {
				r = taus[i+1]
			}
			st, ok := confirm(x[l:tau], x[tau:r], opts)
			if !ok && st.p > worstP {
				worst, worstP = i, st.p
			}
		}
		if worst < 0 {
			break
		}
		taus = slices.Delete(taus, worst, worst+1)
	}

	out := make([]ChangePoint, 0, len(taus))
	for i, tau := range taus {
		l, r := 0, len(x)
		if i > 0 {
			l = taus[i-1]
		}
		if i+1 < len(taus) {
			r = taus[i+1]
		}
		st, _ := confirm(x[l:tau], x[tau:r], opts)
		out = append(out, changePoint(s, offset+tau, x[l:tau], x[tau:r], st, opts))
	}
	return out, nil
}

// DetectRegressions returns only the change points in opts.Direction.
func DetectRegressions(s Series, opts CPDOptions) ([]ChangePoint, error) {
	cps, err := DetectChangePoints(s, opts)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(cps, func(cp ChangePoint) bool { return !cp.Regression }), nil
}

// OpenRegression is the persisted state IsRecovered needs.
type OpenRegression struct {
	FirstBadSHA string
	BeforeValue float64
}

// IsRecovered reports whether an open regression in opts.Direction has
// auto-resolved on s: either a change point in the opposite direction after
// the first bad commit returns to within 10% of BeforeValue, or the trailing
// MinSegmentSize samples all sit within sloLimit (ignored when 0) and better
// than BeforeValue*(1±MinRelativeDelta).
func IsRecovered(open OpenRegression, s Series, opts CPDOptions, sloLimit float64) (bool, error) {
	cps, err := DetectChangePoints(s, opts)
	if err != nil {
		return false, err
	}
	opts = opts.withDefaults()
	inc := opts.Direction == DirectionIncrease
	before := open.BeforeValue
	tol := recoveryTolerance * math.Abs(before)

	badIdx := -1
	for i, smp := range s.Samples {
		if open.FirstBadSHA != "" && smp.CommitSHA == open.FirstBadSHA {
			badIdx = i
			break
		}
	}
	for _, cp := range cps {
		if cp.Regression || cp.Index <= badIdx {
			continue
		}
		if (inc && cp.AfterMean <= before+tol) || (!inc && cp.AfterMean >= before-tol) {
			return true, nil
		}
	}

	m := opts.MinSegmentSize
	if len(s.Samples) < m {
		return false, nil
	}
	bound := before * (1 + opts.MinRelativeDelta)
	if !inc {
		bound = before * (1 - opts.MinRelativeDelta)
	}
	for _, smp := range s.Samples[len(s.Samples)-m:] {
		v := smp.Value
		if inc && (v >= bound || (sloLimit > 0 && v > sloLimit)) {
			return false, nil
		}
		if !inc && (v <= bound || (sloLimit > 0 && v < sloLimit)) {
			return false, nil
		}
	}
	return true, nil
}

// bestSplit returns tau in [l+m, r-m] maximising the E-Divisive energy
// statistic Q(tau) between x[l:tau] and x[tau:r], earliest on ties. Pairwise
// sums are updated incrementally, so a call is O((r-l)^2).
func bestSplit(x []float64, l, r, m int) int {
	tau0 := l + m
	var withinA, withinB, cross float64 // unordered pair sums
	for i := l; i < tau0; i++ {
		for j := i + 1; j < tau0; j++ {
			withinA += math.Abs(x[i] - x[j])
		}
		for j := tau0; j < r; j++ {
			cross += math.Abs(x[i] - x[j])
		}
	}
	for i := tau0; i < r; i++ {
		for j := i + 1; j < r; j++ {
			withinB += math.Abs(x[i] - x[j])
		}
	}
	best, bestQ := tau0, math.Inf(-1)
	for tau := tau0; ; tau++ {
		n1, n2 := float64(tau-l), float64(r-tau)
		q := n1 * n2 / (n1 + n2) * (2*cross/(n1*n2) - 2*withinA/(n1*n1) - 2*withinB/(n2*n2))
		if q > bestQ {
			best, bestQ = tau, q
		}
		if tau >= r-m {
			break
		}
		// Move x[tau] from B to A.
		var sA, sB float64
		for i := l; i < tau; i++ {
			sA += math.Abs(x[tau] - x[i])
		}
		for j := tau + 1; j < r; j++ {
			sB += math.Abs(x[tau] - x[j])
		}
		withinA += sA
		withinB -= sB
		cross += sB - sA
	}
	return best
}

type splitStats struct {
	meanA, meanB float64
	p            float64
	rel          float64 // |meanB-meanA| / |meanA| (Inf when meanA is 0)
}

// confirm runs Welch's t-test and the delta guards on a candidate split.
func confirm(a, b []float64, opts CPDOptions) (splitStats, bool) {
	ma, va := meanVar(a)
	mb, vb := meanVar(b)
	delta := math.Abs(mb - ma)
	st := splitStats{meanA: ma, meanB: mb, rel: math.Inf(1)}
	if ma != 0 {
		st.rel = delta / math.Abs(ma)
	} else if delta == 0 {
		st.rel = 0
	}
	deltasHold := st.rel >= opts.MinRelativeDelta && delta >= opts.MinAbsoluteDelta && delta > 0
	if va == 0 && vb == 0 {
		st.p = 1
		if deltasHold {
			st.p = 0
		}
	} else {
		_, _, st.p = welch(len(a), ma, va, len(b), mb, vb)
	}
	return st, deltasHold && st.p <= opts.MaxPValue
}

// changePoint builds the change point at s.Samples[idx] from the adjacent
// segments before and after it (the same ones st was computed on).
func changePoint(s Series, idx int, before, after []float64, st splitStats, opts CPDOptions) ChangePoint {
	dir := DirectionIncrease
	if st.meanB < st.meanA {
		dir = DirectionDecrease
	}
	bad := s.Samples[idx]
	// Search the whole series, not just the window, for the last good commit.
	lastGood := ""
	for j := idx - 1; j >= 0; j-- {
		if sha := s.Samples[j].CommitSHA; sha != "" && sha != bad.CommitSHA {
			lastGood = sha
			break
		}
	}
	cp := ChangePoint{
		Kind:          s.Kind,
		Subject:       s.Subject,
		Index:         idx,
		Direction:     dir,
		Regression:    dir == opts.Direction,
		FirstBadSHA:   bad.CommitSHA,
		LastGoodSHA:   lastGood,
		FirstBadRunID: bad.RunID,
		FirstBadAt:    bad.Timestamp,
		BeforeMean:    st.meanA,
		AfterMean:     st.meanB,
		BeforeP50:     Percentile(before, 0.5),
		AfterP50:      Percentile(after, 0.5),
		PValue:        st.p,
		Severity:      SeverityWarn,
	}
	if st.meanA != 0 {
		cp.DeltaPct = 100 * (st.meanB - st.meanA) / math.Abs(st.meanA)
	}
	if st.rel >= 2*opts.MinRelativeDelta {
		cp.Severity = SeverityCritical
	}
	id := bad.CommitSHA
	if id == "" {
		id = "run:" + bad.RunID
	}
	cp.Fingerprint = Fingerprint(s.Repo, s.Kind, s.Subject, id)
	return cp
}

// meanVar returns the mean and unbiased sample variance.
func meanVar(x []float64) (mean, variance float64) {
	if len(x) == 0 {
		return 0, 0
	}
	for _, v := range x {
		mean += v
	}
	mean /= float64(len(x))
	if len(x) < 2 {
		return mean, 0
	}
	for _, v := range x {
		d := v - mean
		variance += d * d
	}
	return mean, variance / float64(len(x)-1)
}

// ErrTooFewSamples reports a Welch's t-test side with fewer than 2 samples.
var ErrTooFewSamples = errors.New("devops: welch t-test needs >= 2 samples per side")

// WelchTTest compares the means of a and b (each >= 2 samples) and returns
// t = (mean(b)-mean(a))/SE, the Welch–Satterthwaite degrees of freedom and the
// two-tailed p-value. Two zero-variance samples give t=±Inf, p=0 when the
// means differ and t=0, p=1 when they are equal.
func WelchTTest(a, b []float64) (t, df, p float64, err error) {
	if len(a) < 2 || len(b) < 2 {
		return 0, 0, 0, ErrTooFewSamples
	}
	ma, va := meanVar(a)
	mb, vb := meanVar(b)
	t, df, p = welch(len(a), ma, va, len(b), mb, vb)
	return t, df, p, nil
}

func welch(na int, ma, va float64, nb int, mb, vb float64) (t, df, p float64) {
	n1, n2 := float64(na), float64(nb)
	q1, q2 := va/n1, vb/n2
	se := math.Sqrt(q1 + q2)
	if se == 0 {
		if ma == mb {
			return 0, n1 + n2 - 2, 1
		}
		return math.Copysign(math.Inf(1), mb-ma), n1 + n2 - 2, 0
	}
	t = (mb - ma) / se
	df = (q1 + q2) * (q1 + q2) / (q1*q1/(n1-1) + q2*q2/(n2-1))
	return t, df, StudentTTwoTailedP(t, df)
}

// StudentTTwoTailedP is the two-tailed p-value of Student's t distribution
// with df degrees of freedom: I_{df/(df+t²)}(df/2, 1/2).
func StudentTTwoTailedP(t, df float64) float64 {
	if math.IsNaN(t) || math.IsNaN(df) || df <= 0 {
		return math.NaN()
	}
	if math.IsInf(t, 0) {
		return 0
	}
	return regIncBeta(df/(df+t*t), df/2, 0.5)
}

// regIncBeta is the regularized incomplete beta function I_x(a, b).
func regIncBeta(x, a, b float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	la, _ := math.Lgamma(a)
	lb, _ := math.Lgamma(b)
	lab, _ := math.Lgamma(a + b)
	front := math.Exp(lab - la - lb + a*math.Log(x) + b*math.Log1p(-x))
	if x < (a+1)/(a+b+2) {
		return front * betaCF(x, a, b) / a
	}
	return 1 - front*betaCF(1-x, b, a)/b
}

// betaCF evaluates the incomplete beta continued fraction with the modified
// Lentz method.
func betaCF(x, a, b float64) float64 {
	const (
		maxIter = 300
		eps     = 1e-15
		tiny    = 1e-300
	)
	clamp := func(v float64) float64 {
		if math.Abs(v) < tiny {
			return tiny
		}
		return v
	}
	qab, qap, qam := a+b, a+1, a-1
	c := 1.0
	d := 1 / clamp(1-qab*x/qap)
	h := d
	for m := 1; m <= maxIter; m++ {
		fm := float64(m)
		m2 := 2 * fm
		aa := fm * (b - fm) * x / ((qam + m2) * (a + m2))
		d = 1 / clamp(1+aa*d)
		c = clamp(1 + aa/c)
		h *= d * c
		aa = -(a + fm) * (qab + fm) * x / ((a + m2) * (qap + m2))
		d = 1 / clamp(1+aa*d)
		c = clamp(1 + aa/c)
		del := d * c
		h *= del
		if math.Abs(del-1) < eps {
			break
		}
	}
	return h
}

// Percentile returns the nearest-rank p-quantile (ceil(p*n)-th smallest, p in
// [0,1], p=0 the minimum) of a copy of xs; NaN when xs is empty. Under nearest
// rank, Percentile(xs, q) <= X exactly when at least q of xs are <= X.
func Percentile(xs []float64, p float64) float64 {
	if len(xs) == 0 || math.IsNaN(p) || p < 0 || p > 1 {
		return math.NaN()
	}
	ys := slices.Clone(xs)
	slices.Sort(ys)
	i := max(int(math.Ceil(p*float64(len(ys))))-1, 0)
	return ys[i]
}
