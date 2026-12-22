package hubcmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// repoLookupTimeout bounds synchronous store lookups inside flow callbacks
// that carry no context.
const repoLookupTimeout = 5 * time.Second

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

// deployExecutor builds the trusted deploy executor, or nil when no adapter is
// declared.
func (c SupervisorConfig) deployExecutor() *hubdeploy.Executor {
	if len(c.Adapters) == 0 {
		return nil
	}
	e := &hubdeploy.Executor{Adapters: c.Adapters}
	if c.Vault != nil {
		e.Vault = vaultMinter{c.Vault}
	}
	return e
}

// deployer is the trusted deploy executor of the Hub's deploy route, or nil
// when no adapter is declared.
func (c SupervisorConfig) deployer() hubserver.Deployer {
	exec := c.deployExecutor()
	if exec == nil {
		return nil
	}
	return exec
}

// webhookRegistry returns the configured alert webhook registry, or nil when
// alerts or webhooks are not enabled.
func (c SupervisorConfig) webhookRegistry(repos hubsupervisor.RepoStore) *hubsupervisor.WebhookRegistry {
	if !c.AlertsFlow || len(c.Webhooks) == 0 {
		return nil
	}
	return &hubsupervisor.WebhookRegistry{
		Repos:    repos,
		Webhooks: c.Webhooks,
	}
}

// alertWebhookHandler bridges hubserver's AlertWebhookHandler to the
// WebhookRegistry and late-bound hubsupervisor.Host.
type alertWebhookHandler struct {
	reg  *hubsupervisor.WebhookRegistry
	host func() *hubsupervisor.Host
}

var _ hubserver.AlertWebhookHandler = (*alertWebhookHandler)(nil)

func (h *alertWebhookHandler) Authenticate(ctx context.Context, source, token string) (bool, error) {
	return h.reg.Authenticate(ctx, source, token)
}

func (h *alertWebhookHandler) AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	return h.reg.AllowsSupervisor(ctx, source, allowsRepo)
}

func (h *alertWebhookHandler) Ingest(ctx context.Context, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error) {
	host := h.host()
	if host == nil {
		return supervisorflows.AlertsIngestResult{Received: len(msgs)}, errors.New("hubcmd: supervisor host is not initialized")
	}
	defChannel := h.reg.Channel(source)
	filled := make([]supervisorflows.AlertsFeedMessage, len(msgs))
	copy(filled, msgs)
	for i := range filled {
		if filled[i].ChannelID == "" && filled[i].ChannelName == "" {
			filled[i].ChannelID = defChannel
			filled[i].ChannelName = defChannel
		}
	}
	return host.IngestAlertWebhook(ctx, source, filled)
}

// rotateExecutor builds the trusted security rotation executor, or nil when no
// rotation rules are declared.
func (c SupervisorConfig) rotateExecutor() *hubrotate.Executor {
	if len(c.RotationRules) == 0 {
		return nil
	}
	rules := make(map[string]hubrotate.RotationRuleConfig, len(c.RotationRules))
	for name, spec := range c.RotationRules {
		rc := spec.Config
		rc.Repos = slices.Clone(spec.Repos)
		rules[name] = rc
	}
	e := &hubrotate.Executor{
		Adapters: c.RotationAdapters,
		Rules:    rules,
	}
	if c.Vault != nil {
		e.Vault = c.Vault
	}
	return e
}

// securityWebhookRegistry returns the configured security-ingest webhook
// registry, or nil when no security webhooks are configured.
func (c SupervisorConfig) securityWebhookRegistry(repos hubsupervisor.RepoStore) *hubsupervisor.SecurityWebhookRegistry {
	if len(c.SecurityWebhooks) == 0 {
		return nil
	}
	return &hubsupervisor.SecurityWebhookRegistry{
		Repos:    repos,
		Webhooks: c.SecurityWebhooks,
	}
}

// securityWebhookHandler bridges hubserver.SecurityWebhookHandler to the
// SecurityWebhookRegistry and late-bound hubsupervisor.Host.
type securityWebhookHandler struct {
	reg  *hubsupervisor.SecurityWebhookRegistry
	host func() *hubsupervisor.Host
}

