package skilleval

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/skillmeta"
	"github.com/tehomio/lotan/internal/skillstd"
)

// Snapshot bounds.
const (
	MaxRepeats      = 10
	maxArmFiles     = 200
	maxArmBytes     = 2 << 20
	maxCatalog      = 64
	maxInputBytes   = 8 << 20
	maxMappingBytes = 1 << 20
	maxPlanBytes    = 4 << 20
	skillFile       = "SKILL.md"
)

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)
	trialIDRE = evalcore.TrialIDRE
)

// PrepareOptions configures Prepare. Relative paths resolve against the
// process working directory.
type PrepareOptions struct {
	// Skill is the candidate: a standalone package directory, a single
	// SKILL.md-style .md file, an owned .lotan/{skills,workflows}/<name>.md
	// source or an owned .agents/skills/<name>[/SKILL.md] wrapper.
	Skill string
	// Baseline, when set, makes an A/B plan (new = Skill, old = Baseline);
	// otherwise the plan is an ablation against no skill.
	Baseline string
	// Cases is an evals.json file; empty uses the candidate's
	// evals/evals.json. Fixtures and grader scripts resolve against the
	// package that holds the file.
	Cases string
	// Catalog is a directory of sibling skills every arm also carries.
	Catalog string
	// Out is the plan directory to create; empty creates
	// .lotan/eval-runs/<skill>-<ts>-<rand> under the working directory.
	Out     string
	Repeats int
	// Now is the clock for the default plan name; nil is time.Now.
	Now func() time.Time
}

// PrepareResult describes a created plan.
type PrepareResult struct {
	Dir    string `json:"plan"`
	Kind   string `json:"kind"`
	Skill  string `json:"skill"`
	Cases  int    `json:"cases"`
	Trials int    `json:"trials"`
}

// packageFile is one snapshotted file.
type packageFile struct {
	data []byte
	exec bool
}

// skillPackage is a snapshotted arm or catalog skill.
type skillPackage struct {
	name   string
	source string
	files  map[string]packageFile
	// root is the directory fixtures resolve against by default ("" for a
	// single-file skill).
	root string
}

func (p skillPackage) digest() string {
	rels := make([]string, 0, len(p.files))
	for rel := range p.files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	var b bytes.Buffer
	for _, rel := range rels {
		b.WriteString(rel)
		b.WriteByte(0)
		b.WriteString(evalcore.DigestBytes(p.files[rel].data))
		b.WriteByte('\n')
	}
	return evalcore.DigestBytes(b.Bytes())
}

// Prepare snapshots the arms, catalog and cases into a new blinded plan
// directory. Any unsafe or invalid input is refused (ErrRefused) before the
// directory is created.
func Prepare(opts PrepareOptions) (PrepareResult, error) {
	if opts.Repeats == 0 {
		opts.Repeats = 1
	}
	if opts.Repeats < 1 || opts.Repeats > MaxRepeats {
		return PrepareResult{}, refusef("--repeats must be between 1 and %d", MaxRepeats)
	}
	if opts.Skill == "" {
		return PrepareResult{}, refusef("--skill is required")
	}
	cand, err := collectSkill(opts.Skill)
	if err != nil {
		return PrepareResult{}, err
	}
	var base *skillPackage
	if opts.Baseline != "" {
		b, err := collectSkill(opts.Baseline)
		if err != nil {
			return PrepareResult{}, err
		}
		base = &b
	}
	var catalog []skillPackage
	if opts.Catalog != "" {
		exclude := map[string]bool{cand.name: true}
		if base != nil {
			exclude[base.name] = true
		}
		if catalog, err = collectCatalog(opts.Catalog, exclude); err != nil {
			return PrepareResult{}, err
		}
	}
	st, err := stagePlan(cand, base, opts.Cases, catalog, opts.Repeats)
	if err != nil {
		return PrepareResult{}, err
	}
	out, err := planDir(opts, cand.name)
	if err != nil {
		return PrepareResult{}, err
	}
	if err := st.write(out); err != nil {
		_ = os.RemoveAll(out)
		return PrepareResult{}, fmt.Errorf("skill eval prepare: %w", err)
	}
	return st.result(out), nil
}

// staged is a plan validated and assigned in memory, not yet written.
type staged struct {
	plan    *Plan
	mapping *Mapping
	arms    map[string]*skillPackage
	catalog []skillPackage
	inputs  map[string]packageFile
}

