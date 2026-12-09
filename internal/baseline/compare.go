// Comparisons summarize two arms within each workflow, lane and outcome cell.

package baseline

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

// CompareOptions controls report-time pricing, late observations and statistics.
// Zero Margin, Resamples and Seed select .05, 2000 and 1 respectively.
// A zero Now selects the current time; a zero Prices selects the embedded table.
type CompareOptions struct {
	Margin            float64
	Resamples         int
	Seed              uint64
	Now               time.Time
	Late              LateSignalSources
	Prices            PriceTable
	IncludeWindowOpen bool
}

// CompareReport is a read-only snapshot of the two arms within the given window.
type CompareReport struct {
	Label             string        `json:"label"`
	PriceTableVersion string        `json:"price_table_version"`
	Margin            float64       `json:"margin"`
	Seed              uint64        `json:"seed"`
	Resamples         int           `json:"resamples"`
	Since             time.Time     `json:"since"`
	Until             time.Time     `json:"until"`
	Now               time.Time     `json:"now"`
	IncludeWindowOpen bool          `json:"include_window_open"`
	NA                int           `json:"n_a"`
	NB                int           `json:"n_b"`
	Cells             []CompareCell `json:"cells"`
}

// CompareCell holds both arms and their statistics for a single outcome stratum.
type CompareCell struct {
	Workflow     string              `json:"workflow"`
	Lane         string              `json:"lane"`
	Outcome      string              `json:"outcome"`
	Insufficient bool                `json:"insufficient"`
	A            CompareArm          `json:"a"`
	B            CompareArm          `json:"b"`
	Cost         []CostComparison    `json:"cost"`
	Quality      []QualityComparison `json:"quality"`
}

// CompareArm counts observations and missing cost and time data in one arm.
type CompareArm struct {
	N                    int      `json:"n"`
	CompleteCost         int      `json:"complete_cost"`
	CompleteCostCoverage *float64 `json:"complete_cost_coverage"`
	Unpriced             int      `json:"unpriced"`
	AgentActiveNull      int      `json:"agent_active_null"`
}

// Estimate holds a point estimate and its 95% interval.
type Estimate struct {
	Value float64 `json:"value"`
	Low   float64 `json:"low"`
	High  float64 `json:"high"`
}

// Distribution gives the median and p90 with bootstrap intervals. A missing
// sample (or an unavailable arm difference) has null estimates, not zeros.
type Distribution struct {
	Median *Estimate `json:"median"`
	P90    *Estimate `json:"p90"`
}

// CostComparison compares one token, dollar or timing measure across arms.
type CostComparison struct {
	Metric string       `json:"metric"`
	A      Distribution `json:"a"`
	B      Distribution `json:"b"`
	Diff   Distribution `json:"diff_b_minus_a"`
}

// EventRate reports the observed denominator, positive-event count and rate.
type EventRate struct {
	Eligible int      `json:"eligible"`
	Events   int      `json:"events"`
	Rate     *float64 `json:"rate"`
}

// QualityComparison compares one bad-event rate with a Newcombe interval.
type QualityComparison struct {
	Signal  string    `json:"signal"`
	A       EventRate `json:"a"`
	B       EventRate `json:"b"`
	Diff    *Estimate `json:"diff_b_minus_a"`
	Verdict Verdict   `json:"verdict"`
}

const insufficient Verdict = "insufficient"

type cellKey struct{ workflow, lane, outcome string }

type compareRun struct {
	RunRow
	a, b          bool
	reviewGap     bool
	reviewFinding bool
	cost          runCost
}

type runCost struct {
	hasRow, incomplete, unpriced bool
	tokens                       [5]float64
	dollars                      float64
}

func (c *runCost) addRow(provider, model string, counts TokenCounts, complete bool, prices PriceTable) {
	c.hasRow = true
	if !complete {
		c.incomplete = true
		return
	}
	for i, count := range []*int64{counts.Input, counts.Output, counts.CacheRead, counts.CacheWrite, counts.Reasoning} {
		if count == nil || *count < 0 {
			c.incomplete = true
			return
		}
		c.tokens[i] += float64(*count)
	}
	if usd, ok := prices.Cost(provider, model, counts); ok {
		c.dollars += usd
	} else {
		c.unpriced = true
	}
}

