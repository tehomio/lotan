package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
)

func writeLifecycleDevOps(t *testing.T, repo, body string) {
	t.Helper()
	dir := filepath.Join(repo, ".agents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lifecycle.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDevOpsRecordAndCheckGoTestJSON(t *testing.T) {
	repo, _ := homeGitRepo(t)
	writeLifecycleDevOps(t, repo, `[devops]
enabled = true
[devops.suites.tier1-integration]
max_duration_seconds = 10
max_test_seconds = 5
`)

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	fastStream := strings.Join([]string{
		`{"Time":"` + t0.Format(time.RFC3339Nano) + `","Action":"run","Package":"example/pkg","Test":"TestFast"}`,
		`{"Time":"` + t0.Add(2*time.Second).Format(time.RFC3339Nano) + `","Action":"pass","Package":"example/pkg","Test":"TestFast","Elapsed":2.0}`,
	}, "\n") + "\n"
	slowStream := strings.Join([]string{
		`{"Time":"` + t0.Format(time.RFC3339Nano) + `","Action":"run","Package":"example/pkg","Test":"TestSlow"}`,
		`{"Time":"` + t0.Add(15*time.Second).Format(time.RFC3339Nano) + `","Action":"pass","Package":"example/pkg","Test":"TestSlow","Elapsed":15.0}`,
	}, "\n") + "\n"

	fastInput := filepath.Join(t.TempDir(), "fast.jsonl")
	slowInput := filepath.Join(t.TempDir(), "slow.jsonl")
	fastReport := filepath.Join(t.TempDir(), "fast-report.json")
	slowReport := filepath.Join(t.TempDir(), "slow-report.json")
	if err := os.WriteFile(fastInput, []byte(fastStream), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(slowInput, []byte(slowStream), 0o600); err != nil {
		t.Fatal(err)
	}

	// Record fast run, store locally, write report file.
	code, out, errOut := runCapture(t, "--repo", repo, "devops", "record",
		"--format", "go-test-json", "--suite", "tier1-integration",
		"--run-id", "run-1", "--sha", "abcdef1", "--input", fastInput,
		"--output", fastReport, "--store", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("record fast = %d stdout=%q stderr=%q", code, out, errOut)
	}
	var rep devops.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out)
	}
	if rep.Schema != devops.ReportSchemaV1 || rep.Suite != "tier1-integration" || len(rep.Tests) != 1 || rep.DurationMS != 2000 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	// Fast report passes `devops check`.
	code, out, errOut = runCapture(t, "--repo", repo, "devops", "check", "--input", fastReport, "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("check fast = %d stdout=%q stderr=%q", code, out, errOut)
	}
	var chk devopsCheckDocument
	if err := json.Unmarshal([]byte(out), &chk); err != nil {
		t.Fatalf("unmarshal check: %v", err)
	}
	if !chk.Enabled || !chk.Passed || len(chk.Violations) != 0 {
		t.Fatalf("check fast doc = %+v", chk)
	}

	// Record slow run and verify `devops check` exits 1 with violations.
	code, _, errOut = runCapture(t, "--repo", repo, "devops", "record",
		"--format", "go-test-json", "--suite", "tier1-integration",
		"--input", slowInput, "--output", slowReport)
	if code != exitOK || errOut != "" {
		t.Fatalf("record slow = %d stderr=%q", code, errOut)
	}
	code, out, errOut = runCapture(t, "--repo", repo, "devops", "check", "--input", slowReport, "--json")
	if code != exitDevOpsBreach || errOut != "" {
		t.Fatalf("check slow = %d stdout=%q stderr=%q, want exit %d", code, out, errOut, exitDevOpsBreach)
	}
	if err := json.Unmarshal([]byte(out), &chk); err != nil {
		t.Fatalf("unmarshal slow check: %v", err)
	}
	if chk.Passed || len(chk.Violations) < 2 {
		t.Fatalf("slow check doc = %+v, want failed with suite and test violations", chk)
	}

	// Local status & report read the stored run from devops.sqlite.
	code, out, errOut = runCapture(t, "--repo", repo, "devops", "status", "--local", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("status = %d stderr=%q", code, errOut)
	}
	var view devopsViewDocument
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if view.Schema != devopsStatusSchema || view.Source != "local" || !view.Summary.HasData || view.Summary.Runs != 1 {
		t.Fatalf("status view = %+v", view)
	}
	code, text, errOut := runCapture(t, "--repo", repo, "devops", "report", "--local")
	if code != exitOK || errOut != "" || !strings.Contains(text, "devops (local, window=7d):") || !strings.Contains(text, "runs: 1") {
		t.Fatalf("report text = %d %q stderr=%q", code, text, errOut)
	}
}

