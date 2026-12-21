package hubcmd

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// vaultBroker is the dispatcher's per-lease worker-token broker, or nil when
// the config has no [vault]. Without a worker policy the broker mints nothing
// but still revokes orphaned accessors.
func (c SupervisorConfig) vaultBroker(leaseTTL time.Duration) *hubvault.Broker {
	if c.Vault == nil {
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
type mirrorReleaseTags struct {
	mirrors *hubcloseout.Mirrors
	// synthesize lets a repository with no git_remote_url be read from its
	// owner/repo over HTTPS (a server forge is configured); without it such a
	// repository has no remote to read.
	synthesize bool
}

var _ hubsupervisor.ReleaseTags = mirrorReleaseTags{}

// LatestReleaseTag implements hubsupervisor.ReleaseTags: the highest released
// semver tag, "" when the repository has none or no remote to read.
func (m mirrorReleaseTags) LatestReleaseTag(ctx context.Context, repo hubstore.Repo) (string, error) {
	if !m.synthesize && strings.TrimSpace(repo.GitRemoteURL) == "" {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var tag string
	err := m.mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
		res, err := runner.Run([]string{"git", "-C", path, "ls-remote", "--tags", "--refs", "origin"}, process.Options{})
		if err != nil {
			return err
		}
		tag = highestReleaseTag(res.Stdout)
		return nil
	})
	return tag, err
}

// releaseSemverTag matches a plain released semver tag (optional path prefix
// and "v"; no prerelease or build suffix), the same grammar as
// releasetrain.IsMajorMinorZeroTag.
var releaseSemverTag = regexp.MustCompile(`^(?:[^/\s]+/)*v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// highestReleaseTag picks the newest released tag from `git ls-remote --tags
// --refs` output by numeric (major, minor, patch). Tags that are not plain
// semver (prereleases, other schemes) are ignored; equal versions under
// different prefixes resolve to the shortest, then lexicographically least
// tag so the choice is deterministic. "" when none qualifies.
func highestReleaseTag(lsRemote string) string {
	var best string
	var bestV [3]uint64
	for line := range strings.SplitSeq(lsRemote, "\n") {
		_, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		tag := strings.TrimPrefix(strings.TrimSpace(ref), "refs/tags/")
		if !ok || tag == strings.TrimSpace(ref) {
			continue
		}
		m := releaseSemverTag.FindStringSubmatch(tag)
		if m == nil {
			continue
		}
		var v [3]uint64
		valid := true
		for i := range v {
			n, err := strconv.ParseUint(m[i+1], 10, 64)
			if err != nil {
				valid = false
				break
			}
			v[i] = n
		}
		if !valid {
			continue
		}
		if best == "" || slices.Compare(v[:], bestV[:]) > 0 ||
			(v == bestV && (len(tag) < len(best) || (len(tag) == len(best) && tag < best))) {
			best, bestV = tag, v
		}
	}
	return best
}

// errNoServerForge is what the server's forge callbacks return when no server
// forge ([forge] or --forge-*) is configured. lotan-server never falls back to
// the gh CLI.
var errNoServerForge = errors.New("hubcmd: no server forge is configured")

// mirrorsFor configures the mirrors' git-over-HTTPS access for a server forge:
// the host to synthesize remotes on, the token source and the extra CAs. With
// no forge it leaves them as they are.
func mirrorsFor(m *hubcloseout.Mirrors, client *hubforge.Client, fc hubforge.Config) {
	if client == nil {
		return
	}
	m.ForgeHost = client.Host()
	m.TokenFunc = client.Token
	m.CACert = fc.CACert
	m.CAPath = fc.CAPath
}

// supervisorForge is the supervisor client of a repository: the pure-Go forge
// client, or an explicit error when none is configured.
func supervisorForge(client *hubforge.Client) func(hubstore.Repo) (supervisorforge.Client, error) {
	return func(repo hubstore.Repo) (supervisorforge.Client, error) {
		if client == nil {
			return nil, errNoServerForge
		}
		return client.SupervisorClient(repo)
	}
}

// supervisorHost builds the server-hosted flow host: the Vault renewal flow,
// the release-train watcher and the held-PR branch syncer the config enables
// (with forgeClient, the flows' supervisor forge is that pure-Go client;
// without it, an explicit unconfigured error), delivering wakes to the
// connected supervisors through sink. Watcher- and syncer-driven release-train
// changes publish their SSE updates through changes.
func supervisorHost(c SupervisorConfig, forgeClient *hubforge.Client, st hubstore.Store, mirrors *hubcloseout.Mirrors, sink hubsupervisor.WakeSink, changes *hubserver.Registry, log *slog.Logger) (*hubsupervisor.Host, error) {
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
			Forges: hubsupervisor.DirectForges{Repos: st, Forge: supervisorForge(forgeClient)},
			Trains: st,
		},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Log:      log,
	}
	if c.ReleaseWatch {
		o.Watcher = &hubsupervisor.ReleaseTrainWatcher{
			Store: st,
			Tags:  mirrorReleaseTags{mirrors: mirrors, synthesize: forgeClient != nil},
			Audit: st,
			OnChange: func(hubRepoID string) {
				changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
		}
		o.WatchInterval = c.ReleaseWatchInterval
	}
	if forgeClient != nil && c.SyncHeldPRs {
		o.BranchSync = &hubsupervisor.BranchSyncer{
			Store: st,
			Forge: forgeClient.PullRequests(),
			Deps:  c.Dependencies,
			OnChange: func(hubRepoID string) {
				changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
			Log: log,
		}
		o.BranchSyncInterval = c.SyncInterval
	}
	return hubsupervisor.New(o)
}
