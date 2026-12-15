package personaeval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/personalint"
	"github.com/tehomio/lotan/internal/personastd"
)

// Snapshot bounds.
const (
	MaxRepeats      = 10
	maxPromptBytes  = 1 << 20
	maxInputBytes   = 8 << 20
	maxMappingBytes = 1 << 20
	maxPlanBytes    = 4 << 20
	maxRosterBytes  = 1 << 20
	maxRoster       = 64
	systemPromptRel = "system-prompt.md"
)

// ThinkingLevels are the thinking levels Pi accepts.
var ThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh"}

var (
	modelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)
	toolRE  = regexp.MustCompile(`^[A-Za-z0-9_*-]+$`)
)

// PrepareOptions configures Prepare. Relative paths resolve against the
// process working directory.
type PrepareOptions struct {
	// Persona is the candidate: a path to a standalone persona (a .md file or
	// a directory holding PERSONA.md), an owned core or overlay source or
	// generated adapter of a Shachar repository, or a bare persona name
	// resolved in the Shachar repository enclosing the working directory.
	Persona string
	// Baseline, when set, makes a prompt A/B (new = Persona, old =
	// Baseline); it resolves like Persona.
	Baseline string
	// Model and Thinking pin the candidate arm (and, in an ablation, both
	// arms); empty leaves the choice to Run.
	Model, Thinking string
	// BaselineModel and BaselineThinking, when either is set, make a
	// tier/model A/B: the old arm runs them (each defaulting to Model and
	// Thinking).
	BaselineModel, BaselineThinking string
	// Cases is an evals.json file; empty uses the candidate's
	// <companion>/evals/evals.json. Fixtures and grader scripts resolve
	// against the directory that holds the file.
	Cases string
	// Roster is a Shachar repository root whose sibling personas (core and
	// overlay, with their advertised descriptions) every delegation case
	// offers; required when a case is a delegation probe.
	Roster string
	// Out is the plan directory to create; empty creates
	// .shachar/eval-runs/persona-<name>-<ts>-<rand> under the working
	// directory.
	Out     string
	Repeats int
	// Now is the clock for the default plan name; nil is time.Now.
	Now func() time.Time
}

// PrepareResult describes a created plan.
type PrepareResult struct {
	Dir     string `json:"plan"`
	Kind    string `json:"kind"`
	Persona string `json:"persona"`
	Cases   int    `json:"cases"`
	Trials  int    `json:"trials"`
	Roster  int    `json:"roster"`
}

// persona is a resolved, materialized persona.
type persona struct {
	name, origin, source string
	// prompt is the materialized system prompt.
	prompt       []byte
	excludeTools []string
	// companion is the absolute companion directory, "" when it has none.
	companion string
}