var _ hubserver.SecurityWebhookHandler = (*securityWebhookHandler)(nil)

func (h *securityWebhookHandler) Authenticate(ctx context.Context, source, token string) (bool, error) {
	return h.reg.Authenticate(ctx, source, token)
}

func (h *securityWebhookHandler) AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	return h.reg.AllowsSupervisor(ctx, source, allowsRepo)
}

func (h *securityWebhookHandler) AllowsRepo(ctx context.Context, source string, repo hubstore.Repo) bool {
	return h.reg.AllowsRepo(ctx, source, repo)
}

func (h *securityWebhookHandler) Format(source string) string {
	return h.reg.Format(source)
}

func (h *securityWebhookHandler) Ingest(ctx context.Context, hubRepoID, source string, findings []security.Finding) (hubserver.SecurityIngestOutcome, error) {
	host := h.host()
	if host == nil {
		return hubserver.SecurityIngestOutcome{Received: len(findings)}, errors.New("hubcmd: supervisor host is not initialized")
	}
	res, err := host.IngestSecurityFindings(ctx, hubRepoID, source, findings)
	return hubserver.SecurityIngestOutcome{
		Received:   res.Received,
		Stored:     res.Stored,
		FindingIDs: res.FindingIDs,
	}, err
}

func (c SupervisorConfig) securityOverride(repo hubstore.Repo) *hubsupervisor.SecurityRepoOverride {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return nil
	}
	if ov.Security != nil {
		return ov.Security
	}
	if len(ov.Guardrails.NeverUnattended) > 0 {
		return &hubsupervisor.SecurityRepoOverride{Guardrails: ov.Guardrails}
	}
	return nil
}

func (c SupervisorConfig) securityRotationRules(repo hubstore.Repo) []supervisorflows.SecurityRotationRule {
	if len(c.RotationRules) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.RotationRules))
	for name := range c.RotationRules {
		names = append(names, name)
	}
	slices.Sort(names)
	var out []supervisorflows.SecurityRotationRule
	for _, name := range names {
		spec := c.RotationRules[name]
		if len(spec.Repos) > 0 && !ruleMatchesRepo(spec.Repos, repo) {
			continue
		}
		out = append(out, supervisorflows.SecurityRotationRule{
			Name:           name,
			Backend:        string(spec.Config.Backend),
			TargetRef:      spec.TargetRef,
			AutoRotate:     spec.Config.AutoRotate,
			Cooldown:       spec.Config.EffectiveCooldown(),
			RotateInterval: spec.Config.RotateInterval,
			SecretTypes:    slices.Clone(spec.SecretTypes),
			Paths:          slices.Clone(spec.Paths),
		})
	}
	return out
}

func ruleMatchesRepo(repos []string, repo hubstore.Repo) bool {
	for _, r := range repos {
		if strings.EqualFold(r, repo.HubRepoID) || (repo.RepoName != "" && strings.EqualFold(r, repo.RepoName)) {
			return true
		}
	}
	return false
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

func (c SupervisorConfig) repoOverride(repo hubstore.Repo) (RepoOverride, bool) {
	if len(c.Repos) == 0 {
		return RepoOverride{}, false
	}
	if id := strings.ToLower(strings.TrimSpace(repo.HubRepoID)); id != "" {
		if ov, ok := c.Repos[id]; ok {
			return ov, true
		}
	}
	if name := strings.ToLower(strings.TrimSpace(repo.RepoName)); name != "" {
		if ov, ok := c.Repos[name]; ok {
			return ov, true
		}
	}
	return RepoOverride{}, false
}

func (c SupervisorConfig) repoGuardrails(repo hubstore.Repo) config.Guardrails {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return config.Guardrails{}
	}
	return config.Guardrails{NeverUnattended: slices.Clone(ov.Guardrails.NeverUnattended)}
}

