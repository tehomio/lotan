package skilltest

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
)

// kindCorpus is skilllint's Report.Kind for a Shachar source root, the only
// target whose skills can be parent routers of one another.
const kindCorpus = "owned corpus"

// missingEvals is the result of a package that has no evals/evals.json while
// Options.RequireEvals is set.
func missingEvals(pkg string) EvalsResult {
	return EvalsResult{Path: slashJoin(pkg, skillstd.EvalsRel), Problems: []string{"missing required evals/evals.json"}}
}

// checkCompleteness applies the --require-evals contract to results (one per
// package, in place) given each package's parsed evals (nil when absent or
// undecodable, which results already report):
//   - the evals name the package's skill;
//   - every loaded case declares a behavioral expectation;
//   - an advertised skill has trigger, anti-trigger and loaded cases; a hidden
//     skill (disable-model-invocation) has loaded cases and no trigger case;
//   - in an owned corpus, each hidden skill is covered by a delegation case in
//     the evals of every parent router.
func checkCompleteness(lint skilllint.Report, results []EvalsResult, parsed map[string]*skillstd.Evals) {
	byPath := map[string]*EvalsResult{}
	for i := range results {
		byPath[results[i].Path] = &results[i]
	}
	add := func(pkg, format string, args ...any) {
		if res := byPath[slashJoin(pkg, skillstd.EvalsRel)]; res != nil {
			res.Problems = append(res.Problems, fmt.Sprintf(format, args...))
		}
	}
	done := map[string]bool{}
	for _, s := range lint.Skills {
		ev := parsed[s.Package]
		if ev == nil || done[s.Package] {
			continue
		}
		done[s.Package] = true
		if ev.Skill != s.Name {
			add(s.Package, "evals skill %q does not match package skill %q", ev.Skill, s.Name)
		}
		counts := map[string]int{}
		for _, c := range ev.Evals {
			counts[c.Mode]++
			if c.Mode == skillstd.ModeLoaded && !hasBehavioralExpectation(c.Expect) {
				add(s.Package, "case %s (loaded) must declare at least one behavioral expectation (outcome, process, or rubric)", c.ID)
			}
		}
		if !s.HasHeader {
			continue
		}
		if s.Header.DisableModelInvocation {
			if counts[skillstd.ModeLoaded] == 0 {
				add(s.Package, "hidden skill %s requires at least one %s case", s.Name, skillstd.ModeLoaded)
			}
			if counts[skillstd.ModeTrigger] > 0 {
				add(s.Package, "hidden skill %s (disable-model-invocation: true) must not declare trigger cases", s.Name)
			}
			continue
		}
		for _, mode := range []string{skillstd.ModeTrigger, skillstd.ModeAntiTrigger, skillstd.ModeLoaded} {
			if counts[mode] == 0 {
				add(s.Package, "advertised skill %s requires at least one %s case", s.Name, mode)
			}
		}
	}
	if lint.Kind != kindCorpus {
		return
	}
	checkDelegation(lint, parsed, add)
}

// checkDelegation requires, for each (hidden skill, parent router) pair, a
// trigger or loaded case in the router's evals that references the hidden
// skill. A router whose evals are absent or undecodable is skipped: its
// result already carries that problem.
func checkDelegation(lint skilllint.Report, parsed map[string]*skillstd.Evals, add func(pkg, format string, args ...any)) {
	var routers, hidden []skilllint.Skill
	for _, s := range lint.Skills {
		switch {
		case !s.Owned || !s.HasHeader:
		case s.Header.DisableModelInvocation:
			hidden = append(hidden, s)
		default:
			routers = append(routers, s)
		}
	}
	sort.Slice(routers, func(i, j int) bool { return routers[i].Name < routers[j].Name })
	sort.Slice(hidden, func(i, j int) bool { return hidden[i].Name < hidden[j].Name })
	for _, h := range hidden {
		for _, r := range routers {
			if !isParentRouter(r, h.Name) {
				continue
			}
			ev := parsed[r.Package]
			if ev == nil || delegates(ev, h.Name) {
				continue
			}
			add(r.Package, "router %s evals/evals.json has no delegation case covering hidden child %s", r.Name, h.Name)
		}
	}
}

// isParentRouter reports whether the advertised skill r is a parent router of
// the hidden skill named hidden: hidden is named r-<suffix>, or r's body links
// directly to the sibling source ./<hidden>.md.
func isParentRouter(r skilllint.Skill, hidden string) bool {
	if r.Name == hidden {
		return false
	}
	if strings.HasPrefix(hidden, r.Name+"-") {
		return true
	}
	for _, l := range r.Doc.Links {
		dest := l.Destination
		if i := strings.IndexAny(dest, "#?"); i >= 0 {
			dest = dest[:i]
		}
		if dest != "" && path.Clean(dest) == hidden+".md" {
			return true
		}
	}
	return false
}

// delegates reports whether ev has a trigger or loaded case whose
// expectation references the skill named hidden.
func delegates(ev *skillstd.Evals, hidden string) bool {
	re := regexp.MustCompile(`(^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(hidden) + `($|[^A-Za-z0-9_-])`)
	for _, c := range ev.Evals {
		if c.Mode != skillstd.ModeTrigger && c.Mode != skillstd.ModeLoaded {
			continue
		}
		for _, text := range expectTexts(c.Expect) {
			if re.MatchString(text) {
				return true
			}
		}
	}
	return false
}

// expectTexts lists the strings of an expectation that can name a skill:
// outcome contains and regex, code grader ids and command words, and rubric
// criterion descriptions.
func expectTexts(e skillstd.Expect) []string {
	var out []string
	if o := e.Outcome; o != nil {
		out = append(out, o.Contains...)
		out = append(out, o.Regex...)
		for _, g := range o.CodeGraders {
			out = append(out, g.ID)
			out = append(out, g.Command...)
		}
	}
	if r := e.Rubric; r != nil {
		for _, c := range r.Criteria {
			out = append(out, c.Description)
		}
	}
	return out
}

// hasBehavioralExpectation reports whether e asserts anything concrete about
// the run: an outcome check, a process constraint or a rubric.
func hasBehavioralExpectation(e skillstd.Expect) bool {
	if o := e.Outcome; o != nil && (len(o.Contains) > 0 || len(o.NotContains) > 0 || len(o.Regex) > 0 || len(o.CodeGraders) > 0) {
		return true
	}
	if p := e.Process; p != nil {
		if p.SkillRead != nil || len(p.ToolCalled) > 0 || len(p.ToolNotCalled) > 0 || len(p.ToolSequence) > 0 || p.MaxTurns != nil || p.MaxToolErrors != nil {
			return true
		}
	}
	return e.Rubric != nil && len(e.Rubric.Criteria) > 0
}