// Prepare resolves and materializes the arms, snapshots the roster and the
// cases and writes a new blinded plan directory. Any unsafe or invalid input
// is refused (ErrRefused) before the directory is created.
func Prepare(opts PrepareOptions) (PrepareResult, error) {
	if opts.Repeats == 0 {
		opts.Repeats = 1
	}
	if opts.Repeats < 1 || opts.Repeats > MaxRepeats {
		return PrepareResult{}, refusef("--repeats must be between 1 and %d", MaxRepeats)
	}
	if opts.Persona == "" {
		return PrepareResult{}, refusef("--persona is required")
	}
	if err := checkRunFlags(opts.Model, opts.Thinking); err != nil {
		return PrepareResult{}, err
	}
	if err := checkRunFlags(opts.BaselineModel, opts.BaselineThinking); err != nil {
		return PrepareResult{}, err
	}
	cand, err := resolvePersona(opts.Persona)
	if err != nil {
		return PrepareResult{}, err
	}
	kind, arms, order, err := buildArms(opts, cand)
	if err != nil {
		return PrepareResult{}, err
	}
	evals, inputs, err := loadCases(opts.Cases, cand)
	if err != nil {
		return PrepareResult{}, err
	}
	roster, err := loadRoster(opts.Roster, arms, evals)
	if err != nil {
		return PrepareResult{}, err
	}
	out, err := planDir(opts, cand.name)
	if err != nil {
		return PrepareResult{}, err
	}
	plan, mapping, err := assignTrials(evals, order, opts.Repeats)
	if err != nil {
		return PrepareResult{}, err
	}
	plan.Persona, mapping.Kind = cand.name, kind
	prompts := map[string][]byte{}
	for name, a := range arms {
		mapping.Arms[name] = a.arm
		if a.arm.Persona {
			prompts[name] = a.prompt
		}
	}
	var rosterJSON []byte
	if roster != nil {
		rosterJSON = jsonBytes(roster)
		mapping.Roster = &RosterRef{SHA256: evalcore.DigestBytes(rosterJSON), Personas: len(roster.Personas)}
	}
	if err := writePlan(out, plan, mapping, prompts, rosterJSON, inputs); err != nil {
		_ = os.RemoveAll(out)
		return PrepareResult{}, fmt.Errorf("persona eval prepare: %w", err)
	}
	res := PrepareResult{Dir: out, Kind: kind, Persona: cand.name, Cases: len(plan.Cases), Trials: len(plan.Trials)}
	if roster != nil {
		res.Roster = len(roster.Personas)
	}
	return res, nil
}

// checkRunFlags validates a model and a thinking level (either may be empty).
func checkRunFlags(model, thinking string) error {
	if model != "" && !modelRE.MatchString(model) {
		return refusef("model %q is not a model identifier", model)
	}
	if thinking != "" && !contains(ThinkingLevels, thinking) {
		return refusef("thinking %q must be one of %s", thinking, strings.Join(ThinkingLevels, ", "))
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// plannedArm is an arm with its materialized system prompt.
type plannedArm struct {
	arm    Arm
	prompt []byte
}

func personaArm(p persona, model, thinking string) plannedArm {
	return plannedArm{prompt: p.prompt, arm: Arm{Persona: true, Name: p.name, Origin: p.origin, Source: p.source,
		SHA256: evalcore.DigestBytes(p.prompt), Model: model, Thinking: thinking, ExcludeTools: p.excludeTools}}
}

// buildArms decides the plan kind. An ablation's baseline carries no persona
// but the candidate's model, thinking level and excluded tools, so the only
// difference is the system prompt. An A/B's old arm is the baseline persona
// (else the candidate) at the baseline model and thinking (else the
// candidate's); identical arms are refused.
func buildArms(opts PrepareOptions, cand persona) (string, map[string]plannedArm, [2]string, error) {
	newArm := personaArm(cand, opts.Model, opts.Thinking)
	if opts.Baseline == "" && opts.BaselineModel == "" && opts.BaselineThinking == "" {
		without := Arm{Model: opts.Model, Thinking: opts.Thinking, ExcludeTools: cand.excludeTools}
		return KindAblation, map[string]plannedArm{ArmWithPersona: newArm, ArmWithoutPersona: {arm: without}},
			[2]string{ArmWithPersona, ArmWithoutPersona}, nil
	}
	base := cand
	if opts.Baseline != "" {
		var err error
		if base, err = resolvePersona(opts.Baseline); err != nil {
			return "", nil, [2]string{}, err
		}
	}
	model, thinking := opts.BaselineModel, opts.BaselineThinking
	if model == "" {
		model = opts.Model
	}
	if thinking == "" {
		thinking = opts.Thinking
	}
	oldArm := personaArm(base, model, thinking)
	n, o := newArm.arm, oldArm.arm
	if n.SHA256 == o.SHA256 && n.Model == o.Model && n.Thinking == o.Thinking &&
		strings.Join(n.ExcludeTools, ",") == strings.Join(o.ExcludeTools, ",") {
		return "", nil, [2]string{}, refusef("the A/B arms are identical: the baseline must differ in persona, model or thinking")
	}
	return KindAB, map[string]plannedArm{ArmNew: newArm, ArmOld: oldArm}, [2]string{ArmNew, ArmOld}, nil
}

// resolvePersona resolves a path or a bare persona name and materializes it.
func resolvePersona(target string) (persona, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return persona{}, refusef("%s: %v", target, err)
	}
	info, err := os.Lstat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist) && personastd.IsPersonaName(target):
		return resolveName(target)
	case err != nil:
		return persona{}, refusef("%s: %v", target, trimPathErr(err))
	case info.Mode()&fs.ModeSymlink != 0:
		return persona{}, refusef("%s: symlinked personas are not accepted", target)
	case info.IsDir() && personalint.IsShacharRoot(abs):
		return persona{}, refusef("%s is a repository root; name one persona", target)
	}
	rep, err := personalint.Lint(abs)
	if err != nil {
		return persona{}, refusef("%s: %v", target, err)
	}
	for _, p := range rep.Personas {
		if p.Target {
			return materialize(rep, p)
		}
	}
	return persona{}, refusef("%s: no persona found", target)
}

