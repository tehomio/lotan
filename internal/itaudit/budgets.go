// budgets.go holds the anti-bloat and hygiene rules: the Tier-1 count
// budget, the sleep ban, quarantine bounds and orphaned fixtures. doc.go owns
// this package's doc comment; the blank line below keeps this header out of
// package-doc position.

package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"
)

// Tier-1 scenario count budget.
const (
	budgetTargetMin = 25
	budgetTargetMax = 45
	budgetWarnAbove = 50
	budgetFailAbove = 60
	// maxQuarantineDays is how far ahead a quarantine may expire.
	maxQuarantineDays = 30
)

// checkBudget warns above budgetWarnAbove Tier-1 scenarios and fails above
// budgetFailAbove.
func checkBudget(tier1 int) []Finding {
	switch {
	case tier1 > budgetFailAbove:
		return []Finding{{Severity: SeverityError, Rule: RuleBudget, File: itestDir,
			Message: fmt.Sprintf("%d Tier-1 scenarios exceed the hard ceiling of %d (target %d-%d); retire or consolidate journeys", tier1, budgetFailAbove, budgetTargetMin, budgetTargetMax)}}
	case tier1 > budgetWarnAbove:
		return []Finding{{Severity: SeverityWarning, Rule: RuleBudget, File: itestDir,
			Message: fmt.Sprintf("%d Tier-1 scenarios exceed the soft limit of %d (target %d-%d)", tier1, budgetWarnAbove, budgetTargetMin, budgetTargetMax)}}
	}
	return nil
}

// checkSleeps fails every time.Sleep outside harness_test.go's WaitFor.
func checkSleeps(sleeps []sleep) []Finding {
	var out []Finding
	for _, s := range sleeps {
		if s.File == harnessFile && s.Func == waitForFunc {
			continue
		}
		out = append(out, Finding{Severity: SeverityError, Rule: RuleSleep, File: s.File, Line: s.Line,
			Message: "fixed time.Sleep is forbidden under " + itestDir + "; wait for an observable condition with WaitFor"})
	}
	return out
}

// checkQuarantines fails a quarantine without a lotan-* bead or a reason, or
// whose expiry is malformed, past, or more than maxQuarantineDays ahead.
func checkQuarantines(qs []quarantine, now time.Time) []Finding {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var out []Finding
	for _, q := range qs {
		bad := func(format string, args ...any) {
			out = append(out, Finding{Severity: SeverityError, Rule: RuleQuarantine, File: q.File, Line: q.Line, Message: fmt.Sprintf(format, args...)})
		}
		for _, p := range q.problems {
			bad("%s", p)
		}
		if len(q.problems) > 0 && q.Bead == "" && q.Expires == "" {
			continue
		}
		if !beadPattern.MatchString(q.Bead) {
			bad("Bead %q must match %s", q.Bead, beadPattern)
		}
		if strings.TrimSpace(q.Reason) == "" {
			bad("quarantine %s needs a Reason", q.Bead)
		}
		day, err := time.Parse(time.DateOnly, q.Expires)
		switch {
		case err != nil:
			bad("Expires %q is not YYYY-MM-DD", q.Expires)
		case today.After(day):
			bad("quarantine expired on %s (%s); fix the scenario or renew the quarantine", q.Expires, q.Bead)
		case day.After(today.AddDate(0, 0, maxQuarantineDays)):
			bad("Expires %s is more than %d days ahead", q.Expires, maxQuarantineDays)
		}
	}
	return out
}

// checkFixtures fails every file under internal/itest/testdata (a README.md
// aside) that no internal/itest *_test.go names, by its testdata-relative
// path or its base name.
func checkFixtures(fsys fs.FS, testSources map[string][]byte) ([]Finding, error) {
	if _, err := fs.Stat(fsys, testdataDir); err != nil {
		return nil, nil
	}
	var out []Finding
	err := fs.WalkDir(fsys, testdataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == "README.md" {
			return nil
		}
		rel := strings.TrimPrefix(p, testdataDir+"/")
		for _, src := range testSources {
			if bytes.Contains(src, []byte(rel)) || bytes.Contains(src, []byte(path.Base(p))) {
				return nil
			}
		}
		out = append(out, Finding{Severity: SeverityError, Rule: RuleFixture, File: p,
			Message: "fixture is not referenced by any " + itestDir + " *_test.go; delete it with the scenario it served"})
		return nil
	})
	return out, err
}
