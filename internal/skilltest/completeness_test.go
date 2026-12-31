//go:build unix

package skilltest

import (
	"fmt"
	"strings"
	"testing"
)

// evalsDoc renders an evals file for skill from "id:mode" case specs. Every
// case carries an outcome expectation; extra is spliced into expect, so a case
// spec "id:loaded" can be given an empty expect with the "!" suffix.
func evalsDoc(skill string, cases ...string) string {
	var parts []string
	for _, c := range cases {
		id, mode, _ := strings.Cut(c, ":")
		expect := fmt.Sprintf(`{"outcome": {"contains": ["done %s"]}}`, id)
		if rest, ok := strings.CutSuffix(mode, "!"); ok {
			mode, expect = rest, `{}`
		}
		parts = append(parts, fmt.Sprintf(`{"id": %q, "mode": %q, "prompt": "Do it.", "expect": %s}`, id, mode, expect))
	}
	return fmt.Sprintf(`{"schema_version": 1, "skill": %q, "evals": [%s]}`, skill, strings.Join(parts, ","))
}

// delegationEvals is a router's evals whose loaded case names every hidden child.
func delegationEvals(skill string, children ...string) string {
	return fmt.Sprintf(`{"schema_version": 1, "skill": %q, "evals": [
 {"id": "t", "mode": "trigger", "prompt": "p", "expect": {"outcome": {"contains": ["x"]}}},
 {"id": "a", "mode": "anti-trigger", "prompt": "p"},
 {"id": "l", "mode": "loaded", "prompt": "p", "expect": {"outcome": {"contains": [%q]}}}
]}`, skill, strings.Join(children, " and "))
}

type member struct {
	name   string
	hidden bool
	body   string // appended to the canonical source
	evals  string // "" writes no evals file
}

// corpus builds a Shachar source root of owned skills.
func corpus(t *testing.T, members ...member) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"cmd/lotan/main.go":         "module x\n",
		".lotan/workflows/keep.txt": "x\n",
	}
	for _, m := range members {
		hidden := ""
		if m.hidden {
			hidden = "disable-model-invocation: true\n"
		}
		src := "# " + m.name + "\n" + goodBody + m.body
		if m.hidden {
			src = "---\nname: " + m.name + "\ndescription: x\ndisable-model-invocation: true\n---\n" + src
		}
		files[".lotan/skills/"+m.name+".md"] = src
		files[".agents/skills/"+m.name+"/SKILL.md"] = fmt.Sprintf("---\nname: %s\ndescription: %q\n%s---\n\nRead `.lotan/skills/%s.md` now.\n", m.name, "Handles "+m.name+" tasks. Not for gadgets.", hidden, m.name)
		if m.evals != "" {
			files[".lotan/skills/"+m.name+"/evals/evals.json"] = m.evals
		}
	}
	write(t, root, files)
	return root
}

func problemsOf(r Report) string {
	var all []string
	for _, e := range r.Evals {
		for _, p := range e.Problems {
			all = append(all, e.Path+": "+p)
		}
	}
	return strings.Join(all, "\n")
}

func requireFails(t *testing.T, target, want string) {
	t.Helper()
	r := run(t, target, Options{RequireEvals: true})
	if r.Passed() || !strings.Contains(problemsOf(r), want) {
		t.Fatalf("want failure containing %q:\n%s", want, r.Text())
	}
	if base := run(t, target, Options{}); want != "" && !base.Passed() {
		t.Fatalf("default run must not change, got failure:\n%s", base.Text())
	}
}

func completeAdvertised(skill string) string {
	return evalsDoc(skill, "t:trigger", "a:anti-trigger", "l:loaded")
}

