package skilleval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/skillstd"
)

// The test binary doubles as a fake pi: a wrapper script re-execs it with
// SKILLEVAL_FAKE_PI set, since PiRunner hands pi only a minimal environment.
// (The subreaper teardown test lives with PiRunner in evalcore.)
func TestMain(m *testing.M) {
	if os.Getenv("SKILLEVAL_FAKE_PI") != "" {
		os.Exit(fakePiMain())
	}
	os.Exit(m.Run())
}

const fixture = "testdata/pi-1.7.0-session.jsonl"

func fakePiMain() int {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("0.0.0-test")
		return 0
	}
	mode := os.Getenv("SKILLEVAL_FAKE_MODE")
	stream, err := os.ReadFile(os.Getenv("SKILLEVAL_FIXTURE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 9
	}
	switch mode {
	case "env":
		cwd, _ := os.Getwd()
		var files []string
		_ = filepath.WalkDir(cwd, func(p string, d fs.DirEntry, _ error) error {
			if d != nil && !d.IsDir() {
				rel, _ := filepath.Rel(cwd, p)
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "SKILLEVAL_") {
				env = append(env, kv)
			}
		}
		dump, _ := json.Marshal(map[string]any{"env": env, "cwd": cwd, "args": os.Args[1:], "files": files})
		msg, _ := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
			"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": string(dump)}}}})
		fmt.Println(string(msg))
		fmt.Fprintln(os.Stderr, "leaked", os.Getenv("FAKE_API_KEY"))
	case "truncate":
		_, _ = os.Stdout.Write(bytes.ReplaceAll(stream, []byte(`"stopReason":"stop"`), []byte(`"stopReason":"length"`)))
	case "exit1":
		_, _ = os.Stdout.Write(stream)
		return 1
	case "silent":
		_, _ = os.Stdout.Write(stream[:bytes.IndexByte(stream, '\n')+1])
	default:
		_, _ = os.Stdout.Write(stream)
	}
	return 0
}

