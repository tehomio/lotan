package evalcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake pi (and as the isolated subreaper
// harness): a wrapper script re-execs it with EVALCORE_FAKE_PI set, since
// PiRunner hands pi only a minimal environment.
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("EVALCORE_FAKE_PI") != "":
		os.Exit(fakePiMain())
	case os.Getenv("EVALCORE_SLEEPER") != "":
		time.Sleep(time.Hour)
		os.Exit(0)
	case os.Getenv("EVALCORE_SUBREAPER_HARNESS") == "parallel":
		os.Exit(parallelSubreaperHarness())
	case os.Getenv("EVALCORE_SUBREAPER_HARNESS") != "":
		os.Exit(subreaperHarness())
	}
	os.Exit(m.Run())
}

// fakePiMain answers with one assistant message holding its argv and env
// ("echo"), or detaches a sleeping grandchild and hangs ("detach:<pidfile>").
func fakePiMain() int {
	mode := os.Getenv("EVALCORE_FAKE_MODE")
	if pidfile, ok := strings.CutPrefix(mode, "detach:"); ok {
		child := exec.Command(os.Args[0])
		child.Env = []string{"EVALCORE_SLEEPER=1"}
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			return 9
		}
		_ = os.WriteFile(pidfile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		time.Sleep(time.Hour)
		return 0
	}
	if mode == "slow" {
		time.Sleep(time.Second)
	}
	if mode == "cost" {
		for _, usage := range []string{
			`{"input":100,"output":20,"totalTokens":120,"cost":{"input":0.1,"output":0.15,"total":0.25}}`,
			`{"input":50,"output":10,"totalTokens":60,"cost":{"input":0.05,"output":0.05,"cacheRead":0.01,"cacheWrite":0.04,"total":0}}`,
		} {
			fmt.Printf(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","provider":"acme","model":"m-1","usage":%s,"content":[{"type":"text","text":"done"}]}}`+"\n", usage)
		}
		return 0
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "EVALCORE_") {
			env = append(env, kv)
		}
	}
	dump, _ := json.Marshal(map[string]any{"args": os.Args[1:], "env": env})
	msg, _ := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": string(dump)}}}})
	fmt.Println(string(msg))
	return 0
}

