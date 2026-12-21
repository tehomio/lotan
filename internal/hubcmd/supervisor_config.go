package hubcmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// maxSupervisorConfigBytes bounds a --supervisor-config file.
const maxSupervisorConfigBytes = 256 << 10

// Defaults of the trusted --supervisor-config.
const (
	// DefaultReleaseWatchInterval is how often the release-train watcher
	// looks for a newly cut .0 release when [release_train] watch is on.
	DefaultReleaseWatchInterval = 5 * time.Minute
	// DefaultBranchSyncInterval is how often the branch syncer checks held PRs
	// when [release_train] sync_held_prs is on.
	DefaultBranchSyncInterval = hubsupervisor.DefaultBranchSyncInterval
	// workerTokenTTLMargin is added to --lease-ttl for a worker's Vault token
	// when [vault] sets no lease_token_ttl.
	workerTokenTTLMargin  = 2 * time.Minute
	minVaultRenewInterval = time.Minute
	maxVaultRenewInterval = 24 * time.Hour
)

// Names of the flows lotan-server can host from --supervisor-config. The
// other supervisor flows (closeout, renovate, alerts, unblock, deploy) have no
// server-side source yet and are refused rather than silently ignored.
const flowVault = hubsupervisor.VaultFlowName

// SupervisorConfig is the validated, trusted server-side --supervisor-config.
// It is read only from the operator's own file, never from a repository.
type SupervisorConfig struct {
	// Vault is the server's Vault client; nil without a [vault] table.
	Vault *hubvault.Client
	// WorkerPolicy resolves the per-lease worker Vault policy; nil when no
	// worker policy is configured.
	WorkerPolicy hubvault.PolicyFunc
	// WorkerTokenTTL is the worker token lifetime; zero means --lease-ttl plus
	// a margin.
	WorkerTokenTTL time.Duration
	// VaultRenewInterval is the server token's renewal cadence; zero means the
	// flow's default.
	VaultRenewInterval time.Duration
	// VaultFlow reports whether the server renews its own Vault token.
	VaultFlow bool
	// Adapters are the trusted deploy adapters, by name.
	Adapters map[string]hubdeploy.DeployAdapterConfig
	// ReleaseWatch turns the release-train watcher on, every
	// ReleaseWatchInterval.
	ReleaseWatch         bool
	ReleaseWatchInterval time.Duration
	// SyncHeldPRs turns the server-side branch syncer on for held pull
	// requests (when a server forge is configured), every SyncInterval.
	SyncHeldPRs  bool
	SyncInterval time.Duration
	// Dependencies selects pending dependency-update pull requests for the
	// release-train API and branch syncer exclusion.
	Dependencies releasetrain.DepMatcher
	// Forge is the server's pure-Go GitHub client; nil without a [forge]
	// table. ForgeConfig is the validated configuration it was built from (its
	// host and CA settings also configure the mirrors' git auth); the zero
	// value without a [forge] table.
	Forge       *hubforge.Client
	ForgeConfig hubforge.Config
}

// DefaultSupervisorConfig returns the server-side supervisor defaults applied
// when --supervisor-config is omitted.
func DefaultSupervisorConfig() SupervisorConfig {
	return SupervisorConfig{
		ReleaseWatchInterval: DefaultReleaseWatchInterval,
		SyncHeldPRs:          true,
		SyncInterval:         DefaultBranchSyncInterval,
		Dependencies:         releasetrain.DefaultDepMatcher(),
	}
}

type supervisorConfigFile struct {
	Vault        *vaultTable          `toml:"vault"`
	Forge        *forgeTable          `toml:"forge"`
	Deploy       deployTable          `toml:"deploy"`
	Flows        map[string]flowTable `toml:"flows"`
	ReleaseTrain releaseTrainTable    `toml:"release_train"`
	Dependencies dependenciesTable    `toml:"dependencies"`
}

type vaultTable struct {
	Address        string            `toml:"address"`
	Namespace      string            `toml:"namespace"`
	TokenFile      string            `toml:"token_file"`
	CACert         string            `toml:"ca_cert"`
	CAPath         string            `toml:"ca_path"`
	Timeout        string            `toml:"timeout"`
	RenewInterval  string            `toml:"renew_interval"`
	WorkerPolicy   string            `toml:"worker_policy"`
	WorkerPolicies map[string]string `toml:"worker_policies"`
	LeaseTokenTTL  string            `toml:"lease_token_ttl"`
}

// forgeTable is the [forge] table: exactly one credential mode (the GitHub
// App fields, token_file or token_env) plus optional transport settings.
// hubforge.New validates it.
type forgeTable struct {
	AppID          int64    `toml:"app_id"`
	InstallationID int64    `toml:"installation_id"`
	PrivateKeyFile string   `toml:"private_key_file"`
	Repositories   []string `toml:"repositories"`
	TokenFile      string   `toml:"token_file"`
	TokenEnv       string   `toml:"token_env"`
	Host           string   `toml:"host"`
	APIURL         string   `toml:"api_url"`
	CACert         string   `toml:"ca_cert"`
	CAPath         string   `toml:"ca_path"`
	Timeout        string   `toml:"timeout"`
}

