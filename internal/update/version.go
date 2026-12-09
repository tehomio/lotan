package update

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ErrDevBuild marks a version string that is not a release version (the
// default "dev", or anything the release pipeline would not have produced).
var ErrDevBuild = errors.New("not a release build")

var versionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// Version is a parsed release version (semver 2.0.0, no build metadata).
type Version struct {
	Major, Minor, Patch uint64
	Pre                 []string
	raw                 string
}

// String is the version exactly as parsed.
func (v Version) String() string { return v.raw }

// Prerelease reports whether the version carries a prerelease suffix.
func (v Version) Prerelease() bool { return len(v.Pre) > 0 }

// ParseVersion parses s, which must match the release pipeline's regex as a
// whole string (no trimming). "dev" and anything else unparsable wrap
// ErrDevBuild.
func ParseVersion(s string) (Version, error) {
	if s == "dev" {
		return Version{}, fmt.Errorf("%w: %q is the development version", ErrDevBuild, s)
	}
	bad := func() (Version, error) {
		return Version{}, fmt.Errorf("%w: %q is not a release version", ErrDevBuild, s)
	}
	if !versionRE.MatchString(s) {
		return bad()
	}
	core, pre, hasPre := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	var n [3]uint64
	for i, p := range parts {
		u, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return bad()
		}
		n[i] = u
	}
	v := Version{Major: n[0], Minor: n[1], Patch: n[2], raw: s}
	if hasPre {
		v.Pre = strings.Split(pre, ".")
		for _, id := range v.Pre {
			if id == "" {
				return bad()
			}
		}
	}
	return v, nil
}

func numeric(id string) bool {
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return id != ""
}

func cmpU(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// cmpNumStr compares two all-digit strings numerically without overflow.
func cmpNumStr(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return cmpU(uint64(len(a)), uint64(len(b)))
	}
	return strings.Compare(a, b)
}

// Compare orders two versions by semver 2.0.0 §11 precedence: -1, 0 or 1.
func Compare(a, b Version) int {
	for _, c := range []int{cmpU(a.Major, b.Major), cmpU(a.Minor, b.Minor), cmpU(a.Patch, b.Patch)} {
		if c != 0 {
			return c
		}
	}
	switch {
	case len(a.Pre) == 0 && len(b.Pre) == 0:
		return 0
	case len(a.Pre) == 0:
		return 1
	case len(b.Pre) == 0:
		return -1
	}
	return comparePrerelease(a.Pre, b.Pre)
}

// comparePrerelease orders two non-empty prerelease identifier lists (§11.4).
func comparePrerelease(a, b []string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := compareIdentifier(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmpU(uint64(len(a)), uint64(len(b)))
}

// compareIdentifier orders two prerelease identifiers: numeric ones
// numerically and below alphanumeric ones, alphanumeric ones in ASCII order.
func compareIdentifier(x, y string) int {
	nx, ny := numeric(x), numeric(y)
	switch {
	case nx && ny:
		return cmpNumStr(x, y)
	case nx:
		return -1
	case ny:
		return 1
	}
	return strings.Compare(x, y)
}

// WatchEligible reports whether current is a release build, i.e. one the
// updater may replace. A dev build is never eligible.
func WatchEligible(current string) bool {
	_, err := ParseVersion(current)
	return err == nil
}
