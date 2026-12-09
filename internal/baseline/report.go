// Archive reports select journal summaries by event timestamp and folded records
// independently by ended_at. Summary end shares use each summary's wall clock;
// records omit end share because fold's end marker only closes the preceding
// step and Store.Runs contains no end-duration observation.

package baseline

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// ArchiveReportResult contains independent journal and folded-record populations.
type ArchiveReportResult struct {
	Since     time.Time     `json:"since"`
	Until     time.Time     `json:"until"`
	Summaries SummaryReport `json:"summaries"`
	Records   RecordReport  `json:"records"`
}

// WallGroup describes wall time for a lane or workflow/lane.
type WallGroup struct {
	Workflow string   `json:"workflow,omitempty"`
	Lane     string   `json:"lane"`
	Count    int      `json:"count"`
	P50      *float64 `json:"p50"`
	P90      *float64 `json:"p90"`
}

// ShareStats describes the summary end-share distribution.
type ShareStats struct {
	Count    int      `json:"count"`
	Excluded int      `json:"excluded"`
	P50      *float64 `json:"p50"`
	P75      *float64 `json:"p75"`
	P90      *float64 `json:"p90"`
	Mean     *float64 `json:"mean"`
}

// SummaryReport contains statistics on archived journal events.
type SummaryReport struct {
	Count        int         `json:"count"`
	UnknownLanes int         `json:"unknown_lanes"`
	Bare         int         `json:"bare"`
	Qualified    int         `json:"qualified"`
	Groups       []WallGroup `json:"groups"`
	EndShare     ShareStats  `json:"end_share"`
}

// BarMeasure is a thresholded statistic; nil values indicate unavailable.
type BarMeasure struct {
	Value *float64 `json:"value"`
	Pass  *bool    `json:"pass"`
}

// UnattributedBar contains the weighted and per-run thresholds.
type UnattributedBar struct {
	Excluded int        `json:"excluded"`
	Total    BarMeasure `json:"total"`
	P90      BarMeasure `json:"p90"`
}

// GapCount counts distinct records containing a gap path.
type GapCount struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

// RecordReport contains statistics on folded run headers.
type RecordReport struct {
	Count        int             `json:"count"`
	Derived      int             `json:"derived"`
	Emitted      int             `json:"emitted"`
	UnknownLanes int             `json:"unknown_lanes"`
	Groups       []WallGroup     `json:"groups"`
	TopGaps      []GapCount      `json:"top_gaps"`
	Unattributed UnattributedBar `json:"unattributed"`
}

type groupKey struct{ workflow, lane string }

func groups(m map[groupKey][]float64) []WallGroup {
	keys := make([]groupKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].workflow != keys[j].workflow {
			return keys[i].workflow < keys[j].workflow
		}
		return keys[i].lane < keys[j].lane
	})
	out := make([]WallGroup, 0, len(keys))
	for _, k := range keys {
		xs := m[k]
		out = append(out, WallGroup{Workflow: k.workflow, Lane: k.lane, Count: len(xs), P50: quantilePtr(xs, .5), P90: quantilePtr(xs, .9)})
	}
	return out
}
func quantilePtr(xs []float64, q float64) *float64 {
	if len(xs) == 0 {
		return nil
	}
	x := Quantile(xs, q)
	return &x
}
func measure(v *float64, threshold float64) BarMeasure {
	if v == nil {
		return BarMeasure{}
	}
	pass := *v <= threshold
	return BarMeasure{Value: v, Pass: &pass}
}

// ArchiveReport reads the two populations and their independent windowed statistics.
func ArchiveReport(store *Store, since, until time.Time) (ArchiveReportResult, error) {
	summaries, err := store.RunSummaries(since, until)
	if err != nil {
		return ArchiveReportResult{}, fmt.Errorf("baseline: read run summaries: %w", err)
	}
	runs, err := store.Runs(RunFilter{Since: since, Until: until})
	if err != nil {
		return ArchiveReportResult{}, fmt.Errorf("baseline: read runs: %w", err)
	}
	gaps, err := reportGaps(store, since, until)
	if err != nil {
		return ArchiveReportResult{}, err
	}
	return ArchiveReportResult{Since: since, Until: until, Summaries: summarizeRuns(summaries), Records: summarizeRecords(runs, gaps)}, nil
}

func summarizeRuns(summaries []RunSummaryRow) SummaryReport {
	s := SummaryReport{}
	sg := map[groupKey][]float64{}
	var shares []float64
	for _, row := range summaries {
		s.Count++
		if row.Lane == "unknown" {
			s.UnknownLanes++
		}
		switch row.KeyShape {
		case "bare":
			s.Bare++
		case "qualified":
			s.Qualified++
		}
		k := groupKey{lane: row.Lane}
		sg[k] = append(sg[k], row.WallClockSeconds)
		if row.StepDurationsAbsent || row.WallClockSeconds <= 0 {
			s.EndShare.Excluded++
			continue
		}
		shares = append(shares, summaryEndSeconds(row)/row.WallClockSeconds)
	}
	s.Groups = groups(sg)
	s.EndShare.Count = len(shares)
	s.EndShare.P50 = quantilePtr(shares, .5)
	s.EndShare.P75 = quantilePtr(shares, .75)
	s.EndShare.P90 = quantilePtr(shares, .9)
	if len(shares) > 0 {
		var sum float64
		for _, v := range shares {
			sum += v
		}
		mean := sum / float64(len(shares))
		s.EndShare.Mean = &mean
	}
	return s
}

