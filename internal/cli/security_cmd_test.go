package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
)

// Fake credentials shaped like real ones; the tests assert they never appear
// in any output, request body or store file.
const (
	securityFakeGHToken = "ghp_Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1Ab1"
	securityFakeAWSKey  = "AKIAABCDEFGHIJKLMNOP"
)

const securityGitleaksReport = `[{"Description":"GitHub token","StartLine":12,"EndLine":12,
"Match":"token = ` + securityFakeGHToken + `","Secret":"` + securityFakeGHToken + `","File":"cfg/app.env",
"Commit":"abcdef1234567","RuleID":"github-pat","Message":"leaked ` + securityFakeAWSKey + `"}]`

const securityGenericReport = `{"schema":"lotan.security.finding/v1","source":"ci","findings":[
{"kind":"cve","severity":"high","title":"bad thing in lib","advisory_id":"CVE-2024-1111",
"package_name":"example.com/lib","installed_version":"1.0.0","fixed_version":"1.2.0"}]}`

func writeSecurityReport(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertNoSecurityEcho(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{securityFakeGHToken, securityFakeAWSKey} {
		if strings.Contains(text, secret) {
			t.Errorf("%s echoes a raw secret: %.60q", what, text)
		}
	}
}

func TestSecurityStandaloneRecordsAndReadsFindingsWithoutEchoingSecrets(t *testing.T) {
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "https://github.com/Acme/App.git")
	sec := func(args ...string) []string { return append([]string{"--repo", repo, "security"}, args...) }

	leak := decodeJSON[securityDocument](t, mustRun(t, sec("record", "--source", "gitleaks", "--json", writeSecurityReport(t, securityGitleaksReport))...))
	if leak.Schema != security.SchemaCLI || leak.Command != "record" || leak.Mode != securityModeStandalone ||
		leak.Counts["received"] != 1 || leak.Counts["stored"] != 1 {
		t.Fatalf("record = %+v", leak)
	}
	mustRun(t, sec("record", "--source", "ci", "--format", "generic", writeSecurityReport(t, securityGenericReport))...)
	mustRun(t, sec("record", "--source", "gitleaks", writeSecurityReport(t, securityGitleaksReport))...) // a repeat bumps the count

	list := decodeJSON[securityDocument](t, mustRun(t, sec("list", "--json")...))
	if list.Counts["total"] != 2 || len(list.Findings) != 2 {
		t.Fatalf("list = %+v", list)
	}
	var leakID string
	for _, f := range list.Findings {
		if f.Kind == "secret_leak" {
			leakID = f.FindingID
			if f.Severity != "critical" || f.OccurrenceCount != 2 || f.FilePath != "cfg/app.env" || f.Detail != nil {
				t.Errorf("leak finding = %+v", f)
			}
		}
	}
	cves := decodeJSON[securityDocument](t, mustRun(t, sec("list", "--kind", "cve", "--severity", "high", "--json")...))
	if len(cves.Findings) != 1 || cves.Findings[0].PackageName != "example.com/lib" {
		t.Fatalf("filtered list = %+v", cves)
	}

	show := decodeJSON[securityDocument](t, mustRun(t, sec("show", "--json", leakID)...))
	if show.Finding == nil || show.Finding.FindingID != leakID {
		t.Fatalf("show = %+v", show)
	}
	status := decodeJSON[securityDocument](t, mustRun(t, sec("status", "--json")...))
	if status.Counts["open"] != 2 || status.Counts["open_secret_leaks"] != 1 || status.Counts["severity.critical"] != 1 {
		t.Fatalf("status counts = %v", status.Counts)
	}

	for _, argv := range [][]string{sec("list"), sec("show", leakID), sec("status"), sec("list", "--json")} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK {
			t.Fatalf("%v = %d: %s", argv, code, errOut)
		}
		assertNoSecurityEcho(t, strings.Join(argv, " ")+" stdout", out)
		assertNoSecurityEcho(t, strings.Join(argv, " ")+" stderr", errOut)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(layout.RepoDir, securityStoreName)
	stored, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("standalone store not written under the repo dir: %v", err)
	}
	assertNoSecurityEcho(t, "security.sqlite", string(stored))

	// The rows sit under the repo key the standalone SecurityFlow reads, so
	// the flow sees and dedupes against them.
	st, err := hubstore.OpenSecuritySQLite(context.Background(), storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	rows, err := st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{HubRepoID: layout.RepoKey})
	if err != nil {
		t.Fatal(err)
	}
	if all, err := st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{}); err != nil || len(rows) != 2 || len(all) != 2 {
		t.Fatalf("findings under repo key %q = %d of %d (err %v), want 2 of 2", layout.RepoKey, len(rows), len(all), err)
	}
}

