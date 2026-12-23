// This file renders benchmark reports and run/snapshot comparisons as JSON,
// markdown or an aligned text table.

package bench

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/tehomio/lotan/internal/evalcore"
)

// Report and compare schema tags and output formats.
const (
	ReportSchema  = "lotan.bench.report/v1"
	CompareSchema = "lotan.bench.compare/v1"

	FormatJSON     = "json"
	FormatMarkdown = "md"
	FormatTable    = "table"
)

// RunReport is one run or snapshot rendered for review: its header, the
// N-arm metrics, the per-surface breakdown (runs only; a snapshot keeps no
// surface), the Pareto frontier and the verdict.
type RunReport struct {
	Schema string `json:"schema"`
	// Source is "run" or "snapshot"; ID is the run or snapshot id.
	Source         string          `json:"source"`
	ID             string          `json:"id"`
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
	Surfaces       []SurfaceArm    `json:"surfaces"`
	Pareto         []string        `json:"pareto"`
	Verdict        SnapshotVerdict `json:"verdict"`
}

// SurfaceArm is one arm's results on the tasks of one surface.
type SurfaceArm struct {
	Surface  string  `json:"surface"`
	Arm      string  `json:"arm"`
	Trials   int     `json:"trials"`
	Valid    int     `json:"valid"`
	Passed   int     `json:"passed"`
	PassRate float64 `json:"pass_rate"`
}

// ReportFromSnapshot renders a committed snapshot.
func ReportFromSnapshot(s Snapshot) RunReport {
	r := RunReport{
		Schema: ReportSchema, Source: "snapshot", ID: s.SnapshotID, DatasetID: s.DatasetID,
		DatasetVersion: s.DatasetVersion, GitSHA: s.GitSHA, CreatedAt: s.CreatedAt, Harness: s.Harness, HarnessVersion: s.HarnessVersion,
		Model: s.Model, Tier: s.Tier, Matrix: s.Matrix, Repeats: s.Repeats, Arms: s.Arms,
		Surfaces: []SurfaceArm{}, Pareto: []string{}, Verdict: s.Verdict,
	}
	for _, a := range s.Arms {
		if a.ParetoOptimal {
			r.Pareto = append(r.Pareto, a.Arm)
		}
	}
	return r
}

// ReportFromRun renders a stored run: its compact snapshot projection plus
// the per-surface breakdown of its trials.
func ReportFromRun(run Run) (RunReport, error) {
	s, err := NewSnapshot(run, run.RunID)
	if err != nil {
		return RunReport{}, err
	}
	r := ReportFromSnapshot(s)
	r.Source = "run"
	cells := map[[2]string]*SurfaceArm{}
	for _, t := range run.Trials {
		k := [2]string{t.Surface, t.Arm}
		c := cells[k]
		if c == nil {
			c = &SurfaceArm{Surface: t.Surface, Arm: t.Arm}
			cells[k] = c
		}
		c.Trials++
		if t.Status == evalcore.StatusOK {
			c.Valid++
			if t.Passed {
				c.Passed++
			}
		}
	}
	for _, c := range cells {
		c.PassRate = round6(evalcore.Rate(c.Passed, c.Valid))
		r.Surfaces = append(r.Surfaces, *c)
	}
	slices.SortFunc(r.Surfaces, func(a, b SurfaceArm) int {
		if c := strings.Compare(a.Surface, b.Surface); c != 0 {
			return c
		}
		return strings.Compare(a.Arm, b.Arm)
	})
	return r, nil
}

