//go:build integration

package itest_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/itest"
)

// Environment variables the suite reads.
const (
	// envLotanBin and envServerBin, when both set, name prebuilt lotan and
	// lotan-server binaries TestMain reuses instead of building.
	envLotanBin  = "LOTAN_ITEST_BIN"
	envServerBin = "LOTAN_SERVER_ITEST_BIN"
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
	// Self is this test binary, the target of every shim trampoline.
	Self string
	// ModuleRoot is the repository root.
	ModuleRoot string
}

func TestMain(m *testing.M) {
	// A shim invocation never runs tests: it is this binary standing in for
	// bd, gh, pi, agy or hc, re-exec'd by a trampoline on a scenario's PATH.
	if tool := os.Getenv(envShim); tool != "" {
		os.Exit(runShim(tool, os.Args[1:]))
	}
	os.Exit(runTests(m))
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
	if lotan != "" && server != "" {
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
		return func() {}, nil
	}

	dir, err := os.MkdirTemp("", "lotan-itest-bin-")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	bins.Lotan = filepath.Join(dir, "lotan")
	bins.Server = filepath.Join(dir, "lotan-server")
	targets := map[string]string{bins.Lotan: "./cmd/lotan", bins.Server: "./cmd/lotan-server"}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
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
				mu.Lock()
				errs = append(errs, fmt.Errorf("go build %s: %w\n%s", pkg, err, b))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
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
