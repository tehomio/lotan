package skilleval

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// Reuse schemas. Reuse is whole-skill and corpus-only: a passing child plan
// of an earlier suite stands in for a fresh one only when everything that
// can change its result is identical (the reuse key, fixed at prepare) and
// the run that produced it matches this run (the run identity, fixed at
// run). Any doubt means the skill runs again.
const (
	ReuseKeySchema         = "lotan.skill.eval.reuse-key/v1"
	RunManifestSchema      = "lotan.skill.eval.run-manifest/v1"
	SuiteRunManifestSchema = "lotan.skill.eval.suite.run-manifest/v1"
)

// Run decisions and evidence sources of a suite skill.
const (
	DecisionRun    = "run"
	DecisionReused = "reused"
)

// ReasonReuseIdentityMismatch is the score reason of a reused skill whose
// producing run does not match this suite's run.
const ReasonReuseIdentityMismatch = "reuse-identity-mismatch"

const (
	runManifestFile  = "run.json"
	suiteReused      = "reused"
	mappingRel       = "private/mapping.json"
	maxManifestBytes = 4 << 20
)

// ReuseCandidate is suite.json's record of an earlier passing child plan
// copied under reused/<name>/ at prepare time, with the digests score
// re-verifies and its provenance.
type ReuseCandidate struct {
	Dir               string `json:"dir"`
	PlanSHA256        string `json:"plan_sha256"`
	ManifestSHA256    string `json:"manifest_sha256"`
	WaiversSHA256     string `json:"waivers_sha256,omitempty"`
	ReuseKey          string `json:"reuse_key"`
	SourceSuite       string `json:"source_suite"`
	SourceCommit      string `json:"source_commit"`
	SourceCompletedAt string `json:"source_completed_at"`
}

// RunIdentity is everything about a run, beyond the plan, that can change a
// trial's result. An empty Model, JudgeModel, Harness, Runner, PiFlags or
// Credentials is unknown, and an unknown identity never reuses.
type RunIdentity struct {
	Model           string `json:"model"`
	JudgeModel      string `json:"judge_model"`
	Harness         string `json:"harness"`
	Runner          string `json:"runner"`
	UnsafeNoSandbox bool   `json:"unsafe_no_sandbox"`
	TimeoutMS       int64  `json:"timeout_ms"`
	PiFlags         string `json:"pi_flags_sha256"`
	Credentials     string `json:"credentials"`
}

func (id RunIdentity) known() bool {
	return id.Model != "" && id.JudgeModel != "" && id.Harness != "" && id.Runner != "" && id.PiFlags != "" && id.Credentials != ""
}

// runIdentity is this run's identity, read after preflight (which records
// the harness version). When opts.Model is empty, it resolves the harness's
// effective default model offline if supported.
func runIdentity(ctx context.Context, opts RunOptions) RunIdentity {
	model := opts.Model
	if model == "" {
		if dr, ok := opts.Runner.(evalcore.DefaultModelHarnessRunner); ok {
			model = dr.DefaultModel(ctx)
		}
	}
	judge := opts.JudgeModel
	if judge == "" {
		judge = model
	}
	id := RunIdentity{Model: model, JudgeModel: judge, Runner: opts.RunnerVersion, UnsafeNoSandbox: opts.UnsafeNoSandbox,
		TimeoutMS: opts.Timeout.Milliseconds(), PiFlags: evalcore.DigestJSON(PiFlags), Credentials: opts.Credentials}
	if vr, ok := opts.Runner.(evalcore.VersionedHarnessRunner); ok && vr.HarnessVersion() != "" {
		id.Harness = vr.Name() + " " + vr.HarnessVersion()
	}
	return id
}

// RunManifest is skills/<name>/run.json: the identity a child plan's
// trials ran under and the SHA-256 of every record and judgment file.
type RunManifest struct {
	Schema        string            `json:"schema"`
	Skill         string            `json:"skill"`
	Identity      RunIdentity       `json:"identity"`
	Files         map[string]string `json:"files"`
	PlanSHA256    string            `json:"plan_sha256"`
	MappingSHA256 string            `json:"mapping_sha256"`
	Suite         string            `json:"suite"`
	SuiteCommit   string            `json:"suite_commit"`
	CompletedAt   string            `json:"completed_at"`
}

