package security

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Fake credentials are assembled at run time so the test source holds no
// literal that a secret scanner would flag.
var (
	fakeGHToken = "ghp_" + strings.Repeat("Ab1", 12)
	fakeAWSKey  = "AKIA" + strings.Repeat("Q7", 8)
	fakeSlack   = "xoxb-" + strings.Repeat("1234567890-", 3) + "abcdefgh"
)

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertNoSecrets(t *testing.T, out string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Fatalf("output echoes a raw secret: %.40q", out)
		}
	}
}

func TestParseGitleaksNeverEmitsSecretOrMatch(t *testing.T) {
	in := `[{"Description":"GitHub token","StartLine":12,"EndLine":12,"Match":"token = ` + fakeGHToken + `",
	"Secret":"` + fakeGHToken + `","File":"cfg/app.env","Commit":"ABCDEF1234567","RuleID":"github-pat",
	"Message":"oops ` + fakeAWSKey + `","Author":"a","Email":"a@b.c","Fingerprint":"x"}]`
	got, err := Parse(SourceGitleaks, []byte(in), ParseOptions{Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("findings = %d", len(got))
	}
	f := got[0]
	if f.Kind != KindSecretLeak || f.FilePath != "cfg/app.env" || f.LineNumber != 12 || f.RuleID != "github-pat" || f.Repo != "o/r" {
		t.Fatalf("unexpected finding %+v", f)
	}
	assertNoSecrets(t, marshal(t, got), fakeGHToken, fakeAWSKey)
}

func TestParseTrivyDropsSecretMatchKeepsVulns(t *testing.T) {
	in := `{"Results":[{"Target":"go.mod","Type":"gomod","Vulnerabilities":[
	  {"VulnerabilityID":"CVE-2024-1111","PkgName":"example.com/lib","InstalledVersion":"1.0.0","FixedVersion":"1.2.0","Severity":"HIGH","Title":"bad thing"}]},
	 {"Target":"deploy/.env","Secrets":[{"RuleID":"aws-access-key-id","Category":"AWS","Severity":"CRITICAL","Title":"AWS key","StartLine":3,
	   "Match":"AWS_KEY=` + fakeAWSKey + `","Code":{"Lines":[{"Content":"` + fakeAWSKey + `"}]}}]}]}`
	got, err := Parse(SourceTrivy, []byte(in), ParseOptions{Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != KindCVE || got[0].Severity != SeverityHigh || got[0].FixedVersion != "1.2.0" ||
		got[1].Kind != KindSecretLeak || got[1].FilePath != "deploy/.env" || got[1].LineNumber != 3 {
		t.Fatalf("unexpected findings %+v", got)
	}
	assertNoSecrets(t, marshal(t, got), fakeAWSKey)
}

func TestParseGovulncheckJoinsOSVAndFinding(t *testing.T) {
	in := `{"config":{"protocol_version":"v1.0.0"}}
{"osv":{"id":"GO-2024-0001","aliases":["CVE-2024-9999","GHSA-abcd-efgh-ijkl"],"summary":"DoS in lib"}}
{"osv":{"id":"GO-2024-0002","summary":"other"}}
{"finding":{"osv":"GO-2024-0001","fixed_version":"v1.4.2","trace":[{"module":"example.com/lib","version":"v1.4.0","package":"example.com/lib/x","function":"Do"},{"module":"example.com/app","package":"example.com/app","function":"main"}]}}
{"finding":{"osv":"GO-2024-0002","fixed_version":"v0.2.0","trace":[{"module":"example.com/other","version":"v0.1.0"}]}}
`
	got, err := Parse(SourceGovulncheck, []byte(in), ParseOptions{Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("findings = %+v", got)
	}
	a, b := got[0], got[1]
	if a.AdvisoryID != "GO-2024-0001" || a.Severity != SeverityHigh || a.PackageName != "example.com/lib" ||
		a.FixedVersion != "v1.4.2" || len(a.Aliases) != 2 || !strings.Contains(a.Title, "DoS in lib") {
		t.Fatalf("symbol-level finding = %+v", a)
	}
	if b.Severity != SeverityMedium {
		t.Fatalf("module-level finding severity = %s, want medium", b.Severity)
	}
}

func TestParseSARIFSeverityAndSecretRules(t *testing.T) {
	in := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"CodeQL","rules":[
	  {"id":"js/sql-injection","properties":{"security-severity":"8.1"}},
	  {"id":"js/hardcoded-credential","shortDescription":{"text":"Hardcoded credential"}},
	  {"id":"js/unused","defaultConfiguration":{"level":"note"}}]}},
	 "results":[
	  {"ruleId":"js/sql-injection","message":{"text":"tainted query"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/db.js"},"region":{"startLine":9,"snippet":{"text":"run(q) // ` + fakeGHToken + `"}}}}]},
	  {"ruleId":"js/hardcoded-credential","message":{"text":"found ` + fakeAWSKey + `"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/k.js"},"region":{"startLine":2,"snippet":{"text":"key='` + fakeAWSKey + `'"}}}}]},
	  {"ruleId":"js/unused","message":{"text":"unused var"}}]}]}`
	got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r", CommitSHA: "abc1234"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("findings = %+v", got)
	}
	if got[0].Kind != KindSAST || got[0].Severity != SeverityHigh || got[0].FilePath != "src/db.js" || got[0].LineNumber != 9 {
		t.Fatalf("sast finding = %+v", got[0])
	}
	if snip := got[0].Detail["snippet"]; snip == "" || strings.Contains(snip, fakeGHToken) {
		t.Fatalf("sast snippet not kept scrubbed: %q", snip)
	}
	if got[1].Kind != KindSecretLeak || got[1].Detail["snippet"] != "" {
		t.Fatalf("secret rule kept a snippet: %+v", got[1])
	}
	if got[2].Severity != SeverityLow {
		t.Fatalf("note level severity = %s", got[2].Severity)
	}
	assertNoSecrets(t, marshal(t, got), fakeGHToken, fakeAWSKey)
}

func TestParseRejectsOversizeUnknownSourceAndMalformed(t *testing.T) {
	big := make([]byte, MaxIngestBytes+1)
	if _, err := Parse(SourceTrivy, big, ParseOptions{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize err = %v", err)
	}
	if _, err := Parse("nope", []byte(`{}`), ParseOptions{}); !errors.Is(err, ErrUnknownSource) {
		t.Fatalf("unknown source err = %v", err)
	}
	_, err := Parse(SourceGitleaks, []byte(`[{"Secret":"`+fakeGHToken+`"`), ParseOptions{})
	if !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), fakeGHToken) {
		t.Fatalf("malformed err = %v", err)
	}
}

func TestDecodeBatchStrictValidation(t *testing.T) {
	ok := `{"schema":"lotan.security.finding/v1","repo":"o/r","findings":[
	 {"kind":"sast","severity":"low","title":"x ` + fakeGHToken + `"}]}`
	b, err := DecodeBatch([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	f := b.Findings[0]
	if f.Repo != "o/r" || f.Status != StatusOpen || len(f.Fingerprint) != 16 || strings.Contains(f.Title, fakeGHToken) {
		t.Fatalf("decoded finding = %+v", f)
	}

	cases := map[string]string{
		"unknown secret field": `{"schema":"lotan.security.finding/v1","findings":[{"kind":"sast","severity":"low","title":"t","secret":"` + fakeGHToken + `"}]}`,
		"bad schema":           `{"schema":"x","findings":[]}`,
		"bad severity":         `{"schema":"lotan.security.finding/v1","findings":[{"kind":"sast","severity":"urgent","title":"t"}]}`,
		"bad kind":             `{"schema":"lotan.security.finding/v1","findings":[{"kind":"zzz","severity":"low","title":"t"}]}`,
		"empty title":          `{"schema":"lotan.security.finding/v1","findings":[{"kind":"sast","severity":"low","title":" "}]}`,
		"negative line":        `{"schema":"lotan.security.finding/v1","findings":[{"kind":"sast","severity":"low","title":"t","line_number":-1}]}`,
		"trailing data":        `{"schema":"lotan.security.finding/v1","findings":[]} {}`,
		"trailing malformed":   `{"schema":"lotan.security.finding/v1","findings":[]} x`,
		"trailing scalar":      `{"schema":"lotan.security.finding/v1","findings":[]} 1`,
	}
	for name, in := range cases {
		_, err := DecodeBatch([]byte(in))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), fakeGHToken) {
			t.Errorf("%s: error echoes secret: %v", name, err)
		}
	}

	var many strings.Builder
	many.WriteString(`{"schema":"lotan.security.finding/v1","findings":[`)
	for i := 0; i <= MaxFindingsPerBatch; i++ {
		if i > 0 {
			many.WriteByte(',')
		}
		many.WriteString(`{"kind":"sast","severity":"low","title":"t"}`)
	}
	many.WriteString(`]}`)
	if _, err := DecodeBatch([]byte(many.String())); !errors.Is(err, ErrTooManyFindings) {
		t.Fatalf("batch of %d: err = %v", MaxFindingsPerBatch+1, err)
	}
}

func TestScrubFindingBoundsAndZeroEcho(t *testing.T) {
	f := Finding{
		Kind: KindSecretLeak, Severity: SeverityHigh,
		Title:    "leak \x1b[31m" + fakeGHToken + strings.Repeat("é", MaxTitleBytes),
		FilePath: "a/b?token=" + fakeSlack,
		Detail:   map[string]string{"raw": fakeAWSKey},
	}
	got := ScrubFinding(f)
	if len(got.Title) > MaxTitleBytes || got.Detail != nil {
		t.Fatalf("scrubbed finding not bounded: len=%d detail=%v", len(got.Title), got.Detail)
	}
	if err := AssertFindingClean(got); err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, marshal(t, got), fakeGHToken, fakeSlack, fakeAWSKey)
	if f.Detail["raw"] != fakeAWSKey {
		t.Fatal("ScrubFinding modified its input")
	}
}

func TestAssertNoRawSecretBlocksAndNamesNoValue(t *testing.T) {
	for _, s := range []string{fakeGHToken, "password=hunter2hunter2", fakeSlack, "Bearer abcdefghijkl"} {
		if err := AssertNoRawSecret("note: " + s); !errors.Is(err, ErrRawSecret) {
			t.Errorf("not blocked: %.12q", s)
		}
	}
	if err := AssertNoRawSecret("plain title with [REDACTED] placeholder"); err != nil {
		t.Fatalf("clean text blocked: %v", err)
	}
	err := AssertFindingClean(Finding{Title: "ok", RuleID: fakeGHToken})
	if !errors.Is(err, ErrRawSecret) || strings.Contains(err.Error(), fakeGHToken) || !strings.Contains(err.Error(), "rule_id") {
		t.Fatalf("finding assertion err = %v", err)
	}
}

func TestFingerprintStableAndSecretIndependent(t *testing.T) {
	a := Finding{Repo: "O/R", Kind: KindSecretLeak, RuleID: "github-pat", FilePath: "./cfg//app.env", LineNumber: 4, CommitSHA: "ABCDEF1"}
	b := a
	b.Repo, b.FilePath, b.CommitSHA = "o/r", "cfg/app.env", "abcdef1"
	b.Title = "different title " + fakeGHToken
	b.Detail = map[string]string{"secret": fakeGHToken}
	fa, fb := Fingerprint(a), Fingerprint(b)
	if fa != fb || len(fa) != 16 {
		t.Fatalf("fingerprints differ or wrong length: %q %q", fa, fb)
	}
	c := a
	c.LineNumber = 5
	if Fingerprint(c) == fa {
		t.Fatal("different line must change a secret-leak fingerprint")
	}
	cve1 := Finding{Repo: "o/r", Kind: KindCVE, AdvisoryID: "cve-2024-1", PackageName: "pkg", InstalledVersion: "1.0"}
	cve2 := cve1
	cve2.InstalledVersion, cve2.AdvisoryID = "1.1", "CVE-2024-1"
	if Fingerprint(cve1) != Fingerprint(cve2) {
		t.Fatal("CVE fingerprint must not depend on the installed version or advisory case")
	}
	lbl := FingerprintLabel(fa)
	if got, ok := ParseFingerprintLabel(lbl); !ok || got != fa || lbl != "security-fp:"+fa {
		t.Fatalf("label round trip: %q %q %v", lbl, got, ok)
	}
	if _, ok := ParseFingerprintLabel("security-fp:zz"); ok {
		t.Fatal("bad label accepted")
	}
}

func cveFinding(sev Severity) Finding {
	f := Finding{
		Repo: "o/r", Kind: KindCVE, Severity: sev, Title: "vuln", AdvisoryID: "GO-2024-0001",
		Aliases: []string{"CVE-2024-9999"}, PackageName: "example.com/lib", FixedVersion: "v1.4.2",
	}
	f.Fingerprint = Fingerprint(f)
	return f
}

func greenPR(n int, title string) PullRequest {
	return PullRequest{
		Number: n, HeadSHA: "deadbeef", Title: title, Author: "renovate[bot]",
		CI: CISuccess, Mergeable: true, ReleaseTrainAllowed: true,
	}
}

func TestTriageFastTrackPinsHeadSHA(t *testing.T) {
	prs := []PullRequest{
		greenPR(5, "Update dependency unrelated to v9.9.9"),
		greenPR(7, "Update module example.com/lib to v1.4.3"),
	}
	d := Triage(cveFinding(SeverityHigh), prs, Policy{}, Context{})
	if d.Action != ActionFastTrack || d.PRNumber != 7 || d.HeadSHA != "deadbeef" || d.MergeMethod != "squash" || d.Bead != nil {
		t.Fatalf("decision = %+v", d)
	}
}

func TestTriageMatchesByAdvisoryAlias(t *testing.T) {
	pr := greenPR(3, "Bump something")
	pr.Body = "Fixes cve-2024-9999."
	d := Triage(cveFinding(SeverityCritical), []PullRequest{pr}, Policy{}, Context{})
	if d.Action != ActionFastTrack || d.PRNumber != 3 {
		t.Fatalf("decision = %+v", d)
	}
}

func TestTriageGatedPRRaisesApprovalCard(t *testing.T) {
	major := greenPR(8, "Update module example.com/lib to v2.0.0")
	major.Packages = []PackageBump{{Name: "example.com/lib", ToVersion: "v1.5.0"}}
	major.Major = true
	d := Triage(cveFinding(SeverityHigh), []PullRequest{major}, Policy{MergeMethod: "rebase"}, Context{})
	if d.Action != ActionApprovalCard || d.Approval == nil || d.Approval.Gate != GateMajor ||
		d.Approval.HeadSHA != "deadbeef" || d.Approval.PRNumber != 8 || d.Approval.MergeMethod != "rebase" {
		t.Fatalf("decision = %+v", d)
	}
	raw, err := d.Approval.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSecurityCVEMergeApprovalDetails(raw); err != nil {
		t.Fatalf("card payload does not round-trip: %v", err)
	}

	guard := greenPR(9, "Update module example.com/lib to v1.4.2")
	guard.GuardrailHits = []string{".github/workflows/"}
	if d := Triage(cveFinding(SeverityHigh), []PullRequest{guard}, Policy{}, Context{}); d.Action != ActionApprovalCard || d.Approval.Gate != GateGuardrail {
		t.Fatalf("guardrail decision = %+v", d)
	}
	train := greenPR(10, "Update module example.com/lib to v1.4.2")
	train.ReleaseTrainAllowed = false
	if d := Triage(cveFinding(SeverityHigh), []PullRequest{train}, Policy{}, Context{}); d.Action != ActionApprovalCard || d.Approval.Gate != GateReleaseTrain {
		t.Fatalf("release-train decision = %+v", d)
	}
}

func TestTriageBeadFilingDedupCapAndNeverUnattended(t *testing.T) {
	f := cveFinding(SeverityHigh)
	failing := greenPR(4, "Update module example.com/lib to v1.4.2")
	failing.CI = CIFailure
	d := Triage(f, []PullRequest{failing}, Policy{}, Context{})
	if d.Action != ActionFileBead || d.Bead == nil || d.Bead.Priority != 1 || d.Bead.DrainMode != DrainModeAuto || d.Bead.NeedsHuman ||
		!containsStr(d.Bead.Labels, CVEBeadLabel) || !containsStr(d.Bead.Labels, FingerprintLabel(f.Fingerprint)) {
		t.Fatalf("decision = %+v", d)
	}

	d = Triage(f, nil, Policy{}, Context{NeverUnattendedHits: []string{"internal/hubvault/"}})
	if d.Action != ActionFileBead || !d.Bead.NeedsHuman || d.Bead.DrainMode != DrainModeNone || !containsStr(d.Bead.Labels, NeedsHumanLabel) {
		t.Fatalf("never_unattended decision = %+v", d)
	}
	if d := Triage(f, nil, Policy{}, Context{BeadExists: true}); d.Action != ActionDefer {
		t.Fatalf("dedup decision = %+v", d)
	}
	if d := Triage(f, nil, Policy{MaxOpenBeads: 2}, Context{OpenCVEBeads: 2}); d.Action != ActionDefer {
		t.Fatalf("cap decision = %+v", d)
	}
	pending := greenPR(6, "Update module example.com/lib to v1.4.2")
	pending.CI, pending.Mergeable = CIPending, false
	if d := Triage(f, []PullRequest{pending}, Policy{}, Context{}); d.Action != ActionAwaitPR || d.Bead != nil {
		t.Fatalf("pending decision = %+v", d)
	}
}

func TestTriageSeverityFloorAndKind(t *testing.T) {
	pr := greenPR(7, "Update module example.com/lib to v1.4.3")
	if d := Triage(cveFinding(SeverityMedium), []PullRequest{pr}, Policy{}, Context{}); d.Action != ActionStore {
		t.Fatalf("medium under default floor = %+v", d)
	}
	if d := Triage(cveFinding(SeverityMedium), []PullRequest{pr}, Policy{MinSeverity: SeverityMedium}, Context{}); d.Action != ActionFastTrack {
		t.Fatalf("medium under medium floor = %+v", d)
	}
	leak := Finding{Kind: KindSecretLeak, Severity: SeverityCritical, Title: "x"}
	if d := Triage(leak, nil, Policy{}, Context{}); d.Action != ActionStore {
		t.Fatalf("secret leak must not enter CVE triage: %+v", d)
	}
}

func TestCardStaleness(t *testing.T) {
	d := SecurityCVEMergeApprovalDetails{Repo: "o/r", PRNumber: 7, HeadSHA: "DEADBEEF", MergeMethod: "squash", Gate: GateMajor}
	if CardIsStale(d, &PullRequest{Number: 7, HeadSHA: "deadbeef"}) {
		t.Fatal("same head must not be stale")
	}
	if !CardIsStale(d, &PullRequest{Number: 7, HeadSHA: "cafe"}) || !CardIsStale(d, nil) {
		t.Fatal("moved head or closed PR must be stale")
	}
	if SecurityCVEMergeCardID("o/r", 7, "deadbeef") == SecurityCVEMergeCardID("o/r", 7, "cafe") {
		t.Fatal("card id must change with the head SHA")
	}
	if _, err := ParseSecurityCVEMergeApprovalDetails(`{"repo":"o/r","pr_number":7,"merge_method":"squash","gate":"major"}`); err == nil {
		t.Fatal("details without head_sha accepted")
	}
}

func TestEnvelopeValidators(t *testing.T) {
	if err := (Rotation{RotationID: "r1", RuleName: "kv", TriggerKind: RotationTriggerManual, Backend: RotationBackendVaultKVv2, Status: RotationRunning}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Rotation{RotationID: "r1", RuleName: "kv", TriggerKind: "x", Backend: RotationBackendVaultKVv2, Status: RotationRunning}).Validate(); err == nil {
		t.Fatal("bad trigger accepted")
	}
	r := ScrubRotation(Rotation{ErrorMessage: "vault said " + fakeGHToken})
	if err := AssertRotationClean(r); err != nil {
		t.Fatal(err)
	}
	if err := (CLIReport{Schema: SchemaCLI, Command: "list"}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (CLIReport{Schema: SchemaCLI, Command: "drop"}).Validate(); err == nil {
		t.Fatal("bad command accepted")
	}
	if err := (SupervisorReport{Schema: SchemaSupervisor, MinSeverity: SeverityHigh}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func containsStr(vs []string, s string) bool {
	for _, v := range vs {
		if v == s {
			return true
		}
	}
	return false
}

func TestMultilineTextParsesAndValidates(t *testing.T) {
	in := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"CodeQL","rules":[{"id":"js/xss"}]}},"results":[
	  {"ruleId":"js/xss","message":{"text":"line one\nline two"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":1,"snippet":{"text":"a();\nb();\r\nc();"}}}}]}]}]}`
	got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r", CommitSHA: "abc1234"})
	if err != nil || len(got) != 1 {
		t.Fatalf("multiline SARIF rejected: %v", err)
	}
	if strings.ContainsAny(got[0].Title, "\r\n") || !strings.Contains(got[0].Detail["snippet"], "\n") {
		t.Fatalf("title/snippet = %q / %q", got[0].Title, got[0].Detail["snippet"])
	}
	f := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityLow, Title: "a\nb\r\nc", RuleID: "js/xss", Detail: map[string]string{"tool": "CodeQL"}})
	if f.Title != "a b c" || f.Validate() != nil {
		t.Fatalf("title = %q", f.Title)
	}
	r := ScrubRotation(Rotation{RotationID: "r", RuleName: "k", TriggerKind: RotationTriggerManual, Backend: RotationBackendAdapter, Status: RotationFailed, ErrorMessage: "x\ny"})
	if err := r.Validate(); err != nil {
		t.Fatalf("multiline error_message rejected: %v", err)
	}
}

func TestScrubTextTruncationNeverBreaksPlaceholder(t *testing.T) {
	for n := 1; n < 40; n++ {
		in := "token=" + fakeGHToken + " tail"
		got := ScrubText(in, n)
		if len(got) > n {
			t.Fatalf("limit %d: len %d", n, len(got))
		}
		if err := AssertNoRawSecret(got); err != nil {
			t.Fatalf("limit %d: %q fails AssertNoRawSecret", n, got)
		}
	}
	f := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityLow, Title: "token=" + fakeGHToken, Detail: map[string]string{"k": strings.Repeat("x", MaxFieldBytes-6) + "token=" + fakeGHToken}})
	if err := f.Validate(); err != nil {
		t.Fatalf("freshly scrubbed finding invalid: %v", err)
	}
	if err := AssertFindingClean(f); err != nil {
		t.Fatalf("freshly scrubbed finding not clean: %v", err)
	}
}

func TestSourceRepoAndRotationIDsFailClosed(t *testing.T) {
	lowerToken := strings.ToLower(fakeGHToken)
	f := Finding{Kind: KindSAST, Severity: SeverityLow, Title: "t", Source: lowerToken}
	if err := f.Validate(); err == nil {
		t.Fatal("secret-shaped source accepted by Finding.Validate")
	}
	if err := ValidateSource(lowerToken); err == nil {
		t.Fatal("secret-shaped source accepted by ValidateSource")
	}
	rawSrc := `{"schema":"` + SchemaFinding + `","findings":[{"kind":"sast","severity":"low","title":"t","source":"` + lowerToken + `"}]}`
	if _, err := DecodeBatch([]byte(rawSrc)); err == nil {
		t.Fatal("secret-shaped finding source accepted by DecodeBatch")
	}
	rawEnv := `{"schema":"` + SchemaFinding + `","source":"` + lowerToken + `","findings":[]}`
	if _, err := DecodeBatch([]byte(rawEnv)); err == nil {
		t.Fatal("secret-shaped envelope source accepted by DecodeBatch")
	}
	if _, err := Parse(SourceGeneric, []byte(rawEnv), ParseOptions{}); err == nil {
		t.Fatal("secret-shaped envelope source accepted by Parse")
	}
	if err := AssertFindingClean(Finding{Title: "t", Source: lowerToken}); !errors.Is(err, ErrRawSecret) {
		t.Fatalf("source not checked: %v", err)
	}
	for _, repo := range []string{fakeGHToken, "o/r\n"} {
		raw := `{"schema":"` + SchemaFinding + `","repo":"` + strings.ReplaceAll(repo, "\n", `\n`) + `","findings":[]}`
		if _, err := DecodeBatch([]byte(raw)); err == nil {
			t.Fatalf("batch repo %.8q accepted", repo)
		}
		if err := (Batch{Schema: SchemaFinding, Repo: repo}).Validate(); err == nil {
			t.Fatalf("Batch.Validate repo %.8q accepted", repo)
		}
	}
	for _, r := range []Rotation{
		{RotationID: fakeGHToken}, {FindingID: fakeGHToken}, {ApprovalID: fakeGHToken},
		{StartedAt: fakeGHToken}, {CompletedAt: fakeGHToken},
	} {
		if err := AssertRotationClean(r); !errors.Is(err, ErrRawSecret) {
			t.Fatalf("rotation %+v not blocked", r)
		}
	}
	if err := AssertNoRawSecret("ghp\x00_" + strings.Repeat("Ab1", 12)); !errors.Is(err, ErrRawSecret) {
		t.Fatal("control-spliced token not blocked")
	}
}

func TestTriageOnlyDependencyBotsAndPinnedHeads(t *testing.T) {
	human := greenPR(4, "Update module example.com/lib to v1.4.3")
	human.Author = "mallory"
	if d := Triage(cveFinding(SeverityHigh), []PullRequest{human}, Policy{}, Context{}); d.Action != ActionFileBead {
		t.Fatalf("non-bot PR correlated: %+v", d)
	}
	for _, a := range []string{"dependabot[bot]", "app/renovate"} {
		pr := greenPR(4, "Update module example.com/lib to v1.4.3")
		pr.Author = a
		if d := Triage(cveFinding(SeverityHigh), []PullRequest{pr}, Policy{}, Context{}); d.Action != ActionFastTrack {
			t.Fatalf("%s: %+v", a, d)
		}
	}
	unpinned := greenPR(4, "Update module example.com/lib to v1.4.3")
	unpinned.HeadSHA = "  "
	if d := Triage(cveFinding(SeverityHigh), []PullRequest{unpinned}, Policy{}, Context{}); d.Action != ActionAwaitPR {
		t.Fatalf("blank head SHA not held: %+v", d)
	}
}

func TestReachesFixedPrereleaseAndPseudoVersions(t *testing.T) {
	cases := []struct {
		to, fixed string
		want      bool
	}{
		{"v1.4.2-rc.1", "v1.4.2", false},
		{"v1.4.2", "v1.4.2-rc.1", true},
		{"v1.4.3-rc.1", "v1.4.2", true},
		{"v0.0.0-20240101120000-abcdef123456", "v0.0.0", false},
		{"v0.0.0-20240101120000-abcdef123456", "v0.0.0-20230101120000-123456abcdef", false},
	}
	for _, c := range cases {
		f := Finding{PackageName: "example.com/lib", FixedVersion: c.fixed}
		pr := PullRequest{Author: "renovate[bot]", Packages: []PackageBump{{Name: "example.com/lib", ToVersion: c.to}}}
		if got := MatchesPR(f, pr); got != c.want {
			t.Errorf("MatchesPR(fixed %q, bump to %q) = %v, want %v", c.fixed, c.to, got, c.want)
		}
	}
}
