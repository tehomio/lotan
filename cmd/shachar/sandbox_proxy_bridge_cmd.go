// The hidden `_sandbox-proxy-bridge` helper: the in-sandbox half of network
// "proxy-only" on Linux.
//
// bwrap runs the agent inside a network namespace with no route out. The host
// relay listens on a Unix socket in a bind-mounted directory; this helper, run
// FIRST inside the sandbox as
//
//	shachar _sandbox-proxy-bridge --uds <socket> -- <agent argv...>
//
// binds 127.0.0.1:<ephemeral> on the namespace's loopback, forwards every
// connection to the socket, points the proxy variables at itself and runs the
// agent, whose exit status it propagates.
//
// It is dispatched from run() BEFORE the command registry and BEFORE telemetry
// is installed, so it never appears in usage(), never reaches the admission
// root usage, and exports nothing: it sits inside a sandbox that is denied the
// telemetry credentials anyway.
//
// The upstream userinfo (the one secret in play) arrives in
// sandbox.ProxyUserinfoEnv — never on argv, where ps would show it — and is
// folded into the rewritten proxy URLs and removed from the agent's
// environment.

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/sandbox"
)

// Exit statuses of the shell convention for a command that could not be run.
const (
	bridgeExitNotExecutable = 126
	bridgeExitNotFound      = 127
)

// bridgeSignals are the signals the bridge forwards to the agent rather than
// dying from, so the agent shuts down itself and its status is propagated.
var bridgeSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// runSandboxProxyBridgeSubcommand parses `--uds <path> -- <argv...>` and runs
// the bridge. It returns the process exit status: the agent's own, 128+signal
// when the agent died from a signal, 126/127 when it could not be started, and
// exitUsage/exitError for a bridge failure.
func runSandboxProxyBridgeSubcommand(argv []string, stdout, stderr io.Writer) int {
	var udsFlag string
	fs := newSubcommandFlags(sandbox.ProxyBridgeSubcommand)
	fs.SetInterspersed(false)
	fs.StringVar(&udsFlag, "uds", "", "the relay's Unix socket")
	if code, ok := parseSubcommand(fs, argv, sandboxProxyBridgeUsage, stdout, stderr); !ok {
		return code
	}
	agentArgv := fs.Args()
	if udsFlag == "" || len(agentArgv) == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: %s needs --uds <socket> and an agent command after --\n",
			config.Program, sandbox.ProxyBridgeSubcommand); err != nil {
			return exitUsage
		}
		sandboxProxyBridgeUsage(stderr)
		return exitUsage
	}

	user, err := bridgeUserinfo(os.Getenv(sandbox.ProxyUserinfoEnv))
	if err != nil {
		// The value is a credential: name the variable, never its content.
		if _, err := fmt.Fprintf(stderr, "%s: %s: %s is not valid userinfo\n",
			config.Program, sandbox.ProxyBridgeSubcommand, sandbox.ProxyUserinfoEnv); err != nil {
			return exitUsage
		}
		return exitError
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge, err := sandbox.RunTCPToUDSBridge(ctx, udsFlag)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %s: could not listen on the sandbox loopback: %v\n",
			config.Program, sandbox.ProxyBridgeSubcommand, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	defer func() { _ = bridge.Close() }()

	cmd := exec.Command(agentArgv[0], agentArgv[1:]...) //nolint:gosec // the agent argv is this helper's whole job
	cmd.Env = bridgeEnv(os.Environ(), bridge.Port(), user)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	// Register BEFORE starting the child so no signal falls in the gap.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, bridgeSignals...)
	defer signal.Stop(sigs)

	if err := cmd.Start(); err != nil {
		if _, werr := fmt.Fprintf(stderr, "%s: %s: %v\n", config.Program, sandbox.ProxyBridgeSubcommand, err); werr != nil {
			return exitUsage
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return bridgeExitNotFound
		}
		return bridgeExitNotExecutable
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigs:
				_ = cmd.Process.Signal(sig)
			case <-done:
				return
			}
		}
	}()
	waitErr := cmd.Wait()
	close(done)
	return bridgeExitStatus(cmd.ProcessState, waitErr)
}

// bridgeExitStatus is the agent's exit status: its own code, 128+signal when a
// signal killed it, and exitError when it could not be waited for.
func bridgeExitStatus(state *os.ProcessState, waitErr error) int {
	if state == nil {
		return exitError
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	if code := state.ExitCode(); code >= 0 {
		return code
	}
	if waitErr != nil {
		return exitError
	}
	return exitOK
}

// bridgeUserinfo parses the relay-upstream userinfo as url.Userinfo renders
// it (percent-encoded user[:password]); "" is no userinfo.
func bridgeUserinfo(raw string) (user *url.Userinfo, err error) {
	if raw == "" {
		return
	}
	u, perr := url.Parse("http://" + raw + "@relay")
	if perr != nil || u.User == nil {
		return nil, errors.New("invalid userinfo")
	}
	return u.User, nil
}

// bridgeEnv is env with the six proxy variables pointed at the bridge on
// 127.0.0.1:port, NO_PROXY/no_proxy removed so nothing bypasses it, and the
// userinfo variable consumed.
func bridgeEnv(env []string, port int, user *url.Userinfo) []string {
	overrides := sandbox.ProxyEnvOverrides(port, user)
	unset := sandbox.ProxyEnvUnset()
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, overridden := overrides[name]
		return overridden || name == sandbox.ProxyUserinfoEnv || slices.Contains(unset, name)
	})
	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		out = append(out, name+"="+overrides[name])
	}
	return out
}

// sandboxProxyBridgeUsage writes the helper's own usage to w. It is reachable
// only by running the hidden subcommand by hand.
func sandboxProxyBridgeUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s %s --uds SOCKET -- agent-argv\n\n"+
		"internal: bridge the sandbox loopback to the host proxy relay and run the agent.\n",
		config.Program, sandbox.ProxyBridgeSubcommand); err != nil {
		return
	}
}
