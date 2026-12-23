package cli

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
	if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	bundle := filepath.Join(dest, "index.js")
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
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
	if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	danglingPi(t)
	code, out, _ := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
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
