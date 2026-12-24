package install

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path"
	"regexp"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload/archive"
)

var formulaLeaf = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.formula\.toml$`)

// formulaMarker is the only first line allowed to manage this path: its
// overlay source marker line. The source and destination must carry the same
// name, even for retired copies whose source no longer exists. It is "" for a
// path that cannot be a materialized formula.
func formulaMarker(p string) string {
	if path.Dir(p) != formulasRoot || !formulaLeaf.MatchString(path.Base(p)) {
		return ""
	}
	return overlay.OverlaySourceMarker + overlay.RootPath + "/formulas/" + path.Base(p) + "\n"
}

// IsOverlayFormula reports whether the render entry is a materialized formula.
func IsOverlayFormula(e archive.Entry) bool {
	marker := formulaMarker(e.Path)
	return marker != "" && bytes.HasPrefix(e.Content, []byte(marker))
}

// formulaMarkerAt reads only the first line's worth of bytes, from a regular
// leaf reached through a caller's no-follow directory descriptor, and returns
// the marker the leaf begins with, or "" when it does not begin with it.
func formulaMarkerAt(fd int, name, marker string) (_ string, err error) {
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
	buf := make([]byte, len(marker))
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", err
	}
	if bytes.HasPrefix(buf[:n], []byte(marker)) {
		return marker, nil
	}
	return "", nil
}

// managedFormulaAt reports whether the leaf begins with marker.
func managedFormulaAt(fd int, name, marker string) (bool, error) {
	m, err := formulaMarkerAt(fd, name, marker)
	return m != "", err
}
