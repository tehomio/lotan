package contextstd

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
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/evalcore"
)

// Bounds of a context evals file.
const (
	// EvalsDir is the repo-relative directory that holds a repository's
	// context evals; every fixture and grader path inside the evals file
	// resolves relative to it.
	EvalsDir = ".agents/context-evals"
	// EvalsFile is the evals file inside EvalsDir.
	EvalsFile        = "evals.json"
	EvalsSchema      = 1
	MaxEvalsBytes    = 256 << 10
	MaxEvalCases     = 50
	MaxEvalTargets   = 32
	MaxPromptChars   = 8000
	maxGraderTimeout = 3600
)

// Case modes. A task case measures whether the context lifts an ordinary task;
// a constraint case whether a stated invariant is honoured; a navigation case
// whether the agent follows a pointer to the on-demand doc that answers it.
const (
	ModeTask       = "task"
	ModeConstraint = "constraint"
	ModeNavigation = "navigation"
)

// ErrNoEvals is returned by ValidateEvals and ValidateRepoEvals when there is
// no evals file.
var ErrNoEvals = errors.New("no " + EvalsDir + "/" + EvalsFile)

var caseIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Evals is the parsed context evals file. Targets are the repo-relative
// context files under evaluation (for example AGENTS.md); an A/B eval
// ablates them.
type Evals struct {
	SchemaVersion int      `json:"schema_version"`
	Targets       []string `json:"targets"`
	Evals         []Case   `json:"evals"`
}

// Case is one eval: a prompt and what a good run looks like.
type Case struct {
	ID       string   `json:"id"`
	Mode     string   `json:"mode"`
	Prompt   string   `json:"prompt"`
	Fixtures []string `json:"fixtures,omitempty"`
	Expect   Expect   `json:"expect"`
}

// Expect is evalcore's four-pillar expectation, shared with skill and persona
// evals.
type Expect = evalcore.Expect

// RubricDigest is evalcore.RubricDigest: the SHA-256 of the rubric's
// canonical JSON, stable across criterion order and runs.
func RubricDigest(r evalcore.Rubric) string { return evalcore.RubricDigest(r) }

// ParseEvals decodes and schema-validates the content of an evals file. Every
// problem is returned (in file order), not just the first; the *Evals is
// non-nil whenever the JSON decoded, so a caller can still inspect it.
// Fixture and grader paths are checked for shape only; ValidateEvals also
// checks them against the evals directory.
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

type problems struct{ list []string }

func (p *problems) addf(format string, args ...any) {
	p.list = append(p.list, fmt.Sprintf(format, args...))
}