// SuiteRunManifest is a suite's run.json: the run identity and whether each
// skill ran or reused earlier evidence. It is written at the end of every
// suite run, including a budget stop or invalid trials.
type SuiteRunManifest struct {
	Schema      string        `json:"schema"`
	Suite       string        `json:"suite"`
	Commit      string        `json:"commit"`
	Identity    RunIdentity   `json:"identity"`
	Decisions   []RunDecision `json:"decisions"`
	CompletedAt string        `json:"completed_at"`
}

// RunDecision is one suite skill's run decision.
type RunDecision struct {
	Name         string `json:"name"`
	Decision     string `json:"decision"`
	SourceSuite  string `json:"source_suite,omitempty"`
	SourceCommit string `json:"source_commit,omitempty"`
}

// fileKey is one hashed file of a reuse key.
type fileKey struct {
	Rel    string `json:"rel"`
	SHA256 string `json:"sha256"`
	Exec   bool   `json:"exec"`
}

type armKey struct {
	Arm    string   `json:"arm"`
	Skill  bool     `json:"skill"`
	Name   string   `json:"name"`
	SHA256 string   `json:"sha256"`
	Exec   []string `json:"exec"`
}

type catalogKey struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
}

// reuseKey is the content key of a child plan directory: the skill's name,
// kind and visibility; both arms' snapshots (with exec bits); the inputs/
// the sandbox exposes (fixtures, shims, graders); the frozen case and rubric
// digests; the trial count; and the effective trial catalog's discovery view
// (name, description, visibility of every member every arm mounts). Trial
// IDs and source paths are left out. Any unreadable or tampered part is an
// error: the key is unknown and nothing is reused.
func reuseKey(dir string, e SuiteSkillEntry) (string, error) {
	plan, mapping, err := loadForRun(dir)
	if err != nil {
		return "", err
	}
	if plan.Skill != e.Name {
		return "", refusef("%s: plan is for %q, not %q", dir, plan.Skill, e.Name)
	}
	names := make([]string, 0, len(mapping.Arms))
	for arm := range mapping.Arms {
		names = append(names, arm)
	}
	sort.Strings(names)
	arms := make([]armKey, 0, len(names))
	for _, arm := range names {
		a := mapping.Arms[arm]
		k := armKey{Arm: arm, Skill: a.Skill, Name: a.Name, SHA256: a.SHA256, Exec: []string{}}
		if a.Skill {
			files := map[string]packageFile{}
			var total int64
			if err := snapshotDir(filepath.Join(dir, "private", "arms", arm, a.Name), "", files, &total); err != nil {
				return "", err
			}
			for rel, f := range files {
				if f.exec {
					k.Exec = append(k.Exec, rel)
				}
			}
			sort.Strings(k.Exec)
		}
		arms = append(arms, k)
	}
	catalog := []catalogKey{}
	for _, c := range mapping.Catalog {
		data, err := readBounded(filepath.Join(dir, "private", "catalog", c.Name, skillFile))
		if err != nil {
			return "", err
		}
		h, _, err := skillmeta.Parse(data)
		if err != nil {
			return "", refusef("%s: catalog skill %s frontmatter: %v", dir, c.Name, err)
		}
		vis := "advertised"
		if h.DisableModelInvocation {
			vis = "hidden"
		}
		catalog = append(catalog, catalogKey{Name: h.Name, Description: h.Description, Visibility: vis})
	}
	sort.Slice(catalog, func(i, j int) bool { return catalog[i].Name < catalog[j].Name })
	inputs, err := treeFiles(filepath.Join(dir, "inputs"))
	if err != nil {
		return "", err
	}
	perCase := map[string]int{}
	for _, t := range plan.Trials {
		perCase[t.Case]++
	}
	return evalcore.DigestJSON(struct {
		Schema        string            `json:"schema"`
		Skill         string            `json:"skill"`
		Kind          string            `json:"kind"`
		Advertised    bool              `json:"advertised"`
		PlanKind      string            `json:"plan_kind"`
		Arms          []armKey          `json:"arms"`
		Inputs        []fileKey         `json:"inputs"`
		CaseDigests   map[string]string `json:"case_digests"`
		RubricDigests map[string]string `json:"rubric_digests"`
		Catalog       []catalogKey      `json:"catalog"`
		Repeats       int               `json:"repeats"`
		Trials        int               `json:"trials"`
		TrialsPerCase map[string]int    `json:"trials_per_case"`
	}{ReuseKeySchema, e.Name, e.Kind, e.Advertised, mapping.Kind, arms, inputs, plan.CaseDigests, plan.RubricDigests,
		catalog, plan.Repeats, len(plan.Trials), perCase}), nil
}

