package hubvault

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// SecretSource classifies whether a registered Vault secret may be generated
// mechanically by lotan-server or must be supplied by a human operator.
type SecretSource string

const (
	// SourceMechanical marks a secret that lotan-server may generate and seed.
	SourceMechanical SecretSource = "mechanical"
	// SourceHuman marks an external/human-owned secret that lotan-server must
	// never generate or seed.
	SourceHuman SecretSource = "human"
)

var (
	// ErrHumanSecretDenied is returned when a seed request targets a secret
	// registered with source = "human" (even if it falls under seed_prefixes).
	ErrHumanSecretDenied = errors.New("hubvault: seeding human-managed secret is denied")
	// ErrPathNotAllowed is returned when a probe or seed request targets a
	// secret or path not authorized for the repository.
	ErrPathNotAllowed = errors.New("hubvault: vault path is not allowed for repository")
	// ErrAddMissingKeysUnregistered is returned when add-missing-keys seeding
	// targets an unregistered path matched only via seed_prefixes.
	ErrAddMissingKeysUnregistered = errors.New("hubvault: add-missing-keys is allowed only for registered mechanical secrets")
	// ErrInvalidRequest matches (via errors.Is) any error AuthorizeProbe or
	// AuthorizeSeed returns because the request itself is malformed (bad path,
	// mount, reader policy/role, key name, seed mode or generator spec), as
	// opposed to a policy denial or a Vault failure.
	ErrInvalidRequest = errors.New("hubvault: invalid request")
)

// invalidRequestError marks a request-validation failure while preserving the
// underlying message; it matches ErrInvalidRequest.
type invalidRequestError struct{ err error }

func (e invalidRequestError) Error() string        { return e.err.Error() }
func (e invalidRequestError) Unwrap() error        { return e.err }
func (e invalidRequestError) Is(target error) bool { return target == ErrInvalidRequest }

func invalidRequest(err error) error {
	if err == nil {
		return nil
	}
	return invalidRequestError{err: err}
}

// SecretSpec is one trusted `[vault.secrets."<id>"]` registry entry.
type SecretSpec struct {
	ID              string              `json:"id,omitempty"`
	Repos           []string            `json:"repos"`
	Source          SecretSource        `json:"source"`
	Mount           string              `json:"mount,omitempty"`
	Path            string              `json:"path"`
	ReaderPolicy    string              `json:"readerPolicy,omitempty"`
	ReaderAuthRole  string              `json:"readerAuthRole,omitempty"`
	ReaderAuthMount string              `json:"readerAuthMount,omitempty"`
	RequiredKeys    []string            `json:"requiredKeys,omitempty"`
	Generator       SecretGeneratorSpec `json:"generator,omitempty"`
}

// RepoVaultPolicy configures per-repository default mounts and path prefix
// allowlists from `[repos."<id>".vault]`.
type RepoVaultPolicy struct {
	DefaultMount     string   `json:"defaultMount,omitempty"`
	DefaultAuthMount string   `json:"defaultAuthMount,omitempty"`
	ProbePrefixes    []string `json:"probePrefixes,omitempty"`
	SeedPrefixes     []string `json:"seedPrefixes,omitempty"`
}

// VaultPolicyConfig holds the trusted server-side Vault policy, secret
// registry, and per-repo allowlist configuration.
type VaultPolicyConfig struct {
	ProbePolicy      string                     `json:"probePolicy,omitempty"`
	SeedPolicy       string                     `json:"seedPolicy,omitempty"`
	ProbeTTL         time.Duration              `json:"probeTtl,omitempty"`
	SeedTTL          time.Duration              `json:"seedTtl,omitempty"`
	DefaultMount     string                     `json:"defaultMount,omitempty"`
	DefaultAuthMount string                     `json:"defaultAuthMount,omitempty"`
	Secrets          map[string]SecretSpec      `json:"secrets,omitempty"`
	Repos            map[string]RepoVaultPolicy `json:"repos,omitempty"`
}

type secretCoord struct {
	mount string
	path  string
}

// PolicyResolver authorizes Vault probe and seed requests against trusted
// server-side configuration. It is immutable after construction and safe for
// concurrent use.
type PolicyResolver struct {
	probePolicy      string
	seedPolicy       string
	probeTTL         time.Duration
	seedTTL          time.Duration
	defaultMount     string
	defaultAuthMount string
	secretsByID      map[string]SecretSpec
	secretsByCoord   map[secretCoord]SecretSpec
	repos            map[string]RepoVaultPolicy
}

// ResolvedProbe is an authorized, fully populated probe request ready for
// Client.Probe.
type ResolvedProbe struct {
	SecretID string
	Source   SecretSource
	Request  ProbeRequest
}

