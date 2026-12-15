package contexteval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/evalcore"
)

// Snapshot bounds.
const (
	MaxRepeats      = 10
	maxContextFile  = 1 << 20
	maxContextBytes = 4 << 20
	maxInputBytes   = 8 << 20
	maxMappingBytes = 1 << 20
	maxPlanBytes    = 4 << 20
	filesRel        = "files"
	systemPromptRel = "system-prompt.md"
)

// ThinkingLevels are the thinking levels Pi accepts.
var ThinkingLevels = []string{"off", "minimal", "low", "medium", "high", "xhigh"}

var modelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)

// PrepareOptions configures Prepare. Relative paths resolve against the
// process working directory.
type PrepareOptions struct {
	// Repo is the candidate repository root: it holds
	// .agents/context-evals/evals.json and the context files that file
	// names as targets. Empty is the working directory.
	Repo string
	// Baseline, when set, makes an A/B (new = Repo, old = Baseline): a
	// repository root, for example a checkout of the previous revision,
	// whose copies of the targets are the old arm's context. A target the
	// baseline lacks is simply absent from the old arm. Empty makes an
	// ablation against no context files at all.
	Baseline string
	// Model and Thinking pin both arms; empty leaves the choice to Run.
	Model, Thinking string
	// Out is the plan directory to create; empty creates
	// .shachar/eval-runs/context-<ts>-<rand> under the working directory.
	Out     string
	Repeats int
	// Now is the clock for the default plan name; nil is time.Now.
	Now func() time.Time
}

// PrepareResult describes a created plan.
type PrepareResult struct {
	Dir     string `json:"plan"`
	Kind    string `json:"kind"`
	Targets int    `json:"targets"`
	Cases   int    `json:"cases"`
	Trials  int    `json:"trials"`
}

// plannedArm is an arm with the content of the files it carries.
type plannedArm struct {
	arm  Arm
	data map[string][]byte
	// prompt is the system-prompt content of the arm's session-start files.
	prompt []byte
}

// Prepare validates the repository's context evals, snapshots each arm's
// context files and the case inputs and writes a new blinded plan directory.
// Any unsafe or invalid input is refused (ErrRefused) before the directory is
// created.
func Prepare(opts PrepareOptions) (PrepareResult, error) {
	if opts.Repeats == 0 {
		opts.Repeats = 1
	}
	if opts.Repeats < 1 || opts.Repeats > MaxRepeats {
		return PrepareResult{}, refusef("--repeats must be between 1 and %d", MaxRepeats)
	}
	if err := checkRunFlags(opts.Model, opts.Thinking); err != nil {
		return PrepareResult{}, err
	}
	repo, err := absDir(cmp(opts.Repo, "."), "repository")
	if err != nil {
		return PrepareResult{}, err
	}
	evals, inputs, err := loadCases(repo)
	if err != nil {
		return PrepareResult{}, err
	}
	cand, err := snapshotArm(repo, evals.Targets, true)
	if err != nil {
		return PrepareResult{}, err
	}
	cand.arm.Model, cand.arm.Thinking = opts.Model, opts.Thinking
	kind, arms, order := KindAblation, map[string]plannedArm{}, [2]string{ArmWithContext, ArmWithoutContext}
	if opts.Baseline == "" {
		arms[ArmWithContext] = cand
		none := []ContextFile{}
		arms[ArmWithoutContext] = plannedArm{arm: Arm{Files: none, SHA256: armDigest(none), Model: opts.Model, Thinking: opts.Thinking}}
	} else {
		base, err := absDir(opts.Baseline, "baseline repository")
		if err != nil {
			return PrepareResult{}, err
		}
		old, err := snapshotArm(base, evals.Targets, false)
		if err != nil {
			return PrepareResult{}, err
		}
		old.arm.Model, old.arm.Thinking = opts.Model, opts.Thinking
		if !old.arm.Context {
			return PrepareResult{}, refusef("the baseline carries no context target; run an ablation (no --baseline) to measure the candidate against no context")
		}
		if old.arm.SHA256 == cand.arm.SHA256 {
			return PrepareResult{}, refusef("the A/B arms are identical: the baseline's targets must differ from the candidate's")
		}
		kind, order = KindAB, [2]string{ArmNew, ArmOld}
		arms[ArmNew], arms[ArmOld] = cand, old
	}
	if err := checkFixtureOverlap(evals); err != nil {
		return PrepareResult{}, err
	}
	out, err := planDir(opts)
	if err != nil {
		return PrepareResult{}, err
	}
	plan, mapping, err := assignTrials(evals, order, opts.Repeats)
	if err != nil {
		return PrepareResult{}, err
	}
	mapping.Kind = kind
	for name, a := range arms {
		mapping.Arms[name] = a.arm
	}
	if err := writePlan(out, plan, mapping, arms, inputs); err != nil {
		_ = os.RemoveAll(out)
		return PrepareResult{}, fmt.Errorf("context eval prepare: %w", err)
	}
	return PrepareResult{Dir: out, Kind: kind, Targets: len(evals.Targets), Cases: len(plan.Cases), Trials: len(plan.Trials)}, nil
}

