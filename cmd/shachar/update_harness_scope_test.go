package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/update"
)

func assertNoHarnessPaths(t *testing.T, d updateAssetsDocument) {
	t.Helper()
	for _, w := range d.Written {
		if strings.HasPrefix(w, ".shachar/harness/") {
			t.Errorf("written harness path %s", w)
		}
	}
	for _, r := range d.Refused {
		if strings.HasPrefix(r.Path, ".shachar/harness/") {
			t.Errorf("refused harness path %s", r.Path)
		}
	}
}

func repoInstalledThenUpdate(t *testing.T, repo string, mutate func()) updateAssetsDocument {
	t.Helper()
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	mutate()
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if code != exitOK {
		t.Fatalf("update exit %d %q %q", code, out, errs)
	}
	d := updateDecodeAssets(t, out)
	if d.Refused == nil || len(d.Refused) != 0 {
		t.Fatalf("refused = %#v", d.Refused)
	}
	assertNoHarnessPaths(t, d)
	return d
}

func TestUpdateAssetsOnlyRepoScopeIgnoresMissingHarnessDir(t *testing.T) {
	repo, _ := initBare(t)
	tmp := t.TempDir()
	absent := filepath.Join(tmp, "absent")
	repoInstalledThenUpdate(t, repo, func() { t.Setenv("PI_CODING_AGENT_DIR", absent) })
	if _, err := os.Stat(absent); !os.IsNotExist(err) {
		t.Fatalf("absent pi dir created: %v", err)
	}
}

func TestUpdateAssetsOnlyRepoScopeIgnoresUnresolvableHome(t *testing.T) {
	repo, _ := initBare(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "home-link")
	if err := os.Symlink(filepath.Join(tmp, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	repoInstalledThenUpdate(t, repo, func() {
		t.Setenv("HOME", link)
		t.Setenv("PI_CODING_AGENT_DIR", "")
	})
}

func harnessBundleEntry(t *testing.T) []byte {
	t.Helper()
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Path == harnessRoot+"/index.js" {
			return e.Content
		}
	}
	t.Fatal("bundle entry missing from payload")
	return nil
}

func TestUpdateAssetsOnlyUserScopeRestoresDeletedHarnessBundle(t *testing.T) {
	repo, dest := harnessSetup(t)
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	bundle := filepath.Join(dest, "index.js")
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only", "--user")
	if code != exitOK {
		t.Fatalf("exit %d %q", code, errs)
	}
	d := updateDecodeAssets(t, out)
	got, err := os.ReadFile(bundle)
	if err != nil || !bytes.Equal(got, harnessBundleEntry(t)) {
		t.Fatalf("bundle not restored: %v", err)
	}
	found := false
	for _, w := range d.Written {
		found = found || w == harnessRoot+"/index.js"
	}
	if !found {
		t.Fatalf("written = %v", d.Written)
	}
}

func TestUpdateAssetsOnlyUserScopeRefusesHarnessBundleWhenDirUnresolvable(t *testing.T) {
	repo, _ := harnessSetup(t)
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	danglingPi(t)
	code, out, _ := runCapture(t, "--repo", repo, "--json", "update", "--assets-only", "--user")
	if code != update.ExitRefused {
		t.Fatalf("exit %d", code)
	}
	var d updateAssetsDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range d.Refused {
		if r.Path == harnessRoot+"/index.js" &&
			strings.HasPrefix(r.Reason, "the harness user directory is not resolved (") &&
			strings.HasSuffix(r.Reason, "); not written") {
			found = true
		}
	}
	if !found {
		t.Fatalf("refused = %+v", d.Refused)
	}
}
