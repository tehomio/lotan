package install

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/payload/archive"
)

// Core directories a payload can be rooted at. A payload shipping .lotan/
// replaces an install of the legacy .shachar/ one: Verify reports what is left
// of the old core as Unexpected (legacyCoreDetail), Reconcile counts it as an
// existing install, and removes the generated pieces the new payload obsoletes.
const (
	lotanCoreDir  = ".lotan"
	legacyCoreDir = ".shachar"

	legacyCoreDetail = "legacy .shachar/ core asset left by the previous payload"
	legacyWrapperAt  = ".shachar/agy-agents/agy-{name}.md"
	legacyUserWrap   = ".shachar/pi-resources/skills/{name}/SKILL.md"
)

// legacyTwin maps a payload root under .lotan/ onto the same root under the
// legacy .shachar/ core directory.
func legacyTwin(root string) (string, bool) {
	tail, ok := strings.CutPrefix(root, lotanCoreDir+"/")
	return legacyCoreDir + "/" + tail, ok
}

// shipsLotan reports whether the payload entries are a lotan-* payload: rooted
// at .lotan/ or carrying a lotan-* core formula.
func shipsLotan(entries []archive.Entry) bool {
	return slices.ContainsFunc(entries, func(e archive.Entry) bool {
		if strings.HasPrefix(e.Path, lotanCoreDir+"/") {
			return true
		}
		base := path.Base(e.Path)
		return path.Dir(e.Path) == formulasRoot && (strings.HasPrefix(base, "lotan-") || strings.HasPrefix(base, "mol-lotan-"))
	})
}

// legacyCoreAssets lists what the previous (.shachar/) payload left under each
// directory root the current payload now keeps under .lotan/. A harness root
// is skipped: both cores install it into the same user directory, so a file
// there is the new payload's own. Nothing is read beyond the walk's names.
func legacyCoreAssets(t Target) ([]Asset, error) {
	var out []Asset
	for _, r := range payloadRoots() {
		legacy, ok := legacyTwin(r)
		if !ok || IsHarnessPath(r) || archive.IsFileRoot(r) {
			continue
		}
		extra, err := unexpectedUnder(t, legacy, map[string]archive.Entry{}, nil)
		if err != nil {
			return nil, err
		}
		for _, a := range extra {
			if a.Detail == "" {
				a.Detail = legacyCoreDetail
			}
			out = append(out, a)
		}
	}
	return out, nil
}

// legacyCoreInstalled reports whether an Unexpected asset is a regular file of
// the legacy core: evidence that an older payload was installed here.
func legacyCoreInstalled(a Asset) bool {
	return a.State == Unexpected && a.Detail == legacyCoreDetail
}

// legacyWrapperPatterns are the adapter output patterns a .shachar/ payload
// wrote that a lotan-* payload no longer renders at, scanned for generated
// files left behind.
func legacyWrapperPatterns(t Target) []string {
	if t.Scope == ScopeUser {
		return []string{legacyUserWrap}
	}
	return []string{legacyWrapperAt}
}

// isLegacyWrapper reports whether p, a generated adapter file the new payload
// does not render, is a wrapper of the retired shachar- naming: a file or
// directory component named shachar-*, or the agy research wrapper.
func isLegacyWrapper(p string) bool {
	base := path.Base(p)
	return base == "agy-shachar-research.md" || strings.HasPrefix(base, "shachar-") ||
		strings.HasPrefix(path.Base(path.Dir(p)), "shachar-")
}

// removeLegacyCore removes, under O_NOFOLLOW, what a lotan-* payload obsoletes
// from the legacy one: generated shachar-* wrappers (and the agy research
// wrapper) that still carry a generated-adapter marker, and legacy core
// shachar-*/mol-shachar-* formulas. Only paths Verify judged Unexpected are
// candidates and only while the payload ships no entry at the path; each is
// rechecked at the destination (regular file, marker) before unlinking. A
// formula is not tracked or marker-checked: the shachar- names are the core
// namespace (archive.IsCoreFormula), and the new payload replaces them.
func removeLegacyCore(t Target, entries []archive.Entry, before Report, byPath map[string]archive.Entry, rep *ReconcileReport) error {
	if !shipsLotan(entries) {
		return nil
	}
	for _, a := range before.Assets {
		if _, carried := byPath[a.Path]; carried || a.State != Unexpected {
			continue
		}
		var removed bool
		var err error
		switch {
		case path.Dir(a.Path) == formulasRoot && a.Detail == "" && archive.IsShacharFormula(path.Base(a.Path)):
			removed, err = removeLegacyFile(t, a.Path, false)
		case a.Detail == "" && isAdapterPath(a.Path) && isLegacyWrapper(a.Path):
			removed, err = removeLegacyFile(t, a.Path, true)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", t.Path(a.Path), err)
		}
		if removed {
			rep.Removed = append(rep.Removed, a.Path)
		}
	}
	return nil
}

// removeLegacyFile unlinks the regular file at rel below the scope root without
// following a link, requiring a generated-adapter marker when marked is set.
// The emptied parent directory of a {name}/SKILL.md wrapper is removed too, if
// nothing else is in it.
func removeLegacyFile(t Target, rel string, marked bool) (bool, error) {
	dest, within := t.Split(rel)
	if dest == "" {
		return false, nil
	}
	dirs, leaf := splitRel(within)
	d, res, err := walkNoFollow(dest, dirs)
	if err != nil || res != walkOK {
		return false, err
	}
	defer d.close()
	name := d.name(leaf)
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if absent(err) {
			return false, nil
		}
		return false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return false, nil
	}
	if marked {
		owned, err := markerBelow(d.fd, []string{name})
		if err != nil || !owned {
			return false, err
		}
	}
	if err := unix.Unlinkat(d.fd, name, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, err
	}
	if marked && len(dirs) > 0 && leaf == "SKILL.md" {
		removeEmptyDir(dest, dirs)
	}
	return true, nil
}

// removeEmptyDir removes the directory dirs below dest when it is empty. A
// failure (not empty, swapped for a link) leaves it, which is always safe.
func removeEmptyDir(dest string, dirs []string) {
	parent, res, err := walkNoFollow(dest, dirs[:len(dirs)-1])
	if err != nil || res != walkOK {
		return
	}
	defer parent.close()
	// Best effort: unlinkat(AT_REMOVEDIR) refuses a non-empty directory.
	_ = unix.Unlinkat(parent.fd, parent.name(dirs[len(dirs)-1]), unix.AT_REMOVEDIR)
}
