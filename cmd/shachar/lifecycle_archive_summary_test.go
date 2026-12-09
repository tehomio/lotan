package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/baseline"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

const archiveSummaryRun = "tevel-archive-build"

func seedArchiveSummaryBuild(t *testing.T) (options, string) {
	t.Helper()
	opts, state := lifecycleOptions(t)
	lifecycleRecord(t, state, archiveSummaryRun, events.RunClaimed, map[string]any{"workflow": events.WorkflowBuild})
	for _, step := range []struct{ name, tokens string }{
		{"implement", ""}, {"merge", " lane=single packages=1"}, {"end", " outcome=completed"},
	} {
		lifecycleRecord(t, state, archiveSummaryRun, events.WorkerPhase, map[string]any{
			"phase":  "build." + step.name,
			"detail": "step=tevel-wisp-" + step.name + " mol=tevel-wisp-root parent= bead=" + archiveSummaryRun + step.tokens,
		})
	}
	return opts, state
}

func archiveSummaryCLI(t *testing.T, opts options, want int, cmd string, args ...string) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	if got := commandHandlers(opts, &out, &stderr)[cmd](args); got != want || (want == exitOK && stderr.Len() != 0) {
		t.Fatalf("shachar %s %v: exit=%d want=%d stdout=%q stderr=%q", cmd, args, got, want, &out, &stderr)
	}
	return out.String(), stderr.String()
}

func archiveJournalSummary(t *testing.T, dir string) events.Event {
	t.Helper()
	records, err := journal.Read(filepath.Join(dir, journal.JournalFilename))
	if err != nil {
		t.Fatal(err)
	}
	var summary events.Event
	var archived bool
	for _, e := range records {
		switch e.Event {
		case events.RunArchived:
			archived = true
		case events.RunSummary:
			if archived || summary.Seq != 0 {
				t.Fatal("expected one run.summary before the first run.archived")
			}
			summary = e
		}
	}
	if !archived || summary.Seq == 0 {
		t.Fatalf("expected run.summary followed by run.archived, got summary=%v archived=%v", summary, archived)
	}
	return summary
}

func TestExplicitArchiveSummaryReachesBaselineReportAfterRetry(t *testing.T) {
	opts, state := seedArchiveSummaryBuild(t)
	now := time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
	oldClock := lifecycleClock
	lifecycleClock = func() time.Time { return now }
	t.Cleanup(func() { lifecycleClock = oldClock })

	// A dangling archive-root symlink lets planning and journaling finish but
	// makes the directory move fail. The retry must reuse the durable summary.
	root := filepath.Join(state, "archive")
	if err := os.Symlink(filepath.Join(state, "missing"), root); err != nil {
		t.Fatal(err)
	}
	if _, stderr := archiveSummaryCLI(t, opts, exitUsage, "archive", "--run", archiveSummaryRun); !strings.Contains(stderr, "archive move") {
		t.Fatalf("expected failure at the archive move, got %q", stderr)
	}
	first := archiveJournalSummary(t, filepath.Join(state, "runs", archiveSummaryRun))
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	archiveSummaryCLI(t, opts, exitOK, "archive", "--run", archiveSummaryRun)
	got := archiveJournalSummary(t, archivedRunDir(t, state, archiveSummaryRun))
	if !reflect.DeepEqual(got, first) || got.Data["lane"] != "single" || got.Data["outcome"] != "archived" {
		t.Fatalf("archived summary=%+v; want the original single-lane summary without a bead close (%+v)", got, first)
	}

	archiveSummaryCLI(t, opts, exitOK, "baseline", "build")
	out, _ := archiveSummaryCLI(t, opts, exitOK, "baseline", "report", "--json",
		"--since", now.Add(-time.Hour).Format(time.RFC3339), "--until", now.Add(time.Hour).Format(time.RFC3339))
	var report baseline.ArchiveReportResult
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	groups := report.Summaries.Groups
	if report.Summaries.Count != 1 || len(groups) != 1 || groups[0].Lane != "single" || groups[0].Count != 1 {
		t.Fatalf("report summaries=%+v, want exactly one single-lane summary", report.Summaries)
	}
}

func TestExplicitArchiveStopsWhenBuildSummaryCannotBeProduced(t *testing.T) {
	opts, state := seedArchiveSummaryBuild(t)
	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = state
	// A symlink loop gives the adherence journal a reproducible read error,
	// unlike permission bits when tests run as root.
	path := filepath.Join(cfg.RunDir(config.SchedulerRunID), journal.JournalFilename)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	if _, stderr := archiveSummaryCLI(t, opts, exitUsage, "archive", "--run", archiveSummaryRun); !strings.Contains(stderr, "journal run summary:") {
		t.Fatalf("expected a journal summary error, got %q", stderr)
	}
	if _, err := os.Stat(cfg.RunDir(archiveSummaryRun)); err != nil {
		t.Fatalf("run should still be available for retry: %v", err)
	}
}

func TestArchiveCommandsDoNotSummarizeExcludedRuns(t *testing.T) {
	for _, tc := range []struct {
		name, cmd, event string
		data             map[string]any
	}{
		{"release", "release", "", nil},
		{"off-workflow hold", "archive", events.RunBlocked, map[string]any{events.RunBlockedOffWorkflowKey: true}},
		{"research", "archive", events.RunClaimed, map[string]any{events.RunClaimedWorkflowKey: events.WorkflowResearch}},
		{"deploy", "archive", events.WorkerPhase, map[string]any{"phase": "deploy.apply", "detail": "mol=tevel-wisp-deploy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, state := lifecycleOptions(t)
			lifecycleRecord(t, state, archiveSummaryRun, events.RunClaimed, nil)
			if tc.event != "" {
				lifecycleRecord(t, state, archiveSummaryRun, tc.event, tc.data)
			}
			args := []string{"--run", archiveSummaryRun}
			if tc.cmd == "release" {
				args = append(args, "--keep-bead")
			}
			archiveSummaryCLI(t, opts, exitOK, tc.cmd, args...)
			dir := archivedRunDir(t, state, archiveSummaryRun)
			records, err := journal.Read(filepath.Join(dir, journal.JournalFilename))
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range records {
				if rec.Event == events.RunSummary {
					t.Fatalf("%s wrote an unexpected run.summary: %+v", tc.name, rec)
				}
			}
		})
	}
}
