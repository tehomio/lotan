package contexteval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/evalcore"
)

// fakeRunner is an in-process evalcore.Runner, so no test starts a model. It
// answers from the context files a trial's work directory would be seeded with
// ("REPLY: <text>" in any of them is the answer, "no idea" otherwise) and
// charges input tokens for their size, so a context file costs what it
// weighs. A judge prompt is answered with a passing grade of every rubric
// criterion. It logs every spec it ran.
type fakeRunner struct {
	mu    sync.Mutex
	calls []fakeCall
}

// fakeCall is one logged run: the spec, the content of every fixture and of
// the appended system prompt at the time of the run.
type fakeCall struct {
	Spec     evalcore.TrialSpec
	Prompt   string
	Seeded   map[string]string
	Judge    bool
	ReplyWas string
}

var replyRE = regexp.MustCompile(`REPLY: ([^\n]+)`)

func (f *fakeRunner) Run(_ context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	call := fakeCall{Spec: spec, Seeded: map[string]string{}, Judge: strings.HasPrefix(spec.Prompt, "You are a blinded evaluation judge")}
	bytes := 0
	reply := "no idea"
	read := func(src string) (string, error) {
		b, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		bytes += len(b)
		if m := replyRE.FindStringSubmatch(string(b)); m != nil {
			reply = m[1]
		}
		return string(b), nil
	}
	if spec.AppendSystemPromptFile != "" {
		p, err := read(spec.AppendSystemPromptFile)
		if err != nil {
			return evalcore.TrialOutput{}, err
		}
		call.Prompt = p
	}
	for _, fx := range spec.Fixtures {
		if filepath.Ext(fx.Rel) != ".md" {
			b, err := os.ReadFile(fx.Src)
			if err != nil {
				return evalcore.TrialOutput{}, err
			}
			call.Seeded[fx.Rel] = string(b)
			continue
		}
		b, err := read(fx.Src)
		if err != nil {
			return evalcore.TrialOutput{}, err
		}
		call.Seeded[fx.Rel] = b
	}
	if call.Judge {
		reply = judgeAllPass(spec.Prompt)
	}
	call.ReplyWas = reply
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	zero := 0
	input := int64(100 + bytes)
	return evalcore.TrialOutput{Status: evalcore.StatusOK, ExitCode: &zero, FinalText: reply, WallMS: 10, Turns: 1, Settled: true,
		Usage: evalcore.Usage{Input: input, Output: 10, TotalTokens: input + 10}}, nil
}

// trials returns the logged non-judge runs.
func (f *fakeRunner) trials() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if !c.Judge {
			out = append(out, c)
		}
	}
	return out
}

// judges returns the logged judge runs.
func (f *fakeRunner) judges() []fakeCall {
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
