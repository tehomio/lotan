// Tests cover report-time late signals and source decoding.

package baseline

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

type lateReverts struct {
	values map[string]time.Time
	err    error
}

func (s lateReverts) RevertsOf(_ []string, _ time.Time) (map[string]time.Time, error) {
	return s.values, s.err
}

type lateLinks struct {
	values   map[string][]Fix
	err      error
	failGoal string
}

func (s lateLinks) CausedBy(goals []string) (map[string][]Fix, error) {
	for _, g := range goals {
		if g == s.failGoal && g != "" {
			return nil, errors.New("unavailable goal")
		}
	}
	return s.values, s.err
}

func lateSignalFixture() ([]runrecord.Record, time.Time, string, LateSignalSources) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	record := func(id, goal string, at time.Time) runrecord.Record {
		return runrecord.Record{Run: id, GoalBead: goal, PR: runrecord.PR{MergeSHA: &sha, MergedAt: &at}}
	}
	runs := []runrecord.Record{record("closed", "goal", start), record("open", "goal", start.Add(24*time.Hour)), record("bare", "", start), {Run: "unmerged"}, {Run: "no-sha", GoalBead: "goal", PR: runrecord.PR{MergedAt: &start}}, record("other", "other", start)}
	now := start.Add(30 * 24 * time.Hour)
	sources := LateSignalSources{Reverts: lateReverts{values: map[string]time.Time{sha: start.Add(30 * 24 * time.Hour)}}, Links: lateLinks{values: map[string][]Fix{"goal": {{ID: "a", CreatedAt: start}, {ID: "b", CreatedAt: now}, {ID: "early", CreatedAt: start.Add(-time.Nanosecond)}, {ID: "late", CreatedAt: now.Add(time.Nanosecond)}}}}}
	return runs, now, sha, sources
}

func TestLateSignalsWindowsAndEligibility(t *testing.T) {
	runs, now, _, sources := lateSignalFixture()
	got := EvaluateLateSignals(runs, now, sources)
	if v := got["closed"]; !v.Eligible || v.WindowOpen || !v.Reverted || v.EscapedDefects != 2 {
		t.Fatalf("closed: %+v", v)
	}
	if v := got["open"]; !v.WindowOpen || v.Eligible || v.EscapedDefects != 1 {
		t.Fatalf("open: %+v", v)
	}
	if got["bare"].Eligible || got["unmerged"].Eligible || got["no-sha"].Eligible {
		t.Fatalf("unexpected eligibility: %+v", got)
	}
}

func TestLateSignalsUnavailableSources(t *testing.T) {
	runs, now, _, sources := lateSignalFixture()
	sources.Reverts = lateReverts{err: errors.New("offline")}
	if v := EvaluateLateSignals(runs, now, sources)["closed"]; v.Eligible || len(v.Unavailable) == 0 {
		t.Fatalf("revert error: %+v", v)
	}
	sources.Reverts = lateReverts{}
	sources.Links = lateLinks{err: errors.New("offline")}
	if v := EvaluateLateSignals(runs, now, sources)["closed"]; v.Eligible || len(v.Unavailable) == 0 {
		t.Fatalf("link error: %+v", v)
	}
}

func TestLateSignalsPerGoalFailure(t *testing.T) {
	runs, now, _, sources := lateSignalFixture()
	sources.Reverts = lateReverts{}
	sources.Links = lateLinks{failGoal: "other"}
	got := EvaluateLateSignals(runs, now, sources)
	if !got["closed"].Eligible || got["other"].Eligible || len(got["other"].Unavailable) == 0 {
		t.Fatalf("per-goal failure: %+v", got)
	}
}

func TestLateSignalsRevertOutsideWindow(t *testing.T) {
	runs, now, sha, sources := lateSignalFixture()
	sources.Reverts = lateReverts{values: map[string]time.Time{sha: now.Add(time.Nanosecond)}}
	if v := EvaluateLateSignals(runs, now.Add(time.Hour), sources)["closed"]; v.Reverted {
		t.Fatalf("late revert: %+v", v)
	}
}

func TestLateSignalsOutputBound(t *testing.T) {
	var b limitedBuffer
	_, err := io.Copy(&b, strings.NewReader(strings.Repeat("x", lateOutputLimit+1)))
	if err == nil || b.buffer.Len() > lateOutputLimit {
		t.Fatalf("unbounded output: bytes=%d err=%v", b.buffer.Len(), err)
	}
}

func TestLateSignalsDecode(t *testing.T) {
	sample := []byte(`[{"id":"tevel-fix","created_at":"2026-01-02T00:00:00Z","dependency_type":"caused-by","title":"ignored"}]`)
	fixes, err := decodeCausedBy(sample)
	if err != nil || len(fixes) != 1 || fixes[0].ID != "tevel-fix" {
		t.Fatalf("fixes=%+v err=%v", fixes, err)
	}
	for _, sample := range []string{`null`, `[{"id":"x","created_at":"bad","dependency_type":"caused-by"}]`, `[{"id":"x","created_at":"2026-01-02T00:00:00Z","dependency_type":"blocks"}]`, `[] true`} {
		if _, err := decodeCausedBy([]byte(sample)); err == nil {
			t.Fatalf("accepted %s", sample)
		}
	}
}
