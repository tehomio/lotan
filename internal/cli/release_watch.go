package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

// releaseWatchFor is the seam runConduct builds its release watch through.
var releaseWatchFor = buildReleaseWatch

// fleetFollow is a loop's part in following the hub's version target
// ([update] follow = "hub"): the follower its release watch steps and its hub
// client offers targets to, and the drain gate the hub client applies to a
// worker's advertised capacity.
type fleetFollow struct {
	follower *update.Follower
	drain    *hubclient.Drain
}

// offer is the hub client's OnFleetTarget: it stores a newer target, and a
// refused one is reported through warn.
func (f *fleetFollow) offer(warn func(string)) func(*hubpb.FleetTarget) {
	return func(t *hubpb.FleetTarget) {
		if err := f.follower.Offer(hubclient.FleetTarget(t)); err != nil {
			warn("fleet target refused: " + err.Error())
		}
	}
}

// fleetFollowFor is the seam runConduct builds its hub follow through.
var fleetFollowFor = buildFleetFollow

// buildFleetFollow builds the loop's hub follow when the operator opted in
// with the local-only [update] follow = "hub"; nil otherwise. Like the release
// watch it needs the reload source watch (to restart onto the binary the
// updater swaps) and a release build. hw is the loop's hub worker, whose
// leases the drain waits for; nil for a standalone loop, which drains at
// once.
func buildFleetFollow(source *reload.SourceWatch, opts options, cfg config.Config, hw *scheduler.HubWorker) *fleetFollow {
	if cfg.Update.Follow != config.UpdateFollowHub {
		return nil
	}
	if source == nil || !update.WatchEligible(version) {
		stderrQuietly("hub follow off: following the hub's version needs the reload watch ([reload] enabled and no --no-reload) and a release build")
		return nil
	}
	rs, err := resolveDetectedScope(opts)
	if err != nil {
		stderrQuietly(fmt.Sprintf("hub follow off: %v", err))
		return nil
	}
	userTarget, err := resolveUserTarget(rs.layout)
	if err != nil {
		stderrQuietly(fmt.Sprintf("hub follow off: %v", err))
		return nil
	}
	repoRoot := ""
	if rs.inRepo {
		repoRoot = rs.layout.RepoRoot
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		stderrQuietly(fmt.Sprintf("hub follow off: %v", err))
		return nil
	}
	var w hubclient.Worker
	if hw != nil {
		w = hw
	}
	drain := hubclient.NewDrain(w)
	follower := update.NewFollower(update.FollowOptions{
		Dir:         layout.GlobalDir(),
		Role:        update.FollowLoop,
		Repo:        hubclient.RepoName(context.Background(), cfg.RepoRoot),
		RepoHomeDir: layout.RepoDir,
		Request: update.Request{
			Current: version, RepoRoot: repoRoot, Targets: []install.Target{userTarget},
			KeepSnapshots: cfg.Update.RollbackKeepSnapshots,
		},
		Drain:      drain,
		Notify:     stderrQuietly,
		Interval:   followInterval,
		SkipAssets: skipAssetReconcile,
	})
	return &fleetFollow{follower: follower, drain: drain}
}

// buildReleaseWatch wraps the reload source watch in the release watch. With
// a hub follow (fleet non-nil) it is the follow watch instead, which never
// fetches a release by itself and installs only the hub's target. The
// release watch is on only when the operator opted in with the local-only
// [update] auto_update = true; [reload] enabled alone never turns it on, so a
// loop that reloads on local source or binary changes does not fetch
// releases. It also needs a reload source watch to restart onto the swapped
// binary (source non-nil: [reload] enabled and no --no-reload) and a release
// build. It always targets the user scope only; neither the source checkout
// nor a consumer checkout is ever reconciled.
func buildReleaseWatch(source *reload.SourceWatch, opts options, cfg config.Config, fleet *fleetFollow) reload.Poller {
	if fleet != nil {
		return update.NewFollowWatch(source, fleet.follower, stderrQuietly)
	}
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
