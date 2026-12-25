package security

import (
	"fmt"
	"strings"
	"testing"
)

// Fake tokens in the shapes real providers issue, assembled at run time.
var (
	fakeShopifyToken = "shpat_" + strings.Repeat("a1b2c3d4", 4)
	fakeDOToken      = "dop_v1_" + strings.Repeat("0f1e2d3c4b5a6978", 4)
	fakeTruffleToken = "ghp_" + strings.Repeat("Zy9", 12)
)

func secretScannerTokens() []string {
	return []string{fakeShopifyToken, fakeDOToken, fakeTruffleToken}
}

// gitleaksSARIF mirrors `gitleaks detect --report-format sarif`: rules carry
// only an id and a description, no tags, and each result's region snippet and
// message hold the matched secret.
func gitleaksSARIF() string {
	result := func(rule, file string, line int, secret string) string {
		return fmt.Sprintf(`{"message":{"text":"%s has detected secret for file %s."},"ruleId":%q,
	  "locations":[{"physicalLocation":{"artifactLocation":{"uri":%q},"region":{"startLine":%d,"startColumn":9,"endLine":%d,"endColumn":70,"snippet":{"text":%q}}}}],
	  "partialFingerprints":{"commitSha":"4f1c2d3e5a6b","email":"dev@example.com","author":"Dev","date":"2024-05-01T10:00:00Z","commitMessage":"add %s"}}`,
			rule, file, rule, file, line, line, secret, secret)
	}
	return `{"$schema":"https://json.schemastore.org/sarif-2.1.0.json","version":"2.1.0","runs":[{"tool":{"driver":{"name":"gitleaks","semanticVersion":"v8.18.4","informationUri":"https://github.com/gitleaks/gitleaks","rules":[
	  {"id":"shopify-access-token","shortDescription":{"text":"Shopify access token"}},
	  {"id":"digitalocean-access-token","shortDescription":{"text":"DigitalOcean OAuth access token"}},
	  {"id":"github-pat","shortDescription":{"text":"GitHub Personal Access Token"}}]}},
	"results":[` + strings.Join([]string{
		result("shopify-access-token", "src/shop.js", 3, "const t = '"+fakeShopifyToken+"'"),
		result("digitalocean-access-token", "deploy/do.env", 1, "DO_TOKEN="+fakeDOToken),
		result("github-pat", "ci/push.sh", 7, "export GH="+fakeTruffleToken),
	}, ",") + `]}]}`
}

// trufflehogSARIF is TruffleHog findings converted to SARIF: rule ids are
// detector names (nothing secret-looking about "Github" or "Shopify"), and the
// message quotes the raw value.
func trufflehogSARIF() string {
	return `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"TruffleHog","version":"3.63.0","rules":[
	  {"id":"Shopify","name":"Shopify","shortDescription":{"text":"Shopify credential"}},
	  {"id":"Github","name":"Github"}]}},
	"results":[
	  {"ruleId":"Shopify","level":"error","message":{"text":"Verified Shopify credential ` + fakeShopifyToken + ` in src/shop.js"},
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/shop.js"},"region":{"startLine":3,"snippet":{"text":"` + fakeShopifyToken + `"}}}}]},
	  {"ruleId":"Github","level":"error","message":{"text":"Unverified Github token ` + fakeTruffleToken + `"},
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"ci/push.sh"},"region":{"startLine":7,"snippet":{"text":"export GH=` + fakeTruffleToken + `"}}}}]}]}]}`
}

func TestParseSARIFOfSecretScannersIsSecretLeakWithNoSnippetOrMessage(t *testing.T) {
	for name, report := range map[string]string{"gitleaks": gitleaksSARIF(), "trufflehog": trufflehogSARIF()} {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(SourceSARIF, []byte(report), ParseOptions{Repo: "o/r", CommitSHA: "abc1234"})
			if err != nil || len(got) < 2 {
				t.Fatalf("Parse = %d findings, %v", len(got), err)
			}
			for _, f := range got {
				if f.Kind != KindSecretLeak || f.Severity != SeverityCritical || len(f.Detail) != 0 || f.FilePath == "" || f.LineNumber == 0 {
					t.Errorf("finding = %+v, want a critical coordinates-only secret_leak", f)
				}
			}
			assertNoSecrets(t, marshal(t, got), secretScannerTokens()...)
		})
	}
}

