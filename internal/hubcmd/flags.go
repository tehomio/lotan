package hubcmd

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/oidcrp"
)

// Hub store drivers accepted by --db-driver.
const (
	DBDriverSQLite   = "sqlite"
	DBDriverPostgres = "postgres"
)

// Built-in serve defaults for the hub store, dispatch and workspace settings.
const (
	DefaultDBDriver         = DBDriverSQLite
	DefaultDBDSN            = "~/" + fspath.AppDirName + "/hub.sqlite"
	DefaultLeaseTTL         = 5 * time.Minute
	DefaultLeaseAckTimeout  = hubdispatch.DefaultAckTimeout
	DefaultDispatchInterval = 5 * time.Second
	DefaultCloseoutInterval = hubcloseout.DefaultInterval
	DefaultWorkspaceDir     = "~/" + fspath.AppDirName + "/hub-workspaces"
)

// Environment variables that set serve's dispatch-related defaults. An
// explicit flag wins over them.
const (
	envDBDriver         serverEnv = "LOTAN_SERVER_DB_DRIVER"
	envDBDSN            serverEnv = "LOTAN_SERVER_DB_DSN"
	envLeaseTTL         serverEnv = "LOTAN_SERVER_LEASE_TTL"
	envLeaseAckTimeout  serverEnv = "LOTAN_SERVER_LEASE_ACK_TIMEOUT"
	envDispatchInterval serverEnv = "LOTAN_SERVER_DISPATCH_INTERVAL"
	envCloseoutInterval serverEnv = "LOTAN_SERVER_CLOSEOUT_INTERVAL"
	envStrictWorkerAuth serverEnv = "LOTAN_SERVER_STRICT_WORKER_AUTH"
	envAuthConfig       serverEnv = "LOTAN_SERVER_AUTH_CONFIG"
	envReposConfig      serverEnv = "LOTAN_SERVER_REPOS_CONFIG"
	envWorkspaceDir     serverEnv = "LOTAN_SERVER_WORKSPACE_DIR"
	envSupervisorConfig serverEnv = "LOTAN_SERVER_SUPERVISOR_CONFIG"
	envOIDCConfig       serverEnv = "LOTAN_SERVER_OIDC_CONFIG"

	// The standalone server forge (a [forge] table in --supervisor-config is
	// the alternative; setting both is refused).
	envForgeAppID          serverEnv = "LOTAN_SERVER_FORGE_APP_ID"
	envForgeInstallationID serverEnv = "LOTAN_SERVER_FORGE_INSTALLATION_ID"
	envForgePrivateKeyFile serverEnv = "LOTAN_SERVER_FORGE_PRIVATE_KEY_FILE"
	envForgeRepositories   serverEnv = "LOTAN_SERVER_FORGE_REPOSITORIES"
	envForgeTokenFile      serverEnv = "LOTAN_SERVER_FORGE_TOKEN_FILE"
	envForgeTokenEnv       serverEnv = "LOTAN_SERVER_FORGE_TOKEN_ENV"
	envForgeHost           serverEnv = "LOTAN_SERVER_FORGE_HOST"
	envForgeAPIURL         serverEnv = "LOTAN_SERVER_FORGE_API_URL"
	envForgeCACert         serverEnv = "LOTAN_SERVER_FORGE_CA_CERT"
	envForgeCAPath         serverEnv = "LOTAN_SERVER_FORGE_CA_PATH"
	envForgeTimeout        serverEnv = "LOTAN_SERVER_FORGE_TIMEOUT"
)

// forgeEnvs and forgeFlagNames list every standalone forge setting; any one
// of them set (flag or environment) selects the standalone forge.
var (
	forgeEnvs = []serverEnv{
		envForgeAppID, envForgeInstallationID, envForgePrivateKeyFile, envForgeRepositories, envForgeTokenFile,
		envForgeTokenEnv, envForgeHost, envForgeAPIURL, envForgeCACert, envForgeCAPath, envForgeTimeout,
	}
	forgeFlagNames = []string{
		"forge-app-id", "forge-installation-id", "forge-private-key-file", "forge-repositories", "forge-token-file",
		"forge-token-env", "forge-host", "forge-api-url", "forge-ca-cert", "forge-ca-path", "forge-timeout",
	}
)

