package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// now is the fixed clock every synthetic audit runs at.
var now = time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)

const specCLI = `# cli Specification

## Requirements

### Requirement: Epic closeout
The scheduler closes an epic.

#### Scenario: Closes
- **WHEN** x
- **THEN** y

### Requirement: Drain   proxy
A worker proxies drains.

#### Scenario: Proxies
- **WHEN** x
- **THEN** y
`

const harness = `package itest_test

import (
	"testing"
	"time"

	"example.com/m/internal/itest"
)

func WaitFor(t testing.TB, d time.Duration, cond func() bool) {
	for !cond() {
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHarness(t *testing.T) {
	itest.Register(t, itest.Scenario{ID: "IT-HARN-01", Boundary: "harness", Invariant: "wiring:registry"})
}
`

const seamCond = `package itest_test

import (
	"testing"

	"example.com/m/internal/itest"
)

func TestCloseout(t *testing.T) {
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-COND-01",
		Boundary: "conductor",
		SpecRefs: []string{"openspec/specs/lotan/cli/spec.md#Epic closeout"},
	})
	_ = ctx
	_ = "testdata/conductor/IT-COND-01.golden.json"
}

func TestSupervisorPlugin(t *testing.T) {
	itest.Register(t, itest.Scenario{ID: "IT-SUP-01", Boundary: "supervisor", Invariant: "wiring:supervisor-backings"})
}
`

// baseRepo is a synthetic repository the audit passes clean against
// baseManifest: every structural surface, one spec, three scenarios, one
// referenced fixture and the WaitFor sleep.
func baseRepo() fstest.MapFS {
	files := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n",
		"internal/config/types.go": "package config\n\ntype Config struct {\n" +
			"\tRepoRoot string `toml:\"repo_root\"`\n\tPoll float64 `toml:\"poll\"`\n" +
			"\tServer Server `toml:\"server\"`\n\tGit Git `toml:\"git\"`\n\tretired []string\n}\n\ntype Server struct{}\ntype Git struct{}\n",
		"internal/config/enterprise.go": "package config\n\nvar committableKeys = func() [][]string {\n" +
			"\tdotted := []string{\"poll\", \"git.signoff\"}\n\t_ = dotted\n\treturn nil\n}()\n",
		"internal/config/plugins.go": "package config\n\ntype D struct{ Name string }\n\nfunc BuiltinSupervisorPlugins() []D {\n" +
			"\tb := func(name string) D { return D{Name: name} }\n\treturn []D{b(\"alpha\"), b(\"beta\")}\n}\n",
		"internal/hubserver/http.go": "package hubserver\n\nimport \"net/http\"\n\nfunc routes(m *http.ServeMux, h http.HandlerFunc) {\n" +
			"\tm.HandleFunc(\"GET /healthz\", h)\n\tm.HandleFunc(\"GET /api/v1/clients\", h)\n\tm.Handle(\"/\", h)\n}\n",
		"proto/lotan/hub/v1/hub.proto": "syntax = \"proto3\";\nservice HubService {\n  rpc Register(A) returns (B);\n  rpc Connect(stream A) returns (stream B);\n}\n",
		"internal/sandbox/sandbox.go":  "package sandbox\n\nconst ProxyBridgeSubcommand = \"_bridge\"\n",
		"internal/cli/names.go":        "package cli\n\nconst (\n\ttickSubcommand = \"tick\"\n\tother = 3\n)\n",
		"internal/cli/dispatch.go": "package cli\n\nfunc commandHandlers() map[string]func() {\n" +
			"\treturn map[string]func(){\n\t\ttickSubcommand: nil,\n\t\t\"literal\": nil,\n\t}\n}\n",
		"internal/cli/main.go": "package cli\n\nimport \"example.com/m/internal/sandbox\"\n\nfunc run(command string) bool {\n" +
			"\treturn command == sandbox.ProxyBridgeSubcommand\n}\n",
		"openspec/specs/lotan/cli/spec.md":                         specCLI,
		"internal/itest/registry.go":                               "package itest\n",
		"internal/itest/harness_test.go":                           harness,
		"internal/itest/seam_conductor_test.go":                    seamCond,
		"internal/itest/testdata/README.md":                        "fixtures\n",
		"internal/itest/testdata/conductor/IT-COND-01.golden.json": "{}\n",
	}
	m := fstest.MapFS{}
	for p, s := range files {
		m[p] = &fstest.MapFile{Data: []byte(s)}
	}
	return m
}