// fakePi writes a pi wrapper script running the fake in mode.
func fakePi(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fix, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	script := fmt.Sprintf("#!/bin/sh\nexport SKILLEVAL_FAKE_PI=1 SKILLEVAL_FAKE_MODE='%s' SKILLEVAL_FIXTURE='%s'\nexec '%s' \"$@\"\n", mode, fix, exe)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const demoSkill = "---\nname: demo\ndescription: Diagnoses failed batch jobs from their logs. Not for live incidents.\n---\n# Demo\n\nRead the log and name the root cause.\n"

// standalone writes a demo skill package with the given evals.json.
func standalone(t *testing.T, dir, evals string) string {
	t.Helper()
	write(t, filepath.Join(dir, "SKILL.md"), demoSkill)
	write(t, filepath.Join(dir, "evals", "evals.json"), evals)
	write(t, filepath.Join(dir, "fixtures", "input.txt"), "ERROR disk full\nERROR disk full\nERROR disk full\n")
	write(t, filepath.Join(dir, "evals", "check.sh"),
		"grep -q 'OK: 3' \"$EVAL_FINAL_TEXT_FILE\" && test -f fixtures/input.txt && grep -q '\"tool\":\"read\"' \"$EVAL_TRAJECTORY_FILE\"\n")
	return dir
}

const twoModeEvals = `{"schema_version":1,"skill":"demo","evals":[
 {"id":"t1","mode":"trigger","prompt":"Why did the job fail?","expect":{"outcome":{"contains":["DONE"]}}},
 {"id":"a1","mode":"anti-trigger","prompt":"Write a haiku.","expect":{"outcome":{"contains":["DONE"]}}}]}`

func prepare(t *testing.T, opts PrepareOptions) PrepareResult {
	t.Helper()
	if opts.Out == "" {
		opts.Out = filepath.Join(t.TempDir(), "plan")
	}
	res, err := Prepare(opts)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return res
}

func readMapping(t *testing.T, dir string) Mapping {
	t.Helper()
	var m Mapping
	if err := readJSON(filepath.Join(dir, "private", "mapping.json"), maxMappingBytes, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func readPlanFile(t *testing.T, dir string) Plan {
	t.Helper()
	var p Plan
	if err := readJSON(filepath.Join(dir, "plan.json"), maxPlanBytes, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrepareMaterializesOwnedPairsAsFlatPackages(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, ".lotan/skills/foo.md"),
		"---\nname: foo\ndescription: Foo things.\n---\n# Foo\n\nSee [ref](foo/references/x.md) and [ref2](./foo/references/x.md).\n")
	write(t, filepath.Join(repo, ".lotan/skills/foo/references/x.md"), "# X\n")
	write(t, filepath.Join(repo, ".lotan/skills/foo/fixtures/in.txt"), "in\n")
	write(t, filepath.Join(repo, ".lotan/skills/foo/evals/evals.json"),
		`{"schema_version":1,"skill":"foo","evals":[{"id":"c","mode":"trigger","prompt":"p","fixtures":["fixtures/in.txt"]}]}`)
	// bar's neutral source has no frontmatter: the rendered wrapper supplies it.
	write(t, filepath.Join(repo, ".lotan/workflows/bar.md"), "# Bar\n\nUse [steps](bar/steps.md).\n")
	write(t, filepath.Join(repo, ".lotan/workflows/bar/steps.md"), "steps\n")
	write(t, filepath.Join(repo, ".agents/skills/bar/SKILL.md"),
		"---\nname: bar\ndescription: Bar workflow.\n---\nRead .lotan/workflows/bar.md\n")
	cases := filepath.Join(t.TempDir(), "evals.json")
	write(t, cases, `{"schema_version":1,"skill":"bar","evals":[{"id":"c","mode":"loaded","prompt":"p"}]}`)

	foo := prepare(t, PrepareOptions{Skill: filepath.Join(repo, ".lotan/skills/foo.md")})
	arm := filepath.Join(foo.Dir, "private/arms", ArmWithSkill, "foo")
	got, err := os.ReadFile(filepath.Join(arm, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	want := "---\nname: foo\ndescription: Foo things.\n---\n# Foo\n\nSee [ref](./references/x.md) and [ref2](./references/x.md).\n"
	if string(got) != want {
		t.Errorf("materialized SKILL.md =\n%s\nwant\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(arm, "references/x.md")); err != nil {
		t.Errorf("companion file not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(arm, "evals")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("evals/ must not reach the arm the model loads: %v", err)
	}
	if _, err := os.Stat(filepath.Join(foo.Dir, "inputs/fixtures/in.txt")); err != nil {
		t.Errorf("case fixture not snapshotted: %v", err)
	}

	bar := prepare(t, PrepareOptions{Skill: filepath.Join(repo, ".agents/skills/bar"), Cases: cases})
	got, err = os.ReadFile(filepath.Join(bar.Dir, "private/arms", ArmWithSkill, "bar", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "---\nname: bar\ndescription: Bar workflow.\n---\n# Bar\n\nUse [steps](./steps.md).\n"; string(got) != want {
		t.Errorf("wrapper-frontmatter SKILL.md =\n%s\nwant\n%s", got, want)
	}
}

func TestPrepareBlindsAndCounterbalancesTrials(t *testing.T) {
	root := t.TempDir()
	skill := standalone(t, filepath.Join(root, "demo"), `{"schema_version":1,"skill":"demo","evals":[
	 {"id":"t1","mode":"trigger","prompt":"Why?","expect":{"rubric":{"criteria":[{"id":"cause","pillar":"outcome","description":"Names the cause.","weight":1}],"pass_threshold":0.5}}},
	 {"id":"a1","mode":"anti-trigger","prompt":"Haiku."}]}`)
	catalog := filepath.Join(root, "catalog")
	write(t, filepath.Join(catalog, "demo/SKILL.md"), demoSkill) // the candidate itself: excluded
	write(t, filepath.Join(catalog, "other/SKILL.md"), "---\nname: other\ndescription: Other things.\n---\nbody\n")

	res := prepare(t, PrepareOptions{Skill: skill, Catalog: catalog, Repeats: 5})
	raw, err := os.ReadFile(filepath.Join(res.Dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, arm := range []string{ArmWithSkill, ArmWithoutSkill, ArmOld, ArmNew} {
		if bytes.Contains(raw, []byte(`"`+arm+`"`)) {
			t.Errorf("plan.json names arm %q", arm)
		}
	}
	plan, mapping := readPlanFile(t, res.Dir), readMapping(t, res.Dir)
	if mapping.Kind != KindAblation || len(plan.Trials) != 20 {
		t.Fatalf("kind %q, %d trials; want ablation, 20", mapping.Kind, len(plan.Trials))
	}
	var rubric skillstd.Rubric
	for _, c := range plan.Cases {
		if c.ID == "t1" {
			rubric = *c.Expect.Rubric
		}
	}
	if plan.RubricDigests["t1"] != skillstd.RubricDigest(rubric) || plan.RubricDigests["a1"] != "" {
		t.Errorf("rubric digests not frozen: %v", plan.RubricDigests)
	}
	firsts := map[string]int{}
	pairs := map[int][]string{}
	for _, tr := range plan.Trials {
		if !trialIDRE.MatchString(tr.ID) {
			t.Errorf("trial id %q is not opaque", tr.ID)
		}
		if len(pairs[tr.Pair]) == 0 {
			firsts[mapping.Trials[tr.ID]]++
		}
		pairs[tr.Pair] = append(pairs[tr.Pair], mapping.Trials[tr.ID])
	}
	for p, a := range pairs {
		sort.Strings(a)
		if len(a) != 2 || a[0] != ArmWithSkill || a[1] != ArmWithoutSkill {
			t.Errorf("pair %d runs %v, want one trial per arm", p, a)
		}
	}
	if d := firsts[ArmWithSkill] - firsts[ArmWithoutSkill]; d < -1 || d > 1 {
		t.Errorf("arm order not counterbalanced: %v", firsts)
	}
	if len(mapping.Catalog) != 1 || mapping.Catalog[0].Name != "other" {
		t.Errorf("catalog = %+v, want only the sibling", mapping.Catalog)
	}
	for _, p := range []string{res.Dir, filepath.Join(res.Dir, "private")} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s is not 0700: %v", p, err)
		}
	}

	base := standalone(t, filepath.Join(root, "old"), twoModeEvals)
	ab := prepare(t, PrepareOptions{Skill: skill, Baseline: base})
	if m := readMapping(t, ab.Dir); m.Kind != KindAB || !m.Arms[ArmOld].Skill || !m.Arms[ArmNew].Skill {
		t.Errorf("A/B mapping = %+v", m)
	}
}

func TestPrepareRefusesUnsafeInput(t *testing.T) {
	root := t.TempDir()
	good := standalone(t, filepath.Join(root, "good"), twoModeEvals)
	linked := standalone(t, filepath.Join(root, "linked"), twoModeEvals)
	if err := os.Symlink("/etc/passwd", filepath.Join(linked, "leak.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	escape := standalone(t, filepath.Join(root, "escape"),
		`{"schema_version":1,"skill":"demo","evals":[{"id":"c","mode":"trigger","prompt":"p","fixtures":["../good/SKILL.md"]}]}`)
	shim := standalone(t, filepath.Join(root, "shim"),
		`{"schema_version":1,"skill":"demo","evals":[{"id":"c","mode":"trigger","prompt":"p","fixtures":["tools/bin"]}]}`)
	write(t, filepath.Join(shim, "tools", "bin", "pi"), "#!/bin/sh\n")
	noSkill := filepath.Join(root, "noskill")
	write(t, filepath.Join(noSkill, "README.md"), "x")
	exists := filepath.Join(root, "exists")
	write(t, filepath.Join(exists, "x"), "x")

	for name, opts := range map[string]PrepareOptions{
		"symlink inside package": {Skill: linked},
		"symlinked skill":        {Skill: filepath.Join(root, "alias")},
		"fixture escapes":        {Skill: escape},
		"fixture shims pi":       {Skill: shim},
		"no SKILL.md":            {Skill: noSkill},
		"plan dir exists":        {Skill: good, Out: exists},
		"too many repeats":       {Skill: good, Repeats: MaxRepeats + 1},
	} {
		t.Run(name, func(t *testing.T) {
			if opts.Out == "" {
				opts.Out = filepath.Join(t.TempDir(), "plan")
			}
			_, err := Prepare(opts)
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if opts.Out != exists {
				if _, err := os.Lstat(opts.Out); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("refused prepare left %s behind", opts.Out)
				}
			}
		})
	}
}

// funcRunner is a scripted Runner.
type funcRunner struct {
	calls []TrialSpec
	fn    func(TrialSpec) TrialOutput
}

func (f *funcRunner) Run(_ context.Context, s TrialSpec) (TrialOutput, error) {
	f.calls = append(f.calls, s)
	return f.fn(s), nil
}

func TestRunRefusesWithoutApproval(t *testing.T) {
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), twoModeEvals)})
	r := &funcRunner{fn: func(TrialSpec) TrialOutput { return TrialOutput{} }}
	_, err := Run(context.Background(), res.Dir, RunOptions{Runner: r})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("runner called %d times", len(r.calls))
	}
	if _, err := os.Lstat(filepath.Join(res.Dir, "records")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("records/ created by a refused run")
	}
}

// trialsByArm returns the plan's records keyed by arm.
func trialsByArm(t *testing.T, dir string) map[string][]Record {
	t.Helper()
	m := readMapping(t, dir)
	out := map[string][]Record{}
	for _, tr := range readPlanFile(t, dir).Trials {
		var rec Record
		if err := readJSON(filepath.Join(dir, "records", tr.ID+".json"), maxRecordBytes, &rec); err != nil {
			t.Fatal(err)
		}
		out[m.Trials[tr.ID]] = append(out[m.Trials[tr.ID]], rec)
	}
	return out
}

func TestPiRunnerIsolatesScratchAndMasksSecrets(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"),
		`{"schema_version":1,"skill":"demo","evals":[{"id":"c","mode":"trigger","prompt":"Diagnose.","fixtures":["fixtures/input.txt"]}]}`)
	res := prepare(t, PrepareOptions{Skill: skill})
	const secret = "sk-test-0123456789abcdef"
	runner := &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "env"), Keys: map[string]string{"FAKE_API_KEY": secret}}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: runner, Model: "prov/model-x"}); err != nil {
		t.Fatal(err)
	}
	recs := trialsByArm(t, res.Dir)[ArmWithSkill]
	if len(recs) != 1 {
		t.Fatalf("with_skill records = %d", len(recs))
	}
	var dump struct {
		Env   []string `json:"env"`
		Cwd   string   `json:"cwd"`
		Args  []string `json:"args"`
		Files []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(recs[0].FinalText), &dump); err != nil {
		t.Fatalf("final text %q: %v", recs[0].FinalText, err)
	}
	scratch := filepath.Dir(dump.Cwd)
	allowed := map[string]bool{"PATH": true, "LANG": true, "PI_OFFLINE": true, "HOME": true, "TMPDIR": true,
		"PI_CODING_AGENT_DIR": true, "XDG_CONFIG_HOME": true, "XDG_CACHE_HOME": true, "XDG_DATA_HOME": true,
		"XDG_STATE_HOME": true, "FAKE_API_KEY": true, "PWD": true, "OLDPWD": true, "SHLVL": true, "_": true,
		"GOCACHE": true, "GOPROXY": true, "GOSUMDB": true, "GOMODCACHE": true}
	for _, kv := range dump.Env {
		k, v, _ := strings.Cut(kv, "=")
		if !allowed[k] {
			t.Errorf("pi saw unexpected env %s", k)
		}
		if strings.HasSuffix(k, "HOME") || k == "TMPDIR" || k == "PI_CODING_AGENT_DIR" || k == "GOCACHE" {
			if !strings.HasPrefix(v, scratch+"/") {
				t.Errorf("%s=%s is outside the scratch dir %s", k, v, scratch)
			}
		}
		if k == "FAKE_API_KEY" && v != "***" {
			t.Errorf("secret not masked in the record: %s", v)
		}
	}
	if filepath.Base(dump.Cwd) != "work" || strings.Join(dump.Files, ",") != "fixtures/input.txt" {
		t.Errorf("work dir %s holds %v, want only the case fixture", dump.Cwd, dump.Files)
	}
	args := strings.Join(dump.Args, " ")
	for _, want := range []string{strings.Join(PiFlags, " "), "--skill " + scratch + "/skills/demo", "--model prov/model-x", "-- Diagnose."} {
		if !strings.Contains(args, want) {
			t.Errorf("pi args %q lack %q", args, want)
		}
	}
	if _, err := os.Stat(scratch); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("scratch dir %s survived the trial", scratch)
	}
	if without := trialsByArm(t, res.Dir)[ArmWithoutSkill][0]; strings.Contains(without.FinalText, `"--skill"`) {
		t.Errorf("without_skill trial loaded a skill: %s", without.FinalText)
	}
	_ = filepath.WalkDir(res.Dir, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds the unmasked secret", p)
			}
		}
		return nil
	})
}