func TestSecurityReadsOfAnUnrecordedRepositoryAreEmptyAndCreateNothing(t *testing.T) {
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")
	status := decodeJSON[securityDocument](t, mustRun(t, "--repo", repo, "security", "status", "--json"))
	if status.Counts["open"] != 0 || status.Mode != securityModeStandalone {
		t.Fatalf("status = %+v", status)
	}
	if out := mustRun(t, "--repo", repo, "security", "list"); !strings.Contains(out, "no security findings") {
		t.Fatalf("list = %q", out)
	}
	if code, _, errOut := runCapture(t, "--repo", repo, "security", "show", "missing"); code != exitHubRefused || !strings.Contains(errOut, "no such security finding") {
		t.Fatalf("show missing = %d %q", code, errOut)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(layout.RepoDir, securityStoreName)); !os.IsNotExist(err) {
		t.Fatalf("a read created the standalone store: %v", err)
	}
}

func TestSecurityRotateAndAuditTriggerRefuseWithoutHub(t *testing.T) {
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")
	code, out, errOut := runCapture(t, "--repo", repo, "security", "rotate", "--rule", "kv-app")
	if code == exitOK || out != "" || !strings.Contains(errOut, "only on lotan-server") {
		t.Fatalf("rotate = %d stdout %q stderr %q, want a clean refusal", code, out, errOut)
	}
	code, _, errOut = runCapture(t, "--repo", repo, "security", "audit")
	if code == exitOK || !strings.Contains(errOut, "only on lotan-server") {
		t.Fatalf("audit = %d stderr %q, want a clean refusal", code, errOut)
	}
	if mustRun(t, "--repo", repo, "security", "audit", "--list") == "" {
		t.Fatal("audit --list printed nothing")
	}
	for _, argv := range [][]string{
		{"security"}, {"security", "frobnicate"}, {"--repo", repo, "security", "rotate"},
		{"--repo", repo, "security", "list", "--kind", "bogus"}, {"--repo", repo, "security", "record", "--source", "gitleaks"},
		{"--repo", repo, "security", "record", "--source", "dependabot", "-"},
	} {
		if code, _, _ := runCapture(t, argv...); code != exitUsage {
			t.Errorf("%v = %d, want usage exit %d", argv, code, exitUsage)
		}
	}
	// A record with no FILE is a usage refusal, not a failed file open.
	if _, _, errOut := runCapture(t, "--repo", repo, "security", "record", "--source", "gitleaks"); !strings.Contains(errOut, "usage:") || strings.Contains(errOut, "reading the report") {
		t.Errorf("record without FILE stderr = %q, want the usage text", errOut)
	}
}

