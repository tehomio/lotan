package supervisorflows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// CustomPluginFlowPrefix prefixes the registry name of a custom plugin's flow,
// so it never collides with a built-in flow.
const CustomPluginFlowPrefix = "plugins."

// CustomPluginWakeFailed is the wake kind of a custom plugin command that did
// not exit 0.
const CustomPluginWakeFailed = "plugin-command-failed"

const (
	// customPluginTimeout bounds one command run.
	customPluginTimeout = 30 * time.Second
	// customPluginOutputCap bounds the captured stdout and stderr together.
	customPluginOutputCap = 64 << 10
	// customPluginDefaultInterval is the cadence when interval_seconds is 0.
	customPluginDefaultInterval = 300 * time.Second
	// customPluginWaitDelay bounds how long Wait blocks on pipes held open by
	// grandchildren once the command is killed.
	customPluginWaitDelay = 3 * time.Second
	// customPluginMinSecretLen is the shortest env value redacted from output.
	customPluginMinSecretLen = 4
)

// CustomPluginFlow runs the deterministic hook of one custom plugin,
// [supervisor.plugins.<name>] command: argv executed directly, never through a
// shell, with a 30 second timeout, stdout and stderr capped together at 64 KiB
// and a child environment stripped of Vault and Hub credentials. Exit 0 is a
// quiet pass; anything else wakes the LLM with the scrubbed output. The
// command is read from the tick's config, so a reloaded config takes effect
// on the next run.
type CustomPluginFlow struct {
	// PluginName is the key under [supervisor.plugins].
	PluginName string
}

var _ Flow = (*CustomPluginFlow)(nil)

// Name implements Flow.
func (f *CustomPluginFlow) Name() string { return CustomPluginFlowPrefix + f.PluginName }

// Enabled implements Flow: the plugin is enabled and has a command.
func (f *CustomPluginFlow) Enabled(cfg config.Supervisor) bool {
	p, ok := cfg.Plugins[f.PluginName]
	return ok && p.Enabled && len(p.Command) > 0
}

// Interval implements Flow: interval_seconds, else five minutes.
func (f *CustomPluginFlow) Interval(cfg config.Supervisor) time.Duration {
	if s := cfg.Plugins[f.PluginName].IntervalSeconds; s > 0 {
		return time.Duration(s) * time.Second
	}
	return customPluginDefaultInterval
}

// Tick implements Flow.
func (f *CustomPluginFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	argv := []string(env.Config.Plugins[f.PluginName].Command)
	if len(argv) == 0 {
		return nil, nil
	}
	childEnv, secrets := customPluginEnv(os.Environ())
	runCtx, cancel := context.WithTimeout(ctx, customPluginTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Env = childEnv
	cmd.Dir = env.RepoRoot
	cmd.WaitDelay = customPluginWaitDelay
	out := &cappedBuffer{max: customPluginOutputCap}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	if err == nil {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	facts := map[string]any{
		"plugin":   f.PluginName,
		"command":  argv[0],
		"exit":     -1,
		"output":   redactOutput(out.String(), secrets),
		"timedOut": errors.Is(runCtx.Err(), context.DeadlineExceeded),
	}
	if out.wasTruncated() {
		facts["outputTruncated"] = true
	}
	var ee *exec.ExitError
	summary := fmt.Sprintf("Custom plugin %s: command %s failed", f.PluginName, argv[0])
	switch {
	case facts["timedOut"] == true:
		summary = fmt.Sprintf("Custom plugin %s: command %s timed out after %s", f.PluginName, argv[0], customPluginTimeout)
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		facts["exit"] = ee.ExitCode()
		summary = fmt.Sprintf("Custom plugin %s: command %s exited %d", f.PluginName, argv[0], ee.ExitCode())
	}
	return []WakeException{{
		Kind:     CustomPluginWakeFailed,
		Severity: WakeActionable,
		Repo:     env.RepoRoot,
		Target:   f.PluginName,
		Summary:  summary,
		Facts:    facts,
		DedupKey: strings.Join([]string{f.Name(), CustomPluginWakeFailed, fmt.Sprint(facts["exit"])}, "|"),
	}}, nil
}

// customPluginEnv returns environ without Vault and Hub credentials, and the
// stripped values so the command's output can be redacted of them. Every
// VAULT_* variable goes, as does every LOTAN_* variable naming a token,
// secret, password, key or credential (LOTAN_SERVER_TOKEN and its _FILE
// sibling, the Hub admin token file, ...). Model-provider and forge
// credentials stay: a hook may need them.
func customPluginEnv(environ []string) (kept, secrets []string) {
	// Never nil: a nil cmd.Env makes os/exec inherit os.Environ(), which
	// would re-leak the stripped credentials.
	kept = []string{}
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if isCustomPluginCredential(name) {
			if len(value) >= customPluginMinSecretLen {
				secrets = append(secrets, value)
			}
			continue
		}
		kept = append(kept, kv)
	}
	return kept, secrets
}

func isCustomPluginCredential(name string) bool {
	u := strings.ToUpper(name)
	if strings.HasPrefix(u, "VAULT_") {
		return true
	}
	if !strings.HasPrefix(u, "LOTAN_") {
		return false
	}
	for _, w := range []string{"TOKEN", "SECRET", "PASSWORD", "KEY", "CREDENTIAL"} {
		if strings.Contains(u, w) {
			return true
		}
	}
	return false
}

// redactOutput control-scrubs the command output, blanks any stripped
// credential value it echoes, and keeps the tail, where a failure is
// reported, within a wake field.
func redactOutput(s string, secrets []string) string {
	for _, v := range secrets {
		s = strings.ReplaceAll(s, v, "[REDACTED]")
	}
	s = Scrub(strings.ToValidUTF8(s, ""), customPluginOutputCap)
	s = strings.TrimSpace(s)
	if len(s) > maxWakeFieldBytes {
		s = "…" + strings.ToValidUTF8(s[len(s)-maxWakeFieldBytes+len("…"):], "")
	}
	return s
}

// cappedBuffer keeps the first max bytes written and discards the rest while
// still accepting every write, so a flooding child never blocks on a full
// pipe. It is safe for the two concurrent writers exec starts for a shared
// Stdout and Stderr.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if room := c.max - c.buf.Len(); room < n {
		c.truncated = true
		p = p[:max(room, 0)]
	}
	c.buf.Write(p)
	return n, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *cappedBuffer) wasTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}