func TestParseSARIFRuleNamingACredentialIsSecretLeak(t *testing.T) {
	secretIDs := []string{"stripe-access-token", "github-pat", "GitHubPAT", "ssh-key", "js/hardcoded-password", "jwt-none-alg", "aws-credentials", "generic-api-key", "AWS_SECRET"}
	plainIDs := []string{"js/xss", "go/path-traversal", "keyboard-shortcut", "patch-level", "py/sql-injection"}
	for _, id := range append(append([]string{}, secretIDs...), plainIDs...) {
		in := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"custom-analyzer"}},"results":[
		  {"ruleId":%q,"message":{"text":"found %s"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":1,"snippet":{"text":"x = '%s'"}}}}]}]}]}`,
			id, fakeShopifyToken, fakeShopifyToken)
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v", id, err)
		}
		isSecret := strings.Contains(strings.Join(secretIDs, " "), id)
		if (got[0].Kind == KindSecretLeak) != isSecret {
			t.Errorf("rule %q kind = %s, want secret_leak=%v", id, got[0].Kind, isSecret)
		}
		if isSecret && len(got[0].Detail) != 0 {
			t.Errorf("rule %q kept detail %v", id, got[0].Detail)
		}
		assertNoSecrets(t, marshal(t, got), fakeShopifyToken)
	}
	// A known static-analysis tool needs an exposure qualifier or CWE-798/259.
	tagged := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"CodeQL","rules":[{"id":"x/y","properties":{"tags":["security","external/cwe/cwe-798"]}}]}},"results":[
	  {"ruleId":"x/y","message":{"text":"m"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":1}}}]}]}]}`
	if got, err := Parse(SourceSARIF, []byte(tagged), ParseOptions{}); err != nil || got[0].Kind != KindSecretLeak {
		t.Fatalf("CWE-798 tag: %+v, %v", got, err)
	}
}

func TestKnownSASTRulesNamingACredentialWithoutExposureStaySASTAndEchoNothing(t *testing.T) {
	for tool, ids := range map[string][]string{
		"CodeQL":  {"js/missing-token-validation", "cs/web/missing-token-validation", "js/insufficient-password-hash", "js/jwt-missing-verification"},
		"Semgrep": {"python.django.security.audit.unvalidated-password.unvalidated-password", "password-reset-without-rate-limit"},
	} {
		for _, id := range ids {
			in := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":%q,"rules":[{"id":%q,"shortDescription":{"text":"CSRF token not validated"},"properties":{"tags":["security","external/cwe/cwe-352"]}}]}},"results":[
			  {"ruleId":%q,"message":{"text":"found %s"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":1,"snippet":{"text":"x = '%s'"}}}}]}]}]}`,
				tool, id, id, unshapedSecret, unshapedSecret)
			got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
			if err != nil || len(got) != 1 || got[0].Kind != KindSAST {
				t.Fatalf("%s %s: %+v %v", tool, id, got, err)
			}
			if got[0].Detail["snippet"] != "" {
				t.Errorf("%s %s kept a snippet: %v", tool, id, got[0].Detail)
			}
			assertNoSecrets(t, marshal(t, got), unshapedSecret)
		}
	}
	// A generic finding from a known tool with a credential rule that stays
	// sast keeps no free text and no producer title.
	f := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityHigh, Title: "token " + unshapedSecret, Source: "ci", RuleID: "js/missing-token-validation",
		Detail: map[string]string{"tool": "CodeQL", "snippet": unshapedSecret, "message": unshapedSecret}})
	if f.Kind != KindSAST || len(f.Detail) != 1 || f.Title != "js/missing-token-validation" {
		t.Fatalf("finding = %+v", f)
	}
	assertNoSecrets(t, marshal(t, f), unshapedSecret)
	shown := ScrubDetailJSON("sast", "ci", "js/missing-token-validation", `{"tool":"CodeQL","snippet":"`+unshapedSecret+`"}`)
	assertNoSecrets(t, marshal(t, shown), unshapedSecret)
}

func TestParseSARIFKeepsNoSnippetOrMessageUnlessToolIsKnownNotASecretScanner(t *testing.T) {
	report := func(tool string) string {
		return `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"` + tool + `","rules":[{"id":"js/xss"}]}},"results":[
		  {"ruleId":"js/xss","message":{"text":"matched ` + fakeShopifyToken + `"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":1,"snippet":{"text":"x = '` + fakeShopifyToken + `'"}}}}]}]}]}`
	}
	for _, tool := range []string{"mystery-scanner", ""} {
		got, err := Parse(SourceSARIF, []byte(report(tool)), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 || got[0].Kind != KindSAST {
			t.Fatalf("%q: %+v %v", tool, got, err)
		}
		if got[0].Detail["snippet"] != "" || got[0].Title != "js/xss" {
			t.Errorf("unknown tool %q kept matched text: %+v", tool, got[0])
		}
		assertNoSecrets(t, marshal(t, got), fakeShopifyToken)
	}
	got, err := Parse(SourceSARIF, []byte(report("Semgrep OSS")), ParseOptions{Repo: "o/r"})
	if err != nil || len(got) != 1 || got[0].Detail["snippet"] == "" {
		t.Fatalf("known SAST tool lost its snippet: %+v %v", got, err)
	}
	assertNoSecrets(t, marshal(t, got), fakeShopifyToken)
}

func TestScrubFindingTreatsSecretScannerSourceAsLeakAndDropsMatchedText(t *testing.T) {
	for _, src := range []string{"gitleaks-sarif", "trufflehog", "detect-secrets", "github-secret-scanning"} {
		f := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityMedium, Title: "x", Source: src, RuleID: "r",
			Detail: map[string]string{"snippet": "t = " + fakeShopifyToken}})
		if f.Kind != KindSecretLeak || len(f.Detail) != 0 {
			t.Errorf("source %s: %+v", src, f)
		}
	}
	// A generic finding from a tool not known to be a non-secret tool loses
	// matched-text keys but keeps its other detail.
	f := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityLow, Title: "x", Source: "ci", RuleID: "js/xss",
		Detail: map[string]string{"snippet": fakeShopifyToken, "Match": fakeShopifyToken, "reachability": "symbol"}})
	if f.Kind != KindSAST || len(f.Detail) != 1 || f.Detail["reachability"] != "symbol" {
		t.Fatalf("detail = %v", f.Detail)
	}
	// Stored rows from before this rule are filtered again when shown.
	if got := ScrubDetailJSON("sast", "gitleaks-sarif", "", `{"snippet":"`+fakeShopifyToken+`","tool":"gitleaks"}`); got != nil {
		t.Fatalf("legacy secret-scanner detail shown: %v", got)
	}
	if got := ScrubDetailJSON("sast", "ci", "js/xss", `{"snippet":"`+fakeShopifyToken+`","tool":"mystery"}`); len(got) != 0 {
		t.Fatalf("legacy unknown-tool detail = %v", got)
	}
}

