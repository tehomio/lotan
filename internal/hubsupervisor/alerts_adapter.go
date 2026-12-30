package hubsupervisor

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	alertSourceLabelPrefix = "source:"
	maxWebhookSecretBytes  = 4096
)

// HubAlertsStateStore persists AlertsFlow per-source state in hub_flow_state
// under flow_name = "alerts".
type HubAlertsStateStore struct {
	Store FlowStateStore
}

var _ supervisorflows.AlertsStateStore = (*HubAlertsStateStore)(nil)

// LoadSource implements supervisorflows.AlertsStateStore.
func (s *HubAlertsStateStore) LoadSource(ctx context.Context, stateKey string) ([]byte, bool, error) {
	if s.Store == nil {
		return nil, false, errors.New("alerts state store: hub store is not configured")
	}
	fs, err := s.Store.GetFlowState(ctx, supervisorflows.AlertsFlowName, stateKey)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(fs.StateJSON), true, nil
}

// SaveSource implements supervisorflows.AlertsStateStore.
func (s *HubAlertsStateStore) SaveSource(ctx context.Context, stateKey string, schemaVersion int, raw []byte, now time.Time) error {
	if s.Store == nil {
		return errors.New("alerts state store: hub store is not configured")
	}
	return s.Store.PutFlowState(ctx, hubstore.FlowState{
		FlowName:      supervisorflows.AlertsFlowName,
		StateKey:      stateKey,
		SchemaVersion: schemaVersion,
		StateJSON:     string(raw),
		UpdatedAt:     now,
	})
}

// ListSources implements supervisorflows.AlertsStateStore.
func (s *HubAlertsStateStore) ListSources(ctx context.Context) ([]string, error) {
	if s.Store == nil {
		return nil, errors.New("alerts state store: hub store is not configured")
	}
	rows, err := s.Store.ListFlowStates(ctx, supervisorflows.AlertsFlowName)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, r.StateKey)
	}
	return keys, nil
}

// DeleteSource implements supervisorflows.AlertsStateStore.
func (s *HubAlertsStateStore) DeleteSource(ctx context.Context, stateKey string) error {
	if s.Store == nil {
		return errors.New("alerts state store: hub store is not configured")
	}
	return s.Store.DeleteFlowState(ctx, supervisorflows.AlertsFlowName, stateKey)
}

// DoltAlertBeads implements supervisorflows.AlertBeads over the server's
// Dolt bead trackers. It never creates beads; the supervisor LLM does.
type DoltAlertBeads struct {
	Repos    RepoStore
	Trackers func(repo hubstore.Repo) (beads.Client, error)
}

var (
	_ supervisorflows.AlertBeads      = (*DoltAlertBeads)(nil)
	_ supervisorflows.AlertBeadCloser = (*DoltAlertBeads)(nil)
)

