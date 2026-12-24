//go:build integration

package itest_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/itest"
)

// Environment variables the suite reads.
const (
	// envLotanBin and envServerBin, when both set, name prebuilt lotan and
	// lotan-server binaries TestMain reuses instead of building.
	envLotanBin  = "LOTAN_ITEST_BIN"
	envServerBin = "LOTAN_SERVER_ITEST_BIN"
	// envShimClientBin optionally names a prebuilt non-race shimclient binary.
	envShimClientBin = "LOTAN_ITEST_SHIM_BIN"
	// envSeamServerBin optionally names a prebuilt internal/itest/seamserver
	// (lotan-server with hubcmd's test seams), built like envServerBin.
	envSeamServerBin = "LOTAN_SEAM_SERVER_ITEST_BIN"
	// envReleaseServerBin optionally names a prebuilt cmd/lotan-server built
	// exactly as the release builds it, stamped releaseServerVersion.
	envReleaseServerBin = "LOTAN_RELEASE_SERVER_ITEST_BIN"
	// envSeamLotanBin and envSeamLotanNextBin optionally name prebuilt
	// internal/itest/seamlotan binaries (lotan with cli.MainWith's test
	// seams), built like envLotanBin and stamped seamLotanVersion and
	// seamLotanNextVersion.
	envSeamLotanBin     = "LOTAN_SEAM_LOTAN_ITEST_BIN"
	envSeamLotanNextBin = "LOTAN_SEAM_LOTAN_NEXT_ITEST_BIN"
	// envReleaseLotanBin optionally names a prebuilt cmd/lotan built exactly
	// as the release builds it, stamped releaseLotanVersion.
	envReleaseLotanBin = "LOTAN_RELEASE_LOTAN_ITEST_BIN"
	// envShim, set by a shim trampoline, makes this test binary act as that
	// external tool instead of running tests (see shims_test.go).
	envShim = "LOTAN_ITEST_SHIM"
	// envShimState is the directory holding the shim's JSON state and lock.
	envShimState = "LOTAN_ITEST_SHIM_STATE"
)

// bins are the binaries every scenario shares, resolved once by TestMain.
var bins struct {
	// Lotan and Server are the compiled cmd/lotan and cmd/lotan-server.
	Lotan, Server string
	// SeamServer is the compiled internal/itest/seamserver: lotan-server
	// with the test seams of hubcmd.Main (clock, release control interval,
	// OIDC key source, version) read from its LOTAN_SEAM_* environment.
	SeamServer string
	// ReleaseServer is cmd/lotan-server built as .config/mise/scripts/
	// lotan-release.sh builds it (CGO_ENABLED=0, -trimpath, no tags, no
	// -race, main.version = releaseServerVersion), for the no-switch proof.
	ReleaseServer string
	// SeamLotan and SeamLotanNext are the compiled internal/itest/seamlotan:
	// lotan with the test seams of cli.MainWith (the hub follow's cadence)
	// read from its LOTAN_SEAM_* environment, stamped seamLotanVersion and
	// seamLotanNextVersion, the two releases a following host moves
	// between. A scenario runs a private copy, never the shared file.
	SeamLotan, SeamLotanNext string
	// ReleaseLotan is cmd/lotan built as lotan-release.sh builds it, stamped
	// releaseLotanVersion, for the no-switch proof.
	ReleaseLotan string
	// Self is this test binary, the target of every shim trampoline.
	Self string
	// ShimClient and ShimSock accelerate short-lived shims via an in-process
	// Unix socket server instead of re-execing the -race test binary.
	ShimClient, ShimSock string
	// TemplateOrigin and TemplateRepo are a pre-initialized bare origin and
	// working repo with one pushed commit, cloned by file copy in NewEnv.
	TemplateOrigin, TemplateRepo string
	// ModuleRoot is the repository root.
	ModuleRoot string
}

func TestMain(m *testing.M) {
	// A shim invocation never runs tests: it is this binary standing in for
	// bd, gh, pi, agy or hc, re-exec'd by a trampoline on a scenario's PATH.
	if tool := os.Getenv(envShim); tool != "" {
		os.Exit(runShim(tool, os.Args[1:]))
	}
	dropRaceExitSleep()
	os.Exit(runTests(m))
}

// raceNoExitSleep is the GORACE setting that ends the race runtime's
// one-second sleep at process exit.
const raceNoExitSleep = "atexit_sleep_ms=0"

