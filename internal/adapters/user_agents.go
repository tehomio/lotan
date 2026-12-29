package adapters

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/overlay"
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
// GeneratedMarker, Context brief, Tool binding, and Step protocol. It returns
// (nil, nil) on synthetic entry sets lacking ConfigPath or .lotan/personas/*.md, or when the agy target is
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

// agyOverlayPrefix opens the base name of every per-repository overlay agy
// agent: agy-ovl-<h8>-<name>.md.
const agyOverlayPrefix = "agy-ovl-"

// OverlayRepoLine opens the line naming the repository an overlay agy agent
// belongs to.
const OverlayRepoLine = "<!-- lotan-overlay-repo: "

// UserAgyOverlayPrefix is the payload-relative prefix of every per-repository
// overlay agy agent; user-scope install places it at
// ~/.gemini/config/plugins/lotan/agents/agy-ovl-*.
const UserAgyOverlayPrefix = UserGeminiAgentsRoot + "/" + agyOverlayPrefix

// AgyOverlayHash is the h8 of a repository's user key (OwnerRepoKey, else
// RepoKey): the first 8 hex digits of its SHA-256, as the Lotan Pi extension
// computes it.
func AgyOverlayHash(repoKey string) string {
	sum := sha256.Sum256([]byte(repoKey))
	return hex.EncodeToString(sum[:])[:8]
}

// UserAgyOverlayPath is the payload-relative slot of the overlay agy agent
// name of the repository whose user key hashes to h8.
func UserAgyOverlayPath(h8, name string) string {
	return UserAgyOverlayPrefix + h8 + "-" + name + ".md"
}

var (
	// agyPointer captures the source a rendered agy agent points at.
	agyPointer = regexp.MustCompile("(?m)^Read `([^`]+)`")
	// corePersonaSource matches a core persona or research skill source,
	// repo-relative or absolute.
	corePersonaSource  = regexp.MustCompile(`(?:^|/)\.lotan/(?:personas|skills)/[^/]+\.md$`)
	agyFrontmatterName = regexp.MustCompile(`(?m)^name: "agy-([^"]+)"$`)
	agyAgentName       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// RenderUserAgyOverlay maps every overlay-derived agy agent of one
// repository's render (rendered, as adapters.RenderRepoLayered returns it) to its
// user-scope plugin slot, UserAgyOverlayPath(AgyOverlayHash(repoKey), name),
// sorted by Path. An agy agent is overlay-derived when it is an add-mode
// overlay persona (it points at an overlay source rather than a core
// .lotan/personas/ source) or a core persona an overlay appends to or
// overrides (it carries a composition marker). The frontmatter name becomes
// "agy-ovl-<h8>-<name>", which agy's --agent and launch.mjs accept, and an
// OverlayRepoLine naming repoKey follows the generated marker; the rest of the
// rendered bytes are kept, so the caller rewrites the core references
// (install.RewriteCoreRefs). repoKey is the repository's user key
// (OwnerRepoKey, else RepoKey); a render without an agy manifest yields nothing.
func RenderUserAgyOverlay(repoKey string, rendered []archive.Entry) ([]archive.Entry, error) {
	if repoKey == "" || strings.ContainsAny(repoKey, "\n\r") || strings.Contains(repoKey, "-->") {
		return nil, fmt.Errorf("adapters: invalid repository key %q for overlay agy agents", repoKey)
	}
	dir := agyDir(rendered)
	if dir == "" {
		return nil, nil
	}
	h8 := AgyOverlayHash(repoKey)
	var out []archive.Entry
	for _, e := range rendered {
		base, ok := strings.CutPrefix(e.Path, dir+"/agy-")
		if !ok || strings.Contains(base, "/") || !strings.HasSuffix(base, ".md") || !HasGeneratedMarker(e.Content) {
			continue
		}
		name := strings.TrimSuffix(base, ".md")
		if !overlayDerived(e.Content) {
			continue
		}
		if !agyAgentName.MatchString(name) {
			return nil, fmt.Errorf("adapters: overlay agy agent %q of %s is not a valid agy name", name, repoKey)
		}
		content := string(e.Content)
		loc := agyFrontmatterName.FindStringIndex(content)
		if loc == nil {
			return nil, fmt.Errorf("adapters: overlay agy agent %s has no agy frontmatter name", e.Path)
		}
		content = content[:loc[0]] + `name: "` + agyOverlayPrefix + h8 + "-" + name + `"` + content[loc[1]:]
		content = strings.Replace(content, GeneratedMarker, GeneratedMarker+"\n"+OverlayRepoLine+repoKey+" -->", 1)
		out = append(out, archive.Entry{Path: UserAgyOverlayPath(h8, name), Content: []byte(content)})
	}
	slices.SortFunc(out, func(a, b archive.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// agyDir is the directory of a render's agy agents, as its generated
// .agents/agents.json manifest names it; "" when the render has none.
func agyDir(rendered []archive.Entry) string {
	for _, e := range rendered {
		if e.Path != ".agents/agents.json" || !IsGeneratedManifest(e.Content) {
			continue
		}
		var m struct {
			Entries []struct {
				Path string `json:"path"`
			} `json:"entries"`
		}
		if json.Unmarshal(e.Content, &m) == nil && len(m.Entries) == 1 {
			return m.Entries[0].Path
		}
	}
	return ""
}

// overlayDerived reports whether a rendered agy agent comes from an overlay:
// it carries a composition marker, or it points at a non-core source.
func overlayDerived(content []byte) bool {
	if overlay.HasCompositionMarker(content) {
		return true
	}
	m := agyPointer.FindSubmatch(content)
	return m != nil && !corePersonaSource.Match(m[1])
}