type deployTable struct {
	Adapters map[string]adapterTable `toml:"adapters"`
}

type adapterTable struct {
	Command         []string          `toml:"command"`
	Timeout         string            `toml:"timeout"`
	RequireApproval bool              `toml:"require_approval"`
	VaultPolicy     string            `toml:"vault_policy"`
	BlastPatterns   []string          `toml:"blast_patterns"`
	Env             map[string]string `toml:"env"`
}

type flowTable struct {
	Enabled *bool `toml:"enabled"`
}

type releaseTrainTable struct {
	Watch         bool   `toml:"watch"`
	WatchInterval string `toml:"watch_interval"`
	SyncHeldPRs   *bool  `toml:"sync_held_prs"`
	SyncInterval  string `toml:"sync_interval"`
}

type dependenciesTable struct {
	Authors []string `toml:"authors"`
	Labels  []string `toml:"labels"`
}

// LoadSupervisorConfig reads and validates the --supervisor-config file at
// path. Unknown keys are refused (the file is trusted and fails closed), as
// are an unsafe Vault address, an invalid deploy adapter (see
// hubdeploy.DeployAdapterConfig.Validate) and a flow lotan-server cannot host.
func LoadSupervisorConfig(path string) (SupervisorConfig, error) {
	f, err := os.Open(path) //nolint:gosec // operator-chosen --supervisor-config
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSupervisorConfigBytes+1))
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: %w", path, err)
	}
	if len(b) > maxSupervisorConfigBytes {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: larger than %d bytes", path, maxSupervisorConfigBytes)
	}
	cfg, err := ParseSupervisorConfig(string(b))
	if err != nil {
		return SupervisorConfig{}, fmt.Errorf("--supervisor-config %s: %w", path, err)
	}
	return cfg, nil
}

