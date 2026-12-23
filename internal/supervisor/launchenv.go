package supervisor

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// The caller-environment handoff. A multiplexer daemon (herdr-core above all)
// does not run a new pane with the environment of the shell that asked for it,
// so `lotan supervisor start` writes the caller's forwardable environment to a
// private launch-env file and launches the pane through the hidden
// `_supervisor-exec` wrapper, naming only the file's path on argv. The wrapper
// loads the file, unlinks it, and execs the configured command with the
// environment merged in. No value ever reaches argv, logs or runtime state.

const (
	// EnvSupervisorEnvFile carries the launch-env file's path (never its
	// contents) into the supervisor pane.
	EnvSupervisorEnvFile = "LOTAN_SUPERVISOR_ENV_FILE"
	// LaunchExecSubcommand is the hidden lotan subcommand the pane runs first.
	LaunchExecSubcommand = "_supervisor-exec"
	// MaxLaunchEnvBytes caps the launch-env file; the writer refuses to exceed it.
	MaxLaunchEnvBytes = 1 << 20
	// LaunchEnvVersion is the launch-env file's format version.
	LaunchEnvVersion = 1
	// launchEnvStaleAfter is the age past which Start's sweep removes a launch-env
	// file nobody consumed.
	launchEnvStaleAfter = 15 * time.Minute
)

// launchEnvName matches the only names a launch-env file may have.
var launchEnvName = regexp.MustCompile(`^launch-env-[0-9a-f]{32}\.json$`)

// IsLaunchEnvName reports whether name is a valid launch-env file name.
func IsLaunchEnvName(name string) bool { return launchEnvName.MatchString(name) }

// LaunchEnv is the launch-env file's content.
type LaunchEnv struct {
	Version      int               `json:"version"`
	SupervisorID string            `json:"supervisor_id"`
	CreatedAt    string            `json:"created_at"`
	Env          map[string]string `json:"env"`
}

// Names never forwarded into the supervisor pane: multiplexer pane markers
// (forwarding them would make the supervisor adopt the caller's pane), terminal
// geometry and shell bookkeeping, trace context, the supervisor's own launch
// variables, and the worker-pane wire contract (worker.Env*, the sandbox proxy
// credential). Literals, so this package depends on neither worker nor sandbox;
// a drift test pins them to their source constants.
var (
	deniedEnvPrefixes = []string{"TMUX", "ZELLIJ", "HERDR_", "HC_", "TERM_PROGRAM", "LOTAN_SUPERVISOR_", "LOTAN_GIT_"}
	deniedEnvNames    = map[string]bool{
		"TERM": true, "TERM_SESSION_ID": true, "COLUMNS": true, "LINES": true,
		"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true,
		"TRACEPARENT": true, "TRACESTATE": true,
		"LOTAN_RUN": true, "LOTAN_SPAWN": true, "LOTAN_JOURNAL": true, "LOTAN_USAGE_FILE": true,
		"LOTAN_SPAWN_BUDGET_SECONDS": true, "LOTAN_PR_BASE_BRANCH": true, "LOTAN_EXTERNAL_REF": true,
		"LOTAN_SANDBOX_PROXY_USERINFO": true, "LOTAN_TRACKER_IDENTITY": true,
	}
)

// Forwardable reports whether the caller's variable name may be handed to the
// supervisor pane: a well-formed name that is not denylisted.
func Forwardable(name string) bool {
	if name == "" || strings.ContainsAny(name, "=\x00") || deniedEnvNames[name] {
		return false
	}
	for _, p := range deniedEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// ForwardableEnv is environ (os.Environ's KEY=VALUE form) without the denied
// and malformed entries. A later duplicate wins.
func ForwardableEnv(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !Forwardable(name) || strings.ContainsRune(value, 0) {
			continue
		}
		out[name] = value
	}
	return out
}

// LaunchEnvDir is the one directory launch-env files live in: the canonical
// <home>/.lotan/supervisor. Writer and wrapper both use it, whatever the
// caller's Options.Home.
func LaunchEnvDir() (string, error) {
	root, err := fspath.ActivePrivateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "supervisor"), nil
}

