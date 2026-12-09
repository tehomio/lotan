package skillstd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/evalcore"
)

// Bounds of an evals/evals.json file.
const (
	// EvalsRel is the package-relative path of the evals file.
	EvalsRel         = "evals/evals.json"
	EvalsSchema      = 1
	MaxEvalsBytes    = 256 << 10
	MaxEvalCases     = 50
	MaxPromptChars   = 8000
	maxGraderTimeout = 3600
)

// Case modes.
const (
	ModeTrigger     = "trigger"
	ModeAntiTrigger = "anti-trigger"
	ModeLoaded      = "loaded"
)

// Pillars a rubric criterion grades.
var pillars = evalcore.Pillars

// ErrNoEvals is returned by ValidateEvals when the package has no evals file.
var ErrNoEvals = errors.New("no evals/evals.json")

var caseIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Evals is the parsed evals/evals.json.
type Evals struct {
	SchemaVersion int    `json:"schema_version"`
	Skill         string `json:"skill"`
	Evals         []Case `json:"evals"`
}

// Case is one eval: a prompt and what a good run looks like.
type Case struct {
	ID       string   `json:"id"`
	Mode     string   `json:"mode"`
	Prompt   string   `json:"prompt"`
	Fixtures []string `json:"fixtures,omitempty"`
	Expect   Expect   `json:"expect"`
}

// The expectation and rubric types are evalcore's, shared with persona evals.
type (
	// Expect groups the assertions of a case by pillar.
	Expect = evalcore.Expect
	// Outcome asserts on the final answer and the work product.
	Outcome = evalcore.Outcome
	// CodeGrader is a command run in the trial's work directory.
	CodeGrader = evalcore.CodeGrader
	// Process asserts on the trajectory.
	Process = evalcore.Process
	// Style asserts on the shape of the answer.
	Style = evalcore.Style
	// Efficiency bounds the cost of a run.
	Efficiency = evalcore.Efficiency
	// Rubric is the criteria a judge grades a run against.
	Rubric = evalcore.Rubric
	// Criterion is one rubric line.
	Criterion = evalcore.Criterion
)

// ExpectedSkillRead returns whether a run that carries the skill must read
// it: an explicit process.skill_read wins, else true for trigger cases, false
// for anti-trigger cases and nil (unchecked) for loaded cases. It is for arms
// that carry the skill; callers must not apply it to a without_skill baseline.
func (c Case) ExpectedSkillRead() *bool {
	if c.Expect.Process != nil && c.Expect.Process.SkillRead != nil {
		v := *c.Expect.Process.SkillRead
		return &v
	}
	var v bool
	switch c.Mode {
	case ModeTrigger:
		v = true
	case ModeAntiTrigger:
		v = false
	default:
		return nil
	}
	return &v
}

// RubricDigest is evalcore.RubricDigest: the SHA-256 of the rubric's
// canonical JSON, stable across criterion order and runs.
func RubricDigest(r Rubric) string { return evalcore.RubricDigest(r) }

// ParseEvals decodes and schema-validates the content of an evals file. Every
// problem is returned (in file order), not just the first; the *Evals is
// non-nil whenever the JSON decoded, so a caller can still inspect it.
// Fixture and grader paths are checked for shape only; ValidateEvals also
// checks them against the package.
func ParseEvals(data []byte) (*Evals, []string) {
	if len(data) > MaxEvalsBytes {
		return nil, []string{fmt.Sprintf("file is larger than %d bytes", MaxEvalsBytes)}
	}
	var ev Evals
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		return nil, []string{fmt.Sprintf("invalid JSON: %v", err)}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, []string{"invalid JSON: content after the top-level value"}
	}
	return &ev, checkEvals(&ev)
}

