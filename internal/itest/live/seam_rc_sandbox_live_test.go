//go:build integration_live

package itestlive_test

// IT-LIVE-05: Tier-2 Ephemeral Real-Stack RC Sandbox qualification journey.
// Verifies the real-stack RC qualification seam against live Postgres
// (LOTAN_TEST_POSTGRES_DSN), a real Dolt SQL server + bd, the compiled RC
// lotan and lotan-server binaries, CLI user-asset self-check, and structured
// lotan.release.readiness/v1 attestation persistence. Skips cleanly when any
// required live dependency is absent locally, and fails closed under
// LOTAN_ITEST_LIVE_STRICT=1.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/releaseplan"
)

func TestITLiveRCSandboxQualification(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-05",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 Ephemeral Real-Stack RC Sandbox qualification journey",
		},
		MaxDuration: 3 * time.Minute,
	})

	baseDSN := os.Getenv(envPostgresDSN)
	if baseDSN == "" {
		missing(t, "%s is not set (a postgres:// URL the RC sandbox journey may create a scratch schema in)", envPostgresDSN)
	}
	needTool(t, "dolt", "RC sandbox Dolt tracker", "version")
	needTool(t, "bd", "RC sandbox bd CLI", "version")
	dsn := scratchSchema(t, baseDSN)

	e := NewEnv(t)
	e.UseContext(ctx)
	e.InitRepo()

	// Verify bd version when strict (nightly_tests.yml pins bd v1.3.4).
	bdVer := e.Must(e.Root, "bd", "version")
	if strict() && !strings.Contains(bdVer, "1.3.4") {
		t.Fatalf("bd version = %q, want pinned v1.3.4 under %s=1", bdVer, envStrict)
	}

	// 1. Real Dolt + bd tracker: epic, child, and caused-by dependency edge.
	doltPort := startDolt(t, e)
	e.Git("remote", "add", "hub", "git@example.com:"+liveRepoName+".git")
	e.Must(e.Repo, "bd", "init", "--server", "--external",
		"--server-host", "127.0.0.1", "--server-port", strconv.Itoa(doltPort),
		"--prefix", "app", "--non-interactive", "--skip-agents", "--skip-hooks", "--quiet")

	createBead := func(args ...string) string {
		t.Helper()
		out := e.Must(e.Repo, "bd", append([]string{"create"}, append(args, "--json")...)...)
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out), &created); err != nil || created.ID == "" {
			t.Fatalf("bd create %v = %s (%v), want bead id", args, out, err)
		}
		return created.ID
	}
	epicID := createBead("RC sandbox epic", "-t", "epic", "-p", "1")
	_ = createBead("RC sandbox child", "-p", "1", "--parent", epicID)
	bugID := createBead("RC sandbox caused-by bug", "-t", "bug", "-p", "1")
	e.Must(e.Repo, "bd", "dep", "add", bugID, epicID, "--type", "caused-by")
	bugShow := e.Must(e.Repo, "bd", "show", bugID, "--json")
	if !strings.Contains(bugShow, epicID) || !strings.Contains(bugShow, "caused-by") {
		t.Fatalf("bd show %s --json missing caused-by -> %s:\n%s", bugID, epicID, bugShow)
	}

	// 2. Forward Postgres migration & RC lotan-server startup on live Postgres.
	reposPath := filepath.Join(e.Root, "repos.toml")
	writeFile(t, reposPath, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		liveRepoName, doltPort), 0o600)
	srv := e.StartServer(filepath.Join(e.Root, "hub-rc"), dsn, "--repos-config", reposPath)
	WaitFor(t, doltWait, "RC lotan-server to list "+liveRepoName, func() bool {
		code, body := srv.Call(t, http.MethodGet, "/api/v1/repos", nil)
		return code == http.StatusOK && strings.Contains(string(body), liveRepoName)
	})

	// Confirm Postgres schema_migrations has contiguous, duplicate-free versions reaching >= 9.
	rawDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open raw postgres: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	var maxVer, totalRows, distinctRows int
	if err := rawDB.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*), COUNT(DISTINCT version) FROM schema_migrations`).Scan(&maxVer, &totalRows, &distinctRows); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if maxVer < 9 || totalRows != distinctRows {
		t.Fatalf("schema_migrations max=%d rows=%d distinct=%d; want max>=9 and no duplicates", maxVer, totalRows, distinctRows)
	}

	// 3. CLI upgrade self-check in private HOME.
	e.Must(e.Repo, bins.Lotan, "update", "--assets-only", "--user")
	e.Must(e.Repo, bins.Lotan, "verify", "--user")
	statusOut := e.Must(e.Repo, bins.Lotan, "--json", "status")
	if !json.Valid([]byte(statusOut)) {
		t.Fatalf("lotan --json status emitted invalid JSON:\n%s", statusOut)
	}
	cfgOut := e.Must(e.Repo, bins.Lotan, "--json", "config")
	if !json.Valid([]byte(cfgOut)) {
		t.Fatalf("lotan --json config emitted invalid JSON:\n%s", cfgOut)
	}

	// 4. Structured lotan.release.readiness/v1 attestation persisted on Postgres RC server.
	headSHA := e.Git("rev-parse", "HEAD")
	rcTag := "v0.19.0-rc.1." + headSHA[:7]
	att := releaseplan.Readiness{
		Schema:           releaseplan.ReadinessSchemaV1,
		HeadSHA:          headSHA,
		RCTag:            rcTag,
		Cycle:            1,
		Verdict:          hubstore.ReleaseQualPassed,
		Layer1:           hubstore.ReleaseCheckPassed,
		Layer1DurationMS: 5000,
		Layer2:           hubstore.ReleaseCheckSkipped,
		Staging:          hubstore.ReleaseCheckSkipped,
		GoldenTierA:      hubstore.ReleaseCheckPassed,
		GoldenTierB:      hubstore.ReleaseCheckSkipped,
	}
	attBytes, err := json.Marshal(att)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := releaseplan.ParseReadiness(attBytes); err != nil {
		t.Fatalf("ParseReadiness: %v", err)
	}
	code, body := srv.Call(t, http.MethodPost, liveRepoPath+"/release-qualifications", map[string]any{
		"headSha":     headSHA,
		"rcTag":       rcTag,
		"cycle":       1,
		"attestation": json.RawMessage(attBytes),
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /release-qualifications = %d %s, want 201", code, body)
	}
	code, body = srv.Call(t, http.MethodGet, liveRepoPath+"/release-qualifications?head_sha="+headSHA, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /release-qualifications = %d %s, want 200", code, body)
	}
	var listed struct {
		Qualifications []struct {
			HeadSHA string          `json:"headSha"`
			Status  string          `json:"status"`
			Att     json.RawMessage `json:"attestation"`
		} `json:"qualifications"`
	}
	if err := json.Unmarshal(body, &listed); err != nil || len(listed.Qualifications) != 1 ||
		listed.Qualifications[0].Status != hubstore.ReleaseQualPassed ||
		listed.Qualifications[0].HeadSHA != headSHA {
		t.Fatalf("GET /release-qualifications = %s (%v), want 1 passed qualification for %s", body, err, headSHA)
	}
	parsed, err := releaseplan.ParseReadiness(listed.Qualifications[0].Att)
	if err != nil || parsed.Schema != releaseplan.ReadinessSchemaV1 || parsed.HeadSHA != headSHA {
		t.Fatalf("persisted attestation = %+v (%v), want valid %s for %s", parsed, err, releaseplan.ReadinessSchemaV1, headSHA)
	}
}
