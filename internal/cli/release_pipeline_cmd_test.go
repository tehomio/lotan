package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasegolden"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releaseqa"
)

func initReleaseTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-b", "main")
	migDir := filepath.Join(dir, "internal", "hubstore")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseMig := "package hubstore\n\nvar migrations = []migration{\n\t{version: 1},\n\t{version: 2},\n}\n"
	if err := os.WriteFile(filepath.Join(migDir, "migrations.go"), []byte(baseMig), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "chore: initial")
	return dir
}

func TestReleasePlanLocalRiskAndMigrationCollision(t *testing.T) {
	dir := initReleaseTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Patch-safe branch: scores as patch with zero collisions.
	git("checkout", "-b", "fix/typo")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-m", "fix: readme typo")

	code, out, errs := runCapture(t, "--repo", dir, "release", "plan", "--local", "--base", "main", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("patch plan: code=%d err=%q out=%s", code, errs, out)
	}
	var doc releasePlanDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode patch plan: %v\n%s", err, out)
	}
	if doc.Schema != releasePlanSchema || doc.Mode != "local" || doc.Risk == nil || doc.Risk.TrainKind != releaseplan.TrainPatch || len(doc.Collisions) != 0 {
		t.Fatalf("unexpected patch plan: %+v (risk=%+v)", doc, doc.Risk)
	}

	// Colliding migration branch: duplicate version 2 fails closed as solo + collision_blocked.
	git("checkout", "-b", "feat/colliding-mig", "main")
	badMig := "package hubstore\n\nvar migrations = []migration{\n\t{version: 1},\n\t{version: 2},\n\t{version: 2},\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "internal", "hubstore", "migrations.go"), []byte(badMig), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "internal/hubstore/migrations.go")
	git("commit", "-m", "feat: add colliding migration")

	code, out, errs = runCapture(t, "--repo", dir, "release", "plan", "--local", "--base", "main", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("collision plan: code=%d err=%q out=%s", code, errs, out)
	}
	doc = releasePlanDoc{}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode collision plan: %v\n%s", err, out)
	}
	if doc.Risk == nil || doc.Risk.TrainKind != releaseplan.TrainSolo || !doc.Risk.CollisionBlocked || len(doc.Collisions) == 0 {
		t.Fatalf("expected solo + collision_blocked + collision diagnostics, got risk=%+v collisions=%+v", doc.Risk, doc.Collisions)
	}

	// Flag conflict refused with exit 2.
	if code, _, errs := runCapture(t, "release", "plan", "--local", "--propose"); code != exitUsage || !strings.Contains(errs, "cannot be combined") {
		t.Fatalf("--local --propose: code=%d err=%q", code, errs)
	}
}

func TestReleasePipelineHubVerbs(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/release-plans"):
			_, _ = w.Write([]byte(`[{"plan_id":"p1","state":"active"}]`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/release-plans"):
			_, _ = w.Write([]byte(`{"plan_id":"p2","state":"awaiting_plan_approval"}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/release-plans/p1/promote"):
			_, _ = w.Write([]byte(`{"plan_id":"p1","state":"promoting"}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/release-plans/denied/promote"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"forbidden","message":"admin role required"}`))
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/release-qualifications"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/release-qualifications/q1/waive"):
			_, _ = w.Write([]byte(`{"qual_id":"q1","status":"waived"}`))
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/release-promotions"):
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not-found","message":"unexpected route"}`))
		}
	}))
	t.Cleanup(srv.Close)

	origClient := newSupervisorActionClient
	t.Cleanup(func() { newSupervisorActionClient = origClient })
	newSupervisorActionClient = func(io.Writer) (*hubAPIClient, error) {
		return &hubAPIClient{base: srv.URL, http: srv.Client()}, nil
	}

	// status
	code, out, errs := runCapture(t, "release", "status", "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("status: code=%d err=%q out=%s", code, errs, out)
	}
	sdoc := decode(t, out)
	if sdoc["schema"] != releaseStatusSchema || sdoc["hub_repo"] != "tehomio/lotan" {
		t.Fatalf("status doc=%v", sdoc)
	}

	// plan --propose
	code, out, errs = runCapture(t, "release", "plan", "--hub-repo", "tehomio/lotan", "--propose", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("plan --propose: code=%d err=%q out=%s", code, errs, out)
	}
	pdoc := decode(t, out)
	if pdoc["schema"] != releasePlanSchema || pdoc["mode"] != "hub" {
		t.Fatalf("plan propose doc=%v", pdoc)
	}

	// promote success & 403 refusal
	code, out, errs = runCapture(t, "release", "promote", "--hub-repo", "tehomio/lotan", "--plan", "p1", "--note", "ship", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("promote: code=%d err=%q out=%s", code, errs, out)
	}
	if doc := decode(t, out); doc["schema"] != releasePromoteSchema || doc["plan_id"] != "p1" {
		t.Fatalf("promote doc=%v", doc)
	}
	code, _, errs = runCapture(t, "release", "promote", "--hub-repo", "tehomio/lotan", "--plan", "denied")
	if code != exitTickFailed || !strings.Contains(errs, "HTTP 403") {
		t.Fatalf("promote denied: code=%d err=%q", code, errs)
	}

	// waive success & validation refusals
	code, out, errs = runCapture(t, "release", "waive", "--hub-repo", "tehomio/lotan", "--qual", "q1", "--head-sha", "abc1234", "--reason", "emergency hotfix", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("waive: code=%d err=%q out=%s", code, errs, out)
	}
	if doc := decode(t, out); doc["schema"] != releaseWaiveSchema || doc["qual_id"] != "q1" {
		t.Fatalf("waive doc=%v", doc)
	}
	if code, _, errs := runCapture(t, "release", "waive", "--hub-repo", "tehomio/lotan", "--qual", "q1", "--head-sha", "abc"); code != exitUsage || !strings.Contains(errs, "--reason") {
		t.Fatalf("waive missing reason: code=%d err=%q", code, errs)
	}

	// qualify --layer 2 without --approve-model-run refuses exit 2
	if code, _, errs := runCapture(t, "release", "qualify", "--layer", "2"); code != exitUsage || !strings.Contains(errs, "--approve-model-run") {
		t.Fatalf("qualify layer 2 refusal: code=%d err=%q", code, errs)
	}
}