func checkEvals(ev *Evals) []string {
	var p problems
	if ev.SchemaVersion != EvalsSchema {
		p.addf("schema_version %d is not supported (want %d)", ev.SchemaVersion, EvalsSchema)
	}
	if strings.TrimSpace(ev.Skill) == "" {
		p.addf("skill is empty")
	}
	if n := len(ev.Evals); n < 1 || n > MaxEvalCases {
		p.addf("evals has %d cases; it must have 1 to %d", n, MaxEvalCases)
	}
	seen := map[string]bool{}
	for i, c := range ev.Evals {
		where := fmt.Sprintf("evals[%d]", i)
		if caseIDRE.MatchString(c.ID) {
			where = fmt.Sprintf("evals[%d] (%s)", i, c.ID)
			if seen[c.ID] {
				p.addf("%s: duplicate id", where)
			}
			seen[c.ID] = true
		} else {
			p.addf("%s: id %q must match %s", where, c.ID, caseIDRE)
		}
		checkCase(&p, where, c)
	}
	return p.list
}

type problems struct{ list []string }

func (p *problems) addf(format string, args ...any) {
	p.list = append(p.list, fmt.Sprintf(format, args...))
}

func checkCase(p *problems, where string, c Case) {
	switch c.Mode {
	case ModeTrigger, ModeAntiTrigger, ModeLoaded:
	default:
		p.addf("%s: mode %q must be trigger, anti-trigger or loaded", where, c.Mode)
	}
	if n := utf8.RuneCountInString(c.Prompt); n < 1 || n > MaxPromptChars {
		p.addf("%s: prompt is %d characters; it must have 1 to %d", where, n, MaxPromptChars)
	}
	for _, f := range c.Fixtures {
		if err := relPath(f); err != nil {
			p.addf("%s: fixture %q: %v", where, f, err)
		}
	}
	e := c.Expect
	if o := e.Outcome; o != nil {
		for _, re := range o.Regex {
			if _, err := regexp.Compile(re); err != nil {
				p.addf("%s: expect.outcome.regex %q is not valid RE2: %v", where, re, err)
			}
		}
		ids := map[string]bool{}
		for _, g := range o.CodeGraders {
			checkGrader(p, where, g, ids)
		}
	}
	if pr := e.Process; pr != nil {
		if pr.MaxTurns != nil && *pr.MaxTurns < 1 {
			p.addf("%s: expect.process.max_turns must be at least 1", where)
		}
		if pr.MaxToolErrors != nil && *pr.MaxToolErrors < 0 {
			p.addf("%s: expect.process.max_tool_errors must not be negative", where)
		}
	}
	if s := e.Style; s != nil && s.MaxOutputChars != nil && *s.MaxOutputChars < 1 {
		p.addf("%s: expect.style.max_output_chars must be at least 1", where)
	}
	if ef := e.Efficiency; ef != nil {
		if ef.MaxWallMS != nil && *ef.MaxWallMS < 1 {
			p.addf("%s: expect.efficiency.max_wall_ms must be at least 1", where)
		}
		if ef.MaxTokens != nil && *ef.MaxTokens < 1 {
			p.addf("%s: expect.efficiency.max_tokens must be at least 1", where)
		}
		if r := ef.MinCacheHitRatio; r != nil && (*r < 0 || *r > 1 || math.IsNaN(*r)) {
			p.addf("%s: expect.efficiency.min_cache_hit_ratio must be between 0 and 1", where)
		}
	}
	if r := e.Rubric; r != nil {
		checkRubric(p, where, r)
	}
}

func checkGrader(p *problems, where string, g CodeGrader, ids map[string]bool) {
	if !caseIDRE.MatchString(g.ID) || ids[g.ID] {
		p.addf("%s: code grader id %q must match %s and be unique", where, g.ID, caseIDRE)
	}
	ids[g.ID] = true
	if len(g.Command) == 0 || g.Command[0] == "" {
		p.addf("%s: code grader %q needs a command", where, g.ID)
	}
	if g.TimeoutS < 1 || g.TimeoutS > maxGraderTimeout {
		p.addf("%s: code grader %q timeout_s must be 1 to %d", where, g.ID, maxGraderTimeout)
	}
	for _, a := range g.GraderPaths() {
		if err := relPath(a); err != nil {
			p.addf("%s: code grader %q path %q: %v", where, g.ID, a, err)
		}
	}
}

