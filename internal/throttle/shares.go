package throttle

// ProviderWeight is one provider's claim on the width.
type ProviderWeight struct {
	Key      string
	Weight   int
	Eligible bool
}

// Shares splits width over providers in order. Eligible providers get
// floor(width*w_i/sumEligible); the remainder (width - sum of floors) goes to
// the earliest eligible provider in order; an ineligible provider gets 0.
// Weight < 1 reads as 1. width <= 0 or no eligible provider returns all
// zeros. Result has len(providers).
func Shares(width int, providers []ProviderWeight) []int {
	out := make([]int, len(providers))
	weight := func(p ProviderWeight) int { return max(p.Weight, 1) }
	sum, first := 0, -1
	for i, p := range providers {
		if p.Eligible {
			sum += weight(p)
			if first < 0 {
				first = i
			}
		}
	}
	if width <= 0 || first < 0 {
		return out
	}
	used := 0
	for i, p := range providers {
		if p.Eligible {
			out[i] = width * weight(p) / sum
			used += out[i]
		}
	}
	out[first] += width - used
	return out
}
