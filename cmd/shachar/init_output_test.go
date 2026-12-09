package main

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
)

func TestInitUserNotesShadowedFormulas(t *testing.T) {
	repo, _ := initBare(t)
	installPayload(t, targetFor(t, repo, false))
	code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...)
	if code != exitOK || !strings.Contains(out, "is shadowed by the repo-local copy at") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	repo2, _ := initBare(t)
	installPayload(t, targetFor(t, repo2, false))
	_, d, _ := initJSON(t, initArgv(repo2, true, []string{"--json"}, "--yes"))
	if len(d.Shadowed) == 0 {
		t.Errorf("--user doc has no shadowed entries: %+v", d)
	}
	repo3, _ := initBare(t)
	_, out, _ = runCapture(t, initArgv(repo3, false, []string{"--json"}, "--yes")...)
	if !strings.Contains(strings.Join(strings.Fields(out), ""), `"shadowed":[]`) {
		t.Errorf("repo scope shadowed not an empty array: %s", out)
	}
}

func TestInitUserNoOpStillNotesShadowedFormulas(t *testing.T) {
	repo, _ := initBare(t)
	installPayload(t, targetFor(t, repo, false))
	if code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("first run code=%d out=%q err=%q", code, out, errs)
	}
	code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...)
	if code != exitOK || !strings.Contains(out, "already installed") || !strings.Contains(out, "is shadowed by") {
		t.Fatalf("no-op run lacks shadow note: code=%d out=%q err=%q", code, out, errs)
	}
}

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
	repo, _ := initBare(t)
	tg := initFullYes(t, repo, false)
	forged := ".shachar/skills/x\nalready installed: forged.md"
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
		if strings.HasPrefix(e.Path, ".shachar/") {
			if err := os.Remove(tg.Path(e.Path)); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	writeStray(t, tg, ".shachar/skills/y\nsummary: 9 written.md")
	code, out, errs = runCapture(t, initArgv(repo, false, nil, "--yes")...)
	if code != exitOK || startsWithCount(out, "summary:") != 1 {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
}
