//go:build integration_live

package itestlive_test

// IT-LIVE-05: Tier-2 Ephemeral Real-Stack RC Sandbox qualification journey.
// Verifies the real-stack RC qualification seam against live Postgres
// (LOTAN_TEST_POSTGRES_DSN), a real Dolt SQL server + bd, and the compiled RC
// lotan and lotan-server binaries: forward Postgres schema upgrade from v(N-1)
// to the RC schema with pre-upgrade data preserved, the database rollback
// (v(N-1)'s migrations a no-op on the RC schema, its row kept when the RC
// starts again), a lotan-server-driven
// caused-by bead write persisted in real Dolt, and `lotan release qualify
// --layer 1 --post` producing and persisting a structured
// lotan.release.readiness/v1 attestation read back from Postgres. Skips cleanly
// when any required live dependency is absent locally, and fails closed under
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

	// 1. Seed live Postgres at schema v(N-1) with pre-upgrade data before starting the RC server.
	// Registered versions may have gaps: v(N-1) is the next-lower registered version.
	versions := hubstore.SchemaVersions()
	if len(versions) < 2 {
		t.Fatalf("hubstore.SchemaVersions() = %v, want >= 2 versions", versions)
	}
	latestVer, prevVer := versions[len(versions)-1], versions[len(versions)-2]
	if got := hubstore.LatestSchemaVersion(); got != latestVer {
		t.Fatalf("hubstore.LatestSchemaVersion() = %d, want %d (highest of %v)", got, latestVer, versions)
	}
	prevRows, latestRows := len(versions)-1, len(versions)
	if err := hubstore.MigrateTo(ctx, hubstore.Config{Driver: hubstore.DriverPostgres, DSN: dsn}, prevVer); err != nil {
		t.Fatalf("seed postgres schema at v%d: %v", prevVer, err)
	}
	rawDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open raw postgres: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	var seededMax, seededRows int
	if err := rawDB.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*) FROM schema_migrations`).Scan(&seededMax, &seededRows); err != nil {
		t.Fatalf("query seeded schema_migrations: %v", err)
	}
	if seededMax != prevVer || seededRows != prevRows {
		t.Fatalf("seeded schema_migrations max=%d rows=%d; want v%d (%d rows)", seededMax, seededRows, prevVer, prevRows)
	}
	const wantFlowJSON = `{"preserved":true}`
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO hub_flow_state (flow_name, state_key, schema_version, state_json, updated_at) VALUES ($1, $2, 1, $3, $4)`,
		"rc-upgrade", "pre-migration", wantFlowJSON, "2026-12-22T00:00:00Z"); err != nil {
		t.Fatalf("seed pre-upgrade hub_flow_state row: %v", err)
	}

	// 2. Start real Dolt + RC lotan-server on the v(N-1) Postgres schema and verify forward upgrade + data preservation.
	doltPort := startDolt(t, e)
	e.Git("remote", "add", "hub", "git@example.com:"+liveRepoName+".git")
	e.Must(e.Repo, "bd", "init", "--server", "--external",
		"--server-host", "127.0.0.1", "--server-port", strconv.Itoa(doltPort),
		"--prefix", "app", "--non-interactive", "--skip-agents", "--skip-hooks", "--quiet")

	epicOut := e.Must(e.Repo, "bd", "create", "RC sandbox epic", "-t", "epic", "-p", "1", "--json")
	var epicCreated struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(epicOut), &epicCreated); err != nil || epicCreated.ID == "" {
		t.Fatalf("bd create epic = %s (%v), want bead id", epicOut, err)
	}

	reposPath := filepath.Join(e.Root, "repos.toml")
	writeFile(t, reposPath, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = %d\ndolt_database = \"app\"\n",
		liveRepoName, doltPort), 0o600)
	// dolt sql-server's only account is root, without a password.
	e.Setenv("LOTAN_SERVER_DOLT_USER", "root")
	// The qualification route needs [release_pipeline], which needs a forge:
	// a token forge on a closed loopback port, never called by this journey.
	forgeToken := filepath.Join(e.Root, "forge.token")
	writeFile(t, forgeToken, "itest-forge-token\n", 0o600)
	supCfg := filepath.Join(e.Root, "supervisor.toml")
	writeFile(t, supCfg, "[release_pipeline]\nenabled = true\n", 0o600)
	serverArgs := []string{"--repos-config", reposPath, "--supervisor-config", supCfg,
		"--forge-api-url", "http://127.0.0.1:1", "--forge-token-file", forgeToken, "--forge-host", "github.com"}
	srv := e.StartServer(filepath.Join(e.Root, "hub-rc"), dsn, serverArgs...)
	WaitFor(t, doltWait, "RC lotan-server to list "+liveRepoName, func() bool {
		code, body := srv.Call(t, http.MethodGet, "/api/v1/repos", nil)
		return code == http.StatusOK && strings.Contains(string(body), liveRepoName)
	})

	var maxVer, totalRows, distinctRows int
	if err := rawDB.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*), COUNT(DISTINCT version) FROM schema_migrations`).Scan(&maxVer, &totalRows, &distinctRows); err != nil {
		t.Fatalf("query upgraded schema_migrations: %v", err)
	}
	if maxVer != latestVer || totalRows != latestRows || distinctRows != latestRows {
		t.Fatalf("upgraded schema_migrations max=%d rows=%d distinct=%d; want v%d with %d unique rows", maxVer, totalRows, distinctRows, latestVer, latestRows)
	}
	upgradedRows := totalRows
	var preservedJSON string
	if err := rawDB.QueryRowContext(ctx,
		`SELECT state_json FROM hub_flow_state WHERE flow_name = $1 AND state_key = $2`,
		"rc-upgrade", "pre-migration").Scan(&preservedJSON); err != nil || preservedJSON != wantFlowJSON {
		t.Fatalf("pre-upgrade hub_flow_state row = %q (%v), want %q preserved across v%d->v%d migration", preservedJSON, err, wantFlowJSON, prevVer, latestVer)
	}

	// 2b. The database rollback: v(N-1)'s migration runner on the RC schema is
	// a no-op, v(N-1) writes a row there, and the RC server starts on it again
	// with every row kept and no migration repeated. The RC sandbox's
	// pg_downgrade stage runs the same with the real v(N-1) binary.
	srv.Stop()
	if err := hubstore.MigrateTo(ctx, hubstore.Config{Driver: hubstore.DriverPostgres, DSN: dsn}, prevVer); err != nil {
		t.Fatalf("v%d migrations on the v%d schema: %v", prevVer, latestVer, err)
	}
	const rolledBackJSON = `{"written_by":"v(N-1)"}`
	if _, err := rawDB.ExecContext(ctx,
		`INSERT INTO hub_flow_state (flow_name, state_key, schema_version, state_json, updated_at) VALUES ($1, $2, 1, $3, $4)`,
		"rc-upgrade", "rolled-back", rolledBackJSON, "2026-12-22T00:05:00Z"); err != nil {
		t.Fatalf("v(N-1) write on the RC schema: %v", err)
	}
	srv = e.StartServer(filepath.Join(e.Root, "hub-rc"), dsn, serverArgs...)
	WaitFor(t, doltWait, "the restarted RC lotan-server to list "+liveRepoName, func() bool {
		code, body := srv.Call(t, http.MethodGet, "/api/v1/repos", nil)
		return code == http.StatusOK && strings.Contains(string(body), liveRepoName)
	})
	if err := rawDB.QueryRowContext(ctx, `SELECT MAX(version), COUNT(*), COUNT(DISTINCT version) FROM schema_migrations`).Scan(&maxVer, &totalRows, &distinctRows); err != nil {
		t.Fatalf("query schema_migrations after the rollback: %v", err)
	}
	if maxVer != latestVer || totalRows != upgradedRows || distinctRows != upgradedRows {
		t.Fatalf("schema_migrations after v%d and the RC again: max=%d rows=%d distinct=%d; want v%d with the %d migrations recorded once each", prevVer, maxVer, totalRows, distinctRows, latestVer, upgradedRows)
	}
	for key, want := range map[string]string{"pre-migration": wantFlowJSON, "rolled-back": rolledBackJSON} {
		var got string
		if err := rawDB.QueryRowContext(ctx, `SELECT state_json FROM hub_flow_state WHERE flow_name = $1 AND state_key = $2`, "rc-upgrade", key).Scan(&got); err != nil || got != want {
			t.Fatalf("hub_flow_state %s after the rollback and restart = %q (%v), want %q", key, got, err, want)
		}
	}

	// 3. Drive a caused-by bead write through RC lotan-server and assert it in real Dolt.
	prio := 1
	code, body := srv.Call(t, http.MethodPost, liveRepoPath+"/beads", map[string]any{
		"title":     "RC sandbox caused-by bug",
		"issueType": "bug",
		"priority":  &prio,
		"causedBy":  []string{epicCreated.ID},
	})
	if code != http.StatusCreated {
		t.Fatalf("POST /beads with causedBy = %d %s, want 201", code, body)
	}
	var beadResp struct {
		Bead struct {
			ID string `json:"id"`
		} `json:"bead"`
	}
	if err := json.Unmarshal(body, &beadResp); err != nil || beadResp.Bead.ID == "" {
		t.Fatalf("POST /beads decode %s (%v), want created bead id", body, err)
	}
	bugShow := e.Must(e.Repo, "bd", "show", beadResp.Bead.ID, "--json")
	if !strings.Contains(bugShow, epicCreated.ID) || !strings.Contains(bugShow, "caused-by") {
		t.Fatalf("bd show %s --json missing caused-by -> %s:\n%s", beadResp.Bead.ID, epicCreated.ID, bugShow)
	}

	// 4. Produce and post lotan.release.readiness/v1 via compiled RC `lotan release qualify --layer 1 --post`,
	//    then assert the persisted qualification round-trips through Postgres.
	tokenPath := filepath.Join(e.Home, ".lotan", "admin.token")
	writeFile(t, tokenPath, srv.Token+"\n", 0o600)
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), fmt.Sprintf(
		"[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\n",
		srv.Addr, tokenPath,
	), 0o600)

	datasetDir := filepath.Join(e.Repo, ".agents", "benchmarks", "release-regression")
	writeFile(t, filepath.Join(datasetDir, "bench.toml"), `schema_version = 1