// CompareResult compares a head run or snapshot with a base one of the same
// dataset: per-arm deltas and Pareto shifts over the arms both ran, per-task
// pass-rate deltas, and the verdict on the verdict arm (candidate when both
// ran it, else full-baseline, else the first common arm) with an exact sign
// test over its per-task pass-rate wins and losses.
type CompareResult struct {
	Schema    string `json:"schema"`
	BaseID    string `json:"base_id"`
	HeadID    string `json:"head_id"`
	DatasetID string `json:"dataset_id"`
	// BaseDatasetVersion and HeadDatasetVersion are the compared sides'
	// dataset versions; Warning is set when they differ and the comparison
	// was explicitly allowed.
	BaseDatasetVersion string      `json:"base_dataset_version"`
	HeadDatasetVersion string      `json:"head_dataset_version"`
	Warning            string      `json:"warning,omitempty"`
	Arm                string      `json:"arm"`
	ArmDeltas          []ArmDelta  `json:"arm_deltas"`
	TaskDeltas         []TaskDelta `json:"task_deltas"`
	// OnlyBase and OnlyHead are arms only one side ran.
	OnlyBase  []string `json:"only_base"`
	OnlyHead  []string `json:"only_head"`
	Wins      int      `json:"wins"`
	Losses    int      `json:"losses"`
	Ties      int      `json:"ties"`
	SignTestP float64  `json:"sign_test_p"`
	BenchVerdict
}

// ArmDelta is one arm's head-minus-base change. MeanUSDDelta is null unless
// both sides are priced.
type ArmDelta struct {
	Arm             string   `json:"arm"`
	BasePassRate    float64  `json:"base_pass_rate"`
	HeadPassRate    float64  `json:"head_pass_rate"`
	PassRateDelta   float64  `json:"pass_rate_delta"`
	PassPowKDelta   float64  `json:"pass_pow_k_delta"`
	MeanTokensDelta float64  `json:"mean_tokens_delta"`
	MeanUSDDelta    *float64 `json:"mean_usd_delta"`
	// The median deltas are set only when both sides have the median.
	MedianTokensDelta *float64 `json:"median_tokens_delta,omitempty"`
	MedianUSDDelta    *float64 `json:"median_usd_delta,omitempty"`
	BasePareto        bool     `json:"base_pareto"`
	HeadPareto        bool     `json:"head_pareto"`
}

// TaskDelta is one task's pass-rate change on one arm both sides ran.
type TaskDelta struct {
	TaskID       string  `json:"task_id"`
	Arm          string  `json:"arm"`
	BasePassRate float64 `json:"base_pass_rate"`
	HeadPassRate float64 `json:"head_pass_rate"`
	Delta        float64 `json:"delta"`
}

func armSummaryOf(a SnapshotArm) ArmSummary {
	s := ArmSummary{Arm: a.Arm, Trials: a.Trials, Valid: a.Valid, Passed: a.Passed, PassRate: a.PassRate,
		WilsonLo: a.WilsonCI[0], WilsonHi: a.WilsonCI[1], PassAtK: a.PassAtK, PassPowK: a.PassPowK,
		MeanTokens: a.MeanTokens, MeanWallMS: a.MeanWallMS, MeanCacheHitRatio: a.MeanCacheHitRatio,
		ParetoOptimal: a.ParetoOptimal}
	if a.MeanUSD != nil {
		s.MeanUSD, s.USDKnown = *a.MeanUSD, true
	}
	if a.MedianTokens != nil {
		s.MedianTokens = *a.MedianTokens
		s.MedianKnown = !s.USDKnown || a.MedianUSD != nil
	}
	if a.MedianUSD != nil {
		s.MedianUSD = *a.MedianUSD
	}
	if a.CostPerPassUSD != nil {
		s.CostPerPassUSD, s.CostPerPassKnown = *a.CostPerPassUSD, true
	}
	if a.EfficiencyPassRate != nil {
		s.EfficiencyPassRate, s.EfficiencyKnown = *a.EfficiencyPassRate, true
	}
	if a.CacheKnown != nil {
		s.CacheKnown = *a.CacheKnown
	}
	return s
}

// CompareOptions tunes CompareWithOptions.
type CompareOptions struct {
	Guardrails Guardrails
	// AllowVersionMismatch compares snapshots of different dataset versions
	// with a warning instead of refusing.
	AllowVersionMismatch bool
}

// Compare compares head with base under g, refusing a dataset version
// mismatch; see CompareWithOptions.
func Compare(base, head Snapshot, g Guardrails) (CompareResult, error) {
	return CompareWithOptions(base, head, CompareOptions{Guardrails: g})
}