func baseManifest() Manifest {
	return Manifest{
		Plugins: map[string]string{"alpha": "it:IT-SUP-01", "beta": "unit-only:beta is unit-tested"},
		Routes: map[string]Entry{
			"GET /healthz":        {Auth: AuthPublic, Coverage: "unit-only:liveness probe"},
			"GET /api/v1/clients": {Auth: AuthAdmin, Coverage: "unit-only:admin list"},
			"/":                   {Auth: AuthPublic, Coverage: "unit-only:static UI"},
		},
		RPCs: map[string]Entry{
			"Register": {Auth: AuthWorker, Coverage: "it:IT-COND-01"},
			"Connect":  {Auth: AuthWorker, Coverage: "unit-only:stream"},
		},
		Commands:     map[string]string{"tick": "it:IT-COND-01", "literal": coverOffline, "_bridge": "unit-only:bridge"},
		ConfigTables: map[string]string{"repo_root": TrustLocalOnly, "poll": TrustCommittable, "server": TrustLocalOnly, "git": TrustMixed},
	}
}

func audit(t *testing.T, fsys fs.FS, m Manifest) Report {
	t.Helper()
	r, err := Audit(Options{FS: fsys, Now: now, Manifest: m})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	return r
}

// findingsOf renders r's findings of one severity, one per line.
func findingsOf(r Report, severity string) string {
	var b strings.Builder
	for _, f := range r.Findings {
		if f.Severity == severity {
			fmt.Fprintf(&b, "%s %s:%d %s %v\n", f.Rule, f.File, f.Line, f.Message, f.Scenarios)
		}
	}
	return b.String()
}

// wantError asserts r fails with exactly one error finding of rule whose text
// contains every want.
func wantError(t *testing.T, r Report, rule string, want ...string) {
	t.Helper()
	errs := findingsOf(r, SeverityError)
	if r.ExitCode != exitFindings || strings.Count(errs, "\n") != 1 || !strings.HasPrefix(errs, rule+" ") {
		t.Fatalf("exit %d, errors:\n%s\nwant exactly one %s error", r.ExitCode, errs, rule)
	}
	for _, w := range want {
		if !strings.Contains(errs, w) {
			t.Errorf("error %q does not mention %q", errs, w)
		}
	}
}

func with(base fstest.MapFS, edits map[string]string) fstest.MapFS {
	m := maps.Clone(base)
	for p, s := range edits {
		if s == "" {
			delete(m, p)
			continue
		}
		m[p] = &fstest.MapFile{Data: []byte(s)}
	}
	return m
}

