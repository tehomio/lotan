package install

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// legacyPiWrapperPattern is the output pattern of the private Pi skill
// wrappers older user installs rendered under .lotan/pi-resources/. Nothing
// renders them any more: verify reports a marker-bearing one as Unexpected and
// a user-scope reconcile retires it (retireObsolete).
const legacyPiWrapperPattern = ".lotan/pi-resources/skills/{name}/SKILL.md"

// obsoleteAdapters lists every file at an adapter output pattern that carries
// a generated-adapter marker (adapters.HasGeneratedMarker) but that the
// expected set does not carry: an adapter a previous binary rendered and this one no longer does (bead
// tevel-m9zu6.207). In the repo scope the patterns are the adapter outputs
// routed by the adapter configuration; in the user scope they are the retired
// private Pi skill wrappers (legacyPiWrapperPattern) and, for a target that
// carries the user render, the adapter outputs below RenderedPrefix. Each is an Unexpected
// asset; nothing is deleted. A file without the marker is never judged,
// because the adapter output directories are shared with other tools' bundles
// (beads, openspec-*) and with the consumer's own files. Nothing is scanned
// when entries carry no adapter configuration in the repo scope.
func obsoleteAdapters(t Target, entries []archive.Entry, expected map[string]archive.Entry) ([]Asset, error) {
	var patterns []string
	switch t.Scope {
	case ScopeUser:
		patterns = []string{legacyPiWrapperPattern}
		if _, ok := expected[adapters.ConfigPath]; ok && t.UserLayerDir != "" {
			rendered, err := adapters.OutputPatterns(entries)
			if err != nil {
				return nil, err
			}
			for _, p := range rendered {
				patterns = append(patterns, RenderedPrefix+p)
			}
		}
	case ScopeRepo:
		if _, ok := expected[adapters.ConfigPath]; !ok {
			return nil, nil
		}
		var err error
		if patterns, err = adapters.OutputPatterns(entries); err != nil {
			return nil, err
		}
		// The agy agents moved from the gitignored .lotan/ to a tracked path.
		patterns = append(patterns, legacyAgyPattern)
	default:
		return nil, nil
	}
	seen := map[string]bool{}
	var out []Asset
	for _, p := range patterns {
		found, err := obsoleteAt(t, p, expected)
		if err != nil {
			return nil, err
		}
		for _, a := range found {
			if !seen[a.Path] {
				seen[a.Path] = true
				out = append(out, a)
			}
		}
	}
	return out, nil
}

// obsoleteAt scans the directory holding the {name} component of the output
// pattern p for marker-bearing files matching p that expected does not carry.
// No symlink below the scope root is followed: a symlinked directory or leaf
// on the way is left unjudged. A pattern whose {name} sits in its first
// component has no directory to scan and yields nothing.
func obsoleteAt(t Target, p string, expected map[string]archive.Entry) (_ []Asset, err error) {
	comps := strings.Split(p, "/")
	i := slices.IndexFunc(comps, func(c string) bool { return strings.Contains(c, "{name}") })
	if i < 1 {
		return nil, nil
	}
	pre, post, _ := strings.Cut(comps[i], "{name}")
	dirs, rest := comps[:i], comps[i+1:]
	f, err := openAdapterDir(t, p, dirs)
	if err != nil || f == nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	sort.Strings(names)
	fd := int(f.Fd())
	var out []Asset
	for _, n := range names {
		name, okPre := strings.CutPrefix(n, pre)
		if name, okPost := strings.CutSuffix(name, post); !okPre || !okPost || name == "" {
			continue
		}
		leaf := append([]string{n}, rest...)
		rel := strings.Join(append(slices.Clone(dirs), leaf...), "/")
		if _, carried := expected[rel]; carried || !isAdapterPath(rel) {
			continue
		}
		owned, err := markerBelow(fd, leaf)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", t.Path(rel), err)
		}
		if owned {
			out = append(out, Asset{Path: rel, State: Unexpected})
		}
	}
	return out, nil
}

// openAdapterDir opens the directory dirs, below the destination root of the
// pattern p, without following a symlink. It returns nil (and no error) when
// the directory is absent, a symlink, or sits behind one.
func openAdapterDir(t Target, p string, dirs []string) (*os.File, error) {
	dest, _ := t.Split(p)
	if dest == "" {
		return nil, nil
	}
	dir := t.Path(strings.Join(dirs, "/"))
	parent, res, err := walkNoFollow(dest, dirs[:len(dirs)-1])
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %w", dir, err)
	case res != walkOK:
		return nil, nil
	}
	fd, _, err := openRoot(parent, dirs[len(dirs)-1], dir)
	parent.close()
	if err != nil || fd < 0 {
		return nil, err
	}
	return os.NewFile(uintptr(fd), dir), nil
}

// markerBelow reports whether comps, below the directory fd, names a regular
// file carrying a generated-adapter marker (adapters.HasGeneratedMarker). Every
// component is opened with O_NOFOLLOW; a component that is absent, a symlink, of the wrong type or
// unreadable reads as not carrying it, so it is left unjudged.
func markerBelow(fd int, comps []string) (_ bool, err error) {
	cur := fd
	defer func() {
		if cur != fd {
			_ = unix.Close(cur)
		}
	}()
	for _, c := range comps[:len(comps)-1] {
		next, err := unix.Openat(cur, c, openDir, 0)
		if unjudged(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if cur != fd {
			_ = unix.Close(cur)
		}
		cur = next
	}
	lfd, err := unix.Openat(cur, comps[len(comps)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if unjudged(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lf := os.NewFile(uintptr(lfd), comps[len(comps)-1])
	defer func() { err = errors.Join(err, lf.Close()) }()
	info, err := lf.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	b, err := io.ReadAll(lf)
	if err != nil {
		return false, err
	}
	return adapters.HasGeneratedMarker(b), nil
}

// unjudged is true for an open error that leaves a path unjudged rather than
// failing verify: it is gone, a symlink, not a directory, or not readable.
func unjudged(err error) bool {
	for _, e := range []error{unix.ENOENT, unix.ELOOP, unix.ENOTDIR, unix.EACCES, unix.EPERM} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
