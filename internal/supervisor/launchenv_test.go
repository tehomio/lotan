package supervisor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/worker"
)

func TestForwardableEnvDropsDeniedAndMalformedEntries(t *testing.T) {
	got := ForwardableEnv([]string{
		"BWS_ACCESS_TOKEN=b", "VAULT_ADDR=v", "LOTAN_HUB=h", "LOTAN_CONFIG=c", "LOTAN_CA_BUNDLE=ca",
		"TMUX=x", "TMUX_PANE=%1", "ZELLIJ=0", "ZELLIJ_SESSION_NAME=s", "HERDR_ENV=1", "HC_SCOPE=s",
		"TERM_PROGRAM=iTerm", "TERM=xterm", "COLUMNS=80", "PWD=/x", "SHLVL=2", "_=/bin/env",
		"TRACEPARENT=00-x", "LOTAN_SUPERVISOR_MANAGED=1", "LOTAN_GIT_SIGNOFF=1", "LOTAN_SPAWN=s",
		"noequals", "=empty", "NUL=a\x00b",
	})
	for _, keep := range []string{"BWS_ACCESS_TOKEN", "VAULT_ADDR", "LOTAN_HUB", "LOTAN_CONFIG", "LOTAN_CA_BUNDLE"} {
		if _, ok := got[keep]; !ok {
			t.Errorf("%s was not forwarded", keep)
		}
	}
	if len(got) != 5 {
		t.Errorf("forwarded %d variables, want only the 5 operator ones", len(got))
	}
}

// Every pane marker and worker-pane wire variable, named by its source
// constant, stays out of the supervisor pane: a new one added at the source
// without a matching denylist entry fails here.
func TestForwardableDeniesEveryPaneAndWorkerMarker(t *testing.T) {
	names := append(multiplexer.TieEnvKeys(),
		multiplexer.EnvTmuxInside, multiplexer.EnvZellijInside, multiplexer.EnvHerdrInside,
		multiplexer.EnvHerdrCoreInside, multiplexer.EnvHerdrCoreSocket, multiplexer.EnvHerdrCoreScope,
		worker.EnvRun, worker.EnvJournal, worker.EnvSpawn, worker.EnvUsageFile, worker.EnvSpawnBudget,
		worker.EnvPRBaseBranch, worker.EnvExternalRef,
		worker.EnvGitMergeStrategy, worker.EnvGitCommitSigning, worker.EnvGitSignoff, worker.EnvGitCoAuthoredBy,
		sandbox.ProxyUserinfoEnv, config.EnvTrackerIdentity, EnvSupervisorID, EnvSupervisorManaged, EnvSupervisorEnvFile,
	)
	for _, name := range names {
		if Forwardable(name) {
			t.Errorf("%s is forwardable", name)
		}
	}
}

// The file is 0600 even under a umask that would strip the owner's bits.
func TestWriteLaunchEnvIsPrivateWhateverTheUmask(t *testing.T) {
	home := testHome(t)
	dir, err := LaunchEnvDir()
	if err != nil || dir != filepath.Join(home, ".lotan", "supervisor") {
		t.Fatalf("LaunchEnvDir = %s, %v", dir, err)
	}
	// The directory exists first: the umask under test is for the file.
	if err := fspath.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o277)
	t.Cleanup(func() { syscall.Umask(old) })
	path, err := WriteLaunchEnv("box", map[string]string{"K": "v"})
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if got := mode(t, path); got != 0o600 {
		t.Fatalf("mode %04o, want 0600", got)
	}
	if err := RemoveLaunchEnv(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("RemoveLaunchEnv left %s (%v)", path, err)
	}
}
