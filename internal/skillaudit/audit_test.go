package skillaudit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/skillstd"
)

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// got lists findings as "severity path rule", sorted.
func got(r Report) []string {
	out := []string{}
	for _, f := range r.Findings {
		out = append(out, string(f.Severity)+" "+f.Path+" "+f.Rule)
	}
	sort.Strings(out)
	return out
}

func wantFindings(t *testing.T, r Report, want ...string) {
	t.Helper()
	sort.Strings(want)
	if g := strings.Join(got(r), "\n"); g != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", g, strings.Join(want, "\n"))
	}
}

func audit(t *testing.T, target string, opts Options) Report {
	t.Helper()
	r, err := Audit(target, opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const (
	goodDesc  = "Converts demo files to widgets. Not for gadgets."
	cleanBody = "\n<when-to-use>\n\nUse for demo files.\n\n</when-to-use>\n\n<workflow>\n\n1. Do the thing.\n\n</workflow>\n\n<stop-conditions>\n\nStop when the file is missing.\n\n</stop-conditions>\n"
	goodBody  = "\n<when-to-use>\n\nUse for demo files.\n\n</when-to-use>\n\n<workflow>\n\n1. Read [the guide](references/guide.md).\n\n</workflow>\n\n<stop-conditions>\n\nStop when the file is missing.\n\n</stop-conditions>\n"
)

func skillFile(name, desc, body string) string {
	return "---\nname: " + name + "\ndescription: " + desc + "\n---\n" + body
}

// standalone builds a standalone package and returns its directory.
func standalone(t *testing.T, body string, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	files := map[string]string{
		"SKILL.md":            skillFile("demo", goodDesc, body),
		"references/guide.md": "# Guide\n",
	}
	for k, v := range extra {
		files[k] = v
	}
	write(t, dir, files)
	return dir
}

func wrapper(name, desc string, hidden bool) string {
	meta := ""
	if hidden {
		meta = "disable-model-invocation: true\n"
	}
	return fmt.Sprintf("---\nname: %s\ndescription: %q\n%s---\n\nRead `.lotan/skills/%s.md` now.\n", name, desc, meta, name)
}

// ownedRoot builds a Shachar source root with one owned skill per entry:
// name -> {description, source body}.
func ownedRoot(t *testing.T, skills map[string][2]string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{"cmd/lotan/main.go": "package main\n", ".lotan/workflows/keep.txt": "x\n"}
	for name, s := range skills {
		files[".lotan/skills/"+name+".md"] = s[1]
		files[".agents/skills/"+name+"/SKILL.md"] = wrapper(name, s[0], false)
	}
	write(t, root, files)
	return root
}

func TestCompliantSkillsAreCleanStandaloneAndOwned(t *testing.T) {
	r := audit(t, standalone(t, goodBody, nil), Options{})
	wantFindings(t, r)
	if r.Kind != "standalone" || r.StandardsVersion == "" || len(r.Costs) != 1 {
		t.Errorf("report = %+v", r)
	}
	root := ownedRoot(t, map[string][2]string{"alpha": {goodDesc, "# Alpha\n" + strings.Replace(goodBody, "references/guide.md", "alpha/references/g.md", 1)}})
	write(t, root, map[string]string{".lotan/skills/alpha/references/g.md": "# G\n"})
	wantFindings(t, audit(t, root, Options{}))
}

func TestBrokenLinkInsideASectionStillFailsLinkMissing(t *testing.T) {
	body := strings.Replace(goodBody, "references/guide.md", "references/nope.md", 1)
	r := audit(t, standalone(t, body, nil), Options{})
	wantFindings(t, r, "error SKILL.md link-missing", "warning references/guide.md resource-unreachable")
	if !r.HasErrors() {
		t.Error("a broken link in a section must fail the audit")
	}
	for _, f := range r.Findings {
		if f.Rule == "link-missing" && (f.Line != 14 || f.Standard != "links-valid") {
			t.Errorf("link-missing = %+v, want line 14 under links-valid", f)
		}
	}
	root := ownedRoot(t, map[string][2]string{"alpha": {goodDesc, strings.ReplaceAll(goodBody, "references/guide.md", "alpha/nope.md")}})
	wantFindings(t, audit(t, root, Options{}), "error .lotan/skills/alpha.md link-missing")
}

func TestTightSectionTagFailsMalformedTag(t *testing.T) {
	tight := strings.Replace(goodBody, "<workflow>\n\n", "<workflow>\n", 1)
	// Owned: an error. The tight block also swallows the guide link, so the
	// guide is reported unreachable rather than the link being checked.
	root := ownedRoot(t, map[string][2]string{"alpha": {goodDesc, strings.ReplaceAll(tight, "references/guide.md", "alpha/nope.md")}})
	r := audit(t, root, Options{})
	wantFindings(t, r, "error .lotan/skills/alpha.md structure-malformed-tag")
	if f := r.Findings[0]; f.Line != 8 || f.Standard != "canonical-structure" {
		t.Errorf("finding = %+v, want line 8", f)
	}
	// Standalone: only a warning.
	r = audit(t, standalone(t, tight, nil), Options{})
	wantFindings(t, r, "warning SKILL.md structure-malformed-tag", "warning references/guide.md resource-unreachable")
	if r.HasErrors() {
		t.Error("standalone structure findings default to warnings")
	}
}

func TestSectionTagRules(t *testing.T) {
	sec := func(name, content string) string { return fmt.Sprintf("\n<%s>\n\n%s\n\n</%s>\n", name, content, name) }
	when, work, stop := sec("when-to-use", "Use it."), sec("workflow", "Do it."), sec("stop-conditions", "Stop.")
	for _, tc := range []struct {
		name string
		body string
		want []string // rules on SKILL.md, severity prefix omitted
	}{
		{"compliant with optionals in order", when + sec("inputs", "In.") + work + sec("outputs", "Out.") + stop + sec("references", "Refs."), nil},
		{"missing required section", when + work, []string{"structure-missing-section"}},
		{"empty section", when + sec("workflow", "   ") + stop, []string{"structure-empty-section"}},
		{"out of order", work + when + stop, []string{"structure-section-order"}},
		{"optional out of order", when + work + sec("inputs", "In.") + stop, []string{"structure-section-order"}},
		{"duplicate section", when + work + work + stop, []string{"structure-duplicate-section"}},
		{"undeclared section", when + work + stop + sec("extra", "Surprise."), []string{"structure-undeclared-section"}},
		{"unclosed section", when + "\n<workflow>\n\nDo it.\n" + stop, []string{"structure-malformed-tag"}},
		{"unclosed at the end", when + work + "\n<stop-conditions>\n\nStop.\n", []string{"structure-malformed-tag"}},
		{"stray closing tag", when + work + stop + "\n</outputs>\n", []string{"structure-malformed-tag"}},
		{"mismatched closing tag", when + "\n<workflow>\n\nDo it.\n\n</inputs>\n" + stop, []string{"structure-malformed-tag"}},
		{"inline tag in prose", when + work + stop + "\nUse the <workflow> tag.\n", []string{"structure-malformed-tag"}},
		{"code blocks and spans are ignored", when + work + stop + "\n```xml\n<workflow>\n<bogus>\n```\n\nWrite `<workflow>` and `</stop-conditions>` literally.\n\n    <workflow>\n    <extra>\n", nil},
		{"non-section inline HTML is ignored", when + work + stop + "\nPress <kbd>Enter</kbd>.\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := audit(t, standalone(t, tc.body, nil), Options{})
			var rules []string
			for _, f := range r.Findings {
				if f.Path == "SKILL.md" {
					if f.Severity != "warning" {
						t.Errorf("standalone %s is %s, want warning", f.Rule, f.Severity)
					}
					rules = append(rules, f.Rule)
				}
			}
			sort.Strings(rules)
			if strings.Join(rules, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("rules = %v, want %v", rules, tc.want)
			}
			// The same body on an owned skill is an error.
			root := ownedRoot(t, map[string][2]string{"alpha": {goodDesc, tc.body}})
			if r := audit(t, root, Options{}); r.HasErrors() != (len(tc.want) > 0) {
				t.Errorf("owned HasErrors = %v for %v", r.HasErrors(), tc.want)
			}
		})
	}
}

func TestGenericDescriptionsWarnOnceWithoutCollisionSpam(t *testing.T) {
	const generic = "Adapter for the canonical %s skill."
	skills := map[string][2]string{}
	for _, n := range []string{"one", "two", "three"} {
		skills[n] = [2]string{fmt.Sprintf(generic, n), cleanBody}
	}
	root := ownedRoot(t, skills)
	r := audit(t, root, Options{})
	wantFindings(t, r,
		"warning .agents/skills/one/SKILL.md description-generic",
		"warning .agents/skills/three/SKILL.md description-generic",
		"warning .agents/skills/two/SKILL.md description-generic")
	for _, f := range r.Findings {
		if f.Rule == "sibling-vocabulary-collision" {
			t.Fatalf("collision spam: %+v", f)
		}
	}
}

func TestSiblingCollisionsSkipHiddenAndGenericSkills(t *testing.T) {
	const near = "Audits skill packages for standards violations and reports findings. Not for tests."
	root := ownedRoot(t, map[string][2]string{
		"audit-a": {near, cleanBody},
		"audit-b": {near + " Also lists costs.", cleanBody},
		"other":   {"Deploys the scheduler binary to hosts. Not for skills.", cleanBody},
		"hidden":  {near, "---\nname: hidden\ndescription: x\ndisable-model-invocation: true\n---\n" + cleanBody},
		"gen":     {"Adapter for the canonical gen skill.", cleanBody},
	})
	write(t, root, map[string]string{".agents/skills/hidden/SKILL.md": wrapper("hidden", near, true)})
	r := audit(t, root, Options{})
	wantFindings(t, r,
		"warning .agents/skills/audit-a/SKILL.md sibling-vocabulary-collision",
		"warning .agents/skills/gen/SKILL.md description-generic")
	if msg := r.Findings[0].Message; !strings.Contains(msg, `"audit-b"`) {
		t.Errorf("collision message %q does not name the sibling", msg)
	}

	// A single-pair audit still compares against the rest of the install.
	r = audit(t, filepath.Join(root, ".lotan/skills/audit-b.md"), Options{})
	wantFindings(t, r, "warning .agents/skills/audit-b/SKILL.md sibling-vocabulary-collision")

	// A user-scope install with only .lotan/skills (no workflows dir) audits.
	home := t.TempDir()
	write(t, home, map[string]string{
		".lotan/skills/alpha.md":                    cleanBody,
		".lotan/pi-resources/skills/alpha/SKILL.md": wrapper("alpha", goodDesc, false),
	})
	wantFindings(t, audit(t, filepath.Join(home, ".lotan/skills/alpha.md"), Options{}))
}

func TestStandaloneSiblingDirectoriesCollide(t *testing.T) {
	parent := t.TempDir()
	const near = "Audits skill packages for standards violations and reports findings. Not for tests."
	for name, desc := range map[string]string{"a": near, "b": near + " More.", "c": "Plans database migrations carefully. Not for code."} {
		write(t, filepath.Join(parent, name), map[string]string{"SKILL.md": skillFile(name, desc, cleanBody)})
	}
	r := audit(t, filepath.Join(parent, "a"), Options{})
	wantFindings(t, r, "warning SKILL.md sibling-vocabulary-collision")
	wantFindings(t, audit(t, filepath.Join(parent, "c"), Options{}))
}

func TestAdvisoryDescriptionAndBodyChecks(t *testing.T) {
	long := "Does many things in many ways for many people at many times in many places across many systems and many more. " +
		strings.Repeat("It keeps going and going without any real end in sight for anyone. ", 5)
	body := goodBody + "\n" + strings.Repeat("filler line\n", 260) + "Set model claude-sonnet-4 and wrap in <|im_start|>.\n"
	dir := filepath.Join(t.TempDir(), "demo")
	write(t, dir, map[string]string{"SKILL.md": skillFile("demo", long, body), "references/guide.md": "# G\n"})
	r := audit(t, dir, Options{})
	wantFindings(t, r,
		"warning SKILL.md anti-trigger-missing", "warning SKILL.md description-verbose", "warning SKILL.md body-verbose",
		"warning SKILL.md model-specific", "warning SKILL.md model-specific")

	write(t, dir, map[string]string{"SKILL.md": skillFile("demo", "I will convert files. Not for gadgets.", goodBody)})
	wantFindings(t, audit(t, dir, Options{}), "warning SKILL.md description-person")

	// A hidden skill is never advertised: no discovery advice applies.
	write(t, dir, map[string]string{"SKILL.md": "---\nname: demo\ndescription: I will convert files\ndisable-model-invocation: true\n---\n" + goodBody})
	wantFindings(t, audit(t, dir, Options{}))
}

func TestEvalsSchemaIsValidatedWhenPresent(t *testing.T) {
	const ok = `{"schema_version":1,"skill":"demo","evals":[{"id":"a","mode":"trigger","prompt":"Convert it."}]}`
	const bad = `{"schema_version":1,"skill":"demo","evals":[{"id":"a","mode":"trigger","prompt":"p","fixtures":["../outside"]}]}`
	wantFindings(t, audit(t, standalone(t, goodBody, map[string]string{"evals/evals.json": ok}), Options{}))
	r := audit(t, standalone(t, goodBody, map[string]string{"evals/evals.json": bad}), Options{})
	wantFindings(t, r, "error evals/evals.json evals-schema-invalid")

	root := ownedRoot(t, map[string][2]string{"alpha": {goodDesc, strings.ReplaceAll(goodBody, "references/guide.md", "alpha/references/g.md")}})
	write(t, root, map[string]string{".lotan/skills/alpha/references/g.md": "# G\n", ".lotan/skills/alpha/evals/evals.json": bad})
	wantFindings(t, audit(t, root, Options{}), "error .lotan/skills/alpha/evals/evals.json evals-schema-invalid")
}

func TestOverlayChangesWhatTheAuditReports(t *testing.T) {
	desc := "Converts demo files to widgets and reports every widget it makes along the way while checking every single input file twice. Not for gadgets, gizmos, or doohickeys in any way shape or form at all whatsoever, ever, period. " + strings.Repeat("more ", 60)
	dir := filepath.Join(t.TempDir(), "repo", "skills", "demo")
	write(t, dir, map[string]string{"SKILL.md": skillFile("demo", desc, goodBody+"\nTODO: finish\n"), "references/guide.md": "# G\n"})
	repo := filepath.Join(dir, "..", "..")
	write(t, repo, map[string]string{".git/HEAD": "ref: x\n"})
	base := audit(t, dir, Options{})
	wantFindings(t, base, "warning SKILL.md description-verbose")

	// A repository overlay is discovered above the target.
	write(t, repo, map[string]string{".agents/skill-standards.toml": `
schema_version = 1
[limits]
max_description_chars = 200
[[overrides]]
id = "description-concise"
action = "suppress"
reason = "intentionally long here"
[[rules]]
id = "repo-no-todo"
category = "context"
mode = "machine"
severity = "error"
summary = "No TODOs."
check = "regex-forbid"
[rules.params]
pattern = "TODO"
message = "resolve the TODO"
[[rules]]
id = "repo-needs-widget"
category = "context"
mode = "machine"
severity = "warning"
summary = "Mentions widgets."
check = "regex-require"
[rules.params]
pattern = "gizmo"
`})
	r := audit(t, dir, Options{})
	wantFindings(t, r, "error SKILL.md description-too-long", "error SKILL.md repo-no-todo", "warning SKILL.md repo-needs-widget")
	if r.Overlay != "skill-standards.toml" {
		t.Errorf("overlay = %q, want the base name (the overlay lies outside the target)", r.Overlay)
	}
	for _, f := range r.Findings {
		if f.Rule == "repo-no-todo" && (f.Line != 24 || f.Message != "resolve the TODO") {
			t.Errorf("regex finding = %+v", f)
		}
	}

	// An overlay that raises a warning to an error does so.
	explicit := filepath.Join(t.TempDir(), "up.toml")
	write(t, filepath.Dir(explicit), map[string]string{"up.toml": "schema_version = 1\n[[overrides]]\nid = \"description-concise\"\naction = \"error\"\nreason = \"cost\"\n"})
	r = audit(t, dir, Options{StandardsPath: explicit})
	wantFindings(t, r, "error SKILL.md description-verbose")
}

func TestInvalidOverlayIsAnErrorNotAFinding(t *testing.T) {
	dir := standalone(t, goodBody, nil)
	bad := filepath.Join(t.TempDir(), "bad.toml")
	write(t, filepath.Dir(bad), map[string]string{"bad.toml": "schema_version = 1\n[[overrides]]\nid = \"path-leak\"\naction = \"suppress\"\nreason = \"x\"\n"})
	_, err := Audit(dir, Options{StandardsPath: bad})
	if !errors.Is(err, skillstd.ErrInvalid) || !strings.Contains(err.Error(), "path-leak") {
		t.Fatalf("err = %v, want ErrInvalid naming path-leak", err)
	}
	if _, err := Audit(filepath.Join(dir, "missing"), Options{}); err == nil {
		t.Error("an unresolvable target must be an error")
	}
}

func TestStructureSeverityOnStandaloneCanBeTightened(t *testing.T) {
	std, err := skillstd.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	std, err = skillstd.Merge(std, []byte("schema_version = 1\n[structure]\nstandalone_severity = \"error\"\n"), "o.toml")
	if err != nil {
		t.Fatal(err)
	}
	r := audit(t, standalone(t, "\nNo sections here.\n", nil), Options{Standards: std})
	if !r.HasErrors() {
		t.Fatalf("tightened standalone structure must error: %v", got(r))
	}
}

func TestRubricExportCarriesCitationsAndJSONIsDeterministic(t *testing.T) {
	dir := standalone(t, goodBody, nil)
	r := audit(t, dir, Options{Rubric: true})
	if len(r.Rubrics) == 0 || len(r.Rubrics[0].Sources) == 0 || r.Rubrics[0].Sources[0].Title == "" {
		t.Fatalf("rubrics = %+v", r.Rubrics)
	}
	a, err := r.JSON()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := audit(t, dir, Options{Rubric: true}).JSON()
	if string(a) != string(b) || strings.Contains(string(a), dir) {
		t.Fatalf("JSON is not deterministic or leaks the root:\n%s", a)
	}
	var doc struct {
		Schema           string
		StandardsVersion string `json:"standards_version"`
		Findings         []any
		Rubrics          []struct{ ID string }
	}
	if err := json.Unmarshal(a, &doc); err != nil || doc.StandardsVersion == "" || len(doc.Rubrics) != len(r.Rubrics) || doc.Findings == nil {
		t.Fatalf("doc = %+v, err = %v", doc, err)
	}
	if plain := audit(t, dir, Options{}); len(plain.Rubrics) != 0 {
		t.Error("rubrics are exported only on request")
	}
	if !strings.Contains(r.Text(), "rubric criteria:") || !strings.Contains(r.Text(), "0 errors, 0 warnings") {
		t.Errorf("text:\n%s", r.Text())
	}
}

func TestEveryBuiltinMachineRuleHasAnImplementation(t *testing.T) {
	std, err := skillstd.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	std.Rules = append(std.Rules, skillstd.Rule{ID: "ghost", Mode: skillstd.ModeMachine, Check: "teleport"})
	if _, err := Audit(standalone(t, goodBody, nil), Options{Standards: std}); !errors.Is(err, skillstd.ErrInvalid) {
		t.Errorf("an unimplemented check must refuse the audit: %v", err)
	}
}

func TestUserOnlySourceAuditsWithoutAWrapperAndCollidesWithSiblings(t *testing.T) {
	const near = "Audits skill packages for standards violations and reports findings. Not for tests."
	src := ".lotan/skills/lotan-session-handoff.md"
	root := ownedRoot(t, map[string][2]string{"zz-audit": {near, cleanBody}})
	write(t, root, map[string]string{src: skillFile("lotan-session-handoff", near+" Also lists costs.", cleanBody)})
	// The advertised-description finding names the source, not an empty wrapper path.
	wantFindings(t, audit(t, root, Options{}),
		"warning "+src+" sibling-vocabulary-collision")

	write(t, root, map[string]string{src: skillFile("lotan-session-handoff", "Adapter for the canonical lotan-session-handoff skill.", cleanBody)})
	wantFindings(t, audit(t, root, Options{}), "warning "+src+" description-generic")
}
