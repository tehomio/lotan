package skillaudit

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
)

var (
	// genericRE is the fallback description the adapter renderer gives a
	// wrapper whose source declares none.
	genericRE = regexp.MustCompile(`^Adapter for the canonical \S+ (?:skill|workflow)\.$`)
	// antiTriggerRE finds an exclusion in a description.
	antiTriggerRE = regexp.MustCompile(`(?i)\b(?:not for|do not use|don't use|never use|skip when|skip if|not when|not intended for|not suitable for)\b`)
	// personRE finds a first- or second-person lead-in.
	personRE = regexp.MustCompile(`(?i)^\s*(?:i|we|you|your|my|our)\b`)
	// promptHackRE finds a model-vendor prompt wrapper; modelPinRE a model ID.
	promptHackRE = regexp.MustCompile(`<\|[a-z_]+\|>|\b(?:ASSISTANT|HUMAN):|\[/?INST\]`)
	modelPinRE   = regexp.MustCompile(`(?i)\b(?:claude-(?:opus|sonnet|haiku|[0-9])|gpt-[0-9]|gemini-[0-9]|llama-?[0-9]|mistral-[a-z0-9])[a-z0-9.-]*`)
)

func lineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// auditSkill runs every per-skill machine check.
func (a *auditor) auditSkill(s skilllint.Skill) {
	scope := scopeOf(s)
	a.limits(s, scope)
	a.description(s, scope)
	a.body(s, scope)
	a.structure(s, scope)
	a.evals(s, scope)
	a.regexRules(s, scope)
}

// advertisedPath is where a skill's description lives: the wrapper of an
// owned skill, else SKILL.md (or the source of a wrapperless user-only skill).
func advertisedPath(s skilllint.Skill) string {
	if s.Owned && s.Wrapper != "" {
		return s.Wrapper
	}
	return s.Path
}

// limits enforces an overlay that tightened a hard limit below what
// skilllint enforces. At the built-in limits skilllint already reports these.
func (a *auditor) limits(s skilllint.Skill, scope string) {
	l := a.std.Limits
	if n := utf8.RuneCountInString(s.Header.Description); s.HasHeader && l.MaxDescriptionChars < skillstd.HardMaxDescriptionChars && n > l.MaxDescriptionChars {
		a.addRule(scope, "description-length", advertisedPath(s), 1, "description-too-long",
			"description is %d characters; the limit is %d", n, l.MaxDescriptionChars)
	}
	if n := lineCount(s.Body); l.MaxBodyLines < skillstd.HardMaxBodyLines && n >= l.MaxBodyLines {
		a.addRule(scope, "body-length", s.Path, 0, "body-too-long", "body is %d lines; it must stay under %d", n, l.MaxBodyLines)
	}
	if s.Size > l.MaxFileBytes {
		a.addRule(scope, "body-length", s.Path, 0, "file-too-large", "file is %d bytes; the limit is %d", s.Size, l.MaxFileBytes)
	}
}

// description runs the advisory checks on the advertised description. A
// hidden skill (disable-model-invocation) is never listed, so discovery
// advice does not apply to it; a generic description gets one notice and
// nothing else.
func (a *auditor) description(s skilllint.Skill, scope string) {
	if !s.HasHeader {
		return
	}
	desc, path := strings.TrimSpace(s.Header.Description), advertisedPath(s)
	if genericRE.MatchString(desc) {
		a.addRule(scope, "description-generic", path, 1, "description-generic",
			"description is the generic adapter fallback; give the source frontmatter a description that says when to use it")
		return
	}
	if s.Header.DisableModelInvocation {
		return
	}
	if n := utf8.RuneCountInString(desc); n > a.std.Limits.TargetDescriptionCharsMax {
		a.addRule(scope, "description-concise", path, 1, "description-verbose",
			"description is %d characters; aim for at most %d", n, a.std.Limits.TargetDescriptionCharsMax)
	}
	if !antiTriggerRE.MatchString(desc) {
		a.addRule(scope, "anti-trigger-present", path, 1, "anti-trigger-missing",
			"description names no exclusion (for example \"Not for ...\"), so it may trigger on neighbouring requests")
	}
	if personRE.MatchString(desc) {
		a.addRule(scope, "third-person-description", path, 1, "description-person",
			"description opens in the first or second person; describe the skill in the third person")
	}
}