// CompareWithOptions compares head with base (a stored run compares through
// its NewSnapshot projection). Snapshots of different datasets are refused,
// and so are different dataset versions unless opts.AllowVersionMismatch,
// which instead sets the result's Warning. The cache-hit floor applies when
// the head arm records cache telemetry (cache_known), or, for a snapshot
// without that flag, when its mean ratio is positive.
func CompareWithOptions(base, head Snapshot, opts CompareOptions) (CompareResult, error) {
	g := opts.Guardrails
	if base.DatasetID != head.DatasetID {
		return CompareResult{}, fmt.Errorf("compare: dataset %q of %s differs from dataset %q of %s",
			head.DatasetID, head.SnapshotID, base.DatasetID, base.SnapshotID)
	}
	warning := ""
	if base.DatasetVersion != head.DatasetVersion {
		if !opts.AllowVersionMismatch {
			return CompareResult{}, evalcore.Refusef("compare: dataset version %q of %s differs from %q of %s; pass --allow-version-mismatch to compare anyway",
				head.DatasetVersion, head.SnapshotID, base.DatasetVersion, base.SnapshotID)
		}
		warning = fmt.Sprintf("dataset version mismatch: %s (%s) vs %s (%s)", base.SnapshotID, base.DatasetVersion, head.SnapshotID, head.DatasetVersion)
	}
	c := CompareResult{Schema: CompareSchema, BaseID: base.SnapshotID, HeadID: head.SnapshotID,
		DatasetID: base.DatasetID, BaseDatasetVersion: base.DatasetVersion, HeadDatasetVersion: head.DatasetVersion,
		Warning: warning, ArmDeltas: []ArmDelta{}, TaskDeltas: []TaskDelta{},
		OnlyBase: []string{}, OnlyHead: []string{}}
	baseArms := map[string]SnapshotArm{}
	for _, a := range base.Arms {
		baseArms[a.Arm] = a
	}
	headArms := map[string]SnapshotArm{}
	var common []string
	for _, a := range head.Arms {
		headArms[a.Arm] = a
		b, ok := baseArms[a.Arm]
		if !ok {
			c.OnlyHead = append(c.OnlyHead, a.Arm)
			continue
		}
		common = append(common, a.Arm)
		d := ArmDelta{Arm: a.Arm, BasePassRate: b.PassRate, HeadPassRate: a.PassRate,
			PassRateDelta: round6(a.PassRate - b.PassRate), PassPowKDelta: round6(a.PassPowK - b.PassPowK),
			MeanTokensDelta: round6(a.MeanTokens - b.MeanTokens), BasePareto: b.ParetoOptimal, HeadPareto: a.ParetoOptimal}
		if a.MeanUSD != nil && b.MeanUSD != nil {
			v := *a.MeanUSD - *b.MeanUSD
			d.MeanUSDDelta = round6p(&v)
		}
		if a.MedianTokens != nil && b.MedianTokens != nil {
			v := round6(*a.MedianTokens - *b.MedianTokens)
			d.MedianTokensDelta = &v
		}
		if a.MedianUSD != nil && b.MedianUSD != nil {
			v := round6(*a.MedianUSD - *b.MedianUSD)
			d.MedianUSDDelta = &v
		}
		c.ArmDeltas = append(c.ArmDeltas, d)
	}
	for _, a := range base.Arms {
		if _, ok := headArms[a.Arm]; !ok {
			c.OnlyBase = append(c.OnlyBase, a.Arm)
		}
	}
	if len(common) == 0 {
		return CompareResult{}, fmt.Errorf("compare: %s and %s share no arm", base.SnapshotID, head.SnapshotID)
	}
	slices.Sort(common)
	c.Arm = common[0]
	for _, pref := range []string{ArmCandidate, ArmFullBaseline} {
		if slices.Contains(common, pref) {
			c.Arm = pref
			break
		}
	}

	baseTasks := taskRates(base)
	headTasks := taskRates(head)
	incomplete := 0
	for _, k := range sortedTaskKeys(baseTasks, headTasks) {
		b, inBase := baseTasks[k]
		h, inHead := headTasks[k]
		if !slices.Contains(common, k[1]) {
			continue
		}
		if !inBase || !inHead {
			if k[1] == c.Arm {
				incomplete++
			}
			continue
		}
		c.TaskDeltas = append(c.TaskDeltas, TaskDelta{TaskID: k[0], Arm: k[1], BasePassRate: b, HeadPassRate: h, Delta: round6(h - b)})
		if k[1] == c.Arm {
			switch evalcore.Sign(h - b) {
			case 1:
				c.Wins++
			case -1:
				c.Losses++
			default:
				c.Ties++
			}
		}
	}
	c.SignTestP = round6(evalcore.SignTest(c.Wins, c.Losses))
	bs, hs := armSummaryOf(baseArms[c.Arm]), armSummaryOf(headArms[c.Arm])
	incomplete += (bs.Trials - bs.Valid) + (hs.Trials - hs.Valid)
	bs.Arm, hs.Arm = c.BaseID+"/"+c.Arm, c.HeadID+"/"+c.Arm // reasons name both sides
	headCache := hs.MeanCacheHitRatio > 0
	if headArms[c.Arm].CacheKnown != nil {
		headCache = *headArms[c.Arm].CacheKnown
	}
	c.BenchVerdict = DecideBench(BenchInput{Incomplete: incomplete, Base: bs, Head: hs,
		HeadCacheKnown: headCache, Guardrails: g, Mode: CompareModeCandidate, SignTestP: c.SignTestP, SignTestKnown: true})
	return c, nil
}

