package hubsupervisor

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// DefectWebhookConfig configures one named defect webhook of
// [defects.webhooks.<name>] in the trusted --supervisor-config.
type DefectWebhookConfig struct {
	// Enabled turns the webhook on; a disabled one is unknown to callers.
	Enabled bool
	// Mapper is the vendor mapper that normalizes the delivery.
	Mapper defects.SourceKind
	// SecretFile and SecretEnv are mutually exclusive secret sources read on
	// every Authenticate call, so a symlinked Kubernetes secret rotation
	// applies live without a restart.
	SecretFile string
	SecretEnv  string
	// TargetRepo is the hub repository (id or owner/repo) the webhook feeds.
	TargetRepo string
	// DrainMode, when set, overrides [defects] drain_mode for this source.
	DrainMode string
}

// DefectWebhookRegistry authenticates per-source defect webhook tokens in
// constant time, checks a supervisor's repository scope, and names each
// source's mapper and target repository.
type DefectWebhookRegistry struct {
	Repos    RepoStore
	Webhooks map[string]DefectWebhookConfig
	// LookupEnv and ReadFile are optional test seams; nil uses os.LookupEnv
	// and a symlink-following, size-capped file read.
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
}

var _ hubserver.DefectWebhookHandler = (*defectWebhookHandler)(nil)

func (r *DefectWebhookRegistry) entry(source string) (DefectWebhookConfig, bool) {
	if r == nil || source == "" {
		return DefectWebhookConfig{}, false
	}
	cfg, ok := r.Webhooks[source]
	if !ok || !cfg.Enabled {
		return DefectWebhookConfig{}, false
	}
	return cfg, true
}

// Config returns source's configuration, false for an unknown or disabled one.
func (r *DefectWebhookRegistry) Config(source string) (DefectWebhookConfig, bool) {
	return r.entry(source)
}

// Mapper returns source's vendor mapper.
func (r *DefectWebhookRegistry) Mapper(source string) (defects.SourceKind, bool) {
	cfg, ok := r.entry(source)
	return cfg.Mapper, ok
}

// Authenticate checks token against source's configured secret in constant
// time. Secret files are opened through symlinks on every call so rotated
// mounts take effect live; errors never echo secret values.
func (r *DefectWebhookRegistry) Authenticate(_ context.Context, source, token string) (bool, error) {
	cfg, ok := r.entry(source)
	if !ok {
		return false, nil
	}
	// The alert webhooks' secret loader owns the file and env rules (size cap,
	// whitespace, symlinks); the two registries must not drift.
	loader := &WebhookRegistry{LookupEnv: r.LookupEnv, ReadFile: r.ReadFile}
	expected, err := loader.loadSecret(source, WebhookConfig{SecretFile: cfg.SecretFile, SecretEnv: cfg.SecretEnv})
	if err != nil {
		return false, err
	}
	if token == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1, nil
}

// AllowsSupervisor reports whether a RoleSupervisor principal whose
// repo-scope predicate is allowsRepo may post to source: its target
// repository must be in scope. An unknown source or an unmapped repository
// fails closed.
func (r *DefectWebhookRegistry) AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	cfg, ok := r.entry(source)
	if !ok || allowsRepo == nil {
		return false, nil
	}
	if allowsRepo("") {
		return true, nil
	}
	ref := strings.TrimSpace(cfg.TargetRepo)
	if ref == "" {
		return false, nil
	}
	if r.Repos != nil {
		repo, err := resolveRepo(ctx, r.Repos, ref)
		if err == nil {
			return allowsRepo(repo.RepoName), nil
		}
		if !errors.Is(err, hubstore.ErrNotFound) {
			return false, err
		}
	}
	return allowsRepo(ref), nil
}

// defectWebhookHandler is the hubserver.DefectWebhookHandler over a registry
// and a (late-bound) Host.
type defectWebhookHandler struct {
	*DefectWebhookRegistry
	host func() *Host
}

// NewDefectWebhookHandler adapts reg and the late-bound host to the
// hubserver.DefectWebhookHandler of POST /api/v1/defects/ingest/{source}.
func NewDefectWebhookHandler(reg *DefectWebhookRegistry, host func() *Host) hubserver.DefectWebhookHandler {
	return &defectWebhookHandler{DefectWebhookRegistry: reg, host: host}
}