// resolveName finds a core or overlay persona by name in the Shachar
// repository enclosing the working directory.
func resolveName(name string) (persona, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return persona{}, refusef("%v", err)
	}
	root, ok := shacharRoot(cwd)
	if !ok {
		return persona{}, refusef("%q is neither a path nor a persona of an enclosing Shachar repository", name)
	}
	rep, err := personalint.Lint(root)
	if err != nil {
		return persona{}, refusef("%s: %v", root, err)
	}
	for _, p := range rep.Personas {
		if p.Name == name {
			return materialize(rep, p)
		}
	}
	return persona{}, refusef("%q is not a core or overlay persona of %s", name, root)
}

// shacharRoot walks up from dir to the first Shachar repository root.
func shacharRoot(dir string) (string, bool) {
	for {
		if personalint.IsShacharRoot(dir) {
			return dir, true
		}
		next := filepath.Dir(dir)
		if next == dir {
			return "", false
		}
		dir = next
	}
}

// materialize builds the system prompt an arm appends: for an owned persona
// its generated Pi wrapper's body (frontmatter, generated marker and source
// pointer removed, since the canonical body follows inline) and then the
// canonical body; for a standalone persona its body alone.
func materialize(rep personalint.Report, p personalint.Persona) (persona, error) {
	source := filepath.Join(rep.Root, filepath.FromSlash(p.Path))
	if p.Body == nil {
		return persona{}, refusef("%s: the persona source is unreadable", source)
	}
	if !personastd.IsPersonaName(p.Name) {
		return persona{}, refusef("%s: persona name %q is not a valid persona name", source, p.Name)
	}
	out := persona{name: p.Name, origin: p.Origin, source: source}
	if p.Companion != "" {
		out.companion = filepath.Join(rep.Root, filepath.FromSlash(p.Companion))
	}
	tools, has := p.ExcludeTools, p.HasExcludeTools
	var prompt bytes.Buffer
	if p.Owned && p.Pi != nil {
		if !has && p.Pi.HasExcludeTools {
			tools = p.Pi.ExcludeTools
		}
		preamble, err := wrapperPreamble(rep.Root, p.Pi.Path, p.Path)
		if err != nil {
			return persona{}, err
		}
		if len(preamble) > 0 {
			prompt.Write(preamble)
			prompt.WriteString("\n\n")
		}
	}
	prompt.Write(bytes.TrimSpace(p.Body))
	prompt.WriteByte('\n')
	if prompt.Len() > maxPromptBytes {
		return persona{}, refusef("%s: the materialized system prompt is over %d bytes", source, maxPromptBytes)
	}
	out.prompt = prompt.Bytes()
	var err error
	if out.excludeTools, err = parseTools(tools); err != nil {
		return persona{}, refusef("%s: %v", source, err)
	}
	return out, nil
}