func (c SupervisorConfig) guardrailsForRepoRef(repos hubsupervisor.RepoStore) func(repoRef string) config.Guardrails {
	if len(c.Repos) == 0 {
		return nil
	}
	return func(repoRef string) config.Guardrails {
		norm := strings.ToLower(strings.TrimSpace(repoRef))
		if norm == "" {
			return config.Guardrails{}
		}
		if ov, ok := c.Repos[norm]; ok {
			return config.Guardrails{NeverUnattended: slices.Clone(ov.Guardrails.NeverUnattended)}
		}
		if repos != nil {
			ctx, cancel := context.WithTimeout(context.Background(), repoLookupTimeout)
			defer cancel()
			if repo, err := repos.GetRepo(ctx, strings.TrimSpace(repoRef)); err == nil {
				return c.repoGuardrails(repo)
			}
		}
		return config.Guardrails{}
	}
}

func (c SupervisorConfig) closeoutPolicy(repo hubstore.Repo) hubsupervisor.CloseoutRepoPolicy {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return hubsupervisor.CloseoutRepoPolicy{}
	}
	return ov.Closeout
}

func (c SupervisorConfig) renovateOverride(repo hubstore.Repo) *hubsupervisor.RenovateRepoOverride {
	ov, ok := c.repoOverride(repo)
	if !ok {
		return nil
	}
	if ov.Renovate != nil {
		return ov.Renovate
	}
	if len(ov.Guardrails.NeverUnattended) > 0 {
		return &hubsupervisor.RenovateRepoOverride{Guardrails: ov.Guardrails}
	}
	return nil
}

func (c SupervisorConfig) deployPolicy(repo hubstore.Repo) hubsupervisor.DeployRepoPolicy {
	ov, _ := c.repoOverride(repo)
	adapterName := ov.Deploy.Adapter
	if adapterName == "" {
		adapterName = c.DefaultDeployAdapter
	}
	var extra []string
	if ac, ok := c.Adapters[adapterName]; ok && len(ac.BlastPatterns) > 0 {
		extra = slices.Clone(ac.BlastPatterns)
	}
	return hubsupervisor.DeployRepoPolicy{
		Enabled:         ov.Deploy.Enabled,
		RequireApproval: ov.Deploy.RequireApproval,
		NeverUnattended: slices.Clone(ov.Guardrails.NeverUnattended),
		ExtraPatterns:   extra,
	}
}

func (c SupervisorConfig) deployAdapterForRepo(repos hubsupervisor.RepoStore) func(hubRepoID, bead string) string {
	return func(hubRepoID, _ string) string {
		norm := strings.ToLower(strings.TrimSpace(hubRepoID))
		if ov, ok := c.Repos[norm]; ok && ov.Deploy.Adapter != "" {
			return ov.Deploy.Adapter
		}
		if repos != nil && len(c.Repos) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), repoLookupTimeout)
			defer cancel()
			if repo, err := repos.GetRepo(ctx, hubRepoID); err == nil {
				if ov, ok := c.repoOverride(repo); ok && ov.Deploy.Adapter != "" {
					return ov.Deploy.Adapter
				}
			}
		}
		return c.DefaultDeployAdapter
	}
}

func fixBeadTrackerOpener(trackers hubdispatch.TrackerFunc) func(hubstore.Repo) (hubsupervisor.FixBeadTracker, error) {
	if trackers == nil {
		return nil
	}
	return func(repo hubstore.Repo) (hubsupervisor.FixBeadTracker, error) {
		cli, err := trackers(repo)
		if err != nil {
			return nil, err
		}
		ft, ok := cli.(hubsupervisor.FixBeadTracker)
		if !ok {
			return nil, fmt.Errorf("tracker for %s does not support creating fix beads", repo.HubRepoID)
		}
		return ft, nil
	}
}

// hubServerBridge is the subset of *hubserver.Server needed by supervisorHost.
type hubServerBridge interface {
	hubsupervisor.WakeSink
	hubsupervisor.Caller
}

var _ hubServerBridge = (*hubserver.Server)(nil)

