package update

import (
	"fmt"
	"regexp"
)

// Release channels.
//
// The nightly pipeline publishes GitHub prereleases versioned
// <X.Y.(Z+1)>-nightly.<UTC committer timestamp>.<sha7>, where X.Y.Z is the
// last stable release. Semver §11 orders such a version above X.Y.Z (a
// prerelease of a higher core) and below the next stable X.Y.(Z+1) (a
// prerelease sorts below its own release), so a nightly never outranks the
// stable that eventually supersedes it. The 14-digit timestamp is a numeric
// identifier, so nightlies of one base order by commit time.

// Channel selects which published shachar releases an update may move to.
type Channel string

const (
	// ChannelStable follows non-draft, non-prerelease X.Y.Z releases only (the default).
	ChannelStable Channel = "stable"
	// ChannelNightly follows stable releases plus nightly-shaped prereleases.
	ChannelNightly Channel = "nightly"
)

// ParseChannel accepts exactly "stable" or "nightly" (case-sensitive, no trimming).
func ParseChannel(s string) (Channel, error) {
	switch Channel(s) {
	case ChannelStable:
		return ChannelStable, nil
	case ChannelNightly:
		return ChannelNightly, nil
	}
	return "", fmt.Errorf("unknown release channel %q (want %q or %q)", s, ChannelStable, ChannelNightly)
}

var (
	nightlyStampRE = regexp.MustCompile(`^[0-9]{14}$`)
	nightlySHARE   = regexp.MustCompile(`^[0-9a-f]{7}$`)
)

// IsNightly reports whether v has the nightly prerelease shape the nightly
// pipeline produces: X.Y.Z-nightly.<14 ASCII digits>.<7 lowercase hex>.
func IsNightly(v Version) bool {
	return len(v.Pre) == 3 && v.Pre[0] == "nightly" &&
		nightlyStampRE.MatchString(v.Pre[1]) && nightlySHARE.MatchString(v.Pre[2])
}
