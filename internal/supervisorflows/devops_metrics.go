package supervisorflows

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/telemetry"
)

// DevOpsRunEvent is the CI run observation of one newly stored run attempt:
// one run (a rerun when Attempt > 1), its execution time and its runner queue
// wait. Record it once per run, when the run is first stored.
func DevOpsRunEvent(repo string, run hubstore.DevOpsRun) telemetry.DevOpsEvent {
	ev := telemetry.DevOpsEvent{
		Repo: repo, Workflow: run.Workflow, Outcome: run.Conclusion, CIRuns: 1,
		CIRunDurationSec:   float64(devops.RunMS(run.DurationMS, run.QueueMS)) / 1000,
		CIQueueDurationSec: float64(max(0, run.QueueMS)) / 1000,
	}
	if run.Attempt > 1 {
		ev.CIReruns = 1
	}
	return ev
}

// DevOpsSuiteEvents is the test suite duration observation of every suite
// execution (suite, run, attempt) in tests: the summed duration of its
// non-skipped tests, as the suite latency series scores it, with outcome
// "failure" when a test failed and "success" otherwise. Record them once,
// when the tests are first stored.
func DevOpsSuiteEvents(repo string, tests []hubstore.DevOpsTest) []telemetry.DevOpsEvent {
	type execKey struct {
		suite, run string
		attempt    int
	}
	type exec struct {
		ms     int64
		failed bool
	}
	execs := map[execKey]*exec{}
	for _, tc := range tests {
		if tc.Status == devops.StatusSkip {
			continue
		}
		k := execKey{tc.Suite, tc.RunID, tc.Attempt}
		e := execs[k]
		if e == nil {
			e = &exec{}
			execs[k] = e
		}
		e.ms += max(0, tc.DurationMS)
		e.failed = e.failed || tc.Status == devops.StatusFail
	}
	keys := make([]execKey, 0, len(execs))
	for k := range execs {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b execKey) int {
		if c := strings.Compare(a.suite, b.suite); c != 0 {
			return c
		}
		if c := strings.Compare(a.run, b.run); c != 0 {
			return c
		}
		return a.attempt - b.attempt
	})
	out := make([]telemetry.DevOpsEvent, 0, len(keys))
	for _, k := range keys {
		e := execs[k]
		if e.ms <= 0 {
			continue
		}
		outcome := devops.ConclusionSuccess
		if e.failed {
			outcome = devops.ConclusionFailure
		}
		out = append(out, telemetry.DevOpsEvent{Repo: repo, Suite: k.suite, Outcome: outcome, TestSuiteDurSec: float64(e.ms) / 1000})
	}
	return out
}

// devopsSLOScope maps an SLO's subject onto the bounded labels of its
// slo.* gauges: a workflow for the CI indicators, a suite for test_suite,
// and the "suite:"/"workflow:" prefix of a flake-rate subject. A
// repository- or factory-wide SLO carries neither.
func devopsSLOScope(snap *telemetry.DevOpsSnapshot, indicator, subject string) {
	switch indicator {
	case devops.IndicatorCIWall, devops.IndicatorCIQueue, devops.IndicatorCacheHit:
		snap.Workflow = subject
	case devops.IndicatorTestSuite:
		snap.Suite = subject
	default:
		if s, ok := strings.CutPrefix(subject, "suite:"); ok {
			snap.Suite = s
		} else if w, ok := strings.CutPrefix(subject, "workflow:"); ok {
			snap.Workflow = w
		}
	}
}

// devopsTargetSeconds is a latency SLO's bound in seconds: its p90, else
// its p50, else its per-event limit; 0 when it has none.
func devopsTargetSeconds(t devops.SLOTarget) float64 {
	for _, ms := range []float64{t.P90Max, t.P50Max, t.EventMax} {
		if ms > 0 {
			return ms / 1000
		}
	}
	return 0
}

func devopsSLOKey(indicator, subject string) string { return indicator + "\x00" + subject }
