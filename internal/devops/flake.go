package devops

import (
	"cmp"
	"slices"
	"strconv"
)

// TestRecord is one Layer 2 test outcome from a stored report.
type TestRecord struct {
	RunID   string
	Attempt int
	HeadSHA string
	// RunDurationMS is the enclosing run's duration; when set, a failing
	// execution that was later contradicted on the same commit wastes the
	// whole run (it had to be rerun), otherwise only the test's duration.
	RunDurationMS int64
	Test          TestCase
}

// FlakeOptions tune ScoreFlakes.
type FlakeOptions struct {
	// MaxOffenders truncates FlakeReport.Offenders; 0 keeps all.
	MaxOffenders int
}

// WorkflowWaste is Layer 1 rerun waste for one workflow.
type WorkflowWaste struct {
	Workflow      string
	Runs          int
	Reruns        int
	Flips         int
	RerunRate     float64
	WastedMinutes float64
}

// SuiteFlake is Layer 2 flakiness for one suite.
type SuiteFlake struct {
	Suite           string
	Executions      int
	FlakyExecutions int
	FlakeRate       float64
	WastedMinutes   float64
}

// FlakyTest is one ranked Layer 2 offender.
type FlakyTest struct {
	Suite           string
	Package         string
	Name            string
	Executions      int
	FlakyExecutions int
	FlakeRate       float64
	WastedMinutes   float64
}

// FlakeReport is the cross-run flake and minute-waste score.
type FlakeReport struct {
	// Layer 1: Runs counts distinct run IDs, Reruns those with an attempt
	// > 1, Flips the (workflow, head_sha) groups holding both a failed and a
	// successful execution, whose failed executions are RerunWastedMinutes.
	Runs               int
	Reruns             int
	RerunRate          float64
	Flips              int
	RerunWastedMinutes float64
	Workflows          []WorkflowWaste

	// Layer 2: non-skipped test executions and the flaky ones among them.
	TestExecutions    int
	FlakyExecutions   int
	FlakeRate         float64
	TestWastedMinutes float64
	Suites            []SuiteFlake
	// Offenders are ranked by WastedMinutes, then FlakeRate, descending.
	Offenders []FlakyTest
}

// TotalWastedMinutes is the larger of the two layers' estimates: both
// observe the same reruns, so summing them would double count.
func (r FlakeReport) TotalWastedMinutes() float64 {
	return max(r.RerunWastedMinutes, r.TestWastedMinutes)
}

func failedConclusion(c string) bool { return c == ConclusionFailure || c == ConclusionTimedOut }

func msToMinutes(ms int64) float64 { return float64(max(0, ms)) / 60000 }

// ScoreFlakes scores already-windowed history. Layer 1 flags run attempts > 1
// and same-(workflow, head_sha) failure+success flips; Layer 2 flags, per
// (suite, package, name), same-commit pass+fail, status flaky and
// retry_count > 0. A flaky/retried record wastes DurationMS*r/(r+1) (r =
// max(1, RetryCount)); a contradicted failure wastes RunDurationMS (or its
// own duration). Duplicate (run, attempt) runs count once. Output order is
// fully deterministic.
func ScoreFlakes(runs []RunRecord, tests []TestRecord, opts FlakeOptions) FlakeReport {
	var rep FlakeReport
	scoreRuns(&rep, runs)
	scoreTests(&rep, tests, opts)
	return rep
}

func scoreRuns(rep *FlakeReport, runs []RunRecord) {
	type group struct {
		failed    []RunRecord
		succeeded bool
	}
	type wfAcc struct {
		runs, reruns map[string]bool
		WorkflowWaste
	}
	seen := map[string]bool{}
	runIDs := map[string]bool{}
	rerunIDs := map[string]bool{}
	groups := map[string]*group{}
	var groupOrder []string
	wfs := map[string]*wfAcc{}

	for i, r := range runs {
		id := r.RunID
		if id == "" {
			id = "#" + strconv.Itoa(i)
		}
		exec := id + "\x00" + strconv.Itoa(r.Attempt)
		if seen[exec] {
			continue
		}
		seen[exec] = true
		runIDs[id] = true
		wf := wfs[r.Workflow]
		if wf == nil {
			wf = &wfAcc{runs: map[string]bool{}, reruns: map[string]bool{}, WorkflowWaste: WorkflowWaste{Workflow: r.Workflow}}
			wfs[r.Workflow] = wf
		}
		wf.runs[id] = true
		if r.Attempt > 1 {
			rerunIDs[id] = true
			wf.reruns[id] = true
		}
		gk := r.Workflow + "\x00sha\x00" + r.HeadSHA
		if r.HeadSHA == "" {
			gk = r.Workflow + "\x00run\x00" + id
		}
		g := groups[gk]
		if g == nil {
			g = &group{}
			groups[gk] = g
			groupOrder = append(groupOrder, gk)
		}
		switch {
		case r.Conclusion == ConclusionSuccess:
			g.succeeded = true
		case failedConclusion(r.Conclusion):
			g.failed = append(g.failed, r)
		}
	}
	for _, gk := range groupOrder {
		g := groups[gk]
		if !g.succeeded || len(g.failed) == 0 {
			continue
		}
		rep.Flips++
		wf := wfs[g.failed[0].Workflow]
		wf.Flips++
		for _, r := range g.failed {
			m := msToMinutes(r.DurationMS)
			rep.RerunWastedMinutes += m
			wf.WastedMinutes += m
		}
	}
	rep.Runs, rep.Reruns = len(runIDs), len(rerunIDs)
	rep.RerunRate = ratio(rep.Reruns, rep.Runs)
	for _, wf := range wfs {
		wf.Runs, wf.Reruns = len(wf.runs), len(wf.reruns)
		wf.RerunRate = ratio(wf.Reruns, wf.Runs)
		rep.Workflows = append(rep.Workflows, wf.WorkflowWaste)
	}
	slices.SortFunc(rep.Workflows, func(a, b WorkflowWaste) int {
		return cmp.Or(cmp.Compare(b.WastedMinutes, a.WastedMinutes), cmp.Compare(a.Workflow, b.Workflow))
	})
}

