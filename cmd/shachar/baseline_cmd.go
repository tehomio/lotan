package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"time"

	"github.com/tehomio/lotan/internal/baseline"
)

const baselineSubcommand = "baseline"

func baselineUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: shachar baseline [build|fold|report|compare] [options]")
}
func baselineBuildUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: shachar baseline build [--no-write] [--json]")
}
func baselineFoldUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: shachar baseline fold --manual-journal FILE")
}
func baselineReportUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: shachar baseline report --since TIME --until TIME [--json]")
}

func runBaselineSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case "build":
			return runBaselineBuild(argv[1:], opts, stdout, stderr)
		case "fold":
			return runBaselineFold(argv[1:], opts, stdout, stderr)
		case "report":
			return runBaselineReport(argv[1:], opts, stdout, stderr)
		case "compare":
			return runBaselineCompare(argv[1:], opts, stdout, stderr)
		case "-h", "--help":
			baselineUsage(stdout)
			return exitOK
		default:
			if len(argv[0]) > 0 && argv[0][0] != '-' {
				return subparserError(stderr, baselineSubcommand, baselineUsage, "unknown subcommand")
			}
		}
	}
	return runBaselineBuild(argv, opts, stdout, stderr)
}

func runBaselineBuild(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags("baseline build")
	var noWrite, asJSON bool
	fs.BoolVar(&noWrite, "no-write", false, "do not backfill archive records")
	fs.BoolVar(&asJSON, "json", false, "machine-readable output")
	if code, ok := parseSubcommand(fs, argv, baselineBuildUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 0, baselineBuildUsage, stderr); !ok {
		return code
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		admissionError(stderr, err)
		return 1
	}
	path := filepath.Join(cfg.StateDir, "baseline", "baseline.sqlite")
	report, err := baseline.Build(cfg.ArchiveDir(), path, baseline.BuildOptions{NoWrite: noWrite})
	if err != nil {
		admissionError(stderr, err)
		return 1
	}
	if opts.json || asJSON {
		err = json.NewEncoder(stdout).Encode(report)
	} else {
		_, err = fmt.Fprintf(stdout, "Directories: %d records read: %d derived: %d summaries: %d lifecycles: %d\nSkipped: %v\nGaps: %v\n", report.Dirs, report.RecordsRead, report.RecordsDerived, report.RunSummaries, report.Lifecycles, report.Skipped, report.GapsByField)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	return exitOK
}

var manualRule = regexp.MustCompile(`^manual journal line [0-9]+: (journal line or line count exceeds limit|invalid event envelope or sequence|timestamp is not monotone RFC 3339 UTC|event or event data is outside the allowlist|expected run\.spawned with a valid run id|run\.spawned must be first and worker\.finished must be last|inconsistent run, molecule root or goal bead|inconsistent spawn|input\.answered has no open input\.requested|position does not belong to this root)$`)

func runBaselineFold(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags("baseline fold")
	var journal string
	fs.StringVar(&journal, "manual-journal", "", "manual session journal")
	if code, ok := parseSubcommand(fs, argv, baselineFoldUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 0, baselineFoldUsage, stderr); !ok {
		return code
	}
	if journal == "" {
		return subparserError(stderr, "baseline fold", baselineFoldUsage, "--manual-journal is required")
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	phases, err := baseline.PhaseMap()
	if err != nil {
		return admissionError(stderr, err)
	}
	dir, err := baseline.FoldManualJournal(context.Background(), cfg.ArchiveDir(), journal, baseline.ManualDeps{Now: time.Now, Phases: phases, Review: baseline.BdReviewSource{Repo: cfg.RepoRoot}})
	if err != nil {
		msg := "manual journal import failed"
		if manualRule.MatchString(err.Error()) {
			msg = err.Error()
		} else if err.Error() == "manual journal: file exceeds 8388608 bytes" {
			msg = "manual journal file exceeds 8388608 bytes"
		}
		_, _ = fmt.Fprintln(stderr, "shachar: "+msg)
		return 1
	}
	if _, err = fmt.Fprintln(stdout, dir); err != nil {
		return admissionError(stderr, err)
	}
	return exitOK
}
func runBaselineReport(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags("baseline report")
	var since, until string
	var asJSON bool
	fs.StringVar(&since, "since", "", "start time")
	fs.StringVar(&until, "until", "", "end time")
	fs.BoolVar(&asJSON, "json", false, "machine-readable output")
	if code, ok := parseSubcommand(fs, argv, baselineReportUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 0, baselineReportUsage, stderr); !ok {
		return code
	}
	start, err := compareTime(since)
	if err != nil {
		return subparserError(stderr, "baseline report", baselineReportUsage, "invalid --since")
	}
	end, err := compareTime(until)
	if err != nil || !start.Before(end) {
		return subparserError(stderr, "baseline report", baselineReportUsage, "invalid --until or date window")
	}
	path, err := baselineDatasetPath(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	store, err := baseline.Open(path)
	if err != nil {
		return admissionError(stderr, err)
	}
	defer func() { _ = store.Close() }()
	report, err := baseline.ArchiveReport(store, start, end)
	if err != nil {
		return admissionError(stderr, err)
	}
	if opts.json || asJSON {
		err = json.NewEncoder(stdout).Encode(report)
	} else {
		err = report.Text(stdout)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	return exitOK
}