// An odd-shaped value no redaction pattern recognises: only classification can
// keep it out of storage.
const unshapedSecret = "QQMARKD4n6Ti3Ls8Er1Gw"

func TestParseSARIFResolvesRuleByIndexWhenResultHasNoRuleID(t *testing.T) {
	rules := `[{"id":"js/xss"},{"id":"generic.secrets.security.detected-generic-api-key","shortDescription":{"text":"Generic API key"}}]`
	for name, ref := range map[string]string{
		"ruleIndex":  `"ruleIndex":1`,
		"rule.id":    `"rule":{"id":"generic.secrets.security.detected-generic-api-key"}`,
		"rule.index": `"rule":{"index":1}`,
	} {
		in := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"Semgrep OSS","rules":` + rules + `}},"results":[
		  {` + ref + `,"message":{"text":"Generic API Key detected: ` + unshapedSecret + `"},
		   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":2,"snippet":{"text":"k = '` + unshapedSecret + `'"}}}}]}]}]}`
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		if got[0].Kind != KindSecretLeak || got[0].RuleID != "generic.secrets.security.detected-generic-api-key" || len(got[0].Detail) != 0 {
			t.Errorf("%s: finding = %+v, want a secret_leak with the rule id and no detail", name, got[0])
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
}

func TestParseSARIFResolvesRuleThroughToolComponentAndFailsClosedWhenUnresolved(t *testing.T) {
	const tc = `"tool":{"driver":{"name":"CodeQL","rules":[{"id":"js/xss"}]},"extensions":[{"name":"codeql/javascript-queries","guid":"g-1","rules":[{"id":"js/hardcoded-credentials"}]}]}`
	for name, rule := range map[string]string{
		"extension index": `{"index":0,"toolComponent":{"index":0}}`,
		"extension guid":  `{"index":0,"toolComponent":{"guid":"g-1"}}`,
		"unknown comp":    `{"index":0,"toolComponent":{"index":7}}`,
		"index too big":   `{"index":9}`,
	} {
		in := `{"version":"2.1.0","runs":[{` + tc + `,"results":[{"rule":` + rule + `,"message":{"text":"Hard-coded credential ` + unshapedSecret + `"},
		  "locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":2,"snippet":{"text":"pw = ` + unshapedSecret + `"}}}}]}]}]}`
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.HasPrefix(name, "extension") && (got[0].Kind != KindSecretLeak || got[0].RuleID != "js/hardcoded-credentials") {
			t.Errorf("%s: finding = %+v, want secret_leak js/hardcoded-credentials", name, got[0])
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
}

func TestParseSARIFBareRuleIDResolvesThroughExtensionsAndFailsClosedWhenUndefined(t *testing.T) {
	const res = `"results":[{"ruleId":"custom/high-entropy-literal","message":{"text":"Literal ` + unshapedSecret + `"},
	  "locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.js"},"region":{"startLine":2,"snippet":{"text":"x = ` + unshapedSecret + `"}}}}]}]`
	for name, tool := range map[string]string{
		"extension rule tagged secret": `"tool":{"driver":{"name":"CodeQL","rules":[]},"extensions":[{"name":"codeql/javascript-queries","rules":[{"id":"custom/high-entropy-literal","properties":{"tags":["security","secret"]}}]}]}`,
		"rule defined nowhere":         `"tool":{"driver":{"name":"CodeQL","rules":[{"id":"js/xss"}]}}`,
		"run defines no rules":         `"tool":{"driver":{"name":"CodeQL"}}`,
	} {
		in := `{"version":"2.1.0","runs":[{` + tool + `,` + res + `}]}`
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 {
			t.Fatalf("%s: %v", name, err)
		}
		if got[0].Detail["snippet"] != "" || strings.Contains(got[0].Title, "Literal") {
			t.Errorf("%s: kept matched text: %+v", name, got[0])
		}
		if strings.HasPrefix(name, "extension") && got[0].Kind != KindSecretLeak {
			t.Errorf("%s: kind = %s, want secret_leak", name, got[0].Kind)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
}

func TestParseSARIFRuleStatingCWE798OrHardcodedCredentialsIsSecretLeak(t *testing.T) {
	// gosec G101 names no credential in its id or tags.
	for name, rule := range map[string]string{
		"cwe relationship":    `{"id":"G101","name":"x","relationships":[{"target":{"id":"798","toolComponent":{"name":"CWE"}}}]}`,
		"short description":   `{"id":"G101","shortDescription":{"text":"Potential hardcoded credentials"}}`,
		"noun then qualifier": `{"id":"G101","shortDescription":{"text":"Password stored in plaintext"}}`,
	} {
		in := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gosec","rules":[` + rule + `]}},"results":[{"ruleId":"G101","message":{"text":"Potential hardcoded credentials ` + unshapedSecret + `"},
		  "locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.go"},"region":{"startLine":2,"snippet":{"text":"pw := \"` + unshapedSecret + `\""}}}}]}]}]}`
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 || got[0].Kind != KindSecretLeak || got[0].Detail["snippet"] != "" {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
	// Descriptions that merely mention a credential noun are not leaks.
	for _, text := range []string{"CSRF token not validated", "Password reset without rate limiting", "Exposed endpoint lacks CSRF token"} {
		rule := `{"id":"X1","shortDescription":{"text":"` + text + `"},"fullDescription":{"text":"` + text + `"}}`
		in := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"CodeQL","rules":[` + rule + `]}},"results":[{"ruleId":"X1","message":{"text":"` + text + `"},
		  "locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.go"},"region":{"startLine":2}}}]}]}]}`
		got, err := Parse(SourceSARIF, []byte(in), ParseOptions{Repo: "o/r"})
		if err != nil || len(got) != 1 || got[0].Kind == KindSecretLeak {
			t.Fatalf("%q: %+v %v", text, got, err)
		}
	}
}