func summaryEndSeconds(row RunSummaryRow) float64 {
	var end float64
	for _, step := range row.Steps {
		if (row.KeyShape == "bare" && step.Key == "end") || (row.KeyShape == "qualified" && strings.HasSuffix(step.Key, ".end") && strings.Count(step.Key, ".") == 1 && len(step.Key) > len(".end")) {
			end += step.Seconds
		}
	}
	return end
}

func summarizeRecords(runs []RunRow, gaps []GapCount) RecordReport {
	rec := RecordReport{TopGaps: gaps}
	rg := map[groupKey][]float64{}
	var ratios []float64
	var totalWall, totalUnattributed float64
	for _, row := range runs {
		rec.Count++
		if row.Derived {
			rec.Derived++
		} else {
			rec.Emitted++
		}
		if row.Lane == "unknown" {
			rec.UnknownLanes++
		}
		k := groupKey{row.Workflow, row.Lane}
		rg[k] = append(rg[k], row.WallSeconds)
		t := row.Time
		if t.HumanWait == nil || t.CIMergeWait == nil || t.SchedulerOverhead == nil || t.AgentActive == nil || t.Unattributed == nil {
			rec.Unattributed.Excluded++
			continue
		}
		totalWall += row.WallSeconds
		totalUnattributed += *t.Unattributed
		if row.WallSeconds > 0 {
			ratios = append(ratios, *t.Unattributed/row.WallSeconds)
		}
	}
	rec.Groups = groups(rg)
	if totalWall > 0 {
		v := totalUnattributed / totalWall
		rec.Unattributed.Total = measure(&v, .02)
	}
	rec.Unattributed.P90 = measure(quantilePtr(ratios, .9), .05)
	return rec
}
func reportGaps(store *Store, since, until time.Time) (_ []GapCount, err error) {
	terms, args := timeWindow("r.ended_at", since, until)
	rows, err := store.db.Query(`SELECT g.path, COUNT(DISTINCT r.archive_dir) FROM gaps g JOIN runs r ON g.archive_dir = r.archive_dir`+where(terms)+` GROUP BY g.path ORDER BY COUNT(DISTINCT r.archive_dir) DESC, g.path LIMIT 10`, args...)
	if err != nil {
		return nil, fmt.Errorf("baseline: query report gaps: %w", err)
	}
	defer func() {
		if e := rows.Close(); e != nil {
			err = errors.Join(err, fmt.Errorf("baseline: close report gaps: %w", e))
		}
	}()
	out := []GapCount{}
	for rows.Next() {
		var g GapCount
		if e := rows.Scan(&g.Path, &g.Count); e != nil {
			return nil, fmt.Errorf("baseline: scan report gaps: %w", e)
		}
		out = append(out, g)
	}
	if e := rows.Err(); e != nil {
		return nil, fmt.Errorf("baseline: iterate report gaps: %w", e)
	}
	return out, nil
}
func show(v *float64) string {
	if v == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.4f", *v)
}
func showMeasure(m BarMeasure) string {
	if m.Value == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%.4f (pass=%t)", *m.Value, *m.Pass)
}

// Text writes the same independent populations in human-readable form.
func (r ArchiveReportResult) Text(w io.Writer) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "Window: [%s, %s)\nSummaries: count=%d unknown_lanes=%d bare=%d qualified=%d\n", displayTime(r.Since), displayTime(r.Until), r.Summaries.Count, r.Summaries.UnknownLanes, r.Summaries.Bare, r.Summaries.Qualified)
	for _, g := range r.Summaries.Groups {
		fmt.Fprintf(&b, "  lane=%q count=%d wall p50=%s p90=%s\n", g.Lane, g.Count, show(g.P50), show(g.P90))
	}
	s := r.Summaries.EndShare
	fmt.Fprintf(&b, "  end share: n=%d excluded=%d p50=%s p75=%s p90=%s mean=%s\n", s.Count, s.Excluded, show(s.P50), show(s.P75), show(s.P90), show(s.Mean))
	rec := r.Records
	fmt.Fprintf(&b, "Records: count=%d derived=%d emitted=%d unknown_lanes=%d\n", rec.Count, rec.Derived, rec.Emitted, rec.UnknownLanes)
	for _, g := range rec.Groups {
		fmt.Fprintf(&b, "  workflow=%q lane=%q count=%d wall p50=%s p90=%s\n", g.Workflow, g.Lane, g.Count, show(g.P50), show(g.P90))
	}
	for _, g := range rec.TopGaps {
		fmt.Fprintf(&b, "  gap %s: %d\n", g.Path, g.Count)
	}
	fmt.Fprintf(&b, "  unattributed: excluded=%d total=%s p90=%s\n", rec.Unattributed.Excluded, showMeasure(rec.Unattributed.Total), showMeasure(rec.Unattributed.P90))
	_, err := w.Write(b.Bytes())
	return err
}