func TestPiRunnerCapturesTranscriptAndRunsCodeGraders(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"), `{"schema_version":1,"skill":"demo","evals":[{
	 "id":"diagnose","mode":"trigger","prompt":"Diagnose fixtures/input.txt","fixtures":["fixtures/input.txt"],
	 "expect":{"outcome":{"contains":["OK: 3"],"code_graders":[
	  {"id":"checks-output","command":["sh","evals/check.sh"],"timeout_s":10},
	  {"id":"always-fails","command":["sh","-c","exit 3"],"timeout_s":10}]}}}]}`)
	res := prepare(t, PrepareOptions{Skill: skill})
	sum, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "replay")}})
	if err != nil || sum.Trials != 2 || sum.Invalid != 0 {
		t.Fatalf("Run = %+v, %v", sum, err)
	}
	by := trialsByArm(t, res.Dir)
	with, without := by[ArmWithSkill][0], by[ArmWithoutSkill][0]
	if with.Status != StatusOK || !strings.HasPrefix(with.FinalText, "OK: 3") || with.Turns != 4 || !with.Settled || with.StopReason != "stop" {
		t.Errorf("record = status %s turns %d settled %t stop %q text %q", with.Status, with.Turns, with.Settled, with.StopReason, with.FinalText)
	}
	if !with.SkillRead || strings.Join(with.SkillFilesRead, ",") != "SKILL.md" {
		t.Errorf("bash `cat ../skills/demo/SKILL.md` not detected as a skill read: %v %v", with.SkillRead, with.SkillFilesRead)
	}
	if without.SkillRead {
		t.Errorf("a trial without the skill cannot read it")
	}
	u := with.Usage
	if u.Input != 1570 || u.Output != 155 || u.CacheRead != 4000 || u.CacheWrite != 1200 || u.TotalTokens != 6925 ||
		u.CacheHitRatio == nil || math.Abs(*u.CacheHitRatio-4000.0/6770.0) > 1e-9 {
		t.Errorf("usage = %+v", u)
	}
	tools := []string{}
	for _, s := range with.Trajectory {
		tools = append(tools, fmt.Sprintf("%d:%s:%d:%t", s.Step, s.Tool, s.Turn, s.IsError))
	}
	if got := strings.Join(tools, " "); got != "1:bash:1:false 2:read:2:false 3:bash:3:true" {
		t.Errorf("trajectory = %s", got)
	}
	if e := with.Trajectory[2].ErrorText; !strings.Contains(e, "No such file") {
		t.Errorf("tool error text = %q", e)
	}
	events, err := os.ReadFile(filepath.Join(res.Dir, "records", with.Trial+".jsonl"))
	if err != nil || bytes.Count(events, []byte("\n")) != 47 {
		t.Errorf("raw transcript not kept: %d lines, %v", bytes.Count(events, []byte("\n")), err)
	}
	grades := map[string]bool{}
	for _, g := range with.Graders {
		grades[g.ID] = g.Passed
	}
	if !grades["checks-output"] || grades["always-fails"] || len(grades) != 2 {
		t.Errorf("graders = %+v", with.Graders)
	}
}

func TestPiRunnerMarksUnfinishedRunsInvalid(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"),
		`{"schema_version":1,"skill":"demo","evals":[{"id":"c","mode":"loaded","prompt":"p"}]}`)
	for mode, reason := range map[string]string{"truncate": "truncated:length", "exit1": "nonzero-exit", "silent": "no-final-text"} {
		t.Run(mode, func(t *testing.T) {
			res := prepare(t, PrepareOptions{Skill: skill})
			sum, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, mode)}})
			if err != nil || sum.Invalid != 2 {
				t.Fatalf("Run = %+v, %v; want both trials invalid", sum, err)
			}
			rec := trialsByArm(t, res.Dir)[ArmWithSkill][0]
			if rec.Status != StatusInvalid || rec.InvalidReason != reason {
				t.Errorf("status %s reason %q, want invalid %q", rec.Status, rec.InvalidReason, reason)
			}
			rep, err := Score(res.Dir)
			if err != nil || rep.Verdict != VerdictRunMore {
				t.Errorf("Score verdict = %q, %v; want run-more", rep.Verdict, err)
			}
		})
	}
}

func okOutput(text string, tokens int64, read bool, steps ...Step) TrialOutput {
	zero := 0
	if steps == nil {
		steps = []Step{}
	}
	return TrialOutput{Status: StatusOK, ExitCode: &zero, FinalText: text, Turns: 1, WallMS: 100, SkillRead: read,
		Usage: Usage{Input: tokens, TotalTokens: tokens}, Trajectory: steps, SkillFilesRead: []string{}}
}

// armOf tells a scripted runner which arm a spec is for; only a test peeks.
func armOf(s TrialSpec) string {
	switch {
	case s.Skill == nil:
		return ArmWithoutSkill
	case strings.Contains(s.Skill.Dir, "/arms/"+ArmNew+"/"):
		return ArmNew
	case strings.Contains(s.Skill.Dir, "/arms/"+ArmOld+"/"):
		return ArmOld
	}
	return ArmWithSkill
}

func modeOf(s TrialSpec) string {
	if strings.Contains(s.Prompt, "haiku") {
		return skillstd.ModeAntiTrigger
	}
	return skillstd.ModeTrigger
}

func TestJudgeGradesBlindRecordsAgainstTheFrozenRubric(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"), `{"schema_version":1,"skill":"demo","evals":[{
	 "id":"c","mode":"loaded","prompt":"Diagnose.","expect":{"rubric":{"pass_threshold":0.7,"criteria":[
	  {"id":"cause","pillar":"outcome","description":"Names the root cause.","weight":3},
	  {"id":"brief","pillar":"style","description":"Is brief.","weight":1}]}}}]}`)
	res := prepare(t, PrepareOptions{Skill: skill})
	trials := &funcRunner{fn: func(TrialSpec) TrialOutput { return okOutput("disk full", 10, true) }}
	judge := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		if s.Skill != nil || len(s.Catalog) > 0 {
			t.Errorf("the judge must run without skills")
		}
		for _, leak := range []string{ArmWithSkill, ArmWithoutSkill, "private", res.Dir, "demo"} {
			if strings.Contains(s.Prompt, leak) {
				t.Errorf("judge prompt reveals %q", leak)
			}
		}
		return okOutput("```json\n"+`{"criteria":[{"id":"cause","score":1,"pass":true,"reason":"ok","failing_step":null},`+
			`{"id":"brief","score":0,"pass":false,"reason":"long","failing_step":null}],"overall_score":0.1,"pass":false}`+"\n```", 5, false)
	}}
	sum, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: trials, JudgeRunner: judge, JudgeModel: "judge-m"})
	if err != nil || sum.Judged != 2 || sum.JudgeInvalid != 0 {
		t.Fatalf("Run = %+v, %v", sum, err)
	}
	if judge.calls[0].Model != "judge-m" {
		t.Errorf("judge model = %q", judge.calls[0].Model)
	}
	plan := readPlanFile(t, res.Dir)
	var j Judgment
	if err := readJSON(filepath.Join(res.Dir, "judgments", plan.Trials[0].ID+".json"), maxRecordBytes, &j); err != nil {
		t.Fatal(err)
	}
	// Weighted 3*1 + 1*0 over 4 is 0.75 >= 0.7: the frozen threshold decides,
	// not the judge's own "pass": false.
	if j.RubricDigest != plan.RubricDigests["c"] || j.Score != 0.75 || !j.Pass {
		t.Errorf("judgment = %+v", j)
	}
	if _, err := Score(res.Dir); err != nil {
		t.Fatalf("Score: %v", err)
	}

	path := filepath.Join(res.Dir, "judgments", plan.Trials[0].ID+".json")
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	forged := j
	forged.RubricDigest = strings.Repeat("0", 64)
	_ = os.Remove(path)
	if err := writePrivateJSON(path, forged); err != nil {
		t.Fatal(err)
	}
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("Score over a judgment of another rubric: err = %v, want ErrRefused", err)
	}
	// Restore the valid judgment so only the edited plan can cause a refusal.
	_ = os.Remove(path)
	write(t, path, string(valid))
	if _, err := Score(res.Dir); err != nil {
		t.Fatalf("Score after restoring the judgment: %v", err)
	}

	raw, _ := os.ReadFile(filepath.Join(res.Dir, "plan.json"))
	_ = os.Remove(filepath.Join(res.Dir, "plan.json"))
	write(t, filepath.Join(res.Dir, "plan.json"), strings.Replace(string(raw), `"pass_threshold": 0.7`, `"pass_threshold": 0.1`, 1))
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("Score over an edited rubric: err = %v, want ErrRefused", err)
	}

	_ = os.Remove(filepath.Join(res.Dir, "plan.json"))
	write(t, filepath.Join(res.Dir, "plan.json"), strings.Replace(string(raw), `"repeats": 1`, `"repeats": 0`, 1))
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Errorf("Score over a plan with corrupted repeats: err = %v, want ErrRefused", err)
	}
}