func cmp(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// checkRunFlags validates a model and a thinking level (either may be empty).
func checkRunFlags(model, thinking string) error {
	if model != "" && !modelRE.MatchString(model) {
		return refusef("model %q is not a model identifier", model)
	}
	if thinking != "" && !slices.Contains(ThinkingLevels, thinking) {
		return refusef("thinking %q must be one of %s", thinking, strings.Join(ThinkingLevels, ", "))
	}
	return nil
}

func absDir(p, what string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", refusef("%s %s: %v", what, p, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", refusef("%s: %v", what, trimPathErr(err))
	}
	if !info.IsDir() {
		return "", refusef("%s %s is not a directory", what, p)
	}
	return abs, nil
}

// snapshotArm reads the targets of the repository rooted at dir. A target must
// be a regular file below the root, never a symlink; a missing target is
// refused when required and left out otherwise.
func snapshotArm(dir string, targets []string, required bool) (plannedArm, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return plannedArm{}, refusef("%v", trimPathErr(err))
	}
	defer func() { _ = r.Close() }()
	a := plannedArm{data: map[string][]byte{}, arm: Arm{Context: false, Source: dir, Files: []ContextFile{}}}
	var total int64
	for _, rel := range targets {
		info, err := r.Lstat(rel)
		switch {
		case errors.Is(err, fs.ErrNotExist) && !required:
			continue
		case err != nil:
			return plannedArm{}, refusef("target %s in %s: %v", rel, dir, trimPathErr(err))
		case info.Mode()&fs.ModeSymlink != 0:
			return plannedArm{}, refusef("target %s in %s is a symlink", rel, dir)
		case !info.Mode().IsRegular() || info.Size() > maxContextFile:
			return plannedArm{}, refusef("target %s in %s must be a regular file under %d bytes", rel, dir, maxContextFile)
		}
		if total += info.Size(); total > maxContextBytes {
			return plannedArm{}, refusef("the targets in %s exceed %d bytes", dir, maxContextBytes)
		}
		data, err := r.ReadFile(rel)
		if err != nil {
			return plannedArm{}, refusef("target %s in %s: %v", rel, dir, trimPathErr(err))
		}
		a.data[rel] = data
		a.arm.Files = append(a.arm.Files, ContextFile{Path: rel, SHA256: evalcore.DigestBytes(data), Bytes: len(data)})
	}
	slices.SortFunc(a.arm.Files, func(x, y ContextFile) int { return strings.Compare(x.Path, y.Path) })
	a.arm.Context = len(a.arm.Files) > 0
	a.arm.SHA256 = armDigest(a.arm.Files)
	a.prompt = systemPrompt(a.arm.Files, a.data)
	if a.prompt != nil {
		a.arm.PromptSHA256 = evalcore.DigestBytes(a.prompt)
	}
	return a, nil
}

// sessionStart reports whether a context file is loaded at the start of every
// session: an AGENTS.md or harness entrypoint at the repository root (a
// nested one loads only when the agent works below it).
func sessionStart(rel string) bool {
	kind, ok := contextlint.KindOf(rel)
	return ok && !strings.Contains(rel, "/") && contextlint.IsAlwaysLoaded(kind)
}

