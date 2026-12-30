package evalcore

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// skillFile is the entry file of a loaded skill: reading it is a skill read.
const skillFile = "SKILL.md"

// Transcript bounds.
const (
	maxTextBytes   = 64 << 10
	maxSteps       = 2000
	maxArgsSummary = 240
	maxErrorText   = 500
)

// transcript is what a Pi 1.7.0+ JSON event stream says about a run.
type transcript struct {
	finalText       *string
	stopReason      string
	rawStopReason   string
	providerRefused bool
	refusalReason   string
	truncated       bool
	turns           int
	settled         bool
	usage           Usage
	steps           []Step
	skillRead       bool
	filesRead       []string
}

// piEvent is the subset of a Pi session event the transcript reads.
type piEvent struct {
	Type       string          `json:"type"`
	Message    *piMessage      `json:"message"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
}

type piMessage struct {
	Role          string          `json:"role"`
	Content       json.RawMessage `json:"content"`
	StopReason    string          `json:"stopReason"`
	RawStopReason string          `json:"rawStopReason"`
	ErrorMessage  string          `json:"errorMessage"`
	Usage         map[string]any  `json:"usage"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// parseTranscript reads a JSONL event stream (split on LF only, an optional
// CR stripped; malformed lines skipped). skillDir is the trial's loaded skill
// ("" when it carries none): a read of it, by the read tool or a bash
// command, is recorded.
func parseTranscript(raw []byte, work, skillDir string) transcript {
	var t transcript
	byCall := map[string]int{}
	seen := map[string]bool{}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		var ev piEvent
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "agent_settled":
			t.settled = true
		case "message_end":
			if ev.Message != nil && ev.Message.Role == "assistant" {
				t.assistant(ev.Message)
			}
		case "tool_execution_start":
			if len(t.steps) >= maxSteps {
				continue
			}
			args := decodeArgs(ev.Args)
			t.steps = append(t.steps, Step{Step: len(t.steps) + 1, Turn: t.turns, Tool: ev.ToolName,
				ArgsSummary: truncate(argsSummary(ev.ToolName, args, ev.Args), maxArgsSummary)})
			byCall[ev.ToolCallID] = len(t.steps) - 1
			for _, rel := range skillReads(ev.ToolName, args, work, skillDir) {
				seen[rel] = true
			}
		case "tool_execution_end":
			if i, ok := byCall[ev.ToolCallID]; ok && ev.IsError {
				t.steps[i].IsError = true
				t.steps[i].ErrorText = truncate(resultText(ev.Result), maxErrorText)
			}
		}
	}
	t.filesRead = make([]string, 0, len(seen))
	for rel := range seen {
		t.filesRead = append(t.filesRead, rel)
	}
	sort.Strings(t.filesRead)
	t.skillRead = seen[skillFile]
	if d := t.usage.Input + t.usage.CacheRead + t.usage.CacheWrite; d > 0 {
		r := float64(t.usage.CacheRead) / float64(d)
		t.usage.CacheHitRatio = &r
	}
	if t.steps == nil {
		t.steps = []Step{}
	}
	return t
}

// assistant folds one completed assistant message in: it is a turn, adds its
// usage, and its text becomes the final text (the last message wins).
func (t *transcript) assistant(m *piMessage) {
	t.turns++
	text := messageText(m.Content)
	t.finalText = &text
	t.stopReason = m.StopReason
	t.rawStopReason = m.RawStopReason
	if strings.EqualFold(m.RawStopReason, "refusal") || strings.EqualFold(m.StopReason, "refusal") {
		t.providerRefused = true
		t.truncated = false
		t.refusalReason = strings.TrimSpace(m.ErrorMessage)
		if t.refusalReason == "" {
			t.refusalReason = "provider refusal"
		}
	} else {
		t.providerRefused = false
		t.refusalReason = ""
		switch m.StopReason {
		case "length", "error", "aborted":
			t.truncated = true
		default:
			t.truncated = false
		}
	}
	u := func(keys ...string) int64 {
		for _, k := range keys {
			if v, ok := m.Usage[k].(float64); ok {
				return int64(v)
			}
		}
		return 0
	}
	t.usage.Input += u("input")
	t.usage.Output += u("output")
	t.usage.CacheRead += u("cacheRead", "cache_read")
	t.usage.CacheWrite += u("cacheWrite", "cache_write")
	t.usage.TotalTokens += u("totalTokens", "total_tokens")
	t.usage.CostUSD += messageCost(m.Usage)
	if m.Provider != "" {
		t.usage.Provider = m.Provider
	}
	if m.Model != "" {
		t.usage.Model = m.Model
	}
}

// messageCost is Pi's usage.cost of one message: its total, or the sum of
// its input, output, cacheRead and cacheWrite parts when the total is zero
// or absent. Negative or non-numeric values count as zero.
func messageCost(usage map[string]any) float64 {
	cost, ok := usage["cost"].(map[string]any)
	if !ok {
		return 0
	}
	num := func(k string) float64 {
		if v, ok := cost[k].(float64); ok && v > 0 {
			return v
		}
		return 0
	}
	if total := num("total"); total > 0 {
		return total
	}
	return num("input") + num("output") + num("cacheRead") + num("cacheWrite")
}

func messageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []textBlock
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
		}
	}
	return b.String()
}

func resultText(raw json.RawMessage) string {
	var r struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &r) == nil && r.Content != nil {
		return messageText(r.Content)
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func decodeArgs(raw json.RawMessage) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func argString(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok {
			return s
		}
	}
	return ""
}

func argsSummary(tool string, args map[string]any, raw json.RawMessage) string {
	switch tool {
	case "bash":
		if c := argString(args, "command"); c != "" {
			return c
		}
	case "read", "write", "edit", "ls", "find", "grep":
		if p := argString(args, "path", "file_path"); p != "" {
			return p
		}
	}
	return string(raw)
}

// skillReads returns the skill-relative files a tool call reads: the read
// tool's path, or the path-like words of a bash command, that resolve inside
// skillDir. A bash command that names skillDir and a bare SKILL.md word (as
// in `cd <skill> && cat SKILL.md`) reads SKILL.md too.
func skillReads(tool string, args map[string]any, work, skillDir string) []string {
	if skillDir == "" {
		return nil
	}
	var out []string
	add := func(p string) {
		if p == "" || strings.HasPrefix(p, "~") {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(work, p)
		}
		rel, err := filepath.Rel(skillDir, filepath.Clean(p))
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	switch tool {
	case "read":
		add(argString(args, "path", "file_path"))
	case "bash":
		cmd := argString(args, "command")
		words := strings.FieldsFunc(cmd, func(r rune) bool {
			return strings.ContainsRune(" \t\n'\"`;|&<>()=", r)
		})
		named := strings.Contains(cmd, skillDir)
		for _, w := range words {
			add(w)
			if named && w == skillFile {
				out = append(out, skillFile)
			}
		}
	}
	return out
}

// truncate shortens s to at most n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
