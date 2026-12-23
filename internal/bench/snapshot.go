// This file defines the compact lotan.bench.snapshot/v1 JSON: its builder
// from a stored run, deterministic writer, and strict reader.

package bench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
)

const (
	// MaxSnapshotBytes is the largest snapshot WriteSnapshot emits.
	MaxSnapshotBytes = 64 << 10
	// maxSnapshotReadBytes is the largest snapshot ReadSnapshot accepts.
	maxSnapshotReadBytes = 1 << 20

	snapshotTimeLayout = "2006-01-02T15:04:05Z"
)

// Snapshot is the committed, reviewable record of one benchmark run. It holds
// summary metrics only: no transcripts, grader output, or local paths.
type Snapshot struct {
	Schema         string          `json:"schema"`
	SnapshotID     string          `json:"snapshot_id"`
	DatasetID      string          `json:"dataset_id"`
	DatasetVersion string          `json:"dataset_version"`
	GitSHA         string          `json:"git_sha"`
	CreatedAt      string          `json:"created_at"`
	Harness        string          `json:"harness"`
	HarnessVersion string          `json:"harness_version,omitempty"`
	Model          string          `json:"model"`
	Tier           string          `json:"tier"`
	Matrix         string          `json:"matrix"`
	Repeats        int             `json:"repeats"`
	Arms           []SnapshotArm   `json:"arms"`
	Tasks          []SnapshotTask  `json:"tasks"`
	Verdict        SnapshotVerdict `json:"verdict"`
}

// SnapshotArm is one arm's summary metrics. MeanUSD is null for an unpriced model.
type SnapshotArm struct {
	Arm               string     `json:"arm"`
	Trials            int        `json:"trials"`
	Valid             int        `json:"valid"`
	Passed            int        `json:"passed"`
	PassRate          float64    `json:"pass_rate"`
	WilsonCI          [2]float64 `json:"wilson_ci"`
	PassAtK           float64    `json:"pass_at_k"`
	PassPowK          float64    `json:"pass_pow_k"`
	MeanTokens        float64    `json:"mean_tokens"`
	MeanUSD           *float64   `json:"mean_usd"`
	MeanWallMS        float64    `json:"mean_wall_ms"`
	MeanCacheHitRatio float64    `json:"mean_cache_hit_ratio"`
	ParetoOptimal     bool       `json:"pareto_optimal"`
	// The fields below are additive and optional: a snapshot written before
	// they existed omits them.
	MedianTokens       *float64 `json:"median_tokens,omitempty"`
	MedianUSD          *float64 `json:"median_usd,omitempty"`
	CostPerPassUSD     *float64 `json:"cost_per_pass_usd,omitempty"`
	EfficiencyPassRate *float64 `json:"efficiency_pass_rate,omitempty"`
	CacheKnown         *bool    `json:"cache_known,omitempty"`
}

// SnapshotTask is one task's per-arm results.
type SnapshotTask struct {
	TaskID string            `json:"task_id"`
	Arms   []SnapshotTaskArm `json:"arms"`
}

// SnapshotTaskArm is one arm's result on one task, over its valid trials.
type SnapshotTaskArm struct {
	Arm        string   `json:"arm"`
	PassRate   float64  `json:"pass_rate"`
	PassPowK   float64  `json:"pass_pow_k"`
	MeanTokens float64  `json:"mean_tokens"`
	MeanUSD    *float64 `json:"mean_usd"`
	// MedianTokens and MedianUSD are the cell's valid-trial medians; MedianUSD
	// is omitted unless every valid trial is priced.
	MedianTokens *float64 `json:"median_tokens,omitempty"`
	MedianUSD    *float64 `json:"median_usd,omitempty"`
}

// SnapshotVerdict is the run's candidate-versus-baseline decision.
type SnapshotVerdict struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// round6 keeps floats short and stable across platforms.
func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

func round6p(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round6(*v)
	return &r
}

