// Package baseline provides statistical and pricing primitives for baseline reports.
package baseline

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
)

// MinArm is the minimum run count per arm.
const MinArm = 20

// MinEligible is the minimum eligible count per signal and arm.
const MinEligible = 20

// Verdict describes a non-inferiority decision.
type Verdict string

const (
	// VerdictNonInferior means the upper bound is within the margin.
	VerdictNonInferior Verdict = "non-inferior"
	// VerdictInferior means the lower bound exceeds the margin.
	VerdictInferior Verdict = "inferior"
	// VerdictInconclusive means the interval crosses the margin.
	VerdictInconclusive Verdict = "inconclusive"
)

// Quantile uses nearest rank, ceil(q*n), on a sorted copy, with q=0 selecting
// the minimum. Empty samples or q outside [0,1] return NaN.
func Quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 || math.IsNaN(q) || q < 0 || q > 1 {
		return math.NaN()
	}
	ys := append([]float64(nil), xs...)
	sort.Float64s(ys)
	i := int(math.Ceil(q*float64(len(ys)))) - 1
	if i < 0 {
		i = 0
	}
	return ys[i]
}

// Median returns the nearest-rank median.
func Median(xs []float64) float64 { return Quantile(xs, .5) }

// P90 returns the nearest-rank 90th percentile.
func P90(xs []float64) float64 { return Quantile(xs, .9) }

func bootstrap(a, b []float64, stat func([]float64) float64, resamples int, seed uint64, diff bool) (float64, float64) {
	if len(a) == 0 || (diff && len(b) == 0) || stat == nil {
		return math.NaN(), math.NaN()
	}
	if resamples <= 0 {
		resamples = 2000
	}
	if seed == 0 {
		seed = 1
	}
	rng := rand.New(rand.NewPCG(seed, seed))
	vals := make([]float64, resamples)
	aa := make([]float64, len(a))
	bb := make([]float64, len(b))
	for i := range vals {
		for j := range aa {
			aa[j] = a[rng.IntN(len(a))]
		}
		av := stat(aa)
		if diff {
			for j := range bb {
				bb[j] = b[rng.IntN(len(b))]
			}
			vals[i] = stat(bb) - av
		} else {
			vals[i] = av
		}
	}
	return Quantile(vals, .025), Quantile(vals, .975)
}

// BootstrapCI returns a deterministic 95% percentile bootstrap interval. Zero
// seed selects seed 1 and nonpositive resamples select 2000.
func BootstrapCI(xs []float64, stat func([]float64) float64, resamples int, seed uint64) (lo, hi float64) {
	return bootstrap(xs, nil, stat, resamples, seed, false)
}

// BootstrapDiffCI independently resamples both arms and estimates B minus A.
// Defaults and invalid inputs are the same as BootstrapCI.
func BootstrapDiffCI(a, b []float64, stat func([]float64) float64, resamples int, seed uint64) (lo, hi float64) {
	return bootstrap(a, b, stat, resamples, seed, true)
}

// Wilson returns the 95% score interval. Invalid counts (n<=0, k<0 or k>n)
// return two NaNs; use NewcombeDiff when an explicit error is needed.
func Wilson(k, n int) (lo, hi float64) {
	if n <= 0 || k < 0 || k > n {
		return math.NaN(), math.NaN()
	}
	const z = 1.959964
	p := float64(k) / float64(n)
	nf := float64(n)
	z2 := z * z
	denom := 1 + z2/nf
	center := (p + z2/(2*nf)) / denom
	radius := z * math.Sqrt(p*(1-p)/nf+z2/(4*nf*nf)) / denom
	return math.Max(0, center-radius), math.Min(1, center+radius)
}

// NewcombeDiff returns B minus A and its 95% hybrid score interval, using
// Newcombe (1998), method 10. Invalid counts return an error.
func NewcombeDiff(kA, nA, kB, nB int) (diff, lo, hi float64, err error) {
	if nA <= 0 || nB <= 0 || kA < 0 || kA > nA || kB < 0 || kB > nB {
		return 0, 0, 0, fmt.Errorf("invalid event counts: %d/%d, %d/%d", kA, nA, kB, nB)
	}
	a, b := float64(kA)/float64(nA), float64(kB)/float64(nB)
	la, ha := Wilson(kA, nA)
	lb, hb := Wilson(kB, nB)
	diff = b - a
	return diff, diff - math.Hypot(b-lb, ha-a), diff + math.Hypot(hb-b, a-la), nil
}

// NonInferior classifies a bad-event difference interval against margin.
func NonInferior(lo, hi, margin float64) Verdict {
	if hi <= margin {
		return VerdictNonInferior
	}
	if lo > margin {
		return VerdictInferior
	}
	return VerdictInconclusive
}
