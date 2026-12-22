package devops

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// PackageTestName is the synthetic test name ParseGoTestJSON records for a
// package that failed without any failing test (a build failure, a TestMain
// or init panic, or a timeout outside a test).
const PackageTestName = "(package)"

// maxGoTestLine caps one go test -json line.
const maxGoTestLine = 1 << 20

type goTestEvent struct {
	Time    string   `json:"Time"`
	Action  string   `json:"Action"`
	Package string   `json:"Package"`
	Test    string   `json:"Test"`
	Elapsed *float64 `json:"Elapsed"`
}

type goTestOutcome struct {
	pkg, test, status string
	ms                int64
}

// ParseGoTestJSON streams go test -json (test2json) NDJSON into test cases,
// plus the run's wall-clock in milliseconds.
//
// Only leaf tests are recorded (a parent whose subtests ran is dropped unless
// it failed while none of its subtests did). A test that both failed and
// passed within the stream (reruns, -count=N) becomes flaky with RetryCount
// set to its extra attempts. A package that failed without any failing test
// is recorded as PackageTestName. The wall-clock spans the earliest to the
// latest event Time, falling back to the sum of package Elapsed. Lines that do
// not start with '{' are ignored; a malformed JSON line or a line over 1 MiB
// is an error. Test cases carry an empty Suite for the caller to fill.
func ParseGoTestJSON(r io.Reader) ([]TestCase, int64, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxGoTestLine)

	var (
		outcomes   []goTestOutcome
		pkgOrder   []string
		pkgSeen    = map[string]bool{}
		pkgFailed  = map[string]bool{}
		pkgElapsed = map[string]int64{}
		first      time.Time
		last       time.Time
		elapsedSum int64
		line       int
	)
	for sc.Scan() {
		line++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, 0, fmt.Errorf("devops: go test -json line %d: %w", line, err)
		}
		if ev.Time != "" {
			ts, err := time.Parse(time.RFC3339Nano, ev.Time)
			if err != nil {
				return nil, 0, fmt.Errorf("devops: go test -json line %d: invalid Time %q", line, ev.Time)
			}
			if first.IsZero() || ts.Before(first) {
				first = ts
			}
			if ts.After(last) {
				last = ts
			}
		}
		status, terminal := goTestStatus(ev.Action)
		if !terminal || ev.Package == "" {
			continue
		}
		ms := int64(0)
		if ev.Elapsed != nil && !math.IsNaN(*ev.Elapsed) && *ev.Elapsed > 0 {
			ms = secondsToMS(*ev.Elapsed)
		}
		if !pkgSeen[ev.Package] {
			pkgSeen[ev.Package] = true
			pkgOrder = append(pkgOrder, ev.Package)
		}
		if ev.Test == "" {
			elapsedSum += ms
			pkgElapsed[ev.Package] += ms
			if status == StatusFail {
				pkgFailed[ev.Package] = true
			}
			continue
		}
		outcomes = append(outcomes, goTestOutcome{pkg: ev.Package, test: ev.Test, status: status, ms: ms})
	}
	if err := sc.Err(); err != nil {
		return nil, 0, fmt.Errorf("devops: go test -json line %d: %w", line+1, err)
	}

	parents, failingParents := goTestHierarchy(outcomes)
	set := newCaseSet()
	pkgHasFail := map[string]bool{}
	for _, o := range outcomes {
		key := o.pkg + "\x00" + o.test
		if parents[key] && !failingParents[key] {
			continue
		}
		if o.status == StatusFail {
			pkgHasFail[o.pkg] = true
		}
		if err := set.add("", o.pkg, o.test, o.status, o.ms, 0, false); err != nil {
			return nil, 0, err
		}
	}
	for _, pkg := range pkgOrder {
		if pkgFailed[pkg] && !pkgHasFail[pkg] {
			if err := set.add("", pkg, PackageTestName, StatusFail, pkgElapsed[pkg], 0, false); err != nil {
				return nil, 0, err
			}
		}
	}

	total := elapsedSum
	if !first.IsZero() && last.After(first) {
		total = last.Sub(first).Milliseconds()
	}
	return set.cases(), total, nil
}

func goTestStatus(action string) (string, bool) {
	switch action {
	case "pass":
		return StatusPass, true
	case "fail":
		return StatusFail, true
	case "skip":
		return StatusSkip, true
	}
	return "", false
}

// goTestHierarchy finds parent tests (those with recorded subtests) and the
// parents that failed while none of their subtests failed: such a parent's
// own failure would otherwise be lost.
func goTestHierarchy(outcomes []goTestOutcome) (parents, failingParents map[string]bool) {
	parents = map[string]bool{}
	failingParents = map[string]bool{}
	names := map[string]bool{}
	for _, o := range outcomes {
		names[o.pkg+"\x00"+o.test] = true
	}
	descFails := map[string]bool{}
	for _, o := range outcomes {
		for i := strings.LastIndexByte(o.test, '/'); i > 0; i = strings.LastIndexByte(o.test[:i], '/') {
			anc := o.pkg + "\x00" + o.test[:i]
			if !names[anc] {
				continue
			}
			parents[anc] = true
			if o.status == StatusFail {
				descFails[anc] = true
			}
		}
	}
	for _, o := range outcomes {
		key := o.pkg + "\x00" + o.test
		if parents[key] && o.status == StatusFail && !descFails[key] {
			failingParents[key] = true
		}
	}
	return parents, failingParents
}