// treeFiles hashes every regular file below dir (none when dir is absent),
// refusing symlinks, special files and oversized trees.
func treeFiles(dir string) ([]fileKey, error) {
	out := []fileKey{}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return refusef("%s: %v", dir, trimPathErr(err))
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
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
		if total += info.Size(); total > maxInputBytes {
			return refusef("%s: over %d bytes", dir, maxInputBytes)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return refusef("%s: %v", dir, trimPathErr(err))
		}
		out = append(out, fileKey{Rel: rel, SHA256: evalcore.DigestBytes(data), Exec: info.Mode()&0o111 != 0})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// evidenceFiles maps every records/ and judgments/ file of a child plan to
// its SHA-256. Both directories must be flat and hold only regular files.
func evidenceFiles(dir string) (map[string]string, error) {
	out := map[string]string{}
	for _, sub := range []string{"records", "judgments"} {
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, refusef("%s: %v", dir, trimPathErr(err))
		}
		for _, e := range entries {
			if !e.Type().IsRegular() {
				return nil, refusef("%s: %s/%s is not a regular file", dir, sub, e.Name())
			}
			data, err := readEvidence(filepath.Join(dir, sub, e.Name()))
			if err != nil {
				return nil, err
			}
			out[sub+"/"+e.Name()] = evalcore.DigestBytes(data)
		}
	}
	return out, nil
}

func readEvidence(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > maxRecordBytes {
		return nil, refusef("%s: must be a regular file under %d bytes", path, maxRecordBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, refusef("%v", trimPathErr(err))
	}
	return data, nil
}

// fileDigest is the SHA-256 of a bounded regular file.
func fileDigest(path string, limit int64) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", refusef("%v", trimPathErr(err))
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return "", refusef("%s: must be a regular file under %d bytes", path, limit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", refusef("%v", trimPathErr(err))
	}
	return evalcore.DigestBytes(data), nil
}

// writeRunManifest writes a run unit's run.json after its trials and
// judgments. For a single-skill plan, suite is nil and u.name is empty.
func writeRunManifest(u *runUnit, suiteDir string, suite *SuitePlan, id RunIdentity, completed string) error {
	files, err := evidenceFiles(u.dir)
	if err != nil {
		return err
	}
	planSum, err := planDigest(u.dir)
	if err != nil {
		return err
	}
	mapSum, err := fileDigest(filepath.Join(u.dir, filepath.FromSlash(mappingRel)), maxMappingBytes)
	if err != nil {
		return err
	}
	skill := u.name
	if skill == "" {
		skill = u.plan.Skill
	}
	var suiteName, suiteCommit string
	if suite != nil {
		suiteName = filepath.Base(suiteDir)
		suiteCommit = suite.Commit
	}
	m := RunManifest{Schema: RunManifestSchema, Skill: skill, Identity: id, Files: files, PlanSHA256: planSum,
		MappingSHA256: mapSum, Suite: suiteName, SuiteCommit: suiteCommit, CompletedAt: completed}
	return writePrivateJSON(filepath.Join(u.dir, runManifestFile), m)
}

// readRunManifest reads <planDir>/run.json and verifies its schema, skill name,
// and frozen plan_sha256. Returns fs.ErrNotExist when run.json is absent.
func readRunManifest(planDir string, plan *Plan) (*RunManifest, error) {
	var m RunManifest
	err := readJSON(filepath.Join(planDir, runManifestFile), maxManifestBytes, &m)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, refusef("run manifest: %v", err)
	}
	if m.Schema != RunManifestSchema {
		return nil, refusef("run manifest: not a %s manifest", RunManifestSchema)
	}
	if m.Skill != plan.Skill {
		return nil, refusef("run manifest: skill %q does not match plan %q", m.Skill, plan.Skill)
	}
	planSum, err := planDigest(planDir)
	if err != nil {
		return nil, err
	}
	if planSum != m.PlanSHA256 {
		return nil, refusef("run manifest: plan.json does not match run manifest")
	}
	return &m, nil
}

// verifyRecordAgainstManifest verifies that records/<trialID>.json matches the
// digest pinned in m.Files and returns that SHA-256 digest.
func verifyRecordAgainstManifest(planDir string, m *RunManifest, trialID string) (string, error) {
	rel := "records/" + trialID + ".json"
	want, ok := m.Files[rel]
	if !ok || want == "" {
		return "", refusef("record %s: missing from run manifest", trialID)
	}
	got, err := fileDigest(filepath.Join(planDir, "records", trialID+".json"), maxRecordBytes)
	if err != nil {
		return "", err
	}
	if got != want {
		return "", refusef("record %s: digest does not match run manifest", trialID)
	}
	return got, nil
}