// ServeFlags holds the raw dispatch-related serve flags as bound on a
// FlagSet. Resolve turns them into a validated ServeConfig.
type ServeFlags struct {
	fs *pflag.FlagSet

	dbDriver         *string
	dbDSN            *string
	leaseTTL         *string
	leaseAckTimeout  *string
	dispatchInterval *string
	closeoutInterval *string
	strictWorkerAuth *bool
	authConfig       *string
	reposConfig      *string
	workspaceDir     *string
	supervisorConfig *string
	oidcConfig       *string

	forgeAppID          *int64
	forgeInstallationID *int64
	forgePrivateKeyFile *string
	forgeRepositories   *[]string
	forgeTokenFile      *string
	forgeTokenEnv       *string
	forgeHost           *string
	forgeAPIURL         *string
	forgeCACert         *string
	forgeCAPath         *string
	forgeTimeout        *string

	// envErr is the first unparsable environment default, reported by Resolve.
	envErr error
}

// ServeConfig is the validated dispatch-related configuration of
// `lotan-server serve`. Paths are home-expanded; empty AuthConfig and
// ReposConfig mean unset.
type ServeConfig struct {
	DBDriver         string
	DBDSN            string
	LeaseTTL         time.Duration
	LeaseAckTimeout  time.Duration
	DispatchInterval time.Duration
	CloseoutInterval time.Duration
	StrictWorkerAuth bool
	AuthConfig       string
	ReposConfig      string
	WorkspaceDir     string
	// SupervisorConfig is the trusted server-side supervisor config path; empty
	// leaves the server-hosted supervisor features off.
	SupervisorConfig string
	// Forge is the standalone server forge built from the --forge-* flags and
	// LOTAN_SERVER_FORGE_* variables, nil when none is set. ForgeConfig is the
	// validated configuration it was built from.
	Forge       *hubforge.Client
	ForgeConfig hubforge.Config
	// OIDC is the validated --oidc-config, nil when OIDC sign-in is off. It
	// is loaded without contacting the provider.
	OIDC *oidcrp.Config
}