func TestAuditPassesACleanRepository(t *testing.T) {
	r := audit(t, baseRepo(), baseManifest())
	if r.ExitCode != exitClean || len(r.Findings) != 0 {
		t.Fatalf("exit %d, findings:\n%s%s", r.ExitCode, findingsOf(r, SeverityError), findingsOf(r, SeverityWarning))
	}
	if r.Tier1Scenarios != 3 {
		t.Errorf("tier1=%d, want 3", r.Tier1Scenarios)
	}

	// A repository without internal/itest audits zero scenarios; with no
	// it: coverage to bind, nothing fails.
	m := baseManifest()
	m.Plugins["alpha"], m.RPCs["Register"], m.Commands["tick"] = "unit-only:x", Entry{Auth: AuthWorker, Coverage: "unit-only:x"}, "unit-only:x"
	bare := baseRepo()
	for p := range bare {
		if strings.HasPrefix(p, itestDir+"/") {
			delete(bare, p)
		}
	}
	if r := audit(t, bare, m); r.ExitCode != exitClean || r.Tier1Scenarios != 0 {
		t.Fatalf("no internal/itest: exit %d tier1 %d:\n%s", r.ExitCode, r.Tier1Scenarios, findingsOf(r, SeverityError))
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Every integration scenario declares a verified spec or invariant binding
func TestAuditFailsBrokenScenarioMetadataAndBindings(t *testing.T) {
	scenarioFile := func(body string) map[string]string {
		return map[string]string{"internal/itest/seam_x_test.go": "package itest_test\n\nimport (\n\t\"testing\"\n\n\tit \"example.com/m/internal/itest\"\n)\n\nfunc TestX(t *testing.T) {\n\t" + body + "\n}\n"}
	}
	for _, tc := range []struct {
		name, body, rule string
		want             []string
	}{
		{"dangling requirement", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/cli/spec.md#Epic close-out"}})`,
			RuleSpecRef, []string{"IT-HUB-01", "Epic close-out", "seam_x_test.go:10"}},
		{"missing spec file", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/web/spec.md#Epic closeout"}})`,
			RuleSpecRef, []string{"no spec file"}},
		{"malformed SpecRef", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub", SpecRefs: []string{"docs/cli.md"}})`,
			RuleSpecRef, []string{"docs/cli.md"}},
		{"no binding", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub"})`, RuleSpecRef, []string{"neither"}},
		{"unknown invariant class", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub", Invariant: "speed:fast"})`, RuleSpecRef, []string{"speed:fast"}},
		{"duplicate ID", `it.Register(t, it.Scenario{ID: "IT-COND-01", Boundary: "hub", Invariant: "wiring:x"})`, RuleMetadata, []string{"duplicate", "IT-COND-01"}},
		{"bad ID", `it.Register(t, it.Scenario{ID: "hub-1", Boundary: "hub", Invariant: "wiring:x"})`, RuleMetadata, []string{"hub-1"}},
		{"unknown boundary", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "ui", Invariant: "wiring:x"})`, RuleMetadata, []string{`"ui"`}},
		{"bad regression bead", `it.Register(t, it.Scenario{ID: "IT-HUB-01", Boundary: "hub", Invariant: "wiring:x", RegressionBead: "JIRA-1"})`, RuleMetadata, []string{"JIRA-1"}},
		{"non-literal scenario", `s := it.Scenario{ID: "IT-HUB-01"}; it.Register(t, s)`, RuleMetadata, []string{"literal"}},
		{"non-literal field", `id := "IT-HUB-01"; it.Register(t, it.Scenario{ID: id, Boundary: "hub", Invariant: "wiring:x"})`, RuleMetadata, []string{"ID must be a string literal"}},
		{"empty drift acknowledgement", "// itaudit:drift-reviewed=\n\tit.Register(t, it.Scenario{ID: \"IT-HUB-01\", Boundary: \"hub\", Invariant: \"wiring:x\"})", RuleMetadata, []string{"drift-reviewed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, audit(t, with(baseRepo(), scenarioFile(tc.body)), baseManifest()), tc.rule, tc.want...)
		})
	}

	// The exact heading resolves through whitespace normalization, and an
	// unqualified Register call (dot import) is read the same way.
	ok := scenarioFile(`Register(t, Scenario{ID: "IT-HUB-01", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/cli/spec.md#Drain proxy"}})`)
	if r := audit(t, with(baseRepo(), ok), baseManifest()); r.ExitCode != exitClean || r.Tier1Scenarios != 4 {
		t.Fatalf("normalized heading: exit %d tier1 %d:\n%s", r.ExitCode, r.Tier1Scenarios, findingsOf(r, SeverityError))
	}
	// A function value reaching Register (a registry self-test feeding it
	// invalid metadata on purpose) is not a scenario.
	probe := scenarioFile(`register := it.Register; register(t, it.Scenario{ID: "bad"})`)
	if r := audit(t, with(baseRepo(), probe), baseManifest()); r.ExitCode != exitClean {
		t.Fatalf("aliased register: exit %d:\n%s", r.ExitCode, findingsOf(r, SeverityError))
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Tier-1 suite enforces runtime, count, sleep, quarantine, and fixture budgets
func TestAuditEnforcesTheTier1CountBudget(t *testing.T) {
	scenarios := func(n int, dir string) map[string]string {
		var b strings.Builder
		b.WriteString("package itest_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/internal/itest\"\n)\n\nfunc TestMany(t *testing.T) {\n")
		for i := range n {
			fmt.Fprintf(&b, "\titest.Register(t, itest.Scenario{ID: \"IT-BULK-%02d\", Boundary: \"live\", Invariant: \"wiring:x\"})\n", i+10)
		}
		b.WriteString("}\n")
		return map[string]string{dir + "/bulk_test.go": b.String()}
	}
	// The base repository already registers 3 Tier-1 scenarios.
	if r := audit(t, with(baseRepo(), scenarios(47, itestDir)), baseManifest()); r.ExitCode != exitClean || len(r.Findings) != 0 {
		t.Fatalf("50 scenarios: exit %d findings %v", r.ExitCode, r.Findings)
	}
	r := audit(t, with(baseRepo(), scenarios(48, itestDir)), baseManifest())
	if warn := findingsOf(r, SeverityWarning); r.ExitCode != exitClean || !strings.Contains(warn, "51 Tier-1 scenarios") {
		t.Fatalf("51 scenarios: exit %d, warnings %q; want a soft-limit warning and exit 0", r.ExitCode, warn)
	}
	wantError(t, audit(t, with(baseRepo(), scenarios(58, itestDir)), baseManifest()), RuleBudget, "61 Tier-1")
	// Live (Tier-2) scenarios are outside the Tier-1 budget.
	if r := audit(t, with(baseRepo(), scenarios(70, liveDir)), baseManifest()); r.ExitCode != exitClean || r.LiveScenarios != 70 {
		t.Fatalf("70 live scenarios: exit %d live %d", r.ExitCode, r.LiveScenarios)
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Tier-1 suite enforces runtime, count, sleep, quarantine, and fixture budgets
func TestAuditBansFixedSleepsOutsideWaitFor(t *testing.T) {
	for _, tc := range []struct{ name, file, src string }{
		{"in a scenario", "internal/itest/seam_x_test.go",
			"package itest_test\n\nimport \"time\"\n\nfunc helper() {\n\ttime.Sleep(time.Second)\n}\n"},
		{"in another harness function", harnessFile,
			strings.Replace(harness, "func TestHarness(t *testing.T) {", "func TestHarness(t *testing.T) {\n\ttime.Sleep(time.Millisecond)", 1)},
		{"through an import alias", "internal/itest/live/seam_x_test.go",
			"package itestlive_test\n\nimport clock \"time\"\n\nfunc helper() {\n\tclock.Sleep(1)\n}\n"},
		{"as a function value", "internal/itest/seam_x_test.go",
			"package itest_test\n\nimport \"time\"\n\nvar pause = time.Sleep\n"},
		{"in a non-test file", "internal/itest/registry.go",
			"package itest\n\nimport \"time\"\n\nfunc wait() { time.Sleep(1) }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, audit(t, with(baseRepo(), map[string]string{tc.file: tc.src}), baseManifest()), RuleSleep, tc.file)
		})
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Tier-1 suite enforces runtime, count, sleep, quarantine, and fixture budgets
func TestAuditBoundsQuarantines(t *testing.T) {
	quarantined := func(spec string) map[string]string {
		return map[string]string{"internal/itest/seam_q_test.go": "package itest_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/m/internal/itest\"\n)\n\nfunc TestQ(t *testing.T) {\n\titest.Quarantine(t, itest.QuarantineSpec{" + spec + "})\n}\n"}
	}
	ok := quarantined(`Bead: "lotan-abc.1", Expires: "2027-04-09", Reason: "flaky"`)
	if r := audit(t, with(baseRepo(), ok), baseManifest()); r.ExitCode != exitClean {
		t.Fatalf("valid quarantine (30 days ahead): %s", findingsOf(r, SeverityError))
	}
	for _, tc := range []struct{ name, spec, want string }{
		{"expired", `Bead: "lotan-abc", Expires: "2027-03-09", Reason: "flaky"`, "expired on 2027-03-09"},
		{"too far ahead", `Bead: "lotan-abc", Expires: "2027-04-10", Reason: "flaky"`, "more than 30 days"},
		{"malformed expiry", `Bead: "lotan-abc", Expires: "next week", Reason: "flaky"`, "YYYY-MM-DD"},
		{"bead outside the tracker", `Bead: "JIRA-12", Expires: "2027-03-20", Reason: "flaky"`, "JIRA-12"},
		{"no reason", `Bead: "lotan-abc", Expires: "2027-03-20"`, "Reason"},
		{"non-literal expiry", `Bead: "lotan-abc", Expires: tomorrow(), Reason: "flaky"`, "Expires must be a string literal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := audit(t, with(baseRepo(), quarantined(tc.spec)), baseManifest())
			if errs := findingsOf(r, SeverityError); r.ExitCode != exitFindings || !strings.Contains(errs, RuleQuarantine+" ") || !strings.Contains(errs, tc.want) {
				t.Fatalf("exit %d errors %q; want a quarantine error naming %q", r.ExitCode, errs, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Tier-1 suite enforces runtime, count, sleep, quarantine, and fixture budgets
func TestAuditFailsOrphanedFixtures(t *testing.T) {
	orphan := map[string]string{"internal/itest/testdata/hub/IT-HUB-09.state.golden.json": "{}\n", "internal/itest/testdata/hub/README.md": "notes\n"}
	wantError(t, audit(t, with(baseRepo(), orphan), baseManifest()), RuleFixture, "IT-HUB-09.state.golden.json")

	// Referenced by base name from a live test counts too.
	ref := maps.Clone(orphan)
	ref["internal/itest/live/seam_x_test.go"] = "package itestlive_test\n\nconst golden = \"IT-HUB-09.state.golden.json\"\n"
	if r := audit(t, with(baseRepo(), ref), baseManifest()); r.ExitCode != exitClean {
		t.Fatalf("referenced fixture: %s", findingsOf(r, SeverityError))
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Structural composition and contract auto-guards prevent silent seam drift
func TestAuditFailsMissingAndStaleManifestEntries(t *testing.T) {
	base := baseRepo()
	src := func(p string) string { return string(base[p].Data) }
	drop := func(m Manifest, edit func(*Manifest)) Manifest { edit(&m); return m }
	for _, tc := range []struct {
		name  string
		edits map[string]string
		m     Manifest
		want  []string
	}{
		{"new hub route", map[string]string{routesFile: strings.Replace(src(routesFile), "\tm.Handle(", "\tm.HandleFunc(\"POST /api/v1/tokens\", h)\n\tm.Handle(", 1)},
			baseManifest(), []string{`hub route "POST /api/v1/tokens" is missing`}},
		{"removed hub route", map[string]string{routesFile: strings.Replace(src(routesFile), "\tm.HandleFunc(\"GET /healthz\", h)\n", "", 1)},
			baseManifest(), []string{`stale manifest entry: hub route "GET /healthz"`}},
		{"new RPC", map[string]string{protoFile: strings.Replace(src(protoFile), "}", "  rpc PaneDigest(A) returns (B);\n}", 1)},
			baseManifest(), []string{`hub RPC "PaneDigest" is missing`}},
		{"new command resolved through a constant in another file", map[string]string{
			dispatchFile:            strings.Replace(src(dispatchFile), "\"literal\": nil,", "\"literal\": nil,\n\t\tdrainSubcommand: nil,", 1),
			"internal/cli/drain.go": "package cli\n\nconst drainSubcommand = \"drain\"\n"},
			baseManifest(), []string{`CLI command "drain" is missing`}},
		{"hidden pre-dispatch command", map[string]string{cliMainFile: strings.Replace(src(cliMainFile), "sandbox.ProxyBridgeSubcommand", "sandbox.ProxyBridgeSubcommand || command == \"_probe\"", 1)},
			baseManifest(), []string{`CLI command "_probe" is missing`}},
		{"removed command", map[string]string{dispatchFile: strings.Replace(src(dispatchFile), "\t\t\"literal\": nil,\n", "", 1)},
			baseManifest(), []string{`stale manifest entry: CLI command "literal"`}},
		{"new built-in plugin", map[string]string{"internal/config/plugins.go": strings.Replace(src("internal/config/plugins.go"), `b("beta")`, `b("beta"), b("gamma")`, 1)},
			baseManifest(), []string{`supervisor plugin "gamma" is missing`}},
		{"new top-level config table", map[string]string{"internal/config/types.go": strings.Replace(src("internal/config/types.go"), "\tretired", "\tVault Server `toml:\"vault\"`\n\tretired", 1)},
			baseManifest(), []string{`config table "vault" is missing`}},
		{"local-only table made committable", map[string]string{enterpriseFile: strings.Replace(src(enterpriseFile), `"git.signoff"`, `"git.signoff", "server.url"`, 1)},
			baseManifest(), []string{`"server" is mixed`, "classifies it local-only"}},
		{"allowlist entry naming no key", map[string]string{enterpriseFile: strings.Replace(src(enterpriseFile), `"git.signoff"`, `"git.signoff", "gone.key"`, 1)},
			baseManifest(), []string{`"gone.key" names no top-level Config key`}},
		{"coverage naming an unregistered scenario", nil,
			drop(baseManifest(), func(m *Manifest) { m.Commands = maps.Clone(m.Commands); m.Commands["tick"] = "it:IT-COND-09" }), []string{"IT-COND-09, which no itest.Register call registers"}},
		{"plugin coverage outside IT-SUP", nil,
			drop(baseManifest(), func(m *Manifest) { m.Plugins = map[string]string{"alpha": "it:IT-COND-01", "beta": "unit-only:x"} }), []string{"IT-SUP-*"}},
		{"pending waiver is rejected once sealed", nil,
			drop(baseManifest(), func(m *Manifest) { m.Commands = maps.Clone(m.Commands); m.Commands["tick"] = "pending:T2.1 IT-COND-01" }), []string{"pending waiver", "sealed"}},
		{"malformed coverage", nil,
			drop(baseManifest(), func(m *Manifest) {
				m.Routes = maps.Clone(m.Routes)
				m.Routes["GET /healthz"] = Entry{Auth: AuthPublic, Coverage: "offline-audited"}
			}), []string{`coverage "offline-audited" must be`}},
		{"unknown auth tier", nil,
			drop(baseManifest(), func(m *Manifest) {
				m.RPCs = map[string]Entry{"Register": {Auth: "root", Coverage: "unit-only:x"}, "Connect": {Auth: AuthWorker, Coverage: "unit-only:x"}}
			}), []string{`auth tier "root"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, audit(t, with(base, tc.edits), tc.m), RuleManifest, tc.want...)
		})
	}
}

func TestAuditRefusesARepositoryItCannotRead(t *testing.T) {
	for _, p := range []string{dispatchFile, routesFile, protoFile, "internal/config/plugins.go", "go.mod"} {
		if _, err := Audit(Options{FS: with(baseRepo(), map[string]string{p: ""}), Now: now, Manifest: baseManifest()}); err == nil {
			t.Errorf("without %s: Audit succeeded; want an error (exit 2)", p)
		}
	}
}

// gitRepo writes fsys to a fresh git repository and commits it on main.
func gitRepo(t *testing.T, fsys fstest.MapFS) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		cmd.Env = slicesWithout(cmd.Env, "GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write(t, dir, fsys)
	git("init", "-q", "-b", "main")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("checkout", "-q", "-b", "feature")
	return dir, git
}

func slicesWithout(env []string, prefixes ...string) []string {
	var out []string
	for _, kv := range env {
		keep := true
		for _, p := range prefixes {
			if strings.HasPrefix(kv, p) {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}

func write(t *testing.T, dir string, fsys fstest.MapFS) {
	t.Helper()
	for p, f := range fsys {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, f.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Spec deltas surface bound integration scenarios for update or retirement
func TestAuditDetectsSpecDriftAgainstTheDiffBase(t *testing.T) {
	const specPath = "openspec/specs/lotan/cli/spec.md"
	const seamPath = "internal/itest/seam_conductor_test.go"
	const delta = "openspec/changes/next/specs/lotan/cli/spec.md"
	// epicFinal makes the bound requirement the spec's last one.
	epicFinal := specCLI[:strings.Index(specCLI, "\n### Requirement: Drain")+1]
	for _, tc := range []struct {
		name  string
		base  map[string]string // overrides committed on the diff base
		edits map[string]string
		want  string // "" = clean
	}{
		{"modified requirement, scenario untouched", nil, map[string]string{specPath: strings.Replace(specCLI, "closes an epic.", "closes an epic and its PR.", 1)},
			"Epic closeout is MODIFIED"},
		{"modified requirement, scenario acknowledged", nil, map[string]string{
			specPath: strings.Replace(specCLI, "closes an epic.", "closes an epic and its PR.", 1),
			seamPath: strings.Replace(seamCond, "\tctx := itest.Register(", "\t// itaudit:drift-reviewed=lotan-w8us.4\n\tctx := itest.Register(", 1)}, ""},
		{"scenario line edited in a modified requirement", nil, map[string]string{specPath: strings.Replace(specCLI, "- **THEN** y\n\n### Requirement: Drain", "- **THEN** y, z\n\n### Requirement: Drain", 1)},
			"Epic closeout is MODIFIED"},
		{"unbound requirement modified", nil, map[string]string{specPath: strings.Replace(specCLI, "proxies drains.", "proxies all drains.", 1)}, ""},
		{"preamble edited", nil, map[string]string{specPath: strings.Replace(specCLI, "# cli Specification", "# cli Spec", 1)}, ""},
		{"requirement added", nil, map[string]string{specPath: specCLI + "\n### Requirement: New thing\nIt is new.\n"}, ""},
		{"requirement appended after a bound final requirement", map[string]string{specPath: epicFinal},
			map[string]string{specPath: epicFinal + "\n### Requirement: New thing\nIt is new.\n"}, ""},
		{"sibling after a bound requirement removed with its leading blank line", map[string]string{specPath: epicFinal + "\n### Requirement: Old thing\nIt is old.\n"},
			map[string]string{specPath: epicFinal}, ""},
		{"bound requirement removed", nil, map[string]string{specPath: specCLI[:strings.Index(specCLI, "### Requirement: Epic")] + specCLI[strings.Index(specCLI, "### Requirement: Drain"):]},
			"Epic closeout is REMOVED"},
		{"unarchived delta MODIFIES a bound requirement (ignored until synced)", nil, map[string]string{delta: "## MODIFIED Requirements\n\n### Requirement: Epic closeout\nNew text.\n"}, ""},
		{"unarchived delta REMOVES a bound requirement (ignored until synced)", nil, map[string]string{delta: "## ADDED Requirements\n\n### Requirement: Other\nx\n\n## REMOVED Requirements\n\n### Requirement: Epic   closeout\n"}, ""},
		{"unarchived delta ADDS only", nil, map[string]string{delta: "## ADDED Requirements\n\n### Requirement: Epic closeout v2\nx\n"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := baseRepo()
			for p, s := range tc.base {
				repo[p] = &fstest.MapFile{Data: []byte(s)}
			}
			dir, git := gitRepo(t, repo)
			edited := fstest.MapFS{}
			for p, s := range tc.edits {
				edited[p] = &fstest.MapFile{Data: []byte(s)}
			}
			write(t, dir, edited)
			git("add", "-A")
			git("commit", "-q", "-m", "change")

			r, err := Audit(Options{FS: os.DirFS(dir), Git: repoGit(dir), DiffBase: "main", Now: now, Manifest: baseManifest()})
			if err != nil {
				t.Fatalf("Audit: %v", err)
			}
			drift := ""
			for _, f := range r.Findings {
				if f.Rule == RuleSpecDrift {
					drift += fmt.Sprintf("%s %v\n", f.Message, f.Scenarios)
				}
			}
			if tc.want == "" {
				if drift != "" {
					t.Fatalf("unexpected drift:\n%s", drift)
				}
				return
			}
			if r.ExitCode != exitFindings || strings.Count(drift, "\n") != 1 || !strings.Contains(drift, tc.want) || !strings.Contains(drift, "[IT-COND-01]") {
				t.Fatalf("exit %d drift:\n%s\nwant one finding %q naming IT-COND-01", r.ExitCode, drift, tc.want)
			}
		})
	}

	// An unknown base is a usage error, not a finding.
	dir, _ := gitRepo(t, baseRepo())
	if _, err := Audit(Options{FS: os.DirFS(dir), Git: repoGit(dir), DiffBase: "no-such-ref", Now: now, Manifest: baseManifest()}); err == nil {
		t.Fatal("unknown -diff-base: Audit succeeded; want an error")
	}
}

func TestRunExitCodesAndJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	for _, argv := range [][]string{nil, {"-repo-root"}, {"-repo-root", t.TempDir(), "extra"}, {"-repo-root", filepath.Join(t.TempDir(), "missing")}, {"-repo-root", t.TempDir()}} {
		out.Reset()
		errOut.Reset()
		if code := run(argv, &out, &errOut, now); code != exitUsage {
			t.Errorf("run(%q) = %d, want %d; stderr %q", argv, code, exitUsage, errOut.String())
		}
	}

	// This repository passes its own audit, and -json reports it.
	out.Reset()
	errOut.Reset()
	code := run([]string{"-repo-root", "../..", "-json"}, &out, &errOut, time.Now())
	var report Report
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("-json output %q: %v (stderr %q)", out.String(), err, errOut.String())
	}
	if code != exitClean || report.ExitCode != exitClean {
		t.Fatalf("repository audit exit %d:\n%s", code, out.String())
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Tier-1 hermetic integration tests are build-tag isolated and run compiled binaries
func TestTier1IntegrationBuildTagIsolation(t *testing.T) {
	bareCtx := build.Default
	bareCtx.BuildTags = nil
	for _, dir := range []string{"../itest", "../itest/live"} {
		pkg, err := bareCtx.ImportDir(dir, 0)
		var noGo *build.NoGoError
		if err != nil {
			if !errors.As(err, &noGo) {
				t.Fatalf("bare build ImportDir(%s): unexpected error %v", dir, err)
			}
			continue
		}
		if len(pkg.GoFiles) > 0 || len(pkg.TestGoFiles) > 0 || len(pkg.XTestGoFiles) > 0 {
			t.Fatalf("bare build without integration tags compiled files in %s: go=%v test=%v xtest=%v",
				dir, pkg.GoFiles, pkg.TestGoFiles, pkg.XTestGoFiles)
		}
	}

	itCtx := build.Default
	itCtx.BuildTags = []string{"integration"}
	pkg, err := itCtx.ImportDir("../itest", 0)
	if err != nil {
		t.Fatalf("ImportDir(../itest) with -tags integration: %v", err)
	}
	if len(pkg.XTestGoFiles) == 0 {
		t.Fatal("internal/itest has no integration XTestGoFiles under -tags integration")
	}
	for _, imp := range pkg.Imports {
		if strings.Contains(imp, ".") {
			t.Errorf("internal/itest helper package imports non-stdlib package %q", imp)
		}
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Every integration scenario declares a verified spec or invariant binding
// @spec-ref: openspec/specs/lotan/testing/spec.md#Arbitrary-depth nested spec support in `internal/itaudit` and `tehomio/lotan`
func TestAuditResolvesNestedSpecRefsAndRejectsInvalidPaths(t *testing.T) {
	scenarioFile := func(ref string) map[string]string {
		return map[string]string{
			"internal/itest/seam_nested_test.go": "package itest_test\n\nimport (\n\t\"testing\"\n\n\tit \"example.com/m/internal/itest\"\n)\n\nfunc TestNested(t *testing.T) {\n\tit.Register(t, it.Scenario{ID: \"IT-HUB-01\", Boundary: \"hub\", SpecRefs: []string{\"" + ref + "\"}})\n}\n",
		}
	}
	nestedSpecs := map[string]string{
		"openspec/specs/lotan/a/b/spec.md":     "# a/b\n\n### Requirement: Nested req\nWorks.\n",
		"openspec/specs/lotan/a/b/c/spec.md":   "# a/b/c\n\n### Requirement: Deep req\nWorks.\n",
		"openspec/specs/lotan/a/b/c/d/spec.md": "# a/b/c/d\n\n### Requirement: Very deep req\nWorks.\n",
		"openspec/specs/lotan/a/b/notes.md":    "# notes\n\n### Requirement: Ignored\nIgnored.\n",
	}

	for _, tc := range []struct {
		name    string
		ref     string
		wantErr string
	}{
		{"2-level nested spec", "openspec/specs/lotan/a/b/spec.md#Nested req", ""},
		{"3-level nested spec", "openspec/specs/lotan/a/b/c/spec.md#Deep req", ""},
		{"4-level nested spec", "openspec/specs/lotan/a/b/c/d/spec.md#Very deep req", ""},
		{"parent traversal rejected", "openspec/specs/lotan/a/../b/spec.md#Nested req", "<path>/spec.md#<Requirement Title>"},
		{"uppercase segment rejected", "openspec/specs/lotan/A/b/spec.md#Nested req", "<path>/spec.md#<Requirement Title>"},
		{"non-spec.md file rejected", "openspec/specs/lotan/a/b/notes.md#Ignored", "<path>/spec.md#<Requirement Title>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := with(baseRepo(), nestedSpecs)
			files = with(files, scenarioFile(tc.ref))
			r := audit(t, files, baseManifest())
			if tc.wantErr == "" {
				if r.ExitCode != exitClean {
					t.Fatalf("exit %d, want clean:\n%s", r.ExitCode, findingsOf(r, SeverityError))
				}
				return
			}
			wantError(t, r, RuleSpecRef, tc.wantErr)
		})
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Spec deltas surface bound integration scenarios for update or retirement
// @spec-ref: openspec/specs/lotan/testing/spec.md#Arbitrary-depth nested spec support in `internal/itaudit` and `tehomio/lotan`
func TestAuditDetectsSpecDriftOnNestedSpecs(t *testing.T) {
	const nestedSpecPath = "openspec/specs/lotan/a/b/c/spec.md"
	const nestedSpec = "# a/b/c\n\n### Requirement: Deep req\nOriginal behavior.\n"
	const seamPath = "internal/itest/seam_nested_test.go"
	const seamBody = "package itest_test\n\nimport (\n\t\"testing\"\n\n\tit \"example.com/m/internal/itest\"\n)\n\nfunc TestNested(t *testing.T) {\n\tit.Register(t, it.Scenario{ID: \"IT-HUB-01\", Boundary: \"hub\", SpecRefs: []string{\"openspec/specs/lotan/a/b/c/spec.md#Deep req\"}})\n}\n"

	repo := baseRepo()
	repo[nestedSpecPath] = &fstest.MapFile{Data: []byte(nestedSpec)}
	repo[seamPath] = &fstest.MapFile{Data: []byte(seamBody)}

	dir, git := gitRepo(t, repo)
	write(t, dir, fstest.MapFS{
		nestedSpecPath: &fstest.MapFile{Data: []byte(strings.Replace(nestedSpec, "Original behavior.", "Updated behavior.", 1))},
	})
	git("add", "-A")
	git("commit", "-q", "-m", "update nested spec")

	r, err := Audit(Options{FS: os.DirFS(dir), Git: repoGit(dir), DiffBase: "main", Now: now, Manifest: baseManifest()})
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != exitFindings {
		t.Fatalf("expected exitFindings on nested spec drift, got %d", r.ExitCode)
	}
	if got := findingsOf(r, SeverityError); !strings.Contains(got, "Deep req is MODIFIED") {
		t.Fatalf("expected drift finding for Deep req, got:\n%s", got)
	}
}

func TestAuditActiveDeltaIndexing(t *testing.T) {
	deltaSpec := `## ADDED Requirements

### Requirement: Added delta req
Body.

## MODIFIED Requirements

### Requirement: Modified delta req
Body.

## REMOVED Requirements

### Requirement: Removed delta req
Body.
`
	archivedSpec := `## ADDED Requirements

### Requirement: Archived delta req
Body.
`
	repo := with(baseRepo(), map[string]string{
		"openspec/changes/active-change/specs/lotan/cli/spec.md":          deltaSpec,
		"openspec/changes/archive/2026-12-01-old/specs/lotan/cli/spec.md": archivedSpec,
	})
	for _, tc := range []struct {
		name    string
		title   string
		resolve bool
	}{
		{"ADDED delta resolves", "Added delta req", true},
		{"MODIFIED delta resolves", "Modified delta req", true},
		{"REMOVED delta stays dangling", "Removed delta req", false},
		{"archive delta stays dangling", "Archived delta req", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := with(repo, map[string]string{
				"internal/itest/seam_delta_test.go": fmt.Sprintf(
					"package itest_test\n\nimport (\n\t\"testing\"\n\n\tit \"example.com/m/internal/itest\"\n)\n\nfunc TestDelta(t *testing.T) {\n\tit.Register(t, it.Scenario{ID: \"IT-HUB-99\", Boundary: \"hub\", SpecRefs: []string{\"openspec/specs/lotan/cli/spec.md#%s\"}})\n}\n",
					tc.title,
				),
			})
			r := audit(t, fsys, baseManifest())
			if tc.resolve {
				if r.ExitCode != exitClean || len(r.Findings) != 0 {
					t.Fatalf("expected %q to resolve, got exit %d:\n%s", tc.title, r.ExitCode, findingsOf(r, SeverityError))
				}
				return
			}
			wantError(t, r, RuleSpecRef, "IT-HUB-99", tc.title)
		})
	}
}