// dropRaceExitSleep has a race-built suite run again with raceNoExitSleep,
// which the race runtime reads only at process start, so the suite does not
// idle for a second after its last test. A race it detected still fails it.
func dropRaceExitSleep() {
	if !itest.RaceEnabled() || strings.Contains(os.Getenv("GORACE"), "atexit_sleep_ms") {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" "+raceNoExitSleep)); err != nil {
		return
	}
	// syscall.Exec only returns on failure; the suite then runs on, with the
	// exit sleep.
	_ = syscall.Exec(self, os.Args, os.Environ())
}

func runTests(m *testing.M) int {
	cleanup, err := resolveBinaries()
	if err != nil {
		fmt.Fprintln(os.Stderr, "itest:", err)
		return 1
	}
	defer cleanup()
	return m.Run()
}

// resolveBinaries fills bins: the prebuilt binaries named by envLotanBin and
// envServerBin when both are set, else one build of each into a fresh temp
// dir (with -race when this binary has it, so subprocesses are race-checked
// too). The returned cleanup removes that dir.
func resolveBinaries() (func(), error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate the test binary: %w", err)
	}
	bins.Self = self
	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}
	bins.ModuleRoot = root

	lotan, server := os.Getenv(envLotanBin), os.Getenv(envServerBin)
	prebuilt := lotan != "" && server != ""
	if prebuilt {
		// Absolute, because scenarios run them from their own directories.
		paths := []*string{&lotan, &server}
		for _, p := range paths {
			abs, err := filepath.Abs(*p)
			if err != nil {
				return nil, fmt.Errorf("prebuilt binary %s: %w", *p, err)
			}
			if st, err := os.Stat(abs); err != nil || st.IsDir() {
				return nil, fmt.Errorf("prebuilt binary %s is not a file", abs)
			}
			*p = abs
		}
		bins.Lotan, bins.Server = lotan, server
	}

	dir, err := os.MkdirTemp("", "lotan-itest-bin-")
	if err != nil {
		return nil, err
	}
	srv, err := startShimServer()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("start shim server: %w", err)
	}
	bins.ShimSock = srv.sock
	cleanup := func() {
		srv.close()
		_ = os.RemoveAll(dir)
	}

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	if !prebuilt {
		bins.Lotan = filepath.Join(dir, "lotan")
		bins.Server = filepath.Join(dir, "lotan-server")
		targets := map[string]string{bins.Lotan: "./cmd/lotan", bins.Server: "./cmd/lotan-server"}
		for out, pkg := range targets {
			wg.Add(1)
			go func() {
				defer wg.Done()
				args := []string{"build", "-o", out}
				if itest.RaceEnabled() {
					args = append(args, "-race")
				}
				cmd := exec.Command("go", append(args, pkg)...)
				cmd.Dir = root
				if b, err := cmd.CombinedOutput(); err != nil {
					recordErr(fmt.Errorf("go build %s: %w\n%s", pkg, err, b))
				}
			}()
		}
	}

	// The seam server is built like lotan-server (with -race when this binary
	// has it); the release-identical lotan-server never has -race.
	builds := []struct {
		dst  *string
		env  string
		name string
		cmd  func(out string) *exec.Cmd
	}{
		{&bins.SeamServer, envSeamServerBin, "seamserver", func(out string) *exec.Cmd {
			args := []string{"build", "-o", out}
			if itest.RaceEnabled() {
				args = append(args, "-race")
			}
			return exec.Command("go", append(args, "./internal/itest/seamserver")...)
		}},
		{&bins.ReleaseServer, envReleaseServerBin, "lotan-server-release", releaseServerBuild},
		{&bins.SeamLotan, envSeamLotanBin, "seamlotan", seamLotanBuild(seamLotanVersion)},
		{&bins.SeamLotanNext, envSeamLotanNextBin, "seamlotan-next", seamLotanBuild(seamLotanNextVersion)},
		{&bins.ReleaseLotan, envReleaseLotanBin, "lotan-release", releaseLotanBuild},
	}
	for _, b := range builds {
		if pre := os.Getenv(b.env); pre != "" {
			abs, err := filepath.Abs(pre)
			if err != nil {
				cleanup()
				return nil, fmt.Errorf("prebuilt binary %s: %w", pre, err)
			}
			if st, err := os.Stat(abs); err != nil || st.IsDir() {
				cleanup()
				return nil, fmt.Errorf("prebuilt binary %s is not a file", abs)
			}
			*b.dst = abs
			continue
		}
		*b.dst = filepath.Join(dir, b.name)
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := b.cmd(*b.dst)
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				recordErr(fmt.Errorf("go build %s: %w\n%s", b.name, err, out))
			}
		}()
	}

	if preShim := os.Getenv(envShimClientBin); preShim != "" {
		abs, err := filepath.Abs(preShim)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("prebuilt shim binary %s: %w", preShim, err)
		}
		if st, err := os.Stat(abs); err != nil || st.IsDir() {
			cleanup()
			return nil, fmt.Errorf("prebuilt shim binary %s is not a file", abs)
		}
		bins.ShimClient = abs
	} else {
		bins.ShimClient = filepath.Join(dir, "shimclient")
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Intentionally built without -race: shimclient is a tiny stdio/socket
			// forwarder invoked thousands of times by the suite.
			cmd := exec.Command("go", "build", "-o", bins.ShimClient, "./internal/itest/shimclient")
			cmd.Dir = root
			if b, err := cmd.CombinedOutput(); err != nil {
				recordErr(fmt.Errorf("go build shimclient: %w\n%s", err, b))
			}
		}()
	}

	// Build one template bare origin + working checkout once, so NewEnv copies
	// ~15 tiny files instead of spawning 6 git processes per scenario.
	bins.TemplateOrigin = filepath.Join(dir, "template-origin.git")
	bins.TemplateRepo = filepath.Join(dir, "template-repo")
	wg.Add(1)
	go func() {
		defer wg.Done()
		recordErr(initTemplateRepo(dir, bins.TemplateOrigin, bins.TemplateRepo))
	}()

	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
}