func TestSecurityHubVerbsCallTheSecurityAPI(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantMethod string
		wantURI    string
		reply      string
		wantText   string
	}{
		{"status", []string{"status"}, "GET", "/api/v1/repos/acme%2Fapp/security/summary",
			`{"openTotal":3,"openSecretLeaks":1,"bySeverity":{"high":2,"critical":1},"byKind":{"cve":2,"secret_leak":1},"pendingRotations":1,"audits":[]}`,
			"open findings: 3 (secret leaks: 1)"},
		{"list", []string{"list", "--kind", "cve", "--severity", "high"}, "GET", "/api/v1/repos/acme%2Fapp/security/findings?kind=cve&severity=high",
			`{"findings":[{"findingId":"f-1","kind":"cve","severity":"high","status":"open","title":"bad thing","packageName":"lib"}]}`,
			"f-1  high     cve         open      bad thing (lib)"},
		{"show", []string{"show", "f-1"}, "GET", "/api/v1/repos/acme%2Fapp/security/findings/f-1",
			`{"findingId":"f-1","kind":"cve","severity":"high","status":"open","title":"bad thing","occurrenceCount":2}`,
			"occurrences:      2"},
		{"audit", []string{"audit"}, "POST", "/api/v1/repos/acme%2Fapp/security/audit",
			`{"auditId":"a-1","triggerKind":"manual","status":"scheduled","beadId":"b-9"}`,
			"audit a-1: scheduled (bead b-9)"},
		{"audit list", []string{"audit", "--list"}, "GET", "/api/v1/repos/acme%2Fapp/security/summary",
			`{"audits":[{"auditId":"a-1","triggerKind":"scheduled","status":"completed","findingsCount":2}]}`,
			"a-1  completed"},
		{"rotate", []string{"rotate", "--rule", "kv-app", "--force", "--finding", "f-1"}, "POST", "/api/v1/repos/acme%2Fapp/security/rotate",
			`{"rotationId":"rot-1","ruleName":"kv-app","triggerKind":"manual","backend":"vault_kv_v2","status":"succeeded","verifyPassed":true}`,
			"rotation rot-1: rule kv-app succeeded via vault_kv_v2, verify passed=true"},
		{"rotate list", []string{"rotate", "--list", "--rule", "kv-app"}, "GET", "/api/v1/repos/acme%2Fapp/security/rotations?rule=kv-app",
			`{"rotations":[{"rotationId":"rot-1","ruleName":"kv-app","backend":"adapter","status":"failed"}]}`,
			"rotation rot-1: rule kv-app failed via adapter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := startActionHub(t, 200, tc.reply)
			args := append([]string{"security"}, tc.args...)
			args = append(args, "--hub-repo", "acme/app")
			out := mustRun(t, args...)
			method, uri, auth, body, hits := rec.got()
			if hits != 1 || method != tc.wantMethod || uri != tc.wantURI || auth != "Bearer "+supervisorTestToken {
				t.Fatalf("hub saw %d x %s %s auth %q, want %s %s with the admin token", hits, method, uri, auth, tc.wantMethod, tc.wantURI)
			}
			if tc.name == "rotate" && body != `{"findingId":"f-1","force":true,"leaseId":"","previousAccessor":"","rule":"kv-app"}` {
				t.Errorf("rotate body = %s", body)
			}
			if !strings.Contains(out, tc.wantText) {
				t.Errorf("output %q lacks %q", out, tc.wantText)
			}
			doc := decodeJSON[securityDocument](t, mustRun(t, append(args, "--json")...))
			if doc.Schema != security.SchemaCLI || doc.Mode != securityModeHub || doc.Repo != "acme/app" {
				t.Errorf("json = %+v", doc)
			}
		})
	}
}