// stagePlan loads the cases and assigns the trials of a plan for cand: an
// ablation against no skill, or an A/B against base when it is set.
func stagePlan(cand skillPackage, base *skillPackage, cases string, catalog []skillPackage, repeats int) (staged, error) {
	kind, arms := KindAblation, map[string]*skillPackage{ArmWithSkill: &cand, ArmWithoutSkill: nil}
	order := [2]string{ArmWithSkill, ArmWithoutSkill}
	if base != nil {
		kind, arms = KindAB, map[string]*skillPackage{ArmNew: &cand, ArmOld: base}
		order = [2]string{ArmNew, ArmOld}
	}
	evals, inputs, err := loadCases(cases, cand)
	if err != nil {
		return staged{}, err
	}
	plan, mapping, err := assignTrials(evals, order, repeats)
	if err != nil {
		return staged{}, err
	}
	plan.Skill = cand.name
	mapping.Kind = kind
	for arm, p := range arms {
		if p == nil {
			mapping.Arms[arm] = Arm{}
			continue
		}
		mapping.Arms[arm] = Arm{Skill: true, Name: p.name, Source: p.source, SHA256: p.digest()}
	}
	for _, c := range catalog {
		mapping.Catalog = append(mapping.Catalog, CatalogSkill{Name: c.name, Source: c.source, SHA256: c.digest()})
	}
	return staged{plan: plan, mapping: mapping, arms: arms, catalog: catalog, inputs: inputs}, nil
}

func (s staged) write(out string) error {
	return writePlan(out, s.plan, s.mapping, s.arms, s.catalog, s.inputs)
}

func (s staged) result(out string) PrepareResult {
	return PrepareResult{Dir: out, Kind: s.mapping.Kind, Skill: s.plan.Skill, Cases: len(s.plan.Cases), Trials: len(s.plan.Trials)}
}

func planDir(opts PrepareOptions, skill string) (string, error) {
	out := opts.Out
	if out == "" {
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}
		parent := filepath.Join(".lotan", "eval-runs")
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", fmt.Errorf("skill eval prepare: %w", err)
		}
		out = filepath.Join(parent, fmt.Sprintf("%s-%s-%s", skill, now().UTC().Format("20060102T150405Z"), evalcore.RandHex(3)))
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return "", fmt.Errorf("skill eval prepare: %w", err)
	}
	if _, err := os.Lstat(abs); err == nil {
		return "", refusef("%s already exists; a plan directory is created fresh", out)
	}
	return abs, nil
}

// assignTrials gives every case × repeat a matched pair of opaque trials, in a
// shuffled order with the arm that runs first alternating (counterbalancing).
func assignTrials(evals *skillstd.Evals, arms [2]string, repeats int) (*Plan, *Mapping, error) {
	plan := &Plan{Schema: PlanSchema, Repeats: repeats, Cases: evals.Evals,
		CaseDigests: map[string]string{}, RubricDigests: map[string]string{}}
	mapping := &Mapping{Schema: MappingSchema, Arms: map[string]Arm{}, Trials: map[string]string{}}
	for _, c := range evals.Evals {
		plan.CaseDigests[c.ID] = caseDigest(c)
		if c.Expect.Rubric != nil {
			plan.RubricDigests[c.ID] = evalcore.RubricDigest(*c.Expect.Rubric)
		}
	}
	ids := make([]string, len(evals.Evals))
	for i, c := range evals.Evals {
		ids[i] = c.ID
	}
	trials, byTrial, err := evalcore.AssignTrials(ids, arms, repeats)
	if err != nil {
		return nil, nil, fmt.Errorf("skill eval prepare: %w", err)
	}
	plan.Trials, mapping.Trials = trials, byTrial
	return plan, mapping, nil
}

func writePlan(out string, plan *Plan, mapping *Mapping, arms map[string]*skillPackage, catalog []skillPackage, inputs map[string]packageFile) error {
	for _, d := range []string{"", "private", "private/arms", "private/catalog", "inputs"} {
		if err := mkdirPrivate(filepath.Join(out, d)); err != nil {
			return err
		}
	}
	for arm, p := range arms {
		dir := filepath.Join(out, "private", "arms", arm)
		if err := mkdirPrivate(dir); err != nil {
			return err
		}
		if p != nil {
			if err := writeFiles(filepath.Join(dir, p.name), p.files); err != nil {
				return err
			}
		}
	}
	for _, c := range catalog {
		if err := writeFiles(filepath.Join(out, "private", "catalog", c.name), c.files); err != nil {
			return err
		}
	}
	if err := writeFiles(filepath.Join(out, "inputs"), inputs); err != nil {
		return err
	}
	if err := writePrivateJSON(filepath.Join(out, "private", "mapping.json"), mapping); err != nil {
		return err
	}
	return writePrivateJSON(filepath.Join(out, "plan.json"), plan)
}