func checkEvals(ev *Evals) []string {
	var p problems
	if ev.SchemaVersion != EvalsSchema {
		p.addf("schema_version %d is not supported (want %d)", ev.SchemaVersion, EvalsSchema)
	}
	if n := len(ev.Targets); n < 1 || n > MaxEvalTargets {
		p.addf("targets has %d entries; it must have 1 to %d", n, MaxEvalTargets)
	}
	for i, t := range ev.Targets {
		if err := repoRelPath(t); err != nil {
			p.addf("targets[%d] %q %v", i, t, err)
		} else if slices.Contains(ev.Targets[:i], t) {
			p.addf("targets[%d] %q is listed twice", i, t)
		}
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

func checkCase(p *problems, where string, c Case) {
	switch c.Mode {
	case ModeTask, ModeConstraint, ModeNavigation:
	default:
		p.addf("%s: mode %q must be task, constraint or navigation", where, c.Mode)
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

func checkGrader(p *problems, where string, g evalcore.CodeGrader, ids map[string]bool) {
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

func checkRubric(p *problems, where string, r *evalcore.Rubric) {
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
		case !slices.Contains(evalcore.Pillars, c.Pillar):
			p.addf("%s: rubric criterion %q pillar %q must be one of %s", where, c.ID, c.Pillar, strings.Join(evalcore.Pillars, ", "))
		case strings.TrimSpace(c.Description) == "":
			p.addf("%s: rubric criterion %q needs a description", where, c.ID)
		case !(c.Weight > 0) || math.IsInf(c.Weight, 0):
			p.addf("%s: rubric criterion %q weight must be positive", where, c.ID)
		}
		ids[c.ID] = true
	}
}

// relPath checks the shape of an evals-relative path: relative, "/"
// separated and not climbing out through "..".
func relPath(p string) error {
	switch {
	case p == "":
		return errors.New("is empty")
	case strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.ContainsRune(p, 0):
		return errors.New("must be a relative slash-separated path")
	}
	if c := path.Clean(p); c == ".." || strings.HasPrefix(c, "../") {
		return errors.New("leaves the evals directory")
	}
	return nil
}

// ValidateRepoEvals validates the context evals of the repository rooted at
// repo: EvalsFile inside EvalsDir, with every path confined to EvalsDir (see
// ValidateEvals), and every target existing in the repository. It returns
// ErrNoEvals when the repository has no evals directory or file.
func ValidateRepoEvals(repo *os.Root) (*Evals, []string, error) {
	info, err := repo.Stat(EvalsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNoEvals
	}
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsDir, trimPathError(err))}, nil
	}
	if !info.IsDir() {
		return nil, []string{EvalsDir + " is not a directory"}, nil
	}
	dir, err := repo.OpenRoot(EvalsDir)
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsDir, trimPathError(err))}, nil
	}
	defer func() { _ = dir.Close() }()
	ev, probs, err := ValidateEvals(dir)
	if ev == nil || err != nil {
		return ev, probs, err
	}
	for i, t := range ev.Targets {
		if repoRelPath(t) != nil {
			continue // already reported by the schema check
		}
		if info, err := repo.Stat(t); err != nil || !info.Mode().IsRegular() {
			probs = append(probs, fmt.Sprintf("targets[%d] %q is not a file in the repository", i, t))
		}
	}
	return ev, probs, nil
}

// ValidateEvals validates EvalsFile inside evals, an os.Root over a
// repository's EvalsDir: the schema (see ParseEvals) and that every fixture
// and every code-grader script path exists inside the directory. Paths
// resolve through evals, so a symlink or ".." cannot reach outside it. It
// returns ErrNoEvals when there is no evals file.
func ValidateEvals(evals *os.Root) (*Evals, []string, error) {
	const rel = EvalsDir + "/" + EvalsFile
	info, err := evals.Stat(EvalsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNoEvals
	}
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", rel, trimPathError(err))}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, []string{rel + " is not a regular file"}, nil
	}
	if info.Size() > MaxEvalsBytes {
		return nil, []string{fmt.Sprintf("%s is larger than %d bytes", rel, MaxEvalsBytes)}, nil
	}
	f, err := evals.Open(EvalsFile)
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", rel, trimPathError(err))}, nil
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, MaxEvalsBytes+1))
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", rel, trimPathError(err))}, nil
	}
	ev, probs := ParseEvals(data)
	if ev == nil {
		return nil, probs, nil
	}
	for i, c := range ev.Evals {
		where := fmt.Sprintf("evals[%d] (%s)", i, c.ID)
		for _, f := range c.Fixtures {
			probs = append(probs, evalsPath(evals, where, "fixture", f)...)
		}
		if c.Expect.Outcome != nil {
			for _, g := range c.Expect.Outcome.CodeGraders {
				for _, gp := range g.GraderPaths() {
					probs = append(probs, evalsPath(evals, where, "code grader "+g.ID+" script", gp)...)
				}
			}
		}
	}
	return ev, probs, nil
}

// evalsPath reports a path that is well-formed but missing, or that resolves
// outside the evals directory.
func evalsPath(evals *os.Root, where, what, rel string) []string {
	if relPath(rel) != nil {
		return nil // already reported by the schema check
	}
	if _, err := evals.Stat(rel); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []string{fmt.Sprintf("%s: %s %q does not exist in %s/", where, what, rel, EvalsDir)}
		}
		return []string{fmt.Sprintf("%s: %s %q does not resolve inside %s/: %v", where, what, rel, EvalsDir, trimPathError(err))}
	}
	return nil
}