// verifyEvidence reads a child plan's run.json and checks it still matches
// the plan, the private mapping and exactly the record and judgment files
// on disk (none extra, none missing).
func verifyEvidence(dir string) (*RunManifest, error) {
	var m RunManifest
	if err := readJSON(filepath.Join(dir, runManifestFile), maxManifestBytes, &m); err != nil {
		return nil, refusef("%s: %v", dir, err)
	}
	if m.Schema != RunManifestSchema {
		return nil, refusef("%s: not a %s manifest", dir, RunManifestSchema)
	}
	planSum, err := planDigest(dir)
	if err != nil {
		return nil, err
	}
	mapSum, err := fileDigest(filepath.Join(dir, filepath.FromSlash(mappingRel)), maxMappingBytes)
	if err != nil {
		return nil, err
	}
	if planSum != m.PlanSHA256 || mapSum != m.MappingSHA256 {
		return nil, refusef("%s: plan or mapping does not match its run manifest", dir)
	}
	files, err := evidenceFiles(dir)
	if err != nil {
		return nil, err
	}
	if len(files) != len(m.Files) {
		return nil, refusef("%s: records and judgments do not match the run manifest", dir)
	}
	for rel, sum := range files {
		if m.Files[rel] != sum {
			return nil, refusef("%s: %s does not match the run manifest", dir, rel)
		}
	}
	return &m, nil
}

// observedModels are the distinct provider/model pairs a child plan's
// records ("trial") and judgments ("judge") report; "" stands for a file
// that reports none.
func observedModels(dir string) (trial, judge map[string]bool, err error) {
	trial, judge = map[string]bool{}, map[string]bool{}
	for _, sub := range []string{"records", "judgments"} {
		paths, _ := filepath.Glob(filepath.Join(dir, sub, "*.json"))
		for _, p := range paths {
			if sub == "records" {
				var rec Record
				if err := readJSON(p, maxRecordBytes, &rec); err != nil {
					return nil, nil, refusef("%s: %v", dir, err)
				}
				if m := usageModel(&rec.Usage); m != "" || rec.Status != StatusProviderRefused {
					trial[m] = true
				}
				continue
			}
			var j Judgment
			if err := readJSON(p, maxRecordBytes, &j); err != nil {
				return nil, nil, refusef("%s: %v", dir, err)
			}
			judge[usageModel(j.Usage)] = true
		}
	}
	return trial, judge, nil
}

func usageModel(u *Usage) string {
	if u == nil || u.Model == "" {
		return ""
	}
	return u.Provider + "/" + u.Model
}

// single is the one known model of a set; ok is false when the set is
// empty, mixed or holds an unknown model.
func single(set map[string]bool) (string, bool) {
	if len(set) != 1 {
		return "", false
	}
	for m := range set {
		return m, m != ""
	}
	return "", false
}

// candidateModels is a candidate's single trial model and its judge model
// ("" when it judged nothing); ok is false on mixed or unknown models.
func candidateModels(dir string) (string, string, bool) {
	trial, judge, err := observedModels(dir)
	if err != nil {
		return "", "", false
	}
	t, ok := single(trial)
	if !ok {
		return "", "", false
	}
	if len(judge) == 0 {
		return t, "", true
	}
	j, ok := single(judge)
	return t, j, ok
}

// skillPasses is the suite pass rule of one child score.
func skillPasses(sr ScoreReport) bool {
	a := sr.Arms[ArmWithSkill]
	if sr.Invalid != 0 || sr.Missing != 0 || sr.UnwaivedProviderRefused() != 0 || a == nil || sr.Verdict == VerdictReject {
		return false
	}
	if a.Valid == 0 {
		return a.Runs > 0 && sr.Waived > 0
	}
	return a.PassRate == 1.0
}