// writeFiles writes a snapshot below dir, creating 0700 directories.
func writeFiles(dir string, files map[string]packageFile) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for rel, f := range files {
		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if f.exec {
			mode = 0o700
		}
		if err := writePrivate(dest, f.data, mode); err != nil {
			return err
		}
	}
	return nil
}

// collectSkill snapshots one skill. Owned sources and wrappers are
// materialized into a flat package stock Pi can load from anywhere.
func collectSkill(target string) (skillPackage, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return skillPackage{}, refusef("%s: %v", target, err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return skillPackage{}, refusef("%s: %v", target, trimPathErr(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return skillPackage{}, refusef("%s: symlinked skills are not accepted", target)
	}
	if o, ok := ownedTarget(abs, info.IsDir()); ok {
		return materializeOwned(o)
	}
	var p skillPackage
	switch {
	case info.Mode().IsRegular():
		if filepath.Ext(abs) != ".md" || info.Size() > maxArmBytes {
			return skillPackage{}, refusef("%s: a single-file skill must be a .md file under %d bytes", target, maxArmBytes)
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return skillPackage{}, refusef("%s: %v", target, trimPathErr(err))
		}
		p = skillPackage{source: abs, files: map[string]packageFile{skillFile: {data: data}}}
	case info.IsDir():
		p = skillPackage{source: abs, root: abs, files: map[string]packageFile{}}
		var total int64
		if err := snapshotDir(abs, "", p.files, &total); err != nil {
			return skillPackage{}, err
		}
		if _, ok := p.files[skillFile]; !ok {
			return skillPackage{}, refusef("%s: a skill directory must contain %s", target, skillFile)
		}
	default:
		return skillPackage{}, refusef("%s: not a regular file or directory", target)
	}
	h, _, err := skillmeta.Parse(p.files[skillFile].data)
	if err != nil {
		return skillPackage{}, refusef("%s: %s frontmatter: %v", target, skillFile, err)
	}
	if !nameRE.MatchString(h.Name) {
		return skillPackage{}, refusef("%s: skill name %q is not a valid skill name", target, h.Name)
	}
	p.name = h.Name
	return p, nil
}

// snapshotDir adds every regular file below dir to files under prefix,
// skipping evals/ and tests/ (structured eval data and the offline contract
// tests the model must not see), and refuses symlinks, special files and
// oversized trees.
func snapshotDir(dir, prefix string, files map[string]packageFile, total *int64) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return refusef("%s: %v", dir, trimPathErr(err))
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if (rel == "evals" || rel == "tests") && d.IsDir() {
			return fs.SkipDir
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			return refusef("%s: %s is a symlink", dir, rel)
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return refusef("%s: %s is a special file", dir, rel)
		}
		info, err := d.Info()
		if err != nil {
			return refusef("%s: %v", dir, trimPathErr(err))
		}
		*total += info.Size()
		if len(files) >= maxArmFiles || *total > maxArmBytes {
			return refusef("%s: over %d files or %d bytes", dir, maxArmFiles, maxArmBytes)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return refusef("%s: %v", dir, trimPathErr(err))
		}
		files[prefix+rel] = packageFile{data: data, exec: info.Mode()&0o111 != 0}
		return nil
	})
}

// owned is an owned Shachar skill: its neutral source and repository root.
type owned struct {
	root, kind, name string
	core             string // the core asset directory the source lives under; "" is .lotan
}

// coreDir is the core asset directory o's source lives under.
func (o owned) coreDir() string {
	if o.core == "" {
		return fspath.AppDirName
	}
	return o.core
}

func isCoreDirName(name string) bool {
	return name == fspath.AppDirName
}

