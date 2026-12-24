package supervisorforge

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

const (
	forgeImport     = "github.com/tehomio/lotan/internal/supervisorforge"
	hubdeployImport = "github.com/tehomio/lotan/internal/hubdeploy"
)

// @spec-ref: openspec/specs/lotan/forge/spec.md#Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads
func TestSupervisorForgeIsNotReachableFromTheScheduler(t *testing.T) {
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

	// Anti-vacuity: the walk reaches this package from itself and finds the
	// scheduler's own forge dependency, so an empty result cannot pass.
	if own := deps(forgeImport); !contains(own, forgeImport) {
		t.Fatalf("go list -deps %s did not list the package itself", forgeImport)
	}
	scheduler := deps("github.com/tehomio/lotan/internal/scheduler")
	if !contains(scheduler, "github.com/tehomio/lotan/internal/forge") {
		t.Fatal("go list -deps of internal/scheduler did not reach internal/forge; the dependency walk is broken")
	}
	if contains(scheduler, forgeImport) {
		t.Errorf("internal/scheduler (transitively) imports %s: the scheduler must never gain merge authority", forgeImport)
	}
	// design.md invariant #4: the scheduler never gains deploy authority either.
	if own := deps(hubdeployImport); !contains(own, hubdeployImport) {
		t.Fatalf("go list -deps %s did not list the package itself", hubdeployImport)
	}
	if contains(scheduler, hubdeployImport) {
		t.Errorf("internal/scheduler (transitively) imports %s: the scheduler must never gain deploy authority", hubdeployImport)
	}
}