func taskRates(s Snapshot) map[[2]string]float64 {
	out := map[[2]string]float64{}
	for _, t := range s.Tasks {
		for _, a := range t.Arms {
			out[[2]string{t.TaskID, a.Arm}] = a.PassRate
		}
	}
	return out
}

func sortedTaskKeys(ms ...map[[2]string]float64) [][2]string {
	seen := map[[2]string]bool{}
	var keys [][2]string
	for _, m := range ms {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	slices.SortFunc(keys, func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	})
	return keys
}

// WriteReport renders r in format (FormatJSON, FormatMarkdown or FormatTable).
func WriteReport(w io.Writer, r RunReport, format string) error {
	switch format {
	case FormatJSON:
		return writeJSON(w, r)
	case FormatMarkdown:
		return writeReportMarkdown(w, r)
	case FormatTable:
		return writeReportTable(w, r)
	}
	return unknownFormat(format)
}

// WriteCompare renders c in format (FormatJSON, FormatMarkdown or FormatTable).
func WriteCompare(w io.Writer, c CompareResult, format string) error {
	switch format {
	case FormatJSON:
		return writeJSON(w, c)
	case FormatMarkdown:
		return writeCompareMarkdown(w, c)
	case FormatTable:
		return writeCompareTable(w, c)
	}
	return unknownFormat(format)
}

func unknownFormat(format string) error {
	return evalcore.Refusef("unknown format %q (want %s, %s or %s)", format, FormatTable, FormatMarkdown, FormatJSON)
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

var armHeader = []string{"arm", "pass_rate", "wilson_ci", "pass@k", "pass^k", "mean_tokens", "mean_usd", "median_usd", "cost_per_pass", "efficiency", "cache_hit", "mean_wall_ms", "pareto"}

func optFloat(v *float64, format string) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf(format, *v)
}

func armRow(a SnapshotArm) []string {
	usd := optFloat(a.MeanUSD, "%.4f")
	pareto := ""
	if a.ParetoOptimal {
		pareto = "*"
	}
	return []string{a.Arm, fmt.Sprintf("%.3f (%d/%d)", a.PassRate, a.Passed, a.Valid),
		fmt.Sprintf("[%.3f, %.3f]", a.WilsonCI[0], a.WilsonCI[1]), fmt.Sprintf("%.3f", a.PassAtK),
		fmt.Sprintf("%.3f", a.PassPowK), fmt.Sprintf("%.0f", a.MeanTokens), usd,
		optFloat(a.MedianUSD, "%.4f"), optFloat(a.CostPerPassUSD, "%.4f"), optFloat(a.EfficiencyPassRate, "%.3f"),
		fmt.Sprintf("%.2f", a.MeanCacheHitRatio), fmt.Sprintf("%.0f", a.MeanWallMS), pareto}
}