func scoreTests(rep *FlakeReport, tests []TestRecord, opts FlakeOptions) {
	type shaAcc struct{ pass, fail bool }
	key := func(t TestCase) string { return t.Suite + "\x00" + t.Package + "\x00" + t.Name }
	shaState := map[string]*shaAcc{}
	for _, tr := range tests {
		if tr.HeadSHA == "" {
			continue
		}
		k := key(tr.Test) + "\x00" + tr.HeadSHA
		s := shaState[k]
		if s == nil {
			s = &shaAcc{}
			shaState[k] = s
		}
		switch tr.Test.Status {
		case StatusPass:
			s.pass = true
		case StatusFail:
			s.fail = true
		}
	}

	offenders := map[string]*FlakyTest{}
	suites := map[string]*SuiteFlake{}
	for _, tr := range tests {
		t := tr.Test
		if t.Status == StatusSkip {
			continue
		}
		k := key(t)
		ft := offenders[k]
		if ft == nil {
			ft = &FlakyTest{Suite: t.Suite, Package: t.Package, Name: t.Name}
			offenders[k] = ft
		}
		sf := suites[t.Suite]
		if sf == nil {
			sf = &SuiteFlake{Suite: t.Suite}
			suites[t.Suite] = sf
		}
		ft.Executions++
		sf.Executions++
		rep.TestExecutions++

		var waste float64
		flaky := true
		s := shaState[k+"\x00"+tr.HeadSHA]
		switch {
		case t.Status == StatusFail && tr.HeadSHA != "" && s.pass:
			waste = msToMinutes(cmp.Or(tr.RunDurationMS, t.DurationMS))
		case t.Status == StatusFlaky || t.RetryCount > 0:
			r := float64(max(1, t.RetryCount))
			waste = msToMinutes(t.DurationMS) * r / (r + 1)
		default:
			flaky = false
		}
		if !flaky {
			continue
		}
		ft.FlakyExecutions++
		ft.WastedMinutes += waste
		sf.FlakyExecutions++
		sf.WastedMinutes += waste
		rep.FlakyExecutions++
		rep.TestWastedMinutes += waste
	}
	rep.FlakeRate = ratio(rep.FlakyExecutions, rep.TestExecutions)
	for _, ft := range offenders {
		if ft.FlakyExecutions == 0 {
			continue
		}
		ft.FlakeRate = ratio(ft.FlakyExecutions, ft.Executions)
		rep.Offenders = append(rep.Offenders, *ft)
	}
	slices.SortFunc(rep.Offenders, func(a, b FlakyTest) int {
		return cmp.Or(
			cmp.Compare(b.WastedMinutes, a.WastedMinutes),
			cmp.Compare(b.FlakeRate, a.FlakeRate),
			cmp.Compare(a.Suite, b.Suite),
			cmp.Compare(a.Package, b.Package),
			cmp.Compare(a.Name, b.Name),
		)
	})
	if opts.MaxOffenders > 0 && len(rep.Offenders) > opts.MaxOffenders {
		rep.Offenders = rep.Offenders[:opts.MaxOffenders]
	}
	for _, sf := range suites {
		sf.FlakeRate = ratio(sf.FlakyExecutions, sf.Executions)
		rep.Suites = append(rep.Suites, *sf)
	}
	slices.SortFunc(rep.Suites, func(a, b SuiteFlake) int { return cmp.Compare(a.Suite, b.Suite) })
}

func ratio(n, d int) float64 {
	if d == 0 {
		return 0
	}
	return float64(n) / float64(d)
}
