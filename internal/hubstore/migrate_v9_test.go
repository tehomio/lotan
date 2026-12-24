package hubstore

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestMigrateV8ToV9PreservesDataAndAddsReleasePipeline upgrades a SQLite store
// frozen at schema v8 holding a repository, its release train and a lease with
// a saved worker report, checks every row survives unchanged, that the v9
// release pipeline tables work through the public methods, and that
// reopening the upgraded store keeps both.
func TestMigrateV8ToV9PreservesDataAndAddsReleasePipeline(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 8 {
			continue
		}
		if err := applyMigration(ctx, db, dialect{}, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at) VALUES ('o/old', 'h', 3306, 'd', ?)`,
		`INSERT INTO hub_release_train (hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at)
VALUES ('o/old', 'patch-only', 'v2.0.0', 0, 1, 'soak failure', '', 'ops', ?)`,
	} {
		if _, err := db.ExecContext(ctx, stmt, formatTime(t0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_leases (lease_id, hub_repo_id, bead_id, worker_client_id, worker_session_id,
  fencing_token, state, claimed_at, expires_at, updated_at, report_outcome, report_detail)
VALUES ('L1', 'o/old', 'b1', 'w', 's', 3, 'completing', ?, ?, ?, 'parked', 'needs a human')`,
		formatTime(t0), formatTime(t0.Add(time.Hour)), formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_release_plans`); err == nil {
		t.Fatal("v8 store already has hub_release_plans")
	}
	_ = db.Close()

	wantTrain := ReleaseTrain{HubRepoID: "o/old", Mode: ModePatchOnly, LastMajorTag: "v2.0.0", ReleaseHold: true,
		HoldReason: "soak failure", UpdatedBy: "ops", UpdatedAt: t0}
	for i := 0; i < 2; i++ { // upgrade and use the v9 tables, then reopen
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if got, err := s.GetReleaseTrain(ctx, "o/old"); err != nil || !reflect.DeepEqual(got, wantTrain) {
			t.Fatalf("open #%d: release train = %+v, %v; want %+v", i, got, err, wantTrain)
		}
		l, err := s.GetLease(ctx, "L1")
		if err != nil || l.State != LeaseCompleting || l.FencingToken != 3 || l.ReportOutcome != "parked" || l.ReportDetail != "needs a human" {
			t.Fatalf("open #%d: lease = %+v, %v", i, l, err)
		}
		if i == 0 {
			if _, err := s.PutReleasePlan(ctx, ReleasePlan{
				PlanID: "p1", HubRepoID: "o/old", Archetype: ReleaseArchetypeVersionedArtifact, TrainKind: ReleaseTrainKindSolo,
				State: ReleasePlanActive, RCHeadSHA: "abc", CreatedAt: t0, UpdatedAt: t0,
			}); err != nil {
				t.Fatalf("hub_release_plans unusable after upgrade: %v", err)
			}
			if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
				QualID: "q1", HubRepoID: "o/old", PlanID: "p1", HeadSHA: "abc", Cycle: 1, Status: ReleaseQualPassed, StartedAt: t0, UpdatedAt: t0,
			}); err != nil {
				t.Fatalf("hub_release_qualifications unusable after upgrade: %v", err)
			}
			if _, err := s.UpsertReleasePromotion(ctx, ReleasePromotion{
				PromoID: "r1", HubRepoID: "o/old", PlanID: "p1", ReleaseTag: "v2.1.0", CommitSHA: "abc",
				Ring: ReleaseRing1ProdSoak, Status: ReleasePromoSoaking, StartedAt: t0, UpdatedAt: t0,
			}); err != nil {
				t.Fatalf("hub_release_promotions unusable after upgrade: %v", err)
			}
		} else {
			if p, err := s.GetReleasePlan(ctx, "p1"); err != nil || p.State != ReleasePlanActive || p.MaxRCCycles != 2 {
				t.Fatalf("reopened plan = %+v, %v", p, err)
			}
			if q, err := s.GetReleaseQualification(ctx, "q1"); err != nil || q.Status != ReleaseQualPassed {
				t.Fatalf("reopened qualification = %+v, %v", q, err)
			}
			if p, err := s.GetReleasePromotion(ctx, "r1"); err != nil || p.Status != ReleasePromoSoaking {
				t.Fatalf("reopened promotion = %+v, %v", p, err)
			}
		}
		_ = s.Close()
	}
}
