// Package hubversion holds the minimum lotan client version the hub server
// admits and the ordering of lotan release versions.
//
// The minimum lives in the embedded file min_version (one X.Y.Z line), raised
// by hand when a hub/client protocol change would break older clients.
// Release versions are X.Y.Z for a stable release and
// X.Y.Z-nightly.<14-digit UTC stamp>.<sha7> for a nightly
// (.config/mise/scripts/shachar-nightly-tag.sh), each optionally led by one
// "v" (the vX.Y.Z tags lotan releases carry). Anything else, such as the
// unstamped "dev" build or the main-push placeholder 0.0.0-push.<sha7>, does
// not parse and is always admitted.
package hubversion

import (
	_ "embed"

	"regexp"
	"strconv"
	"strings"
)

//go:embed min_version
var minVersion string

// Min returns the embedded minimum client version.
func Min() string { return strings.TrimSuffix(minVersion, "\n") }

// init fails fast on a malformed min_version: a bad embedded minimum would
// otherwise silently admit every client, so any binary or test importing this
// package panics at start-up instead.
func init() {
	if _, ok := parse(Min()); !ok {
		panic("hubversion: embedded min_version " + strconv.Quote(Min()) + " is not an X.Y.Z release version")
	}
}

var releaseRE = regexp.MustCompile(`^([0-9]+)\.([0-9]+)\.([0-9]+)(-nightly\.([0-9]{14})(\.[0-9a-f]{7})?)?$`)

type release struct {
	parts [3]int
	// stamp is the nightly's 14-digit UTC stamp; empty for a stable release.
	stamp string
}

func parse(v string) (release, bool) {
	m := releaseRE.FindStringSubmatch(strings.TrimPrefix(v, "v"))
	if m == nil {
		return release{}, false
	}
	var r release
	for i := range r.parts {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return release{}, false
		}
		r.parts[i] = n
	}
	r.stamp = m[5]
	return r, true
}

// Compare orders two release versions: order is -1, 0 or 1 as a is before,
// equal to or after b. ok is false unless both parse. A leading "v" is
// ignored, so v0.8.0 equals 0.8.0. X, Y and Z compare
// numerically; for an equal X.Y.Z a nightly precedes the stable release
// (nightlies are cut ahead of the release they lead to) and two nightlies
// order by stamp. The sha7 never participates.
func Compare(a, b string) (order int, ok bool) {
	ra, okA := parse(a)
	rb, okB := parse(b)
	if !okA || !okB {
		return 0, false
	}
	for i := range ra.parts {
		if ra.parts[i] != rb.parts[i] {
			return sign(ra.parts[i] - rb.parts[i]), true
		}
	}
	switch {
	case ra.stamp == rb.stamp:
		return 0, true
	case ra.stamp == "":
		return 1, true
	case rb.stamp == "":
		return -1, true
	}
	return strings.Compare(ra.stamp, rb.stamp), true
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// Admits reports whether a client of version client may register with a hub
// whose minimum is minimum. A client or minimum that does not parse (a dev
// build, a main-push build) is always admitted.
func Admits(minimum, client string) bool {
	order, ok := Compare(client, minimum)
	return !ok || order >= 0
}