func TestReleaseQualifyPostRoundTripsRealHubServer(t *testing.T) {
	isolateReleaseTestEnv(t)
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const repoID = "tehomio/lotan"
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID:     repoID,
		RepoName:      repoID,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	hub := hubserver.New(hubserver.Options{
		Store:                  st,
		AuthToken:              supervisorTestToken,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
	})
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)

	repoDir := initReleaseTestGitRepo(t)
	headCmd := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD")
	headBytes, err := headCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	wantHeadSHA := strings.TrimSpace(string(headBytes))

	dsDir := filepath.Join(t.TempDir(), "release-regression")
	if code, _, errs := runCapture(t, "--repo", repoDir, "release", "golden", "scaffold",
		"--dataset", dsDir, "--bead", "lotan-q1", "--escaped", "v0.14.7",
		"--tier", "deterministic", "--title", "qualify smoke"); code != exitOK {
		t.Fatalf("scaffold: code=%d err=%q", code, errs)
	}

	const wantComponent = "cli"
	code, out, errs := runCapture(t, "--repo", repoDir, "release", "qualify",
		"--layer", "1", "--dataset", dsDir, "--post",
		"--hub-repo", repoID, "--component", wantComponent, "--json")
	if code != exitOK {
		t.Fatalf("qualify --post: code=%d err=%q out=%s", code, errs, out)
	}
	var qdoc releaseQualifyDoc
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode qualify: %v\n%s", err, out)
	}
	if qdoc.Schema != releaseQualifySchema || qdoc.Readiness.Schema != releaseplan.ReadinessSchemaV1 ||
		qdoc.Readiness.Verdict != releaseplan.StatusPassed || !qdoc.Posted {
		t.Fatalf("unexpected qualify doc: %+v", qdoc)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		ts.URL+"/api/v1/repos/"+url.PathEscape(repoID)+"/release-qualifications?head_sha="+url.QueryEscape(wantHeadSHA), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+supervisorTestToken)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /release-qualifications: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /release-qualifications status = %d, want 200", resp.StatusCode)
	}
	var listed struct {
		Qualifications []struct {
			HeadSHA     string          `json:"headSha"`
			Component   string          `json:"component"`
			Status      string          `json:"status"`
			Attestation json.RawMessage `json:"attestation"`
		} `json:"qualifications"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatalf("decode GET /release-qualifications: %v", err)
	}
	if len(listed.Qualifications) != 1 {
		t.Fatalf("GET /release-qualifications returned %d rows, want 1", len(listed.Qualifications))
	}
	got := listed.Qualifications[0]
	if got.HeadSHA != wantHeadSHA || got.Component != wantComponent || got.Status != hubstore.ReleaseQualPassed {
		t.Fatalf("stored qualification = %+v, want headSha=%s component=%s status=%s", got, wantHeadSHA, wantComponent, hubstore.ReleaseQualPassed)
	}
	att, err := releaseplan.ParseReadiness(got.Attestation)
	if err != nil || att.HeadSHA != wantHeadSHA || att.Component != wantComponent || att.Verdict != releaseplan.StatusPassed {
		t.Fatalf("stored attestation = %+v (err=%v), want headSha=%s component=%s verdict=%s", att, err, wantHeadSHA, wantComponent, releaseplan.StatusPassed)
	}
}

func TestReleasePipelineVerbsRoundTripRealHubServer(t *testing.T) {
	isolateReleaseTestEnv(t)
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const repoID = "tehomio/lotan"
	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID:     repoID,
		RepoName:      repoID,
		DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	hub := hubserver.New(hubserver.Options{
		Store:                  st,
		AuthToken:              supervisorTestToken,
		ReleasePipelineEnabled: func(hubstore.Repo) bool { return true },
	})
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)

	repoDir := initReleaseTestGitRepo(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("checkout", "-b", "fix/small-patch")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-m", "fix: small readme update")
	headSHA := git("rev-parse", "HEAD")

	// 1. plan --propose round-trips camelCase JSON against real hubserver (DisallowUnknownFields).
	code, out, errs := runCapture(t, "--repo", repoDir, "release", "plan",
		"--propose", "--hub-repo", repoID, "--base", "main",
		"--component", "api", "--target-version", "0.21.0", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("plan --propose: code=%d err=%q out=%s", code, errs, out)
	}
	var pdoc releasePlanDoc
	if err := json.Unmarshal([]byte(out), &pdoc); err != nil {
		t.Fatalf("decode plan --propose: %v\n%s", err, out)
	}
	var createdPlan struct {
		PlanID        string `json:"planId"`
		Component     string `json:"component"`
		TargetVersion string `json:"targetVersion"`
		State         string `json:"state"`
	}
	if err := json.Unmarshal(pdoc.Plan, &createdPlan); err != nil {
		t.Fatalf("decode plan response: %v\n%s", err, pdoc.Plan)
	}
	if createdPlan.PlanID == "" || createdPlan.Component != "api" || createdPlan.TargetVersion != "0.21.0" || createdPlan.State != hubstore.ReleasePlanActive {
		t.Fatalf("unexpected proposed plan: %+v", createdPlan)
	}

	// 2. Record a failed qualification, then waive via CLI against real hubserver (camelCase headSha).
	qual, err := st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID:    "qual-cli-rt",
		HubRepoID: repoID,
		PlanID:    createdPlan.PlanID,
		HeadSHA:   headSHA,
		Component: "api",
		Cycle:     1,
		Status:    hubstore.ReleaseQualFailed,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, "release", "waive",
		"--hub-repo", repoID, "--qual", qual.QualID, "--head-sha", headSHA,
		"--reason", "emergency hotfix verified manually", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("waive: code=%d err=%q out=%s", code, errs, out)
	}
	storedQual, err := st.GetReleaseQualification(ctx, qual.QualID)
	if err != nil || storedQual.Status != hubstore.ReleaseQualWaived || storedQual.WaiverReason != "emergency hotfix verified manually" {
		t.Fatalf("stored waived qual = %+v (err=%v), want waived", storedQual, err)
	}

	// 3. promote --head-sha with an unattested SHA is refused by the real server (proves --head-sha is wired).
	otherSHA := "ffffffffffffffffffffffffffffffffffffffff"
	code, _, errs = runCapture(t, "release", "promote",
		"--hub-repo", repoID, "--plan", createdPlan.PlanID, "--head-sha", otherSHA, "--note", "wrong sha")
	if code != exitTickFailed || !strings.Contains(errs, "HTTP 409") {
		t.Fatalf("promote unattested --head-sha: code=%d err=%q, want exit %d HTTP 409", code, errs, exitTickFailed)
	}

	// 4. promote --head-sha with the waived headSHA succeeds against the real hubserver.
	code, out, errs = runCapture(t, "release", "promote",
		"--hub-repo", repoID, "--plan", createdPlan.PlanID, "--head-sha", headSHA, "--note", "ship it", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("promote: code=%d err=%q out=%s", code, errs, out)
	}
	var promDoc releasePromoteDoc
	if err := json.Unmarshal([]byte(out), &promDoc); err != nil {
		t.Fatalf("decode promote: %v\n%s", err, out)
	}
	if promDoc.HeadSHA != headSHA {
		t.Fatalf("promote doc head_sha = %q, want %q", promDoc.HeadSHA, headSHA)
	}
	storedPlan, err := st.GetReleasePlan(ctx, createdPlan.PlanID)
	if err != nil || storedPlan.State != hubstore.ReleasePlanPromoting || storedPlan.RCHeadSHA != headSHA {
		t.Fatalf("stored promoted plan = %+v (err=%v), want promoting at %s", storedPlan, err, headSHA)
	}
}

func TestReleaseGoldenLifecycleAndGates(t *testing.T) {
	dsDir := filepath.Join(t.TempDir(), "release-regression")

	// 1. Scaffold Tier A deterministic task
	code, out, errs := runCapture(t, "release", "golden", "scaffold",
		"--dataset", dsDir, "--bead", "lotan-demo1", "--escaped", "v0.14.7",
		"--tier", "deterministic", "--title", "deterministic smoke", "--components", "cli,release", "--risk", "7", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("scaffold: code=%d err=%q out=%s", code, errs, out)
	}
	sdoc := decode(t, out)
	if sdoc["schema"] != releaseGoldenScaffoldSchema || sdoc["task_id"] != "lotan-demo1" {
		t.Fatalf("scaffold doc=%v", sdoc)
	}

	// 2. Validate dataset offline
	code, out, errs = runCapture(t, "release", "golden", "validate", dsDir, "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("validate: code=%d err=%q out=%s", code, errs, out)
	}
	vdoc := decode(t, out)
	if vdoc["schema"] != releaseGoldenValidateSchema || vdoc["valid"] != true || vdoc["active_tier_a"] != float64(1) {
		t.Fatalf("validate doc=%v", vdoc)
	}

	// 3. Tier A run succeeds offline with zero model calls (no --approve-model-run)
	code, out, _ = runCapture(t, "release", "golden", "run", dsDir, "--tier", "deterministic", "--rc-bin", "/bin/true", "--json")
	if code != exitOK {
		t.Fatalf("tier A run: code=%d out=%s", code, out)
	}
	var rep releasegolden.RunReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("decode tier A run: %v\n%s", err, out)
	}
	if rep.Schema != releasegolden.RunSchema || rep.Tier != "deterministic" || rep.Status != releasegolden.RunStatusPassed || rep.Passed != 1 || rep.CostUSD != 0 {
		t.Fatalf("unexpected tier A report: %+v", rep)
	}

	// 4. Tier B refuses exit 2 without --approve-model-run and never builds runner
	built := false
	origRunner := newBenchRunner
	t.Cleanup(func() { newBenchRunner = origRunner })
	newBenchRunner = func(string, map[string]string, string, bool) evalcore.Runner { built = true; return nil }
	code, _, errs = runCapture(t, "release", "golden", "run", dsDir, "--tier", "agentic")
	if code != exitUsage || !strings.Contains(errs, "--approve-model-run") || built {
		t.Fatalf("tier B refusal: code=%d err=%q built=%v", code, errs, built)
	}

	// 5. Failing Tier A replay fails closed with exit 1
	replayPath := filepath.Join(dsDir, "fixtures", "lotan-demo1", "replay.sh")
	if err := os.WriteFile(replayPath, []byte("#!/usr/bin/env bash\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runCapture(t, "release", "golden", "run", dsDir, "--tier", "deterministic", "--json")
	if code != exitTickFailed {
		t.Fatalf("failing tier A: code=%d want %d, out=%s", code, exitTickFailed, out)
	}

	// 6. Graduate task -> validate shows graduated=1, active_tier_a=0
	code, out, errs = runCapture(t, "release", "golden", "graduate",
		"--dataset", dsDir, "--task", "lotan-demo1", "--test", "internal/cli.TestReleaseGoldenLifecycleAndGates", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("graduate: code=%d err=%q out=%s", code, errs, out)
	}
	gdoc := decode(t, out)
	if gdoc["schema"] != releaseGoldenGraduateSchema || gdoc["status"] != "graduated" {
		t.Fatalf("graduate doc=%v", gdoc)
	}
	code, out, errs = runCapture(t, "release", "golden", "validate", dsDir, "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("post-graduate validate: code=%d err=%q", code, errs)
	}
	vdoc = decode(t, out)
	if vdoc["graduated"] != float64(1) || vdoc["active_tier_a"] != float64(0) {
		t.Fatalf("post-graduate validate doc=%v", vdoc)
	}
}

func TestStatusSurfacesRepoReleasePipelineSource(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, root, ".lotan/adapters/lifecycle.toml", testLifecycleCore)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", `
[release.pipeline]
archetype = "staged-monorepo"
max_rc_cycles = 1
`)
	code, out, errs := statusTiersRun(t, root, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status: code=%d err=%q out=%s", code, errs, out)
	}
	if !strings.Contains(out, "  release [repo]:") || !strings.Contains(out, `"archetype":{"value":"staged-monorepo","source":"repo"}`) {
		t.Fatalf("expected repo-attributed release.pipeline in status output:\n%s", out)
	}
}

func isolateReleaseTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LOTAN_REPO", "")
	t.Setenv("LOTAN_RUN", "")
	t.Setenv("LOTAN_STATE_DIR", "")
	t.Setenv("LOTAN_JOURNAL", "")
	t.Setenv("LOTAN_HUB_LEASE", "")
}

func TestReleaseQualifyResolvesDatasetFromRepoRootAndFailsClosed(t *testing.T) {
	isolateReleaseTestEnv(t)
	dir := initReleaseTestGitRepo(t)
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	// Missing default dataset must fail closed for both layer 1 and layer 2 (no vacuous pass).
	t.Chdir(sub)
	if code, out, errs := runCapture(t, "release", "qualify", "--layer", "1", "--json"); code != exitError || !strings.Contains(errs, "golden dataset") {
		t.Fatalf("missing dataset layer 1: code=%d err=%q out=%s", code, errs, out)
	}
	if code, out, errs := runCapture(t, "release", "qualify", "--layer", "2", "--approve-model-run", "--json"); code != exitError || !strings.Contains(errs, "golden dataset") {
		t.Fatalf("missing dataset layer 2: code=%d err=%q out=%s", code, errs, out)
	}

	// Scaffold a failing Tier A task in repoRoot and run from sub/: must resolve against repoRoot and fail closed.
	code, _, errs := runCapture(t, "release", "golden", "scaffold",
		"--bead", "lotan-abc1", "--escaped", "v0.1.0", "--tier", "deterministic", "--title", "subdir repro")
	if code != exitOK {
		t.Fatalf("scaffold from sub: code=%d err=%q", code, errs)
	}
	replayPath := filepath.Join(dir, ".agents", "benchmarks", "release-regression", "fixtures", "lotan-abc1", "replay.sh")
	if err := os.WriteFile(replayPath, []byte("#!/usr/bin/env bash\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	code, out, errs := runCapture(t, "release", "golden", "validate", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("validate from sub: code=%d err=%q out=%s", code, errs, out)
	}
	if vdoc := decode(t, out); vdoc["valid"] != true || vdoc["active_tier_a"] != float64(1) {
		t.Fatalf("validate from sub doc=%v", vdoc)
	}

	if code, out, _ := runCapture(t, "release", "golden", "run", "--tier", "deterministic", "--json"); code != exitTickFailed {
		t.Fatalf("golden run from sub: code=%d want %d out=%s", code, exitTickFailed, out)
	}

	code, out, _ = runCapture(t, "release", "qualify", "--layer", "1", "--json")
	if code != exitTickFailed {
		t.Fatalf("qualify failing tier A from sub: code=%d want %d out=%s", code, exitTickFailed, out)
	}
	var qdoc releaseQualifyDoc
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode qualify: %v\n%s", err, out)
	}
	if qdoc.Readiness.Verdict != releaseplan.StatusFailed || qdoc.Readiness.Layer1 != releaseplan.StatusFailed || qdoc.Readiness.GoldenTierA != releaseplan.StatusFailed {
		t.Fatalf("unexpected qualify readiness from sub: %+v", qdoc.Readiness)
	}

	// Graduate the only Tier A task: qualify with 0 active tasks must fail closed (never layer1=passed).
	if code, _, errs := runCapture(t, "release", "golden", "graduate",
		"--task", "lotan-abc1", "--test", "internal/cli.TestReleaseQualifyResolvesDatasetFromRepoRootAndFailsClosed"); code != exitOK {
		t.Fatalf("graduate from sub: code=%d err=%q", code, errs)
	}
	code, out, _ = runCapture(t, "release", "qualify", "--layer", "1", "--json")
	if code != exitTickFailed {
		t.Fatalf("qualify empty active tier A: code=%d want %d out=%s", code, exitTickFailed, out)
	}
	qdoc = releaseQualifyDoc{}
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode empty qualify: %v\n%s", err, out)
	}
	if qdoc.Readiness.Verdict != releaseplan.StatusFailed || qdoc.Readiness.Layer1 != releaseplan.StatusFailed || qdoc.Readiness.GoldenTierA != "skipped" {
		t.Fatalf("unexpected empty-tier qualify readiness: %+v", qdoc.Readiness)
	}
}

func TestReleaseSubverbsSurfaceInvalidLifecycleAndApplyDefaults(t *testing.T) {
	isolateReleaseTestEnv(t)
	dir := initReleaseTestGitRepo(t)

	// Without any lifecycle.toml, built-in core defaults must apply (not zero-valued config).
	code, out, errs := runCapture(t, "--repo", dir, "release", "status", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("status defaults: code=%d err=%q out=%s", code, errs, out)
	}
	var sdoc releaseStatusDoc
	if err := json.Unmarshal([]byte(out), &sdoc); err != nil {
		t.Fatalf("decode status defaults: %v\n%s", err, out)
	}
	if sdoc.PipelineConfig == nil || sdoc.PipelineConfig.Archetype.Value != "versioned-artifact" ||
		sdoc.PipelineConfig.MaxRCCycles.Value != 2 || sdoc.PipelineConfig.GoldenDatasetDir.Value != releaseDefaultGoldenDataset {
		t.Fatalf("expected core defaults, got %+v", sdoc.PipelineConfig)
	}

	// Invalid [release.pipeline] in .agents/lifecycle.toml must fail closed (exit 2 naming the key) across subverbs.
	lcPath := filepath.Join(dir, ".agents", "lifecycle.toml")
	if err := os.MkdirAll(filepath.Dir(lcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lcPath, []byte("[release.pipeline]\nmax_rc_cycles = 9\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, argv := range [][]string{
		{"--repo", dir, "release", "plan", "--local", "--base", "main", "--json"},
		{"--repo", dir, "release", "status", "--json"},
		{"--repo", dir, "release", "qualify", "--json"},
		{"--repo", dir, "release", "golden", "validate", "--json"},
	} {
		code, out, errs := runCapture(t, argv...)
		if code != exitError || !strings.Contains(errs, "release.pipeline.max_rc_cycles") {
			t.Fatalf("%v: code=%d err=%q out=%s; want exit 2 naming release.pipeline.max_rc_cycles", argv, code, errs, out)
		}
	}
}

func TestReleasePlanRefusesOptionLikeBaseRef(t *testing.T) {
	isolateReleaseTestEnv(t)
	dir := initReleaseTestGitRepo(t)
	victim := filepath.Join(t.TempDir(), "should-not-exist")

	code, out, errs := runCapture(t, "--repo", dir, "release", "plan", "--local", "--base=--output="+victim, "--json")
	if code != exitError || !strings.Contains(errs, "invalid --base ref") {
		t.Fatalf("option-like --base: code=%d err=%q out=%s", code, errs, out)
	}
	if _, err := os.Stat(victim); !os.IsNotExist(err) {
		t.Fatalf("option-like --base created/touched file %s (err=%v)", victim, err)
	}
}

func TestReleaseQualifyLayer2RequiresQABreakerAndFoldsTierB(t *testing.T) {
	isolateReleaseTestEnv(t)
	dir := initReleaseTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false", "-c", "tag.forceSignAnnotated=false"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// Seed qa-breaker persona + one deterministic golden task (0 active Tier B tasks).
	personaPath := filepath.Join(dir, ".lotan", "personas", "qa-breaker.md")
	if err := os.MkdirAll(filepath.Dir(personaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(personaPath, []byte("# QA Breaker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".lotan/personas/qa-breaker.md")
	git("commit", "-m", "chore: add qa-breaker")
	git("tag", "v0.14.0")

	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("rc change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "README.md")
	git("commit", "-m", "feat: rc change")

	dsDir := filepath.Join(dir, ".agents", "benchmarks", "release-regression")
	code, _, errs := runCapture(t, "--repo", dir, "release", "golden", "scaffold",
		"--dataset", dsDir, "--bead", "lotan-l2det", "--escaped", "v0.14.0",
		"--tier", "deterministic", "--title", "det only")
	if code != exitOK {
		t.Fatalf("scaffold: code=%d err=%q", code, errs)
	}

	t.Setenv("TEST_RC_LLM_KEY", "sk-test-rc")
	tokenFile := filepath.Join(t.TempDir(), "probe.token")
	if err := os.WriteFile(tokenFile, []byte("ephemeral-rc-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origRunner := newBenchRunner
	t.Cleanup(func() { newBenchRunner = origRunner })
	fakeQA := &fakeReleaseQARunner{finalText: "No findings."}
	newBenchRunner = func(string, map[string]string, string, bool) evalcore.Runner { return fakeQA }

	// 1. Missing --rc-endpoint-url refuses fail-closed before invoking runner.
	code, _, errs = runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "2", "--approve-model-run",
		"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "TEST_RC_LLM_KEY",
		"--rc-probe-token-file", tokenFile, "--json")
	if code != exitError || !strings.Contains(errs, "--rc-endpoint-url") || len(fakeQA.calls) != 0 {
		t.Fatalf("missing endpoint: code=%d err=%q calls=%d", code, errs, len(fakeQA.calls))
	}

	// 2. Passing qa-breaker + empty Tier B -> layer2=passed, golden_tier_b=skipped, verdict=passed.
	readinessOut := filepath.Join(t.TempDir(), "readiness.json")
	code, out, errs := runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "2", "--approve-model-run",
		"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "TEST_RC_LLM_KEY",
		"--rc-endpoint-url", "http://127.0.0.1:18080",
		"--rc-probe-token-file", tokenFile,
		"--readiness-out", readinessOut, "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("layer 2 pass: code=%d err=%q out=%s", code, errs, out)
	}
	var qdoc releaseQualifyDoc
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode layer 2 pass: %v\n%s", err, out)
	}
	if qdoc.QA == nil || qdoc.QA.Status != releaseqa.StatusPassed ||
		qdoc.Readiness.Layer2 != releaseplan.StatusPassed ||
		qdoc.Readiness.GoldenTierB != "skipped" ||
		qdoc.Readiness.Verdict != releaseplan.StatusPassed {
		t.Fatalf("unexpected layer 2 pass doc: qa=%+v readiness=%+v", qdoc.QA, qdoc.Readiness)
	}
	if rawOut, err := os.ReadFile(readinessOut); err != nil {
		t.Fatalf("read --readiness-out: %v", err)
	} else if parsed, err := releaseplan.ParseReadiness(rawOut); err != nil || parsed.Layer2 != releaseplan.StatusPassed {
		t.Fatalf("parsed readiness-out = %+v (err=%v)", parsed, err)
	}

	// 3. Failing qa-breaker (must-fix) fails Layer2 and Verdict even when Tier B is skipped.
	fakeQA.finalText = "```json\n{\"findings\":[{\"id\":\"qa-rc-bug\",\"severity\":\"must-fix\",\"location\":\"/healthz\",\"invariant\":\"200\",\"repro\":\"curl\",\"observed\":\"500\",\"expected\":\"200\"}]}\n```"
	code, out, _ = runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "2", "--approve-model-run",
		"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "TEST_RC_LLM_KEY",
		"--rc-endpoint-url", "http://127.0.0.1:18080",
		"--rc-probe-token-file", tokenFile, "--json")
	if code != exitTickFailed {
		t.Fatalf("layer 2 must-fix: code=%d want %d out=%s", code, exitTickFailed, out)
	}
	qdoc = releaseQualifyDoc{}
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode layer 2 fail: %v\n%s", err, out)
	}
	if qdoc.QA == nil || qdoc.QA.Status != releaseqa.StatusFailed ||
		qdoc.Readiness.Layer2 != releaseplan.StatusFailed ||
		qdoc.Readiness.Verdict != releaseplan.StatusFailed {
		t.Fatalf("unexpected layer 2 fail doc: qa=%+v readiness=%+v", qdoc.QA, qdoc.Readiness)
	}

	// 4. Standalone `release golden run --tier agentic` exits 0 with status=skipped on empty Tier B selection.
	code, out, errs = runCapture(t, "--repo", dir, "release", "golden", "run",
		"--tier", "agentic", "--approve-model-run",
		"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "TEST_RC_LLM_KEY", "--json")
	if code != exitOK || errs != "" {
		t.Fatalf("standalone golden tier B skipped: code=%d err=%q out=%s", code, errs, out)
	}
	if gdoc := decode(t, out); gdoc["status"] != "skipped" {
		t.Fatalf("standalone golden tier B status = %v, want skipped (doc=%v)", gdoc["status"], gdoc)
	}

	// 5. Passing qa-breaker + failing Tier B -> layer2=failed, golden_tier_b=failed, verdict=failed, exitTickFailed.
	headCmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	headBytes, err := headCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	headSHA := strings.TrimSpace(string(headBytes))
	code, _, errs = runCapture(t, "--repo", dir, "release", "golden", "scaffold",
		"--dataset", dsDir, "--bead", "lotan-l2ag", "--commit", headSHA, "--escaped", "v0.14.0",
		"--tier", "agentic", "--title", "agentic fail")
	if code != exitOK {
		t.Fatalf("scaffold tier B: code=%d err=%q", code, errs)
	}
	fakeQA.finalText = "No findings."
	code, out, _ = runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "2", "--approve-model-run",
		"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "TEST_RC_LLM_KEY",
		"--rc-endpoint-url", "http://127.0.0.1:18080",
		"--rc-probe-token-file", tokenFile, "--json")
	if code != exitTickFailed {
		t.Fatalf("layer 2 tier B fail: code=%d want %d out=%s", code, exitTickFailed, out)
	}
	qdoc = releaseQualifyDoc{}
	if err := json.Unmarshal([]byte(out), &qdoc); err != nil {
		t.Fatalf("decode layer 2 tier B fail: %v\n%s", err, out)
	}
	if qdoc.QA == nil || qdoc.QA.Status != releaseqa.StatusPassed ||
		qdoc.Readiness.GoldenTierB != releaseplan.StatusFailed ||
		qdoc.Readiness.Layer2 != releaseplan.StatusFailed ||
		qdoc.Readiness.Verdict != releaseplan.StatusFailed {
		t.Fatalf("unexpected layer 2 tier B fail doc: qa=%+v readiness=%+v", qdoc.QA, qdoc.Readiness)
	}
}

