package devops

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// ErrTooManyTests reports a parsed run with more than MaxTestsPerReport
// distinct test cases; such a run cannot become a valid report.
var ErrTooManyTests = fmt.Errorf("devops: more than %d test cases", MaxTestsPerReport)

type junitSuite struct {
	Name   string       `xml:"name,attr"`
	Time   string       `xml:"time,attr"`
	Suites []junitSuite `xml:"testsuite"`
	Cases  []junitCase  `xml:"testcase"`
}

type junitCase struct {
	Name          string     `xml:"name,attr"`
	ClassName     string     `xml:"classname,attr"`
	Time          string     `xml:"time,attr"`
	Failures      []struct{} `xml:"failure"`
	Errors        []struct{} `xml:"error"`
	Skipped       []struct{} `xml:"skipped"`
	FlakyFailures []struct{} `xml:"flakyFailure"`
	FlakyErrors   []struct{} `xml:"flakyError"`
	RerunFailures []struct{} `xml:"rerunFailure"`
	RerunErrors   []struct{} `xml:"rerunError"`
}

// ParseJUnit parses a JUnit XML document rooted at <testsuites> or
// <testsuite> (nested suites allowed) into test cases in first-appearance
// order, plus the run's total duration in milliseconds.
//
// <failure>/<error> map to fail and <skipped> to skip. A case with
// <flakyFailure>/<flakyError> that otherwise passed, or a case listed more
// than once in the same suite with both a failing and a passing occurrence,
// becomes flaky; every extra attempt increments RetryCount. Repeated failing
// occurrences and <rerunFailure>/<rerunError> also count as retries.
// Durations of repeated occurrences are summed. The total is the root's time
// attribute, else the sum of top-level suite times, else the sum of cases.
func ParseJUnit(r io.Reader) ([]TestCase, int64, error) {
	dec := xml.NewDecoder(r)
	var root xml.StartElement
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, 0, errors.New("devops: junit: no <testsuites> or <testsuite> element")
			}
			return nil, 0, fmt.Errorf("devops: junit: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			root = se
			break
		}
	}
	var top junitSuite
	switch root.Name.Local {
	case "testsuites":
		if err := dec.DecodeElement(&top, &root); err != nil {
			return nil, 0, fmt.Errorf("devops: junit: %w", err)
		}
	case "testsuite":
		var s junitSuite
		if err := dec.DecodeElement(&s, &root); err != nil {
			return nil, 0, fmt.Errorf("devops: junit: %w", err)
		}
		top = junitSuite{Suites: []junitSuite{s}}
	default:
		return nil, 0, fmt.Errorf("devops: junit: unexpected root element <%s>", root.Name.Local)
	}

	set := newCaseSet()
	var caseSum int64
	var walk func(s junitSuite, suite string) error
	walk = func(s junitSuite, suite string) error {
		if s.Name != "" {
			suite = s.Name
		}
		for _, c := range s.Cases {
			ms, err := junitMS(c.Time)
			if err != nil {
				return fmt.Errorf("devops: junit: testcase %q: %w", c.Name, err)
			}
			caseSum += ms
			status := StatusPass
			switch {
			case len(c.Failures)+len(c.Errors) > 0:
				status = StatusFail
			case len(c.Skipped) > 0:
				status = StatusSkip
			}
			flaky := len(c.FlakyFailures) + len(c.FlakyErrors)
			reruns := len(c.RerunFailures) + len(c.RerunErrors)
			if err := set.add(suite, c.ClassName, c.Name, status, ms, flaky+reruns, flaky > 0); err != nil {
				return err
			}
		}
		for _, child := range s.Suites {
			if err := walk(child, suite); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(top, ""); err != nil {
		return nil, 0, err
	}

	total, err := junitTotal(top, caseSum)
	if err != nil {
		return nil, 0, err
	}
	return set.cases(), total, nil
}

func junitTotal(top junitSuite, caseSum int64) (int64, error) {
	if top.Time != "" {
		return junitMSField("testsuites time", top.Time)
	}
	if len(top.Suites) == 0 {
		return caseSum, nil
	}
	var sum int64
	for _, s := range top.Suites {
		if s.Time == "" {
			return caseSum, nil
		}
		ms, err := junitMSField("testsuite time", s.Time)
		if err != nil {
			return 0, err
		}
		sum += ms
	}
	return sum, nil
}

func junitMSField(field, s string) (int64, error) {
	ms, err := junitMS(s)
	if err != nil {
		return 0, fmt.Errorf("devops: junit: %s: %w", field, err)
	}
	return ms, nil
}

// junitMS converts a JUnit seconds attribute ("1.25", "1,234.5") to ms.
func junitMS(s string) (int64, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
	if s == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("invalid time %q", s)
	}
	return secondsToMS(f), nil
}

func secondsToMS(s float64) int64 { return int64(math.Round(s * 1000)) }

// caseSet merges repeated occurrences of a test (same suite, package and
// name) in first-appearance order.
type caseSet struct {
	order []*caseAcc
	byKey map[string]*caseAcc
}

type caseAcc struct {
	tc                    TestCase
	passes, fails, skips  int
	retries               int
	flakyWithinOccurrence bool
}

func newCaseSet() *caseSet { return &caseSet{byKey: map[string]*caseAcc{}} }

func (s *caseSet) add(suite, pkg, name, status string, ms int64, retries int, flaky bool) error {
	suite, pkg, name = sanitizeName(suite), sanitizeName(pkg), sanitizeName(name)
	if name == "" {
		name = "(unnamed)"
	}
	key := suite + "\x00" + pkg + "\x00" + name
	acc, ok := s.byKey[key]
	if !ok {
		if len(s.order) >= MaxTestsPerReport {
			return ErrTooManyTests
		}
		acc = &caseAcc{tc: TestCase{Suite: suite, Package: pkg, Name: name}}
		s.byKey[key] = acc
		s.order = append(s.order, acc)
	}
	acc.tc.DurationMS += ms
	acc.retries += retries
	acc.flakyWithinOccurrence = acc.flakyWithinOccurrence || flaky
	switch status {
	case StatusPass:
		acc.passes++
	case StatusFail:
		acc.fails++
	default:
		acc.skips++
	}
	return nil
}

func (s *caseSet) cases() []TestCase {
	out := make([]TestCase, 0, len(s.order))
	for _, a := range s.order {
		tc := a.tc
		attempts := a.passes + a.fails
		switch {
		case a.fails > 0 && a.passes > 0:
			tc.Status = StatusFlaky
			tc.RetryCount = attempts - 1 + a.retries
		case a.fails > 0:
			tc.Status = StatusFail
			tc.RetryCount = a.fails - 1 + a.retries
		case a.passes > 0 && a.flakyWithinOccurrence:
			tc.Status = StatusFlaky
			tc.RetryCount = a.retries
		case a.passes > 0:
			// Repeated passes are parameterised or -count=N runs, not retries.
			tc.Status = StatusPass
		default:
			tc.Status = StatusSkip
		}
		out = append(out, tc)
	}
	return out
}