// systemPrompt is the content a trial appends to the agent's system prompt:
// every session-start file of the arm, in path order, each under a heading
// naming it. Pi runs with --no-context-files, so an on-disk entrypoint would
// never be loaded. Nil when the arm has no such file.
func systemPrompt(files []ContextFile, data map[string][]byte) []byte {
	var b []byte
	for _, f := range files {
		if sessionStart(f.Path) {
			b = append(b, "## "+f.Path+"\n\n"...)
			b = append(b, data[f.Path]...)
			b = append(b, '\n')
		}
	}
	return b
}

// checkFixtureOverlap refuses a fixture that would overwrite, or sit inside,
// a context target: both arms receive the fixtures, so it would put the
// context back into an arm that must not have it.
func checkFixtureOverlap(evals *contextstd.Evals) error {
	for _, c := range evals.Evals {
		for _, f := range c.Fixtures {
			f = path.Clean(f)
			for _, t := range evals.Targets {
				t = path.Clean(t)
				if f == t || strings.HasPrefix(f, t+"/") || strings.HasPrefix(t, f+"/") {
					return refusef("case %s: fixture %q overlaps the context target %q", c.ID, f, t)
				}
			}
		}
	}
	return nil
}

func planDir(opts PrepareOptions) (string, error) {
	out := opts.Out
	if out == "" {
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}
		parent := filepath.Join(".shachar", "eval-runs")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", fmt.Errorf("context eval prepare: %w", err)
		}
		out = filepath.Join(parent, fmt.Sprintf("context-%s-%s", now().UTC().Format("20060102T150405Z"), evalcore.RandHex(3)))
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", fmt.Errorf("context eval prepare: %w", err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", refusef("%s already exists; a plan directory is created fresh", out)
	}
	return abs, nil
}

// assignTrials freezes the case and rubric digests and gives every case ×
// repeat a counterbalanced matched pair of opaque trials.
func assignTrials(evals *contextstd.Evals, arms [2]string, repeats int) (*Plan, *Mapping, error) {
	plan := &Plan{Schema: PlanSchema, Repeats: repeats, Targets: evals.Targets, Cases: evals.Evals,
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
		return nil, nil, fmt.Errorf("context eval prepare: %w", err)
	}
	plan.Trials, mapping.Trials = trials, byTrial
	return plan, mapping, nil
}

