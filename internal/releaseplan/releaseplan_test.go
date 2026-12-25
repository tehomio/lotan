package releaseplan

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
)

func TestScoreCandidateTrainKinds(t *testing.T) {
	tests := []struct {
		name         string
		in           Candidate
		wantKind     string
		wantScore    int
		wantTriggers []string
		wantPlan     bool
		wantPromote  bool
		wantStaging  bool
	}{
		{
			name:      "plain fix is an auto-admitted patch",
			in:        Candidate{Title: "fix(cli): typo", ChangedFiles: []string{"internal/cli/x.go"}, DiffLines: 10},
			wantKind:  TrainPatch,
			wantScore: 0,
		},
		{
			name:        "nested Dockerfile change requires staging",
			in:          Candidate{Title: "fix(server): base image", ChangedFiles: []string{"cmd/lotan-server/Dockerfile"}},
			wantKind:    TrainPatch,
			wantStaging: true,
		},
		{
			name:     "capability feature is batchable",
			in:       Candidate{Title: "feat(cli): add flag", ChangedFiles: []string{"internal/cli/x.go"}},
			wantKind: TrainBatchable, wantPlan: true,
		},
		{
			name:     "unclassifiable title never auto-releases",
			in:       Candidate{Title: "update stuff", ChangedFiles: []string{"README.md"}},
			wantKind: TrainBatchable, wantPlan: true,
		},
		{
			name:         "migration forces solo and staging",
			in:           Candidate{Title: "feat(hubstore): v7", ChangedFiles: []string{"internal/hubstore/migrations.go"}},
			wantKind:     TrainSolo,
			wantScore:    50,
			wantTriggers: []string{TriggerMigration},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "standalone YYYYMMDDNN migration forces solo and staging",
			in:           Candidate{Title: "feat(hubstore): ops table", ChangedFiles: []string{"internal/hubstore/migration_2026122401_ops.go"}},
			wantKind:     TrainSolo,
			wantScore:    50,
			wantTriggers: []string{TriggerMigration},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "even a fix touching vault is solo",
			in:           Candidate{Title: "fix: rotate", ChangedFiles: []string{"internal/hubvault/x.go"}},
			wantKind:     TrainSolo,
			wantScore:    40,
			wantTriggers: []string{TriggerSecurity},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "configured solo token matches a path segment only",
			in:           Candidate{Title: "fix: x", ChangedFiles: []string{"pkg/billing/ledger.go", "pkg/author/a.go"}, RiskPaths: RiskPaths{SoloTokens: []string{"billing"}}},
			wantKind:     TrainSolo,
			wantScore:    40,
			wantTriggers: []string{TriggerSecurity},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "breaking marker is solo",
			in:           Candidate{Title: "feat(api)!: drop v1", ChangedFiles: []string{"internal/cli/x.go"}},
			wantKind:     TrainSolo,
			wantScore:    50,
			wantTriggers: []string{TriggerBreaking},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "companion epic couples repos",
			in:           Candidate{Title: "feat: x", CompanionEpic: "zaphon-uejm"},
			wantKind:     TrainSolo,
			wantScore:    35,
			wantTriggers: []string{TriggerCrossRepo},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
		{
			name:         "accumulated score alone reaches solo",
			in:           Candidate{Title: "feat: big", DiffLines: 3000, PriorEscapes: 5, ChangedFiles: []string{"internal/hubui/web/a.tsx"}},
			wantKind:     TrainSolo,
			wantScore:    25 + 30 + 15,
			wantTriggers: []string{TriggerScore},
			wantPlan:     true, wantPromote: true, wantStaging: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ScoreCandidate(tc.in)
			if got.TrainKind != tc.wantKind || got.Score != tc.wantScore {
				t.Fatalf("kind/score = %s/%d, want %s/%d (%v)", got.TrainKind, got.Score, tc.wantKind, tc.wantScore, got.Reasons)
			}
			if len(tc.wantTriggers) > 0 && !reflect.DeepEqual(got.SoloTriggers, tc.wantTriggers) {
				t.Fatalf("SoloTriggers = %v, want %v", got.SoloTriggers, tc.wantTriggers)
			}
			if len(tc.wantTriggers) == 0 && len(got.SoloTriggers) != 0 {
				t.Fatalf("SoloTriggers = %v, want none", got.SoloTriggers)
			}
			if got.RequiresPlanApproval != tc.wantPlan || got.RequiresPromoteApproval != tc.wantPromote || got.RequiresStaging != tc.wantStaging {
				t.Fatalf("approvals plan/promote/staging = %v/%v/%v, want %v/%v/%v", got.RequiresPlanApproval,
					got.RequiresPromoteApproval, got.RequiresStaging, tc.wantPlan, tc.wantPromote, tc.wantStaging)
			}
			if again := ScoreCandidate(tc.in); !reflect.DeepEqual(got, again) {
				t.Fatalf("ScoreCandidate is not deterministic: %+v vs %+v", got, again)
			}
		})
	}
}