// ResolvedSeed is an authorized, fully populated seed request ready for
// Client.Seed.
type ResolvedSeed struct {
	SecretID string
	Source   SecretSource
	Request  SeedRequest
}

// Validate checks VaultPolicyConfig for structural and security invariants:
// valid mounts/paths/prefixes/TTLs, no duplicate (mount, path) across registry
// entries, no generator/keys on source="human", and valid generator on
// source="mechanical".
func (cfg VaultPolicyConfig) Validate() error {
	_, err := NewPolicyResolver(cfg)
	return err
}

// NewPolicyResolver validates cfg and returns an immutable PolicyResolver.
func NewPolicyResolver(cfg VaultPolicyConfig) (*PolicyResolver, error) {
	defaultMount := strings.TrimSpace(cfg.DefaultMount)
	if defaultMount == "" {
		defaultMount = defaultVaultMount
	}
	if err := ValidateVaultMount(defaultMount); err != nil {
		return nil, fmt.Errorf("hubvault: invalid default_mount: %w", err)
	}

	defaultAuthMount := strings.TrimSpace(cfg.DefaultAuthMount)
	if defaultAuthMount == "" {
		defaultAuthMount = defaultVaultAuthMount
	}
	if err := ValidateVaultMount(defaultAuthMount); err != nil {
		return nil, fmt.Errorf("hubvault: invalid default_auth_mount: %w", err)
	}

	if err := validateOpTTL("probe_ttl", cfg.ProbeTTL); err != nil {
		return nil, err
	}
	if err := validateOpTTL("seed_ttl", cfg.SeedTTL); err != nil {
		return nil, err
	}
	probePolicy := strings.TrimSpace(cfg.ProbePolicy)
	if probePolicy != "" {
		if err := validateSecretPath(probePolicy); err != nil {
			return nil, fmt.Errorf("hubvault: invalid probe_policy: %w", err)
		}
	}
	seedPolicy := strings.TrimSpace(cfg.SeedPolicy)
	if seedPolicy != "" {
		if err := validateSecretPath(seedPolicy); err != nil {
			return nil, fmt.Errorf("hubvault: invalid seed_policy: %w", err)
		}
	}

	r := &PolicyResolver{
		probePolicy:      probePolicy,
		seedPolicy:       seedPolicy,
		probeTTL:         cfg.ProbeTTL,
		seedTTL:          cfg.SeedTTL,
		defaultMount:     defaultMount,
		defaultAuthMount: defaultAuthMount,
		secretsByID:      make(map[string]SecretSpec, len(cfg.Secrets)),
		secretsByCoord:   make(map[secretCoord]SecretSpec, len(cfg.Secrets)),
		repos:            make(map[string]RepoVaultPolicy, len(cfg.Repos)),
	}

	secretIDs := make([]string, 0, len(cfg.Secrets))
	for id := range cfg.Secrets {
		secretIDs = append(secretIDs, id)
	}
	sort.Strings(secretIDs)

	for _, id := range secretIDs {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("hubvault: secret id must not be empty")
		}
		spec := cfg.Secrets[id]
		spec.ID = id
		if len(spec.Repos) == 0 {
			return nil, fmt.Errorf("hubvault: secret %q must specify at least one repo", id)
		}
		reposCopy := make([]string, len(spec.Repos))
		for i, repo := range spec.Repos {
			repo = strings.TrimSpace(repo)
			if repo == "" {
				return nil, fmt.Errorf("hubvault: secret %q has an empty repo entry", id)
			}
			reposCopy[i] = repo
		}
		spec.Repos = reposCopy

		// Omitted mount on [vault.secrets.*] defaults strictly to [vault] default_mount.
		if spec.Mount == "" {
			spec.Mount = defaultMount
		}
		if err := ValidateVaultMount(spec.Mount); err != nil {
			return nil, fmt.Errorf("hubvault: secret %q invalid mount: %w", id, err)
		}
		if err := validateSecretPath(spec.Path); err != nil {
			return nil, fmt.Errorf("hubvault: secret %q invalid path: %w", id, err)
		}

		coord := secretCoord{mount: spec.Mount, path: spec.Path}
		if prev, dup := r.secretsByCoord[coord]; dup {
			return nil, fmt.Errorf("hubvault: duplicate vault secret (%s/%s) in %q and %q", spec.Mount, spec.Path, prev.ID, id)
		}

		if spec.ReaderPolicy != "" {
			if err := validateSecretPath(spec.ReaderPolicy); err != nil {
				return nil, fmt.Errorf("hubvault: secret %q invalid reader_policy: %w", id, err)
			}
		}
		if spec.ReaderAuthRole != "" {
			if err := validateSegment("reader_auth_role", spec.ReaderAuthRole); err != nil {
				return nil, fmt.Errorf("hubvault: secret %q: %w", id, err)
			}
		}
		if spec.ReaderAuthMount != "" {
			if err := ValidateVaultMount(spec.ReaderAuthMount); err != nil {
				return nil, fmt.Errorf("hubvault: secret %q invalid reader_auth_mount: %w", id, err)
			}
		}
		for _, k := range spec.RequiredKeys {
			if err := ValidateVaultKeyName(k); err != nil {
				return nil, fmt.Errorf("hubvault: secret %q invalid required_key %q: %w", id, k, err)
			}
		}
		spec.RequiredKeys = append([]string(nil), spec.RequiredKeys...)

		switch spec.Source {
		case SourceHuman:
			if hasGeneratorConfig(spec.Generator) {
				return nil, fmt.Errorf("hubvault: secret %q with source=%q must not configure generator or keys", id, SourceHuman)
			}
		case SourceMechanical:
			if err := spec.Generator.Validate(); err != nil {
				return nil, fmt.Errorf("hubvault: secret %q generator: %w", id, err)
			}
		default:
			return nil, fmt.Errorf("hubvault: secret %q has invalid source %q (want %q or %q)", id, spec.Source, SourceMechanical, SourceHuman)
		}

		if len(spec.Generator.Keys) > 0 {
			keysCopy := make(map[string]KeyGeneratorSpec, len(spec.Generator.Keys))
			for k, v := range spec.Generator.Keys {
				keysCopy[k] = v
			}
			spec.Generator.Keys = keysCopy
		}

		r.secretsByID[id] = spec
		r.secretsByCoord[coord] = spec
	}

	repoKeys := make([]string, 0, len(cfg.Repos))
	for k := range cfg.Repos {
		repoKeys = append(repoKeys, k)
	}
	sort.Strings(repoKeys)

	for _, rk := range repoKeys {
		rp := cfg.Repos[rk]
		if rp.DefaultMount != "" {
			if err := ValidateVaultMount(rp.DefaultMount); err != nil {
				return nil, fmt.Errorf("hubvault: repo %q invalid default_mount: %w", rk, err)
			}
		}
		if rp.DefaultAuthMount != "" {
			if err := ValidateVaultMount(rp.DefaultAuthMount); err != nil {
				return nil, fmt.Errorf("hubvault: repo %q invalid default_auth_mount: %w", rk, err)
			}
		}
		for _, p := range rp.ProbePrefixes {
			if err := ValidateVaultPrefix(p); err != nil {
				return nil, fmt.Errorf("hubvault: repo %q invalid probe_prefix %q: %w", rk, p, err)
			}
		}
		for _, p := range rp.SeedPrefixes {
			if err := ValidateVaultPrefix(p); err != nil {
				return nil, fmt.Errorf("hubvault: repo %q invalid seed_prefix %q: %w", rk, p, err)
			}
		}
		r.repos[repoPolicyKey(rk)] = RepoVaultPolicy{
			DefaultMount:     rp.DefaultMount,
			DefaultAuthMount: rp.DefaultAuthMount,
			ProbePrefixes:    append([]string(nil), rp.ProbePrefixes...),
			SeedPrefixes:     append([]string(nil), rp.SeedPrefixes...),
		}
	}

	return r, nil
}

