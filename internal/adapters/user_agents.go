package adapters

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/payload/archive"
)

const (
	// UserGeminiAgentsRoot is the payload-relative root of the user-scope
	// Gemini/Antigravity plugin persona agents. Because it lies under the
	// ".lotan/harness/gemini/" harness prefix, user-scope install places it at
	// ~/.gemini/config/plugins/lotan/agents/.
	UserGeminiAgentsRoot = ".lotan/harness/gemini/plugins/lotan/agents"
	// UserPiAgentsRoot is the payload-relative root of the user-scope Pi
	// persona agents. Because it lies under the ".lotan/harness/pi/" harness
	// prefix, user-scope install places it at $PI_CODING_AGENT_DIR/agents/lotan/.
	UserPiAgentsRoot = ".lotan/harness/pi/agents/lotan"
)

// UserGeminiAgentPath is the payload-relative slot of the user-scope
// Gemini/Antigravity plugin agent for the named canonical persona.
func UserGeminiAgentPath(name string) string {
	return UserGeminiAgentsRoot + "/agy-" + name + ".md"
}

// UserPiAgentPath is the payload-relative slot of the user-scope Pi agent
// for the named canonical persona.
func UserPiAgentPath(name string) string {
	return UserPiAgentsRoot + "/" + name + ".md"
}

// hasUserPersonaSources reports whether entries carry both ConfigPath and at
// least one flat canonical persona source under .lotan/personas/*.md. Synthetic
// test entry sets lacking either return (nil, nil) from the user-scope persona
// renderers.
func hasUserPersonaSources(entries []archive.Entry) bool {
	const prefix = lotanCore + "/personas/"
	hasConfig := false
	hasPersona := false
	for _, e := range entries {
		if e.Path == ConfigPath {
			hasConfig = true
		}
		if rest, ok := strings.CutPrefix(e.Path, prefix); ok && !strings.Contains(rest, "/") && strings.HasSuffix(rest, ".md") {
			hasPersona = true
		}
		if hasConfig && hasPersona {
			return true
		}
	}
	return false
}

// RenderUserGeminiAgents renders every canonical .lotan/personas/<name>.md
// (excluding lotan-research) to UserGeminiAgentPath(name) with its
// frontmatter-stripped canonical body inlined directly and no repo-relative
// .lotan/personas/ pointer, sorted by Path. It preserves the exact agy YAML
// frontmatter (tools role boundaries, model alias, description),
// GeneratedMarker, and Context brief. It returns (nil, nil) on synthetic entry
// sets lacking ConfigPath or .lotan/personas/*.md, or when the agy target is
// not configured.
func RenderUserGeminiAgents(entries []archive.Entry) ([]archive.Entry, error) {
	if !hasUserPersonaSources(entries) {
		return nil, nil
	}
	r, sources, err := newRenderer(entries, nil)
	if err != nil {
		return nil, err
	}
	if r.patterns["agy"] == "" || len(sources["personas"]) == 0 {
		return nil, nil
	}
	out := make([]archive.Entry, 0, len(sources["personas"]))
	for _, name := range sources["personas"] {
		if isResearchSkill(name) {
			continue
		}
		if err := r.addAgy(name, lotanCore+"/personas/"+name+".md", r.roles[name]); err != nil {
			return nil, err
		}
		header := pointerLine.ReplaceAllLiteralString(string(r.out[len(r.out)-1].Content), "")
		body := stripFrontmatter(r.byPath[lotanCore+"/personas/"+name+".md"])
		content := strings.TrimRight(header, "\n") + "\n\n" + body + "\n"
		out = append(out, archive.Entry{Path: UserGeminiAgentPath(name), Content: []byte(content)})
	}
	slices.SortFunc(out, func(a, b archive.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// RenderUserPiAgents renders every canonical .lotan/personas/<name>.md
// (excluding lotan-research) to UserPiAgentPath(name) with its
// frontmatter-stripped canonical body inlined directly and no repo-relative
// .lotan/personas/ pointer, sorted by Path. It preserves the exact Pi YAML
// frontmatter (name, description, model, thinking, excludeTools),
// GeneratedMarker, Context brief, Tool binding, and Step protocol. It returns
// (nil, nil) on synthetic entry sets lacking ConfigPath or .lotan/personas/*.md.
func RenderUserPiAgents(entries []archive.Entry) ([]archive.Entry, error) {
	if !hasUserPersonaSources(entries) {
		return nil, nil
	}
	r, sources, err := newRenderer(entries, nil)
	if err != nil {
		return nil, err
	}
	if len(sources["personas"]) == 0 {
		return nil, nil
	}
	out := make([]archive.Entry, 0, len(sources["personas"]))
	for _, name := range sources["personas"] {
		if isResearchSkill(name) {
			continue
		}
		dest := UserPiAgentPath(name)
		header, err := r.renderOne("personas", name, "", dest)
		if err != nil {
			return nil, err
		}
		header = pointerLine.ReplaceAllLiteralString(header, "")
		body := stripFrontmatter(r.byPath[lotanCore+"/personas/"+name+".md"])
		content := strings.TrimRight(header, "\n") + "\n\n" + body + "\n"
		out = append(out, archive.Entry{Path: dest, Content: []byte(content)})
	}
	slices.SortFunc(out, func(a, b archive.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}
