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
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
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

// deployCommitCheck verifies that commit is an ancestor of repo's default
// branch, wrapping hubcloseout.ErrCommitNotOnDefaultBranch with
// hubdeploy.ErrCommitNotOnDefaultBranch so both layers recognize the refusal.
func deployCommitCheck(mirrors *hubcloseout.Mirrors) func(context.Context, hubstore.Repo, string) error {
	return func(ctx context.Context, repo hubstore.Repo, commit string) error {
		if mirrors == nil {
			return errors.New("no mirror store is configured")
		}
		err := mirrors.VerifyCommitOnDefaultBranch(ctx, repo, commit)
		if errors.Is(err, hubcloseout.ErrCommitNotOnDefaultBranch) {
			return fmt.Errorf("%w: %w", hubdeploy.ErrCommitNotOnDefaultBranch, err)
		}
		return err
	}
}

// neverUnattendedFor resolves a repository's never_unattended guardrail
// tokens (top-level and per-repository) through repos. A failed repository
// lookup is returned as an error rather than the top-level tokens alone: the
// repository's own tokens are keyed by its owner/name, so dropping them would
// let a guarded bead pass (the caller fails closed).
func (c SupervisorConfig) neverUnattendedFor(repos interface {
	GetRepo(ctx context.Context, id string) (hubstore.Repo, error)
},
) func(string) ([]string, error) {
	return func(hubRepoID string) ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), repoLookupTimeout)
		defer cancel()
		repo, err := repos.GetRepo(ctx, hubRepoID)
		if err != nil {
			return nil, fmt.Errorf("looking up repository %s: %w", hubRepoID, err)
		}
		return c.neverUnattended(repo), nil
	}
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

