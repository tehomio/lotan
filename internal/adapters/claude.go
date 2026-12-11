package adapters

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/payload/archive"
)

// claudeDisallowed maps a Pi tool name of a persona's excludeTools onto the
// Claude Code tools it withholds. A Pi-only tool maps to none.
var claudeDisallowed = map[string][]string{
	"edit":  {"Edit", "MultiEdit", "NotebookEdit"},
	"write": {"Write"},
	"bash":  {"Bash"},
}

// renderClaude turns each generated Pi persona (.agents/agents/<name>.md) into
// a Claude Code subagent .claude/agents/<name>.md: name, description, the
// persona's bound model without its provider prefix, and disallowedTools from
// its excludeTools, over the same body.
func renderClaude(rendered []archive.Entry) ([]archive.Entry, error) {
	var out []archive.Entry
	for _, e := range rendered {
		file, ok := strings.CutPrefix(e.Path, ".agents/agents/")
		if !ok || strings.Contains(file, "/") || !strings.HasSuffix(file, ".md") || !bytes.Contains(e.Content, []byte(GeneratedMarker)) {
			continue
		}
		_, fm, body, ok := splitFrontmatter(e.Content)
		if !ok {
			return nil, fmt.Errorf("adapters: %s has no frontmatter to render for claude", e.Path)
		}
		var sb strings.Builder
		sb.WriteString("---\n")
		for _, k := range []string{"name", "description"} {
			q, err := yamlQuote(fm[k])
			if err != nil {
				return nil, err
			}
			sb.WriteString(k + ": " + q + "\n")
		}
		if route := fm["model"]; route != "" {
			_, model, found := strings.Cut(route, "/")
			if !found {
				model = route
			}
			q, err := yamlQuote(model)
			if err != nil {
				return nil, err
			}
			sb.WriteString("model: " + q + "\n")
		}
		if tools := claudeToolList(fm["excludeTools"]); tools != "" {
			sb.WriteString("disallowedTools: " + tools + "\n")
		}
		sb.WriteString("---\n" + body)
		out = append(out, archive.Entry{Path: ".claude/agents/" + file, Content: []byte(sb.String())})
	}
	return out, nil
}

// claudeToolList is the comma-separated Claude Code tools list.
func claudeToolList(excludeTools string) string {
	var tools []string
	for _, pi := range strings.Split(excludeTools, ",") {
		for _, t := range claudeDisallowed[strings.TrimSpace(pi)] {
			if !slices.Contains(tools, t) {
				tools = append(tools, t)
			}
		}
	}
	return strings.Join(tools, ", ")
}