// IngestDefectEvents implements hubserver.DefectWebhookHandler.
func (h *defectWebhookHandler) IngestDefectEvents(ctx context.Context, source string, events []defects.Event) (hubserver.DefectIngestSummary, error) {
	host := h.host()
	if host == nil {
		return hubserver.DefectIngestSummary{}, errors.New("hubsupervisor: supervisor host is not initialized")
	}
	return host.IngestDefectEvents(ctx, source, events)
}

// DefectBeadTracker is the Dolt tracker subset HubDefectsAdapter uses;
// *doltbeads.Client implements it.
type DefectBeadTracker interface {
	Unfinished() ([]beads.Record, error)
	Create(req doltbeads.CreateBeadRequest) (beads.Record, error)
	AddLabel(beadID, label string) error
	StatusOf(beadID string) (string, error)
}

var _ DefectBeadTracker = (*doltbeads.Client)(nil)

// HubDefectsAdapter wires DefectsFlow to the hub: the repositories it
// watches, the defect beads it files in each repository's Dolt tracker, and
// the shared post-deploy runner that rolls a breached soak back.
type HubDefectsAdapter struct {
	Repos RepoStore
	// Trackers opens a repository's tracker for filing and reading defect
	// beads.
	Trackers func(repo hubstore.Repo) (DefectBeadTracker, error)
	// Policy is the [defects] breaker and drain policy applied to every
	// repository; Enabled is forced on.
	Policy config.SupervisorDefects
	// Webhooks names each defect source's target repository.
	Webhooks *DefectWebhookRegistry
	// PostDeploy runs soak-breach rollbacks; nil leaves them to a human.
	PostDeploy *hubserver.PostDeploy
	// Mirrors reads a deployed commit's merge subject for origin
	// correlation; nil skips that source.
	Mirrors *hubcloseout.Mirrors
}

var (
	_ supervisorflows.DefectBeads     = (*HubDefectsAdapter)(nil)
	_ supervisorflows.DefectsOrigins  = (*HubDefectsAdapter)(nil)
	_ supervisorflows.DefectsRollback = (*hubDefectsRollback)(nil)
)

// policy is the repository policy: the configured one, always enabled.
func (a *HubDefectsAdapter) policy() config.SupervisorDefects {
	p := a.Policy
	p.Enabled = true
	return p
}

// Targets lists every hub repository as a DefectsFlow target; the flow is
// enabled server-wide, so every repository is defect-managed. It is
// DefectsFlow.Targets.
func (a *HubDefectsAdapter) Targets(ctx context.Context) ([]supervisorflows.DefectsTarget, error) {
	if a.Repos == nil {
		return nil, errors.New("defects targets: repo store is not configured")
	}
	repos, err := a.Repos.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]supervisorflows.DefectsTarget, 0, len(repos))
	for _, repo := range repos {
		out = append(out, a.target(repo))
	}
	return out, nil
}

func (a *HubDefectsAdapter) target(repo hubstore.Repo) supervisorflows.DefectsTarget {
	return supervisorflows.DefectsTarget{RepoID: repo.HubRepoID, ClientID: hubClientPrefix + repo.HubRepoID, Policy: a.policy()}
}

// RepoTarget is the target of the repository ref (hub repo id or owner/repo).
func (a *HubDefectsAdapter) RepoTarget(ctx context.Context, ref string) (supervisorflows.DefectsTarget, error) {
	repo, err := resolveRepo(ctx, a.Repos, ref)
	if err != nil {
		return supervisorflows.DefectsTarget{}, fmt.Errorf("defects: repository %q: %w", ref, err)
	}
	return a.target(repo), nil
}

// SourceTarget is the target of the defect webhook source: its target
// repository, with the source's own drain mode when it sets one.
func (a *HubDefectsAdapter) SourceTarget(ctx context.Context, source string) (supervisorflows.DefectsTarget, error) {
	cfg, ok := a.Webhooks.Config(source)
	if !ok {
		return supervisorflows.DefectsTarget{}, fmt.Errorf("defects: unknown defect webhook %q", source)
	}
	t, err := a.RepoTarget(ctx, cfg.TargetRepo)
	if err != nil {
		return supervisorflows.DefectsTarget{}, err
	}
	if cfg.DrainMode != "" {
		t.Policy.DrainMode = cfg.DrainMode
	}
	return t, nil
}

