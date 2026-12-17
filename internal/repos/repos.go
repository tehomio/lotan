// Package repos is the user-wide repository registry, ~/.lotan/repos.json, and the resolver that
// turns a --repo style target (path, repo key, alias, owner/repo or basename) into one registered
// repository.
//
// # Storage
//
// The index is one 0600 JSON file under the private home subtree, replaced atomically (temp file
// and rename) by writers that hold an exclusive flock on repos.lock next to it, so concurrent
// Touch/SetAlias calls never lose each other's update and a reader never sees a partial file.
// Readers take no lock. Every path goes through the fspath private helpers: a symlinked,
// foreign-owned or over-permissive component fails closed and nothing is modified. A file that
// fails to parse is an error for List and Resolve and is treated as empty (and rewritten) by the
// next write.
//
// # Imports
//
// The package imports internal/config (layout, path helper, git runner), internal/fspath and
// x/sys/unix; nothing under internal/cli is reachable from here.
package repos

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

const (
	// SchemaVersion is the repos.json schema this package reads and writes.
	SchemaVersion = 1

	lockName     = "repos.lock"
	lockTimeout  = 10 * time.Second
	maxIndexSize = 4 << 20
	gitTimeout   = 5 * time.Second
)

// aliasPattern is the shape of an alias. A 64-hex alias is also refused (see validateAlias): it
// would be shadowed by the exact-key step of Resolve.
var aliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

var keyPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ErrNotRegistered reports a repository key that is not in the index.
var ErrNotRegistered = errors.New("repos: repository is not registered")

// Entry is one registered repository.
type Entry struct {
	// Key is the config.Layout.RepoKey: the lowercase hex SHA-256 of the Git common directory.
	Key string `json:"key"`
	// Root is the canonical checkout path seen on the last Touch.
	Root string `json:"root"`
	// GitCommonDir is the canonical Git common directory.
	GitCommonDir string `json:"git_common_dir"`
	// OwnerRepo is the lowercase owner/repo parsed from the origin remote, "" when unknown.
	OwnerRepo string `json:"owner_repo"`
	// Basename is the last element of Root.
	Basename string `json:"basename"`
	// Aliases is the sorted, globally unique alias list.
	Aliases []string `json:"aliases"`
	// Autostart opts the repository into --all / boot startup without an active drain.
	Autostart bool `json:"autostart"`
	// LastSeen is when the repository was last touched.
	LastSeen time.Time `json:"last_seen"`
}

type index struct {
	SchemaVersion int              `json:"schema_version"`
	Repos         map[string]Entry `json:"repos"`
}

func newIndex() index {
	return index{SchemaVersion: SchemaVersion, Repos: map[string]Entry{}}
}

// Touch upserts the repository layout names (key, root, Git common directory, owner/repo,
// basename, last seen) and returns the stored entry. Existing aliases and autostart are kept.
// The owner/repo is read best-effort from the origin remote: no remote, or one that names no
// owner/repo, leaves it empty.
func Touch(layout config.Layout, now time.Time) (Entry, error) {
	if layout.HomeDir == "" || layout.RepoKey == "" || layout.RepoRoot == "" {
		return Entry{}, errors.New("repos: touch needs a resolved layout (home, repository key and root)")
	}
	ownerRepo := originOwnerRepo(layout.RepoRoot)
	var out Entry
	err := mutate(layout.HomeDir, func(idx *index) error {
		e := idx.Repos[layout.RepoKey]
		e.Key = layout.RepoKey
		e.Root = layout.RepoRoot
		e.GitCommonDir = layout.GitCommonDir
		e.OwnerRepo = ownerRepo
		e.Basename = filepath.Base(layout.RepoRoot)
		e.LastSeen = now.UTC()
		idx.Repos[layout.RepoKey] = normalize(e)
		out = idx.Repos[layout.RepoKey]
		return nil
	})
	return out, err
}

// Remove drops the repository key from the index; a key that is not registered is not an error.
func Remove(home, key string) error {
	return mutate(home, func(idx *index) error {
		delete(idx.Repos, key)
		return nil
	})
}

// SetAlias adds alias to the repository key. Aliases are globally unique: one already held by a
// different repository is refused naming that repository's root. Adding an alias the repository
// already has is a no-op.
func SetAlias(home, key, alias string) (Entry, error) {
	if err := validateAlias(alias); err != nil {
		return Entry{}, err
	}
	var out Entry
	err := mutate(home, func(idx *index) error {
		e, ok := idx.Repos[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrNotRegistered, key)
		}
		for k, other := range idx.Repos {
			if k == key {
				continue
			}
			for _, a := range other.Aliases {
				if a == alias {
					return fmt.Errorf("repos: alias %q is already used by %s", alias, other.Root)
				}
			}
		}
		e.Aliases = append(e.Aliases, alias)
		idx.Repos[key] = normalize(e)
		out = idx.Repos[key]
		return nil
	})
	return out, err
}

// RemoveAlias drops alias from the repository key. An alias it does not hold is not an error.
func RemoveAlias(home, key, alias string) (Entry, error) {
	var out Entry
	err := mutate(home, func(idx *index) error {
		e, ok := idx.Repos[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrNotRegistered, key)
		}
		kept := e.Aliases[:0:0]
		for _, a := range e.Aliases {
			if a != alias {
				kept = append(kept, a)
			}
		}
		e.Aliases = kept
		idx.Repos[key] = normalize(e)
		out = idx.Repos[key]
		return nil
	})
	return out, err
}

