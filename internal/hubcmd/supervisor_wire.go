package hubcmd

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// vaultBroker is the dispatcher's per-lease worker-token broker, or nil when
// the config names no worker policy (no lease gets a token).
func (c SupervisorConfig) vaultBroker(leaseTTL time.Duration) *hubvault.Broker {
	if c.Vault == nil || c.WorkerPolicy == nil {
		return nil
	}
	ttl := c.WorkerTokenTTL
	if ttl <= 0 {
		ttl = leaseTTL + workerTokenTTLMargin
	}
	return &hubvault.Broker{Client: c.Vault, Policy: c.WorkerPolicy, TTL: ttl}
}

// deployer is the trusted deploy executor of the Hub's deploy route, or nil
// when no adapter is declared.
func (c SupervisorConfig) deployer() hubserver.Deployer {
	if len(c.Adapters) == 0 {
		return nil
	}
	e := &hubdeploy.Executor{Adapters: c.Adapters}
	if c.Vault != nil {
		e.Vault = vaultMinter{c.Vault}
	}
	return e
}

// vaultMinter adapts the server's Vault client to the deploy executor's
// per-run token minter.
type vaultMinter struct{ c *hubvault.Client }

func (m vaultMinter) Mint(ctx context.Context, policy, displayName string, ttl time.Duration) (hubdeploy.VaultToken, error) {
	t, err := m.c.MintLeaseToken(ctx, hubvault.MintRequest{Policy: policy, TTL: ttl, DisplayName: displayName})
	if err != nil {
		return hubdeploy.VaultToken{}, err
	}
	return hubdeploy.VaultToken{Token: t.Token, Accessor: t.Accessor, Address: t.Address, Namespace: t.Namespace}, nil
}

func (m vaultMinter) Revoke(ctx context.Context, accessor string) error {
	return m.c.RevokeAccessor(ctx, accessor)
}

// mirrorReleaseTags reads a repository's newest release tag from its bare
// mirror's remote.
type mirrorReleaseTags struct{ mirrors *hubcloseout.Mirrors }

var _ hubsupervisor.ReleaseTags = mirrorReleaseTags{}

// LatestReleaseTag implements hubsupervisor.ReleaseTags: the highest tag by
// version order, "" when the repository has none or no remote to read.
func (m mirrorReleaseTags) LatestReleaseTag(ctx context.Context, repo hubstore.Repo) (string, error) {
	if strings.TrimSpace(repo.GitRemoteURL) == "" {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var tag string
	err := m.mirrors.With(repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "ls-remote", "--tags", "--refs", "--sort=-v:refname", "origin"}, process.Options{})
		if err != nil {
			return err
		}
		line, _, _ := strings.Cut(strings.TrimSpace(res.Stdout), "\n")
		if _, ref, ok := strings.Cut(line, "\t"); ok {
			tag = strings.TrimSpace(strings.TrimPrefix(ref, "refs/tags/"))
		}
		return nil
	})
	return tag, err
}

// pullRequests is the Hub's PR route backend: gh runs from the repository's
// bare mirror with the server's forge credentials.
func pullRequests(mirrors *hubcloseout.Mirrors) hubserver.PullRequests {
	return hubserver.MirrorPullRequests{Mirrors: mirrors, Forge: serverForge}
}

func serverForge(hubstore.Repo) (supervisorforge.Client, error) {
	return supervisorforge.NewGH(config.DefaultForge(), nil), nil
}

// supervisorHost builds the server-hosted flow host: the Vault renewal flow
// and the release-train watcher the config enables, delivering wakes to the
// connected supervisors through sink.
func supervisorHost(c SupervisorConfig, st hubstore.Store, mirrors *hubcloseout.Mirrors, sink hubsupervisor.WakeSink, log *slog.Logger) (*hubsupervisor.Host, error) {
	sup := config.DefaultSupervisor()
	if c.VaultRenewInterval > 0 {
		sup.Vault.RenewIntervalMinutes = int(c.VaultRenewInterval / time.Minute)
	}
	var flows []supervisorflows.Flow
	if c.VaultFlow && c.Vault != nil {
		flows = append(flows, &hubsupervisor.VaultFlow{Renewer: c.Vault})
	}
	o := hubsupervisor.Options{
		Config: sup,
		Flows:  flows,
		Forge: hubsupervisor.ServerForge{
			Forges: hubsupervisor.MirrorForges{Repos: st, Mirrors: mirrors, Forge: serverForge},
			Trains: st,
		},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Log:      log,
	}
	if c.ReleaseWatch {
		o.Watcher = &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: mirrorReleaseTags{mirrors}}
		o.WatchInterval = c.ReleaseWatchInterval
	}
	return hubsupervisor.New(o)
}