var surfaceHeader = []string{"surface", "arm", "pass_rate", "passed", "valid", "trials"}

func surfaceRow(s SurfaceArm) []string {
	return []string{s.Surface, s.Arm, fmt.Sprintf("%.3f", s.PassRate), fmt.Sprint(s.Passed), fmt.Sprint(s.Valid), fmt.Sprint(s.Trials)}
}

var deltaHeader = []string{"arm", "base_pass_rate", "head_pass_rate", "Δpass_rate", "Δpass^k", "Δmean_tokens", "Δmean_usd", "Δmedian_usd", "pareto"}

func deltaRow(d ArmDelta) []string {
	usd := optFloat(d.MeanUSDDelta, "%+.4f")
	return []string{d.Arm, fmt.Sprintf("%.3f", d.BasePassRate), fmt.Sprintf("%.3f", d.HeadPassRate),
		fmt.Sprintf("%+.3f", d.PassRateDelta), fmt.Sprintf("%+.3f", d.PassPowKDelta),
		fmt.Sprintf("%+.0f", d.MeanTokensDelta), usd, optFloat(d.MedianUSDDelta, "%+.4f"), paretoShift(d.BasePareto, d.HeadPareto)}
}

func paretoShift(base, head bool) string {
	switch {
	case base && head:
		return "kept"
	case head:
		return "joined"
	case base:
		return "left"
	}
	return ""
}

var taskHeader = []string{"task", "arm", "base", "head", "Δ"}

// changedTasks are the task deltas worth a reviewer's eye: regressions
// first, then improvements.
func changedTasks(ds []TaskDelta) [][]string {
	var rows [][]string
	for _, sign := range []int{-1, 1} {
		for _, d := range ds {
			if evalcore.Sign(d.Delta) == sign {
				rows = append(rows, []string{d.TaskID, d.Arm, fmt.Sprintf("%.3f", d.BasePassRate),
					fmt.Sprintf("%.3f", d.HeadPassRate), fmt.Sprintf("%+.3f", d.Delta)})
			}
		}
	}
	return rows
}

func mdTable(w io.Writer, header []string, rows [][]string) {
	esc := func(cells []string) string {
		out := make([]string, len(cells))
		for i, c := range cells {
			out[i] = strings.ReplaceAll(c, "|", `\|`)
		}
		return "| " + strings.Join(out, " | ") + " |"
	}
	_, _ = fmt.Fprintln(w, esc(header))
	_, _ = fmt.Fprintln(w, "|"+strings.Repeat(" --- |", len(header)))
	for _, r := range rows {
		_, _ = fmt.Fprintln(w, esc(r))
	}
	_, _ = fmt.Fprintln(w)
}

func textTable(w io.Writer, header []string, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(header, "\t"))
	for _, r := range rows {
		_, _ = fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintln(w)
	return err
}

func reportRows(r RunReport) (arms, surfaces [][]string) {
	for _, a := range r.Arms {
		arms = append(arms, armRow(a))
	}
	for _, s := range r.Surfaces {
		surfaces = append(surfaces, surfaceRow(s))
	}
	return arms, surfaces
}

func writeReportMarkdown(w io.Writer, r RunReport) error {
	_, _ = fmt.Fprintf(w, "# Benchmark %s %s\n\n", r.Source, r.ID)
	_, _ = fmt.Fprintf(w, "Dataset `%s` %s · matrix `%s` · model `%s` (tier %s) · harness %s · %d repeats · git %s · %s\n\n",
		r.DatasetID, r.DatasetVersion, r.Matrix, r.Model, orNA(r.Tier), harnessText(r), r.Repeats, orNA(r.GitSHA), r.CreatedAt)
	_, _ = fmt.Fprintf(w, "**Verdict: %s**: %s\n\n", orNA(r.Verdict.Verdict), r.Verdict.Reason)
	arms, surfaces := reportRows(r)
	_, _ = fmt.Fprintln(w, "## Arms")
	_, _ = fmt.Fprintln(w)
	mdTable(w, armHeader, arms)
	_, _ = fmt.Fprintf(w, "Pareto frontier: %s\n\n", orNA(strings.Join(r.Pareto, ", ")))
	if len(surfaces) > 0 {
		_, _ = fmt.Fprintln(w, "## Surfaces")
		_, _ = fmt.Fprintln(w)
		mdTable(w, surfaceHeader, surfaces)
	}
	return nil
}

