package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func secFinding(repo, fp, kind, source, sev string) SecurityFinding {
	return SecurityFinding{HubRepoID: repo, Fingerprint: fp, Kind: kind, Source: source, Severity: sev,
		Title: "advisory " + fp, FirstSeenAt: t0, LastSeenAt: t0}
}

func testSecurityFindings(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "x/y")

	first, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "fp-a", "cve", "dependabot", "high"))
	if err != nil {
		t.Fatal(err)
	}
	if first.OccurrenceCount != 1 || first.Status != "open" {
		t.Fatalf("new finding = %+v", first)
	}
	later := t0.Add(time.Hour)
	again := secFinding("o/r", "fp-a", "cve", "dependabot", "high")
	again.LastSeenAt = later
	dup, err := s.UpsertSecurityFinding(ctx, again)
	if err != nil {
		t.Fatal(err)
	}
	if dup.FindingID != first.FindingID || dup.OccurrenceCount != 2 || !dup.LastSeenAt.Equal(later) || !dup.FirstSeenAt.Equal(t0) {
		t.Fatalf("dedupe = %+v, want same id, count 2, last_seen %v", dup, later)
	}

	if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "fp-b", "secret_leak", "gitleaks", "critical")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityFinding(ctx, secFinding("x/y", "fp-a", "cve", "dependabot", "high")); err != nil {
		t.Fatal(err)
	}

	byID, err := s.GetSecurityFinding(ctx, "o/r", first.FindingID)
	if err != nil || byID.Fingerprint != "fp-a" || byID.OccurrenceCount != 2 {
		t.Fatalf("GetSecurityFinding = %+v, %v", byID, err)
	}
	byFp, err := s.GetSecurityFindingByFingerprint(ctx, "o/r", "fp-a")
	if err != nil || byFp.FindingID != first.FindingID {
		t.Fatalf("GetSecurityFindingByFingerprint = %+v, %v", byFp, err)
	}
	if _, err := s.GetSecurityFinding(ctx, "x/y", first.FindingID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-repo get = %v, want ErrNotFound", err)
	}

	all, err := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r"})
	if err != nil || len(all) != 2 {
		t.Fatalf("list o/r = %d, %v", len(all), err)
	}
	if all[0].Fingerprint != "fp-a" {
		t.Fatalf("most recently seen first: got %q first", all[0].Fingerprint)
	}
	leaks, err := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r", Kind: "secret_leak"})
	if err != nil || len(leaks) != 1 || leaks[0].Fingerprint != "fp-b" {
		t.Fatalf("kind filter = %+v, %v", leaks, err)
	}
	highs, err := s.ListSecurityFindings(ctx, SecurityFindingFilter{Severity: "high"})
	if err != nil || len(highs) != 2 {
		t.Fatalf("severity filter across repos = %d, %v", len(highs), err)
	}

	if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "fp-c", "cve", "dependabot", "severe")); err == nil {
		t.Fatal("invalid severity accepted")
	}
	if n, _ := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r"}); len(n) != 2 {
		t.Fatalf("invalid write persisted: %d rows", len(n))
	}
}

func testSecurityReconcile(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	for _, fp := range []string{"keep", "gone"} {
		if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", fp, "cve", "dependabot", "high")); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.MarkMissingSourceFindingsFixed(ctx, "o/r", "cve", "dependabot", []string{"keep"}, t0.Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("MarkMissing = %d, %v; want 1", n, err)
	}
	gone, _ := s.GetSecurityFindingByFingerprint(ctx, "o/r", "gone")
	if gone.Status != "fixed" || gone.ResolvedAt == nil {
		t.Fatalf("gone = %+v, want fixed with resolved_at", gone)
	}
	kept, _ := s.GetSecurityFindingByFingerprint(ctx, "o/r", "keep")
	if kept.Status != "open" {
		t.Fatalf("kept = %+v, want open", kept)
	}
	if n, _ := s.MarkMissingSourceFindingsFixed(ctx, "o/r", "cve", "dependabot", []string{"keep"}, t0.Add(2*time.Hour)); n != 0 {
		t.Fatalf("second reconcile changed %d rows, want 0", n)
	}
	// A fixed finding that the source reports again is reopened.
	if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "gone", "cve", "dependabot", "high")); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.GetSecurityFindingByFingerprint(ctx, "o/r", "gone"); g.Status != "open" || g.ResolvedAt != nil {
		t.Fatalf("reappeared = %+v, want open and unresolved", g)
	}
}