// checkCandidate verifies that dir holds reusable evidence for e: its run
// manifest matches every record and judgment file, the run identity and
// observed models are known, its reuse key is key, and it scores a pass
// with no invalid or missing trial.
func checkCandidate(dir string, e SuiteSkillEntry, key string) (*RunManifest, error) {
	m, err := verifyEvidence(dir)
	if err != nil {
		return nil, err
	}
	if m.Skill != e.Name || !m.Identity.known() {
		return nil, refusef("%s: run manifest is for another skill or has an unknown identity", dir)
	}
	if _, _, ok := candidateModels(dir); !ok {
		return nil, refusef("%s: mixed or unknown observed models", dir)
	}
	got, err := reuseKey(dir, e)
	if err != nil {
		return nil, err
	}
	if got != key {
		return nil, refusef("%s: reuse key differs", dir)
	}
	sr, err := Score(dir)
	if err != nil {
		return nil, err
	}
	if !skillPasses(sr) {
		return nil, refusef("%s: did not pass", dir)
	}
	return m, nil
}

// readSuiteRun reads a suite's run.json; fs.ErrNotExist when it never ran.
func readSuiteRun(suiteDir string) (*SuiteRunManifest, error) {
	var m SuiteRunManifest
	err := readJSON(filepath.Join(suiteDir, runManifestFile), maxManifestBytes, &m)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil || m.Schema != SuiteRunManifestSchema {
		return nil, refusef("%s: malformed %s: %v", suiteDir, runManifestFile, err)
	}
	return &m, nil
}

func (m *SuiteRunManifest) decision(name string) (RunDecision, bool) {
	if m == nil {
		return RunDecision{}, false
	}
	for _, d := range m.Decisions {
		if d.Name == name {
			return d, true
		}
	}
	return RunDecision{}, false
}

// defaultReuseSources are the suites prepare writes by default:
// .lotan/eval-runs/*/ under the working directory.
func defaultReuseSources() []string {
	paths, _ := filepath.Glob(filepath.Join(".lotan", "eval-runs", "*", suiteFile))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if abs, err := filepath.Abs(filepath.Dir(p)); err == nil {
			out = append(out, abs)
		}
	}
	return out
}

// reuseSource is one earlier suite read once for candidate discovery.
type reuseSource struct {
	dir   string
	suite *SuitePlan
	run   *SuiteRunManifest
}

// loadReuseSources reads every source suite that is a valid, completed
// suite; anything else is silently not a source.
func loadReuseSources(dirs []string) []reuseSource {
	var out []reuseSource
	seen := map[string]bool{}
	for _, d := range dirs {
		if seen[d] {
			continue
		}
		seen[d] = true
		s, err := loadSuite(d)
		if err != nil {
			continue
		}
		run, err := readSuiteRun(d)
		if err != nil {
			continue
		}
		out = append(out, reuseSource{dir: d, suite: s, run: run})
	}
	return out
}

// findCandidate is the newest earlier child plan (or earlier reused copy,
// keeping its original provenance), from the source suites or the evidence
// store's entries for key, that passes checkCandidate for e.
func findCandidate(sources []reuseSource, store string, e SuiteSkillEntry, key string) (string, *RunManifest) {
	var (
		best     string
		bestM    *RunManifest
		bestTime time.Time
	)
	var dirs []string
	for _, src := range sources {
		d, ok := src.run.decision(e.Name)
		if !ok {
			continue
		}
		switch d.Decision {
		case DecisionRun:
			dirs = append(dirs, filepath.Join(src.dir, suiteSkills, e.Name))
		case DecisionReused:
			dirs = append(dirs, filepath.Join(src.dir, suiteReused, e.Name))
		}
	}
	dirs = append(dirs, storeEntries(store, e.Name, key)...)
	for _, dir := range dirs {
		m, err := checkCandidate(dir, e, key)
		if err != nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, m.CompletedAt)
		if err != nil {
			continue
		}
		if bestM == nil || at.After(bestTime) || (at.Equal(bestTime) && dir > best) {
			best, bestM, bestTime = dir, m, at
		}
	}
	return best, bestM
}

// reuseCopyTops are the top-level entries of a child plan copied as reused
// evidence.
var reuseCopyTops = map[string]bool{planFile: true, "private": true, "inputs": true, "records": true, "judgments": true, waiversDir: true, runManifestFile: true}

// copyEvidence copies a candidate child plan to dst (0700 dirs, 0600 or
// 0700 files), refusing symlinks and special files.
func copyEvidence(src, dst string) error {
	if err := mkdirPrivate(dst); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if rel == "." {
			return nil
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if !reuseCopyTops[top] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink", path)
		case d.IsDir():
			return mkdirPrivate(target)
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is a special file", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if info.Mode()&0o111 != 0 {
			mode = 0o700
		}
		return writePrivate(target, data, mode)
	})
}

