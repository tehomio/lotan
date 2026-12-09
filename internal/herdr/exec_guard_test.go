package herdr

import (
	"os"
	"strings"
	"testing"
)

// forbiddenInTests are the spellings that would let a test in this package
// reach a real herdr: a real exec, the real Runner, or NewCLI's nil-runner
// spelling (which means the real Runner).
var forbiddenInTests = []string{
	"exec.Command",
	`"os/exec"`,
	"process.Default",
	"NewCLI(nil",
}

// forbiddenIn returns every forbidden spelling src contains.
func forbiddenIn(src string) []string {
	var hits []string
	for _, pattern := range forbiddenInTests {
		if strings.Contains(src, pattern) {
			hits = append(hits, pattern)
		}
	}
	return hits
}

func TestHerdrExecGuardMatcher(t *testing.T) {
	for _, pattern := range forbiddenInTests {
		sample := "package herdr\n\nfunc sample() { _ = " + pattern + " }\n"
		if hits := forbiddenIn(sample); len(hits) != 1 || hits[0] != pattern {
			t.Errorf("the matcher does not flag a sample carrying %s: %v", pattern, hits)
		}
	}
	if hits := forbiddenIn("package herdr\n\nvar r = &process.RecordingRunner{}\n"); len(hits) != 0 {
		t.Errorf("the matcher flags a clean sample: %v", hits)
	}
}

func TestHerdrTestsNeverExecTheBinary(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") || name == "exec_guard_test.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		for _, hit := range forbiddenIn(string(src)) {
			t.Errorf("%s names %s; tests here must use process.RecordingRunner only", name, hit)
		}
	}
	if scanned < 3 {
		t.Fatalf("scanned %d test files, want at least 3 (the guard would be vacuous)", scanned)
	}
}