// ownedTarget recognises .lotan/{skills,workflows}/<name>.md and
// .agents/skills/<name>[/SKILL.md] (when its neutral source exists).
func ownedTarget(abs string, isDir bool) (owned, bool) {
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	if !isDir {
		if name, ok := strings.CutSuffix(base, ".md"); ok && isCoreDirName(filepath.Base(filepath.Dir(dir))) {
			if kind := filepath.Base(dir); kind == "skills" || kind == "workflows" {
				return owned{root: filepath.Dir(filepath.Dir(dir)), core: filepath.Base(filepath.Dir(dir)), kind: kind, name: name}, true
			}
		}
		if base != skillFile {
			return owned{}, false
		}
		abs = dir
	}
	skills := filepath.Dir(abs)
	if filepath.Base(skills) != "skills" || filepath.Base(filepath.Dir(skills)) != ".agents" {
		return owned{}, false
	}
	root, name := filepath.Dir(filepath.Dir(skills)), filepath.Base(abs)
	for _, kind := range []string{"skills", "workflows"} {
		if info, err := os.Lstat(filepath.Join(root, fspath.AppDirName, kind, name+".md")); err == nil && info.Mode().IsRegular() {
			return owned{root: root, core: fspath.AppDirName, kind: kind, name: name}, true
		}
	}
	return owned{}, false
}

// materializeOwned builds a flat package from an owned pair: SKILL.md is the
// neutral source with frontmatter (its own, else the rendered wrapper's) and
// <name>/... links rewritten to ./..., beside the source's companion files.
func materializeOwned(o owned) (skillPackage, error) {
	srcPath := filepath.Join(o.root, o.coreDir(), o.kind, o.name+".md")
	src, err := readBounded(srcPath)
	if err != nil {
		return skillPackage{}, err
	}
	front, body, err := frontmatter(src)
	if errors.Is(err, skillmeta.ErrNoFrontmatter) {
		body = src
		front, err = wrapperFrontmatter(o)
	}
	if err != nil {
		return skillPackage{}, refusef("%s: %v", srcPath, err)
	}
	h, _, err := skillmeta.Parse(front)
	if err != nil {
		return skillPackage{}, refusef("%s: frontmatter: %v", srcPath, err)
	}
	if !nameRE.MatchString(h.Name) {
		return skillPackage{}, refusef("%s: skill name %q is not a valid skill name", srcPath, h.Name)
	}
	link := regexp.MustCompile(`(\]\(\s*<?|\]:\s*<?)(?:\./)?` + regexp.QuoteMeta(o.name) + `/`)
	body = link.ReplaceAll(body, []byte("${1}./"))
	p := skillPackage{name: h.Name, source: srcPath, files: map[string]packageFile{}}
	companion := filepath.Join(o.root, o.coreDir(), o.kind, o.name)
	if info, err := os.Lstat(companion); err == nil {
		if !info.IsDir() {
			return skillPackage{}, refusef("%s: companion is not a directory", companion)
		}
		p.root = companion
		total := int64(len(front) + len(body))
		if err := snapshotDir(companion, "", p.files, &total); err != nil {
			return skillPackage{}, err
		}
	}
	p.files[skillFile] = packageFile{data: append(append([]byte(nil), front...), body...)}
	return p, nil
}

// frontmatter splits a document into its raw frontmatter block (delimiters
// included) and body.
func frontmatter(data []byte) ([]byte, []byte, error) {
	_, body, err := skillmeta.Parse(data)
	if err != nil {
		return nil, nil, err
	}
	return data[:len(data)-len(body)], body, nil
}

func wrapperFrontmatter(o owned) ([]byte, error) {
	for _, rel := range []string{".agents/skills", o.coreDir() + "/pi-resources/skills"} {
		path := filepath.Join(o.root, filepath.FromSlash(rel), o.name, skillFile)
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		data, err := readBounded(path)
		if err != nil {
			return nil, err
		}
		front, _, err := frontmatter(data)
		return front, err
	}
	return nil, errors.New("the source has no frontmatter and no rendered wrapper provides one")
}

func readBounded(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > maxArmBytes {
		return nil, refusef("%s: must be a regular file under %d bytes", path, maxArmBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	return data, nil
}

// collectCatalog snapshots every sibling skill in dir except excluded names:
// subdirectories holding SKILL.md and owned <name>.md sources.
func collectCatalog(dir string, exclude map[string]bool) ([]skillPackage, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, refusef("--catalog %s: %v", dir, trimPathErr(err))
	}
	var out []skillPackage
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case e.Type()&fs.ModeSymlink != 0:
			return nil, refusef("--catalog %s: %s is a symlink", dir, e.Name())
		case e.IsDir():
			if _, err := os.Lstat(filepath.Join(path, skillFile)); err != nil {
				continue // an owned source's companion directory, or not a skill
			}
		case !strings.HasSuffix(e.Name(), ".md"):
			continue
		}
		p, err := collectSkill(path)
		if err != nil {
			return nil, err
		}
		if exclude[p.name] {
			continue
		}
		exclude[p.name] = true
		if out = append(out, p); len(out) > maxCatalog {
			return nil, refusef("--catalog %s: more than %d skills", dir, maxCatalog)
		}
	}
	return out, nil
}