func TestScrubFindingReclassifiesSecretResultsOfAnyKindAndDropsProducerTitle(t *testing.T) {
	cases := map[string]Finding{
		"scanner source": {Kind: KindCVE, Source: "trufflehog", RuleID: "Github"},
		"key rule":       {Kind: KindAppSecAudit, Source: "ci", RuleID: "private-key"},
		"secret-typed":   {Kind: KindSAST, Source: "ci", SecretType: "aws-secret"},
	}
	for name, f := range cases {
		f.Severity, f.Title = SeverityHigh, "leaked "+unshapedSecret
		f.Detail = map[string]string{"RawV2": unshapedSecret}
		got := ScrubFinding(f)
		if got.Kind != KindSecretLeak || len(got.Detail) != 0 {
			t.Errorf("%s: %+v, want a detail-free secret_leak", name, got)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
	// A CVE on a credential-library package is not a leak.
	cve := ScrubFinding(Finding{Kind: KindCVE, Severity: SeverityHigh, Title: "t", Source: "osv", AdvisoryID: "CVE-2024-1", PackageName: "jwt-go"})
	if cve.Kind != KindCVE {
		t.Fatalf("cve on package jwt-go reclassified: %+v", cve)
	}
}

func TestScrubFindingNamesEverySecretLeakFromRuleMetadataOnly(t *testing.T) {
	for name, f := range map[string]Finding{
		"filed as secret_leak": {Kind: KindSecretLeak, Source: "trufflehog", RuleID: "Slack"},
		"tool key case":        {Kind: KindSAST, Source: "ci", RuleID: "Slack", Detail: map[string]string{"Tool": "TruffleHog", "RawV2": unshapedSecret}},
		"tool_name key":        {Kind: KindSAST, Source: "ci", RuleID: "Slack", Detail: map[string]string{"tool_name": "TruffleHog", "RawV2": unshapedSecret}},
		"toolName key":         {Kind: KindSAST, Source: "ci", RuleID: "Slack", Detail: map[string]string{"toolName": "TruffleHog"}},
		"scanner key":          {Kind: KindSAST, Source: "ci", RuleID: "Slack", Detail: map[string]string{"scanner": "TruffleHog"}},
	} {
		f.Severity, f.Title = SeverityCritical, "Verified Slack "+unshapedSecret
		got := ScrubFinding(f)
		if got.Kind != KindSecretLeak || got.Title != "Secret detected: Slack" || len(got.Detail) != 0 {
			t.Errorf("%s: %+v, want a detail-free secret_leak titled from the rule", name, got)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}
}

func TestScrubFindingKeepsCVEWithCredentialNamedAdvisoryRuleID(t *testing.T) {
	cve := ScrubFinding(Finding{Kind: KindCVE, Severity: SeverityHigh, Title: "t", Source: "snyk", RuleID: "SNYK-JS-JSONWEBTOKEN-3180022", AdvisoryID: "CVE-2022-23529", PackageName: "jsonwebtoken"})
	if cve.Kind != KindCVE {
		t.Fatalf("cve with credential-named rule id reclassified: %+v", cve)
	}
	bare := ScrubFinding(Finding{Kind: KindCVE, Severity: SeverityHigh, Title: "t", Source: "snyk", RuleID: "SNYK-JS-JSONWEBTOKEN-3180022"})
	if bare.Kind != KindCVE {
		t.Fatalf("cve without package metadata reclassified by rule id: %+v", bare)
	}
}

func TestScrubDetailOfUnknownToolKeepsOnlyStructuralKeys(t *testing.T) {
	detail := map[string]string{"tool": "mystery", "reachability": "symbol", "RawV2": unshapedSecret, "found": unshapedSecret, "sample": unshapedSecret}
	got := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityLow, Title: "x", Source: "ci", RuleID: "js/xss", Detail: detail})
	if len(got.Detail) != 1 || got.Detail["reachability"] != "symbol" {
		t.Fatalf("detail = %v, want only reachability", got.Detail)
	}
	shown := ScrubDetailJSON("sast", "ci", "js/xss", `{"tool":"mystery","RawV2":"`+unshapedSecret+`","found":"`+unshapedSecret+`"}`)
	assertNoSecrets(t, marshal(t, got)+marshal(t, shown), unshapedSecret)
}

// Values under tool identity keys classify the finding but are kept only when
// they name a known non-secret tool: ESLint's per-message "source" is code.
func TestToolIdentityDetailValuesAreKeptOnlyAsKnownToolNames(t *testing.T) {
	batch := `{"schema":"lotan.security.finding/v1","repo":"o/r","source":"ci","findings":[
	  {"kind":"sast","severity":"low","title":"eval","rule_id":"no-eval","detail":{"tool":"eslint","source":"eval(fetchWith(` + unshapedSecret + `))"}},
	  {"kind":"sast","severity":"low","title":"r2","rule_id":"R2","detail":{"tool":"mystery","product":"x` + unshapedSecret + `","detected_by":"conn(` + unshapedSecret + `)"}}]}`
	got, err := Parse(SourceGeneric, []byte(batch), ParseOptions{Repo: "o/r", Source: "ci"})
	if err != nil || len(got) != 2 {
		t.Fatalf("Parse = %+v, %v", got, err)
	}
	if got[0].Detail["tool"] != "eslint" || len(got[0].Detail) != 1 || len(got[1].Detail) != 0 {
		t.Fatalf("detail = %v / %v, want only the known tool name", got[0].Detail, got[1].Detail)
	}
	shown := ScrubDetailJSON("sast", "ci", "R2", `{"tool":"mystery","product":"x`+unshapedSecret+`","detected_by":"conn(`+unshapedSecret+`)"}`)
	assertNoSecrets(t, marshal(t, got)+marshal(t, shown), unshapedSecret)
}

func TestScrubFindingKnownToolWithoutResolvedRuleKeepsNoFreeText(t *testing.T) {
	const raw = "QAXLEAKzq8vR2mKp4Lx9TnW7sYb3Hc"
	// The rule is only named by a detail key: it classifies as a secret leak.
	byCheck := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityHigh, Title: "semgrep result", Source: "ci",
		Detail: map[string]string{"tool": "semgrep", "check_id": "generic.secrets.security.detected-generic-secret", "lines": raw}})
	if byCheck.Kind != KindSecretLeak {
		t.Fatalf("kind = %s, want secret_leak", byCheck.Kind)
	}
	// No rule at all: the rule is unresolved, so only structural keys remain.
	unresolved := ScrubFinding(Finding{Kind: KindSAST, Severity: SeverityHigh, Title: "semgrep result", Source: "ci",
		Detail: map[string]string{"tool": "semgrep", "lines": raw}})
	if len(unresolved.Detail) != 1 || unresolved.Detail["tool"] != "semgrep" {
		t.Fatalf("detail = %v, want only tool", unresolved.Detail)
	}
	shown := ScrubDetailJSON("sast", "ci", "", `{"tool":"semgrep","lines":"`+raw+`"}`)
	assertNoSecrets(t, marshal(t, byCheck)+marshal(t, unresolved)+marshal(t, shown), raw)
}