func writeReportTable(w io.Writer, r RunReport) error {
	_, _ = fmt.Fprintf(w, "%s %s  dataset=%s@%s matrix=%s model=%s tier=%s harness=%s repeats=%d\n",
		r.Source, r.ID, r.DatasetID, r.DatasetVersion, r.Matrix, r.Model, orNA(r.Tier), harnessText(r), r.Repeats)
	_, _ = fmt.Fprintf(w, "verdict: %s: %s\n\n", orNA(r.Verdict.Verdict), r.Verdict.Reason)
	arms, surfaces := reportRows(r)
	if err := textTable(w, armHeader, arms); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "pareto: %s\n\n", orNA(strings.Join(r.Pareto, ", ")))
	if len(surfaces) > 0 {
		return textTable(w, surfaceHeader, surfaces)
	}
	return nil
}

func compareRows(c CompareResult) (deltas, tasks [][]string) {
	for _, d := range c.ArmDeltas {
		deltas = append(deltas, deltaRow(d))
	}
	return deltas, changedTasks(c.TaskDeltas)
}

func compareSummary(c CompareResult) string {
	s := fmt.Sprintf("verdict arm %s: %d wins, %d losses, %d ties, sign-test p=%.4f\ndataset version: base %s, head %s",
		c.Arm, c.Wins, c.Losses, c.Ties, c.SignTestP, orNA(c.BaseDatasetVersion), orNA(c.HeadDatasetVersion))
	if c.Warning != "" {
		s += "\nwarning: " + c.Warning
	}
	return s
}

// harnessText is the harness name with its version when known.
func harnessText(r RunReport) string {
	if r.HarnessVersion == "" {
		return r.Harness
	}
	return r.Harness + " " + r.HarnessVersion
}

func writeCompareMarkdown(w io.Writer, c CompareResult) error {
	_, _ = fmt.Fprintf(w, "# Benchmark compare %s → %s\n\n", c.BaseID, c.HeadID)
	_, _ = fmt.Fprintf(w, "**Verdict: %s**: %s\n\n%s\n\n", c.Verdict, c.Reason, compareSummary(c))
	deltas, tasks := compareRows(c)
	_, _ = fmt.Fprintln(w, "## Arm deltas")
	_, _ = fmt.Fprintln(w)
	mdTable(w, deltaHeader, deltas)
	if len(c.OnlyBase)+len(c.OnlyHead) > 0 {
		_, _ = fmt.Fprintf(w, "Only in base: %s · only in head: %s\n\n", orNA(strings.Join(c.OnlyBase, ", ")), orNA(strings.Join(c.OnlyHead, ", ")))
	}
	if len(tasks) > 0 {
		_, _ = fmt.Fprintln(w, "## Task regressions and improvements")
		_, _ = fmt.Fprintln(w)
		mdTable(w, taskHeader, tasks)
	}
	return nil
}

func writeCompareTable(w io.Writer, c CompareResult) error {
	_, _ = fmt.Fprintf(w, "compare %s -> %s  dataset=%s\n", c.BaseID, c.HeadID, c.DatasetID)
	_, _ = fmt.Fprintf(w, "verdict: %s: %s\n%s\n\n", c.Verdict, c.Reason, compareSummary(c))
	deltas, tasks := compareRows(c)
	if err := textTable(w, deltaHeader, deltas); err != nil {
		return err
	}
	if len(tasks) > 0 {
		return textTable(w, taskHeader, tasks)
	}
	return nil
}

func orNA(s string) string {
	if s == "" {
		return "n/a"
	}
	return s
}