// Validate reports whether r is a non-nil, initialized PolicyResolver.
func (r *PolicyResolver) Validate() error {
	if r == nil {
		return errors.New("hubvault: policy resolver is nil")
	}
	return nil
}

// LookupSecret returns the registered SecretSpec for id, if any.
func (r *PolicyResolver) LookupSecret(id string) (SecretSpec, bool) {
	if r == nil {
		return SecretSpec{}, false
	}
	spec, ok := r.secretsByID[id]
	return spec, ok
}

// repoPolicyKey normalizes a repo identifier for case-insensitive policy lookup.
func repoPolicyKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// repoListAllows reports whether repos contains "*" or matches hubRepoID or
// repoName case-insensitively.
func repoListAllows(repos []string, hubRepoID, repoName string) bool {
	for _, r := range repos {
		if r == "*" ||
			(hubRepoID != "" && strings.EqualFold(r, hubRepoID)) ||
			(repoName != "" && strings.EqualFold(r, repoName)) {
			return true
		}
	}
	return false
}

// RepoPolicy returns the configured RepoVaultPolicy for hubRepoID or repoName.
func (r *PolicyResolver) RepoPolicy(hubRepoID, repoName string) RepoVaultPolicy {
	if r == nil {
		return RepoVaultPolicy{}
	}
	if hubRepoID != "" {
		if rp, ok := r.repos[repoPolicyKey(hubRepoID)]; ok {
			return rp
		}
	}
	if repoName != "" {
		if rp, ok := r.repos[repoPolicyKey(repoName)]; ok {
			return rp
		}
	}
	return RepoVaultPolicy{}
}