// OpenAlertBeads implements supervisorflows.AlertBeads: lists unfinished beads
// carrying the source:<source> label in repo.
func (b *DoltAlertBeads) OpenAlertBeads(ctx context.Context, repoRef, source string) ([]supervisorflows.AlertBead, error) {
	if strings.TrimSpace(source) == "" {
		return nil, errors.New("alert beads: no source")
	}
	if b.Trackers == nil {
		return nil, errors.New("alert beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return nil, fmt.Errorf("alert beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("alert beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("alert beads: %w", err)
	}
	want := alertSourceLabelPrefix + source
	out := make([]supervisorflows.AlertBead, 0)
	for _, r := range records {
		if !slices.Contains(r.Labels, want) {
			continue
		}
		prio := 0
		if r.Priority != nil {
			prio = *r.Priority
		}
		out = append(out, supervisorflows.AlertBead{
			ID:          r.ID,
			Title:       r.Title,
			Description: r.Description,
			Priority:    prio,
			Labels:      slices.Clone(r.Labels),
		})
	}
	return out, nil
}

// CommentBead implements supervisorflows.AlertBeads.
func (b *DoltAlertBeads) CommentBead(ctx context.Context, repoRef, id, text string) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("alert beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	if b.Trackers == nil {
		return errors.New("alert beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return fmt.Errorf("alert beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return fmt.Errorf("alert beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	return cli.Comment(id, text)
}

// CloseBead implements supervisorflows.AlertBeadCloser.
func (b *DoltAlertBeads) CloseBead(ctx context.Context, repoRef, id, reason string) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("alert beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	if b.Trackers == nil {
		return errors.New("alert beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, b.Repos, repoRef)
	if err != nil {
		return fmt.Errorf("alert beads: %w", err)
	}
	cli, err := b.Trackers(repo)
	if err != nil {
		return fmt.Errorf("alert beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	return cli.Close(id, reason)
}

// WebhookConfig configures one named alert push webhook in WebhookRegistry.
type WebhookConfig struct {
	// Source holds the routing, filtering, drain, and parent-epic settings
	// fed to AlertsFlow.IngestMessages.
	Source config.AlertSource
	// SecretFile and SecretEnv are mutually exclusive secret sources read on
	// every Authenticate call so symlinked Kubernetes secret rotations apply
	// live without restart.
	SecretFile string
	SecretEnv  string
	// Channel is the default channel name when a webhook payload omits one;
	// empty defaults to the webhook's source name.
	Channel string
}

// WebhookRegistry authenticates per-source push webhook tokens in constant
// time, verifies supervisor repo scopes, and supplies the routing config for
// Host.IngestAlertWebhook.
type WebhookRegistry struct {
	Repos    RepoStore
	Webhooks map[string]WebhookConfig
	// LookupEnv and ReadFile are optional test seams; nil uses os.LookupEnv
	// and symlink-following capped os.Open + io.LimitReader.
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
}

// Has reports whether source is a configured, enabled webhook.
func (r *WebhookRegistry) Has(source string) bool {
	_, ok := r.entry(source)
	return ok
}

// Channel returns the default channel name for source.
func (r *WebhookRegistry) Channel(source string) string {
	cfg, ok := r.entry(source)
	if ok && cfg.Channel != "" {
		return cfg.Channel
	}
	return source
}

// Source returns the AlertSource routing config for an enabled webhook.
func (r *WebhookRegistry) Source(source string) (config.AlertSource, bool) {
	cfg, ok := r.entry(source)
	if !ok {
		return config.AlertSource{}, false
	}
	return cfg.Source, true
}

func (r *WebhookRegistry) entry(source string) (WebhookConfig, bool) {
	if r == nil || source == "" {
		return WebhookConfig{}, false
	}
	cfg, ok := r.Webhooks[source]
	if !ok || !cfg.Source.Enabled {
		return WebhookConfig{}, false
	}
	return cfg, true
}

// Authenticate checks token against source's configured secret in constant
// time. Secret files are opened through symlinks on every call so rotated
// mounts take effect live; errors never echo secret values.
func (r *WebhookRegistry) Authenticate(_ context.Context, source, token string) (bool, error) {
	cfg, ok := r.entry(source)
	if !ok {
		return false, nil
	}
	expected, err := r.loadSecret(source, cfg)
	if err != nil {
		return false, err
	}
	if token == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1, nil
}

// AllowsSupervisor reports whether a RoleSupervisor principal whose repo-scope
// predicate is allowsRepo may push to source. Every configured target repo on
// source must be authorized; an unmapped or unknown source fails closed.
func (r *WebhookRegistry) AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	cfg, ok := r.entry(source)
	if !ok || allowsRepo == nil {
		return false, nil
	}
	if allowsRepo("") {
		return true, nil
	}
	refs := webhookTargetRepos(cfg.Source)
	if len(refs) == 0 {
		return false, nil
	}
	for _, ref := range refs {
		allowed, err := r.refAllowed(ctx, ref, allowsRepo)
		if err != nil {
			return false, err
		}
		if !allowed {
			return false, nil
		}
	}
	return true, nil
}

func (r *WebhookRegistry) refAllowed(ctx context.Context, ref string, allowsRepo func(string) bool) (bool, error) {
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

func webhookTargetRepos(src config.AlertSource) []string {
	var refs []string
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	add(src.TargetRepo)
	for _, ref := range src.ChannelRepos {
		add(ref)
	}
	return refs
}

func (r *WebhookRegistry) loadSecret(source string, cfg WebhookConfig) (string, error) {
	return loadSecret(fmt.Sprintf("webhook %q", source), cfg.SecretFile, cfg.SecretEnv, r.ReadFile, r.LookupEnv)
}

// loadSecret reads the secret configured by exactly one of secretFile and
// secretEnv, on every call so a rotated symlinked mount applies live. who
// prefixes every error; no error echoes the secret. A nil read or lookup
// uses the capped symlink-following file read or os.LookupEnv.
func loadSecret(who, secretFile, secretEnv string, read func(string) ([]byte, error), lookup func(string) (string, bool)) (string, error) {
	switch {
	case secretFile != "" && secretEnv != "":
		return "", fmt.Errorf("%s: secret_file and secret_env are mutually exclusive", who)
	case secretFile != "":
		if read == nil {
			read = readCappedSecretFile
		}
		raw, err := read(secretFile)
		if err != nil {
			return "", fmt.Errorf("%s: reading secret_file: %w", who, err)
		}
		if len(raw) > maxWebhookSecretBytes {
			return "", fmt.Errorf("%s: secret_file exceeds %d bytes", who, maxWebhookSecretBytes)
		}
		return validateSecret(who, "secret_file", string(raw))
	case secretEnv != "":
		if lookup == nil {
			lookup = os.LookupEnv
		}
		raw, ok := lookup(secretEnv)
		if !ok {
			return "", fmt.Errorf("%s: secret_env %s is unset", who, secretEnv)
		}
		return validateSecret(who, "secret_env", raw)
	default:
		return "", fmt.Errorf("%s: no secret_file or secret_env configured", who)
	}
}

func readCappedSecretFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxWebhookSecretBytes+1))
}

func validateSecret(who, kind, raw string) (string, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return "", fmt.Errorf("%s: %s is empty", who, kind)
	}
	if len(val) > maxWebhookSecretBytes {
		return "", fmt.Errorf("%s: %s exceeds %d bytes", who, kind, maxWebhookSecretBytes)
	}
	for _, ch := range val {
		if unicode.IsControl(ch) || unicode.IsSpace(ch) {
			return "", fmt.Errorf("%s: %s contains whitespace or control characters", who, kind)
		}
	}
	return val, nil
}
