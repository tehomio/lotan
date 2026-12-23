package config

import (
	"github.com/tehomio/lotan/internal/errs"
)

// Update is which published shachar releases this fleet's binary follows
// (`shachar update` and the loop's release watch). The whole table is
// local-only (refuseCommittedLocalOnly): which binary a workstation runs is
// never a committed decision.
type Update struct {
	// Channel is "stable" (default: stable releases only) or "nightly" (stable
	// releases plus the nightly prereleases cut from main).
	Channel string `toml:"channel"`
	// AutoUpdate turns on the loop's hourly release watch, which swaps the
	// installed binary for a newer published release (default false). It is
	// independent of [reload] enabled: reloading on a local source or binary
	// change never implies fetching releases.
	AutoUpdate bool `toml:"auto_update"`
	// SoakSeconds is the post-update soak a supervised rollout watches before
	// it keeps a new binary, 0..1800 (default 0: health checks only).
	SoakSeconds int `toml:"soak_seconds"`
	// RollbackKeepSnapshots is how many pre-upgrade rollback snapshots are
	// retained under $XDG_STATE_HOME/lotan/rollback, 1..10 (default 3).
	RollbackKeepSnapshots int `toml:"rollback_keep_snapshots"`
}

const (
	// UpdateChannelStable follows stable releases only.
	UpdateChannelStable = "stable"
	// UpdateChannelNightly follows stable releases plus nightly prereleases.
	UpdateChannelNightly = "nightly"
)

// Bounds and defaults of [update] soak_seconds and rollback_keep_snapshots.
const (
	MaxUpdateSoakSeconds         = 1800
	DefaultRollbackKeepSnapshots = 3
	MaxRollbackKeepSnapshots     = 10
)

// DefaultUpdate returns the built-in [update] defaults.
func DefaultUpdate() Update {
	return Update{Channel: UpdateChannelStable, RollbackKeepSnapshots: DefaultRollbackKeepSnapshots}
}

// validateUpdate refuses any channel but the two exact spellings and an
// out-of-range soak or snapshot retention.
func validateUpdate(section Update) (Update, error) {
	switch section.Channel {
	case UpdateChannelStable, UpdateChannelNightly:
	default:
		return Update{}, errs.Configf("update.channel must be %q or %q, got %q",
			UpdateChannelStable, UpdateChannelNightly, section.Channel)
	}
	if section.SoakSeconds < 0 || section.SoakSeconds > MaxUpdateSoakSeconds {
		return Update{}, errs.Configf("update.soak_seconds must be an integer from 0 to %d", MaxUpdateSoakSeconds)
	}
	if section.RollbackKeepSnapshots < 1 || section.RollbackKeepSnapshots > MaxRollbackKeepSnapshots {
		return Update{}, errs.Configf("update.rollback_keep_snapshots must be an integer from 1 to %d", MaxRollbackKeepSnapshots)
	}
	return section, nil
}
