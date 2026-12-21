package acceptance

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
)

const (
	testSHA1 = "1111111111111111111111111111111111111111"
	testSHA2 = "2222222222222222222222222222222222222222"
)

var testNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

func TestMergeMetadataPreservesSiblingKeysAndRoundTripsState(t *testing.T) {
	existing := json.RawMessage(`{"openspec_change":"epic-acceptance-and-scope-integrity","terminal_gate":"merged-pr","deploy_run":"run-7","custom":{"k":1}}`)
	st := State{
		SchemaVersion: StateSchemaV1,
		Status:        StatusPassed,
		HeadSHA:       testSHA1,
		RoundsUsed:    1,
		MaxRounds:     2,
		UpdatedAt:     testNow.Format(time.RFC3339),
	}

	merged, err := MergeMetadata(existing, st)
	if err != nil {
		t.Fatalf("MergeMetadata() err = %v", err)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(merged, &obj); err != nil {
		t.Fatalf("unmarshal merged: %v", err)
	}
	if string(obj["openspec_change"]) != `"epic-acceptance-and-scope-integrity"` {
		t.Errorf("openspec_change = %s, want preserved", obj["openspec_change"])
	}
	if string(obj["terminal_gate"]) != `"merged-pr"` {
		t.Errorf("terminal_gate = %s, want preserved", obj["terminal_gate"])
	}
	if string(obj["deploy_run"]) != `"run-7"` {
		t.Errorf("deploy_run = %s, want preserved", obj["deploy_run"])
	}
	if string(obj["custom"]) != `{"k":1}` {
		t.Errorf("custom = %s, want preserved", obj["custom"])
	}

	got, err := ReadState(beads.Record{ID: "lotan-64ns", Metadata: merged})
	if err != nil {
		t.Fatalf("ReadState() err = %v", err)
	}
	if got == nil || got.Status != StatusPassed || got.HeadSHA != testSHA1 || got.RoundsUsed != 1 {
		t.Fatalf("ReadState() = %+v", got)
	}

	// Absent metadata returns nil, nil; corrupt acceptance_json fails closed.
	if empty, err := ReadState(beads.Record{ID: "lotan-64ns"}); err != nil || empty != nil {
		t.Errorf("absent metadata = (%+v, %v), want (nil, nil)", empty, err)
	}
	if _, err := ReadState(beads.Record{ID: "lotan-64ns", Metadata: json.RawMessage(`{"acceptance_json":"corrupt"}`)}); err == nil {
		t.Errorf("corrupt acceptance_json succeeded, want error")
	}
}

func TestCheckMergeGateFailClosedMatrixAndRoleAdminWaiver(t *testing.T) {
	waivedAdmin, err := ApplyWaiver(nil, testSHA1, "aaron", RoleAdmin, "verified manually", testNow)
	if err != nil {
		t.Fatalf("ApplyWaiver(admin) err = %v", err)
	}
	if _, err := ApplyWaiver(nil, testSHA1, "sup", "supervisor", "cannot waive", testNow); err == nil {
		t.Fatalf("ApplyWaiver(supervisor) succeeded, want refusal")
	}

	nonAdminWaiver := &State{
		SchemaVersion: StateSchemaV1,
		Status:        StatusWaived,
		HeadSHA:       testSHA1,
		Waiver: &Waiver{
			HeadSHA:   testSHA1,
			Actor:     "sup",
			ActorRole: "supervisor",
			Reason:    "forged",
		},
	}

	cases := []struct {
		name       string
		state      *State
		headSHA    string
		wantReason string // empty means allowed
	}{
		{"missing state", nil, testSHA1, ReasonMissing},
		{"pending state", &State{SchemaVersion: 1, Status: StatusPending, HeadSHA: testSHA1}, testSHA1, ReasonMissing},
		{"running state", &State{SchemaVersion: 1, Status: StatusRunning, HeadSHA: testSHA1}, testSHA1, ReasonRunning},
		{"remediating state", &State{SchemaVersion: 1, Status: StatusRemediating, HeadSHA: testSHA1}, testSHA1, ReasonRemediating},
		{"escalated state", &State{SchemaVersion: 1, Status: StatusEscalated, HeadSHA: testSHA1, EscalationReason: "cap"}, testSHA1, ReasonEscalated},
		{"stale pass", &State{SchemaVersion: 1, Status: StatusPassed, HeadSHA: testSHA1}, testSHA2, ReasonStale},
		{"stale waiver", &waivedAdmin, testSHA2, ReasonStale},
		{"non-admin waiver refused", nonAdminWaiver, testSHA1, ReasonMissing},
		{"exact pass allowed", &State{SchemaVersion: 1, Status: StatusPassed, HeadSHA: testSHA1}, testSHA1, ""},
		{"exact admin waiver allowed", &waivedAdmin, testSHA1, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckMergeGate(tc.state, tc.headSHA)
			if tc.wantReason == "" {
				if err != nil {
					t.Fatalf("CheckMergeGate() err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrAcceptanceBlocked) {
				t.Fatalf("CheckMergeGate() err = %v, want ErrAcceptanceBlocked", err)
			}
			var blocked *BlockedError
			if !errors.As(err, &blocked) || blocked.Reason != tc.wantReason {
				t.Fatalf("BlockedError = %+v, want reason %q", blocked, tc.wantReason)
			}
		})
	}
}

func TestNeedsRunReDispatchesDroppedRunningLeasesAndInvalidatesStaleSHA(t *testing.T) {
	if !(*State)(nil).NeedsRun(testSHA1) {
		t.Errorf("nil state should need run")
	}
	if !(&State{Status: StatusRunning, HeadSHA: testSHA1}).NeedsRun(testSHA1) {
		t.Errorf("StatusRunning without live lease should need run")
	}
	if (&State{Status: StatusPassed, HeadSHA: testSHA1}).NeedsRun(testSHA1) {
		t.Errorf("StatusPassed for tipSHA should not need run")
	}
	if !(&State{Status: StatusPassed, HeadSHA: testSHA1}).NeedsRun(testSHA2) {
		t.Errorf("StatusPassed for old SHA should need run on new tipSHA")
	}
	if (&State{Status: StatusRemediating, HeadSHA: testSHA1}).NeedsRun(testSHA1) {
		t.Errorf("StatusRemediating for current tipSHA should wait for children")
	}
	if (&State{Status: StatusEscalated, HeadSHA: testSHA1}).NeedsRun(testSHA1) {
		t.Errorf("StatusEscalated for current tipSHA should wait for human")
	}
}

func TestReportValidationAndLeaseReasonRoundTrip(t *testing.T) {
	validJSON := []byte(`{
		"schema": "lotan.epic.acceptance.report/v1",
		"epic_id": "lotan-64ns",
		"head_sha": "` + testSHA1 + `",
		"verdict": "pass",
		"summary": "All spec requirements verified.",
		"checks": [{"name": "go:test:race", "status": "pass"}]
	}`)

	reason, err := FormatLeaseReason(validJSON)
	if err != nil {
		t.Fatalf("FormatLeaseReason() err = %v", err)
	}
	if !strings.HasPrefix(reason, LeaseReportPrefix) {
		t.Fatalf("reason missing prefix: %q", reason)
	}
	extracted, ok := ParseLeaseReason(reason)
	if !ok {
		t.Fatalf("ParseLeaseReason() ok = false")
	}
	rep, err := ParseReport(extracted, "lotan-64ns", testSHA1)
	if err != nil || rep.Verdict != VerdictPass {
		t.Fatalf("ParseReport() = (%+v, %v)", rep, err)
	}

	// Oversized report (>64 KiB) rejected by both ParseReport and FormatLeaseReason.
	oversizedRep := rep
	oversizedRep.Summary = strings.Repeat("x", MaxReportBytes)
	oversized, err := json.Marshal(oversizedRep)
	if err != nil {
		t.Fatalf("marshal oversized report: %v", err)
	}
	if len(oversized) <= MaxReportBytes {
		t.Fatalf("len(oversized) = %d, want > %d", len(oversized), MaxReportBytes)
	}
	if _, err := ParseReport(oversized, "lotan-64ns", testSHA1); err == nil {
		t.Errorf("ParseReport() accepted oversized report (%d bytes), want error", len(oversized))
	}
	if _, err := FormatLeaseReason(oversized); err == nil {
		t.Errorf("FormatLeaseReason() accepted oversized report (%d bytes), want error", len(oversized))
	}

	// Pass verdict with a blocking gap rejected.
	inconsistentPass := []byte(`{
		"schema": "lotan.epic.acceptance.report/v1",
		"epic_id": "lotan-64ns",
		"head_sha": "` + testSHA1 + `",
		"verdict": "pass",
		"summary": "bad pass",
		"gaps": [{"id": "g1", "title": "gap", "severity": "blocking", "category": "missing-requirement", "summary": "missing"}]
	}`)
	if _, err := ParseReport(inconsistentPass, "lotan-64ns", testSHA1); err == nil {
		t.Errorf("pass verdict with blocking gap accepted, want error")
	}
}

func TestEvaluatePassRemediateDedupAndEscalations(t *testing.T) {
	mustJSON := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// 1. Valid pass -> ActionPass.
	passRaw := mustJSON(Report{
		Schema:  ReportSchemaV1,
		EpicID:  "lotan-64ns",
		HeadSHA: testSHA1,
		Verdict: VerdictPass,
		Summary: "all checks green",
		Checks:  []CheckResult{{Name: "go:test:race", Status: CheckPass}},
	})
	dec := Evaluate(nil, testSHA1, 2, []string{"no-auto"}, passRaw, testNow)
	if dec.Action != ActionPass || dec.NextState.Status != StatusPassed || dec.NextState.HeadSHA != testSHA1 {
		t.Fatalf("pass decision = %+v", dec)
	}

	// 2. Remediable fail with duplicate gap IDs -> ActionRemediate with deduplicated specs + canonical marker.
	failRaw := mustJSON(Report{
		Schema:  ReportSchemaV1,
		EpicID:  "lotan-64ns",
		HeadSHA: testSHA1,
		Verdict: VerdictFail,
		Summary: "missing gate",
		Gaps: []Gap{
			{ID: "gap-1", Title: "Add check", Severity: SeverityBlocking, Category: "missing-requirement", Owner: "senior-engineer", Summary: "add merge check"},
			{ID: "gap-1", Title: "Add check dup", Severity: SeverityBlocking, Category: "missing-requirement", Owner: "senior-engineer", Summary: "duplicate"},
			{ID: "adv-1", Title: "Nice to have", Severity: SeverityAdvisory, Category: "style", Summary: "advisory only"},
		},
	})
	dec = Evaluate(nil, testSHA1, 2, []string{"no-auto"}, failRaw, testNow)
	if dec.Action != ActionRemediate || dec.NextState.Status != StatusRemediating || dec.NextState.RoundsUsed != 1 {
		t.Fatalf("remediate decision = %+v", dec)
	}
	if len(dec.Remediations) != 1 {
		t.Fatalf("len(Remediations) = %d, want 1", len(dec.Remediations))
	}
	wantKey := DedupKey("lotan-64ns", testSHA1, "gap-1")
	if dec.Remediations[0].DedupKey != wantKey || !HasDedupKey(dec.Remediations[0].Description, wantKey) {
		t.Errorf("dedup key/description mismatch: %+v (want %s)", dec.Remediations[0], wantKey)
	}

	// 3. Escalation matrix: corrupt JSON, wrong SHA, round cap exhausted, spec-contradiction, needs-human, never_unattended.
	escalationCases := []struct {
		name            string
		prev            *State
		maxRounds       int
		neverUnattended []string
		raw             []byte
	}{
		{
			name:      "corrupt report",
			maxRounds: 2,
			raw:       []byte(`{not json`),
		},
		{
			name:      "mismatched head_sha",
			maxRounds: 2,
			raw: mustJSON(Report{
				Schema:  ReportSchemaV1,
				EpicID:  "lotan-64ns",
				HeadSHA: testSHA2,
				Verdict: VerdictPass,
				Summary: "wrong sha",
			}),
		},
		{
			name:      "round cap exhausted",
			prev:      &State{SchemaVersion: 1, Status: StatusRemediating, HeadSHA: testSHA2, RoundsUsed: 2, MaxRounds: 2},
			maxRounds: 2,
			raw:       failRaw,
		},
		{
			name:      "spec-contradiction",
			maxRounds: 2,
			raw: mustJSON(Report{
				Schema:  ReportSchemaV1,
				EpicID:  "lotan-64ns",
				HeadSHA: testSHA1,
				Verdict: VerdictFail,
				Summary: "contradiction",
				Gaps:    []Gap{{ID: "g1", Title: "Conflict", Severity: SeverityBlocking, Category: "spec-contradiction", Summary: "two specs conflict"}},
			}),
		},
		{
			name:      "needs-human category",
			maxRounds: 2,
			raw: mustJSON(Report{
				Schema:  ReportSchemaV1,
				EpicID:  "lotan-64ns",
				HeadSHA: testSHA1,
				Verdict: VerdictFail,
				Summary: "needs human",
				Gaps:    []Gap{{ID: "g1", Title: "Human", Severity: SeverityBlocking, Category: "needs-human", Summary: "product call"}},
			}),
		},
		{
			name:            "never_unattended label",
			maxRounds:       2,
			neverUnattended: []string{"no-auto", "security-review"},
			raw: mustJSON(Report{
				Schema:  ReportSchemaV1,
				EpicID:  "lotan-64ns",
				HeadSHA: testSHA1,
				Verdict: VerdictFail,
				Summary: "guarded",
				Gaps:    []Gap{{ID: "g1", Title: "Auth change", Severity: SeverityBlocking, Category: "missing-requirement", Labels: []string{"security-review"}, Summary: "needs security"}},
			}),
		},
	}

	for _, tc := range escalationCases {
		t.Run(tc.name, func(t *testing.T) {
			d := Evaluate(tc.prev, testSHA1, tc.maxRounds, tc.neverUnattended, tc.raw, testNow)
			if d.Action != ActionEscalate || d.NextState.Status != StatusEscalated || len(d.Remediations) != 0 || d.NextState.EscalationReason == "" {
				t.Fatalf("expected ActionEscalate with 0 remediations, got %+v", d)
			}
		})
	}
}