// NewSnapshot projects a stored run into a snapshot named snapshotID (the
// file stem it will be committed under). The projection drops every raw field:
// only metrics and the run's identifying header survive. Arms and tasks are
// sorted by name, so the result does not depend on insertion order.
func NewSnapshot(run Run, snapshotID string) (Snapshot, error) {
	s := Snapshot{
		Schema:         SnapshotSchema,
		SnapshotID:     snapshotID,
		DatasetID:      run.DatasetID,
		DatasetVersion: run.DatasetVersion,
		GitSHA:         run.GitSHA,
		CreatedAt:      run.CreatedAt.UTC().Format(snapshotTimeLayout),
		Harness:        run.Harness,
		HarnessVersion: run.HarnessVersion,
		Model:          run.Model,
		Tier:           run.Tier,
		Matrix:         run.MatrixName,
		Repeats:        run.Repeats,
		Arms:           []SnapshotArm{},
		Tasks:          []SnapshotTask{},
		Verdict:        SnapshotVerdict{Verdict: run.Verdict, Reason: run.VerdictReason},
	}
	for _, a := range run.Arms {
		arm := SnapshotArm{
			Arm: a.Arm, Trials: a.Trials, Valid: a.Valid, Passed: a.Passed,
			PassRate: round6(a.PassRate), WilsonCI: [2]float64{round6(a.WilsonLo), round6(a.WilsonHi)},
			PassAtK: round6(a.PassAtK), PassPowK: round6(a.PassPowK), MeanTokens: round6(a.MeanTokens),
			MeanWallMS: round6(a.MeanWallMS), MeanCacheHitRatio: round6(a.MeanCacheHitRatio),
			ParetoOptimal: a.ParetoOptimal,
		}
		if a.USDKnown {
			arm.MeanUSD = round6p(&a.MeanUSD)
		}
		if a.MedianKnown {
			v := round6(a.MedianTokens)
			arm.MedianTokens = &v
			if a.USDKnown {
				arm.MedianUSD = round6p(&a.MedianUSD)
			}
		}
		if a.CostPerPassKnown {
			arm.CostPerPassUSD = round6p(&a.CostPerPassUSD)
		}
		if a.EfficiencyKnown {
			arm.EfficiencyPassRate = round6p(&a.EfficiencyPassRate)
		}
		// Rows stored before cache_known existed default it to false, so a
		// positive hit ratio also proves telemetry.
		cacheKnown := a.CacheKnown || a.MeanCacheHitRatio > 0
		arm.CacheKnown = &cacheKnown
		s.Arms = append(s.Arms, arm)
	}
	slices.SortFunc(s.Arms, func(a, b SnapshotArm) int { return strings.Compare(a.Arm, b.Arm) })

	type cell struct {
		n, passed, tokens  int64
		usd                float64
		priced             int64
		tokenVals, usdVals []float64
	}
	cells := map[string]map[string]*cell{}
	for _, t := range run.Trials {
		if t.Status != evalcore.StatusOK {
			continue
		}
		byArm := cells[t.TaskID]
		if byArm == nil {
			byArm = map[string]*cell{}
			cells[t.TaskID] = byArm
		}
		c := byArm[t.Arm]
		if c == nil {
			c = &cell{}
			byArm[t.Arm] = c
		}
		c.n++
		c.tokens += t.TotalTokens
		c.tokenVals = append(c.tokenVals, float64(t.TotalTokens))
		if t.Passed {
			c.passed++
		}
		if t.USDCost != nil {
			c.priced++
			c.usd += *t.USDCost
			c.usdVals = append(c.usdVals, *t.USDCost)
		}
	}
	for taskID, byArm := range cells {
		task := SnapshotTask{TaskID: taskID, Arms: []SnapshotTaskArm{}}
		for arm, c := range byArm {
			ta := SnapshotTaskArm{
				Arm:        arm,
				PassRate:   round6(float64(c.passed) / float64(c.n)),
				PassPowK:   round6(evalcore.PassPowK(int(c.n), int(c.passed), run.Repeats)),
				MeanTokens: round6(float64(c.tokens) / float64(c.n)),
			}
			mt := round6(median(c.tokenVals))
			ta.MedianTokens = &mt
			if c.priced == c.n { // a mean over partly unpriced trials would understate cost
				m := round6(c.usd / float64(c.n))
				ta.MeanUSD = &m
				mu := round6(median(c.usdVals))
				ta.MedianUSD = &mu
			}
			task.Arms = append(task.Arms, ta)
		}
		slices.SortFunc(task.Arms, func(a, b SnapshotTaskArm) int { return strings.Compare(a.Arm, b.Arm) })
		s.Tasks = append(s.Tasks, task)
	}
	slices.SortFunc(s.Tasks, func(a, b SnapshotTask) int { return strings.Compare(a.TaskID, b.TaskID) })

	if err := s.validate(); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

// localPathRE matches a token that starts like an absolute, home-relative or
// drive-letter path.
var localPathRE = regexp.MustCompile(`(^|[\s"'=(])(/[A-Za-z._~-]|~/|[A-Za-z]:[\\/])`)

func (s Snapshot) validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("invalid snapshot: "+format, args...)
	}
	if s.Schema != SnapshotSchema {
		return bad("schema %q is not %q", s.Schema, SnapshotSchema)
	}
	if !idRE.MatchString(s.SnapshotID) {
		return bad("snapshot_id %q must match %s", s.SnapshotID, idRE)
	}
	if s.DatasetID == "" {
		return bad("dataset_id is empty")
	}
	if _, err := time.Parse(snapshotTimeLayout, s.CreatedAt); err != nil {
		return bad("created_at %q is not %s", s.CreatedAt, snapshotTimeLayout)
	}
	strs := []string{s.DatasetID, s.DatasetVersion, s.GitSHA, s.Harness, s.HarnessVersion, s.Model, s.Tier, s.Matrix,
		s.Verdict.Verdict, s.Verdict.Reason}
	arms := map[string]bool{}
	for _, a := range s.Arms {
		if a.Arm == "" || arms[a.Arm] {
			return bad("arm %q is empty or repeated", a.Arm)
		}
		arms[a.Arm] = true
		strs = append(strs, a.Arm)
	}
	for _, t := range s.Tasks {
		strs = append(strs, t.TaskID)
		seen := map[string]bool{}
		for _, a := range t.Arms {
			if !arms[a.Arm] || seen[a.Arm] {
				return bad("task %q: arm %q is unknown or repeated", t.TaskID, a.Arm)
			}
			seen[a.Arm] = true
		}
	}
	for _, v := range strs {
		if localPathRE.MatchString(v) {
			return bad("%q looks like a local path", v)
		}
	}
	return nil
}

