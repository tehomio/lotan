package evalcore

import "math"

// PassAtK is the unbiased estimate 1 - C(n-c, k) / C(n, k) that at least one
// of k samples passes, from c passes in n runs (k <= n).
func PassAtK(n, c, k int) float64 {
	if n-c < k {
		return 1
	}
	// 1 - prod_{i=n-c+1}^{n} (1 - k/i), the numerically stable form.
	p := 1.0
	for i := n - c + 1; i <= n; i++ {
		p *= 1 - float64(k)/float64(i)
	}
	return 1 - p
}

// PassPowK (pass^k) is the consistency estimate (c/n)^k that all k samples pass.
func PassPowK(n, c, k int) float64 {
	if n == 0 {
		return 0
	}
	return math.Pow(float64(c)/float64(n), float64(k))
}

// Wilson is the Wilson score 95% interval of c successes in n trials.
func Wilson(n, c int) [2]float64 {
	if n == 0 {
		return [2]float64{0, 1}
	}
	const z = 1.959963984540054
	fn, p := float64(n), float64(c)/float64(n)
	den := 1 + z*z/fn
	mid := (p + z*z/(2*fn)) / den
	half := z * math.Sqrt(p*(1-p)/fn+z*z/(4*fn*fn)) / den
	return [2]float64{math.Max(0, mid-half), math.Min(1, mid+half)}
}

// SignTest is the two-sided exact sign-test p-value of wins against losses
// (ties dropped): 2 * P(X <= min(wins, losses)) for X ~ Binomial(n, 1/2).
func SignTest(wins, losses int) float64 {
	n := wins + losses
	if n == 0 {
		return 1
	}
	tail := 0.0
	for i := 0; i <= min(wins, losses); i++ {
		tail += math.Exp(logChoose(n, i) - float64(n)*math.Ln2)
	}
	return math.Min(1, 2*tail)
}

func logChoose(n, k int) float64 {
	a, _ := math.Lgamma(float64(n + 1))
	b, _ := math.Lgamma(float64(k + 1))
	c, _ := math.Lgamma(float64(n - k + 1))
	return a - b - c
}

// Rate is c/n, zero when n is.
func Rate(c, n int) float64 {
	if n == 0 {
		return 0
	}
	return float64(c) / float64(n)
}

// Eps absorbs float noise when a delta is compared with zero.
const Eps = 1e-9

// Sign is the sign of x, with |x| <= Eps counted as zero.
func Sign(x float64) int {
	switch {
	case x > Eps:
		return 1
	case x < -Eps:
		return -1
	}
	return 0
}
