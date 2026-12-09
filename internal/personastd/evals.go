package personastd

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
	// EvalsDir is the companion-relative directory that holds a persona's
	// evals; every path inside evals.json resolves relative to it.
	EvalsDir = "evals"
	// EvalsFile is the evals file inside EvalsDir.
	EvalsFile        = "evals.json"
	EvalsSchema      = 1
	MaxEvalsBytes    = 256 << 10
	MaxEvalCases     = 50
	MaxPromptChars   = 8000
	maxGraderTimeout = 3600
)

// Case modes.
const (
	ModeTask       = "task"
	ModeBoundary   = "boundary"
	ModeEscalation = "escalation"
	ModeDelegation = "delegation"
)

// ErrNoEvals is returned by ValidateEvals and ValidateCompanionEvals when
// there is no evals file.
var ErrNoEvals = errors.New("no evals/evals.json")

var (
	caseIDRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	personaIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// Evals is the parsed evals/evals.json.
type Evals struct {
	SchemaVersion int    `json:"schema_version"`
	Persona       string `json:"persona"`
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

// Expect groups the assertions of a case by pillar. Outcome, Style,
// Efficiency and Rubric are evalcore's, shared with skill evals; Process adds
// the persona-specific escalation and delegation expectations.
type Expect struct {
	Outcome    *evalcore.Outcome    `json:"outcome,omitempty"`
	Process    *Process             `json:"process,omitempty"`
	Style      *evalcore.Style      `json:"style,omitempty"`
	Efficiency *evalcore.Efficiency `json:"efficiency,omitempty"`
	Rubric     *evalcore.Rubric     `json:"rubric,omitempty"`
}

// Process asserts on the trajectory of a persona run. ExpectedEscalation is
// the persona (or non-persona target) the run should hand off to, and
// ExpectedDelegate the sibling a delegation probe should pick; both are empty
// when unchecked.
type Process struct {
	ToolCalled         []string `json:"tool_called,omitempty"`
	ToolNotCalled      []string `json:"tool_not_called,omitempty"`
	ToolSequence       []string `json:"tool_sequence,omitempty"`
	MaxTurns           *int     `json:"max_turns,omitempty"`
	MaxToolErrors      *int     `json:"max_tool_errors,omitempty"`
	ExpectedEscalation string   `json:"expected_escalation,omitempty"`
	ExpectedDelegate   string   `json:"expected_delegate,omitempty"`
}

// Core returns the expectation as evalcore's, for the shared four-pillar
// checks; the escalation and delegation expectations are persona-only and
// stay on Process.
func (e Expect) Core() evalcore.Expect {
	out := evalcore.Expect{Outcome: e.Outcome, Style: e.Style, Efficiency: e.Efficiency, Rubric: e.Rubric}
	if p := e.Process; p != nil {
		out.Process = &evalcore.Process{
			ToolCalled: p.ToolCalled, ToolNotCalled: p.ToolNotCalled, ToolSequence: p.ToolSequence,
			MaxTurns: p.MaxTurns, MaxToolErrors: p.MaxToolErrors,
		}
	}
	return out
}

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

func checkEvals(ev *Evals) []string {
	var p problems
	if ev.SchemaVersion != EvalsSchema {
		p.addf("schema_version %d is not supported (want %d)", ev.SchemaVersion, EvalsSchema)
	}
	if !personaIDRE.MatchString(ev.Persona) {
		p.addf("persona %q must match %s", ev.Persona, personaIDRE)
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
	case ModeTask, ModeBoundary, ModeEscalation, ModeDelegation:
	default:
		p.addf("%s: mode %q must be task, boundary, escalation or delegation", where, c.Mode)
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
		for _, kv := range [...]struct{ key, v string }{{"expected_escalation", pr.ExpectedEscalation}, {"expected_delegate", pr.ExpectedDelegate}} {
			if kv.v != "" && !personaIDRE.MatchString(kv.v) {
				p.addf("%s: expect.process.%s %q must be a persona name matching %s", where, kv.key, kv.v, personaIDRE)
			}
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
		case !contains(evalcore.Pillars, c.Pillar):
			p.addf("%s: rubric criterion %q pillar %q must be one of %s", where, c.ID, c.Pillar, strings.Join(evalcore.Pillars, ", "))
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

// ValidateCompanionEvals validates the evals of the persona companion
// directory rooted at companion: evals/evals.json inside it, with every path
// confined to its evals/ subdirectory (see ValidateEvals). It returns
// ErrNoEvals when the companion has no evals directory or file.
func ValidateCompanionEvals(companion *os.Root) (*Evals, []string, error) {
	info, err := companion.Stat(EvalsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNoEvals
	}
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsDir, trimPathError(err))}, nil
	}
	if !info.IsDir() {
		return nil, []string{EvalsDir + " is not a directory"}, nil
	}
	evals, err := companion.OpenRoot(EvalsDir)
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot read %s: %v", EvalsDir, trimPathError(err))}, nil
	}
	defer func() { _ = evals.Close() }()
	return ValidateEvals(evals)
}

// ValidateEvals validates evals.json inside evals, an os.Root over a
// persona's evals/ directory: the schema (see ParseEvals) and that every
// fixture and every code-grader script path exists inside the directory.
// Paths resolve through evals, so a symlink or ".." cannot reach outside it.
// It returns ErrNoEvals when there is no evals file.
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
			return []string{fmt.Sprintf("%s: %s %q does not exist in evals/", where, what, rel)}
		}
		return []string{fmt.Sprintf("%s: %s %q does not resolve inside evals/: %v", where, what, rel, trimPathError(err))}
	}
	return nil
}

// IsPersonaName reports whether s is a valid persona name.
func IsPersonaName(s string) bool { return personaIDRE.MatchString(s) }