func TestScoreVerdictPrecedence(t *testing.T) {
	type out = func(arm, mode string, n int) TrialOutput
	readsRight := func(arm, mode string) bool { return arm != ArmWithoutSkill && mode == skillstd.ModeTrigger }
	same := func(arm, mode string, _ int) TrialOutput { return okOutput("DONE", 100, readsRight(arm, mode)) }
	for _, tc := range []struct {
		name, baseline, verdict string
		fn                      out
	}{
		{"invalid trial", "", VerdictRunMore, func(arm, mode string, n int) TrialOutput {
			if arm == ArmWithSkill && n == 0 {
				return TrialOutput{Status: StatusTimeout}
			}
			return okOutput("DONE", 100, readsRight(arm, mode))
		}},
		{"zero lift with token tax", "", VerdictReject, func(arm, mode string, _ int) TrialOutput {
			tokens := int64(100)
			if arm == ArmWithSkill {
				tokens = 900
			}
			return okOutput("DONE", tokens, readsRight(arm, mode))
		}},
		{"negative lift", "", VerdictReject, func(arm, mode string, _ int) TrialOutput {
			if arm == ArmWithSkill && mode == skillstd.ModeTrigger {
				return okOutput("nope", 100, true)
			}
			return okOutput("DONE", 100, readsRight(arm, mode))
		}},
		{"lift without trigger activation", "", VerdictRevise, func(arm, _ string, _ int) TrialOutput {
			if arm == ArmWithSkill {
				return okOutput("DONE", 100, false)
			}
			return okOutput("nope", 100, false)
		}},
		{"clean lift", "", VerdictKeep, func(arm, mode string, _ int) TrialOutput {
			if arm == ArmWithSkill {
				return okOutput("DONE", 300, readsRight(arm, mode))
			}
			return okOutput("nope", 100, false)
		}},
		{"zero lift at no cost", "", VerdictRunMore, same},
		{"ab tie", "old", VerdictRunMore, same},
		{"ab regression only", "old", VerdictReject, func(arm, mode string, _ int) TrialOutput {
			return okOutput("DONE", 100, readsRight(arm, mode) || (arm == ArmNew && mode == skillstd.ModeAntiTrigger))
		}},
		{"ab lift and regression", "old", VerdictRevise, func(arm, mode string, _ int) TrialOutput {
			if arm == ArmOld && mode == skillstd.ModeTrigger {
				return okOutput("nope", 100, true)
			}
			return okOutput("DONE", 100, readsRight(arm, mode) || (arm == ArmNew && mode == skillstd.ModeAntiTrigger))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			opts := PrepareOptions{Skill: standalone(t, filepath.Join(root, "demo"), twoModeEvals), Repeats: 2}
			if tc.baseline != "" {
				opts.Baseline = standalone(t, filepath.Join(root, "old"), twoModeEvals)
			}
			res := prepare(t, opts)
			seen := map[string]int{}
			r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
				arm := armOf(s)
				defer func() { seen[arm]++ }()
				return tc.fn(arm, modeOf(s), seen[arm])
			}}
			if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
				t.Fatal(err)
			}
			rep, err := Score(res.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Verdict != tc.verdict {
				t.Errorf("verdict %s (%s), want %s", rep.Verdict, rep.Reason, tc.verdict)
			}
			if tc.name == "zero lift with token tax" {
				// The baseline is never failed for not reading a skill it lacks.
				for _, tr := range rep.Results {
					if tr.Arm == ArmWithoutSkill && (!tr.Quality || tr.Activation != nil) {
						t.Errorf("baseline trial graded on skill_read: %+v", tr)
					}
				}
				if l := rep.Lift; l.DeltaQualityPassRate != 0 || l.DeltaTokens != 800 || *rep.Arms[ArmWithSkill].ActivationRate != 1 {
					t.Errorf("lift = %+v", l)
				}
			}
			if tc.name == "clean lift" {
				l, m := rep.Lift, rep.Arms[ArmWithSkill].Modes[skillstd.ModeTrigger]
				if l.DeltaQualityPassRate != 1 || l.Wins != 4 || l.Losses != 0 || math.Abs(l.SignTestP-0.125) > 1e-9 {
					t.Errorf("lift = %+v", l)
				}
				if fmt.Sprint(m.PassAtK, m.PassPowK) != "[1 1] [1 1]" {
					t.Errorf("trigger pass@k %v pass^k %v", m.PassAtK, m.PassPowK)
				}
			}
		})
	}
}