// stageReuse copies, for every suite skill, the newest earlier passing
// child plan (from sources or the evidence store) whose reuse key equals the
// fresh child's under reused/<name>/ and records it as the entry's reuse
// candidate. The fresh child stays staged, so a run that cannot reuse it
// falls back at no cost.
func stageReuse(out string, suite *SuitePlan, sources []reuseSource, store string) error {
	if len(sources) == 0 && store == "" {
		return nil
	}
	for i := range suite.Skills {
		e := &suite.Skills[i]
		key, err := reuseKey(filepath.Join(out, filepath.FromSlash(e.Dir)), *e)
		if err != nil {
			continue
		}
		src, m := findCandidate(sources, store, *e, key)
		if m == nil {
			continue
		}
		if !dirExists(filepath.Join(out, suiteReused)) {
			if err := mkdirPrivate(filepath.Join(out, suiteReused)); err != nil {
				return err
			}
		}
		rel := suiteReused + "/" + e.Name
		dst := filepath.Join(out, filepath.FromSlash(rel))
		if err := copyEvidence(src, dst); err != nil {
			return err
		}
		planSum, err := planDigest(dst)
		if err != nil {
			return err
		}
		manSum, err := fileDigest(filepath.Join(dst, runManifestFile), maxManifestBytes)
		if err != nil {
			return err
		}
		waiversSum, err := waiversDigest(dst)
		if err != nil {
			return err
		}
		e.ReuseCandidate = &ReuseCandidate{Dir: rel, PlanSHA256: planSum, ManifestSHA256: manSum, WaiversSHA256: waiversSum, ReuseKey: key,
			SourceSuite: m.Suite, SourceCommit: m.SuiteCommit, SourceCompletedAt: m.CompletedAt}
	}
	return nil
}

func dirExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

// reusable reports whether a staged candidate may stand in for its fresh
// child in this run: the copy re-verifies, its reuse key still equals the
// fresh child's, it still scores a pass on a single known model, and its
// producing run's identity equals id, every field known.
func reusable(suiteDir string, e SuiteSkillEntry, id RunIdentity) bool {
	c := e.ReuseCandidate
	if c == nil || !id.known() {
		return false
	}
	dir, m, err := verifyReusedCopy(suiteDir, e)
	if err != nil || m.Identity != id {
		return false
	}
	if _, _, ok := candidateModels(dir); !ok {
		return false
	}
	sr, err := Score(dir)
	return err == nil && skillPasses(sr)
}

// verifyReusedCopy re-verifies a staged candidate: suite.json's plan and
// manifest digests, every record and judgment digest, the arm and catalog
// snapshots, and the reuse key against both suite.json and the fresh child.
// The fresh child must hold no records. Any failure is a tamper refusal.
func verifyReusedCopy(suiteDir string, e SuiteSkillEntry) (string, *RunManifest, error) {
	c := e.ReuseCandidate
	if c == nil {
		return "", nil, refusef("%s: skill %s was not staged for reuse", suiteDir, e.Name)
	}
	fresh := filepath.Join(suiteDir, filepath.FromSlash(e.Dir))
	if _, err := os.Lstat(filepath.Join(fresh, "records")); err == nil {
		return "", nil, refusef("%s: skill %s is reused but its fresh plan has records", suiteDir, e.Name)
	}
	dir := filepath.Join(suiteDir, filepath.FromSlash(c.Dir))
	planSum, err := planDigest(dir)
	if err != nil {
		return "", nil, err
	}
	manSum, err := fileDigest(filepath.Join(dir, runManifestFile), maxManifestBytes)
	if err != nil {
		return "", nil, err
	}
	waiversSum, err := waiversDigest(dir)
	if err != nil {
		return "", nil, err
	}
	if planSum != c.PlanSHA256 || manSum != c.ManifestSHA256 || waiversSum != c.WaiversSHA256 {
		return "", nil, refusef("%s: reused %s does not match its frozen digests", suiteDir, e.Name)
	}
	m, err := verifyEvidence(dir)
	if err != nil {
		return "", nil, err
	}
	if m.Skill != e.Name {
		return "", nil, refusef("%s: reused %s manifest names %q", suiteDir, e.Name, m.Skill)
	}
	got, err := reuseKey(dir, e)
	if err != nil {
		return "", nil, err
	}
	freshKey, err := reuseKey(fresh, e)
	if err != nil {
		return "", nil, err
	}
	if got != c.ReuseKey || freshKey != c.ReuseKey {
		return "", nil, refusef("%s: reused %s reuse key does not match", suiteDir, e.Name)
	}
	return dir, m, nil
}