func TestRequireEvalsAcceptsCompleteStandaloneSkill(t *testing.T) {
	dir := standalone(t, goodBody, map[string]string{"evals/evals.json": completeAdvertised("demo")})
	r := run(t, dir, Options{RequireEvals: true})
	if !r.Passed() {
		t.Fatalf("complete skill must pass:\n%s", r.Text())
	}
	b, _ := r.JSON()
	if !strings.Contains(string(b), `"require_evals": true`) {
		t.Errorf("JSON must record require_evals:\n%s", b)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces per-skill eval presence and mode coverage
func TestRequireEvalsOffKeepsDefaultReportUnchanged(t *testing.T) {
	dir := standalone(t, goodBody, nil)
	r := run(t, dir, Options{})
	if !r.Passed() || len(r.Evals) != 0 {
		t.Fatalf("default run without evals must pass with no evals entries:\n%s", r.Text())
	}
	if b, _ := r.JSON(); strings.Contains(string(b), "require_evals") {
		t.Errorf("require_evals must be omitted when off:\n%s", b)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces per-skill eval presence and mode coverage
func TestRequireEvalsFailsMissingEvals(t *testing.T) {
	requireFails(t, standalone(t, goodBody, nil), "missing required evals/evals.json")
	// An owned skill with no package directory at all is also missing.
	requireFails(t, corpus(t, member{name: "alpha"}), "missing required evals/evals.json")
}

func TestRequireEvalsFailsSkillIdentityMismatch(t *testing.T) {
	dir := standalone(t, goodBody, map[string]string{"evals/evals.json": completeAdvertised("other")})
	requireFails(t, dir, `evals skill "other" does not match package skill "demo"`)
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces per-skill eval presence and mode coverage
func TestRequireEvalsFailsAdvertisedSkillMissingModes(t *testing.T) {
	for mode, evals := range map[string]string{
		"trigger":      evalsDoc("demo", "a:anti-trigger", "l:loaded"),
		"anti-trigger": evalsDoc("demo", "t:trigger", "l:loaded"),
		"loaded":       evalsDoc("demo", "t:trigger", "a:anti-trigger"),
	} {
		dir := standalone(t, goodBody, map[string]string{"evals/evals.json": evals})
		requireFails(t, dir, "advertised skill demo requires at least one "+mode+" case")
	}
}

func TestRequireEvalsFailsEmptyLoadedExpectation(t *testing.T) {
	dir := standalone(t, goodBody, map[string]string{"evals/evals.json": evalsDoc("demo", "t:trigger", "a:anti-trigger", "shell:loaded!")})
	requireFails(t, dir, "case shell (loaded) must declare at least one behavioral expectation")
}

func TestRequireEvalsAcceptsProcessAndRubricAssertions(t *testing.T) {
	evals := `{"schema_version": 1, "skill": "demo", "evals": [
 {"id": "t", "mode": "trigger", "prompt": "p"},
 {"id": "a", "mode": "anti-trigger", "prompt": "p"},
 {"id": "p", "mode": "loaded", "prompt": "p", "expect": {"process": {"tool_not_called": ["rm"]}}},
 {"id": "r", "mode": "loaded", "prompt": "p", "expect": {"rubric": {"pass_threshold": 0.5, "criteria": [{"id": "c", "pillar": "outcome", "description": "Does it.", "weight": 1}]}}}
]}`
	dir := standalone(t, goodBody, map[string]string{"evals/evals.json": evals})
	if r := run(t, dir, Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("process and rubric assertions must count:\n%s", r.Text())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces per-skill eval presence and mode coverage
func TestRequireEvalsHiddenSkillModes(t *testing.T) {
	good := member{name: "quiet", hidden: true, evals: evalsDoc("quiet", "l:loaded")}
	if r := run(t, corpus(t, good), Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("hidden skill with loaded cases only must pass (no router needed):\n%s", r.Text())
	}
	withTrigger := member{name: "quiet", hidden: true, evals: evalsDoc("quiet", "l:loaded", "t:trigger")}
	requireFails(t, corpus(t, withTrigger), "hidden skill quiet (disable-model-invocation: true) must not declare trigger cases")
	noLoaded := member{name: "quiet", hidden: true, evals: evalsDoc("quiet", "a:anti-trigger")}
	requireFails(t, corpus(t, noLoaded), "hidden skill quiet requires at least one loaded case")
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces parent-router delegation in corpus mode
func TestRequireEvalsRouterDelegationByNamePrefix(t *testing.T) {
	hidden := func(name string) member {
		return member{name: name, hidden: true, evals: evalsDoc(name, "l:loaded")}
	}
	router := func(evals string) member { return member{name: "ops", evals: evals} }

	covered := corpus(t, router(delegationEvals("ops", "ops-alpha", "ops-beta")), hidden("ops-alpha"), hidden("ops-beta"))
	if r := run(t, covered, Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("fully delegated router must pass:\n%s", r.Text())
	}
	partial := corpus(t, router(delegationEvals("ops", "ops-alpha")), hidden("ops-alpha"), hidden("ops-beta"))
	requireFails(t, partial, "router ops evals/evals.json has no delegation case covering hidden child ops-beta")
	r := run(t, partial, Options{RequireEvals: true})
	if strings.Contains(problemsOf(r), "covering hidden child ops-alpha") {
		t.Errorf("covered child reported:\n%s", r.Text())
	}
	// The problem lands on the router's evals, not the hidden child's.
	for _, e := range r.Evals {
		if strings.Contains(e.Path, "ops-beta") && len(e.Problems) > 0 {
			t.Errorf("child evals got a router problem: %+v", e)
		}
	}
}

func TestRequireEvalsDelegationNeedsTriggerOrLoadedCaseNamingChild(t *testing.T) {
	child := member{name: "ops-alpha", hidden: true, evals: evalsDoc("ops-alpha", "l:loaded")}
	// Only an anti-trigger case mentions the child: not delegation coverage.
	anti := `{"schema_version": 1, "skill": "ops", "evals": [
 {"id": "t", "mode": "trigger", "prompt": "p", "expect": {"outcome": {"contains": ["x"]}}},
 {"id": "a", "mode": "anti-trigger", "prompt": "p", "expect": {"outcome": {"contains": ["ops-alpha"]}}},
 {"id": "l", "mode": "loaded", "prompt": "p", "expect": {"outcome": {"contains": ["x"]}}}
]}`
	requireFails(t, corpus(t, member{name: "ops", evals: anti}, child), "has no delegation case covering hidden child ops-alpha")
	// A longer sibling name is not a reference to the child.
	longer := delegationEvals("ops", "ops-alpha-extra")
	requireFails(t, corpus(t, member{name: "ops", evals: longer}, child), "has no delegation case covering hidden child ops-alpha")
	// Grader ids, grader commands and rubric descriptions reference the child.
	byGrader := `{"schema_version": 1, "skill": "ops", "evals": [
 {"id": "t", "mode": "trigger", "prompt": "p", "expect": {"process": {"skill_read": true}}},
 {"id": "a", "mode": "anti-trigger", "prompt": "p"},
 {"id": "l", "mode": "loaded", "prompt": "p", "expect": {"rubric": {"pass_threshold": 0.5, "criteria": [{"id": "c", "pillar": "outcome", "description": "Loads ops-alpha.", "weight": 1}]}}}
]}`
	if r := run(t, corpus(t, member{name: "ops", evals: byGrader}, child), Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("rubric reference must count as delegation:\n%s", r.Text())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces parent-router delegation in corpus mode
func TestRequireEvalsRouterDelegationByDirectLink(t *testing.T) {
	// "lead" is not a name-prefix parent of "worker", but links to ./worker.md.
	worker := member{name: "worker", hidden: true, evals: evalsDoc("worker", "l:loaded")}
	linked := member{name: "lead", body: "\nDelegate to [worker](./worker.md).\n", evals: delegationEvals("lead", "nothing")}
	requireFails(t, corpus(t, linked, worker), "router lead evals/evals.json has no delegation case covering hidden child worker")
	linked.evals = delegationEvals("lead", "worker")
	if r := run(t, corpus(t, linked, worker), Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("linked router with delegation case must pass:\n%s", r.Text())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill test --require-evals` enforces parent-router delegation in corpus mode
func TestRequireEvalsStandaloneHiddenSkillNeedsNoRouter(t *testing.T) {
	// "lonely" has an advertised sibling but is neither prefixed by nor linked from it.
	lonely := member{name: "lonely", hidden: true, evals: evalsDoc("lonely", "l:loaded")}
	other := member{name: "other", evals: completeAdvertised("other")}
	if r := run(t, corpus(t, lonely, other), Options{RequireEvals: true}); !r.Passed() {
		t.Fatalf("standalone hidden skill must not need a router:\n%s", r.Text())
	}
}

func TestRequireEvalsFailureSkipsScripts(t *testing.T) {
	marker := t.TempDir() + "/ran"
	dir := standalone(t, goodBody, map[string]string{"scripts/test_a.sh": "touch " + marker + "\n"})
	r := run(t, dir, Options{RequireEvals: true, RunScripts: true})
	if s := script(r, "scripts/test_a.sh"); s.Status != StatusSkipped || r.Passed() {
		t.Fatalf("incomplete evals must skip scripts and fail:\n%s", r.Text())
	}
}
