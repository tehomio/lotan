package install

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/payload/archive"
)

const (
	legacyAgyDir        = ".lotan/agy-agents"
	legacyAgyPattern    = legacyAgyDir + "/agy-{name}.md"
	currentAgyAgentsDir = ".agents/agy-agents/"
)

// LegacyAgyPath is the retired gitignored location of the repo-scope agy
// agent rendered at p (.agents/agy-agents/agy-<name>.md), or "" when p is not
// such an agent.
func LegacyAgyPath(p string) string {
	base, ok := strings.CutPrefix(p, currentAgyAgentsDir)
	if !ok || strings.Contains(base, "/") || !strings.HasPrefix(base, "agy-") {
		return ""
	}
	return legacyAgyDir + "/" + base
}

// retireLegacyAgyAgents unlinks the generated agy agents that verify judged
// Unexpected at .lotan/agy-agents/agy-<name>.md, once their replacement at
// .agents/agy-agents/agy-<name>.md is on disk and matches. Only a regular,
// marker-bearing file is removed, opened without following a symlink and
// unlinked only while it is still the inspected inode; any other file is left
// alone, and nothing here refuses the reconcile (unlike a legacy Pi persona,
// this directory shadows nothing). allow, when non-nil, limits retirement to
// the paths it accepts. Retired paths are recorded in rep.Retired and leave
// rep.Unexpected; the emptied directory is removed.
func retireLegacyAgyAgents(t Target, before Report, replacements map[string]archive.Entry, allow func(string) bool, rep *ReconcileReport) error {
	var candidates []string
	for _, a := range before.Assets {
		if a.State != Unexpected || path.Dir(a.Path) != legacyAgyDir || !strings.HasPrefix(path.Base(a.Path), "agy-") {
			continue
		}
		if allow != nil && !allow(a.Path) {
			continue
		}
		candidates = append(candidates, a.Path)
	}
	if len(candidates) == 0 {
		return nil
	}
	dir, res, err := walkNoFollow(t.Root, strings.Split(legacyAgyDir, "/"))
	if err != nil {
		return fmt.Errorf("%s: %w", t.Path(legacyAgyDir), err)
	}
	if res != walkOK {
		return nil
	}
	defer dir.close()
	var retired []string
	for _, p := range candidates {
		entry, ok := replacements[currentAgyAgentsDir+path.Base(p)]
		if !ok {
			continue
		}
		current, err := judgeEntry(t, entry)
		if err != nil {
			return err
		}
		if current.State != Matches {
			continue
		}
		detail, err := inspectLegacyPersona(dir.fd, path.Base(p), true)
		if err != nil {
			return fmt.Errorf("%s: %w", t.Path(p), err)
		}
		if detail == "" {
			retired = append(retired, p)
		}
	}
	if len(retired) == 0 {
		return nil
	}
	rep.Retired = append(rep.Retired, retired...)
	sort.Strings(rep.Retired)
	rep.Unexpected = slices.DeleteFunc(rep.Unexpected, func(p string) bool { return slices.Contains(retired, p) })
	// Best effort: the directory may hold the consumer's own files.
	if parent, res, err := walkNoFollow(t.Root, []string{".lotan"}); err == nil && res == walkOK {
		_ = unix.Unlinkat(parent.fd, path.Base(legacyAgyDir), unix.AT_REMOVEDIR)
		parent.close()
	}
	return nil
}