// releaseServerVersion is the version bins.ReleaseServer is stamped with; a
// prebuilt envReleaseServerBin must carry the same.
const releaseServerVersion = "0.0.0-itest-release"

// releaseServerBuild is the release build of cmd/lotan-server
// (shachar_release_go_build in .config/mise/scripts/lotan-release.sh) for the
// host platform, writing out.
func releaseServerBuild(out string) *exec.Cmd {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-X main.version="+releaseServerVersion, "-o", out, "./cmd/lotan-server")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	return cmd
}

// seamLotanVersion and seamLotanNextVersion are the versions bins.SeamLotan
// and bins.SeamLotanNext are stamped with; prebuilt envSeamLotanBin and
// envSeamLotanNextBin must carry the same.
const (
	seamLotanVersion     = "0.20.0"
	seamLotanNextVersion = "0.21.0"
)

// seamLotanBuild builds internal/itest/seamlotan stamped version, with -race
// when this binary has it.
func seamLotanBuild(version string) func(out string) *exec.Cmd {
	return func(out string) *exec.Cmd {
		args := []string{"build", "-ldflags", "-X main.version=" + version, "-o", out}
		if itest.RaceEnabled() {
			args = append(args, "-race")
		}
		return exec.Command("go", append(args, "./internal/itest/seamlotan")...)
	}
}

// releaseLotanVersion is the version bins.ReleaseLotan is stamped with; a
// prebuilt envReleaseLotanBin must carry the same. It is a release version
// (update.ParseVersion), so the build follows the hub.
const releaseLotanVersion = "0.0.1-itest"

// releaseLotanBuild is the release build of cmd/lotan
// (shachar_release_go_build in .config/mise/scripts/lotan-release.sh) for
// the host platform, writing out.
func releaseLotanBuild(out string) *exec.Cmd {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-X main.version="+releaseLotanVersion, "-o", out, "./cmd/lotan")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	return cmd
}

func initTemplateRepo(baseDir, origin, repo string) error {
	gitconfig := filepath.Join(baseDir, "template.gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = Lotan Itest\n\temail = itest@lotan.invalid\n[init]\n\tdefaultBranch = main\n"), 0o600); err != nil {
		return err
	}
	env := append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_GLOBAL="+gitconfig,
		"GIT_TERMINAL_PROMPT=0",
	)
	runGit := func(dir string, args ...string) error {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		if b, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("template git %v: %w\n%s", args, err, b)
		}
		return nil
	}
	if err := runGit(baseDir, "init", "--quiet", "--bare", "--initial-branch=main", origin); err != nil {
		return err
	}
	if err := runGit(baseDir, "init", "--quiet", "--initial-branch=main", repo); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# itest\n"), 0o644); err != nil {
		return err
	}
	if err := runGit(repo, "add", "README.md"); err != nil {
		return err
	}
	if err := runGit(repo, "commit", "--quiet", "-m", "initial commit"); err != nil {
		return err
	}
	if err := runGit(repo, "remote", "add", "origin", origin); err != nil {
		return err
	}
	return runGit(repo, "push", "--quiet", "-u", "origin", "main")
}

// moduleRoot walks up from the working directory (the package dir under go
// test) to the directory holding go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the test's working directory")
		}
		dir = parent
	}
}