// ParseSupervisorConfig parses and validates a --supervisor-config TOML
// document.
func ParseSupervisorConfig(doc string) (SupervisorConfig, error) {
	var raw supervisorConfigFile
	md, err := toml.Decode(doc, &raw)
	if err != nil {
		return SupervisorConfig{}, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		return SupervisorConfig{}, fmt.Errorf("unknown key %s", un[0])
	}
	cfg := DefaultSupervisorConfig()
	if raw.Vault != nil {
		if err := cfg.applyVault(*raw.Vault); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if raw.Forge != nil {
		if err := cfg.applyForge(*raw.Forge); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if cfg.Adapters, err = parseAdapters(raw.Deploy.Adapters, cfg.Vault != nil); err != nil {
		return SupervisorConfig{}, err
	}
	if err := cfg.applyFlows(raw.Flows); err != nil {
		return SupervisorConfig{}, err
	}
	rt := raw.ReleaseTrain
	cfg.ReleaseWatch = rt.Watch
	if rt.WatchInterval != "" {
		if cfg.ReleaseWatchInterval, err = parsePositiveDuration("release_train.watch_interval", rt.WatchInterval); err != nil {
			return SupervisorConfig{}, err
		}
	}
	if rt.SyncHeldPRs != nil {
		cfg.SyncHeldPRs = *rt.SyncHeldPRs
	}
	if rt.SyncInterval != "" {
		if cfg.SyncInterval, err = parsePositiveDuration("release_train.sync_interval", rt.SyncInterval); err != nil {
			return SupervisorConfig{}, err
		}
	}
	deps := releasetrain.DepMatcher{
		Authors: raw.Dependencies.Authors,
		Labels:  raw.Dependencies.Labels,
	}
	if !md.IsDefined("dependencies", "authors") {
		deps.Authors = releasetrain.DefaultDepMatcher().Authors
	}
	if err := deps.Validate(); err != nil {
		return SupervisorConfig{}, err
	}
	cfg.Dependencies = deps
	return cfg, nil
}

func (c *SupervisorConfig) applyForge(t forgeTable) error {
	timeout := time.Duration(0)
	if t.Timeout != "" {
		var err error
		if timeout, err = parsePositiveDuration("forge.timeout", t.Timeout); err != nil {
			return err
		}
	}
	fc, client, err := newForgeClient(hubforge.Config{
		AppID: t.AppID, InstallationID: t.InstallationID, PrivateKeyFile: t.PrivateKeyFile, Repositories: t.Repositories,
		TokenFile: t.TokenFile, TokenEnv: t.TokenEnv, Host: t.Host, APIURL: t.APIURL,
		CACert: t.CACert, CAPath: t.CAPath, Timeout: timeout,
	})
	if err != nil {
		return fmt.Errorf("forge: %w", err)
	}
	c.Forge, c.ForgeConfig = client, fc
	return nil
}

// newForgeClient home-expands the file paths of fc and builds the client with
// hubforge.New, which refuses mixed or incomplete credential modes and
// unsafe values; it does no network and opens no key or token file. It returns
// the expanded configuration alongside the client.
func newForgeClient(fc hubforge.Config) (hubforge.Config, *hubforge.Client, error) {
	for _, f := range []struct {
		name string
		p    *string
	}{
		{"private_key_file", &fc.PrivateKeyFile}, {"token_file", &fc.TokenFile}, {"ca_cert", &fc.CACert}, {"ca_path", &fc.CAPath},
	} {
		if *f.p == "" {
			continue
		}
		out, err := expandHome(*f.p)
		if err != nil {
			return hubforge.Config{}, nil, fmt.Errorf("%s: %w", f.name, err)
		}
		*f.p = out
	}
	client, err := hubforge.New(fc)
	if err != nil {
		return hubforge.Config{}, nil, err
	}
	return fc, client, nil
}

func (c *SupervisorConfig) applyVault(v vaultTable) error {
	vc := hubvault.Config{
		Address: v.Address, Namespace: v.Namespace, CACert: v.CACert, CAPath: v.CAPath,
	}
	if v.TokenFile != "" {
		p, err := expandHome(v.TokenFile)
		if err != nil {
			return fmt.Errorf("vault.token_file: %w", err)
		}
		vc.TokenFile = p
	}
	var err error
	if v.Timeout != "" {
		if vc.Timeout, err = parsePositiveDuration("vault.timeout", v.Timeout); err != nil {
			return err
		}
	}
	// hubvault.New refuses an empty or unsafe address (not https and not
	// loopback http, or with user info) and a missing token; it does no I/O.
	if c.Vault, err = hubvault.New(vc); err != nil {
		return fmt.Errorf("vault: %w", err)
	}
	if v.RenewInterval != "" {
		d, err := parsePositiveDuration("vault.renew_interval", v.RenewInterval)
		if err != nil {
			return err
		}
		if d < minVaultRenewInterval || d > maxVaultRenewInterval {
			return fmt.Errorf("vault.renew_interval must be from %s to %s", minVaultRenewInterval, maxVaultRenewInterval)
		}
		c.VaultRenewInterval = d
	}
	if v.LeaseTokenTTL != "" {
		if c.WorkerTokenTTL, err = parsePositiveDuration("vault.lease_token_ttl", v.LeaseTokenTTL); err != nil {
			return err
		}
	}
	policies := map[string]string{}
	for k, p := range v.WorkerPolicies {
		if strings.TrimSpace(k) == "" {
			return errors.New("vault.worker_policies: a key (hub_repo_id or hub_repo_id/workflow) is empty")
		}
		if err := checkPolicyName("vault.worker_policies."+k, p); err != nil {
			return err
		}
		// hub_repo_id is lowercase; the workflow part keeps its case.
		repo, wf, hasWF := strings.Cut(k, "/")
		k = strings.ToLower(repo)
		if hasWF {
			k += "/" + wf
		}
		policies[k] = p
	}
	if v.WorkerPolicy != "" {
		if err := checkPolicyName("vault.worker_policy", v.WorkerPolicy); err != nil {
			return err
		}
	}
	if v.WorkerPolicy != "" || len(policies) > 0 {
		def := v.WorkerPolicy
		c.WorkerPolicy = func(hubRepoID, workflow string) string {
			if p, ok := policies[hubRepoID+"/"+workflow]; ok {
				return p
			}
			if p, ok := policies[hubRepoID]; ok {
				return p
			}
			return def
		}
	}
	c.VaultFlow = true
	return nil
}

func checkPolicyName(key, p string) error {
	if p == "" || strings.ContainsFunc(p, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("%s must be a non-empty Vault policy name without whitespace or control characters", key)
	}
	return nil
}

func parseAdapters(raw map[string]adapterTable, haveVault bool) (map[string]hubdeploy.DeployAdapterConfig, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make(map[string]hubdeploy.DeployAdapterConfig, len(raw))
	for _, name := range names {
		a := raw[name]
		key := "deploy.adapters." + name
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("deploy.adapters: an adapter name is empty")
		}
		ac := hubdeploy.DeployAdapterConfig{
			Command: a.Command, RequireApproval: a.RequireApproval, VaultPolicy: strings.TrimSpace(a.VaultPolicy),
			BlastPatterns: a.BlastPatterns, Env: a.Env,
		}
		if a.Timeout != "" {
			var err error
			if ac.Timeout, err = parsePositiveDuration(key+".timeout", a.Timeout); err != nil {
				return nil, err
			}
		}
		if err := ac.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if ac.VaultPolicy != "" {
			if !haveVault {
				return nil, fmt.Errorf("%s: vault_policy needs a [vault] table", key)
			}
			if err := checkPolicyName(key+".vault_policy", ac.VaultPolicy); err != nil {
				return nil, err
			}
		}
		out[name] = ac
	}
	return out, nil
}

func (c *SupervisorConfig) applyFlows(raw map[string]flowTable) error {
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name != flowVault {
			return fmt.Errorf("flows.%s: lotan-server hosts only the %q flow", name, flowVault)
		}
		if f := raw[name]; f.Enabled != nil {
			if *f.Enabled && c.Vault == nil {
				return fmt.Errorf("flows.%s: enabled needs a [vault] table", name)
			}
			c.VaultFlow = *f.Enabled
		}
	}
	return nil
}
