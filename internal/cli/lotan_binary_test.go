package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// The tests that run the real `lotan` as a child process share one build of
// it: compiling cmd/lotan per test cost seconds each (more under -race) for
// the same bytes.
var sharedLotan struct {
	once sync.Once
	dir  string
	path string
	err  error
}

// lotanBinary is the path of the real lotan binary, built on first use and
// shared by every test in the package. TestMain removes it when the run ends.
func lotanBinary(t *testing.T) string {
	t.Helper()
	sharedLotan.once.Do(func() {
		dir, err := os.MkdirTemp("", "lotan-cli-bin-")
		if err != nil {
			sharedLotan.err = err
			return
		}
		sharedLotan.dir = dir
		bin := filepath.Join(dir, "lotan")
		build := exec.Command("go", "build", "-o", bin, "../../cmd/lotan")
		build.Dir = "."
		if out, err := build.CombinedOutput(); err != nil {
			sharedLotan.err = &buildError{err: err, out: string(out)}
			return
		}
		sharedLotan.path = bin
	})
	if sharedLotan.err != nil {
		t.Fatalf("go build lotan: %v", sharedLotan.err)
	}
	return sharedLotan.path
}

type buildError struct {
	err error
	out string
}

func (e *buildError) Error() string { return e.err.Error() + "\n" + e.out }

// removeLotanBinary deletes the shared build; TestMain calls it once the
// package's tests are done.
func removeLotanBinary() {
	if sharedLotan.dir != "" {
		_ = os.RemoveAll(sharedLotan.dir)
	}
}