func (a *HubDefectsAdapter) tracker(ctx context.Context, hubRepoID string) (DefectBeadTracker, hubstore.Repo, error) {
	if a.Trackers == nil {
		return nil, hubstore.Repo{}, errors.New("defect beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, a.Repos, hubRepoID)
	if err != nil {
		return nil, hubstore.Repo{}, fmt.Errorf("defect beads: %w", err)
	}
	cli, err := a.Trackers(repo)
	if err != nil {
		return nil, hubstore.Repo{}, fmt.Errorf("defect beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	return cli, repo, nil
}

// FileDefectBead implements supervisorflows.DefectBeads. It is idempotent on
// the defect-fp:<fp> label: an unfinished bead already carrying it (a prior
// filing, or an alert bead the bridge adopted) is returned, never duplicated.
func (a *HubDefectsAdapter) FileDefectBead(ctx context.Context, t supervisorflows.DefectsTarget, spec supervisorflows.DefectBeadSpec) (string, error) {
	if strings.TrimSpace(spec.Title) == "" {
		return "", errors.New("defect beads: a defect bead needs a title")
	}
	cli, _, err := a.tracker(ctx, t.RepoID)
	if err != nil {
		return "", err
	}
	if fpLabel := fingerprintLabelOf(spec.Labels); fpLabel != "" {
		open, err := cli.Unfinished()
		if err != nil {
			return "", fmt.Errorf("defect beads: %w", err)
		}
		for _, r := range open {
			if slices.Contains(r.Labels, fpLabel) {
				return r.ID, nil
			}
		}
	}
	for _, id := range spec.CausedBy {
		if !beads.ValidID(id) {
			return "", fmt.Errorf("defect beads: caused-by target %q is not a bead id", supervisorflows.Scrub(id, 64))
		}
	}
	if spec.Parent != "" && !beads.ValidID(spec.Parent) {
		return "", fmt.Errorf("defect beads: parent %q is not a bead id", supervisorflows.Scrub(spec.Parent, 64))
	}
	if len(spec.Metadata) > 0 && !json.Valid(spec.Metadata) {
		return "", errors.New("defect beads: metadata is not JSON")
	}
	prio := spec.Priority
	rec, err := cli.Create(doltbeads.CreateBeadRequest{
		Title: spec.Title, Description: spec.Description, IssueType: spec.Type, Priority: &prio,
		Labels: slices.Clone(spec.Labels), CausedBy: slices.Clone(spec.CausedBy), Parent: spec.Parent, Metadata: spec.Metadata,
	})
	if err != nil {
		return "", fmt.Errorf("defect beads: creating bead: %w", err)
	}
	return rec.ID, nil
}

// UnfinishedWithLabel implements ReleaseFixBeadTracker: the id of an
// unfinished bead of hubRepoID carrying label, "" when none.
func (a *HubDefectsAdapter) UnfinishedWithLabel(ctx context.Context, hubRepoID, label string) (string, error) {
	cli, _, err := a.tracker(ctx, hubRepoID)
	if err != nil {
		return "", err
	}
	open, err := cli.Unfinished()
	if err != nil {
		return "", fmt.Errorf("defect beads: %w", err)
	}
	for _, r := range open {
		if slices.Contains(r.Labels, label) {
			return r.ID, nil
		}
	}
	return "", nil
}

func fingerprintLabelOf(labels []string) string {
	for _, l := range labels {
		if _, ok := defects.FingerprintFromLabel(l); ok {
			return l
		}
	}
	return ""
}

// DefectBeadClosed implements supervisorflows.DefectBeads.
func (a *HubDefectsAdapter) DefectBeadClosed(ctx context.Context, t supervisorflows.DefectsTarget, id string) (bool, error) {
	if !beads.ValidID(id) {
		return false, fmt.Errorf("defect beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := a.tracker(ctx, t.RepoID)
	if err != nil {
		return false, err
	}
	status, err := cli.StatusOf(id)
	if err != nil {
		return false, fmt.Errorf("defect beads: %w", err)
	}
	return status == "closed", nil
}

// AnnotateDefectOrigin implements supervisorflows.DefectBeads through the
// tracker's supervisorflows.DefectOriginBeadWriter surface
// (*doltbeads.Client); a tracker without it is an error.
func (a *HubDefectsAdapter) AnnotateDefectOrigin(ctx context.Context, t supervisorflows.DefectsTarget, id string, o defects.Origin) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("defect beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := a.tracker(ctx, t.RepoID)
	if err != nil {
		return err
	}
	w, ok := cli.(supervisorflows.DefectOriginBeadWriter)
	if !ok {
		return errors.New("defect beads: the tracker cannot record a defect origin")
	}
	if err := supervisorflows.AnnotateDefectOrigin(w, id, o); err != nil {
		return fmt.Errorf("defect beads: %w", err)
	}
	return nil
}

// defectOriginTracker is the optional tracker read surface origin
// correlation uses; *doltbeads.Client implements it.
type defectOriginTracker interface {
	Show(beadID string) (beads.Record, error)
	List(filter doltbeads.ListFilter) ([]beads.Record, error)
}

var _ defectOriginTracker = (*doltbeads.Client)(nil)

// originLookupTimeout bounds reading a deployed commit's merge subject.
const originLookupTimeout = 20 * time.Second

// originDeployBeadScan bounds the deploy beads read for approval
// attestations naming a deployed commit.
const originDeployBeadScan = 500

// DeployOrigin implements supervisorflows.DefectsOrigins over the
// repository's Dolt tracker and git mirror: the soak's deploy bead, a deploy
// bead whose approval attestation names the commit, and the deployed merge
// commit's subject, each confirmed in the tracker and walked to its epic.
func (a *HubDefectsAdapter) DeployOrigin(ctx context.Context, t supervisorflows.DefectsTarget, q supervisorflows.DeployOriginQuery) (supervisorflows.DeployOrigin, error) {
	cli, repo, err := a.tracker(ctx, t.RepoID)
	if err != nil {
		return supervisorflows.DeployOrigin{}, err
	}
	tr, ok := cli.(defectOriginTracker)
	if !ok {
		return supervisorflows.DeployOrigin{}, nil
	}
	src := supervisorflows.DeployOriginSources{
		Show: tr.Show,
		DeployBeads: func() ([]beads.Record, error) {
			return tr.List(doltbeads.ListFilter{Statuses: []string{"all"}, Label: selection.DeployLabel, Limit: originDeployBeadScan})
		},
		IDPrefix: repo.DoltPrefix,
	}
	if a.Mirrors != nil {
		withMirror := func(fn func(path string, runner process.Runner) error) error {
			mctx, cancel := context.WithTimeout(ctx, originLookupTimeout)
			defer cancel()
			return a.Mirrors.WithContext(mctx, repo, fn)
		}
		src.CommitSubject = func(sha string) (string, error) {
			var subject string
			err := withMirror(func(path string, runner process.Runner) error {
				res, err := runner.Run([]string{"git", "-C", path, "log", "-1", "--format=%s", sha + "^{commit}", "--"}, process.Options{Timeout: originLookupTimeout})
				if err != nil {
					if gitObjectNotFound(err) {
						return nil
					}
					return err
				}
				subject = strings.TrimSpace(res.Stdout)
				return nil
			})
			return subject, err
		}
		src.ResolveRelease = func(release string) (string, error) {
			cands := supervisorflows.ReleaseTagCandidates(release)
			if len(cands) == 0 {
				return "", nil
			}
			var sha string
			err := withMirror(func(path string, runner process.Runner) error {
				for _, ref := range cands {
					res, err := runner.Run([]string{"git", "-C", path, "rev-parse", "--verify", "--quiet", ref + "^{commit}"}, process.Options{Timeout: originLookupTimeout})
					if err != nil {
						if gitRevNotFound(err) {
							continue
						}
						return err
					}
					if s := strings.TrimSpace(res.Stdout); supervisorflows.ValidDeploySHA(s) {
						sha = s
						return nil
					}
				}
				return nil
			})
			return sha, err
		}
		src.FileCommit = func(filePath string) (string, error) {
			var sha string
			err := withMirror(func(path string, runner process.Runner) error {
				headRef, err := mirrorHeadRef(path, runner, repo.DefaultBranch)
				if err != nil || headRef == "" {
					return err
				}
				res, err := runner.Run([]string{"git", "-C", path, "log", "-1", "--format=%H", headRef, "--", filePath}, process.Options{Timeout: originLookupTimeout})
				if err != nil {
					if gitObjectNotFound(err) {
						return nil
					}
					return err
				}
				sha = strings.TrimSpace(res.Stdout)
				return nil
			})
			return sha, err
		}
		src.HeadCommit = func() (string, error) {
			var sha string
			err := withMirror(func(path string, runner process.Runner) error {
				s, err := mirrorHeadSHA(path, runner, repo.DefaultBranch)
				if err != nil {
					return err
				}
				sha = s
				return nil
			})
			return sha, err
		}
	}
	return supervisorflows.CorrelateDeployOrigin(src, q)
}

func mirrorHeadRef(path string, runner process.Runner, defaultBranch string) (string, error) {
	refs := []string{}
	if b := strings.TrimSpace(defaultBranch); b != "" {
		refs = append(refs, "refs/remotes/origin/"+b)
	}
	refs = append(refs, "refs/remotes/origin/HEAD", "refs/remotes/origin/main", "refs/remotes/origin/master", "HEAD")
	for _, ref := range refs {
		res, err := runner.Run([]string{"git", "-C", path, "rev-parse", "--verify", "--quiet", ref + "^{commit}"}, process.Options{Timeout: originLookupTimeout})
		if err != nil {
			if gitRevNotFound(err) {
				continue
			}
			return "", err
		}
		if strings.TrimSpace(res.Stdout) != "" {
			return ref, nil
		}
	}
	return "", nil
}

func mirrorHeadSHA(path string, runner process.Runner, defaultBranch string) (string, error) {
	ref, err := mirrorHeadRef(path, runner, defaultBranch)
	if err != nil || ref == "" {
		return "", err
	}
	res, err := runner.Run([]string{"git", "-C", path, "rev-parse", "--verify", "--quiet", ref + "^{commit}"}, process.Options{Timeout: originLookupTimeout})
	if err != nil {
		if gitRevNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

func gitRevNotFound(err error) bool {
	var failed *process.CommandFailed
	return errors.As(err, &failed) && failed.Result.ReturnCode == 1
}

func gitObjectNotFound(err error) bool {
	var failed *process.CommandFailed
	if !errors.As(err, &failed) || failed.Result.ReturnCode != 128 {
		return false
	}
	s := strings.ToLower(failed.Result.Stderr)
	return strings.Contains(s, "unknown revision") || strings.Contains(s, "bad revision") ||
		strings.Contains(s, "not a valid object") || strings.Contains(s, "needed a single revision")
}

// AdoptAlertBead finds the open alert bead AlertsFlow would have matched to
// m (an alert-fp:<key> label, the feed fingerprint, or its title) in hubRepoID
// and labels it defect-fp:<fp>, so DefectsFlow's filing returns that bead
// instead of creating a duplicate. It returns the bead id, "" when none
// matches.
func (a *HubDefectsAdapter) AdoptAlertBead(ctx context.Context, hubRepoID, source string, m supervisorflows.AlertsFeedMessage, fp string) (string, error) {
	cli, _, err := a.tracker(ctx, hubRepoID)
	if err != nil {
		return "", err
	}
	records, err := cli.Unfinished()
	if err != nil {
		return "", fmt.Errorf("defect beads: %w", err)
	}
	want := alertSourceLabelPrefix + source
	var open []supervisorflows.AlertBead
	for _, r := range records {
		if !slices.Contains(r.Labels, want) {
			continue
		}
		open = append(open, supervisorflows.AlertBead{ID: r.ID, Title: r.Title, Description: r.Description, Labels: slices.Clone(r.Labels)})
	}
	match := supervisorflows.AlertBeadMatch(open, source, m)
	if match == nil {
		return "", nil
	}
	label := defects.FingerprintLabel(fp)
	if !slices.Contains(match.Labels, label) {
		if err := cli.AddLabel(match.ID, label); err != nil {
			return "", fmt.Errorf("defect beads: labelling %s: %w", match.ID, err)
		}
	}
	return match.ID, nil
}

// Rollbacker is the DefectsRollback that runs a breached soak's rollback with
// the shared post-deploy runner, or nil when no deploy executor can roll back.
func (a *HubDefectsAdapter) Rollbacker() supervisorflows.DefectsRollback {
	if a.PostDeploy == nil {
		return nil
	}
	return &hubDefectsRollback{run: *a.PostDeploy}
}

// hubDefectsRollback is supervisorflows.DefectsRollback over the shared
// post-deploy runner.
type hubDefectsRollback struct{ run hubserver.PostDeploy }

// RollbackSoak implements supervisorflows.DefectsRollback: roll soak back to
// its previous_sha, re-verify, set deploy_hold and release_hold. It never
// touches main.
func (r *hubDefectsRollback) RollbackSoak(ctx context.Context, _ supervisorflows.DefectsTarget, soak hubstore.DeploySoak, reason string) (defects.RollbackOutcome, error) {
	rolled, rr, err := r.run.Rollback(ctx, soak, reason)
	if rr == nil {
		return defects.RollbackOutcome{}, err
	}
	if rr.FailedRollback || rolled.Status == string(defects.SoakRollbackFailed) {
		// A rollback that ran but did not leave a verified runtime (including
		// a post-verify that errored before it produced a Result) is a failure
		// whatever else the result reports.
		return defects.RollbackOutcome{CommandOK: rr.RolledBack, VerifyRan: true, VerifyOK: false}, nil
	}
	// The flow persists the soak itself; a store error here must not mask
	// what the rollback actually did.
	return defects.RollbackOutcome{CommandOK: rr.RolledBack, VerifyRan: rr.Verify != nil, VerifyOK: rr.VerifyPassed}, nil
}

// ---- alert bridge ----

var alertLabelKey = regexp.MustCompile(`(?:^|, )([A-Za-z_][A-Za-z0-9_.-]*)=`)

// alertAsAlertmanager rebuilds the Alertmanager payload of one push alert
// message (the labels and annotations parseGrafanaWebhook folded into its
// body), so the native Alertmanager mapper redacts, classifies and
// fingerprints it like a delivery to POST /api/v1/defects/ingest/{source}.
func alertAsAlertmanager(m supervisorflows.AlertsFeedMessage) ([]byte, error) {
	labels := map[string]string{}
	var description []string
	for line := range strings.SplitSeq(m.Body, "\n") {
		switch {
		case strings.HasPrefix(line, "labels: "):
			parseAlertLabels(strings.TrimPrefix(line, "labels: "), labels)
		case strings.HasPrefix(line, "annotations: "), strings.HasPrefix(line, "startsAt: "), strings.HasPrefix(line, "endsAt: "):
		case strings.TrimSpace(line) != "":
			description = append(description, line)
		}
	}
	if m.Severity != "" {
		labels["severity"] = m.Severity
	}
	state := strings.ToLower(strings.TrimSpace(m.State))
	if state != "resolved" {
		state = "firing"
	}
	alert := map[string]any{
		"status": state, "labels": labels,
		"annotations": map[string]string{"summary": m.Title, "description": strings.Join(description, "\n")},
		"startsAt":    m.Timestamp, "generatorURL": m.URL,
	}
	if state == "resolved" {
		alert["endsAt"] = m.Timestamp
	}
	return json.Marshal(map[string]any{"status": state, "alerts": []any{alert}})
}

// parseAlertLabels reads the "k=v, k=v" label line of an alert body.
func parseAlertLabels(line string, into map[string]string) {
	idx := alertLabelKey.FindAllStringSubmatchIndex(line, -1)
	for i, m := range idx {
		end := len(line)
		if i+1 < len(idx) {
			end = idx[i+1][0]
		}
		into[line[m[2]:m[3]]] = strings.TrimSpace(line[m[1]:end])
	}
}

// alertEvents normalizes one push alert message into defect events.
func alertEvents(source string, m supervisorflows.AlertsFeedMessage, now time.Time) ([]defects.Event, error) {
	body, err := alertAsAlertmanager(m)
	if err != nil {
		return nil, err
	}
	return defects.NormalizeWebhook(defects.SourceAlertmanager, body, defects.NormalizeOptions{
		Source: source, DeliveryID: m.ID, Now: now,
	})
}
