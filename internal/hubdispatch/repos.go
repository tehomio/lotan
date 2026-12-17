package hubdispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// defaultDoltPort is the MySQL-wire port assumed when none is given.
const defaultDoltPort = 3306

// maxReposConfigBytes bounds how much of a --repos-config file is read.
const maxReposConfigBytes = 1 << 20

// Repository resolution errors.
var (
	// ErrRepoNotAllowed: the repository is not in --repos-config and the
	// config sets allow_worker_advertised = false.
	ErrRepoNotAllowed = errors.New("repository is not in the hub's repos config and worker-advertised repositories are not allowed")
	// ErrNoTracker: the worker advertised no usable Dolt tracker (host and
	// database are required) and no static entry maps the repository.
	ErrNoTracker = errors.New("worker advertised no shared Dolt tracker (dolt_host and dolt_database are required)")
)

// ReposConfig is the parsed --repos-config document:
//
//	allow_worker_advertised = true   # default; false admits only [[repos]]
//
//	[[repos]]
//	id = "org/repo"                  # optional; defaults to repo_name, else host:port/database
//	repo_name = "org/repo"
//	dolt_host = "dolt.internal"
//	dolt_port = 3306                 # optional; default 3306
//	dolt_database = "repo"
//	dolt_prefix = "repo"             # optional
//	git_remote_url = "git@github.com:org/repo.git"  # optional
//	default_branch = "main"          # optional
//
// A static entry always wins over what a worker advertises for the same
// repository and is stored pinned (config_override), so workers cannot
// overwrite it.
type ReposConfig struct {
	// AllowWorkerAdvertised admits repositories absent from Repos with the
	// mapping a worker advertises.
	AllowWorkerAdvertised bool
	Repos                 []StaticRepo
}

// StaticRepo is one [[repos]] entry, normalized: ID is the canonical
// hub_repo_id and DoltPort is never zero.
type StaticRepo struct {
	ID            string `toml:"id"`
	RepoName      string `toml:"repo_name"`
	DoltHost      string `toml:"dolt_host"`
	DoltPort      int    `toml:"dolt_port"`
	DoltDatabase  string `toml:"dolt_database"`
	DoltPrefix    string `toml:"dolt_prefix"`
	GitRemoteURL  string `toml:"git_remote_url"`
	DefaultBranch string `toml:"default_branch"`
}

type reposConfigFile struct {
	AllowWorkerAdvertised *bool        `toml:"allow_worker_advertised"`
	Repos                 []StaticRepo `toml:"repos"`
}

// DefaultReposConfig admits every worker-advertised repository and pins none.
func DefaultReposConfig() ReposConfig { return ReposConfig{AllowWorkerAdvertised: true} }

// LoadReposConfig reads the --repos-config TOML file at path. An empty path
// returns DefaultReposConfig. Like --auth-config, the file may be a symlink
// (Kubernetes Secret and ConfigMap mounts are symlink trees).
func LoadReposConfig(path string) (ReposConfig, error) {
	if strings.TrimSpace(path) == "" {
		return DefaultReposConfig(), nil
	}
	f, err := os.Open(path) //nolint:gosec // operator-chosen --repos-config; symlinks are intended
	if err != nil {
		return ReposConfig{}, fmt.Errorf("repos config: %w", err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxReposConfigBytes+1))
	if err != nil {
		return ReposConfig{}, fmt.Errorf("repos config %s: %w", path, err)
	}
	if len(b) > maxReposConfigBytes {
		return ReposConfig{}, fmt.Errorf("repos config %s: larger than %d bytes", path, maxReposConfigBytes)
	}
	cfg, err := ParseReposConfig(string(b))
	if err != nil {
		return ReposConfig{}, fmt.Errorf("repos config %s: %w", path, err)
	}
	return cfg, nil
}

// ParseReposConfig parses and validates a --repos-config TOML document.
func ParseReposConfig(doc string) (ReposConfig, error) {
	var raw reposConfigFile
	md, err := toml.Decode(doc, &raw)
	if err != nil {
		return ReposConfig{}, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		return ReposConfig{}, fmt.Errorf("unknown key %s", un[0])
	}
	cfg := DefaultReposConfig()
	if raw.AllowWorkerAdvertised != nil {
		cfg.AllowWorkerAdvertised = *raw.AllowWorkerAdvertised
	}
	seen := map[string]bool{}
	for i, r := range raw.Repos {
		r.RepoName = NormalizeRepoName(r.RepoName)
		r.DoltHost = strings.TrimSpace(r.DoltHost)
		r.DoltDatabase = strings.TrimSpace(r.DoltDatabase)
		if r.DoltPort == 0 {
			r.DoltPort = defaultDoltPort
		}
		if r.DoltHost == "" || r.DoltDatabase == "" {
			return ReposConfig{}, fmt.Errorf("repos[%d]: dolt_host and dolt_database are required", i)
		}
		if r.DoltPort < 0 || r.DoltPort > 65535 {
			return ReposConfig{}, fmt.Errorf("repos[%d]: dolt_port %d is out of range", i, r.DoltPort)
		}
		if id := strings.ToLower(strings.TrimSpace(r.ID)); id != "" {
			r.ID = id
		} else {
			r.ID = CanonicalRepoID(r.RepoName, r.DoltHost, r.DoltPort, r.DoltDatabase)
		}
		if seen[r.ID] {
			return ReposConfig{}, fmt.Errorf("repos[%d]: duplicate id %q", i, r.ID)
		}
		seen[r.ID] = true
		cfg.Repos = append(cfg.Repos, r)
	}
	return cfg, nil
}

