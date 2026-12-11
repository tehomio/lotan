package install

import (
	"os"
	"path/filepath"

	"github.com/tehomio/lotan/internal/process"
)

// SkipFsyncForTests makes every later Install and Reconcile write skip the
// fsync of each written file and of its directory; the write, rename and every
// refusal are unchanged. Durability is then the page cache's, which a test
// never observes, while a test binary that installs the whole payload hundreds
// of times stops paying two real fsyncs per file: on a CI runner with slow
// fsync that cost alone pushed cmd/shachar past go test's 10m package timeout
// (tevel-540x7j.19).
//
// Call it from a test binary's TestMain before m.Run, never concurrently with
// an install. It is process-wide and irreversible, so a package whose tests pin
// fsync behaviour (internal/install, internal/fspath) must not call it.
func SkipFsyncForTests() {
	entrySync.file = skipFsync
	entrySync.dir = skipFsync
}

// skipFsync is the no-op fsync SkipFsyncForTests installs.
func skipFsync(int) error { return nil }

// FakeBDInit is a process.Runner standing in for `bd` in a stealth install:
// `bd init ...` creates .beads in the call's working directory and is recorded
// in Inits; any other command succeeds with no output.
type FakeBDInit struct {
	Inits [][]string
}

// Run implements process.Runner.
func (f *FakeBDInit) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 1 && argv[0] == "bd" && argv[1] == "init" {
		f.Inits = append(f.Inits, argv)
		if err := os.MkdirAll(filepath.Join(opts.Cwd, ".beads"), 0o700); err != nil {
			return process.CommandResult{Argv: argv, ReturnCode: 1}, err
		}
	}
	return process.CommandResult{Argv: argv}, nil
}
