package config

import (
	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// Update is which published shachar releases this fleet's binary follows
// (`shachar update` and the loop's release watch).
type Update struct {
	// Channel is "stable" (default: stable releases only) or "nightly" (stable
	// releases plus the nightly prereleases cut from main). Local-layer only:
	// see refuseCommittedUpdateChannel.
	Channel string `toml:"channel"`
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

// refuseCommittedUpdateChannel refuses a committed layer that sets
// update.channel, in any TOML spelling (table, dotted key, inline table),
// whatever the value's type, before anything in it is decoded: the channel is
// a per-fleet opt-in, and one merged line must not move every fleet on the
// repository onto nightlies.
func refuseCommittedUpdateChannel(md toml.MetaData, path string) error {
	if md.IsDefined("update", "channel") {
		return errs.Configf("%s: update.channel may only be set in the local layer (%s), not in the committed %s",
			path, LocalLayerName, NeutralConfigRelPath)
	}
	return nil
}