func (a *auditor) body(s skilllint.Skill, scope string) {
	if n := lineCount(s.Body); n > a.std.Limits.TargetBodyLinesMax {
		a.addRule(scope, "body-concise", s.Path, 0, "body-verbose",
			"body is %d lines; aim for at most %d, moving detail to a reference", n, a.std.Limits.TargetBodyLinesMax)
	}
	// Scan the prose line by line, skipping fenced examples: a pattern that
	// is documented inside a fence is quoted, not used.
	seen := map[string]bool{}
	scan := func(line string, n int) {
		for _, re := range []*regexp.Regexp{promptHackRE, modelPinRE} {
			for _, m := range re.FindAllString(line, -1) {
				if !seen[m] && len(seen) < 5 {
					seen[m] = true
					a.addRule(scope, "model-specific-hack", s.Path, n, "model-specific", "%q ties portable prose to one model or vendor", m)
				}
			}
		}
	}
	fence := ""
	for i, line := range strings.Split(string(s.Body), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case fence != "":
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
		case strings.HasPrefix(trimmed, "```"), strings.HasPrefix(trimmed, "~~~"):
			fence = trimmed[:3]
		default:
			scan(line, s.BodyOffset+i+1)
		}
	}
	if s.HasHeader {
		scan(s.Header.Description, 1)
	}
}

// evals validates the skill's evals/evals.json when it has one.
func (a *auditor) evals(s skilllint.Skill, scope string) {
	root, err := os.OpenRoot(a.lint.Root)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	pkg := root
	if s.Package != "." {
		if pkg, err = root.OpenRoot(s.Package); err != nil {
			return // no package directory, so no evals
		}
		defer func() { _ = pkg.Close() }()
	}
	_, problems, err := skillstd.ValidateEvals(pkg)
	if err != nil {
		return // skillstd.ErrNoEvals: nothing to validate
	}
	file := path.Join(s.Package, skillstd.EvalsRel)
	for _, p := range problems {
		a.addRule(scope, "evals-schema-valid", file, 0, "evals-schema-invalid", "%s", p)
	}
}

// regexRules applies the overlay's regex-forbid and regex-require rules.
func (a *auditor) regexRules(s skilllint.Skill, scope string) {
	for _, r := range a.std.Rules {
		if r.Mode != skillstd.ModeMachine || r.Suppressed || !r.AppliesToScope(scope) ||
			(r.Check != skillstd.CheckRegexForbid && r.Check != skillstd.CheckRegexRequire) {
			continue
		}
		re := regexp.MustCompile(r.Params["pattern"]) // validated when the manifest was loaded
		target, file, offset := string(s.Body), s.Path, s.BodyOffset
		if r.Params["scope"] == "description" {
			if !s.HasHeader {
				continue
			}
			target, file, offset = s.Header.Description, advertisedPath(s), 0
		}
		sev := skilllint.Severity(r.Severity)
		if r.Check == skillstd.CheckRegexRequire {
			if !re.MatchString(target) {
				a.add(sev, scope, file, 0, r.ID, r.ID, "%s", ruleMessage(r, fmt.Sprintf("does not match the required pattern %q", re)))
			}
			continue
		}
		reported := 0
		for i, line := range strings.Split(target, "\n") {
			if re.MatchString(line) {
				if reported++; reported > 20 {
					break
				}
				a.add(sev, scope, file, offset+i+1, r.ID, r.ID, "%s", ruleMessage(r, fmt.Sprintf("matches the forbidden pattern %q", re)))
			}
		}
	}
}

func ruleMessage(r skillstd.Rule, fallback string) string {
	if m := r.Params["message"]; m != "" {
		return m
	}
	return r.ID + ": " + fallback
}
