// The read-only baseline comparison handler. Registration belongs to baseline.

package main

import (
	"encoding/json"
	"fmt"
	"github.com/spf13/pflag"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/baseline"
)

func baselineDatasetPath(opts options) (string, error) {
	cfg, err := resolveConfig(opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(cfg.StateDir, "baseline", "baseline.sqlite"), nil
}

func baselineCompareUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: shachar baseline compare --a SEL --b SEL --since TIME --until TIME [--margin PP] [--include-window-open] [--seed N] [--json]")
}

func compareTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse("2006-01-02", s)
	}
	return t.UTC(), err
}

type compareArgsValues struct {
	a, b, since, until string
	margin             float64
	seed               uint64
	include, asJSON    bool
}

type compareSelection struct {
	a, b       baseline.Selector
	start, end time.Time
}

func runBaselineCompare(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags("baseline compare")
	var v compareArgsValues
	fs.StringVar(&v.a, "a", "", "first selector")
	fs.StringVar(&v.b, "b", "", "second selector")
	fs.StringVar(&v.since, "since", "", "start time")
	fs.StringVar(&v.until, "until", "", "end time")
	fs.Float64Var(&v.margin, "margin", 5, "margin in percentage points")
	fs.BoolVar(&v.include, "include-window-open", false, "include open windows")
	fs.Uint64Var(&v.seed, "seed", 1, "bootstrap seed")
	fs.BoolVar(&v.asJSON, "json", false, "machine-readable output")
	if code, ok := parseSubcommand(fs, argv, baselineCompareUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := validateCompareRequired(fs, v, stderr); !ok {
		return code
	}
	selection, err := validateCompareSelection(v)
	if err != nil {
		return subparserError(stderr, "baseline compare", baselineCompareUsage, err.Error())
	}
	return executeBaselineCompare(opts, v, selection, stdout, stderr)
}

func validateCompareRequired(fs *pflag.FlagSet, v compareArgsValues, stderr io.Writer) (int, bool) {
	var missing []string
	for _, f := range []struct{ name, value string }{{"--a", v.a}, {"--b", v.b}, {"--since", v.since}, {"--until", v.until}} {
		if f.value == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return subparserError(stderr, "baseline compare", baselineCompareUsage, "the following arguments are required: "+strings.Join(missing, ", ")), false
	}
	return refuseExtras(fs, 0, baselineCompareUsage, stderr)
}

func validateCompareSelection(v compareArgsValues) (compareSelection, error) {
	var s compareSelection
	var err error
	s.a, err = baseline.ParseSelector(v.a)
	if err != nil {
		return s, err
	}
	s.b, err = baseline.ParseSelector(v.b)
	if err != nil {
		return s, err
	}
	s.start, err = compareTime(v.since)
	if err != nil {
		return s, fmt.Errorf("invalid --since: %s", v.since)
	}
	s.end, err = compareTime(v.until)
	if err != nil {
		return s, fmt.Errorf("invalid --until: %s", v.until)
	}
	if !s.start.Before(s.end) {
		return s, fmt.Errorf("--since must precede --until")
	}
	if math.IsNaN(v.margin) || math.IsInf(v.margin, 0) || v.margin <= 0 || v.margin >= 100 {
		return s, fmt.Errorf("--margin must be greater than 0 and less than 100")
	}
	return s, nil
}

func executeBaselineCompare(opts options, v compareArgsValues, selection compareSelection, stdout, stderr io.Writer) int {
	cfg, err := resolveConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	path, err := baselineDatasetPath(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if _, err = os.Stat(path); os.IsNotExist(err) {
		_, _ = fmt.Fprintln(stderr, "shachar: baseline dataset missing; run shachar baseline first")
		return 1
	} else if err != nil {
		return admissionError(stderr, err)
	}
	store, err := baseline.Open(path)
	if err != nil {
		return admissionError(stderr, err)
	}
	defer func() { _ = store.Close() }()
	prices, err := baseline.LoadPrices()
	if err != nil {
		return admissionError(stderr, err)
	}
	report, err := baseline.Compare(store, selection.a, selection.b, selection.start, selection.end, baseline.CompareOptions{Margin: v.margin / 100, Seed: v.seed, IncludeWindowOpen: v.include, Prices: prices, Late: baseline.LateSignalSources{Reverts: baseline.GitRevertSource{Repo: cfg.RepoRoot}, Links: baseline.BDLinkSource{Repo: cfg.RepoRoot}}})
	if err != nil {
		return admissionError(stderr, err)
	}
	if opts.json || v.asJSON {
		err = json.NewEncoder(stdout).Encode(report)
	} else {
		err = report.Text(stdout)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	return exitOK
}
