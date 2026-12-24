package install

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/payload/archive"
)

var (
	// coreRootRe validates the absolute core root interpolated into rewritten
	// text and shell commands (no whitespace or shell metacharacters).
	coreRootRe = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]+$`)

	coreRefNeedle = []byte(".lotan/")
)

const (
	piAgentsDir     = ".lotan/harness/pi/agents/lotan"
	geminiAgentsDir = ".lotan/harness/gemini/plugins/lotan/agents"
	// geminiSkillsDir holds the Gemini plugin skill wrappers
	// (adapters.UserGeminiSkillWrapperPath).
	geminiSkillsDir = ".lotan/harness/gemini/plugins/lotan/skills"
)

// RewriteCoreRefs returns a copy of entries in which repo-relative .lotan/
// file references inside rewritable text entries are replaced with absolute
// paths under coreRoot.
//
// Rewritten entries are:
//   - .md files under .lotan/skills/, .lotan/workflows/, and .lotan/personas/
//     (including subdirectories)
//   - .beads/formulas/*.formula.toml
//   - .lotan/harness/pi/agents/lotan/*.md
//   - .lotan/harness/gemini/plugins/lotan/agents/*.md
//
// In each rewritten entry, every standalone token matching
// (\.\./)*\.lotan/[A-Za-z0-9._/-]+ whose path (with trailing ".,:;)" trimmed)
// names a file present in entries becomes <coreRoot>/.lotan/<path>. Directory
// mentions, placeholder forms (followed by '<', '{', '*', or '$'), already
// anchored paths, scripts, and all other entries are left untouched.
//
// RewriteCoreRefs is deterministic, performs no I/O, and does not mutate the
// input slice or its entry content slices.
func RewriteCoreRefs(entries []archive.Entry, coreRoot string) ([]archive.Entry, error) {
	if !coreRootRe.MatchString(coreRoot) {
		return nil, fmt.Errorf("invalid coreRoot %q: must match %s", coreRoot, coreRootRe.String())
	}
	root := strings.TrimRight(coreRoot, "/")
	if root == "" {
		return nil, fmt.Errorf("invalid coreRoot %q: must name a non-root directory", coreRoot)
	}

	files := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		files[e.Path] = struct{}{}
	}

	out := make([]archive.Entry, len(entries))
	for i, e := range entries {
		if !isRewritableEntry(e.Path) {
			out[i] = archive.Entry{
				Path:    e.Path,
				Content: append([]byte(nil), e.Content...),
			}
			continue
		}
		out[i] = archive.Entry{
			Path:    e.Path,
			Content: rewriteCoreRefsContent(e.Content, root, files),
		}
	}
	return out, nil
}

func isRewritableEntry(p string) bool {
	if strings.HasSuffix(p, ".md") {
		if strings.HasPrefix(p, ".lotan/skills/") ||
			strings.HasPrefix(p, ".lotan/workflows/") ||
			strings.HasPrefix(p, ".lotan/personas/") {
			return true
		}
		dir := path.Dir(p)
		if dir == piAgentsDir || dir == geminiAgentsDir {
			return true
		}
		return false
	}
	return path.Dir(p) == archive.FormulasRoot && strings.HasSuffix(p, ".formula.toml")
}

func rewriteCoreRefsContent(src []byte, root string, files map[string]struct{}) []byte {
	var buf bytes.Buffer
	last := 0
	pos := 0
	for pos < len(src) {
		idx := bytes.Index(src[pos:], coreRefNeedle)
		if idx < 0 {
			break
		}
		dotLotan := pos + idx
		afterNeedle := dotLotan + len(coreRefNeedle)
		if afterNeedle >= len(src) || !isCoreRefTokenByte(src[afterNeedle]) {
			pos = afterNeedle
			continue
		}
		end := afterNeedle + 1
		for end < len(src) && isCoreRefTokenByte(src[end]) {
			end++
		}
		start := dotLotan
		for start-3 >= pos && src[start-3] == '.' && src[start-2] == '.' && src[start-1] == '/' {
			start -= 3
		}
		pos = end

		if start > 0 && isPathPrefixByte(src[start-1]) {
			continue
		}
		if end < len(src) && isPlaceholderFollow(src[end]) {
			continue
		}

		trimmedEnd := end
		for trimmedEnd > dotLotan && isTrimTrailPunct(src[trimmedEnd-1]) {
			trimmedEnd--
		}
		rel := string(src[dotLotan:trimmedEnd])
		if _, ok := files[rel]; !ok {
			continue
		}

		if buf.Len() == 0 {
			buf.Grow(len(src))
		}
		buf.Write(src[last:start])
		buf.WriteString(root)
		buf.WriteByte('/')
		buf.WriteString(rel)
		buf.Write(src[trimmedEnd:end])
		last = end
	}
	if last == 0 {
		return append([]byte(nil), src...)
	}
	buf.Write(src[last:])
	return buf.Bytes()
}

func isCoreRefTokenByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '/' || b == '-'
}

func isTrimTrailPunct(b byte) bool {
	return b == '.' || b == ',' || b == ':' || b == ';' || b == ')'
}

func isPathPrefixByte(b byte) bool {
	return b == '/' || b == '.' || b == '_' || b == '-' || b == '~' || b == '$' ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isPlaceholderFollow(b byte) bool {
	return b == '<' || b == '{' || b == '*' || b == '$'
}