// BindServeFlags registers the dispatch-related serve flags on fs. Each
// flag's default is its LOTAN_SERVER_* environment variable when that is set
// and non-empty, else the built-in default; an explicit flag wins over both.
// Environment values are validated by Resolve.
func BindServeFlags(fs *pflag.FlagSet) *ServeFlags {
	f := &ServeFlags{fs: fs}
	f.dbDriver = fs.String("db-driver", envString(envDBDriver, DefaultDBDriver), "hub store driver: sqlite or postgres (a postgres:// or postgresql:// --db-dsn implies postgres)")
	f.dbDSN = fs.String("db-dsn", envString(envDBDSN, DefaultDBDSN), "hub store DSN (SQLite file path, or a postgres:// URL)")
	f.leaseTTL = fs.String("lease-ttl", f.envDurationString(envLeaseTTL, DefaultLeaseTTL), "lease time-to-live without renewal (positive duration)")
	f.leaseAckTimeout = fs.String("lease-ack-timeout", f.envDurationString(envLeaseAckTimeout, DefaultLeaseAckTimeout), "how long a dispatched lease waits for the worker's acknowledgement before its bead is re-dispatched (positive duration)")
	f.dispatchInterval = fs.String("dispatch-interval", f.envDurationString(envDispatchInterval, DefaultDispatchInterval), "how often queued beads are dispatched to workers (positive duration)")
	f.closeoutInterval = fs.String("closeout-interval", f.envDurationString(envCloseoutInterval, DefaultCloseoutInterval), "how often the server-side epic closeout pass runs (positive duration)")
	f.strictWorkerAuth = fs.Bool("strict-worker-auth", f.envBool(envStrictWorkerAuth), "refuse the admin --token-file as a worker credential; require per-worker tokens")
	f.authConfig = fs.String("auth-config", envString(envAuthConfig, ""), "declarative worker-token file synced on startup")
	f.reposConfig = fs.String("repos-config", envString(envReposConfig, ""), "declarative repository mapping file")
	f.workspaceDir = fs.String("workspace-dir", envString(envWorkspaceDir, DefaultWorkspaceDir), "directory holding hub-managed worker workspaces")
	f.supervisorConfig = fs.String("supervisor-config", envString(envSupervisorConfig, ""), "trusted server-side supervisor config (Vault, deploy adapters, hosted flows, release train); enables the server-backed supervisor features")
	f.oidcConfig = fs.String("oidc-config", envString(envOIDCConfig, ""), "OpenID Connect sign-in config (TOML); enables browser sign-in through the provider (refused with --insecure-no-auth)")
	f.forgeAppID = fs.Int64("forge-app-id", f.envInt64(envForgeAppID), "GitHub App ID for the server forge (with --forge-installation-id and --forge-private-key-file)")
	f.forgeInstallationID = fs.Int64("forge-installation-id", f.envInt64(envForgeInstallationID), "GitHub App installation ID for the server forge")
	f.forgePrivateKeyFile = fs.String("forge-private-key-file", envString(envForgePrivateKeyFile, ""), "GitHub App private key (PEM) file, re-read on every token mint")
	f.forgeRepositories = fs.StringSlice("forge-repositories", envList(envForgeRepositories), "comma-separated repository allowlist (repo or owner/repo) scoping a GitHub App")
	f.forgeTokenFile = fs.String("forge-token-file", envString(envForgeTokenFile, ""), "file holding a forge bearer token (PAT), re-read on every call")
	f.forgeTokenEnv = fs.String("forge-token-env", envString(envForgeTokenEnv, ""), "name of the environment variable holding a forge bearer token")
	f.forgeHost = fs.String("forge-host", envString(envForgeHost, hubforge.DefaultHost), "forge host (GitHub Enterprise Server hostname)")
	f.forgeAPIURL = fs.String("forge-api-url", envString(envForgeAPIURL, ""), "forge REST API base URL (default derived from --forge-host)")
	f.forgeCACert = fs.String("forge-ca-cert", envString(envForgeCACert, ""), "extra PEM CA file for the forge API and git over HTTPS")
	f.forgeCAPath = fs.String("forge-ca-path", envString(envForgeCAPath, ""), "extra PEM CA directory for the forge API and git over HTTPS")
	f.forgeTimeout = fs.String("forge-timeout", f.envDurationString(envForgeTimeout, hubforge.DefaultTimeout), "bound on one forge API call (positive duration)")
	return f
}

// envInt64 returns the parsed environment integer when set and valid, else 0.
// An invalid value is recorded for Resolve to report.
func (f *ServeFlags) envInt64(e serverEnv) int64 {
	v, name := e.get()
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil && f.envErr == nil {
		f.envErr = fmt.Errorf("%s: %w", name, err)
	}
	return n
}