// defectWebhookRegistry returns the configured defect webhook registry, or nil
// when the defects flow or its webhooks are not enabled.
func (c SupervisorConfig) defectWebhookRegistry(repos hubsupervisor.RepoStore) *hubsupervisor.DefectWebhookRegistry {
	if !c.DefectsFlow || len(c.DefectWebhooks) == 0 {
		return nil
	}
	return &hubsupervisor.DefectWebhookRegistry{Repos: repos, Webhooks: c.DefectWebhooks}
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
// registry, or nil when the security flow is disabled or no security webhooks
// are configured.
func (c SupervisorConfig) securityWebhookRegistry(repos hubsupervisor.RepoStore) *hubsupervisor.SecurityWebhookRegistry {
	if !c.SecurityFlow || len(c.SecurityWebhooks) == 0 {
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

// devopsTargets builds the DevOps flow's server targets (committed SLOs read
// from the bare mirrors under the [repos."owner/repo".devops] overrides), or
// nil when neither [flows.devops] nor any [devops.ingest] entry is
// configured. onChange is told of every repository a DevOps run evaluated.
func (c SupervisorConfig) devopsTargets(store hubstore.Store, mirrors *hubcloseout.Mirrors, onChange func(string), log *slog.Logger) *hubsupervisor.ServerDevOpsTargets {
	if !c.DevOpsFlow && len(c.DevOpsIngest) == 0 {
		return nil
	}
	return &hubsupervisor.ServerDevOpsTargets{
		Repos: store,
		Store: store,
		SLO: &hubsupervisor.MirrorDevOpsSLOResolver{
			Mirrors: mirrors,
			Override: func(repo hubstore.Repo) map[string]any {
				ov, _ := c.repoOverride(repo)
				return ov.DevOps
			},
		},
		Policy:     c.Supervisor.DevOps,
		Guardrails: c.repoGuardrails,
		OnChange:   onChange,
		Log:        log,
	}
}

// devopsIngestHandler bridges hubserver's DevOpsIngester (and its optional
// DevOpsSLOSource) to the ingest registry, the DevOps targets and the
// late-bound hubsupervisor.Host.
type devopsIngestHandler struct {
	reg     *hubsupervisor.DevOpsIngestRegistry
	targets *hubsupervisor.ServerDevOpsTargets
	host    func() *hubsupervisor.Host
}

var (
	_ hubserver.DevOpsIngester  = (*devopsIngestHandler)(nil)
	_ hubserver.DevOpsSLOSource = (*devopsIngestHandler)(nil)
)

func (h *devopsIngestHandler) AuthenticateIngest(ctx context.Context, repoName, token string) (bool, error) {
	return h.reg.AuthenticateIngest(ctx, repoName, token)
}

func (h *devopsIngestHandler) IngestDevOpsReport(ctx context.Context, hubRepoID string, rep devops.Report) (hubserver.DevOpsIngestResult, error) {
	host := h.host()
	if host == nil {
		return hubserver.DevOpsIngestResult{RunID: rep.RunID, Attempt: rep.Attempt}, errors.New("hubcmd: supervisor host is not initialized")
	}
	return host.IngestDevOpsReport(ctx, hubRepoID, rep)
}

func (h *devopsIngestHandler) DevOpsSLOTargets(ctx context.Context, hubRepoID string) ([]devops.SLOTarget, error) {
	return h.targets.SLOTargets(ctx, hubRepoID)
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

// serverBudgets is [supervisor.budgets] as the hub server and the
// UnblockFlow relay enforce it.
func (c SupervisorConfig) serverBudgets() *hubserver.Budgets {
	b := hubserver.Budgets(c.Budgets)
	return &b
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

// DeploysOnMerge reports whether merges to repo's default branch deploy live:
// a continuous-gitops or staged-monorepo release pipeline, a repository with a
// configured deploy adapter or deploy flow enabled (using the same global
// [flows.deploy] + [deploy] default_adapter and per-repo override resolution as
// deployPolicy/deployAdapterForRepo), or a repository named as another
// repository's release_control.rollout_repo.
func (c SupervisorConfig) DeploysOnMerge(repo hubstore.Repo) bool {
	ov, ok := c.repoOverride(repo)
	if ok {
		if ov.ReleasePipeline.Archetype == hubstore.ReleaseArchetypeContinuousGitOps ||
			ov.ReleasePipeline.Archetype == hubstore.ReleaseArchetypeStagedMonorepo {
			return true
		}
		if ov.Deploy.Enabled != nil && *ov.Deploy.Enabled {
			return true
		}
		if ov.Deploy.Adapter != "" && (ov.Deploy.Enabled == nil || *ov.Deploy.Enabled) {
			return true
		}
	}
	deployEnabled := c.DeployFlow
	if ok && ov.Deploy.Enabled != nil {
		deployEnabled = *ov.Deploy.Enabled
	}
	adapter := c.DefaultDeployAdapter
	if ok && ov.Deploy.Adapter != "" {
		adapter = ov.Deploy.Adapter
	}
	if deployEnabled && adapter != "" {
		return true
	}
	id := strings.ToLower(strings.TrimSpace(repo.HubRepoID))
	name := strings.ToLower(strings.TrimSpace(repo.RepoName))
	for _, ov := range c.Repos {
		if !ov.ReleaseControl.Enabled {
			continue
		}
		rr := strings.ToLower(strings.TrimSpace(ov.ReleaseControl.RolloutRepo))
		if rr != "" && (rr == id || (name != "" && rr == name)) {
			return true
		}
	}
	return false
}

// RolloutRepoFor returns the configured release_control.rollout_repo for a
// release run's repository identifier, or "" when none is configured.
func (c SupervisorConfig) RolloutRepoFor(hubRepoID string) string {
	norm := strings.ToLower(strings.TrimSpace(hubRepoID))
	if norm == "" {
		return ""
	}
	if ov, ok := c.Repos[norm]; ok && ov.ReleaseControl.Enabled {
		return strings.TrimSpace(ov.ReleaseControl.RolloutRepo)
	}
	return ""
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

// lateHost reads a late-bound host; nil when none is bound yet.
func lateHost(f func() *hubsupervisor.Host) *hubsupervisor.Host {
	if f == nil {
		return nil
	}
	return f()
}

func defectBeadTrackerOpener(trackers hubdispatch.TrackerFunc) func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) {
	if trackers == nil {
		return nil
	}
	return func(repo hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) {
		cli, err := trackers(repo)
		if err != nil {
			return nil, err
		}
		dt, ok := cli.(hubsupervisor.DefectBeadTracker)
		if !ok {
			return nil, fmt.Errorf("tracker for %s does not support filing defect beads", repo.HubRepoID)
		}
		return dt, nil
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
	hubsupervisor.EscalationRelay
	// DeployHoldChanged pushes a repository's deploy authorization to the
	// dashboard and its connected workers after its hold changed.
	DeployHoldChanged(ctx context.Context, hubRepoID string)
	// LockReleaseState takes the server's per-repository release-state
	// lock, so the release controller's hold writes never erase a hold set
	// at the same moment.
	LockReleaseState(hubRepoID string) func()
}

var _ hubServerBridge = (*hubserver.Server)(nil)

// supervisorHostDeps groups the runtime dependencies wired into supervisorHost.
type supervisorHostDeps struct {
	Forge      *hubforge.Client
	Store      hubstore.Store
	Mirrors    *hubcloseout.Mirrors
	Trackers   hubdispatch.TrackerFunc
	Dispatcher hubsupervisor.DispatcherWaker
	// ClientVersions is the dispatcher's minimum client version, which
	// release control applies from an approved plan; required when a
	// repository enables release control.
	ClientVersions hubsupervisor.ReleaseClientVersions
	Server         hubServerBridge
	Changes        *hubserver.Registry
	Webhooks       *hubsupervisor.WebhookRegistry
	// DefectWebhooks names the defect sources' target repositories.
	DefectWebhooks *hubsupervisor.DefectWebhookRegistry
	// Host is the late-bound supervisor host, for the deploy runner's hand-off
	// of a failed post-deploy verification to the defects flow.
	Host func() *hubsupervisor.Host
	// Fleet is the hub server's fleet target table, for release control's
	// fleet update; nil leaves a fleet step failing closed.
	Fleet hubsupervisor.HubFleetServer
	// ReleaseControl joins the release control options of the hub server to
	// the controller built here; required when a repository enables release
	// control.
	ReleaseControl *releaseControlLink
	// DevOps is the DevOps flow's targets (nil without [flows.devops] or
	// [devops.ingest]); DevOpsMetrics records its lotan.devops.* metrics.
	DevOps           *hubsupervisor.ServerDevOpsTargets
	DevOpsMetrics    supervisorflows.DevOpsMetrics
	SecurityWebhooks *hubsupervisor.SecurityWebhookRegistry
	SecurityAdapter  *hubsupervisor.HubSecurityAdapter
	Log              *slog.Logger
}

// supervisorHost builds the server-hosted flow host for all enabled flows
// (vault, alerts, unblock, closeout, renovate, deploy, devops), the release-train
// watcher, the held-PR branch syncer and the Release Please PR manager, delivering wakes to connected supervisors through deps.Server and
// publishing SSE updates through deps.Changes.
func supervisorHost(c SupervisorConfig, deps supervisorHostDeps) (*hubsupervisor.Host, error) {
	sup := c.Supervisor
	counters := &hubsupervisor.Counters{Store: deps.Store}
	serverForge := hubsupervisor.ServerForge{
		Forges: hubsupervisor.DirectForges{Repos: deps.Store, Forge: supervisorForge(deps.Forge)},
		Trains: deps.Store,
		Holds:  deps.Store,
		Repos:  deps.Store,
	}
	if deps.ReleaseControl != nil {
		// The hub server's merge route reads the same late-bound plans.
		serverForge.Plans = deps.ReleaseControl.Plans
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
		BudgetStore:       deps.Store,
		Budgets:           c.serverBudgets(),
	}

	var flows []supervisorflows.Flow
	if c.VaultFlow && c.Vault != nil {
		flows = append(flows, &hubsupervisor.VaultFlow{Renewer: c.Vault})
	}
	if c.AlertsFlow {
		af := &supervisorflows.AlertsFlow{
			StateStore:        &hubsupervisor.HubAlertsStateStore{Store: deps.Store},
			Beads:             &hubsupervisor.DoltAlertBeads{Repos: deps.Store, Trackers: deps.Trackers},
			FeedClient:        &supervisorflows.AlertsFeedClient{Home: ""},
			GuardrailsForRepo: c.guardrailsForRepoRef(deps.Store),
		}
		if deps.Webhooks != nil {
			af.WebhookSource = deps.Webhooks.Source
		}
		flows = append(flows, af)
	}
	if c.UnblockFlow {
		src := &hubsupervisor.ServerUnblockSource{
			Store:             deps.Store,
			Registry:          deps.Changes,
			Caller:            deps.Server,
			Relay:             serviceRelay,
			Trackers:          deps.Trackers,
			Guardrails:        c.Guardrails,
			GuardrailsForRepo: c.repoGuardrails,
			Log:               deps.Log,
		}
		if deps.Forge != nil {
			src.Forge = deps.Forge
		}
		flows = append(flows, &supervisorflows.UnblockFlow{Source: src})
	}
	var closeoutSource *hubsupervisor.ServerCloseoutSource
	if c.CloseoutFlow {
		closeoutSource = &hubsupervisor.ServerCloseoutSource{
			Store:          deps.Store,
			Trackers:       deps.Trackers,
			Policy:         c.closeoutPolicy,
			Acceptance:     c.acceptanceResolver,
			OnDrainsChange: func(hubRepoID string) { deps.Changes.PublishHubChange(hubserver.ChangeDrains, hubRepoID) },
			Trains:         deps.Store,
			Log:            deps.Log,
		}
		flows = append(flows, &supervisorflows.CloseoutFlow{
			Source: closeoutSource,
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
			Repos:          deps.Store,
			Forge:          serverForge,
			Config:         sup.Renovate,
			Guardrails:     c.Guardrails,
			Override:       c.renovateOverride,
			Owners:         deps.Store,
			DeploysOnMerge: c.DeploysOnMerge,
			RolloutRepoFor: c.RolloutRepoFor,
			Rollout:        deps.Store,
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
	var (
		deployRunner  *hubsupervisor.DeployRunner
		defectsAdapt  *hubsupervisor.HubDefectsAdapter
		postDeployRun *hubserver.PostDeploy
	)
	if exec := c.deployExecutor(); exec != nil {
		postDeployRun = &hubserver.PostDeploy{
			Exec: exec, Store: deps.Store,
			// Without the defects flow nothing promotes a soak, so a verified
			// deploy is recorded healthy at once.
			NoSoakWatch: !c.DefectsFlow,
			OnHold:      func(hubRepoID string) { deps.Changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID) },
			// Lock must stay nil: this PostDeploy runs inside OnReleaseSoakFailure
			// while the per-repo release-state lock is already held (Go mutexes are
			// non-reentrant; setting Lock here would deadlock).
		}
	}
	if c.DefectsFlow {
		defectsAdapt = &hubsupervisor.HubDefectsAdapter{
			Repos:    deps.Store,
			Trackers: defectBeadTrackerOpener(deps.Trackers),
			Policy:   sup.Defects,
			Webhooks: deps.DefectWebhooks,
			Mirrors:  deps.Mirrors,
		}
		defectsAdapt.PostDeploy = postDeployRun
		flows = append(flows, &supervisorflows.DefectsFlow{
			Store:    deps.Store,
			Beads:    defectsAdapt,
			Origins:  defectsAdapt,
			Rollback: defectsAdapt.Rollbacker(),
			Targets:  defectsAdapt.Targets,
		})
	}
	if c.DeployFlow {
		approvals := &hubsupervisor.Approvals{
			Store: deps.Store,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
			},
		}
		deployBeads := func(hubRepoID string) (hubsupervisor.DeployBeads, error) {
			if deps.Trackers == nil {
				return nil, errors.New("no bead tracker is configured")
			}
			bctx, cancel := context.WithTimeout(context.Background(), repoLookupTimeout)
			defer cancel()
			repo, err := deps.Store.GetRepo(bctx, hubRepoID)
			if err != nil {
				return nil, err
			}
			return deps.Trackers(repo)
		}
		deployAdapter := c.deployAdapterForRepo(deps.Store)
		// The flow settles a card under a blanket grant only past the deploy
		// route's own check, so a deploy a person refused for one bead is
		// never settled for another bead at the same commit.
		approvals.BlanketGuard = hubsupervisor.NewBlanketGuard(deps.Store, deployBeads, c.neverUnattendedFor(deps.Store), deployAdapter)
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
			check := deployCommitCheck(deps.Mirrors)
			deployRunner = &hubsupervisor.DeployRunner{
				Executor: exec,
				// The runner, not the executor, verifies the commit: it waits on
				// git before it reads the hold, grant, owner and labels that
				// decide the deploy, so none of them goes stale during the wait.
				VerifyCommit: func(ctx context.Context, hubRepoID, commit string) error {
					repo, err := deps.Store.GetRepo(ctx, hubRepoID)
					if err != nil {
						return err
					}
					return check(ctx, repo, commit)
				},
				Approvals:  approvals,
				Trains:     deps.Store,
				DeployAuth: deps.Store,
				Audit:      deps.Store,
				Adapter:    deployAdapter,
				PostDeploy: postDeployRun,
				OnRegression: func(ctx context.Context, hubRepoID string, soak hubstore.DeploySoak, reason string) {
					if h := lateHost(deps.Host); h != nil && defectsAdapt != nil {
						if err := h.DeployRegression(ctx, hubRepoID, soak, reason); err != nil {
							deps.Log.Warn("defects flow was not told of the failed deploy", "soak", soak.SoakID, "err", err)
						}
					}
				},
				Beads:           deployBeads,
				NeverUnattended: c.neverUnattendedFor(deps.Store),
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

	if c.DevOpsFlow && deps.DevOps != nil {
		flow := &supervisorflows.DevOpsFlow{
			Targets:    deps.DevOps.Targets,
			StateStore: &hubsupervisor.HubDevOpsStateStore{Store: deps.Store},
			Factory:    &hubsupervisor.HubFactoryVelocitySource{Store: deps.Store},
			Beads:      &hubsupervisor.DoltDevOpsBeads{Repos: deps.Store, Trackers: deps.Trackers},
			Metrics:    deps.DevOpsMetrics,
		}
		if c.DevOpsGitHubPoll && deps.Forge != nil {
			flow.Source = &hubsupervisor.HubForgeDevOpsSource{
				Repos: deps.Store, Actions: deps.Forge, MaxAPICallsPerTick: c.DevOpsMaxAPICallsPerTick,
			}
		}
		flows = append(flows, flow)
	}

	if deps.Trackers != nil {
		// A chore only a person can do is a bead with a due date; the flow
		// raises one chore-overdue wake per chore once it is overdue, counted
		// in hub_reset_counters so it resurfaces at most once.
		chores := &hubsupervisor.TrackerChoreBeads{Repos: deps.Store, Trackers: deps.Trackers}
		flows = append(flows, &supervisorflows.ChoresFlow{Beads: chores, Repos: chores.RepoIDs})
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
		DevOps:           deps.DevOps,
		Defects:          defectsAdapt,
		SecurityWebhooks: deps.SecurityWebhooks,
		Log:              deps.Log,
	}
	o.Stale = &hubsupervisor.StaleReconciler{
		Repos:       deps.Store,
		Approvals:   deps.Store,
		Escalations: deps.Server,
		Trackers:    deps.Trackers,
		OnApprovalsChange: func(hubRepoID string) {
			deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
		},
		Log: deps.Log,
	}
	if deps.Forge != nil {
		o.Stale.Forge = deps.Forge
		o.Stale.Workflows = deps.Forge
	}
	if deps.Changes != nil {
		// A new or worsened sev1 is checked at once, before it counts as
		// needs-you; the Registry fails open after its check grace.
		o.Stale.Checks = deps.Changes
		stale := o.Stale
		deps.Changes.SetOnNewSev1(func(supervisorID string, e *hubpb.SupervisorEscalation) {
			ctx, cancel := context.WithTimeout(context.Background(), sev1CheckTimeout)
			defer cancel()
			stale.CheckOne(ctx, supervisorID, e)
		})
	}
	o.Stale.Fixes = deps.Store
	o.Stale.Wake = deps.Dispatcher
	if aborter, ok := deps.Dispatcher.(hubsupervisor.LeaseAborter); ok {
		o.Stale.Leases = aborter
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
		if deps.Server != nil {
			o.Watcher.Lock = deps.Server.LockReleaseState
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
	var (
		pipelineMgr *hubsupervisor.ReleasePipelineManager
		beadsFiler  hubsupervisor.ReleaseBeadFiler
	)
	if c.releasePipelineActive() {
		if defectsAdapt != nil {
			beadsFiler = defectsAdapt
		} else if deps.Trackers != nil {
			beadsFiler = &hubsupervisor.HubDefectsAdapter{
				Repos:    deps.Store,
				Trackers: defectBeadTrackerOpener(deps.Trackers),
			}
		}
		stagingDeploy := deployRunner
		if stagingDeploy == nil {
			if exec := c.deployExecutor(); exec != nil {
				stagingDeploy = &hubsupervisor.DeployRunner{
					Executor: exec,
					Trains:   deps.Store,
					Audit:    deps.Store,
				}
			}
		}
		pipelineMgr = &hubsupervisor.ReleasePipelineManager{
			Store:  deps.Store,
			Policy: c.ReleasePipelinePolicy,
			Beads:  beadsFiler,
			Deploy: stagingDeploy,
			Relay:  relay,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleasePipeline, hubRepoID)
			},
			OnApprovalsChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
			},
			OnReleaseTrainChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
			Log: deps.Log,
		}
		if postDeployRun != nil {
			pipelineMgr.Rollback = postDeployRun
		}
		o.ReleasePipeline = pipelineMgr
		o.ReleasePipelineInterval = c.ReleasePipeline.PollInterval
	}
	if deps.Forge != nil && c.releasePleaseRepo() != "" {
		o.ReleasePRs = &hubsupervisor.ReleasePRManager{
			Store:  deps.Store,
			Forge:  deps.Forge.PullRequests(),
			Policy: c.ReleasePolicy,
			OnChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleasePRs, hubRepoID)
			},
			OnApprovalsChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeApprovals, hubRepoID)
			},
			OnReleaseTrainChange: func(hubRepoID string) {
				deps.Changes.PublishHubChange(hubserver.ChangeReleaseTrain, hubRepoID)
			},
			NudgeAfter:   c.ReleasePRNudgeAfter,
			SyncCooldown: c.ReleasePRSyncCooldown,
			Log:          deps.Log,
		}
		if pipelineMgr != nil {
			o.ReleasePRs.Attestation = pipelineMgr
		}
		o.ReleasePRsInterval = c.ReleasePRsInterval
	}
	if c.releaseControlActive() {
		ctl, err := c.wireReleaseControl(deps, &o, relay, pipelineMgr, beadsFiler, closeoutSource)
		if err != nil {
			return nil, err
		}
		o.ReleaseControl = ctl
		if deps.ReleaseControl.Interval > 0 {
			o.ReleaseControlInterval = deps.ReleaseControl.Interval
		}
	}
	return hubsupervisor.New(o)
}

// sev1CheckTimeout bounds the pre-show check of one new or worsened sev1
// escalation; the Registry's check grace (hubserver.EscalationCheckGrace)
// shows it anyway when the check is slower.
const sev1CheckTimeout = 30 * time.Second

// epicTipTTL is how long a fetched epic branch tip may be used to dispatch an
// acceptance run: an older one is refreshed first, so a run is rarely pinned
// to a head the branch already moved past (the worker's report would then
// fail closed as a head_sha mismatch).
const epicTipTTL = 20 * time.Second

// epicTipTimeout bounds one background tip refresh (mirror fetch and
// ls-remote).
const epicTipTimeout = time.Minute

// epicTips answers the dispatcher's AcceptanceHooks.EpicBranchTip without
// blocking it: a tip younger than epicTipTTL is returned, anything else
// answers hubdispatch.ErrEpicTipPending while it refreshes in the background
// from the repository's bare mirror. A finished refresh calls onReady (the
// dispatcher's Wake), and its result is served to the next Tip call however
// old it has grown by then, so a held slot is released on the wake rather
// than at the next interval tick, and a slow tick can never find the result
// already expired and hold again. A failed refresh answers "" (not known)
// until epicTipTTL passes, so a broken mirror does not keep a slot held back.
// A read never waits out a mirror's first clone, so mirrorReady drops the
// repository's cached answers when that clone completes: the next Tip reads
// the cloned mirror instead of serving "" for the rest of the TTL.
type epicTips struct {
	ctx     context.Context
	read    func(ctx context.Context, repo hubstore.Repo, epicID string) (string, error)
	onReady func()
	log     *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]*epicTip
}

type epicTip struct {
	sha        string
	at         time.Time
	refreshing bool
	// served is false from a refresh until the next Tip call returns it.
	served bool
	// stale is set by mirrorReady during a refresh: its result may predate
	// the clone, so it is not cached.
	stale bool
}

// newEpicTips reads tips from mirrors; onReady may be nil.
func newEpicTips(ctx context.Context, mirrors *hubcloseout.Mirrors, onReady func(), log *slog.Logger) *epicTips {
	read := func(ctx context.Context, repo hubstore.Repo, epicID string) (string, error) {
		var sha string
		err := mirrors.WithContext(ctx, repo, func(path string, runner process.Runner) error {
			tip, exists, err := closeout.RemoteBranchTip(runner, path, "origin", "epic/"+epicID)
			if err == nil && exists {
				sha = strings.ToLower(tip)
			}
			return err
		})
		return sha, err
	}
	return &epicTips{ctx: ctx, read: read, onReady: onReady, log: log, now: time.Now, entries: map[string]*epicTip{}}
}

// Tip implements hubdispatch.AcceptanceHooks.EpicBranchTip.
func (t *epicTips) Tip(_ context.Context, repo hubstore.Repo, epicID string) (string, error) {
	key := repo.HubRepoID + "\x00" + epicID
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entries[key]
	if e == nil {
		e = &epicTip{served: true}
		t.entries[key] = e
	}
	if !e.at.IsZero() && (!e.served || t.now().Sub(e.at) < epicTipTTL) {
		e.served = true
		return e.sha, nil
	}
	if !e.refreshing {
		e.refreshing, e.stale = true, false
		go t.refresh(key, repo, epicID)
	}
	return "", hubdispatch.ErrEpicTipPending
}

func (t *epicTips) refresh(key string, repo hubstore.Repo, epicID string) {
	// Never wait out a mirror's first clone: the read fails at once with
	// hubcloseout.ErrMirrorNotReady and answers "" until the next refresh.
	ctx, cancel := context.WithTimeout(hubcloseout.NoCloneWait(t.ctx), epicTipTimeout)
	defer cancel()
	sha, err := t.read(ctx, repo, epicID)
	t.mu.Lock()
	e := t.entries[key]
	e.refreshing, e.served = false, false
	if err != nil {
		switch {
		case t.log == nil || ctx.Err() != nil:
		case hubcloseout.OnlyMirrorNotReady(err):
			// The mirror logs its own first-clone failures once per episode.
			t.log.Debug("hub acceptance: epic branch tip unknown until the mirror is cloned", "repo", repo.HubRepoID, "epic", epicID, "err", err)
		default:
			t.log.Warn("hub acceptance: reading epic branch tip", "repo", repo.HubRepoID, "epic", epicID, "err", err)
		}
		sha = ""
	}
	e.sha, e.at = sha, t.now()
	if e.stale {
		e.sha, e.at, e.stale = "", time.Time{}, false
	}
	t.mu.Unlock()
	if t.onReady != nil && t.ctx.Err() == nil {
		t.onReady()
	}
}

// mirrorReady is told that hubRepoID's mirror finished its first clone: every
// tip cached or being read for it is dropped, and the dispatcher is woken to
// read them again from the cloned mirror.
func (t *epicTips) mirrorReady(hubRepoID string) {
	prefix := hubRepoID + "\x00"
	dropped := false
	t.mu.Lock()
	for key, e := range t.entries {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		dropped = true
		if e.refreshing {
			e.stale = true
			continue
		}
		e.sha, e.at = "", time.Time{}
	}
	t.mu.Unlock()
	if dropped && t.onReady != nil && t.ctx.Err() == nil {
		t.onReady()
	}
}
