package archive

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/tehomio/lotan/internal/overlay"
)

// overlayFormulasDir is the only directory a materialised overlay formula may
// name as its source.
const overlayFormulasDir = overlay.RootPath + "/formulas"

// formulaSuffix ends every overlay formula source and its materialised copy.
const formulaSuffix = ".formula.toml"

// materialisedSource returns the overlay source path a file under FormulasRoot
// declares in its first line, and whether the file is exactly the
// materialisation of that source: the marker line (marker, source path, LF)
// followed by the source's bytes, and nothing else. A marker that is not
// followed by a flat path under .agents/overlay/formulas, a source that is
// absent, a symlink or not a regular file, or any differing byte all answer
// false, so a marker alone never decides that a file is left out.
func materialisedSource(repoRoot string, content []byte) (string, bool) {
	// The two spellings differ in length, so trim the one that matched.
	marker := overlay.SourceMarkerOf(content)
	if marker == "" {
		return "", false
	}
	line, _, found := bytes.Cut(content, []byte("\n"))
	if !found {
		return "", false
	}
	source := string(line[len(marker):])
	if path.Clean(source) != source || path.Dir(source) != overlayFormulasDir ||
		!strings.HasSuffix(source, formulaSuffix) {
		return "", false
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return "", false
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	f, err := root.Open(source)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	body, err := io.ReadAll(f)
	if err != nil {
		return "", false
	}
	want := make([]byte, 0, len(line)+1+len(body))
	want = append(append(append(want, line...), '\n'), body...)
	return source, bytes.Equal(content, want)
}

// trackedFormulas answers, from one `git ls-files` run, whether a path under
// FormulasRoot is tracked by (in the index of) the repository at repoRoot. The
// run is made on the first query, so a tree with no marked file never needs
// git.
type trackedFormulas struct {
	repoRoot string
	set      map[string]bool
}

func (t *trackedFormulas) has(rel string) (bool, error) {
	if t.set == nil {
		cmd := exec.Command("git", "ls-files", "-z", "--", FormulasRoot)
		cmd.Dir = t.repoRoot
		cmd.Env = gitEnv()
		out, err := cmd.Output()
		if err != nil {
			return false, fmt.Errorf("cannot tell whether %q is tracked by git: %w", rel, err)
		}
		t.set = map[string]bool{}
		for _, name := range strings.Split(string(out), "\x00") {
			if name != "" {
				t.set[name] = true
			}
		}
	}
	return t.set[rel], nil
}

// gitEnv is the inherited environment less every variable that selects a
// repository, an index or injected configuration, so the answer is about the
// repository at the directory the command runs in.
func gitEnv() []string {
	keep := map[string]bool{
		"GIT_EXEC_PATH": true, "GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_SYSTEM": true, "GIT_CONFIG_NOSYSTEM": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GIT_") && !keep[name] {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}