func TestDevOpsRecordJUnitAndPush(t *testing.T) {
	repo, _ := homeGitRepo(t)
	const junitXML = `<testsuite name="unit" tests="1" time="1.5"><testcase classname="pkg" name="TestOK" time="1.5"/></testsuite>`
	inPath := filepath.Join(t.TempDir(), "junit.xml")
	if err := os.WriteFile(inPath, []byte(junitXML), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth string
	var gotBody devops.Report
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"hubRepoId":"r1","runId":"r-1","attempt":1}`))
	}))
	defer ts.Close()

	t.Setenv("TEST_DEVOPS_TOKEN", "secret-ingest-tok")
	code, out, errOut := runCapture(t, "--repo", repo, "devops", "record",
		"--format", "junit", "--suite", "unit", "--input", inPath,
		"--push", "--ingest-url", ts.URL+"/api/v1/repos/r1/devops/ingest",
		"--token-env", "TEST_DEVOPS_TOKEN")
	if code != exitOK || errOut != "" {
		t.Fatalf("record junit push = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if gotAuth != "Bearer secret-ingest-tok" || gotBody.Source != devops.SourceJUnit || len(gotBody.Tests) != 1 {
		t.Fatalf("pushed auth=%q body=%+v", gotAuth, gotBody)
	}

	// Mutually exclusive token flags exit 2.
	if code, _, _ := runCapture(t, "--repo", repo, "devops", "record",
		"--format", "junit", "--suite", "unit", "--input", inPath,
		"--token-env", "A", "--token-file", "/tmp/b"); code != exitUsage {
		t.Fatalf("mutually exclusive tokens = %d, want %d", code, exitUsage)
	}
}

func TestDevOpsCheckDisabledAndFailOnRegression(t *testing.T) {
	repo, _ := homeGitRepo(t)
	// Disabled by default -> exit 0.
	code, out, errOut := runCapture(t, "--repo", repo, "devops", "check", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("disabled check = %d stderr=%q", code, errOut)
	}
	var chk devopsCheckDocument
	if err := json.Unmarshal([]byte(out), &chk); err != nil || chk.Enabled || !chk.Passed {
		t.Fatalf("disabled check doc = %+v, err=%v", chk, err)
	}

	// Enable [devops] and seed an open regression in local devops.sqlite.
	writeLifecycleDevOps(t, repo, "[devops]\nenabled = true\n")
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := hubstore.OpenDevOpsSQLite(context.Background(), devopsSQLitePath(layout))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.UpsertDevOpsRegression(context.Background(), hubstore.DevOpsRegression{
		RegressionID: "reg-1", HubRepoID: layout.RepoKey, Fingerprint: "fp-1",
		Kind: devops.KindCILatency, Subject: "ci", Status: "open", Severity: "critical",
		FirstBadSHA: "abcdef1", BeforeValue: 1000, AfterValue: 2000, DeltaPct: 1.0, PValue: 0.001,
		DetectedAt: now, LastSeenAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	code, out, errOut = runCapture(t, "--repo", repo, "devops", "check", "--local", "--fail-on-regression", "--json")
	if code != exitDevOpsBreach || errOut != "" {
		t.Fatalf("fail-on-regression = %d stdout=%q stderr=%q, want %d", code, out, errOut, exitDevOpsBreach)
	}
	if err := json.Unmarshal([]byte(out), &chk); err != nil || chk.Passed || chk.OpenRegressions != 1 {
		t.Fatalf("regression check doc = %+v, err=%v", chk, err)
	}
}

func TestDevOpsStatusFromHubAndUsage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/repo-1/devops/summary":
			_, _ = w.Write([]byte(`{"hubRepoId":"repo-1","window":"14d","hasData":true,"runs":4,"openRegressions":1,"slos":[],"topFlakes":[]}`))
		case "/api/v1/repos/repo-1/devops/regressions":
			_, _ = w.Write([]byte(`{"hubRepoId":"repo-1","hasData":true,"regressions":[{"regressionId":"r1","kind":"ci_latency","subject":"ci","status":"open","severity":"warn"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)

	code, out, errOut := runCapture(t, "devops", "status", "--hub-repo", "repo-1", "--window", "14d", "--json")
	if code != exitOK || errOut != "" {
		t.Fatalf("hub status = %d stderr=%q", code, errOut)
	}
	var view devopsViewDocument
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("unmarshal hub status: %v", err)
	}
	if view.Source != "hub" || view.Summary.Runs != 4 || len(view.Regressions) != 1 {
		t.Fatalf("hub view = %+v", view)
	}

	if code, _, errOut := runCapture(t, "devops"); code != exitUsage || !strings.Contains(errOut, "needs a verb") {
		t.Fatalf("missing verb = %d stderr=%q", code, errOut)
	}
}

// TestCollectForgeActionsStoresQueuePlusExecutionAsDuration pins the
// queue-vs-run split of the standalone collector: forge.ActionsRun.DurationMS
// excludes the runner queue, so the stored DurationMS must add QueueMS back
// (as the hub's devopsRunOf does) for devops.RunMS to recover the execution
// time instead of subtracting the queue twice.
func TestCollectForgeActionsStoresQueuePlusExecutionAsDuration(t *testing.T) {
	runner := &process.RecordingRunner{}
	// One completed run: queued 30s (created -> run_started), executed 300s.
	runner.Register([]string{"gh", "api", "--include"},
		"HTTP/2.0 200 OK\r\n\r\n"+`{"workflow_runs":[{"id":11,"name":"ci","workflow_id":5,"head_sha":"abc1234","head_branch":"main","event":"push",`+
			`"status":"completed","conclusion":"success","run_attempt":1,"created_at":"2026-01-01T10:00:00Z",`+
			`"run_started_at":"2026-01-01T10:00:30Z","updated_at":"2026-01-01T10:05:30Z"}]}`, 0)
	gh := forge.NewGitHub(config.DefaultForge(), runner, t.TempDir())
	st, err := hubstore.OpenDevOpsSQLite(context.Background(), filepath.Join(t.TempDir(), "devops.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	col, err := collectForgeActions(context.Background(), gh, st, "repo-1", "main", time.Now().UTC())
	if err != nil || len(col.Runs) != 1 {
		t.Fatalf("collectForgeActions = %+v, %v; want one run", col, err)
	}
	run := col.Runs[0]
	if run.QueueMS != 30_000 || run.DurationMS != 330_000 {
		t.Fatalf("run queue/duration = %d/%d ms, want 30000/330000 (queue + execution)", run.QueueMS, run.DurationMS)
	}
	if got := devops.RunMS(run.DurationMS, run.QueueMS); got != 300_000 {
		t.Fatalf("RunMS = %d ms, want the 300000 ms execution time", got)
	}
}

func TestRenderDevOpsViewPrintsDeltaPctAsAlreadyPercent(t *testing.T) {
	doc := devopsViewDocument{
		Source:  "local",
		Summary: devopsSummaryBody{Window: "7d", HasData: true, Runs: 1},
		Regressions: []devopsRegressionItem{{
			Kind: devops.KindCILatency, Subject: "ci", Severity: "critical",
			BeforeValue: 600, AfterValue: 1100, DeltaPct: 83.3, FirstBadSHA: "abcdef1",
		}},
	}
	out := renderDevOpsView(doc, true)
	if !strings.Contains(out, "(+83.3%)") || strings.Contains(out, "8330") {
		t.Fatalf("render = %q, want DeltaPct printed as +83.3%% (it is already a percentage)", out)
	}
}