// fakePi writes a pi wrapper script running the fake in mode.
func fakePi(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	script := fmt.Sprintf("#!/bin/sh\nexport EVALCORE_FAKE_PI=1 EVALCORE_FAKE_MODE='%s'\nexec '%s' \"$@\"\n", mode, exe)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

type piDump struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

func runEcho(t *testing.T, r *PiRunner, spec TrialSpec) piDump {
	t.Helper()
	out, err := r.Run(context.Background(), spec)
	if err != nil || out.Status != StatusOK {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	var d piDump
	if err := json.Unmarshal([]byte(out.FinalText), &d); err != nil {
		t.Fatalf("final text %q: %v", out.FinalText, err)
	}
	return d
}

func TestPiRunnerPassesPromptToolAndThinkingFlags(t *testing.T) {
	const secret = "sk-test-0123456789abcdef"
	r := &PiRunner{Pi: fakePi(t, "echo"), Keys: map[string]string{"FAKE_API_KEY": secret}}

	// Unset, the argv is exactly the stock flags, the model and the prompt.
	plain := runEcho(t, r, TrialSpec{ID: "t", Prompt: "Do it.", Model: "prov/m"})
	want := strings.Join(append(append([]string(nil), PiFlags...), "--model", "prov/m", "--", "Do it."), " ")
	if got := strings.Join(plain.Args, " "); got != want {
		t.Errorf("argv without persona fields =\n%s\nwant\n%s", got, want)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "persona.md"), []byte("You are a reviewer.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	d := runEcho(t, r, TrialSpec{ID: "t", Prompt: "Do it.", AppendSystemPromptFile: "persona.md",
		ExcludeTools: []string{"edit", "write"}, Thinking: "high"})
	args := strings.Join(d.Args, " ")
	for _, w := range []string{"--append-system-prompt " + filepath.Join(dir, "persona.md"),
		"--exclude-tools edit,write", "--thinking high"} {
		if !strings.Contains(args, w) {
			t.Errorf("argv %q lacks %q", args, w)
		}
	}
	if !strings.HasSuffix(args, " -- Do it.") {
		t.Errorf("argv %q must end with the prompt after --", args)
	}
	for _, kv := range d.Env {
		if k, v, _ := strings.Cut(kv, "="); k == "FAKE_API_KEY" && v != "***" {
			t.Errorf("secret not masked in the output: %s", v)
		}
	}
}

func TestPiRunnerPutsFixtureShimsOnTheTrialPathOnly(t *testing.T) {
	shims := t.TempDir()
	if err := os.WriteFile(filepath.Join(shims, "gh"), []byte("#!/bin/sh\necho shim\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &PiRunner{Pi: fakePi(t, "echo")}
	grader := CodeGrader{ID: "path", Command: []string{"sh", "-c", `printf %s "$PATH"`}, TimeoutS: 10}
	out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p",
		Fixtures: []Fixture{{Rel: "scenario/bin", Src: shims}}, Graders: []CodeGrader{grader}})
	if err != nil || out.Status != StatusOK {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	var d piDump
	if err := json.Unmarshal([]byte(out.FinalText), &d); err != nil {
		t.Fatal(err)
	}
	var trialPath string
	for _, kv := range d.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			trialPath = v
		}
	}
	first, rest, _ := strings.Cut(trialPath, string(os.PathListSeparator))
	if !strings.HasSuffix(first, filepath.Join("work", "scenario", "bin")) || rest != os.Getenv("PATH") {
		t.Errorf("trial PATH = %q, want the fixture shim directory before the host PATH", trialPath)
	}
	if len(out.Graders) != 1 || out.Graders[0].Output != os.Getenv("PATH") {
		t.Errorf("grader PATH = %+v, want the host PATH without shims", out.Graders)
	}

	if err := os.WriteFile(filepath.Join(shims, "pi"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p", Fixtures: []Fixture{{Rel: "bin", Src: shims}}}); !errors.Is(err, ErrRefused) {
		t.Errorf("a shim directory holding pi: err = %v, want ErrRefused", err)
	}
}

func TestPiRunnerRecordsPiReportedCost(t *testing.T) {
	out, err := (&PiRunner{Pi: fakePi(t, "cost")}).Run(context.Background(), TrialSpec{ID: "t", Prompt: "p"})
	if err != nil || out.Status != StatusOK {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	// The first message reports a total; the second only its parts.
	if u := out.Usage; math.Abs(u.CostUSD-0.40) > 1e-9 || u.TotalTokens != 180 || u.Provider != "acme" || u.Model != "m-1" {
		t.Errorf("usage = %+v, want cost 0.40 over 180 tokens from acme/m-1", u)
	}
}

func TestPiRunnerRefusesAMissingSystemPromptFile(t *testing.T) {
	dir := t.TempDir()
	// A pi that does not exist: reaching exec would fail differently.
	r := &PiRunner{Pi: filepath.Join(dir, "no-pi")}
	for name, p := range map[string]string{"missing": filepath.Join(dir, "absent.md"), "directory": dir} {
		t.Run(name, func(t *testing.T) {
			_, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p", AppendSystemPromptFile: p})
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
		})
	}
}

// funcRunner records the specs it is asked to run.
type funcRunner struct {
	calls []TrialSpec
	reply string
}

func (f *funcRunner) Run(_ context.Context, s TrialSpec) (TrialOutput, error) {
	f.calls = append(f.calls, s)
	zero := 0
	return TrialOutput{Status: StatusOK, ExitCode: &zero, FinalText: f.reply, Usage: Usage{TotalTokens: 42, CostUSD: 0.01}}, nil
}

func TestJudgeSeesOnlyTheBlindRecord(t *testing.T) {
	rubric := Rubric{PassThreshold: 0.5, Criteria: []Criterion{{ID: "cause", Pillar: PillarOutcome, Description: "Names the cause.", Weight: 1}}}
	arm := TrialOutput{Status: StatusOK, FinalText: "The disk is full.", Error: "ARM-ERROR-TEXT",
		Trajectory:     []Step{{Step: 1, Turn: 1, Tool: "read", ArgsSummary: "log.txt"}},
		SkillFilesRead: []string{"ARM-PRIVATE-FILE.md"}, Graders: []GraderResult{{ID: "g", Output: "ARM-GRADER-OUTPUT"}},
		Events: []byte(`{"model":"ARM-MODEL","thinking":"xhigh"}`)}
	judge := &funcRunner{reply: `{"criteria":[{"id":"cause","score":1,"pass":true,"reason":"ok","failing_step":null}],"overall_score":1,"pass":true}`}

	req := BlindJudgeRequest("schema/v1", "t-1", "Why did the job fail?", rubric, RubricDigest(rubric), arm)
	j := Judge(context.Background(), judge, "judge-model", time.Minute, req)
	if j.Status != StatusOK || !j.Pass || j.Score != 1 || j.Schema != "schema/v1" {
		t.Fatalf("judgment = %+v", j)
	}
	if j.Usage == nil || j.Usage.TotalTokens != 42 || j.Usage.CostUSD != 0.01 {
		t.Errorf("judgment usage = %+v, want the judge run's own usage", j.Usage)
	}
	s := judge.calls[0]
	if s.Model != "judge-model" || s.Thinking != "" || s.Skill != nil || len(s.Catalog) > 0 ||
		s.AppendSystemPromptFile != "" || len(s.ExcludeTools) > 0 || len(s.Fixtures) > 0 {
		t.Errorf("judge spec carries arm settings: %+v", s)
	}
	for _, w := range []string{"Why did the job fail?", "Names the cause.", "The disk is full.", `"tool":"read"`} {
		if !strings.Contains(s.Prompt, w) {
			t.Errorf("judge prompt lacks %q", w)
		}
	}
	for _, leak := range []string{"ARM-ERROR-TEXT", "ARM-PRIVATE-FILE", "ARM-GRADER-OUTPUT", "ARM-MODEL", "xhigh"} {
		if strings.Contains(s.Prompt, leak) {
			t.Errorf("judge prompt leaks %q", leak)
		}
	}

	req.RubricDigest = "tampered"
	if j := Judge(context.Background(), judge, "judge-model", time.Minute, req); j.Status != StatusInvalid || len(judge.calls) != 1 {
		t.Errorf("a rubric off its frozen digest must not be judged: %+v", j)
	}
}

// subreaperHarness runs one detaching trial in a separate process, so the
// process-wide subreaper never touches the test binary's other children.
func subreaperHarness() int {
	r := &PiRunner{Pi: os.Getenv("EVALCORE_PI"), EnableSubreaper: os.Getenv("EVALCORE_SUBREAPER_HARNESS") == "on",
		TermGrace: 200 * time.Millisecond}
	out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p", Timeout: 2 * time.Second})
	if err != nil {
		fmt.Println("error", err)
		return 3
	}
	data, err := os.ReadFile(os.Getenv("EVALCORE_PIDFILE"))
	if err != nil {
		fmt.Println("error", err)
		return 3
	}
	pid, _ := strconv.Atoi(string(data))
	fmt.Println(out.Status, syscall.Kill(pid, 0) == nil, pid)
	return 0
}

// parallelSubreaperHarness runs a slow and a fast subreaper-enabled trial at
// once in a separate process and prints both statuses, slow first.
func parallelSubreaperHarness() int {
	run := func(pi string) string {
		r := &PiRunner{Pi: pi, EnableSubreaper: true, TermGrace: 200 * time.Millisecond}
		out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p", Timeout: 10 * time.Second})
		if err != nil {
			return "error"
		}
		return out.Status + "/" + out.InvalidReason
	}
	var slow string
	done := make(chan struct{})
	go func() {
		slow = run(os.Getenv("EVALCORE_PI_SLOW"))
		close(done)
	}()
	time.Sleep(200 * time.Millisecond) // the slow pi is live before the fast one finishes
	fast := run(os.Getenv("EVALCORE_PI"))
	<-done
	fmt.Println(slow, fast)
	return 0
}

func TestSubreaperDoesNotKillConcurrentTrials(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PR_SET_CHILD_SUBREAPER is Linux-only")
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "EVALCORE_SUBREAPER_HARNESS=parallel",
		"EVALCORE_PI="+fakePi(t, "echo"), "EVALCORE_PI_SLOW="+fakePi(t, "slow"))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("harness: %q, %v", out, err)
	}
	if got, want := strings.TrimSpace(string(out)), StatusOK+"/ "+StatusOK+"/"; got != want {
		t.Errorf("slow and fast trial statuses %q, want %q: a finishing trial's reap must not kill a live sibling", got, want)
	}
}

func TestSubreaperReapsDetachedDescendantsOnTimeout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("PR_SET_CHILD_SUBREAPER is Linux-only")
	}
	for _, tc := range []struct {
		subreaper string
		alive     string
	}{{"on", "false"}, {"off", "true"}} {
		t.Run("subreaper-"+tc.subreaper, func(t *testing.T) {
			pidfile := filepath.Join(t.TempDir(), "pid")
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), "EVALCORE_SUBREAPER_HARNESS="+tc.subreaper,
				"EVALCORE_PI="+fakePi(t, "detach:"+pidfile), "EVALCORE_PIDFILE="+pidfile)
			out, err := cmd.Output()
			f := strings.Fields(string(out))
			if len(f) == 3 {
				if pid, _ := strconv.Atoi(f[2]); pid > 0 {
					t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
				}
			}
			if err != nil || len(f) != 3 {
				t.Fatalf("harness: %q, %v", out, err)
			}
			if f[0] != StatusTimeout || f[1] != tc.alive {
				t.Errorf("status %s, detached child alive %s; want timeout, %s", f[0], f[1], tc.alive)
			}
		})
	}
}