// loadCases reads and validates the evals file and snapshots every fixture
// and grader script it names, resolved inside the package that holds it.
func loadCases(path string, cand skillPackage) (*skillstd.Evals, map[string]packageFile, error) {
	root := cand.root
	if path == "" {
		if root == "" {
			return nil, nil, refusef("%s has no evals/evals.json; pass --cases", cand.source)
		}
		path = filepath.Join(root, filepath.FromSlash(skillstd.EvalsRel))
	} else if abs, err := filepath.Abs(path); err == nil {
		path, root = abs, filepath.Dir(abs)
		if filepath.Base(root) == "evals" {
			root = filepath.Dir(root)
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, refusef("cases: %v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > skillstd.MaxEvalsBytes {
		return nil, nil, refusef("cases %s: must be a regular file under %d bytes", path, skillstd.MaxEvalsBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, refusef("cases: %v", trimPathErr(err))
	}
	evals, probs := skillstd.ParseEvals(data)
	if len(probs) > 0 {
		return nil, nil, refusef("cases %s: %s", path, strings.Join(probs, "; "))
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, nil, refusef("cases: %v", trimPathErr(err))
	}
	defer func() { _ = r.Close() }()
	inputs := map[string]packageFile{}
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
		if bin := shimWithPi(c.Fixtures, inputs); bin != "" {
			return nil, nil, refusef("cases %s: case %s: fixture %s: a shim directory must not contain pi", path, c.ID, bin)
		}
	}
	return evals, inputs, nil
}

// shimWithPi is the first fixture shim directory (bin or */bin) holding a pi
// entry, or "". The runner refuses such a fixture per trial; prepare refuses
// it up front so the case never runs.
func shimWithPi(fixtures []string, inputs map[string]packageFile) string {
	for _, f := range fixtures {
		bin := path.Clean(f)
		if bin != "bin" && !strings.HasSuffix(bin, "/bin") {
			continue
		}
		for rel := range inputs {
			if rel = path.Clean(rel); rel == bin+"/pi" || strings.HasPrefix(rel, bin+"/pi/") {
				return f
			}
		}
	}
	return ""
}

// snapshotInput copies a fixture or grader script (file or directory) from
// the package root, refusing symlinks and anything outside the root.
func snapshotInput(r *os.Root, rel string, inputs map[string]packageFile, total *int64) error {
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
	inputs[rel] = packageFile{data: data, exec: info.Mode()&0o111 != 0}
	return nil
}

// loadPlan reads plan.json and checks that its frozen digests still match
// its cases: a plan edited after prepare is refused.
func loadPlan(dir string) (*Plan, error) {
	var p Plan
	if err := readJSON(filepath.Join(dir, "plan.json"), maxPlanBytes, &p); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	if p.Schema != PlanSchema || len(p.Trials) == 0 {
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
		if !trialIDRE.MatchString(t.ID) || ids[t.ID] || !seen[t.Case] {
			return nil, refusef("%s: malformed trial %q", dir, t.ID)
		}
		ids[t.ID] = true
	}
	return &p, nil
}

// loadMapping reads private/mapping.json and checks it covers exactly the
// plan's trials with the arms of its kind.
func loadMapping(dir string, p *Plan) (*Mapping, error) {
	var m Mapping
	if err := readJSON(filepath.Join(dir, "private", "mapping.json"), maxMappingBytes, &m); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	want := map[string][2]string{KindAblation: {ArmWithSkill, ArmWithoutSkill}, KindAB: {ArmNew, ArmOld}}[m.Kind]
	if m.Schema != MappingSchema || want[0] == "" || len(m.Arms) != 2 || len(m.Trials) != len(p.Trials) {
		return nil, refusef("%s: plan and private mapping do not match", dir)
	}
	for _, arm := range want {
		a, ok := m.Arms[arm]
		if !ok || a.Skill != (arm != ArmWithoutSkill) || (a.Skill && !nameRE.MatchString(a.Name)) {
			return nil, refusef("%s: private mapping arm %q is malformed", dir, arm)
		}
	}
	for _, t := range p.Trials {
		if _, ok := m.Arms[m.Trials[t.ID]]; !ok {
			return nil, refusef("%s: plan and private mapping do not match", dir)
		}
	}
	return &m, nil
}

func trimPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	return err
}