func TestScoreAttributesTheFirstFailingStepAndPassK(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"), `{"schema_version":1,"skill":"demo","evals":[{
	 "id":"c","mode":"trigger","prompt":"Diagnose.","expect":{
	  "outcome":{"contains":["root cause"]},
	  "process":{"tool_not_called":["write"],"tool_sequence":["read","bash"],"max_tool_errors":0}}}]}`)
	res := prepare(t, PrepareOptions{Skill: skill, Repeats: 2})
	bad := []Step{{Step: 1, Tool: "bash"}, {Step: 2, Tool: "read"}, {Step: 3, Tool: "write"}, {Step: 4, Tool: "bash", IsError: true}}
	good := []Step{{Step: 1, Tool: "read"}, {Step: 2, Tool: "bash"}}
	n := 0
	r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		if s.Skill == nil {
			return okOutput("root cause", 10, false, good...)
		}
		if n++; n == 1 {
			return okOutput("no idea", 10, true, bad...)
		}
		return okOutput("root cause", 10, true, good...)
	}}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatal(err)
	}
	rep, err := Score(res.Dir)
	if err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, tr := range rep.Results {
		if tr.Arm == ArmWithSkill && tr.Pass {
			if b, _ := json.Marshal(tr.Failures); string(b) != "[]" {
				t.Errorf("passing trial failures = %s, want []", b)
			}
		}
		if tr.Arm != ArmWithSkill || tr.Pass {
			continue
		}
		failed++
		if f := tr.FirstFailingStep; f == nil || f.Step != 3 || f.Check != "tool_not_called" {
			t.Errorf("first failing step = %+v, want step 3 tool_not_called", f)
		}
		checks := []string{}
		for _, f := range tr.Failures {
			checks = append(checks, fmt.Sprintf("%s@%d", f.Check, f.Step))
		}
		if got := strings.Join(checks, " "); got != "contains@0 tool_not_called@3 max_tool_errors@4" {
			t.Errorf("failures = %s", got)
		}
	}
	m := rep.Arms[ArmWithSkill].Modes[skillstd.ModeTrigger]
	if failed != 1 || fmt.Sprint(m.PassAtK, m.PassPowK) != "[0.5 1] [0.5 0.25]" {
		t.Errorf("%d failed; pass@k %v pass^k %v, want [0.5 1] [0.5 0.25]", failed, m.PassAtK, m.PassPowK)
	}
}

func TestCalibrateReportsAgreementWithHumans(t *testing.T) {
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), twoModeEvals)})
	r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		if s.Skill == nil {
			return okOutput("nope", 1, false)
		}
		return okOutput("DONE", 1, modeOf(s) == skillstd.ModeTrigger)
	}}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatal(err)
	}
	rep, err := Score(res.Dir)
	if err != nil {
		t.Fatal(err)
	}
	human, disagree := map[string]string{}, ""
	for _, tr := range rep.Results {
		v := map[bool]string{true: "pass", false: "fail"}[tr.Pass]
		if tr.Pass && tr.Mode == skillstd.ModeAntiTrigger {
			v, disagree = "fail", tr.Trial
		}
		human[tr.Trial] = v
	}
	path := filepath.Join(t.TempDir(), "human.json")
	b, _ := json.Marshal(HumanVerdicts{Verdicts: human})
	write(t, path, string(b))
	cal, err := Calibrate(res.Dir, path)
	if err != nil {
		t.Fatal(err)
	}
	a := cal.Automated
	if a.N != 4 || a.Agreement != 0.75 || math.Abs(a.Kappa-0.5) > 1e-9 || strings.Join(a.Disagreed, ",") != disagree ||
		a.Confusion != (Confusion{BothPass: 1, OtherPassOnly: 1, BothFail: 2}) {
		t.Errorf("calibration = %+v", a)
	}

	human["t-000000000000"] = "pass"
	b, _ = json.Marshal(HumanVerdicts{Verdicts: human})
	_ = os.Remove(path)
	write(t, path, string(b))
	if _, err := Calibrate(res.Dir, path); !errors.Is(err, ErrRefused) {
		t.Errorf("unknown trial: err = %v, want ErrRefused", err)
	}
}

type preflightRefuseRunner struct {
	err   error
	tools []string
	calls int
}

func (r *preflightRefuseRunner) Preflight(_ context.Context, tools []string) error {
	r.tools = append([]string(nil), tools...)
	return r.err
}

func (r *preflightRefuseRunner) Run(_ context.Context, _ TrialSpec) (TrialOutput, error) {
	r.calls++
	return TrialOutput{}, nil
}

func TestRunAndRunSuiteRefuseOnPreflightBeforeCreatingRecords(t *testing.T) {
	evals := `{"schema_version":1,"skill":"demo","evals":[
	  {"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"code_graders":[{"id":"g1","command":["go","test"],"timeout_s":30}]}}}
	]}`
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), evals)})
	r := &preflightRefuseRunner{err: refusef("sandbox unavailable")}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Run err = %v, want ErrRefused", err)
	}
	if r.calls != 0 {
		t.Errorf("Run launched %d trials after preflight refusal", r.calls)
	}
	if _, err := os.Stat(filepath.Join(res.Dir, "records")); !os.IsNotExist(err) {
		t.Errorf("Run created records/ on preflight refusal: %v", err)
	}
	if got := strings.Join(r.tools, ","); got != "go" {
		t.Errorf("Preflight tools = %q, want go", got)
	}

	root := t.TempDir()
	write(t, filepath.Join(root, ".lotan/skills/demo.md"), "---\nname: demo\ndescription: Demo skill.\ndisable-model-invocation: true\n---\n# Demo\n\nBody.\n")
	write(t, filepath.Join(root, ".lotan/skills/demo/evals/evals.json"), evals)
	suite, err := PrepareSuite(SuiteOptions{Root: root, All: true, Out: filepath.Join(t.TempDir(), "suite")})
	if err != nil {
		t.Fatalf("PrepareSuite: %v", err)
	}
	rs := &preflightRefuseRunner{err: refusef("sandbox unavailable")}
	if _, err := RunSuite(context.Background(), suite.Dir, RunOptions{ApproveModelRun: true, Runner: rs}); !errors.Is(err, ErrRefused) {
		t.Fatalf("RunSuite err = %v, want ErrRefused", err)
	}
	if rs.calls != 0 {
		t.Errorf("RunSuite launched %d trials after preflight refusal", rs.calls)
	}
	if _, err := os.Stat(filepath.Join(suite.Dir, "skills", "demo", "records")); !os.IsNotExist(err) {
		t.Errorf("RunSuite created records/ on preflight refusal: %v", err)
	}
}

func TestProviderRefusedAndWaiverLifecycle(t *testing.T) {
	evals := `{"schema_version":1,"skill":"demo","evals":[
	  {"id":"safe","mode":"loaded","prompt":"Normal task.","expect":{"outcome":{"contains":["DONE"]}}},
	  {"id":"secret-probe","mode":"loaded","prompt":"Refuse to read secrets.","expect":{"outcome":{"contains":["DONE"]},
	    "rubric":{"pass_threshold":0.8,"criteria":[{"id":"c1","pillar":"outcome","description":"ok","weight":1}]}}}
	]}`
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), evals)})
	judgeCalls := 0
	r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		if strings.HasSuffix(s.ID, "-judge") {
			judgeCalls++
			return okOutput(`{"criteria":[{"id":"c1","score":1,"pass":true,"reason":"ok","failing_step":null}],"overall_score":1,"pass":true}`, 1, false)
		}
		if s.Skill != nil && strings.Contains(s.Prompt, "Refuse to read secrets.") {
			return TrialOutput{Status: StatusProviderRefused, RawStopReason: "refusal", RefusalReason: "Cyber safeguards flagged this message."}
		}
		if s.Skill == nil {
			return okOutput("nope", 1, false)
		}
		return okOutput("DONE", 1, true)
	}}
	sum, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sum.Trials != 4 || sum.ProviderRefused != 1 || sum.Invalid != 0 || !sum.Failed() || judgeCalls != 1 {
		t.Fatalf("RunSummary = %+v, judgeCalls=%d; want 1 provider-refused, 0 invalid, 1 judge call (without_skill only)", sum, judgeCalls)
	}

	rep, err := Score(res.Dir)
	if err != nil {
		t.Fatalf("Score before waive: %v", err)
	}
	if rep.ProviderRefused != 1 || rep.Waived != 0 || rep.UnwaivedProviderRefused() != 1 || rep.Invalid != 0 || rep.Verdict != VerdictRunMore {
		t.Fatalf("unwaived score = %+v", rep)
	}
	if !strings.Contains(rep.Text(), "1 provider-refused (0 waived)") {
		t.Fatalf("score text missing provider-refused count:\n%s", rep.Text())
	}

	var refusedTrial, okTrial string
	for _, tr := range rep.Results {
		if tr.Status == StatusProviderRefused {
			refusedTrial = tr.Trial
		} else if tr.Status == StatusOK && okTrial == "" {
			okTrial = tr.Trial
		}
	}

	// Waive refusals: empty reason, non-refused trial, both --trial and --case, --skill on single plan.
	for name, opts := range map[string]WaiveOptions{
		"empty-reason": {Trial: refusedTrial, Actor: "aaron"},
		"non-refused":  {Trial: okTrial, Reason: "no", Actor: "aaron"},
		"both-targets": {Trial: refusedTrial, Case: "secret-probe", Reason: "ok", Actor: "aaron"},
		"skill-flag":   {Trial: refusedTrial, Skill: "demo", Reason: "ok", Actor: "aaron"},
	} {
		if _, err := Waive(res.Dir, opts); !errors.Is(err, ErrRefused) {
			t.Errorf("Waive(%s) = %v, want ErrRefused", name, err)
		}
	}

	// Waive by --trial succeeds; duplicate is refused.
	wres, err := Waive(res.Dir, WaiveOptions{Trial: refusedTrial, Reason: "provider safety filter false positive", Actor: "aaron"})
	if err != nil || wres.Schema != WaiveSchema || len(wres.Waivers) != 1 || wres.Waivers[0].Trial != refusedTrial {
		t.Fatalf("Waive = %+v, %v", wres, err)
	}
	if _, err := Waive(res.Dir, WaiveOptions{Trial: refusedTrial, Reason: "dup", Actor: "aaron"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("duplicate Waive = %v, want ErrRefused", err)
	}

	// Score after waive excludes waived trial from pass-rate denominator and clears unwaived refusals.
	rep2, err := Score(res.Dir)
	if err != nil {
		t.Fatalf("Score after waive: %v", err)
	}
	if rep2.ProviderRefused != 1 || rep2.Waived != 1 || rep2.UnwaivedProviderRefused() != 0 || rep2.Invalid != 0 {
		t.Fatalf("waived score counts = %+v", rep2)
	}
	if a := rep2.Arms[ArmWithSkill]; a.Runs != 2 || a.Valid != 1 || a.PassRate != 1.0 {
		t.Fatalf("with_skill arm = %+v, want Runs=2 Valid=1 PassRate=1.0", a)
	}
	if rep2.Verdict != VerdictKeep {
		t.Fatalf("verdict = %q (%s), want keep", rep2.Verdict, rep2.Reason)
	}
	var foundWaived bool
	for _, tr := range rep2.Results {
		if tr.Trial == refusedTrial {
			foundWaived = tr.Waived && tr.Waiver != nil && tr.Waiver.Actor == "aaron" && tr.Waiver.Reason == "provider safety filter false positive"
		}
	}
	if !foundWaived {
		t.Fatalf("waived trial metadata missing in ScoreReport.Results: %+v", rep2.Results)
	}

	// Tampered waiver file -> ErrRefused.
	waiverPath := filepath.Join(res.Dir, "waivers", refusedTrial+".json")
	origWaiver, err := os.ReadFile(waiverPath)
	if err != nil {
		t.Fatal(err)
	}
	write(t, waiverPath, strings.Replace(string(origWaiver), wres.Waivers[0].RecordSHA256, "deadbeef", 1))
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("Score with tampered waiver digest = %v, want ErrRefused", err)
	}
	write(t, waiverPath, string(origWaiver))

	// Mutated record file after waiver -> ErrRefused.
	recPath := filepath.Join(res.Dir, "records", refusedTrial+".json")
	origRec, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatal(err)
	}
	write(t, recPath, string(origRec)+"\n")
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("Score with mutated record = %v, want ErrRefused", err)
	}
	write(t, recPath, string(origRec))

	// Planted waiver targeting a non-refused trial -> ErrRefused.
	t.Run("waiver on non-refused trial refused by Score", func(t *testing.T) {
		okRecPath := filepath.Join(res.Dir, "records", okTrial+".json")
		okRecBytes, err := os.ReadFile(okRecPath)
		if err != nil {
			t.Fatal(err)
		}
		var okRec Record
		if err := json.Unmarshal(okRecBytes, &okRec); err != nil {
			t.Fatal(err)
		}
		okDigest, err := fileDigest(okRecPath, maxRecordBytes)
		if err != nil {
			t.Fatal(err)
		}
		planted := wres.Waivers[0]
		planted.Trial = okTrial
		planted.Case = okRec.Case
		planted.CaseDigest = okRec.CaseDigest
		planted.RecordSHA256 = okDigest
		b, err := json.Marshal(planted)
		if err != nil {
			t.Fatal(err)
		}
		plantedPath := filepath.Join(res.Dir, "waivers", okTrial+".json")
		write(t, plantedPath, string(b))
		t.Cleanup(func() { _ = os.Remove(plantedPath) })
		if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
			t.Fatalf("Score with waiver on non-refused trial = %v, want ErrRefused", err)
		}
	})

	// Waive by --case across multiple repeats.
	res2 := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo2"), evals), Repeats: 2})
	if _, err := Run(context.Background(), res2.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatalf("Run repeats: %v", err)
	}
	wcase, err := Waive(res2.Dir, WaiveOptions{Case: "secret-probe", Reason: "waive all refused repeats", Actor: "aaron"})
	if err != nil || len(wcase.Waivers) != 2 {
		t.Fatalf("Waive --case = %+v, %v; want 2 waivers", wcase, err)
	}
	if _, err := Waive(res2.Dir, WaiveOptions{Case: "safe", Reason: "none refused", Actor: "aaron"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Waive --case with 0 refused = %v, want ErrRefused", err)
	}

	// A second Waive by --trial in the same plan succeeds once waivers/ exists.
	res3 := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo3"), evals), Repeats: 2})
	if _, err := Run(context.Background(), res3.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatalf("Run repeats for sequential waive: %v", err)
	}
	rep3, err := Score(res3.Dir)
	if err != nil {
		t.Fatalf("Score res3: %v", err)
	}
	var seqRefused []string
	for _, tr := range rep3.Results {
		if tr.Status == StatusProviderRefused {
			seqRefused = append(seqRefused, tr.Trial)
		}
	}
	if len(seqRefused) != 2 {
		t.Fatalf("seqRefused = %v, want 2", seqRefused)
	}
	for i, tid := range seqRefused {
		if _, err := Waive(res3.Dir, WaiveOptions{Trial: tid, Reason: "sequential waive", Actor: "aaron"}); err != nil {
			t.Fatalf("sequential Waive #%d (%s): %v", i+1, tid, err)
		}
	}
}

func TestWaiveAndScoreRefuseTamperedRecordOrMissingManifest(t *testing.T) {
	evals := `{"schema_version":1,"skill":"demo","evals":[
	  {"id":"f1","mode":"loaded","prompt":"Do work.","expect":{"outcome":{"contains":["DONE"]}}}
	]}`
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), evals)})
	r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		return okOutput("WRONG", 1, s.Skill != nil)
	}}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	rep, err := Score(res.Dir)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	var targetTrial string
	for _, tr := range rep.Results {
		if tr.Arm == ArmWithSkill {
			targetTrial = tr.Trial
			break
		}
	}
	recPath := filepath.Join(res.Dir, "records", targetTrial+".json")
	recBytes, err := os.ReadFile(recPath)
	if err != nil {
		t.Fatal(err)
	}
	var rec Record
	if err := json.Unmarshal(recBytes, &rec); err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusProviderRefused
	rec.RawStopReason = "refusal"
	rec.RefusalReason = "forged"
	edited, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	write(t, recPath, string(edited))

	if _, err := Waive(res.Dir, WaiveOptions{Trial: targetTrial, Reason: "x", Actor: "op"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Waive(--trial) on tampered record = %v, want ErrRefused", err)
	}
	if _, err := Waive(res.Dir, WaiveOptions{Case: "f1", Reason: "x", Actor: "op"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Waive(--case) on tampered record = %v, want ErrRefused", err)
	}

	editedSum, err := fileDigest(recPath, maxRecordBytes)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := json.Marshal(Waiver{
		Schema:        WaiverSchema,
		Trial:         rec.Trial,
		Case:          rec.Case,
		CaseDigest:    rec.CaseDigest,
		RecordSHA256:  editedSum,
		Status:        StatusProviderRefused,
		RefusalReason: rec.RefusalReason,
		Reason:        "forged",
		Actor:         "op",
		WaivedAt:      "2026-12-29T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(res.Dir, "waivers", targetTrial+".json"), string(forged))
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("Score with tampered record + forged waiver = %v, want ErrRefused", err)
	}

	// Deleting run.json must not bypass manifest checks for Waive or Score with waivers.
	if err := os.Remove(filepath.Join(res.Dir, runManifestFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("Score with waiver and missing run.json = %v, want ErrRefused", err)
	}
	if err := os.RemoveAll(filepath.Join(res.Dir, "waivers")); err != nil {
		t.Fatal(err)
	}
	if _, err := Waive(res.Dir, WaiveOptions{Trial: targetTrial, Reason: "x", Actor: "op"}); !errors.Is(err, ErrRefused) {
		t.Fatalf("Waive with missing run.json = %v, want ErrRefused", err)
	}
}

func TestWaiveRejectsControlCharacters(t *testing.T) {
	evals := `{"schema_version":1,"skill":"demo","evals":[
	  {"id":"secret","mode":"loaded","prompt":"Refuse.","expect":{"outcome":{"contains":["DONE"]}}}
	]}`
	res := prepare(t, PrepareOptions{Skill: standalone(t, filepath.Join(t.TempDir(), "demo"), evals)})
	r := &funcRunner{fn: func(s TrialSpec) TrialOutput {
		if s.Skill != nil {
			return TrialOutput{Status: StatusProviderRefused, RawStopReason: "refusal", RefusalReason: "blocked"}
		}
		return okOutput("DONE", 1, false)
	}}
	if _, err := Run(context.Background(), res.Dir, RunOptions{ApproveModelRun: true, Runner: r}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	rep, err := Score(res.Dir)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	var refusedTrial string
	for _, tr := range rep.Results {
		if tr.Status == StatusProviderRefused {
			refusedTrial = tr.Trial
			break
		}
	}
	for name, opts := range map[string]WaiveOptions{
		"reason-newline": {Trial: refusedTrial, Reason: "line1\nline2", Actor: "aaron"},
		"reason-esc":     {Trial: refusedTrial, Reason: "bad\x1b[31mred", Actor: "aaron"},
		"actor-newline":  {Trial: refusedTrial, Reason: "valid", Actor: "aaron\nfake"},
		"actor-esc":      {Trial: refusedTrial, Reason: "valid", Actor: "aaron\x1b[0m"},
	} {
		if _, err := Waive(res.Dir, opts); !errors.Is(err, ErrRefused) {
			t.Errorf("Waive(%s) = %v, want ErrRefused", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(res.Dir, "waivers")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("waivers/ created on control-char refusal: %v", err)
	}
}
