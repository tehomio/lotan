package devops_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/devops"
)

func TestParseJUnitMapsOutcomesFlakesAndTotal(t *testing.T) {
	t.Parallel()
	const doc = `<?xml version="1.0"?>
<testsuites time="12.5">
  <testsuite name="unit" time="10">
    <testcase classname="pkg.A" name="passes" time="1.25"/>
    <testcase classname="pkg.A" name="fails" time="2"><failure message="boom"/></testcase>
    <testcase classname="pkg.A" name="errors" time="0.5"><error/></testcase>
    <testcase classname="pkg.A" name="skipped" time="0"><skipped/></testcase>
    <testcase classname="pkg.A" name="surefire-flaky" time="3"><flakyFailure/><flakyFailure/></testcase>
    <testcase classname="pkg.A" name="retried" time="1"><failure/></testcase>
    <testcase classname="pkg.A" name="retried" time="1"/>
    <testcase classname="pkg.B" name="passes" time="1,000.5"/>
  </testsuite>
</testsuites>`
	tests, total, err := devops.ParseJUnit(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("ParseJUnit() error = %v", err)
	}
	want := []devops.TestCase{
		{Suite: "unit", Package: "pkg.A", Name: "passes", Status: devops.StatusPass, DurationMS: 1250},
		{Suite: "unit", Package: "pkg.A", Name: "fails", Status: devops.StatusFail, DurationMS: 2000},
		{Suite: "unit", Package: "pkg.A", Name: "errors", Status: devops.StatusFail, DurationMS: 500},
		{Suite: "unit", Package: "pkg.A", Name: "skipped", Status: devops.StatusSkip},
		{Suite: "unit", Package: "pkg.A", Name: "surefire-flaky", Status: devops.StatusFlaky, DurationMS: 3000, RetryCount: 2},
		{Suite: "unit", Package: "pkg.A", Name: "retried", Status: devops.StatusFlaky, DurationMS: 2000, RetryCount: 1},
		{Suite: "unit", Package: "pkg.B", Name: "passes", Status: devops.StatusPass, DurationMS: 1_000_500},
	}
	if !reflect.DeepEqual(tests, want) {
		t.Fatalf("ParseJUnit() tests =\n%+v\nwant\n%+v", tests, want)
	}
	if total != 12_500 {
		t.Fatalf("ParseJUnit() total = %d, want 12500", total)
	}
}

func TestParseJUnitAcceptsBareTestsuiteRootAndFallsBackToCaseSum(t *testing.T) {
	t.Parallel()
	const doc = `<testsuite name="s"><testcase name="a" time="0.25"/><testcase name="b" time="0.5"/></testsuite>`
	tests, total, err := devops.ParseJUnit(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("ParseJUnit() error = %v", err)
	}
	if len(tests) != 2 || total != 750 {
		t.Fatalf("ParseJUnit() = %d tests, total %d; want 2 tests, 750", len(tests), total)
	}
}

func TestParseJUnitRejectsMalformedInput(t *testing.T) {
	t.Parallel()
	for name, doc := range map[string]string{
		"wrong root":   `<report/>`,
		"empty":        ``,
		"bad time":     `<testsuite><testcase name="a" time="fast"/></testsuite>`,
		"truncated":    `<testsuites><testsuite name="s"><testcase name="a"`,
		"negative sum": `<testsuites time="-1"/>`,
	} {
		if _, _, err := devops.ParseJUnit(strings.NewReader(doc)); err == nil {
			t.Errorf("%s: ParseJUnit() error = nil, want error", name)
		}
	}
}

func goTestLine(ts, action, pkg, test string, elapsed float64) string {
	ev := map[string]any{"Time": ts, "Action": action, "Package": pkg}
	if test != "" {
		ev["Test"] = test
	}
	if action == "pass" || action == "fail" || action == "skip" {
		ev["Elapsed"] = elapsed
	}
	b, _ := json.Marshal(ev)
	return string(b)
}