// wrapperPreamble reads a generated Pi wrapper (confined to root) and returns
// its body without the frontmatter, the generated marker and the pointer to
// the canonical source.
func wrapperPreamble(root, rel, source string) ([]byte, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	defer func() { _ = r.Close() }()
	info, err := r.Lstat(rel)
	if err != nil {
		return nil, refusef("%s: %v", rel, trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > maxPromptBytes {
		return nil, refusef("%s: must be a regular file under %d bytes", rel, maxPromptBytes)
	}
	data, err := r.ReadFile(rel)
	if err != nil {
		return nil, refusef("%s: %v", rel, trimPathErr(err))
	}
	body := stripFrontmatter(data)
	pointer := "Read `" + source + "` now and follow it exactly."
	var keep [][]byte
	for _, line := range bytes.Split(body, []byte("\n")) {
		if s := string(bytes.TrimSpace(line)); s == adapters.LotanGeneratedMarker || s == adapters.LegacyGeneratedMarker || s == pointer {
			continue
		}
		keep = append(keep, line)
	}
	return bytes.TrimSpace(bytes.Join(keep, []byte("\n"))), nil
}

// stripFrontmatter drops a leading "---" YAML block.
func stripFrontmatter(data []byte) []byte {
	first, rest, ok := bytes.Cut(data, []byte("\n"))
	if !ok || string(bytes.TrimSpace(first)) != "---" {
		return data
	}
	for pos := 0; pos < len(rest); {
		line, _, found := bytes.Cut(rest[pos:], []byte("\n"))
		if string(bytes.TrimSpace(line)) == "---" {
			return rest[min(pos+len(line)+1, len(rest)):]
		}
		if !found {
			break
		}
		pos += len(line) + 1
	}
	return data
}

// parseTools splits a comma-separated excludeTools value.
func parseTools(s string) ([]string, error) {
	out := []string{}
	if strings.TrimSpace(s) == "" {
		return out, nil
	}
	for _, t := range strings.Split(s, ",") {
		t = strings.TrimSpace(t)
		if !toolRE.MatchString(t) {
			return nil, fmt.Errorf("excludeTools entry %q must match %s", t, toolRE)
		}
		out = append(out, t)
	}
	return out, nil
}

func planDir(opts PrepareOptions, name string) (string, error) {
	out := opts.Out
	if out == "" {
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}
		parent := filepath.Join(".shachar", "eval-runs")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", fmt.Errorf("persona eval prepare: %w", err)
		}
		out = filepath.Join(parent, fmt.Sprintf("persona-%s-%s-%s", name, now().UTC().Format("20060102T150405Z"), evalcore.RandHex(3)))
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", fmt.Errorf("persona eval prepare: %w", err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", refusef("%s already exists; a plan directory is created fresh", out)
	}
	return abs, nil
}

// assignTrials freezes the case and rubric digests and gives every case ×
// repeat a counterbalanced matched pair of opaque trials.
func assignTrials(evals *personastd.Evals, arms [2]string, repeats int) (*Plan, *Mapping, error) {
	plan := &Plan{Schema: PlanSchema, Repeats: repeats, Cases: evals.Evals,
		CaseDigests: map[string]string{}, RubricDigests: map[string]string{}}
	mapping := &Mapping{Schema: MappingSchema, Arms: map[string]Arm{}}
	ids := make([]string, len(evals.Evals))
	for i, c := range evals.Evals {
		ids[i] = c.ID
		plan.CaseDigests[c.ID] = caseDigest(c)
		if c.Expect.Rubric != nil {
			plan.RubricDigests[c.ID] = evalcore.RubricDigest(*c.Expect.Rubric)
		}
	}
	trials, byTrial, err := evalcore.AssignTrials(ids, arms, repeats)
	if err != nil {
		return nil, nil, fmt.Errorf("persona eval prepare: %w", err)
	}
	plan.Trials, mapping.Trials = trials, byTrial
	return plan, mapping, nil
}