func TestSecurityHubRecordPostsOnlyRedactedFindings(t *testing.T) {
	rec := startActionHub(t, 200, `{"hubRepoId":"acme/app","received":1,"stored":1,"findingIds":["f-1"]}`)
	out := mustRun(t, "security", "record", "--source", "gitleaks", "--commit-sha", "abcdef1234567", "--hub-repo", "acme/app",
		writeSecurityReport(t, securityGitleaksReport))
	method, uri, _, body, hits := rec.got()
	if hits != 1 || method != "POST" || uri != "/api/v1/security/ingest/gitleaks?commit_sha=abcdef1234567&format=generic&hub_repo_id=acme%2Fapp" {
		t.Fatalf("hub saw %d x %s %s", hits, method, uri)
	}
	assertNoSecurityEcho(t, "posted body", body)
	for _, want := range []string{`"schema":"lotan.security.finding/v1"`, `"kind":"secret_leak"`, `"file_path":"cfg/app.env"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	if !strings.Contains(out, "recorded 1 of 1 finding(s) from gitleaks (hub)") {
		t.Errorf("output = %q", out)
	}
}

func TestSecurityHubRefusalExitsNonZeroWithTheHubReason(t *testing.T) {
	startActionHub(t, 409, `{"error":"rotation-cooldown","message":"rule kv-app is cooling down"}`)
	code, out, errOut := runCapture(t, "security", "rotate", "--rule", "kv-app", "--hub-repo", "acme/app", "--json")
	if code != exitHubRefused || !strings.Contains(errOut, "rule kv-app is cooling down") {
		t.Fatalf("rotate = %d stderr %q", code, errOut)
	}
	if doc := decodeJSON[securityDocument](t, out); doc.Command != "rotate" || !strings.Contains(doc.Message, "cooling down") {
		t.Errorf("json refusal = %+v", doc)
	}
}

func TestSecurityHubRefusalRedactsSecretsFromStderr(t *testing.T) {
	const token = "ghp_HUBLEAKZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	body := `{"error":"rotation_failed","message":"vault said token=` + token + `","rotation":{"rotationId":"r1","ruleName":"kv-app","status":"failed"}}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{"rotation attempt", body},
		{"plain refusal", `{"error":"rotation_failed","message":"vault said token=` + token + `"}`},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s json=%v", tc.name, asJSON), func(t *testing.T) {
				startActionHub(t, 409, tc.body)
				args := []string{"security", "rotate", "--rule", "kv-app", "--hub-repo", "acme/app"}
				if asJSON {
					args = append(args, "--json")
				}
				code, out, errOut := runCapture(t, args...)
				if code != exitHubRefused || !strings.Contains(errOut, "rotation_failed") {
					t.Fatalf("rotate = %d stderr %q", code, errOut)
				}
				if strings.Contains(errOut, token) || strings.Contains(out, token) {
					t.Errorf("raw token leaked: stdout %q stderr %q", out, errOut)
				}
			})
		}
	}
}