// Compare selects runs by ended_at in [since, until) (zero bounds are open).
// A run matching both selectors is included in both arms.
func Compare(store *Store, a, b Selector, since, until time.Time, opts CompareOptions) (CompareReport, error) {
	if !since.IsZero() && !until.IsZero() && !since.Before(until) {
		return CompareReport{}, fmt.Errorf("baseline: since must precede until")
	}
	opts, err := opts.withDefaults()
	if err != nil {
		return CompareReport{}, err
	}
	filter := RunFilter{Since: since, Until: until}
	runs, err := store.comparisonRuns(filter, a, b, opts.Prices)
	if err != nil {
		return CompareReport{}, err
	}
	return summarizeComparison(runs, since, until, opts)
}

func (opts CompareOptions) withDefaults() (CompareOptions, error) {
	if opts.Margin == 0 {
		opts.Margin = .05
	}
	if math.IsNaN(opts.Margin) || opts.Margin <= 0 || opts.Margin >= 1 {
		return CompareOptions{}, fmt.Errorf("baseline: margin must be between 0 and 1")
	}
	if opts.Resamples <= 0 {
		opts.Resamples = 2000
	}
	if opts.Seed == 0 {
		opts.Seed = 1
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Prices.Version == "" {
		var err error
		opts.Prices, err = LoadPrices()
		if err != nil {
			return CompareOptions{}, err
		}
	}
	return opts, nil
}

func (s *Store) comparisonRuns(filter RunFilter, a, b Selector, prices PriceTable) ([]*compareRun, error) {
	rows, err := s.Runs(filter)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	personas := make(map[string][]runrecord.PersonaRow)
	if len(a.persona)+len(b.persona) > 0 {
		err := s.walkCompareRows(filter, "fingerprint_personas", "d.persona, d.provider, d.model, d.effort, d.tier", func(rows *sql.Rows) error {
			var dir string
			var persona, provider, model, effort, tier sql.NullString
			if err := rows.Scan(&dir, &persona, &provider, &model, &effort, &tier); err != nil {
				return err
			}
			personas[dir] = append(personas[dir], runrecord.PersonaRow{
				Persona: persona.String, Provider: provider.String, Model: model.String, Effort: effort.String, Tier: tier.String,
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	selected := make(map[string]*compareRun)
	var runs []*compareRun
	for _, r := range rows {
		r.Fingerprint.Personas = personas[r.ArchiveDir]
		inA, inB := a.matches(r.Record), b.matches(r.Record)
		if inA || inB {
			run := &compareRun{RunRow: r, a: inA, b: inB}
			selected[r.ArchiveDir] = run
			runs = append(runs, run)
		}
	}
	if len(runs) == 0 {
		return nil, nil
	}
	if err := s.readCompareDetails(filter, selected, prices); err != nil {
		return nil, err
	}
	return runs, nil
}

// Child reads are bounded by the same window and keyed by archive entry, not
// run ID. Keeping each relation separate avoids multiplying token rows.
func (s *Store) walkCompareRows(filter RunFilter, table, columns string, visit func(*sql.Rows) error) (err error) {
	terms, args := timeWindow("r.ended_at", filter.Since, filter.Until)
	rows, err := s.db.Query("SELECT d.archive_dir, "+columns+" FROM "+table+" d JOIN runs r ON r.archive_dir = d.archive_dir"+
		where(terms)+" ORDER BY d.archive_dir, d.rowid", args...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) readCompareDetails(filter RunFilter, selected map[string]*compareRun, prices PriceTable) error {
	if err := s.walkCompareRows(filter, "tokens", "d.provider, d.model, d.input, d.output, d.cache_read, d.cache_write, d.reasoning, d.complete", func(rows *sql.Rows) error {
		var dir string
		var provider, model sql.NullString
		var counts TokenCounts
		var complete bool
		if err := rows.Scan(&dir, &provider, &model, &counts.Input, &counts.Output, &counts.CacheRead, &counts.CacheWrite, &counts.Reasoning, &complete); err != nil {
			return err
		}
		if r := selected[dir]; r != nil {
			r.cost.addRow(provider.String, model.String, counts, complete, prices)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.walkCompareRows(filter, "gaps", "d.path", func(rows *sql.Rows) error {
		var dir, path string
		if err := rows.Scan(&dir, &path); err != nil {
			return err
		}
		if r := selected[dir]; r != nil && (path == runrecord.GapQualityReviewFindings || strings.HasPrefix(path, "dataset.review_findings.")) {
			r.reviewGap = true
		}
		return nil
	}); err != nil {
		return err
	}
	return s.walkCompareRows(filter, "review_findings", "d.source, d.severity, d.count", func(rows *sql.Rows) error {
		var dir string
		var source, severity sql.NullString
		var count int64
		if err := rows.Scan(&dir, &source, &severity, &count); err != nil {
			return err
		}
		if r := selected[dir]; r != nil && count > 0 && source.String == r.Workflow {
			switch source.String + ":" + severity.String {
			case "build:must-fix", "build:should-fix", "research:critical", "research:material":
				r.reviewFinding = true
			}
		}
		return nil
	})
}

func summarizeComparison(runs []*compareRun, since, until time.Time, opts CompareOptions) (CompareReport, error) {
	report := CompareReport{
		Label: "observational (confounded)", PriceTableVersion: opts.Prices.Version,
		Margin: opts.Margin, Seed: opts.Seed, Resamples: opts.Resamples, Since: since.UTC(), Until: until.UTC(),
		Now: opts.Now.UTC(), IncludeWindowOpen: opts.IncludeWindowOpen, Cells: []CompareCell{},
	}
	if len(runs) == 0 {
		return report, nil
	}
	report.Label = "controlled"
	records := make([]runrecord.Record, 0, len(runs))
	for _, r := range runs {
		if !r.Controlled {
			report.Label = "observational (confounded)"
		}
		rec := r.Record
		// EvaluateLateSignals keys its result by Run; archive entries can
		// contain different observations even when the original IDs coincide.
		rec.Run = r.ArchiveDir
		records = append(records, rec)
	}
	late := EvaluateLateSignals(records, opts.Now, opts.Late)
	type arms struct{ a, b armSamples }
	groups := make(map[cellKey]*arms)
	var keys []cellKey
	for _, r := range runs {
		key := cellKey{r.Workflow, r.Lane, r.Outcome}
		group := groups[key]
		if group == nil {
			group = &arms{}
			groups[key] = group
			keys = append(keys, key)
		}
		if r.a {
			group.a.add(r, late[r.ArchiveDir], opts)
			report.NA++
		}
		if r.b {
			group.b.add(r, late[r.ArchiveDir], opts)
			report.NB++
		}
	}
	slices.SortFunc(keys, func(a, b cellKey) int {
		return cmp.Or(cmp.Compare(a.workflow, b.workflow), cmp.Compare(a.lane, b.lane), cmp.Compare(a.outcome, b.outcome))
	})
	for _, key := range keys {
		group := groups[key]
		cell, err := compareCell(key, &group.a, &group.b, opts)
		if err != nil {
			return CompareReport{}, err
		}
		report.Cells = append(report.Cells, cell)
	}
	return report, nil
}

const (
	metricTokens = iota
	metricInput
	metricOutput
	metricCacheRead
	metricCacheWrite
	metricReasoning
	metricUSD
	metricAgentActive
	metricCount
)

var costNames = [metricCount]string{
	"tokens", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens", "usd", "agent_active_seconds",
}

const (
	signalReview = iota
	signalCI
	signalForeign
	signalChanges
	signalDeploy
	signalEscaped
	signalCount
)

var signalNames = [signalCount]string{
	"review_findings", "ci_red_first_push", "foreign_commits", "changes_requested", "deploy_failed", "escaped_defect",
}

type armSamples struct {
	summary CompareArm
	cost    [metricCount][]float64
	quality [signalCount]EventRate
}

func (a *armSamples) add(r *compareRun, late LateSignal, opts CompareOptions) {
	a.summary.N++
	a.observeCost(r)
	a.observeQuality(r, late, opts)
}

func (a *armSamples) observeCost(r *compareRun) {
	if r.cost.hasRow && !r.cost.incomplete {
		a.summary.CompleteCost++
		var total float64
		for i, n := range r.cost.tokens {
			a.cost[metricInput+i] = append(a.cost[metricInput+i], n)
			total += n
		}
		a.cost[metricTokens] = append(a.cost[metricTokens], total)
		if r.cost.unpriced {
			a.summary.Unpriced++
		} else {
			a.cost[metricUSD] = append(a.cost[metricUSD], r.cost.dollars)
		}
	}
	if r.Time.AgentActive != nil {
		a.cost[metricAgentActive] = append(a.cost[metricAgentActive], *r.Time.AgentActive)
	} else {
		a.summary.AgentActiveNull++
	}
}

func (a *armSamples) observeQuality(r *compareRun, late LateSignal, opts CompareOptions) {
	q := r.Quality
	a.quality[signalReview].observe(!r.reviewGap && (r.Workflow == runrecord.WorkflowBuild || r.Workflow == runrecord.WorkflowResearch), r.reviewFinding)
	a.quality[signalCI].observe(q.CIRedFirstPush != nil, q.CIRedFirstPush != nil && *q.CIRedFirstPush)
	a.quality[signalForeign].observe(q.ForeignCommits != nil, q.ForeignCommits != nil && *q.ForeignCommits > 0)
	a.quality[signalChanges].observe(q.ChangesRequested != nil, q.ChangesRequested != nil && *q.ChangesRequested > 0)
	a.quality[signalDeploy].observe(r.Workflow == runrecord.WorkflowDeploy && q.DeployFailed != nil, q.DeployFailed != nil && *q.DeployFailed)
	a.quality[signalEscaped].observe(escapedDefectEligible(r, late, opts), late.Reverted || late.EscapedDefects > 0)
}

func escapedDefectEligible(r *compareRun, late LateSignal, opts CompareOptions) bool {
	// The opt-in lifts only the age gate, not the identity or source gates.
	openEligible := opts.IncludeWindowOpen && late.WindowOpen && len(late.Unavailable) == 0 &&
		r.PR.MergedAt != nil && !r.PR.MergedAt.After(opts.Now) && r.PR.MergeSHA != nil && *r.PR.MergeSHA != "" && r.GoalBead != ""
	return late.Eligible || openEligible
}

func (r *EventRate) observe(eligible, event bool) {
	if eligible {
		r.Eligible++
		if event {
			r.Events++
		}
	}
}

func ratio(n, d int) *float64 {
	if d == 0 {
		return nil
	}
	v := float64(n) / float64(d)
	return &v
}

func compareCell(key cellKey, a, b *armSamples, opts CompareOptions) (CompareCell, error) {
	a.summary.CompleteCostCoverage = ratio(a.summary.CompleteCost, a.summary.N)
	b.summary.CompleteCostCoverage = ratio(b.summary.CompleteCost, b.summary.N)
	cell := CompareCell{
		Workflow: key.workflow, Lane: key.lane, Outcome: key.outcome, A: a.summary, B: b.summary,
		Insufficient: a.summary.N < MinArm || b.summary.N < MinArm,
	}
	for i, name := range costNames {
		as, bs := a.cost[i], b.cost[i]
		cell.Cost = append(cell.Cost, CostComparison{name, distribution(as, opts), distribution(bs, opts), distributionDiff(as, bs, opts)})
	}
	for i, name := range signalNames {
		if i == signalDeploy && key.workflow != runrecord.WorkflowDeploy {
			continue
		}
		ar, br := a.quality[i], b.quality[i]
		ar.Rate, br.Rate = ratio(ar.Events, ar.Eligible), ratio(br.Events, br.Eligible)
		q := QualityComparison{Signal: name, A: ar, B: br, Verdict: insufficient}
		if ar.Eligible > 0 && br.Eligible > 0 {
			diff, lo, hi, err := NewcombeDiff(ar.Events, ar.Eligible, br.Events, br.Eligible)
			if err != nil {
				return CompareCell{}, err
			}
			q.Diff = &Estimate{diff, lo, hi}
			if !cell.Insufficient && ar.Eligible >= MinEligible && br.Eligible >= MinEligible {
				q.Verdict = NonInferior(lo, hi, opts.Margin)
			}
		}
		cell.Quality = append(cell.Quality, q)
	}
	return cell, nil
}

func distribution(xs []float64, opts CompareOptions) Distribution {
	if len(xs) == 0 {
		return Distribution{}
	}
	estimate := func(stat func([]float64) float64) *Estimate {
		lo, hi := BootstrapCI(xs, stat, opts.Resamples, opts.Seed)
		return &Estimate{stat(xs), lo, hi}
	}
	return Distribution{Median: estimate(Median), P90: estimate(P90)}
}

func distributionDiff(a, b []float64, opts CompareOptions) Distribution {
	if len(a) == 0 || len(b) == 0 {
		return Distribution{}
	}
	estimate := func(stat func([]float64) float64) *Estimate {
		lo, hi := BootstrapDiffCI(a, b, stat, opts.Resamples, opts.Seed)
		return &Estimate{stat(b) - stat(a), lo, hi}
	}
	return Distribution{Median: estimate(Median), P90: estimate(P90)}
}

// Text writes the same counts and statistics as JSON in a human-readable form.
func (r CompareReport) Text(w io.Writer) error {
	var out strings.Builder
	fmt.Fprintf(&out, "Baseline comparison: %s\n", r.Label)
	fmt.Fprintf(&out, "Window: [%s, %s); A N=%d, B N=%d\n", displayTime(r.Since), displayTime(r.Until), r.NA, r.NB)
	fmt.Fprintf(&out, "Price table version: %s; margin: %g pp; seed: %d; resamples: %d\n", r.PriceTableVersion, r.Margin*100, r.Seed, r.Resamples)
	fmt.Fprintf(&out, "Late signals as of %s; include-window-open: %t\n", displayTime(r.Now), r.IncludeWindowOpen)
	for _, cell := range r.Cells {
		fmt.Fprintf(&out, "\n%s lane=%q outcome=%s", cell.Workflow, cell.Lane, cell.Outcome)
		if cell.Insufficient {
			fmt.Fprint(&out, " (insufficient)")
		}
		fmt.Fprintln(&out)
		writeArm(&out, "A", cell.A)
		writeArm(&out, "B", cell.B)
		fmt.Fprintln(&out, "  Cost and time (point estimates with 95% bootstrap intervals):")
		for _, c := range cell.Cost {
			fmt.Fprintf(&out, "    %s: A %s; B %s; B-A %s\n", c.Metric, displayDistribution(c.A), displayDistribution(c.B), displayDistribution(c.Diff))
		}
		fmt.Fprintln(&out, "  Quality (rates and B-A proportions with 95% Newcombe intervals):")
		for _, q := range cell.Quality {
			fmt.Fprintf(&out, "    %s: A %s; B %s; B-A %s; %s\n", q.Signal, displayRate(q.A), displayRate(q.B), displayEstimate(q.Diff), q.Verdict)
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func writeArm(out *strings.Builder, label string, a CompareArm) {
	fmt.Fprintf(out, "  %s N=%d complete-cost coverage=%d/%d (%s) unpriced=%d agent-active null=%d\n",
		label, a.N, a.CompleteCost, a.N, displayPercent(a.CompleteCostCoverage), a.Unpriced, a.AgentActiveNull)
}

func displayTime(t time.Time) string {
	if t.IsZero() {
		return "unbounded"
	}
	return t.Format(time.RFC3339Nano)
}

func displayDistribution(d Distribution) string {
	return "median " + displayEstimate(d.Median) + ", p90 " + displayEstimate(d.P90)
}

func displayEstimate(e *Estimate) string {
	if e == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.6g [%.6g, %.6g]", e.Value, e.Low, e.High)
}

func displayPercent(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.4g%%", *p*100)
}

func displayRate(r EventRate) string {
	return fmt.Sprintf("%d events / %d eligible (%s)", r.Events, r.Eligible, displayPercent(r.Rate))
}
