package cli

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
)

func startsWithCount(out, prefix string) int {
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func TestInitTextCannotForgeLinesWithANewlineName(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	tg := initFullYes(t, repo, false)
	forged := ".lotan/skills/x\nalready installed: forged.md"
	writeStray(t, tg, forged)
	code, out, errs := runCapture(t, initArgv(repo, false, nil)...)
	if code != exitOK || startsWithCount(out, "already installed") != 1 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	_, d, _ := initJSON(t, initArgv(repo, false, []string{"--json"}))
	if !reflect.DeepEqual(d.Unexpected, []string{forged}) {
		t.Errorf("unexpected = %q", d.Unexpected)
	}

	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/") {
			if err := os.Remove(tg.Path(e.Path)); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	writeStray(t, tg, ".lotan/skills/y\nsummary: 9 written.md")
	code, out, errs = runCapture(t, initArgv(repo, false, nil, "--yes")...)
	if code != exitOK || startsWithCount(out, "summary:") != 1 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
}