func TestScrubFindingKeepsNoProducerTextThatMayQuoteAToken(t *testing.T) {
	leaks := map[string]Finding{
		"source detail key":      {Kind: KindSAST, Source: "ci", RuleID: "R7", Detail: map[string]string{"source": "gitleaks"}},
		"detected_by detail key": {Kind: KindSAST, Source: "ci", RuleID: "R7", Detail: map[string]string{"detected_by": "GitGuardian"}},
		"product detail key":     {Kind: KindAppSecAudit, Source: "ci", RuleID: "R7", Detail: map[string]string{"Product": "GitGuardian"}},
		"Detected-By detail key": {Kind: KindSAST, Source: "ci", RuleID: "R7", Detail: map[string]string{"Detected-By": "GitHub Secret Scanning"}},
		"title states exposure":  {Kind: KindSAST, Source: "ci", RuleID: "R23", Title: "Hardcoded password " + unshapedSecret},
	}
	for name, f := range leaks {
		f.Severity = SeverityLow
		if f.Title == "" {
			f.Title = "Found " + unshapedSecret
		}
		got := ScrubFinding(f)
		if got.Kind != KindSecretLeak || got.Title != "Secret detected: "+f.RuleID {
			t.Errorf("%s: %+v, want a secret_leak titled from the rule", name, got)
		}
		if strings.HasPrefix(name, "title") != (got.Severity != SeverityCritical) {
			t.Errorf("%s: severity = %s; only a secret scanner's leak is raised to critical", name, got.Severity)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret)
	}

	// Free text that stays sast is kept only from a known tool with an
	// identified rule, and only when it carries nothing token-like.
	cases := map[string]struct {
		f         Finding
		wantTitle string
		wantLines bool
	}{
		"known tool, clean text": {Finding{RuleID: "python.lang.security.audit.eval", Title: "Use of eval",
			Detail: map[string]string{"tool": "semgrep", "lines": "eval(user_input)"}}, "Use of eval", true},
		"known tool, token in text": {Finding{RuleID: "python.lang.security.audit.eval", Title: "eval of " + unshapedSecret,
			Detail: map[string]string{"tool": "semgrep", "lines": "eval('" + unshapedSecret + "')"}}, "python.lang.security.audit.eval", false},
		"unknown tool": {Finding{RuleID: "js/xss", Title: "XSS via hunter2",
			Detail: map[string]string{"tool": "mystery"}}, "js/xss", false},
		"no rule": {Finding{Title: "semgrep says hunter2", Detail: map[string]string{"tool": "semgrep", "lines": "hunter2"}}, "Security finding", false},
		"secret word in eslint source": {Finding{RuleID: "no-eval", Title: "Use of eval",
			Detail: map[string]string{"tool": "eslint", "source": "const clientSecret = eval(hunter2)"}}, "no-eval", false},
		"credentials path in source": {Finding{RuleID: "python.lang.security.audit.eval", Title: "Use of eval",
			Detail: map[string]string{"tool": "semgrep", "source": "src/auth/credentials.py"}}, "python.lang.security.audit.eval", false},
		"tool merely containing a known name": {Finding{RuleID: "R1", Title: "Use of eval",
			Detail: map[string]string{"tool": "mykicsfork", "lines": "hunter2"}}, "R1", false},
	}
	for name, c := range cases {
		c.f.Kind, c.f.Severity, c.f.Source = KindSAST, SeverityLow, "ci"
		got := ScrubFinding(c.f)
		if got.Kind != KindSAST || got.Title != c.wantTitle || (got.Detail["lines"] != "") != c.wantLines {
			t.Errorf("%s: %+v, want title %q and lines kept=%v", name, got, c.wantTitle, c.wantLines)
		}
		assertNoSecrets(t, marshal(t, got), unshapedSecret, "hunter2")
	}
}