const migrationsSrc = `package hubstore

var migrations = []migration{
	{version: 1, statements: []string{"a"}},
	{
		version: 2,
	},
	{version: %s},
}
`

func src(last string) []byte { return []byte(strings.Replace(migrationsSrc, "%s", last, 1)) }

func TestDetectMigrationVersions(t *testing.T) {
	got, err := DetectMigrationVersions(src("3"))
	if err != nil || !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("DetectMigrationVersions = %v, %v", got, err)
	}
	if _, err := DetectMigrationVersions(src("2")); !errors.Is(err, ErrMigrationSequence) {
		t.Fatalf("duplicate version err = %v, want ErrMigrationSequence", err)
	}
	// A gap is a version reserved for a change that has not landed yet.
	if got, err := DetectMigrationVersions(src("5")); err != nil || !reflect.DeepEqual(got, []int{1, 2, 5}) {
		t.Fatalf("jump = %v, %v, want sorted versions and no error", got, err)
	}
	if _, err := DetectMigrationVersions([]byte("package hubstore\nvar other = 1\n")); err == nil {
		t.Fatalf("missing migrations literal succeeded")
	}
}

func TestDetectMigrationVersionsOnRealHubstore(t *testing.T) {
	raw, err := os.ReadFile("../hubstore/migrations.go")
	if err != nil {
		t.Fatal(err)
	}
	versions, err := DetectMigrationVersions(raw)
	if err != nil || len(versions) == 0 || versions[0] != 1 {
		t.Fatalf("DetectMigrationVersions(hubstore) = %v, %v", versions, err)
	}
	fsVersions, err := DetectMigrationVersionsFromFS(os.DirFS("../hubstore"), ".")
	if err != nil || !reflect.DeepEqual(fsVersions, hubstore.SchemaVersions()) {
		t.Fatalf("DetectMigrationVersionsFromFS(hubstore) = %v, %v; want %v", fsVersions, err, hubstore.SchemaVersions())
	}
}

