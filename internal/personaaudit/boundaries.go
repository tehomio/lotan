package personaaudit

import (
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/personalint"
)

const (
	boundaryStandard = "tool-boundary-compliance"
	orchestrator     = "build-orchestrator"
)

var (
	// toolTokenRE is one well-formed excludeTools entry.
	toolTokenRE = regexp.MustCompile(`^[A-Za-z0-9_*-]+$`)
	// reviewMustExclude are the Pi tools a review persona may never hold.
	reviewMustExclude = []string{"edit", "write"}
	// agyMutating are the Agy tools that write, execute or spawn; a review
	// persona is read-only. Both canonical CLI tool names (write_file,
	// edit_file) and legacy IDE names (write_to_file, replace_file_content)
	// are forbidden.
	agyMutating = []string{"run_command", "write_file", "edit_file", "write_to_file", "replace_file_content", "invoke_subagent"}
	// spawnTools name subagent spawning in a tools allowlist.
	spawnTools = []string{"subagent", "subagents", "invoke_subagent"}
)

// boundaries checks tool-boundary-compliance: well-formed excludeTools, review
// personas that cannot write or spawn (Pi manifest and rendered adapter, Agy
// adapter), and subagent spawning reserved to build-orchestrator.
func (a *auditor) boundaries(p personalint.Persona, scope string) {
	type declared struct {
		path string
		set  bool
		val  string
	}
	pi := []declared{{p.DescriptionPath, p.HasExcludeTools, p.ExcludeTools}}
	if p.Owned && p.Pi != nil {
		pi = append(pi, declared{p.Pi.Path, p.Pi.HasExcludeTools, p.Pi.ExcludeTools})
	}
	review := p.Role == "review"
	for _, d := range pi {
		if !d.set {
			if review {
				a.addRule(scope, boundaryStandard, d.path, 0, "review-not-read-only",
					"review persona %q declares no excludeTools; it must exclude %s", p.Name, strings.Join(reviewMustExclude, " and "))
			}
			continue
		}
		tokens, ok := splitExclude(d.val)
		if !ok {
			a.addRule(scope, boundaryStandard, d.path, 0, "exclude-tools-invalid",
				"excludeTools %q must be non-empty comma-separated tool names (letters, digits, _, * and -)", d.val)
		}
		for _, must := range reviewMustExclude {
			if review && ok && !containsFold(tokens, must) {
				a.addRule(scope, boundaryStandard, d.path, 0, "review-not-read-only",
					"review persona %q must exclude %s but excludeTools is %q", p.Name, must, d.val)
			}
		}
	}
	if review && p.Agy != nil {
		for _, tool := range agyMutating {
			if tool == "run_command" && p.ReviewShell {
				continue
			}
			if containsFold(p.Agy.Tools, tool) {
				a.addRule(scope, boundaryStandard, p.Agy.Path, 0, "review-agy-mutating-tool",
					"review persona %q is granted %s in its Agy adapter; a reviewer is read-only", p.Name, tool)
			}
		}
	}
	if p.Name == orchestrator {
		return
	}
	tools := []struct {
		path   string
		tokens []string
	}{{p.DescriptionPath, splitTools(p.Tools)}}
	if p.Owned && p.Pi != nil {
		tools = append(tools, struct {
			path   string
			tokens []string
		}{p.Pi.Path, p.Pi.Tools})
	}
	for _, t := range tools {
		for _, spawn := range spawnTools {
			if containsFold(t.tokens, spawn) {
				a.addRule(scope, boundaryStandard, t.path, 0, "subagent-spawn",
					"%q may not spawn subagents; only %s may", p.Name, orchestrator)
			}
		}
	}
	if p.Agy != nil && containsFold(p.Agy.Tools, "invoke_subagent") {
		a.addRule(scope, boundaryStandard, p.Agy.Path, 0, "subagent-spawn",
			"%q may not spawn subagents; only %s may", p.Name, orchestrator)
	}
}

// splitExclude splits an excludeTools value, reporting whether every entry is
// a well-formed tool token.
func splitExclude(v string) ([]string, bool) {
	var out []string
	ok := strings.TrimSpace(v) != ""
	for _, e := range strings.Split(v, ",") {
		e = strings.TrimSpace(e)
		if !toolTokenRE.MatchString(e) {
			ok = false
			continue
		}
		out = append(out, e)
	}
	return out, ok
}

func splitTools(v string) []string {
	return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '[' || r == ']' })
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}
