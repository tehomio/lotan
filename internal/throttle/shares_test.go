package throttle

import (
	"reflect"
	"testing"
)

func pw(ws ...int) []ProviderWeight {
	out := make([]ProviderWeight, len(ws))
	for i, w := range ws {
		out[i] = ProviderWeight{Key: string(rune('a' + i)), Weight: w, Eligible: true}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The fleet width is shared by provider weight
func TestShares(t *testing.T) {
	second := pw(2, 1)
	second[1].Eligible = false
	first := pw(2, 1)
	first[0].Eligible = false
	none := pw(2, 1)
	none[0].Eligible, none[1].Eligible = false, false
	cases := []struct {
		name  string
		width int
		p     []ProviderWeight
		want  []int
	}{
		{"6 2:1", 6, pw(2, 1), []int{4, 2}},
		{"5 2:1", 5, pw(2, 1), []int{4, 1}},
		{"second ineligible", 6, second, []int{6, 0}},
		{"first ineligible", 6, first, []int{0, 6}},
		{"1 2:1", 1, pw(2, 1), []int{1, 0}},
		{"width 0", 0, pw(2, 1), []int{0, 0}},
		{"none eligible", 6, none, []int{0, 0}},
		{"weight 0 reads 1", 4, pw(1, 0), []int{2, 2}},
		{"weight -3 reads 1", 4, pw(1, -3), []int{2, 2}},
		{"single", 6, pw(1), []int{6}},
	}
	for _, c := range cases {
		if got := Shares(c.width, c.p); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The fleet width is shared by provider weight
func TestSharesSumToWidth(t *testing.T) {
	for _, ws := range [][]int{{2, 1}, {1, 1}, {3, 1}} {
		for w := 0; w <= 20; w++ {
			sum := 0
			for _, s := range Shares(w, pw(ws...)) {
				sum += s
			}
			if sum != w {
				t.Errorf("w=%d weights=%v sum=%d", w, ws, sum)
			}
		}
	}
}