func testSecurityRotationsAudits(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	rot := func(id string, started time.Time, status string) SecurityRotation {
		return SecurityRotation{RotationID: id, HubRepoID: "o/r", RuleName: "db-pass", TriggerKind: "manual",
			Backend: "vault_kv_v2", TargetRef: "kv/app", Status: status, StartedAt: started}
	}
	if _, err := s.UpsertSecurityRotation(ctx, rot("r1", t0, "failed")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityRotation(ctx, rot("r2", t0.Add(time.Hour), "succeeded")); err != nil {
		t.Fatal(err)
	}
	last, err := s.LastSecurityRotationForRule(ctx, "o/r", "db-pass")
	if err != nil || last.RotationID != "r2" {
		t.Fatalf("last for rule = %+v, %v; want r2", last, err)
	}
	if _, err := s.LastSecurityRotationForRule(ctx, "o/r", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown rule = %v, want ErrNotFound", err)
	}
	pass := true
	r1 := rot("r1", t0, "succeeded")
	r1.VerifyPassed = &pass
	r1.CompletedAt = ptr(t0.Add(time.Minute))
	if _, err := s.UpsertSecurityRotation(ctx, r1); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSecurityRotation(ctx, "o/r", "r1")
	if err != nil || got.Status != "succeeded" || got.VerifyPassed == nil || !*got.VerifyPassed || got.CompletedAt == nil {
		t.Fatalf("updated rotation = %+v, %v", got, err)
	}
	list, err := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: "o/r", RuleName: "db-pass"})
	if err != nil || len(list) != 2 || list[0].RotationID != "r2" {
		t.Fatalf("list rotations = %+v, %v", list, err)
	}
	if l, _ := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: "o/r", Status: "failed"}); len(l) != 0 {
		t.Fatalf("status filter after update = %d rows, want 0", len(l))
	}

	aud := func(id string, started time.Time) SecurityAudit {
		return SecurityAudit{AuditID: id, HubRepoID: "o/r", HeadSHA: "abc", TriggerKind: "scheduled", Status: "completed",
			MatchedPathsCount: 3, FindingsCount: 1, StartedAt: started, Summary: "ok"}
	}
	if _, err := s.UpsertSecurityAudit(ctx, aud("a1", t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityAudit(ctx, aud("a2", t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	lastAud, err := s.LastSecurityAudit(ctx, "o/r")
	if err != nil || lastAud.AuditID != "a2" {
		t.Fatalf("last audit = %+v, %v; want a2", lastAud, err)
	}
	audits, err := s.ListSecurityAudits(ctx, "o/r")
	if err != nil || len(audits) != 2 || audits[1].AuditID != "a1" {
		t.Fatalf("list audits = %+v, %v", audits, err)
	}
	if _, err := s.LastSecurityAudit(ctx, "x/y"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("audit in empty repo = %v, want ErrNotFound", err)
	}
}

func testSecurityZeroEcho(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	leakyFinding := []SecurityFinding{
		{HubRepoID: "o/r", Fingerprint: "e1", Kind: "secret_leak", Severity: "critical", Title: "token ghp_abcdefghijklmnop0123 pasted"},
		{HubRepoID: "o/r", Fingerprint: "e2", Kind: "secret_leak", Severity: "critical", DetailJSON: `{"match":"AKIAABCDEFGHIJKLMNOP"}`},
		{HubRepoID: "o/r", Fingerprint: "e3", Kind: "secret_leak", Severity: "critical", Title: "xoxb-1234567890-abcdefgh"},
	}
	for _, f := range leakyFinding {
		if _, err := s.UpsertSecurityFinding(ctx, f); !errors.Is(err, ErrSecretEchoBlocked) {
			t.Fatalf("finding %s err = %v, want ErrSecretEchoBlocked", f.Fingerprint, err)
		}
	}
	if fs, _ := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r"}); len(fs) != 0 {
		t.Fatalf("blocked findings persisted: %d", len(fs))
	}
	rot := SecurityRotation{HubRepoID: "o/r", RuleName: "r", TriggerKind: "manual", Backend: "adapter",
		Status: "failed", ErrorMessage: "adapter echoed hvs.ABCDEFGHIJKLMNOP"}
	if _, err := s.UpsertSecurityRotation(ctx, rot); !errors.Is(err, ErrSecretEchoBlocked) {
		t.Fatalf("rotation err = %v, want ErrSecretEchoBlocked", err)
	}
	if rs, _ := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: "o/r"}); len(rs) != 0 {
		t.Fatalf("blocked rotation persisted: %d", len(rs))
	}
}