func TestParseGoTestJSONRecordsLeavesFlakesAndPackageFailures(t *testing.T) {
	t.Parallel()
	lines := []string{
		"go: downloading example.com/x v1.0.0", // non-JSON noise is ignored
		goTestLine("2026-01-01T00:00:00Z", "start", "ex/a", "", 0),
		goTestLine("2026-01-01T00:00:01Z", "run", "ex/a", "TestPass", 0),
		goTestLine("2026-01-01T00:00:01Z", "output", "ex/a", "TestPass", 0),
		goTestLine("2026-01-01T00:00:02Z", "pass", "ex/a", "TestPass", 1.5),
		goTestLine("2026-01-01T00:00:03Z", "pass", "ex/a", "TestTree/x", 0.1),
		goTestLine("2026-01-01T00:00:03Z", "fail", "ex/a", "TestTree/y", 0.2),
		goTestLine("2026-01-01T00:00:03Z", "fail", "ex/a", "TestTree", 0.3),
		goTestLine("2026-01-01T00:00:04Z", "pass", "ex/a", "TestOK/sub", 0.1),
		goTestLine("2026-01-01T00:00:04Z", "pass", "ex/a", "TestOK", 0.1),
		goTestLine("2026-01-01T00:00:05Z", "fail", "ex/a", "TestRetry", 2),
		goTestLine("2026-01-01T00:00:07Z", "pass", "ex/a", "TestRetry", 2),
		goTestLine("2026-01-01T00:00:07Z", "skip", "ex/a", "TestSkip", 0),
		goTestLine("2026-01-01T00:00:08Z", "fail", "ex/a", "", 8),
		goTestLine("2026-01-01T00:00:10Z", "fail", "ex/broken", "", 0),
	}
	tests, total, err := devops.ParseGoTestJSON(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("ParseGoTestJSON() error = %v", err)
	}
	want := []devops.TestCase{
		{Package: "ex/a", Name: "TestPass", Status: devops.StatusPass, DurationMS: 1500},
		{Package: "ex/a", Name: "TestTree/x", Status: devops.StatusPass, DurationMS: 100},
		{Package: "ex/a", Name: "TestTree/y", Status: devops.StatusFail, DurationMS: 200},
		{Package: "ex/a", Name: "TestOK/sub", Status: devops.StatusPass, DurationMS: 100},
		{Package: "ex/a", Name: "TestRetry", Status: devops.StatusFlaky, DurationMS: 4000, RetryCount: 1},
		{Package: "ex/a", Name: "TestSkip", Status: devops.StatusSkip},
		{Package: "ex/broken", Name: devops.PackageTestName, Status: devops.StatusFail},
	}
	if !reflect.DeepEqual(tests, want) {
		t.Fatalf("ParseGoTestJSON() tests =\n%+v\nwant\n%+v", tests, want)
	}
	if total != 10_000 {
		t.Fatalf("ParseGoTestJSON() total = %d, want 10000 (earliest to latest Time)", total)
	}
}

func TestParseGoTestJSONKeepsParentFailureWithPassingSubtests(t *testing.T) {
	t.Parallel()
	lines := []string{
		goTestLine("", "pass", "ex/a", "TestParent/child", 0.1),
		goTestLine("", "fail", "ex/a", "TestParent", 0.2),
		goTestLine("", "fail", "ex/a", "", 1.5),
		goTestLine("", "pass", "ex/b", "", 2.5),
	}
	tests, total, err := devops.ParseGoTestJSON(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatalf("ParseGoTestJSON() error = %v", err)
	}
	if len(tests) != 2 || tests[1].Name != "TestParent" || tests[1].Status != devops.StatusFail {
		t.Fatalf("ParseGoTestJSON() tests = %+v, want child pass and parent fail", tests)
	}
	if total != 4000 {
		t.Fatalf("ParseGoTestJSON() total = %d, want 4000 (sum of package Elapsed without Time)", total)
	}
}

func TestParseGoTestJSONRejectsMalformedAndOverlongLines(t *testing.T) {
	t.Parallel()
	if _, _, err := devops.ParseGoTestJSON(strings.NewReader(`{"Action":`)); err == nil {
		t.Error("malformed line: error = nil, want error")
	}
	long := `{"Action":"output","Output":"` + strings.Repeat("x", 1<<20) + `"}`
	if _, _, err := devops.ParseGoTestJSON(strings.NewReader(long)); err == nil {
		t.Error("overlong line: error = nil, want error")
	}
}

func TestParsersFailClosedPastTheTestCap(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range devops.MaxTestsPerReport + 1 {
		b.WriteString(goTestLine("", "pass", "ex/a", "Test"+jsonInt(i), 0))
		b.WriteByte('\n')
	}
	if _, _, err := devops.ParseGoTestJSON(strings.NewReader(b.String())); !errors.Is(err, devops.ErrTooManyTests) {
		t.Fatalf("ParseGoTestJSON() error = %v, want ErrTooManyTests", err)
	}
}

func jsonInt(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestParseGenericJSONRoundTripsAValidReport(t *testing.T) {
	t.Parallel()
	in := validReport()
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := devops.ParseGenericJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ParseGenericJSON() error = %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("ParseGenericJSON() = %+v, want %+v", got, in)
	}
}

func TestParseGenericJSONRejectsInvalidDocuments(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		doc  string
		want error
	}{
		"unknown field": {`{"schema":"lotan.devops.report/v1","attempt":1,"duration_ms":0,"queue_ms":0,"command":"rm"}`, devops.ErrInvalidReport},
		"trailing data": {`{"schema":"lotan.devops.report/v1","attempt":1,"duration_ms":0,"queue_ms":0} {}`, devops.ErrInvalidReport},
		"bad enum":      {`{"schema":"lotan.devops.report/v1","attempt":1,"duration_ms":0,"queue_ms":0,"conclusion":"ok"}`, devops.ErrInvalidReport},
		"not json":      {`<xml/>`, devops.ErrInvalidReport},
		"oversized":     {strings.Repeat(" ", devops.MaxIngestBytes+1), devops.ErrReportTooLarge},
	}
	for name, tc := range cases {
		if _, err := devops.ParseGenericJSON(strings.NewReader(tc.doc)); !errors.Is(err, tc.want) {
			t.Errorf("%s: ParseGenericJSON() error = %v, want %v", name, err, tc.want)
		}
	}
}