func checkRubric(p *problems, where string, r *Rubric) {
	if len(r.Criteria) == 0 {
		p.addf("%s: expect.rubric needs at least one criterion", where)
	}
	if !(r.PassThreshold > 0 && r.PassThreshold <= 1) {
		p.addf("%s: expect.rubric.pass_threshold must be in (0, 1]", where)
	}
	ids := map[string]bool{}
	for _, c := range r.Criteria {
		switch {
		case !caseIDRE.MatchString(c.ID) || ids[c.ID]:
			p.addf("%s: rubric criterion id %q must match %s and be unique", where, c.ID, caseIDRE)
		case !contains(pillars, c.Pillar):
			p.addf("%s: rubric criterion %q pillar %q must be one of %s", where, c.ID, c.Pillar, strings.Join(pillars, ", "))
		case strings.TrimSpace(c.Description) == "":
			p.addf("%s: rubric criterion %q needs a description", where, c.ID)
		case !(c.Weight > 0) || math.IsInf(c.Weight, 0):
			p.addf("%s: rubric criterion %q weight must be positive", where, c.ID)
		}
		ids[c.ID] = true
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// relPath checks the shape of a package-relative path: relative, "/"
// separated and not climbing out through "..".
func relPath(p string) error {
	switch {
	case p == "":
		return errors.New("is empty")
	case strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.ContainsRune(p, 0):
		return errors.New("must be a relative slash-separated path")
	}
	if c := path.Clean(p); c == ".." || strings.HasPrefix(c, "../") {
		return errors.New("leaves the skill package")
	}
	return nil
}

// ValidateEvals validates the evals/evals.json of the skill package rooted at
// pkg: the schema (see ParseEvals) and that every fixture and every
// code-grader script path exists as a file or directory inside the package.
// Paths resolve through pkg, so a symlink or ".." cannot reach outside it.
// It returns ErrNoEvals when the package has no evals file.
func ValidateEvals(pkg *os.Root) (*Evals, []string, error) {
	info, err := pkg.Stat(EvalsRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNoEvals
	}
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsRel, trimPathError(err))}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, []string{EvalsRel + " is not a regular file"}, nil
	}
	if info.Size() > MaxEvalsBytes {
		return nil, []string{fmt.Sprintf("%s is larger than %d bytes", EvalsRel, MaxEvalsBytes)}, nil
	}
	f, err := pkg.Open(EvalsRel)
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsRel, trimPathError(err))}, nil
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxEvalsBytes+1))
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsRel, trimPathError(err))}, nil
	}
	ev, probs := ParseEvals(data)
	if ev == nil {
		return nil, probs, nil
	}
	for i, c := range ev.Evals {
		where := fmt.Sprintf("evals[%d] (%s)", i, c.ID)
		for _, f := range c.Fixtures {
			probs = append(probs, packagePath(pkg, where, "fixture", f)...)
		}
		if c.Expect.Outcome != nil {
			for _, g := range c.Expect.Outcome.CodeGraders {
				for _, gp := range g.GraderPaths() {
					probs = append(probs, packagePath(pkg, where, "code grader "+g.ID+" script", gp)...)
				}
			}
		}
	}
	return ev, probs, nil
}

// packagePath reports a path that is well-formed but missing, or that
// resolves outside the package.
func packagePath(pkg *os.Root, where, what, rel string) []string {
	if relPath(rel) != nil {
		return nil // already reported by the schema check
	}
	if _, err := pkg.Stat(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []string{fmt.Sprintf("%s: %s %q does not exist in the package", where, what, rel)}
		}
		return []string{fmt.Sprintf("%s: %s %q does not resolve inside the package: %v", where, what, rel, trimPathError(err))}
	}
	return nil
}
