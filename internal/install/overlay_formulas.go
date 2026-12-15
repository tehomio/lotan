package install

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload/archive"
)

const (
	trackedExpectedOverlayFormula = "tracked path conflicts with a declared overlay formula"
	trackedOverlayFormula         = "tracked path cannot be an overlay formula"
	retiredOverlayFormula         = "materialized overlay formula is no longer declared"
)

var formulaLeaf = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.formula\.toml$`)

// formulaMarkers returns the only first lines allowed to manage this path: its
// overlay source marker in each product spelling. The source and destination
// must carry the same name, even for retired copies whose source no longer
// exists. It returns nil for a path that cannot be a materialized formula.
func formulaMarkers(p string) []string {
	if path.Dir(p) != formulasRoot || !formulaLeaf.MatchString(path.Base(p)) {
		return nil
	}
	tail := overlay.RootPath + "/formulas/" + path.Base(p) + "\n"
	return []string{overlay.LotanOverlaySourceMarker + tail, overlay.LegacyOverlaySourceMarker + tail}
}

// formulaMarker is the first line install writes for a materialized formula at
// p, or "" when p cannot be one.
func formulaMarker(p string) string {
	if formulaMarkers(p) == nil {
		return ""
	}
	return overlay.OverlaySourceMarker + overlay.RootPath + "/formulas/" + path.Base(p) + "\n"
}

// IsOverlayFormula reports whether the render entry is a materialized formula.
func IsOverlayFormula(e archive.Entry) bool {
	for _, marker := range formulaMarkers(e.Path) {
		if bytes.HasPrefix(e.Content, []byte(marker)) {
			return true
		}
	}
	return false
}

// formulaTracking is lazily populated: no formula marker means no git lookup.
type formulaTracking struct {
	root     string
	set      map[string]bool
	declared map[string]string
}

func (t *formulaTracking) has(p string) (bool, error) {
	if t.set == nil {
		cmd := exec.Command("git", "ls-files", "-z", "--", formulasRoot)
		cmd.Dir = t.root
		// Don't let a Git environment inherited from a caller point at another
		// repo, index, or injected config.
		cmd.Env = []string{"LC_ALL=C", "GIT_OPTIONAL_LOCKS=0"}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_ALL=") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		out, err := cmd.Output()
		if err != nil {
			return false, fmt.Errorf("cannot determine whether %q is tracked: %w", p, err)
		}
		t.set = make(map[string]bool)
		for name := range strings.SplitSeq(string(out), "\x00") {
			t.set[name] = true
		}
	}
	return t.set[p], nil
}

// formulaMarkerAt reads only the first line's worth of bytes, from a regular
// leaf reached through a caller's no-follow directory descriptor, and returns
// the one of markers the leaf begins with, or "" when it begins with none.
func formulaMarkerAt(fd int, name string, markers ...string) (_ string, err error) {
	leaf, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if unjudged(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(leaf), name)
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", err
	}
	longest := 0
	for _, m := range markers {
		longest = max(longest, len(m))
	}
	buf := make([]byte, longest)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	for _, m := range markers {
		if bytes.HasPrefix(buf[:n], []byte(m)) {
			return m, nil
		}
	}
	return "", nil
}

// managedFormulaAt reports whether the leaf begins with any of markers.
func managedFormulaAt(fd int, name string, markers ...string) (bool, error) {
	m, err := formulaMarkerAt(fd, name, markers...)
	return m != "", err
}

// judgeExpected never treats a tracked overlay formula as a clean expected
// asset, even when its bytes match exactly.
func judgeExpected(target Target, e archive.Entry, tracking *formulaTracking) (Asset, error) {
	if target.Scope == ScopeRepo && IsOverlayFormula(e) {
		tracked, err := tracking.has(e.Path)
		if err != nil {
			return Asset{}, err
		}
		if tracked {
			return Asset{Path: e.Path, State: Unexpected, Detail: trackedExpectedOverlayFormula}, nil
		}
	}
	return judgeEntry(target, e)
}

func (t *formulaTracking) unexpected(fd int, name, rel string) (Asset, bool, error) {
	markers := formulaMarkers(rel)
	if markers == nil {
		return Asset{}, false, nil
	}
	marked, err := managedFormulaAt(fd, name, overlay.LotanOverlaySourceMarker, overlay.LegacyOverlaySourceMarker)
	if err != nil || !marked {
		return Asset{}, false, err
	}
	tracked, err := t.has(rel)
	if err != nil {
		return Asset{}, false, err
	}
	a := Asset{Path: rel, State: Unexpected, Detail: trackedOverlayFormula}
	if tracked {
		return a, true, nil
	}
	marker, err := formulaMarkerAt(fd, name, markers...)
	if err != nil {
		return Asset{}, false, err
	}
	a.Detail = "invalid overlay formula source marker"
	if marker == "" {
		return a, true, nil
	}
	source, err := t.declaration(rel)
	if err != nil {
		return Asset{}, false, err
	}
	a.Detail = retiredOverlayFormula
	if source == "" {
		return a, true, nil
	}
	root, err := os.OpenRoot(t.root)
	if err != nil {
		return Asset{}, false, err
	}
	defer func() { _ = root.Close() }()
	body, err := root.ReadFile(source)
	if err != nil {
		return Asset{}, false, err
	}
	want := archive.Entry{Path: rel, Content: append([]byte(marker), body...)}
	judged, err := judgeLeaf(dirAt{fd: fd}, name, rel, want)
	if err != nil || judged.State == Matches {
		return Asset{}, true, err
	}
	a.Detail = "materialized overlay formula differs from its source"
	return a, true, nil
}

func (t *formulaTracking) declaration(rel string) (string, error) {
	if t.declared == nil {
		assets, err := overlay.Load(t.root, overlay.CoreIndex{})
		if err != nil {
			return "", err
		}
		t.declared = make(map[string]string)
		for _, asset := range assets.Assets {
			if asset.Kind == overlay.Formula {
				t.declared[asset.Destination] = asset.Source
			}
		}
	}
	return t.declared[rel], nil
}

// removeRetiredFormulas never removes an expected, tracked, non-regular or
// unmarked path. Recheck provenance at the actual destination before unlinking.
func removeRetiredFormulas(t Target, before Report, rep *ReconcileReport) error {
	if t.Scope != ScopeRepo {
		return nil
	}
	tracking := formulaTracking{root: t.Root}
	for _, asset := range before.Assets {
		if asset.Detail != retiredOverlayFormula {
			continue
		}
		removed, err := removeRetiredFormula(t, &tracking, asset.Path)
		if err != nil {
			return fmt.Errorf("%s: %w", asset.Path, err)
		}
		if removed {
			rep.Removed = append(rep.Removed, asset.Path)
		}
	}
	return nil
}

func removeRetiredFormula(t Target, tracking *formulaTracking, rel string) (bool, error) {
	tracked, err := tracking.has(rel)
	if err != nil || tracked {
		return false, err
	}
	// Low-level callers can supply an entry set: absence from that set alone
	// is not authority to remove a formula still declared by this checkout.
	source, err := tracking.declaration(rel)
	if err != nil || source != "" {
		return false, err
	}
	dirs, leaf := splitRel(rel)
	d, res, err := walkNoFollow(t.Root, dirs)
	if err != nil || res != walkOK {
		return false, err
	}
	defer d.close()
	owned, err := managedFormulaAt(d.fd, d.name(leaf), formulaMarkers(rel)...)
	if err != nil || !owned {
		return false, err
	}
	err = unix.Unlinkat(d.fd, d.name(leaf), 0)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	return err == nil, err
}
