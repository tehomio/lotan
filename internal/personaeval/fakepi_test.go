package personaeval

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The test binary doubles as a fake pi: a wrapper script re-execs it with
// PERSONAEVAL_FAKE_PI set, since PiRunner hands pi only a minimal
// environment. The fake logs every invocation and answers from directives in
// its appended system prompt and task prompt:
//
//	fake[<keyword>] tool <name>   call tool <name> when the prompt holds <keyword>
//	fake[<keyword>] reply <text>  answer <text> (replies join with a space)
//
// with "DONE" as the default answer. Input tokens grow with the system
// prompt and output tokens with the thinking level, so a persona costs
// context and a higher thinking level costs output. A judge prompt is
// answered with a passing grade of every rubric criterion.
func TestMain(m *testing.M) {
	if os.Getenv("PERSONAEVAL_FAKE_PI") != "" {
		os.Exit(fakePiMain())
	}
	os.Exit(m.Run())
}

// invocation is one logged fake pi call.
type invocation struct {
	Args     []string `json:"args"`
	SysPath  string   `json:"sys_path"`
	Sys      string   `json:"sys"`
	Prompt   string   `json:"prompt"`
	Model    string   `json:"model"`
	Thinking string   `json:"thinking"`
	Exclude  string   `json:"exclude"`
	Judge    bool     `json:"judge"`
}

var directiveRE = regexp.MustCompile(`fake\[([^\]]*)\] (tool|reply) ([^\n]+)`)

func fakePiMain() int {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("0.0.0-test")
		return 0
	}
	inv := invocation{Args: os.Args[1:]}
	for i := 0; i < len(inv.Args); i++ {
		a := inv.Args[i]
		if a == "--" && i+1 < len(inv.Args) {
			inv.Prompt = inv.Args[i+1]
			break
		}
		if i+1 >= len(inv.Args) {
			continue
		}
		switch a {
		case "--append-system-prompt":
			inv.SysPath = inv.Args[i+1]
		case "--model":
			inv.Model = inv.Args[i+1]
		case "--thinking":
			inv.Thinking = inv.Args[i+1]
		case "--exclude-tools":
			inv.Exclude = inv.Args[i+1]
		}
	}
	if inv.SysPath != "" {
		if !filepath.IsAbs(inv.SysPath) {
			fmt.Fprintln(os.Stderr, "system prompt path is not absolute")
			return 3
		}
		b, err := os.ReadFile(inv.SysPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 3
		}
		inv.Sys = string(b)
	}
	inv.Judge = strings.HasPrefix(inv.Prompt, "You are a blinded evaluation judge")
	if f, err := os.OpenFile(os.Getenv("PERSONAEVAL_FAKE_LOG"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
		b, _ := json.Marshal(inv)
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	emit := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
	}
	reply, tools := "DONE", []string(nil)
	if inv.Judge {
		reply = judgeReply(inv.Prompt)
	} else {
		var replies []string
		for _, m := range directiveRE.FindAllStringSubmatch(inv.Sys+"\n"+inv.Prompt, -1) {
			if !strings.Contains(inv.Prompt, m[1]) {
				continue
			}
			if m[2] == "tool" {
				tools = append(tools, m[3])
			} else {
				replies = append(replies, m[3])
			}
		}
		if len(replies) > 0 {
			reply = strings.Join(replies, " ")
		}
	}
	for i, tool := range tools {
		id := fmt.Sprintf("c%d", i)
		emit(map[string]any{"type": "tool_execution_start", "toolCallId": id, "toolName": tool, "args": map[string]any{"path": "fixtures/in.txt"}})
		emit(map[string]any{"type": "tool_execution_end", "toolCallId": id, "toolName": tool, "result": map[string]any{"content": []any{}}, "isError": false})
	}
	input := 100 + len(inv.Sys)
	output := 10 + 50*thinkingRank(inv.Thinking)
	emit(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": reply}},
		"usage": map[string]any{"input": input, "output": output, "cacheRead": 0, "cacheWrite": 0, "totalTokens": input + output}}})
	emit(map[string]any{"type": "agent_settled"})
	return 0
}

// judgeReply passes every rubric criterion the judge prompt lists.
func judgeReply(prompt string) string {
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

// fakePi writes a pi wrapper script running the fake and returns it with the
// path of its invocation log.
func fakePi(t *testing.T) (pi, log string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pi, log = filepath.Join(dir, "pi"), filepath.Join(dir, "calls.jsonl")
	script := fmt.Sprintf("#!/bin/sh\nexport PERSONAEVAL_FAKE_PI=1 PERSONAEVAL_FAKE_LOG='%s'\nexec '%s' \"$@\"\n", log, exe)
	if err := os.WriteFile(pi, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return pi, log
}

// calls reads the fake's invocation log.
func calls(t *testing.T, log string) []invocation {
	t.Helper()
	f, err := os.Open(log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []invocation
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		var inv invocation
		if err := json.Unmarshal(sc.Bytes(), &inv); err != nil {
			t.Fatal(err)
		}
		out = append(out, inv)
	}
	return out
}
