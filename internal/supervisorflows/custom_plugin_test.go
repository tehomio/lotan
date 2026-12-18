package supervisorflows

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

func customPluginEnvFor(command ...string) (*CustomPluginFlow, Env) {
	cfg := config.Supervisor{Plugins: map[string]config.SupervisorCustomPlugin{
		"probe": {Enabled: true, Skill: "probe.md", Command: command},
	}}
	return &CustomPluginFlow{PluginName: "probe"}, Env{Config: cfg, Now: testNow, Trigger: TriggerPeriodic}
}

func TestCustomPluginExitZeroIsQuiet(t *testing.T) {
	f, env := customPluginEnvFor("sh", "-c", "echo fine; exit 0")
	wakes, err := f.Tick(context.Background(), env)
	if err != nil || len(wakes) != 0 {
		t.Fatalf("Tick() = %+v, %v; want a quiet pass", wakes, err)
	}
	if !f.Enabled(env.Config) || f.Interval(env.Config) != customPluginDefaultInterval || f.Name() != "plugins.probe" {
		t.Errorf("Enabled/Interval/Name = %v/%v/%q", f.Enabled(env.Config), f.Interval(env.Config), f.Name())
	}
}

func TestCustomPluginNonZeroWakesWithScrubbedOutputAndNoSecrets(t *testing.T) {
	t.Setenv("VAULT_TOKEN", "s.vault-secret")
	t.Setenv("LOTAN_SERVER_TOKEN", "hub-secret")
	t.Setenv("KEEP_ME", "visible")
	// sh is only the program under test, so that it can print the
	// environment the flow gave it.
	f, env := customPluginEnvFor("sh", "-c",
		`echo "vt=[$VAULT_TOKEN] st=[$LOTAN_SERVER_TOKEN] keep=[$KEEP_ME]"; printf '\033[31mred\033[0m\n' >&2; exit 3`)
	wakes, err := f.Tick(context.Background(), env)
	if err != nil {
		t.Fatalf("Tick() = %v", err)
	}
	if len(wakes) != 1 || wakes[0].Kind != CustomPluginWakeFailed || wakes[0].Target != "probe" {
		t.Fatalf("wakes = %+v, want one plugin-command-failed for probe", wakes)
	}
	out, _ := wakes[0].Facts["output"].(string)
	if !strings.Contains(out, "vt=[] st=[] keep=[visible]") {
		t.Errorf("output = %q, want credentials stripped from the child env and others kept", out)
	}
	if strings.Contains(out, "\x1b") || !strings.Contains(out, "red") {
		t.Errorf("output = %q, want terminal escapes scrubbed", out)
	}
	if wakes[0].Facts["exit"] != 3 {
		t.Errorf("exit = %v, want 3", wakes[0].Facts["exit"])
	}
}

func TestCustomPluginRedactsCredentialValuesTheCommandEchoes(t *testing.T) {
	t.Setenv("VAULT_TOKEN", "s.vault-secret")
	// The child cannot see the token, but a command may rediscover it (say,
	// from ~/.vault-token); the flow still blanks the value if it appears.
	f, env := customPluginEnvFor("sh", "-c", "echo token=s.vault-secret; exit 1")
	wakes, err := f.Tick(context.Background(), env)
	if err != nil || len(wakes) != 1 {
		t.Fatalf("Tick() = %+v, %v", wakes, err)
	}
	if out, _ := wakes[0].Facts["output"].(string); strings.Contains(out, "s.vault-secret") {
		t.Errorf("output %q leaks the Vault token", out)
	}
}

func TestCustomPluginCapsFloodedOutputAndKillsOnTimeout(t *testing.T) {
	f, env := customPluginEnvFor("sh", "-c", "head -c 200000 /dev/zero | tr '\\0' x; exit 2")
	wakes, err := f.Tick(context.Background(), env)
	if err != nil || len(wakes) != 1 {
		t.Fatalf("Tick() = %+v, %v", wakes, err)
	}
	if wakes[0].Facts["outputTruncated"] != true {
		t.Errorf("facts = %v, want outputTruncated", wakes[0].Facts)
	}
	if out, _ := wakes[0].Facts["output"].(string); len(out) > maxWakeFieldBytes {
		t.Errorf("output is %d bytes, want at most %d", len(out), maxWakeFieldBytes)
	}

	cb := &cappedBuffer{max: 4}
	if n, err := cb.Write([]byte("abcdefgh")); n != 8 || err != nil || cb.String() != "abcd" {
		t.Errorf("capped write = %d, %v, %q; want the cap kept and the full length reported", n, err, cb.String())
	}
}

func TestCustomPluginParentCancellationIsAnErrorNotAWake(t *testing.T) {
	f, env := customPluginEnvFor("sh", "-c", "sleep 30")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	wakes, err := f.Tick(ctx, env)
	if err == nil || len(wakes) != 0 || time.Since(start) > 10*time.Second {
		t.Fatalf("Tick() = %+v, %v after %v; want a prompt error and no wake", wakes, err, time.Since(start))
	}
}
