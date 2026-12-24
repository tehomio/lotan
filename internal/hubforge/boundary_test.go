package hubforge

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

const (
	hubforgeImport  = "github.com/tehomio/lotan/internal/hubforge"
	schedulerImport = "github.com/tehomio/lotan/internal/scheduler"
	forgePkgImport  = "github.com/tehomio/lotan/internal/forge"
)

// TestSchedulerNeverImportsHubForge pins the boundary: the hub's forge client
// can merge and edit pull requests, so nothing the scheduler can reach may
// import it, directly or transitively.
//
// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestSchedulerNeverImportsHubForge(t *testing.T) {
	// -e keeps the walk going past a package whose generated embed files are
	// not built yet; only the import graph matters here.
	deps := func(pkg string) []string {
		out, err := exec.Command("go", "list", "-e", "-deps", "-f", "{{.ImportPath}}", pkg).Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("go list -deps %s: %v\n%s", pkg, err, ee.Stderr)
			}
			t.Fatalf("go list -deps %s: %v", pkg, err)
		}
		return strings.Fields(string(out))
	}
	contains := func(list []string, want string) bool {
		for _, p := range list {
			if p == want {
				return true
			}
		}
		return false
	}

	// Anti-vacuity: the walk reaches this package from itself, and reaches
	// the scheduler's own forge dependency, so an empty result cannot pass.
	if own := deps(hubforgeImport); !contains(own, hubforgeImport) {
		t.Fatalf("go list -deps %s did not list the package itself", hubforgeImport)
	}
	scheduler := deps(schedulerImport)
	if !contains(scheduler, forgePkgImport) {
		t.Fatal("go list -deps of internal/scheduler did not reach internal/forge; the dependency walk is broken")
	}
	if contains(scheduler, hubforgeImport) {
		t.Errorf("internal/scheduler (transitively) imports %s: the scheduler must never gain the hub's merge-capable forge client", hubforgeImport)
	}
}