// AuthorizeProbe resolves and authorizes a probe request for the repository.
// It fails closed on unknown paths, cross-repo registry entries, or invalid
// path/key inputs, and fills omitted reader/key fields from the registry entry.
func (r *PolicyResolver) AuthorizeProbe(hubRepoID, repoName string, req ProbeRequest) (ResolvedProbe, error) {
	if r == nil {
		return ResolvedProbe{}, ErrPathNotAllowed
	}
	repoPol := r.RepoPolicy(hubRepoID, repoName)

	var (
		matched   SecretSpec
		hasSpec   bool
		mount     string
		vaultPath string
	)

	if req.SecretID != "" {
		spec, ok := r.secretsByID[req.SecretID]
		if !ok {
			return ResolvedProbe{}, ErrPathNotAllowed
		}
		if !specAllowsRepo(spec, hubRepoID, repoName) {
			return ResolvedProbe{}, ErrPathNotAllowed
		}
		if (req.Mount != "" && req.Mount != spec.Mount) || (req.Path != "" && req.Path != spec.Path) {
			return ResolvedProbe{}, ErrPathNotAllowed
		}
		matched = spec
		hasSpec = true
		mount = spec.Mount
		vaultPath = spec.Path
	} else {
		mount = req.Mount
		if mount == "" {
			if repoPol.DefaultMount != "" {
				mount = repoPol.DefaultMount
			} else {
				mount = r.defaultMount
			}
		}
		vaultPath = req.Path
		if err := ValidateVaultMount(mount); err != nil {
			return ResolvedProbe{}, invalidRequest(err)
		}
		if err := validateSecretPath(vaultPath); err != nil {
			return ResolvedProbe{}, invalidRequest(err)
		}
		if spec, ok := r.secretsByCoord[secretCoord{mount: mount, path: vaultPath}]; ok {
			if !specAllowsRepo(spec, hubRepoID, repoName) {
				return ResolvedProbe{}, ErrPathNotAllowed
			}
			matched = spec
			hasSpec = true
		} else {
			full := mount + "/" + vaultPath
			if !hasPrefixMatch(full, repoPol.ProbePrefixes) && !hasPrefixMatch(full, repoPol.SeedPrefixes) {
				return ResolvedProbe{}, ErrPathNotAllowed
			}
		}
	}

	out := req
	out.Mount = mount
	out.Path = vaultPath
	out.OpPolicy = r.probePolicy
	out.OpTTL = r.probeTTL

	if hasSpec {
		if len(out.RequiredKeys) == 0 && len(matched.RequiredKeys) > 0 {
			out.RequiredKeys = append([]string(nil), matched.RequiredKeys...)
		}
		if out.ReaderPolicy == "" {
			out.ReaderPolicy = matched.ReaderPolicy
		}
		if out.ReaderAuthRole == "" {
			out.ReaderAuthRole = matched.ReaderAuthRole
		}
		if out.ReaderAuthMount == "" {
			out.ReaderAuthMount = matched.ReaderAuthMount
		}
	}
	if out.ReaderAuthRole != "" && out.ReaderAuthMount == "" {
		if repoPol.DefaultAuthMount != "" {
			out.ReaderAuthMount = repoPol.DefaultAuthMount
		} else {
			out.ReaderAuthMount = r.defaultAuthMount
		}
	}

	for _, k := range out.RequiredKeys {
		if err := ValidateVaultKeyName(k); err != nil {
			return ResolvedProbe{}, invalidRequest(fmt.Errorf("hubvault: invalid required key %q: %w", k, err))
		}
	}
	if out.ReaderPolicy != "" {
		if err := validateSecretPath(out.ReaderPolicy); err != nil {
			return ResolvedProbe{}, invalidRequest(fmt.Errorf("hubvault: invalid reader_policy: %w", err))
		}
	}
	if out.ReaderAuthRole != "" {
		if err := validateSegment("reader_auth_role", out.ReaderAuthRole); err != nil {
			return ResolvedProbe{}, invalidRequest(err)
		}
		if err := ValidateVaultMount(out.ReaderAuthMount); err != nil {
			return ResolvedProbe{}, invalidRequest(fmt.Errorf("hubvault: invalid reader_auth_mount: %w", err))
		}
	}

	return ResolvedProbe{
		SecretID: matched.ID,
		Source:   matched.Source,
		Request:  out,
	}, nil
}

