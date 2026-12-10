package bench_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/evalcore"
)

// fakeHarness is an in-process evalcore.HarnessRunner, so no test starts a
// model. A trial answers with every "REPLY: <text>" line found in what it was
// given (seeded fixtures, the appended system prompt, mounted skills), joined
// by spaces, or "no idea"; it is charged 100 input tokens plus the bytes it
// was given, so every mounted surface costs what it weighs, and reports cache
// reads. A mounted skill is read (a trajectory step names SKILL.md). A judge
// prompt is answered with a passing grade of every rubric criterion. Every
// call is logged.
type fakeHarness struct {
	mu    sync.Mutex
	calls []fakeCall
}

// fakeCall is one logged run: its spec and the content of every file it was
// given, keyed by the fixture-relative path ("persona" for the prompt).
type fakeCall struct {
	Spec  evalcore.TrialSpec
	Seen  map[string]string
	Judge bool
}

var replyRE = regexp.MustCompile(`REPLY: ([^\n]+)`)

func (f *fakeHarness) Name() string { return "fake" }

func (f *fakeHarness) Run(_ context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	call := fakeCall{Spec: spec, Seen: map[string]string{},
		Judge: strings.HasPrefix(spec.Prompt, "You are a blinded evaluation judge")}
	var replies []string
	size := 0
	see := func(key, src string) error {
		return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(src, path)
			call.Seen[filepath.ToSlash(filepath.Join(key, rel))] = string(b)
			size += len(b)
			for _, m := range replyRE.FindAllStringSubmatch(string(b), -1) {
				replies = append(replies, m[1])
			}
			return nil
		})
	}
	for _, fx := range spec.Fixtures {
		if err := see(fx.Rel, fx.Src); err != nil {
			return evalcore.TrialOutput{}, err
		}
	}
	if spec.AppendSystemPromptFile != "" {
		if err := see("persona", spec.AppendSystemPromptFile); err != nil {
			return evalcore.TrialOutput{}, err
		}
	}
	var steps []evalcore.Step
	for _, s := range spec.Catalog {
		if err := see("skills/"+s.Name, s.Dir); err != nil {
			return evalcore.TrialOutput{}, err
		}
		steps = append(steps, evalcore.Step{Step: len(steps) + 1, Turn: 1, Tool: "read", ArgsSummary: s.Name + "/SKILL.md"})
	}
	reply := "no idea"
	if len(replies) > 0 {
		reply = strings.Join(replies, " ")
	}
	if call.Judge {
		reply = judgeAllPass(spec.Prompt)
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	zero := 0
	input := int64(100 + size)
	ratio := 0.5
	return evalcore.TrialOutput{Status: evalcore.StatusOK, ExitCode: &zero, FinalText: reply, WallMS: 10, Turns: 1,
		Settled: true, Trajectory: steps,
		Usage: evalcore.Usage{Input: input, Output: 10, CacheRead: input, TotalTokens: 2*input + 10, CacheHitRatio: &ratio}}, nil
}

// trials returns the logged trial runs keyed by trial id.
func (f *fakeHarness) trials() map[string]fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]fakeCall{}
	for _, c := range f.calls {
		if !c.Judge {
			out[c.Spec.ID] = c
		}
	}
	return out
}

// judges returns the logged judge runs.
func (f *fakeHarness) judges() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.Judge {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeHarness) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// judgeAllPass passes every rubric criterion the judge prompt lists.
func judgeAllPass(prompt string) string {
	_, rest, _ := strings.Cut(prompt, "RUBRIC CRITERIA (pass threshold ")
	_, rest, _ = strings.Cut(rest, "\n")
	list, _, _ := strings.Cut(rest, "\n\nTRAJECTORY:")
	var criteria []struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(list), &criteria)
	grades := []map[string]any{}
	for _, c := range criteria {
		grades = append(grades, map[string]any{"id": c.ID, "score": 1, "pass": true, "reason": "ok", "failing_step": nil})
	}
	b, _ := json.Marshal(map[string]any{"criteria": grades, "overall_score": 1, "pass": true})
	return string(b)
}