func writePlan(out string, plan *Plan, mapping *Mapping, arms map[string]plannedArm, inputs map[string]inputFile) error {
	for _, d := range []string{"", "private", "private/arms", "inputs"} {
		if err := evalcore.MkdirPrivate(filepath.Join(out, d)); err != nil {
			return err
		}
	}
	for name, a := range arms {
		dir := filepath.Join(out, "private", "arms", name)
		if err := evalcore.MkdirPrivate(dir); err != nil {
			return err
		}
		for rel, data := range a.data {
			dest := filepath.Join(dir, filesRel, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			if err := evalcore.WritePrivate(dest, data, 0o600); err != nil {
				return err
			}
		}
		if a.prompt != nil {
			if err := evalcore.WritePrivate(armPrompt(out, name), a.prompt, 0o600); err != nil {
				return err
			}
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

// loadCases validates the repository's context evals (the file, every target,
// fixture and grader path) and snapshots every fixture and grader script,
// resolved inside the evals directory.
func loadCases(repo string) (*contextstd.Evals, map[string]inputFile, error) {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil, nil, refusef("%v", trimPathErr(err))
	}
	defer func() { _ = root.Close() }()
	evals, probs, err := contextstd.ValidateRepoEvals(root)
	switch {
	case err != nil:
		return nil, nil, refusef("%s: %v", repo, err)
	case len(probs) > 0:
		return nil, nil, refusef("%s: %s", contextstd.EvalsDir+"/"+contextstd.EvalsFile, strings.Join(probs, "; "))
	}
	dir, err := root.OpenRoot(contextstd.EvalsDir)
	if err != nil {
		return nil, nil, refusef("%v", trimPathErr(err))
	}
	defer func() { _ = dir.Close() }()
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
			if err := snapshotInput(dir, rel, inputs, &total); err != nil {
				return nil, nil, refusef("case %s: %v", c.ID, err)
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
	if len(p.Targets) == 0 {
		return nil, refusef("%s: the plan names no context target", dir)
	}
	for i, t := range p.Targets {
		if !cleanRel(t) || slices.Contains(p.Targets[:i], t) {
			return nil, refusef("%s: malformed target %q", dir, t)
		}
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

// cleanRel reports a canonical repo-relative slash path.
func cleanRel(p string) bool {
	return p != "" && p == path.Clean(p) && !path.IsAbs(p) && p != "." && p != ".." &&
		!strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\\x00")
}

// loadMapping reads private/mapping.json and checks it covers exactly the
// plan's trials with well-formed arms of its kind, each carrying only plan
// targets and pinned to one model and thinking level.
func loadMapping(dir string, p *Plan) (*Mapping, error) {
	var m Mapping
	if err := evalcore.ReadJSON(filepath.Join(dir, "private", "mapping.json"), maxMappingBytes, &m); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	want := map[string][2]string{KindAblation: {ArmWithContext, ArmWithoutContext}, KindAB: {ArmNew, ArmOld}}[m.Kind]
	if !schemaMatches(m.Schema, MappingSchema) || want[0] == "" || len(m.Arms) != 2 || len(m.Trials) != len(p.Trials) {
		return nil, refusef("%s: plan and private mapping do not match", dir)
	}
	first := m.Arms[want[0]]
	for _, name := range want {
		a, ok := m.Arms[name]
		bad := !ok || a.Context != (len(a.Files) > 0) || (a.PromptSHA256 != "") != slices.ContainsFunc(a.Files, func(f ContextFile) bool { return sessionStart(f.Path) }) || a.SHA256 != armDigest(a.Files) ||
			checkRunFlags(a.Model, a.Thinking) != nil || a.Model != first.Model || a.Thinking != first.Thinking ||
			(m.Kind == KindAblation && a.Context != (name == ArmWithContext))
		for i, f := range a.Files {
			bad = bad || !slices.Contains(p.Targets, f.Path) || f.Bytes < 0 || f.Bytes > maxContextFile ||
				(i > 0 && a.Files[i-1].Path >= f.Path)
		}
		if bad {
			return nil, refusef("%s: private mapping arm %q is malformed", dir, name)
		}
	}
	for _, t := range p.Trials {
		if _, ok := m.Arms[m.Trials[t.ID]]; !ok {
			return nil, refusef("%s: plan and private mapping do not match", dir)
		}
	}
	return &m, nil
}

// armFile is the path of an arm's stored copy of a context file.
func armFile(dir, arm, rel string) string {
	return filepath.Join(dir, "private", "arms", arm, filesRel, filepath.FromSlash(rel))
}

// armPrompt is the path of an arm's system-prompt file.
func armPrompt(dir, arm string) string {
	return filepath.Join(dir, "private", "arms", arm, systemPromptRel)
}

// loadPrivate verifies every arm's stored context files and system prompt
// against their frozen digests.
func loadPrivate(dir string, m *Mapping) error {
	for name, a := range m.Arms {
		if a.PromptSHA256 != "" {
			if err := checkStored(armPrompt(dir, name), a.PromptSHA256, -1); err != nil {
				return refusef("%s: arm %s system prompt: %v", dir, name, err)
			}
		}
		for _, f := range a.Files {
			if err := checkStored(armFile(dir, name, f.Path), f.SHA256, f.Bytes); err != nil {
				return refusef("%s: arm %s context file %s: %v", dir, name, f.Path, err)
			}
		}
	}
	return nil
}

// checkStored verifies that p is a regular file under maxContextBytes whose
// digest is sum and, when size >= 0, whose length is size.
func checkStored(p, sum string, size int) error {
	info, err := os.Lstat(p)
	if err != nil {
		return trimPathErr(err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxContextBytes {
		return fmt.Errorf("%s must be a regular file under %d bytes", p, maxContextBytes)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return trimPathErr(err)
	}
	if evalcore.DigestBytes(data) != sum || (size >= 0 && len(data) != size) {
		return errors.New("does not match its frozen digest")
	}
	return nil
}

func trimPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	return err
}