// Detail key names, structural values and rule ids are producer text too.
func TestScrubFindingTokenChecksKeysStructuralValuesAndRuleNames(t *testing.T) {
	const keyTok, catTok, verTok, dotTok = "AKEYn6Ti3Ls8Er1GwZq7", "BCATn6Ti3Ls8Er1GwZq7", "QVERTOKa1b2c3d4e5f6g7", "DDOT.n6Ti3Ls8.Er1GwZq7.x9"
	const symTok, pinTok = "Xk9!mQ2$vL7#pR4@zW", "8302917465029384"
	cases := map[string]struct {
		f         Finding
		wantTitle string
		wantKeys  []string
	}{
		"key name": {Finding{Kind: KindSAST, RuleID: "python.lang.pickle", Title: "Insecure deserialization",
			Detail: map[string]string{"tool": "semgrep", keyTok: "1"}}, "Insecure deserialization", []string{"tool"}},
		"structural values": {Finding{Kind: KindSAST, RuleID: "R7", Title: "Weak hash",
			Detail: map[string]string{"tool": "semgrep", "category": catTok, "tool_version": verTok, "confidence": "HIGH"}}, "Weak hash", []string{"tool", "confidence"}},
		"dotted token": {Finding{Kind: KindSAST, RuleID: "R7", Title: "Weak hash " + dotTok,
			Detail: map[string]string{"tool": "semgrep", "lines": dotTok}}, "R7", []string{"tool"}},
		"rule only in detail": {Finding{Kind: KindSecretLeak, Title: "x",
			Detail: map[string]string{"rule_id": "aws-key"}}, "Secret detected", nil}, // a leak's title names only kept output fields
		"rule id is a token": {Finding{Kind: KindSAST, RuleID: catTok, Title: "x", Detail: map[string]string{"tool": "mystery"}}, "Security finding", nil},
		"symbol password": {Finding{Kind: KindSAST, RuleID: "R7", Title: "Raw query built with " + symTok,
			Detail: map[string]string{"tool": "semgrep", "lines": `engine = connect("db", "svc", "` + symTok + `")`, "path": "src/app/handlers/user_db.py"}}, "R7", []string{"tool", "path"}},
		"token cut at the limit": {Finding{Kind: KindSAST, RuleID: "R7", Title: strings.Repeat("x ", (MaxTitleBytes-14)/2) + unshapedSecret,
			Detail: map[string]string{"tool": "semgrep", "lines": strings.Repeat("y ", (MaxFieldBytes-14)/2) + unshapedSecret}}, "R7", []string{"tool"}},
		"digit run": {Finding{Kind: KindSAST, RuleID: "R7", Title: "Weak hash",
			Detail: map[string]string{"tool": "semgrep", "lines": "pin = " + pinTok}}, "Weak hash", []string{"tool"}},
	}
	for name, c := range cases {
		c.f.Severity, c.f.Source = SeverityLow, "ci"
		got := ScrubFinding(c.f)
		if got.Title != c.wantTitle || len(got.Detail) != len(c.wantKeys) {
			t.Errorf("%s: title %q detail %v, want %q with keys %v", name, got.Title, got.Detail, c.wantTitle, c.wantKeys)
		}
		for _, k := range c.wantKeys {
			if _, ok := got.Detail[k]; !ok {
				t.Errorf("%s: lost key %s: %v", name, k, got.Detail)
			}
		}
		got.RuleID = "" // the rule id itself is a coordinate the producer chose
		assertNoSecrets(t, marshal(t, got), keyTok, catTok, verTok, dotTok, symTok, pinTok, unshapedSecret[:14])
	}
}