// WriteLaunchEnv writes env for supervisor id to a fresh 0600 launch-env file
// in LaunchEnvDir and returns its canonical absolute path. A partial file is
// removed on error. Errors never quote env values.
func WriteLaunchEnv(id string, env map[string]string) (string, error) {
	body, err := json.Marshal(LaunchEnv{
		Version: LaunchEnvVersion, SupervisorID: id, CreatedAt: time.Now().UTC().Format(time.RFC3339), Env: env,
	})
	if err != nil {
		return "", errors.New("supervisor: encode the launch environment")
	}
	if len(body) > MaxLaunchEnvBytes {
		return "", fmt.Errorf("supervisor: the launch environment is %d bytes, over the %d-byte limit", len(body), MaxLaunchEnvBytes)
	}
	dirPath, err := LaunchEnvDir()
	if err != nil {
		return "", err
	}
	dir, err := fspath.OpenPrivateDir(dirPath, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("supervisor: launch-env name: %w", err)
	}
	name := "launch-env-" + hex.EncodeToString(nonce[:]) + ".json"
	path := filepath.Join(dirPath, name)
	if err := createExclusive(int(dir.Fd()), name, path, body); err != nil {
		return "", err
	}
	return path, nil
}

// createExclusive creates name in dirFd 0600 (whatever the umask), writes body
// and syncs it, unlinking the file on any failure after the create.
func createExclusive(dirFd int, name, path string, body []byte) (err error) {
	fd, err := unix.Openat(dirFd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("supervisor: create %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("supervisor: close %s: %w", path, cerr)
		}
		if err != nil {
			_ = unix.Unlinkat(dirFd, name, 0)
		}
	}()
	if err := unix.Fchmod(fd, 0o600); err != nil {
		return fmt.Errorf("supervisor: chmod %s: %w", path, err)
	}
	if _, err := f.Write(body); err != nil {
		return fmt.Errorf("supervisor: write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("supervisor: sync %s: %w", path, err)
	}
	return nil
}

// RemoveLaunchEnv unlinks the launch-env file at path, which WriteLaunchEnv
// returned, through a re-verified LaunchEnvDir. A missing file is success.
func RemoveLaunchEnv(path string) error {
	name := filepath.Base(path)
	if !IsLaunchEnvName(name) {
		return fmt.Errorf("supervisor: %s is not a launch-env file", path)
	}
	dir, err := fspath.OpenPrivateDir(filepath.Dir(path), false)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("supervisor: remove %s: %w", path, err)
	}
	return nil
}

// SweepStaleLaunchEnv removes launch-env files in LaunchEnvDir older than 15
// minutes: regular files owned by this user only, never following a link. It
// returns one warning per entry it could not inspect, refused or failed to
// remove, naming the entry only. A missing directory is nothing to sweep.
func SweepStaleLaunchEnv(now time.Time) []string {
	dirPath, err := LaunchEnvDir()
	if err != nil {
		return []string{fmt.Sprintf("launch-env sweep skipped: %v", err)}
	}
	dir, err := fspath.OpenPrivateDir(dirPath, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []string{fmt.Sprintf("launch-env sweep skipped: %v", err)}
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return []string{fmt.Sprintf("launch-env sweep skipped: list %s: %v", dirPath, err)}
	}
	var warns []string
	dirFd := int(dir.Fd())
	for _, name := range names {
		if !IsLaunchEnvName(name) {
			continue
		}
		path := filepath.Join(dirPath, name)
		var st unix.Stat_t
		if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				warns = append(warns, fmt.Sprintf("launch-env sweep: stat %s: %v", path, err))
			}
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() {
			warns = append(warns, fmt.Sprintf("launch-env sweep: %s is not a regular file of this user; left in place", path))
			continue
		}
		if now.Sub(time.Unix(st.Mtim.Unix())) <= launchEnvStaleAfter {
			continue
		}
		if err := unix.Unlinkat(dirFd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			warns = append(warns, fmt.Sprintf("launch-env sweep: remove %s: %v", path, err))
		}
	}
	return warns
}