dataset_id = "itest-live-release-regression"
dataset_version = "2026.12.1"
kind = "release-regression"
default_repeats = 1
default_judge_model = "anthropic/claude-sonnet-5-6"

[guardrails]
max_usd_delta_pct = 25.0
max_token_tax_pct = 30.0
min_cache_hit_ratio = 0.25
min_pass_pow_k_delta = 0.0
max_sign_test_p = 0.10
`, 0o644)
	e.Must(e.Repo, bins.Lotan, "release", "golden", "scaffold",
		"--dataset", datasetDir,
		"--bead", "app-rc1",
		"--escaped", "v0.18.0",
		"--tier", "deterministic",
		"--title", "verify RC binary version",
		"--components", "cli",
		"--risk", "7")
	writeFile(t, filepath.Join(datasetDir, "fixtures", "app-rc1", "replay.sh"),
		"#!/bin/sh\nset -eu\n\"$LOTAN_RC_BIN\" --version >/dev/null\n", 0o755)

	headSHA := e.Git("rev-parse", "HEAD")
	rcTag := "v0.19.0-rc.1." + headSHA[:7]
	qualOut := e.Must(e.Repo, bins.Lotan, "release", "qualify",
		"--layer", "1",
		"--post",
		"--hub-repo", liveRepoName,
		"--rc-tag", rcTag,
		"--rc-bin", bins.Lotan,
		"--rc-server-bin", bins.Server,
		"--dataset", datasetDir,
		"--json")
	var qualDoc struct {
		Schema    string                `json:"schema"`
		Posted    bool                  `json:"posted"`
		Readiness releaseplan.Readiness `json:"readiness"`
	}
	if err := json.Unmarshal([]byte(qualOut), &qualDoc); err != nil ||
		qualDoc.Schema != "lotan.release.qualify/v1" || !qualDoc.Posted ||
		qualDoc.Readiness.Schema != releaseplan.ReadinessSchemaV1 ||
		qualDoc.Readiness.Verdict != hubstore.ReleaseQualPassed ||
		qualDoc.Readiness.HeadSHA != headSHA ||
		qualDoc.Readiness.RCTag != rcTag {
		t.Fatalf("lotan release qualify --layer 1 --post = %s (%v), want posted passed readiness for %s/%s", qualOut, err, headSHA, rcTag)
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
	if err != nil || parsed.Schema != releaseplan.ReadinessSchemaV1 || parsed.HeadSHA != headSHA || parsed.RCTag != rcTag {
		t.Fatalf("persisted attestation = %+v (%v), want valid %s for %s/%s", parsed, err, releaseplan.ReadinessSchemaV1, headSHA, rcTag)
	}
}