func testSecurityPrune(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "a", "cve", "dep", "high")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityFinding(ctx, secFinding("o/r", "b", "cve", "dep", "high")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkMissingSourceFindingsFixed(ctx, "o/r", "cve", "dep", []string{"b"}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityRotation(ctx, SecurityRotation{RotationID: "done", HubRepoID: "o/r", RuleName: "r",
		TriggerKind: "manual", Backend: "adapter", Status: "succeeded", StartedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityRotation(ctx, SecurityRotation{RotationID: "inflight", HubRepoID: "o/r", RuleName: "r",
		TriggerKind: "manual", Backend: "adapter", Status: "running", StartedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSecurityAudit(ctx, SecurityAudit{AuditID: "au", HubRepoID: "o/r", TriggerKind: "scheduled",
		Status: "completed", StartedAt: t0}); err != nil {
		t.Fatal(err)
	}

	n, err := s.PruneSecurityRecords(ctx, t0.Add(time.Hour))
	if err != nil || n != 3 {
		t.Fatalf("prune = %d, %v; want 3", n, err)
	}
	fs, _ := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r"})
	if len(fs) != 1 || fs[0].Fingerprint != "b" {
		t.Fatalf("findings after prune = %+v, want only open b", fs)
	}
	rs, _ := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: "o/r"})
	if len(rs) != 1 || rs[0].RotationID != "inflight" {
		t.Fatalf("rotations after prune = %+v, want only in-flight", rs)
	}
	if _, err := s.LastSecurityAudit(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("audit after prune = %v, want ErrNotFound", err)
	}
}

func testSecurityRepoDelete(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "x/y")
	for _, repo := range []string{"o/r", "x/y"} {
		if _, err := s.UpsertSecurityFinding(ctx, secFinding(repo, "fp", "cve", "dep", "high")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertSecurityRotation(ctx, SecurityRotation{RotationID: "rot-" + repo, HubRepoID: repo,
			RuleName: "r", TriggerKind: "manual", Backend: "adapter", Status: "succeeded", StartedAt: t0}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertSecurityAudit(ctx, SecurityAudit{AuditID: "aud-" + repo, HubRepoID: repo,
			TriggerKind: "manual", Status: "completed", StartedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if fs, _ := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "o/r"}); len(fs) != 0 {
		t.Fatalf("findings survived repo delete: %d", len(fs))
	}
	if rs, _ := s.ListSecurityRotations(ctx, SecurityRotationFilter{HubRepoID: "o/r"}); len(rs) != 0 {
		t.Fatalf("rotations survived repo delete: %d", len(rs))
	}
	if _, err := s.LastSecurityAudit(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("audit survived repo delete: %v", err)
	}
	if fs, _ := s.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "x/y"}); len(fs) != 1 {
		t.Fatalf("other repo's findings = %d, want 1", len(fs))
	}
}

func testSecurityStandalone(t *testing.T, _ Store) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "security.sqlite")
	ss, err := OpenSecuritySQLite(ctx, path)
	if err != nil {
		t.Fatalf("OpenSecuritySQLite: %v", err)
	}
	if _, err := ss.UpsertSecurityFinding(ctx, secFinding("local", "fp", "sast", "semgrep", "medium")); err != nil {
		t.Fatal(err)
	}
	if err := ss.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSecuritySQLite(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	fs, err := reopened.ListSecurityFindings(ctx, SecurityFindingFilter{HubRepoID: "local"})
	if err != nil || len(fs) != 1 || fs[0].Fingerprint != "fp" {
		t.Fatalf("round trip = %+v, %v", fs, err)
	}
	if _, err := OpenSecuritySQLite(ctx, "postgres://u@h/db"); err == nil {
		t.Fatal("postgres DSN accepted by standalone sqlite opener")
	}
}
