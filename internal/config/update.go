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
}

const (
	// UpdateChannelStable follows stable releases only.
	UpdateChannelStable = "stable"
	// UpdateChannelNightly follows stable releases plus nightly prereleases.
	UpdateChannelNightly = "nightly"
)

// DefaultUpdate returns the built-in [update] defaults.
func DefaultUpdate() Update { return Update{Channel: UpdateChannelStable} }

// validateUpdate refuses any channel but the two exact spellings.
func validateUpdate(section Update) (Update, error) {
	switch section.Channel {
	case UpdateChannelStable, UpdateChannelNightly:
		return section, nil
	}
	return Update{}, errs.Configf("update.channel must be %q or %q, got %q",
		UpdateChannelStable, UpdateChannelNightly, section.Channel)
}
