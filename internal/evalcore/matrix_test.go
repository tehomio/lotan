package evalcore

import (
	"errors"
	"testing"
)

func TestAssignMatrixTrialsCounterbalancesArmsWithinBlocks(t *testing.T) {
	arms := []string{"bare", "context-only", "skills-only", "full"}
	cases := []string{"c1", "c2", "c3"}
	const repeats = 4
	trials, mapping, err := AssignMatrixTrials(cases, arms, repeats)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(cases) * repeats * len(arms); len(trials) != want || len(mapping) != want {
		t.Fatalf("got %d trials, %d mapped; want %d", len(trials), len(mapping), want)
	}
	blocks := map[int][]Trial{}
	perCase := map[string]int{}
	for _, tr := range trials {
		if !TrialIDRE.MatchString(tr.ID) {
			t.Errorf("trial id %q is not opaque", tr.ID)
		}
		blocks[tr.Pair] = append(blocks[tr.Pair], tr)
	}
	first := map[string]int{}
	for b := range len(cases) * repeats {
		block := blocks[b]
		seen := map[string]bool{}
		for _, tr := range block {
			if tr.Case != block[0].Case {
				t.Errorf("block %d mixes cases %s and %s", b, tr.Case, block[0].Case)
			}
			seen[mapping[tr.ID]] = true
		}
		if len(block) != len(arms) || len(seen) != len(arms) {
			t.Errorf("block %d holds arms %v, want one trial of each of %v", b, seen, arms)
		}
		perCase[block[0].Case]++
		first[mapping[block[0].ID]]++
	}
	for _, c := range cases {
		if perCase[c] != repeats {
			t.Errorf("case %s has %d blocks, want %d", c, perCase[c], repeats)
		}
	}
	// 12 blocks over 4 arms: each arm leads exactly 3 blocks.
	for _, a := range arms {
		if first[a] != len(cases)*repeats/len(arms) {
			t.Errorf("arm %s runs first in %d blocks; leads %v are unbalanced", a, first[a], first)
		}
	}
}

func TestAssignMatrixTrialsRefusesMalformedMatrices(t *testing.T) {
	for name, tc := range map[string]struct {
		arms    []string
		repeats int
	}{
		"one arm":        {[]string{"a"}, 1},
		"duplicate arms": {[]string{"a", "b", "a"}, 1},
		"zero repeats":   {[]string{"a", "b"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := AssignMatrixTrials([]string{"c"}, tc.arms, tc.repeats); !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
		})
	}
}