// AuthorizeSeed resolves and authorizes a mechanical seed request for the
// repository. Explicit source="human" ALWAYS wins over seed_prefixes and
// returns ErrHumanSecretDenied. Registered source="mechanical" secrets enforce
// their configured generator spec.
func (r *PolicyResolver) AuthorizeSeed(hubRepoID, repoName string, req SeedRequest) (ResolvedSeed, error) {
	if r == nil {
		return ResolvedSeed{}, ErrPathNotAllowed
	}
	mode, err := ValidateSeedMode(req.Mode)
	if err != nil {
		return ResolvedSeed{}, invalidRequest(err)
	}
	repoPol := r.RepoPolicy(hubRepoID, repoName)

	var (
		secretID  string
		mount     string
		vaultPath string
		genSpec   SecretGeneratorSpec
	)

	if req.SecretID != "" {
		spec, ok := r.secretsByID[req.SecretID]
		if !ok {
			return ResolvedSeed{}, ErrPathNotAllowed
		}
		if spec.Source == SourceHuman {
			return ResolvedSeed{}, ErrHumanSecretDenied
		}
		if !specAllowsRepo(spec, hubRepoID, repoName) {
			return ResolvedSeed{}, ErrPathNotAllowed
		}
		if (req.Mount != "" && req.Mount != spec.Mount) || (req.Path != "" && req.Path != spec.Path) {
			return ResolvedSeed{}, ErrPathNotAllowed
		}
		secretID = spec.ID
		mount = spec.Mount
		vaultPath = spec.Path
		genSpec = spec.Generator
	} else {
		mount = req.Mount
		if mount == "" {
			if repoPol.DefaultMount != "" {
				mount = repoPol.DefaultMount
			} else {
				mount = r.defaultMount
			}
		}
		vaultPath = req.Path
		if err := ValidateVaultMount(mount); err != nil {
			return ResolvedSeed{}, invalidRequest(err)
		}
		if err := validateSecretPath(vaultPath); err != nil {
			return ResolvedSeed{}, invalidRequest(err)
		}
		if spec, ok := r.secretsByCoord[secretCoord{mount: mount, path: vaultPath}]; ok {
			// Explicit source="human" ALWAYS wins over seed_prefixes.
			if spec.Source == SourceHuman {
				return ResolvedSeed{}, ErrHumanSecretDenied
			}
			if !specAllowsRepo(spec, hubRepoID, repoName) {
				return ResolvedSeed{}, ErrPathNotAllowed
			}
			secretID = spec.ID
			genSpec = spec.Generator
		} else {
			full := mount + "/" + vaultPath
			if !hasPrefixMatch(full, repoPol.SeedPrefixes) {
				return ResolvedSeed{}, ErrPathNotAllowed
			}
			if mode == SeedModeAddMissingKeys {
				return ResolvedSeed{}, ErrAddMissingKeysUnregistered
			}
			if err := req.Spec.Validate(); err != nil {
				return ResolvedSeed{}, invalidRequest(err)
			}
			genSpec = req.Spec
		}
	}

	return ResolvedSeed{
		SecretID: secretID,
		Source:   SourceMechanical,
		Request: SeedRequest{
			SecretID: secretID,
			Mount:    mount,
			Path:     vaultPath,
			Mode:     mode,
			Spec:     genSpec,
			OpPolicy: r.seedPolicy,
			OpTTL:    r.seedTTL,
		},
	}, nil
}

func validateOpTTL(name string, ttl time.Duration) error {
	if ttl == 0 {
		return nil
	}
	if ttl < MinOpTokenTTL || ttl > MaxOpTokenTTL {
		return fmt.Errorf("hubvault: %s %s out of range [%s, %s]", name, ttl, MinOpTokenTTL, MaxOpTokenTTL)
	}
	return nil
}

func hasGeneratorConfig(g SecretGeneratorSpec) bool {
	return g.Generator != "" || len(g.Keys) > 0 ||
		g.Encoding != "" || g.Length != 0 || g.BcryptCost != 0 ||
		g.Comment != "" || g.PrivateKeyField != "" || g.PublicKeyField != "" ||
		g.ValueField != "" || g.PasswordField != "" || g.HashField != ""
}

func specAllowsRepo(spec SecretSpec, hubRepoID, repoName string) bool {
	return repoListAllows(spec.Repos, hubRepoID, repoName)
}

func hasPrefixMatch(fullPath string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(fullPath, p) {
			return true
		}
	}
	return false
}