func TestDetectMigrationVersionsMultiFileAndRanges(t *testing.T) {
	standalone := func(v string) []byte {
		return []byte(fmt.Sprintf("package hubstore\nfunc init() { registerMigration(migration{version: %s, statements: []string{`SELECT 1`}}) }\n", v))
	}

	// Valid mix of legacy migrations.go + non-contiguous YYYYMMDDNN standalone files,
	// ignoring *_test.go and unrelated files.
	files := map[string][]byte{
		"internal/hubstore/migrations.go":                      src("14"),
		"internal/hubstore/migration_2026122401_alpha.go":      standalone("2026122401"),
		"internal/hubstore/migration_2026123102_beta.go":       standalone("2026123102"),
		"internal/hubstore/migration_2026122401_alpha_test.go": standalone("2026122401"),
		"internal/hubstore/store.go":                           []byte("package hubstore\nvar x = 1\n"),
	}
	got, err := DetectMigrationVersionsFromFiles(files)
	if err != nil || !reflect.DeepEqual(got, []int{1, 2, 14, 2026122401, 2026123102}) {
		t.Fatalf("DetectMigrationVersionsFromFiles = %v, %v", got, err)
	}

	// Duplicate YYYYMMDDNN across two standalone files in the same PR.
	dupFiles := map[string][]byte{
		"internal/hubstore/migrations.go":                 src("14"),
		"internal/hubstore/migration_2026122401_alpha.go": standalone("2026122401"),
		"internal/hubstore/migration_2026122401_beta.go":  standalone("2026122401"),
	}
	if _, err := DetectMigrationVersionsFromFiles(dupFiles); !errors.Is(err, ErrMigrationSequence) {
		t.Fatalf("duplicate across files err = %v, want ErrMigrationSequence", err)
	}

	// Boundary acceptance: legacy max, timestamp min, timestamp max (int32 max).
	for _, valid := range []string{"99999999", "2000010100", "2147483647"} {
		if _, err := DetectMigrationVersions(standalone(valid)); err != nil {
			t.Errorf("valid version %s rejected: %v", valid, err)
		}
	}
	// Out-of-range versions must be rejected.
	for _, invalid := range []string{"0", "100000000", "2000010099", "2147483648"} {
		if _, err := DetectMigrationVersions(standalone(invalid)); err == nil {
			t.Errorf("invalid version %s accepted, want error", invalid)
		}
	}

	// IsMigrationFile matching.
	for _, p := range []string{"internal/hubstore/migrations.go", "internal/hubstore/migration_2026122401_ops.go"} {
		if !IsMigrationFile(p) {
			t.Errorf("IsMigrationFile(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"internal/hubstore/migrations_test.go", "internal/hubstore/migration_2026122401_ops_test.go", "internal/hubstore/store.go", "other/migrations.go"} {
		if IsMigrationFile(p) {
			t.Errorf("IsMigrationFile(%q) = true, want false", p)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Deterministic release-plan risk scoring and migration collision gate
func TestCheckMigrationCollisions(t *testing.T) {
	main := []int{1, 2, 3, 4}
	tests := []struct {
		name       string
		candidates []MigrationCandidate
		want       []string // "ref:version" per collision
	}{
		{"sequenced candidates land cleanly", []MigrationCandidate{{Ref: "#519", Versions: []int{1, 2, 3, 4, 5}}, {Ref: "lgw5", Versions: []int{1, 2, 3, 4, 6}}}, nil},
		{"no migrations", []MigrationCandidate{{Ref: "a", Versions: []int{1, 2, 3, 4}}}, nil},
		{"two candidates claim the same version", []MigrationCandidate{{Ref: "#519", Versions: []int{1, 2, 3, 4, 5}}, {Ref: "lgw5", Versions: []int{1, 2, 3, 4, 5}}}, []string{"lgw5:5"}},
		{"candidate rewrites a version main already has", []MigrationCandidate{{Ref: "old", BaseVersions: []int{1, 2, 3}, Versions: []int{1, 2, 3, 4}}}, []string{"old:4"}},
		{"candidate skips a reserved integer", []MigrationCandidate{{Ref: "far", Versions: []int{1, 2, 3, 4, 7}}}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, c := range CheckMigrationCollisions(main, tc.candidates) {
				if c.Code != ReasonMigrationVersionCollision {
					t.Fatalf("Code = %q", c.Code)
				}
				got = append(got, fmt.Sprintf("%s:%d", c.Ref, c.Version))
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("collisions = %v, want %v", got, tc.want)
			}
		})
	}
	// A new legacy sequential version <= max(legacyMainVersions) collides with main,
	// even if that integer was skipped in main.
	gappy := []int{1, 2, 4}
	if got := CheckMigrationCollisions(gappy, []MigrationCandidate{{Ref: "late", BaseVersions: []int{1, 2}, Versions: []int{1, 2, 3}}}); len(got) != 1 || got[0].Ref != "late" || got[0].Version != 3 || got[0].Conflict != "main" {
		t.Fatalf("legacy <= maxLegacyMain collisions = %+v, want late:3 against main", got)
	}
	if got := CheckMigrationCollisions(gappy, []MigrationCandidate{{Ref: "dup", BaseVersions: []int{1, 2}, Versions: []int{1, 2, 4}}}); len(got) != 1 || got[0].Ref != "dup" || got[0].Version != 4 || got[0].Conflict != "main" {
		t.Fatalf("already-on-main collisions = %+v, want dup:4 against main", got)
	}

	// Timestamped YYYYMMDDNN versions: non-contiguous dates across PRs (and dates
	// earlier than another landed timestamp on main) do not collide; duplicate
	// YYYYMMDDNN across PRs, against main, or within a PR do collide.
	tsMain := []int{1, 2, 14, 2026122501}
	tsClean := CheckMigrationCollisions(tsMain, []MigrationCandidate{
		{Ref: "pr-a", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122401}},
		{Ref: "pr-b", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122901}},
	})
	if len(tsClean) != 0 {
		t.Fatalf("non-contiguous YYYYMMDDNN collisions = %+v, want none", tsClean)
	}
	tsDupPRs := CheckMigrationCollisions(tsMain, []MigrationCandidate{
		{Ref: "pr-a", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122601}},
		{Ref: "pr-b", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122601}},
	})
	if len(tsDupPRs) != 1 || tsDupPRs[0].Code != ReasonMigrationVersionCollision || tsDupPRs[0].Ref != "pr-b" || tsDupPRs[0].Conflict != "pr-a" || tsDupPRs[0].Version != 2026122601 {
		t.Fatalf("duplicate YYYYMMDDNN across PRs = %+v, want pr-b:2026122601 vs pr-a", tsDupPRs)
	}
	tsDupMain := CheckMigrationCollisions(tsMain, []MigrationCandidate{
		{Ref: "pr-c", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122501}},
	})
	if len(tsDupMain) != 1 || tsDupMain[0].Conflict != "main" || tsDupMain[0].Version != 2026122501 {
		t.Fatalf("duplicate YYYYMMDDNN against main = %+v, want pr-c:2026122501 vs main", tsDupMain)
	}
	tsDupSelf := CheckMigrationCollisions(tsMain, []MigrationCandidate{
		{Ref: "pr-self", BaseVersions: []int{1, 2, 14}, Versions: []int{1, 2, 14, 2026122701, 2026122701}},
	})
	if len(tsDupSelf) != 1 || tsDupSelf[0].Conflict != "pr-self" || tsDupSelf[0].Version != 2026122701 {
		t.Fatalf("duplicate YYYYMMDDNN within PR = %+v, want pr-self:2026122701 vs pr-self", tsDupSelf)
	}
	order := MigrationRebaseOrder(main, []MigrationCandidate{
		{Ref: "#519", Versions: []int{1, 2, 3, 4, 5}}, {Ref: "noop", Versions: main}, {Ref: "lgw5", Versions: []int{1, 2, 3, 4, 5}},
	})
	want := []MigrationAssignment{{Ref: "#519", Versions: []int{5}}, {Ref: "lgw5", Versions: []int{6}}}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("MigrationRebaseOrder = %v, want %v", order, want)
	}
}

