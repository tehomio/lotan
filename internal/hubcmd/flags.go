package hubcmd

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/fspath"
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
	DefaultDispatchInterval = 5 * time.Second
	DefaultWorkspaceDir     = "~/" + fspath.AppDirName + "/hub-workspaces"
)

// Environment variables that set serve's dispatch-related defaults. An
// explicit flag wins over them.
const (
	envDBDriver         serverEnv = "LOTAN_SERVER_DB_DRIVER"
	envDBDSN            serverEnv = "LOTAN_SERVER_DB_DSN"
	envLeaseTTL         serverEnv = "LOTAN_SERVER_LEASE_TTL"
	envDispatchInterval serverEnv = "LOTAN_SERVER_DISPATCH_INTERVAL"
	envStrictWorkerAuth serverEnv = "LOTAN_SERVER_STRICT_WORKER_AUTH"
	envAuthConfig       serverEnv = "LOTAN_SERVER_AUTH_CONFIG"
	envReposConfig      serverEnv = "LOTAN_SERVER_REPOS_CONFIG"
	envWorkspaceDir     serverEnv = "LOTAN_SERVER_WORKSPACE_DIR"
	envSupervisorConfig serverEnv = "LOTAN_SERVER_SUPERVISOR_CONFIG"
)

// ServeFlags holds the raw dispatch-related serve flags as bound on a
// FlagSet. Resolve turns them into a validated ServeConfig.
type ServeFlags struct {
	fs *pflag.FlagSet

	dbDriver         *string
	dbDSN            *string
	leaseTTL         *string
	dispatchInterval *string
	strictWorkerAuth *bool
	authConfig       *string
	reposConfig      *string
	workspaceDir     *string
	supervisorConfig *string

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
	DispatchInterval time.Duration
	StrictWorkerAuth bool
	AuthConfig       string
	ReposConfig      string
	WorkspaceDir     string
	// SupervisorConfig is the trusted server-side supervisor config path; empty
	// leaves the server-hosted supervisor features off.
	SupervisorConfig string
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
	f.dispatchInterval = fs.String("dispatch-interval", f.envDurationString(envDispatchInterval, DefaultDispatchInterval), "how often queued beads are dispatched to workers (positive duration)")
	f.strictWorkerAuth = fs.Bool("strict-worker-auth", f.envBool(envStrictWorkerAuth), "refuse the admin --token-file as a worker credential; require per-worker tokens")
	f.authConfig = fs.String("auth-config", envString(envAuthConfig, ""), "declarative worker-token file synced on startup")
	f.reposConfig = fs.String("repos-config", envString(envReposConfig, ""), "declarative repository mapping file")
	f.workspaceDir = fs.String("workspace-dir", envString(envWorkspaceDir, DefaultWorkspaceDir), "directory holding hub-managed worker workspaces")
	f.supervisorConfig = fs.String("supervisor-config", envString(envSupervisorConfig, ""), "trusted server-side supervisor config (Vault, deploy adapters, hosted flows, release train); enables the server-backed supervisor features")
	return f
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
// environment) selects postgres.
func (f *ServeFlags) Resolve() (ServeConfig, error) {
	if f.envErr != nil {
		return ServeConfig{}, f.envErr
	}
	leaseTTL, err := parsePositiveDuration("--lease-ttl", *f.leaseTTL)
	if err != nil {
		return ServeConfig{}, err
	}
	dispatch, err := parsePositiveDuration("--dispatch-interval", *f.dispatchInterval)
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
	return ServeConfig{
		DBDriver:         driver,
		DBDSN:            dsn,
		LeaseTTL:         leaseTTL,
		DispatchInterval: dispatch,
		StrictWorkerAuth: *f.strictWorkerAuth,
		AuthConfig:       *f.authConfig,
		ReposConfig:      *f.reposConfig,
		WorkspaceDir:     workspace,
		SupervisorConfig: *f.supervisorConfig,
	}, nil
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