// WriteSnapshot validates s and writes it as indented JSON with a fixed field
// order and a trailing newline: the same snapshot always yields the same
// bytes, and a changed metric yields a line-level diff. A snapshot over
// MaxSnapshotBytes is refused.
func WriteSnapshot(w io.Writer, s Snapshot) error {
	if err := s.validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding snapshot: %w", err)
	}
	b = append(b, '\n')
	if len(b) > MaxSnapshotBytes {
		return fmt.Errorf("snapshot is %d bytes, over the %d byte cap", len(b), MaxSnapshotBytes)
	}
	_, err = w.Write(b)
	return err
}

// ReadSnapshot reads and validates one snapshot. It refuses input over 1 MiB,
// unknown fields, trailing data, the wrong schema, and local paths.
func ReadSnapshot(r io.Reader) (Snapshot, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxSnapshotReadBytes+1))
	if err != nil {
		return Snapshot{}, fmt.Errorf("reading snapshot: %w", err)
	}
	if len(b) > maxSnapshotReadBytes {
		return Snapshot{}, fmt.Errorf("invalid snapshot: over the %d byte cap", maxSnapshotReadBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var s Snapshot
	if err := dec.Decode(&s); err != nil {
		return Snapshot{}, fmt.Errorf("invalid snapshot: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Snapshot{}, errors.New("invalid snapshot: trailing data after the JSON document")
	}
	if err := s.validate(); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}
