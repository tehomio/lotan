// The hidden `_supervisor-exec` wrapper: the first process of a managed
// supervisor pane.
//
// `lotan supervisor start` runs the pane as
//
//	env LOTAN_SUPERVISOR_ID=<id> LOTAN_SUPERVISOR_MANAGED=1 \
//	    LOTAN_SUPERVISOR_ENV_FILE=<path> lotan _supervisor-exec -- <command...>
//
// The wrapper reads the caller's environment from the private launch-env file
// at <path>, unlinks it, and execs <command> with that environment merged over
// its own, keeping its PID so the multiplexer's liveness probe still sees the
// supervisor. Only the path is ever on argv; no value is printed.
//
// Like the sandbox proxy bridge it is dispatched from run() before the command
// registry (no usage lists it) and before telemetry, config load or logging.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/supervisor"
)

// supervisorExec replaces this process with the supervisor command; a test
// stands in a recorder.
var supervisorExec = syscall.Exec

// errLaunchEnvMissing is a launch-env file already consumed or never written
// (a multiplexer respawning the pane re-runs its argv).
var errLaunchEnvMissing = errors.New("launch-env file is missing")

// runSupervisorExecSubcommand runs `-- <command...>`. It returns only when the
// command could not be exec'd: 2 for a usage or launch-env failure, 127 when
// the command is not found, 126 when it cannot be executed.
func runSupervisorExecSubcommand(argv []string, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		_, _ = fmt.Fprintf(stderr, "%s: %s: %s\n", config.Program, supervisor.LaunchExecSubcommand, fmt.Sprintf(format, a...))
		return code
	}
	if len(argv) < 2 || argv[0] != "--" || argv[1] == "" {
		return fail(exitUsage, "usage: %s %s -- command [args...]", config.Program, supervisor.LaunchExecSubcommand)
	}
	command := argv[1:]

	env := withoutEnv(os.Environ(), supervisor.EnvSupervisorEnvFile)
	if path := os.Getenv(supervisor.EnvSupervisorEnvFile); path != "" {
		loaded, err := consumeLaunchEnv(path, os.Getenv(supervisor.EnvSupervisorID))
		switch {
		case errors.Is(err, errLaunchEnvMissing):
			_, _ = fmt.Fprintf(stderr, "%s: %s: warning: %s: %v; starting without the caller's environment\n",
				config.Program, supervisor.LaunchExecSubcommand, path, err)
		case err != nil:
			return fail(exitUsage, "%v", err)
		default:
			env = overlayEnv(env, loaded)
		}
	}

	bin, err := lookPathIn(command[0], envValue(env, "PATH"))
	if err != nil {
		return fail(bridgeExitNotFound, "%s: command not found", command[0])
	}
	if err := supervisorExec(bin, command, env); err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return fail(bridgeExitNotFound, "%s: %v", bin, err)
		}
		return fail(bridgeExitNotExecutable, "%s: %v", bin, err)
	}
	return exitOK
}

// consumeLaunchEnv loads the launch-env file at path for supervisor id. The
// path must name a launch-env file directly in supervisor.LaunchEnvDir. An
// object that fails the private-file checks is refused and left in place; a
// verified one is unlinked right after it is read, before its content is
// validated, so no secret outlives the call. Errors name the path and the
// failure class only, never content.
func consumeLaunchEnv(path, id string) (map[string]string, error) {
	want, err := supervisor.LaunchEnvDir()
	if err != nil {
		return nil, fmt.Errorf("%s: cannot resolve the launch-env directory: %v", path, err)
	}
	name := filepath.Base(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != want || !supervisor.IsLaunchEnvName(name) {
		return nil, fmt.Errorf("%s is not a launch-env file in %s", path, want)
	}
	dir, err := fspath.OpenPrivateDir(want, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errLaunchEnvMissing
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	f, err := fspath.OpenPrivateRegularAt(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errLaunchEnvMissing
	}
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(f, supervisor.MaxLaunchEnvBytes+1))
	_ = f.Close()
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, fmt.Errorf("%s: could not remove the launch-env file: %v", path, err)
	}
	if readErr != nil {
		return nil, fmt.Errorf("%s: could not read the launch-env file", path)
	}
	if len(body) > supervisor.MaxLaunchEnvBytes {
		return nil, fmt.Errorf("%s: the launch-env file is over %d bytes", path, supervisor.MaxLaunchEnvBytes)
	}
	var le supervisor.LaunchEnv
	if err := json.Unmarshal(body, &le); err != nil {
		return nil, fmt.Errorf("%s: the launch-env file is not valid JSON", path)
	}
	if le.Version != supervisor.LaunchEnvVersion {
		return nil, fmt.Errorf("%s: unsupported launch-env version %d", path, le.Version)
	}
	if le.SupervisorID != id {
		return nil, fmt.Errorf("%s: the launch-env file belongs to another supervisor than $%s", path, supervisor.EnvSupervisorID)
	}
	for k, v := range le.Env {
		if !supervisor.Forwardable(k) || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("%s: the launch-env file holds a malformed or denied variable", path)
		}
	}
	return le.Env, nil
}

// withoutEnv is env (KEY=VALUE entries) without name.
func withoutEnv(env []string, name string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != name {
			out = append(out, kv)
		}
	}
	return out
}

// overlayEnv is env with every variable in over set to over's value.
func overlayEnv(env []string, over map[string]string) []string {
	out := make([]string, 0, len(env)+len(over))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, set := over[k]; !set {
			out = append(out, kv)
		}
	}
	for k, v := range over {
		out = append(out, k+"="+v)
	}
	return out
}

// envValue is the last value of name in env.
func envValue(env []string, name string) string {
	var v string
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == name {
			v = val
		}
	}
	return v
}

// lookPathIn resolves file as a shell would over path: a name with a slash is
// used as is; otherwise the first executable regular file in an absolute
// directory of path. Relative and empty entries are skipped, as exec.LookPath
// refuses a result found through them.
func lookPathIn(file, path string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, file)
		if info, err := os.Stat(cand); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fs.ErrNotExist
}