func TestReleaseQualifyLayerAllValidatesLayer2BeforeLayer1(t *testing.T) {
	isolateReleaseTestEnv(t)
	dir := initReleaseTestGitRepo(t)
	dsDir := filepath.Join(dir, ".agents", "benchmarks", "release-regression")
	code, _, errs := runCapture(t, "--repo", dir, "release", "golden", "scaffold",
		"--dataset", dsDir, "--bead", "lotan-l1guard", "--escaped", "v0.14.0",
		"--tier", "deterministic", "--title", "sentinel replay")
	if code != exitOK {
		t.Fatalf("scaffold: code=%d err=%q", code, errs)
	}
	sentinel := filepath.Join(t.TempDir(), "tier-a-ran")
	replayPath := filepath.Join(dsDir, "fixtures", "lotan-l1guard", "replay.sh")
	if err := os.WriteFile(replayPath, []byte("#!/usr/bin/env bash\ntouch '"+sentinel+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Missing --rc-endpoint-url with --layer all must refuse before executing Layer 1.
	code, _, errs = runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "all", "--approve-model-run", "--rc-probe-token", "tok", "--json")
	if code != exitError || !strings.Contains(errs, "--rc-endpoint-url") {
		t.Fatalf("layer all missing endpoint: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("Layer 1 ran despite missing Layer 2 endpoint (sentinel exists)")
	}

	// --timeout over 15m cap must refuse before executing Layer 1.
	code, _, errs = runCapture(t, "--repo", dir, "release", "qualify",
		"--layer", "all", "--approve-model-run",
		"--rc-endpoint-url", "http://127.0.0.1:18080", "--rc-probe-token", "tok",
		"--timeout", "16m", "--json")
	if code != exitError || !strings.Contains(errs, "--timeout") {
		t.Fatalf("layer all over-cap timeout: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("Layer 1 ran despite over-cap --timeout (sentinel exists)")
	}

	// Unset --api-key-env, bad --model, unknown --model-tier, and bad --base must
	// also refuse before Layer 1 executes.
	t.Setenv("LOTAN_TEST_L2_KEY", "test-key")
	earlyCases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unset api-key-env",
			args:    []string{"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "LOTAN_UNSET_KEY_XYZ"},
			wantErr: "LOTAN_UNSET_KEY_XYZ",
		},
		{
			name:    "bad model route",
			args:    []string{"--model", "not-a-route", "--api-key-env", "LOTAN_TEST_L2_KEY"},
			wantErr: "not-a-route",
		},
		{
			name:    "unknown model tier",
			args:    []string{"--model-tier", "bogus-tier", "--api-key-env", "LOTAN_TEST_L2_KEY"},
			wantErr: "bogus-tier",
		},
		{
			name:    "bad base ref",
			args:    []string{"--model", "anthropic/claude-sonnet-5-5", "--api-key-env", "LOTAN_TEST_L2_KEY", "--base", "no-such-ref-xyz"},
			wantErr: "no-such-ref-xyz",
		},
		{
			name:    "unpriced model under cost cap",
			args:    []string{"--model", "anthropic/no-such-model-zz", "--api-key-env", "LOTAN_TEST_L2_KEY"},
			wantErr: "unpriced",
		},
	}
	for _, tc := range earlyCases {
		argv := append([]string{"--repo", dir, "release", "qualify",
			"--layer", "all", "--approve-model-run",
			"--rc-endpoint-url", "http://127.0.0.1:18080", "--rc-probe-token", "tok", "--json"}, tc.args...)
		code, _, errs = runCapture(t, argv...)
		if code != exitError || !strings.Contains(errs, tc.wantErr) {
			t.Fatalf("%s: code=%d err=%q, want exitError containing %q", tc.name, code, errs, tc.wantErr)
		}
		if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
			t.Fatalf("%s: Layer 1 ran despite invalid Layer 2 admission (sentinel exists)", tc.name)
		}
	}
}