func TestScoreCandidateMigrationCollisionIsHardBlock(t *testing.T) {
	in := Candidate{
		Title:                 "feat(hubstore): new table",
		ChangedFiles:          []string{"internal/hubstore/migrations.go"},
		MainMigrationVersions: []int{1, 2},
	}
	clean := in
	clean.MigrationsContent = src("3")
	if got := ScoreCandidate(clean); got.CollisionBlocked || got.TrainKind != TrainSolo || !reflect.DeepEqual(got.MigrationVersions, []int{3}) {
		t.Fatalf("clean profile = %+v, want solo adding version 3 without collision", got)
	}
	// A migrations.go that repeats a version cannot be sequenced: fail closed.
	dup := in
	dup.MigrationsContent = src("2")
	if got := ScoreCandidate(dup); !got.CollisionBlocked || got.Score != 150 || !slices.Contains(got.SoloTriggers, TriggerCollision) {
		t.Fatalf("duplicate-version profile = %+v, want collision-blocked score 150", got)
	}
}

func TestAttestationSatisfiedPinsHeadSHA(t *testing.T) {
	const sha, other = "ABCDEF0123456789abcdef0123456789abcdef01", "0000000000000000000000000000000000000000"
	tests := []struct {
		name string
		q    Qualification
		head string
		want bool
	}{
		{"passed at head", Qualification{HeadSHA: strings.ToLower(sha), Status: StatusPassed}, sha, true},
		{"passed at other head", Qualification{HeadSHA: sha, Status: StatusPassed}, other, false},
		{"empty head never satisfied", Qualification{Status: StatusPassed}, "", false},
		{"failed", Qualification{HeadSHA: sha, Status: StatusFailed}, sha, false},
		{"superseded", Qualification{HeadSHA: sha, Status: StatusSuperseded}, sha, false},
		{"admin waiver with reason", Qualification{HeadSHA: sha, Status: StatusWaived, WaiverRole: "admin", WaiverReason: "verified by hand"}, sha, true},
		{"admin waiver without reason", Qualification{HeadSHA: sha, Status: StatusWaived, WaiverRole: "admin", WaiverReason: "  "}, sha, false},
		{"supervisor waiver", Qualification{HeadSHA: sha, Status: StatusWaived, WaiverRole: "supervisor", WaiverReason: "x"}, sha, false},
	}
	for _, tc := range tests {
		if got := AttestationSatisfied(tc.q, tc.head); got != tc.want {
			t.Errorf("%s: AttestationSatisfied = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNewReadinessGateOpensOnlyForSatisfiedAttestation(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	pass := &Qualification{HeadSHA: sha, Status: StatusPassed}
	badWaiver := &Qualification{HeadSHA: sha, Status: StatusWaived, WaiverRole: "supervisor", WaiverReason: "x"}
	rp := releasetrain.ClassReleaseMinor
	if ok, _ := releasetrain.CheckReadiness(NewReadinessGate(pass, sha, false, false), rp, sha); !ok {
		t.Fatalf("passed attestation did not open the gate")
	}
	for name, g := range map[string]*releasetrain.ReadinessGate{
		"no qualification":  NewReadinessGate(nil, sha, false, false),
		"unauthorized wave": NewReadinessGate(badWaiver, sha, false, false),
		"sha moved":         NewReadinessGate(pass, "2222222222222222222222222222222222222222", false, false),
	} {
		if ok, reason := releasetrain.CheckReadiness(g, rp, sha); ok || reason != releasetrain.ReasonRCQualificationRequired {
			t.Errorf("%s: CheckReadiness = %v, %q, want rc-qualification-required", name, ok, reason)
		}
	}
}

func TestParseReadiness(t *testing.T) {
	good := `{"schema":"lotan.release.readiness/v1","head_sha":"abc","rc_tag":"v1.0.0-rc.1.abc","cycle":1,"layer1":"passed","layer2":"passed","golden_tier_a":"passed","golden_tier_b":"skipped","verdict":"passed"}`
	r, err := ParseReadiness([]byte(good))
	if err != nil || r.HeadSHA != "abc" || r.Verdict != StatusPassed {
		t.Fatalf("ParseReadiness = %+v, %v", r, err)
	}
	for name, bad := range map[string]string{
		"wrong schema":  strings.Replace(good, "readiness/v1", "readiness/v2", 1),
		"no head":       strings.Replace(good, `"head_sha":"abc"`, `"head_sha":" "`, 1),
		"bad verdict":   strings.Replace(good, `"verdict":"passed"`, `"verdict":"maybe"`, 1),
		"unknown field": strings.Replace(good, `"cycle":1`, `"cycle":1,"extra":true`, 1),
		"zero cycle":    strings.Replace(good, `"cycle":1`, `"cycle":0`, 1),
	} {
		if _, err := ParseReadiness([]byte(bad)); err == nil {
			t.Errorf("%s: ParseReadiness succeeded, want refusal", name)
		}
	}
}

func TestApprovalContracts(t *testing.T) {
	a := PlanApprovalID("Repo-1", "plan-1")
	if !strings.HasPrefix(a, "relplan-") || len(a) != len("relplan-")+16 || a != PlanApprovalID(" repo-1 ", "plan-1") {
		t.Fatalf("PlanApprovalID = %q, want deterministic relplan-<16 hex>", a)
	}
	p1, p2 := PromoteApprovalID("repo-1", "plan-1", "sha1"), PromoteApprovalID("repo-1", "plan-1", "sha2")
	if !strings.HasPrefix(p1, "relprom-") || p1 == p2 {
		t.Fatalf("PromoteApprovalID = %q/%q, want head-pinned relprom-* ids", p1, p2)
	}
	if d, err := ParsePlanApprovalDetails(`{"repo":"r","plan_id":"p","train_kind":"Solo","risk_score":90}`); err != nil || d.TrainKind != TrainSolo {
		t.Fatalf("ParsePlanApprovalDetails = %+v, %v", d, err)
	}
	for _, bad := range []string{``, `[]`, `{"repo":"r","plan_id":"p","train_kind":"patch"}`, `{"plan_id":"p","train_kind":"solo"}`} {
		if _, err := ParsePlanApprovalDetails(bad); err == nil {
			t.Errorf("ParsePlanApprovalDetails(%q) succeeded, want refusal", bad)
		}
	}
	if d, err := ParsePromoteApprovalDetails(`{"repo":"r","plan_id":"p","head_sha":" abc "}`); err != nil || d.HeadSHA != "abc" {
		t.Fatalf("ParsePromoteApprovalDetails = %+v, %v", d, err)
	}
	if _, err := ParsePromoteApprovalDetails(`{"repo":"r","plan_id":"p"}`); err == nil {
		t.Errorf("ParsePromoteApprovalDetails without head_sha succeeded, want refusal")
	}
}

// An admin may move a frozen plan out of its freeze, to any state a failed
// soak freezes or to needs_human; nobody else may, and no other state is a
// way in. A non-owner admin is warned.
func TestAdminUnfreezeLeavesAFrozenPlanOnlyForAPerson(t *testing.T) {
	for _, to := range append(slices.Clone(FreezeOnSoakFailureStates()), PlanNeedsHuman) {
		d, err := CheckPlan(Request{From: PlanFrozen, Event: EventAdminUnfreeze, To: to, Actor: ActorAdmin, Owned: true, IsOwner: true})
		if err != nil || d.WarnOwner {
			t.Errorf("owner unfreezes to %s = %+v, %v; want allowed without a warning", to, d, err)
		}
		if d, err := CheckPlan(Request{From: PlanFrozen, Event: EventAdminUnfreeze, To: to, Actor: ActorAdmin, Owned: true}); err != nil || !d.WarnOwner {
			t.Errorf("other admin unfreezes to %s = %+v, %v; want allowed and warned", to, d, err)
		}
		for _, actor := range []Actor{ActorSupervisor, ActorHub} {
			var te *TransitionError
			if _, err := CheckPlan(Request{From: PlanFrozen, Event: EventAdminUnfreeze, To: to, Actor: actor}); !errors.As(err, &te) || te.Code != CodeActorNotAllowed {
				t.Errorf("%s unfreezes to %s = %v, want %s", actor, to, err, CodeActorNotAllowed)
			}
		}
	}
	for _, to := range []string{PlanReleased, PlanCancelled, PlanFrozen} {
		if _, err := CheckPlan(Request{From: PlanFrozen, Event: EventAdminUnfreeze, To: to, Actor: ActorAdmin}); err == nil {
			t.Errorf("admin unfreeze to %s allowed, want refused", to)
		}
	}
	for _, from := range PlanStates {
		if from == PlanFrozen {
			continue
		}
		if _, err := CheckPlan(Request{From: from, Event: EventAdminUnfreeze, To: PlanNeedsHuman, Actor: ActorAdmin}); err == nil {
			t.Errorf("admin unfreeze of a %s plan allowed, want refused", from)
		}
	}
}