// supervisorHostDeps groups the runtime dependencies wired into supervisorHost.
type supervisorHostDeps struct {
	Forge            *hubforge.Client
	Store            hubstore.Store
	Mirrors          *hubcloseout.Mirrors
	Trackers         hubdispatch.TrackerFunc
	Dispatcher       hubsupervisor.DispatcherWaker
	Server           hubServerBridge
	Changes          *hubserver.Registry
	Webhooks         *hubsupervisor.WebhookRegistry
	SecurityWebhooks *hubsupervisor.SecurityWebhookRegistry
	SecurityAdapter  *hubsupervisor.HubSecurityAdapter
	Log              *slog.Logger
}

// supervisorHost builds the server-hosted flow host for all enabled flows
// (vault, alerts, unblock, closeout, renovate, deploy) and the release-train
// watcher, delivering wakes to connected supervisors through deps.Server and
// publishing SSE updates through deps.Changes.
func supervisorHost(c SupervisorConfig, deps supervisorHostDeps) (*hubsupervisor.Host, error) {
	sup := c.Supervisor
	counters := &hubsupervisor.Counters{Store: deps.Store}
	serverForge := hubsupervisor.ServerForge{
		Forges: hubsupervisor.DirectForges{Repos: deps.Store, Forge: supervisorForge(deps.Forge)},
		Trains: deps.Store,
	}
	serviceRelay := hubsupervisor.ServiceRelay{Caller: deps.Server}
	relay := &hubsupervisor.HubActionRelay{
		Relay:             serviceRelay,
		Store:             deps.Store,
		Registry:          deps.Changes,
		Trackers:          deps.Trackers,
		Wake:              deps.Dispatcher,
		Guardrails:        c.Guardrails,
		GuardrailsForRepo: c.repoGuardrails,
	}

	var flows []supervisorflows.Flow
	if c.VaultFlow && c.Vault != nil {
		flows = append(flows, &hubsupervisor.VaultFlow{Renewer: c.Vault})
	}
	if c.AlertsFlow {
		flows = append(flows, &supervisorflows.AlertsFlow{
			StateStore:        &hubsupervisor.HubAlertsStateStore{Store: deps.Store},
			Beads:             &hubsupervisor.DoltAlertBeads{Repos: deps.Store, Trackers: deps.Trackers},
			FeedClient:        &supervisorflows.AlertsFeedClient{Home: ""},
			GuardrailsForRepo: c.guardrailsForRepoRef(deps.Store),
		})
	}
	if c.UnblockFlow {
		flows = append(flows, &supervisorflows.UnblockFlow{
			Source: &hubsupervisor.ServerUnblockSource{
				Store:             deps.Store,
				Registry:          deps.Changes,
				Caller:            deps.Server,
				Relay:             serviceRelay,
				Trackers:          deps.Trackers,
				Guardrails:        c.Guardrails,
				GuardrailsForRepo: c.repoGuardrails,
				Log:               deps.Log,
			},
		})
	}
	if c.CloseoutFlow {
		flows = append(flows, &supervisorflows.CloseoutFlow{
			Source: &hubsupervisor.ServerCloseoutSource{
				Store:          deps.Store,
				Trackers:       deps.Trackers,
				Policy:         c.closeoutPolicy,
				OnDrainsChange: func(hubRepoID string) { deps.Changes.PublishHubChange(hubserver.ChangeDrains, hubRepoID) },
				Log:            deps.Log,
			},
			Git: &hubsupervisor.ServerCloseoutGit{
				Repos:   deps.Store,
				Mirrors: deps.Mirrors,
				Forge:   deps.Forge,
			},
			GH: &hubsupervisor.ServerCloseoutGH{
				Repos: deps.Store,
				Forge: deps.Forge,
			},
		})
	}
	if c.RenovateFlow {
		targets := &hubsupervisor.ServerRenovateTargets{
			Repos:      deps.Store,
			Forge:      serverForge,
			Config:     sup.Renovate,
			Guardrails: c.Guardrails,
			Override:   c.renovateOverride,
		}
		flows = append(flows, &supervisorflows.RenovateFlow{
			StateStore: &hubsupervisor.HubRenovateStateStore{Store: deps.Store},
			Beads:      &hubsupervisor.DoltFixBeads{Repos: deps.Store, Trackers: fixBeadTrackerOpener(deps.Trackers)},
			Approvals: &hubsupervisor.HubRenovateApprovals{
				Store: deps.Store,
				OnChange: func(hubRepoID string) {
					deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
				},
			},
			Targets: targets.Targets,
		})
	}
	var deployRunner *hubsupervisor.DeployRunner
	if c.DeployFlow {
		approvals := &hubsupervisor.Approvals{
			Store: deps.Store,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
			},
		}
		flows = append(flows, &supervisorflows.DeployFlow{
			Source: &hubsupervisor.ServerDeploySource{
				Store:    deps.Store,
				Trackers: deps.Trackers,
				Mirrors:  deps.Mirrors,
				Registry: deps.Changes,
				Counters: counters,
				Policy:   c.deployPolicy,
				Log:      deps.Log,
			},
			Approvals: approvals,
		})
		if exec := c.deployExecutor(); exec != nil {
			deployRunner = &hubsupervisor.DeployRunner{
				Executor:  exec,
				Approvals: approvals,
				Trains:    deps.Store,
				Audit:     deps.Store,
				Adapter:   c.deployAdapterForRepo(deps.Store),
				Beads: func(hubRepoID string) (hubsupervisor.DeployBeads, error) {
					bctx, cancel := context.WithTimeout(context.Background(), repoLookupTimeout)
					defer cancel()
					repo, err := deps.Store.GetRepo(bctx, hubRepoID)
					if err != nil {
						return nil, err
					}
					return deps.Trackers(repo)
				},
			}
		}
	}
	if c.SecurityFlow {
		adapter := deps.SecurityAdapter
		if adapter == nil {
			var sf supervisorforge.Client
			if deps.Forge != nil {
				sf = serverForge
			}
			adapter = &hubsupervisor.HubSecurityAdapter{
				Store:      deps.Store,
				Trackers:   fixBeadTrackerOpener(deps.Trackers),
				Mirrors:    deps.Mirrors,
				Forge:      sf,
				Rotator:    c.rotateExecutor(),
				Config:     sup.Security,
				Guardrails: c.Guardrails,
				Override:   c.securityOverride,
				Rules:      c.securityRotationRules,
				OnApprovalsChange: func(hubRepoID string) {
					deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
				},
				OnSecurityChange: func(hubRepoID string) {
					deps.Changes.PublishHubChange(hubserver.ChangeSecurity, hubRepoID)
				},
				Log: deps.Log,
			}
		}
		flows = append(flows, &supervisorflows.SecurityFlow{
			Store:     deps.Store,
			Beads:     adapter,
			Approvals: adapter,
			Rotator:   adapter,
			Mirror:    adapter,
			Targets:   adapter.Targets,
		})
	}

	o := hubsupervisor.Options{
		Config:           sup,
		Guardrails:       c.Guardrails,
		Flows:            flows,
		Forge:            serverForge,
		Relay:            relay,
		Counters:         counters,
		Sink:             deps.Server,
		Deploy:           deployRunner,
		Webhooks:         deps.Webhooks,
		SecurityWebhooks: deps.SecurityWebhooks,
		Log:              deps.Log,
	}
	if c.ReleaseWatch {
		o.Watcher = &hubsupervisor.ReleaseTrainWatcher{
			Store: deps.Store,
			Tags:  mirrorReleaseTags{mirrors: deps.Mirrors, synthesize: deps.Forge != nil},
			Audit: deps.Store,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
		}
		o.WatchInterval = c.ReleaseWatchInterval
	}
	if deps.Forge != nil && c.SyncHeldPRs {
		o.BranchSync = &hubsupervisor.BranchSyncer{
			Store: deps.Store,
			Forge: deps.Forge.PullRequests(),
			Deps:  c.Dependencies,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
			Log: deps.Log,
		}
		o.BranchSyncInterval = c.SyncInterval
	}
	return hubsupervisor.New(o)
}