// envList returns the environment's comma-separated values, nil when unset.
func envList(e serverEnv) []string {
	v, _ := e.get()
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// trimEntries trims whitespace around each entry and drops the empty ones, so
// "a, b," reads as the allowlist [a b].
func trimEntries(in []string) []string {
	var out []string
	for _, e := range in {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// forgeSet reports whether any --forge-* flag or LOTAN_SERVER_FORGE_*
// variable is set.
func (f *ServeFlags) forgeSet() bool {
	for _, name := range forgeFlagNames {
		if f.fs.Changed(name) {
			return true
		}
	}
	return slices.ContainsFunc(forgeEnvs, envSet)
}

// resolveForge builds the standalone forge client when any forge setting is
// present, else returns nil.
func (f *ServeFlags) resolveForge() (hubforge.Config, *hubforge.Client, error) {
	if !f.forgeSet() {
		return hubforge.Config{}, nil, nil
	}
	timeout, err := parsePositiveDuration("--forge-timeout", *f.forgeTimeout)
	if err != nil {
		return hubforge.Config{}, nil, err
	}
	fc, client, err := newForgeClient(hubforge.Config{
		AppID: *f.forgeAppID, InstallationID: *f.forgeInstallationID, PrivateKeyFile: *f.forgePrivateKeyFile,
		Repositories: trimEntries(*f.forgeRepositories), TokenFile: *f.forgeTokenFile, TokenEnv: *f.forgeTokenEnv,
		Host: *f.forgeHost, APIURL: *f.forgeAPIURL, CACert: *f.forgeCACert, CAPath: *f.forgeCAPath, Timeout: timeout,
	})
	if err != nil {
		return hubforge.Config{}, nil, fmt.Errorf("--forge-*: %w", err)
	}
	return fc, client, nil
}

// envDurationString returns the environment duration text when set and valid,
// else the default's text. An invalid value is recorded for Resolve to report.
func (f *ServeFlags) envDurationString(e serverEnv, def time.Duration) string {
	v, name := e.get()
	if v == "" {
		return def.String()
	}
	if _, err := time.ParseDuration(v); err != nil && f.envErr == nil {
		f.envErr = fmt.Errorf("%s: %w", name, err)
	}
	return v
}

// envBool returns the parsed environment boolean when set and valid, else
// false. An invalid value is recorded for Resolve to report.
func (f *ServeFlags) envBool(e serverEnv) bool {
	v, name := e.get()
	if v == "" {
		return false
	}
	b, err := strconv.ParseBool(v)
	if err != nil && f.envErr == nil {
		f.envErr = fmt.Errorf("%s: %w", name, err)
	}
	return b
}

// Resolve validates the parsed flags and returns the serve configuration.
// It refuses a non-positive duration, an unknown driver, a postgres DSN
// combined with an explicit sqlite driver, and an invalid environment default.
// A postgres:// or postgresql:// DSN with no explicit --db-driver (flag or
// environment) selects postgres. A --oidc-config is loaded and validated
// here, and refused when the same FlagSet's --insecure-no-auth is set.
func (f *ServeFlags) Resolve() (ServeConfig, error) {
	if f.envErr != nil {
		return ServeConfig{}, f.envErr
	}
	leaseTTL, err := parsePositiveDuration("--lease-ttl", *f.leaseTTL)
	if err != nil {
		return ServeConfig{}, err
	}
	ackTimeout, err := parsePositiveDuration("--lease-ack-timeout", *f.leaseAckTimeout)
	if err != nil {
		return ServeConfig{}, err
	}
	dispatch, err := parsePositiveDuration("--dispatch-interval", *f.dispatchInterval)
	if err != nil {
		return ServeConfig{}, err
	}
	closeoutInterval, err := parsePositiveDuration("--closeout-interval", *f.closeoutInterval)
	if err != nil {
		return ServeConfig{}, err
	}
	driver, dsn, err := resolveStore(f.fs, *f.dbDriver, *f.dbDSN)
	if err != nil {
		return ServeConfig{}, err
	}
	workspace, err := expandHome(*f.workspaceDir)
	if err != nil {
		return ServeConfig{}, fmt.Errorf("--workspace-dir: %w", err)
	}
	forgeCfg, forgeClient, err := f.resolveForge()
	if err != nil {
		return ServeConfig{}, err
	}
	oidcCfg, err := loadOIDCConfig(*f.oidcConfig, f.insecureNoAuth())
	if err != nil {
		return ServeConfig{}, err
	}
	return ServeConfig{
		DBDriver:         driver,
		DBDSN:            dsn,
		LeaseTTL:         leaseTTL,
		LeaseAckTimeout:  ackTimeout,
		DispatchInterval: dispatch,
		CloseoutInterval: closeoutInterval,
		StrictWorkerAuth: *f.strictWorkerAuth,
		AuthConfig:       *f.authConfig,
		ReposConfig:      *f.reposConfig,
		WorkspaceDir:     workspace,
		SupervisorConfig: *f.supervisorConfig,
		Forge:            forgeClient,
		ForgeConfig:      forgeCfg,
		OIDC:             oidcCfg,
	}, nil
}

// insecureNoAuth reports whether serve's --insecure-no-auth, bound on the
// same FlagSet, is set.
func (f *ServeFlags) insecureNoAuth() bool {
	fl := f.fs.Lookup("insecure-no-auth")
	return fl != nil && fl.Value.String() == "true"
}

// resolveStore validates a --db-driver/--db-dsn pair bound on fs and returns
// the effective driver and (home-expanded, for SQLite) DSN.
func resolveStore(fs *pflag.FlagSet, driver, dsn string) (string, string, error) {
	if dsn == "" {
		return "", "", errors.New("--db-dsn must not be empty")
	}
	explicitDriver := fs.Changed("db-driver") || envSet(envDBDriver)
	postgresDSN := strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
	switch {
	case driver == DBDriverSQLite && postgresDSN && !explicitDriver:
		driver = DBDriverPostgres
	case driver == DBDriverSQLite && postgresDSN:
		return "", "", errors.New("--db-dsn is a postgres URL but --db-driver is sqlite")
	case driver != DBDriverSQLite && driver != DBDriverPostgres:
		return "", "", fmt.Errorf("--db-driver must be %q or %q", DBDriverSQLite, DBDriverPostgres)
	}
	if driver == DBDriverSQLite && !postgresDSN {
		var err error
		if dsn, err = expandHome(dsn); err != nil {
			return "", "", fmt.Errorf("--db-dsn: %w", err)
		}
	}
	return driver, dsn, nil
}

// StoreFlags holds the raw --db-driver and --db-dsn flags that
// `lotan-server token` shares with serve.
type StoreFlags struct {
	fs       *pflag.FlagSet
	dbDriver *string
	dbDSN    *string
}

// BindStoreFlags registers --db-driver and --db-dsn on fs with the same
// environment defaults as BindServeFlags.
func BindStoreFlags(fs *pflag.FlagSet) *StoreFlags {
	return &StoreFlags{
		fs:       fs,
		dbDriver: fs.String("db-driver", envString(envDBDriver, DefaultDBDriver), "hub store driver: sqlite or postgres (a postgres:// or postgresql:// --db-dsn implies postgres)"),
		dbDSN:    fs.String("db-dsn", envString(envDBDSN, DefaultDBDSN), "hub store DSN (SQLite file path, or a postgres:// URL)"),
	}
}

// Resolve validates the parsed flags and returns the effective driver and DSN.
func (f *StoreFlags) Resolve() (driver, dsn string, err error) {
	return resolveStore(f.fs, *f.dbDriver, *f.dbDSN)
}

// envSet reports whether e is set to a non-empty value.
func envSet(e serverEnv) bool {
	v, _ := e.get()
	return v != ""
}

// parsePositiveDuration parses a duration flag value and refuses zero or
// negative durations, naming the flag.
func parsePositiveDuration(flag, value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", flag, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", flag)
	}
	return d, nil
}

// expandHome expands a leading "~" in p, refusing "~name" forms and an
// unknown home directory.
func expandHome(p string) (string, error) {
	out, ok := fspath.ExpandUser(p)
	if !ok {
		return "", fmt.Errorf("cannot expand %q: home directory unknown or unsupported form", p)
	}
	return out, nil
}