func TestSecurityRecordOfGitleaksSARIFStoresALeakAndNeverTheToken(t *testing.T) {
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "https://github.com/Acme/App.git")
	sec := func(args ...string) []string { return append([]string{"--repo", repo, "security"}, args...) }
	shopify := "shpat_" + strings.Repeat("a1b2c3d4", 4)
	digitalOcean := "dop_v1_" + strings.Repeat("0f1e2d3c4b5a6978", 4)
	report := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gitleaks","rules":[
	  {"id":"shopify-access-token","shortDescription":{"text":"Shopify access token"}},
	  {"id":"digitalocean-access-token","shortDescription":{"text":"DigitalOcean OAuth access token"}}]}},"results":[
	  {"message":{"text":"shopify-access-token has detected secret for file src/shop.js."},"ruleId":"shopify-access-token",
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/shop.js"},"region":{"startLine":3,"snippet":{"text":"t = '%s'"}}}}]},
	  {"message":{"text":"digitalocean-access-token has detected secret for file do.env."},"ruleId":"digitalocean-access-token",
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"do.env"},"region":{"startLine":1,"snippet":{"text":"%s"}}}}]}]}]}`, shopify, digitalOcean)
	tokens := []string{shopify, digitalOcean}

	rec := decodeJSON[securityDocument](t, mustRun(t, sec("record", "--source", "gitleaks-sarif", "--format", "sarif", "--json", writeSecurityReport(t, report))...))
	if rec.Counts["stored"] != 2 {
		t.Fatalf("record = %+v", rec)
	}
	list := decodeJSON[securityDocument](t, mustRun(t, sec("list", "--json")...))
	if list.Counts["total"] != 2 {
		t.Fatalf("list = %+v", list)
	}
	for _, f := range list.Findings {
		if f.Kind != "secret_leak" || f.Detail != nil {
			t.Errorf("finding = %+v, want a secret_leak without detail", f)
		}
	}
	status := decodeJSON[securityDocument](t, mustRun(t, sec("status", "--json")...))
	if status.Counts["open_secret_leaks"] != 2 {
		t.Fatalf("status counts = %v", status.Counts)
	}
	for _, argv := range [][]string{sec("list"), sec("list", "--json"), sec("show", list.Findings[0].FindingID), sec("show", "--json", list.Findings[1].FindingID), sec("status")} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK {
			t.Fatalf("%v = %d: %s", argv, code, errOut)
		}
		for _, tok := range tokens {
			if strings.Contains(out+errOut, tok) {
				t.Errorf("%v echoes a raw token", argv)
			}
		}
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(filepath.Join(layout.RepoDir, securityStoreName))
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if strings.Contains(string(stored), tok) {
			t.Errorf("security.sqlite holds a raw token")
		}
	}
}

func TestSecurityRecordZeroEchoForStructuralFields(t *testing.T) {
	const aws, pw, rawType = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "Xk9!mQ2$vL7#pR4@zW", "hunter2-Xk9!mQ2$vL7#pR4@zW"
	noPart := func(what, out string) {
		t.Helper()
		for _, v := range []string{aws, pw, rawType} {
			for i := 0; i+6 <= len(v); i++ {
				if strings.Contains(out, v[i:i+6]) {
					t.Fatalf("%s echoes part %q of a fixture value", what, v[i:i+6])
				}
			}
		}
	}
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "https://github.com/Acme/App.git")
	sec := func(args ...string) []string { return append([]string{"--repo", repo, "security"}, args...) }

	leak := fmt.Sprintf(`{"schema":"lotan.security.finding/v1","findings":[{"kind":"secret_leak","severity":"critical",
"title":"leak %[2]s","external_id":%[1]q,"advisory_id":%[2]q,"aliases":[%[2]q],"package_name":%[2]q,"ecosystem":%[2]q,
"installed_version":%[2]q,"fixed_version":%[2]q,"secret_type":%[3]q,"rule_id":%[2]q}]}`, aws, pw, rawType)
	mustRun(t, sec("record", "--source", "ci", "--format", "generic", writeSecurityReport(t, leak))...)
	list := decodeJSON[securityDocument](t, mustRun(t, sec("list", "--json")...))
	if len(list.Findings) != 1 {
		t.Fatalf("list = %+v", list)
	}
	for _, argv := range [][]string{sec("list", "--json"), sec("show", list.Findings[0].FindingID)} {
		code, out, errOut := runCapture(t, argv...)
		if code != exitOK {
			t.Fatalf("%v = %d: %s", argv, code, errOut)
		}
		noPart(strings.Join(argv, " "), out+errOut)
	}

	// A fresh repository, so the store would hold only the refused finding.
	repo = gitRepoAt(t, t.TempDir(), "other", "https://github.com/Acme/Other.git")
	sast := fmt.Sprintf(`{"schema":"lotan.security.finding/v1","findings":[{"kind":"sast","severity":"high",
"title":"SQL built from input","rule_id":"G201","installed_version":%q}]}`, pw)
	code, out, errOut := runCapture(t, "--repo", repo, "security", "record", "--source", "ci", "--format", "generic", writeSecurityReport(t, sast))
	if code != exitError || !strings.Contains(errOut, "raw secret") || !strings.Contains(errOut, "installed_version") {
		t.Fatalf("record sast = %d %q %q, want exit 2 naming installed_version", code, out, errOut)
	}
	noPart("record sast", out+errOut)
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(layout.RepoDir, securityStoreName)
	if _, err := os.Stat(storePath); err == nil {
		st, err := hubstore.OpenSecuritySQLite(context.Background(), storePath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		if rows, err := st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{}); err != nil || len(rows) != 0 {
			t.Fatalf("refused finding stored: %d rows, %v", len(rows), err)
		}
	}
}