// NormalizeRepoName canonicalizes an "owner/repo" name: trimmed, lowercase,
// without a trailing ".git".
func NormalizeRepoName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	return strings.TrimSuffix(name, ".git")
}

// doltID is the canonical host:port/database form of a Dolt tracker; empty
// when host or database is missing.
func doltID(host string, port int, database string) string {
	host, database = strings.ToLower(strings.TrimSpace(host)), strings.TrimSpace(database)
	if host == "" || database == "" {
		return ""
	}
	if port == 0 {
		port = defaultDoltPort
	}
	return host + ":" + strconv.Itoa(port) + "/" + database
}

// CanonicalRepoID is the cross-host hub_repo_id of a repository: its
// normalized owner/repo name, or, when that is empty, its Dolt tracker as
// host:port/database (host lowercased, port 3306 when zero). Empty when
// neither is known.
func CanonicalRepoID(repoName, doltHost string, doltPort int, doltDatabase string) string {
	if name := NormalizeRepoName(repoName); name != "" {
		return name
	}
	return doltID(doltHost, doltPort, doltDatabase)
}

func (s StaticRepo) repo(now time.Time) hubstore.Repo {
	return hubstore.Repo{
		HubRepoID: s.ID, RepoName: s.RepoName, DoltHost: s.DoltHost, DoltPort: s.DoltPort,
		DoltDatabase: s.DoltDatabase, DoltPrefix: s.DoltPrefix, GitRemoteURL: s.GitRemoteURL,
		DefaultBranch: s.DefaultBranch, ConfigOverride: true, UpdatedAt: now,
	}
}

// static returns the static entry mapping the advertised repository: by
// owner/repo name (or an id equal to it) when the worker names one, else by
// its Dolt tracker.
func (c ReposConfig) static(name string, t *hubpb.RepoTrackerInfo) (StaticRepo, bool) {
	dolt := doltID(t.GetDoltHost(), int(t.GetDoltPort()), t.GetDoltDatabase())
	for _, s := range c.Repos {
		if name != "" {
			if s.RepoName == name || s.ID == name {
				return s, true
			}
			continue
		}
		if dolt != "" && doltID(s.DoltHost, s.DoltPort, s.DoltDatabase) == dolt {
			return s, true
		}
	}
	return StaticRepo{}, false
}

// syncStatic upserts every static repository, pinned.
func (d *Dispatcher) syncStatic(ctx context.Context) error {
	var errsOut []error
	for _, s := range d.repos.Repos {
		if err := d.store.UpsertRepo(ctx, s.repo(d.now())); err != nil {
			errsOut = append(errsOut, fmt.Errorf("repo %s: %w", s.ID, err))
		}
	}
	return errors.Join(errsOut...)
}

// SyncRepos stores every --repos-config entry as a pinned hub repository, so
// drains can be added for it before any worker registers. Run calls it
// once at start; it is idempotent.
func (d *Dispatcher) SyncRepos(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.syncStatic(ctx)
}

// ResolveRepo maps a worker's advertised repository (its owner/repo name and
// Dolt tracker) to the canonical hub_repo_id, storing the mapping. A static
// --repos-config entry wins and is stored pinned; otherwise, when
// worker-advertised repositories are allowed, the advertised tracker is
// stored unless a pinned row already holds that id. The caller has already
// checked the worker's repository RBAC against repoName.
func (d *Dispatcher) ResolveRepo(ctx context.Context, repoName string, t *hubpb.RepoTrackerInfo) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := NormalizeRepoName(repoName)
	now := d.now()
	if s, ok := d.repos.static(name, t); ok {
		if err := d.store.UpsertRepo(ctx, s.repo(now)); err != nil {
			return "", err
		}
		return s.ID, nil
	}
	if !d.repos.AllowWorkerAdvertised {
		return "", ErrRepoNotAllowed
	}
	if doltID(t.GetDoltHost(), int(t.GetDoltPort()), t.GetDoltDatabase()) == "" {
		return "", ErrNoTracker
	}
	port := int(t.GetDoltPort())
	if port == 0 {
		port = defaultDoltPort
	}
	id := CanonicalRepoID(name, t.GetDoltHost(), port, t.GetDoltDatabase())
	err := d.store.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID: id, RepoName: name, DoltHost: strings.TrimSpace(t.GetDoltHost()), DoltPort: port,
		DoltDatabase: strings.TrimSpace(t.GetDoltDatabase()), DoltPrefix: t.GetDoltPrefix(),
		GitRemoteURL: t.GetGitRemoteUrl(), DefaultBranch: t.GetDefaultBranch(), UpdatedAt: now,
	})
	if err != nil && !errors.Is(err, hubstore.ErrRepoPinned) {
		return "", err
	}
	return id, nil
}

// TrackerFunc opens the tracker client of a hub repository.
type TrackerFunc func(repo hubstore.Repo) (beads.Client, error)

// DoltTrackers returns a TrackerFunc over internal/doltbeads, sharing one
// connection pool per tracker. user, password and tlsMode apply to every
// repository (LOTAN_SERVER_DOLT_USER / LOTAN_SERVER_DOLT_PASSWORD in serve).
func DoltTrackers(user, password, tlsMode string) TrackerFunc {
	return func(repo hubstore.Repo) (beads.Client, error) {
		return doltbeads.Open(doltbeads.Config{
			Host: repo.DoltHost, Port: repo.DoltPort, Database: repo.DoltDatabase,
			User: user, Password: password, TLS: tlsMode,
		})
	}
}
