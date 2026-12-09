//go:build !linux

package evalcore

// becomeSubreaper is a no-op off Linux: there is no child subreaper, so a
// trial is torn down by killing its process group only, and a descendant
// that left the group (setsid) is not reached.
func becomeSubreaper() error { return nil }

// reapOrphans is a no-op off Linux; see becomeSubreaper.
func reapOrphans() {}