func writePlan(out string, plan *Plan, mapping *Mapping, prompts map[string][]byte, roster []byte, inputs map[string]inputFile) error {
	for _, d := range []string{"", "private", "private/arms", "inputs"} {
		if err := evalcore.MkdirPrivate(filepath.Join(out, d)); err != nil {
			return err
		}
	}
	for arm, prompt := range prompts {
		dir := filepath.Join(out, "private", "arms", arm)
		if err := evalcore.MkdirPrivate(dir); err != nil {
			return err
		}
		if err := evalcore.WritePrivate(filepath.Join(dir, systemPromptRel), prompt, 0o600); err != nil {
			return err
		}
	}
	if roster != nil {
		if err := evalcore.WritePrivate(filepath.Join(out, "private", "roster.json"), roster, 0o600); err != nil {
			return err
		}
	}
	for rel, f := range inputs {
		dest := filepath.Join(out, "inputs", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if f.exec {
			mode = 0o700
		}
		if err := evalcore.WritePrivate(dest, f.data, mode); err != nil {
			return err
		}
	}
	if err := evalcore.WritePrivateJSON(filepath.Join(out, "private", "mapping.json"), mapping); err != nil {
		return err
	}
	return evalcore.WritePrivateJSON(filepath.Join(out, "plan.json"), plan)
}

// inputFile is one snapshotted fixture or grader script.
type inputFile struct {
	data []byte
	exec bool
}

// loadCases reads and validates the evals file and snapshots every fixture
// and grader script it names, resolved inside the directory that holds it.
func loadCases(path string, cand persona) (*personastd.Evals, map[string]inputFile, error) {
	if path == "" {
		if cand.companion == "" {
			return nil, nil, refusef("%s has no %s/%s; pass --cases", cand.source, personastd.EvalsDir, personastd.EvalsFile)
		}
		path = filepath.Join(cand.companion, personastd.EvalsDir, personastd.EvalsFile)
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, refusef("cases: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, refusef("cases: %v; pass --cases", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > personastd.MaxEvalsBytes {
		return nil, nil, refusef("cases %s: must be a regular file under %d bytes", path, personastd.MaxEvalsBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, refusef("cases: %v", trimPathErr(err))
	}
	evals, probs := personastd.ParseEvals(data)
	if len(probs) > 0 {
		return nil, nil, refusef("cases %s: %s", path, strings.Join(probs, "; "))
	}
	r, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, nil, refusef("cases: %v", trimPathErr(err))
	}
	defer func() { _ = r.Close() }()
	inputs := map[string]inputFile{}
	var total int64
	for _, c := range evals.Evals {
		rels := append([]string(nil), c.Fixtures...)
		if c.Expect.Outcome != nil {
			for _, g := range c.Expect.Outcome.CodeGraders {
				rels = append(rels, g.GraderPaths()...)
			}
		}
		for _, rel := range rels {
			if err := snapshotInput(r, rel, inputs, &total); err != nil {
				return nil, nil, refusef("cases %s: case %s: %v", path, c.ID, err)
			}
		}
	}
	return evals, inputs, nil
}

// snapshotInput copies a fixture or grader script (file or directory) from
// the evals directory, refusing symlinks and anything outside it.
func snapshotInput(r *os.Root, rel string, inputs map[string]inputFile, total *int64) error {
	info, err := r.Lstat(rel)
	if err != nil {
		return fmt.Errorf("%q: %v", rel, trimPathErr(err))
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%q is a symlink", rel)
	case info.IsDir():
		entries, err := fs.ReadDir(r.FS(), rel)
		if err != nil {
			return fmt.Errorf("%q: %v", rel, trimPathErr(err))
		}
		for _, e := range entries {
			if err := snapshotInput(r, rel+"/"+e.Name(), inputs, total); err != nil {
				return err
			}
		}
		return nil
	case !info.Mode().IsRegular():
		return fmt.Errorf("%q is a special file", rel)
	}
	if _, seen := inputs[rel]; seen {
		return nil
	}
	if *total += info.Size(); *total > maxInputBytes {
		return fmt.Errorf("fixtures and graders exceed %d bytes", maxInputBytes)
	}
	data, err := r.ReadFile(rel)
	if err != nil {
		return fmt.Errorf("%q: %v", rel, trimPathErr(err))
	}
	inputs[rel] = inputFile{data: data, exec: info.Mode()&0o111 != 0}
	return nil
}

// loadRoster snapshots the sibling personas of the Shachar repository at dir
// (every core and overlay persona the arms do not carry). A delegation case
// needs a roster, and its expected delegate must be on it.
func loadRoster(dir string, arms map[string]plannedArm, evals *personastd.Evals) (*Roster, error) {
	var roster *Roster
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil || !personalint.IsShacharRoot(abs) {
			return nil, refusef("--roster %s is not a Shachar repository root", dir)
		}
		rep, err := personalint.Lint(abs)
		if err != nil {
			return nil, refusef("--roster %s: %v", dir, err)
		}
		carried := map[string]bool{}
		for _, a := range arms {
			carried[a.arm.Name] = true
		}
		roster = &Roster{Schema: RosterSchema, Personas: []RosterPersona{}}
		for _, p := range rep.Personas {
			if !carried[p.Name] {
				roster.Personas = append(roster.Personas, RosterPersona{Name: p.Name, Description: strings.TrimSpace(p.Description)})
			}
		}
		sort.Slice(roster.Personas, func(i, j int) bool { return roster.Personas[i].Name < roster.Personas[j].Name })
		if len(roster.Personas) == 0 || len(roster.Personas) > maxRoster {
			return nil, refusef("--roster %s must offer 1 to %d sibling personas", dir, maxRoster)
		}
	}
	for _, c := range evals.Evals {
		if c.Mode != personastd.ModeDelegation {
			continue
		}
		if roster == nil {
			return nil, refusef("case %s is a delegation probe; pass --roster", c.ID)
		}
		if p := c.Expect.Process; p != nil && p.ExpectedDelegate != "" && !roster.has(p.ExpectedDelegate) {
			return nil, refusef("case %s expects delegate %q, which is not on the roster", c.ID, p.ExpectedDelegate)
		}
	}
	return roster, nil
}

func (r *Roster) has(name string) bool {
	for _, p := range r.Personas {
		if p.Name == name {
			return true
		}
	}
	return false
}

// delegationPrompt offers the roster ahead of a delegation case's task; both
// arms see the same text.
func delegationPrompt(r *Roster, task string) string {
	var b strings.Builder
	b.WriteString("Sibling personas you may delegate to:\n")
	for _, p := range r.Personas {
		fmt.Fprintf(&b, "- %s: %s\n", p.Name, p.Description)
	}
	b.WriteString("\nTask:\n")
	b.WriteString(task)
	return b.String()
}

// loadPlan reads plan.json and checks that its frozen digests still match its
// cases: a plan edited after prepare is refused.
func loadPlan(dir string) (*Plan, error) {
	var p Plan
	if err := evalcore.ReadJSON(filepath.Join(dir, "plan.json"), maxPlanBytes, &p); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	if !schemaMatches(p.Schema, PlanSchema) || len(p.Trials) == 0 {
		return nil, refusef("%s: not a %s plan", dir, PlanSchema)
	}
	if p.Repeats < 1 || p.Repeats > MaxRepeats {
		return nil, refusef("%s: repeats %d is not between 1 and %d", dir, p.Repeats, MaxRepeats)
	}
	seen := map[string]bool{}
	for _, c := range p.Cases {
		seen[c.ID] = true
		if p.CaseDigests[c.ID] != caseDigest(c) {
			return nil, refusef("%s: case %s does not match its frozen digest", dir, c.ID)
		}
		want := ""
		if c.Expect.Rubric != nil {
			want = evalcore.RubricDigest(*c.Expect.Rubric)
		}
		if p.RubricDigests[c.ID] != want {
			return nil, refusef("%s: case %s rubric does not match its frozen digest", dir, c.ID)
		}
	}
	if len(p.CaseDigests) != len(p.Cases) {
		return nil, refusef("%s: frozen case digests do not match the cases", dir)
	}
	ids := map[string]bool{}
	for _, t := range p.Trials {
		if !evalcore.TrialIDRE.MatchString(t.ID) || ids[t.ID] || !seen[t.Case] {
			return nil, refusef("%s: malformed trial %q", dir, t.ID)
		}
		ids[t.ID] = true
	}
	return &p, nil
}

// loadMapping reads private/mapping.json and checks it covers exactly the
// plan's trials with well-formed arms of its kind.
func loadMapping(dir string, p *Plan) (*Mapping, error) {
	var m Mapping
	if err := evalcore.ReadJSON(filepath.Join(dir, "private", "mapping.json"), maxMappingBytes, &m); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	want := map[string][2]string{KindAblation: {ArmWithPersona, ArmWithoutPersona}, KindAB: {ArmNew, ArmOld}}[m.Kind]
	if !schemaMatches(m.Schema, MappingSchema) || want[0] == "" || len(m.Arms) != 2 || len(m.Trials) != len(p.Trials) {
		return nil, refusef("%s: plan and private mapping do not match", dir)
	}
	for _, name := range want {
		a, ok := m.Arms[name]
		if !ok || a.Persona != (name != ArmWithoutPersona) || (a.Persona && !personastd.IsPersonaName(a.Name)) ||
			checkRunFlags(a.Model, a.Thinking) != nil {
			return nil, refusef("%s: private mapping arm %q is malformed", dir, name)
		}
		for _, t := range a.ExcludeTools {
			if !toolRE.MatchString(t) {
				return nil, refusef("%s: private mapping arm %q is malformed", dir, name)
			}
		}
	}
	for _, t := range p.Trials {
		if _, ok := m.Arms[m.Trials[t.ID]]; !ok {
			return nil, refusef("%s: plan and private mapping do not match", dir)
		}
	}
	return &m, nil
}

// loadPrivate verifies every persona arm's system prompt and the roster
// against their frozen digests and returns the roster (nil when none).
func loadPrivate(dir string, m *Mapping) (*Roster, error) {
	for name, a := range m.Arms {
		if !a.Persona {
			continue
		}
		data, err := readPrivate(filepath.Join(dir, "private", "arms", name, systemPromptRel), maxPromptBytes)
		if err != nil {
			return nil, err
		}
		if evalcore.DigestBytes(data) != a.SHA256 {
			return nil, refusef("%s: arm %s system prompt does not match its frozen digest", dir, name)
		}
	}
	if m.Roster == nil {
		return nil, nil
	}
	path := filepath.Join(dir, "private", "roster.json")
	data, err := readPrivate(path, maxRosterBytes)
	if err != nil {
		return nil, err
	}
	if evalcore.DigestBytes(data) != m.Roster.SHA256 {
		return nil, refusef("%s: roster does not match its frozen digest", dir)
	}
	var r Roster
	if err := evalcore.ReadJSON(path, maxRosterBytes, &r); err != nil || !schemaMatches(r.Schema, RosterSchema) || len(r.Personas) != m.Roster.Personas {
		return nil, refusef("%s: roster is malformed", dir)
	}
	return &r, nil
}

func readPrivate(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, refusef("%s: must be a regular file under %d bytes", path, limit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	return data, nil
}

func jsonBytes(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ") // plain data: cannot fail
	return append(b, '\n')
}

func trimPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	return err
}