// SetAutostart sets the repository key's autostart flag.
func SetAutostart(home, key string, on bool) (Entry, error) {
	var out Entry
	err := mutate(home, func(idx *index) error {
		e, ok := idx.Repos[key]
		if !ok {
			return fmt.Errorf("%w: %s", ErrNotRegistered, key)
		}
		e.Autostart = on
		idx.Repos[key] = normalize(e)
		out = idx.Repos[key]
		return nil
	})
	return out, err
}

// List returns every registered repository sorted by root (then key). A missing index is empty; a
// corrupt one is an error. It never writes.
func List(home string) ([]Entry, error) {
	idx, err := load(home)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(idx.Repos))
	for _, e := range idx.Repos {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Root != out[j].Root {
			return out[i].Root < out[j].Root
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// ParseOriginOwnerRepo normalizes a remote URL to lowercase "owner/repo". It understands
// git@host:owner/repo(.git), ssh://git@host[:port]/owner/repo(.git) and https://host/owner/repo(.git)
// (and http/git schemes). It returns "" for local paths and for a URL whose path is not exactly two
// segments.
func ParseOriginOwnerRepo(remote string) string {
	remote = strings.TrimSpace(remote)
	var path string
	if i := strings.Index(remote, "://"); i >= 0 {
		switch strings.ToLower(remote[:i]) {
		case "ssh", "git", "git+ssh", "ssh+git", "http", "https":
		default:
			return ""
		}
		rest := remote[i+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return ""
		}
		path = rest[slash+1:]
	} else {
		// scp-like: [user@]host:path. A path-looking value is a local remote.
		if strings.HasPrefix(remote, "/") || strings.HasPrefix(remote, ".") || strings.HasPrefix(remote, "~") {
			return ""
		}
		colon := strings.IndexByte(remote, ':')
		if colon <= 0 || strings.ContainsRune(remote[:colon], '/') {
			return ""
		}
		path = remote[colon+1:]
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	segs := strings.Split(path, "/")
	if len(segs) != 2 || segs[0] == "" || segs[1] == "" {
		return ""
	}
	return strings.ToLower(segs[0] + "/" + segs[1])
}

func originOwnerRepo(root string) string {
	out, _, exit, err := config.RunGit(gitTimeout, root, "remote", "get-url", "origin")
	if err != nil || exit != 0 {
		return ""
	}
	return ParseOriginOwnerRepo(strings.TrimSuffix(out, "\n"))
}

func validateAlias(alias string) error {
	if !aliasPattern.MatchString(alias) {
		return fmt.Errorf("repos: invalid alias %q: it must match %s", alias, aliasPattern)
	}
	if keyPattern.MatchString(alias) {
		return fmt.Errorf("repos: invalid alias %q: it looks like a repository key", alias)
	}
	return nil
}

// normalize keeps aliases sorted, unique and non-nil so the file shape is stable.
func normalize(e Entry) Entry {
	seen := make(map[string]bool, len(e.Aliases))
	aliases := make([]string, 0, len(e.Aliases))
	for _, a := range e.Aliases {
		if !seen[a] {
			seen[a] = true
			aliases = append(aliases, a)
		}
	}
	sort.Strings(aliases)
	e.Aliases = aliases
	return e
}

// load reads the index without locking. A missing file (or private directory) is an empty index.
func load(home string) (index, error) {
	raw, err := readIndex(config.ReposIndexPath(home))
	if errors.Is(err, fs.ErrNotExist) {
		return newIndex(), nil
	}
	if err != nil {
		return index{}, err
	}
	idx, err := decode(raw)
	if err != nil {
		return index{}, fmt.Errorf("repos: %s is corrupt: %w", config.ReposIndexPath(home), err)
	}
	return idx, nil
}

func decode(raw []byte) (index, error) {
	var idx index
	if err := json.Unmarshal(raw, &idx); err != nil {
		return index{}, err
	}
	if idx.Repos == nil {
		idx.Repos = map[string]Entry{}
	}
	idx.SchemaVersion = SchemaVersion
	for k, e := range idx.Repos {
		if e.Key == "" {
			e.Key = k
		}
		idx.Repos[k] = normalize(e)
	}
	return idx, nil
}

func readIndex(path string) ([]byte, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxIndexSize))
	if err != nil {
		return nil, fmt.Errorf("repos: read %s: %w", path, err)
	}
	return raw, nil
}

// mutate runs fn on the index under the exclusive repos.lock and atomically writes the result back.
// An unparseable index is replaced by an empty one first.
func mutate(home string, fn func(*index) error) error {
	path := config.ReposIndexPath(home)
	dirPath := filepath.Dir(path)
	dir, err := fspath.OpenPrivateDir(dirPath, true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	lock, err := fspath.CreatePrivateRegular(filepath.Join(dirPath, lockName))
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := flock(lock); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()

	idx := newIndex()
	raw, err := readIndex(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if parsed, derr := decode(raw); derr == nil {
			idx = parsed
		}
	}
	if err := fn(&idx); err != nil {
		return err
	}
	idx.SchemaVersion = SchemaVersion
	out, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("repos: encode index: %w", err)
	}
	out = append(out, '\n')
	opts := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), filepath.Base(path), out, opts); err != nil {
		return fmt.Errorf("repos: write %s: %w", path, err)
	}
	return nil
}

func flock(lock *os.File) error {
	deadline := time.Now().Add(lockTimeout)
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("repos: lock %s: %w", lockName, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("repos: lock %s: timed out after %s", lockName, lockTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
