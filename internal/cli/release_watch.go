package cli

import (
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

// releaseWatchFor is the seam runConduct builds its release watch through.
var releaseWatchFor = buildReleaseWatch

// buildReleaseWatch wraps the reload source watch in the release watch. The
// release watch is on only when the operator opted in with the local-only
// [update] auto_update = true; [reload] enabled alone never turns it on, so a
// loop that reloads on local source or binary changes does not fetch
// releases. It also needs a reload source watch to restart onto the swapped
// binary (source non-nil: [reload] enabled and no --no-reload) and a release
// build. It always targets the user scope only; neither the source checkout
// nor a consumer checkout is ever reconciled.
func buildReleaseWatch(source *reload.SourceWatch, opts options, cfg config.Config) reload.Poller {
	if !cfg.Update.AutoUpdate || source == nil || !update.WatchEligible(version) {
		return source
	}
	rs, err := resolveDetectedScope(opts)
	if err != nil {
		stderrQuietly(fmt.Sprintf("release watch off: %v", err))
		return source
	}
	userTarget, err := resolveUserTarget(rs.layout)
	if err != nil {
		stderrQuietly(fmt.Sprintf("release watch off: %v", err))
		return source
	}
	ch, err := channelFromConfig(cfg)
	if err != nil {
		stderrQuietly(fmt.Sprintf("release watch off: %v", err))
		return source
	}
	if runningNightlyOnStable(ch) {
		stderrQuietly("release watch: " + nightlyOnStableNotice())
	}
	repoRoot := ""
	if rs.inRepo {
		repoRoot = rs.layout.RepoRoot
	}
	isSource := config.IsLotanSource(rs.layout)
	req := update.Request{
		Current:  version,
		RepoRoot: repoRoot,
		Targets:  []install.Target{userTarget},
		Channel:  ch,
		BeforeReconcile: func() error {
			_, err := install.MigrateUserLayout(rs.layout)
			return err
		},
		AfterReconcile: func() error {
			var errs []error
			replaced, err := rerenderRegisteredConsumers(rs.layout.HomeDir)
			for _, r := range replaced {
				stderrQuietly(term.ScrubTerminalText(config.Program + ": release watch: " + r.Message()))
			}
			if err != nil {
				errs = append(errs, err)
			}
			if !isSource && rs.inRepo {
				roots := assetroots.Resolve(cfg, rs.layout)
				if _, err := install.RetireCheckoutInstall(roots, hasLiveRun(cfg)); err != nil {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		},
	}
	return update.NewReleaseWatch(source, req, stderrQuietly)
}

// runningNightlyOnStable reports whether this binary is a nightly build while
// ch is stable: the channel is a property of the installed binary, and the
// never-downgrade rule keeps the nightly until a newer stable is published.
func runningNightlyOnStable(ch update.Channel) bool {
	if ch != update.ChannelStable {
		return false
	}
	v, err := update.ParseVersion(version)
	return err == nil && update.IsNightly(v)
}

// nightlyOnStableNotice is the one-line notice shared by the release watch and
// `shachar update` when a nightly binary stays on the stable channel.
func nightlyOnStableNotice() string {
	return fmt.Sprintf("running nightly %s on the stable channel; it stays until a newer stable release is published (updates never downgrade)", version)
}

// channelFromConfig resolves the [update] channel: unset means stable.
func channelFromConfig(cfg config.Config) (update.Channel, error) {
	if cfg.Update.Channel == "" {
		return update.ChannelStable, nil
	}
	return update.ParseChannel(cfg.Update.Channel)
}
