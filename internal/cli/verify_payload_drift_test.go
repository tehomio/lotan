package cli

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

const driftScript = ".lotan/scripts/bead_tracker.py"
const driftFormula = ".beads/formulas/lotan-build.formula.toml"
const driftAdapter = ".agents/agents/architect.md"

func driftMap(es []archive.Entry) map[string]string {
	m := make(map[string]string, len(es))
	for _, e := range es {
		m[e.Path] = string(e.Content)
	}
	return m
}
func driftSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		m[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}
func driftCollect(t *testing.T, root string) []archive.Entry {
	t.Helper()
	es, err := archive.Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	return es
}
func driftBuildRead(t *testing.T, es []archive.Entry) ([]byte, []archive.Entry) {
	t.Helper()
	b, err := archive.Build(es)
	if err != nil {
		t.Fatal(err)
	}
	out, err := archive.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(driftMap(es), driftMap(out)) {
		t.Fatal("archive round trip changed entries")
	}
	return b, out
}
func driftExpected(t *testing.T, es []archive.Entry) []archive.Entry {
	t.Helper()
	rendered, err := adapters.Render(es)
	if err != nil {
		t.Fatal(err)
	}
	out := []archive.Entry{}
	for _, e := range es {
		if !install.IsHarnessPath(e.Path) && !adapters.IsUserOnlySkillPath(e.Path) {
			out = append(out, e)
		}
	}
	out = append(out, rendered...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if len(out) == 0 {
		t.Fatal("empty expectations")
	}
	return out
}
func driftFixture(t *testing.T) (string, install.Target, []archive.Entry) {
	t.Helper()
	repo, _ := verifyEnv(t)
	target := targetFor(t, repo, false)
	installPayload(t, target)
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	// User-only skill sources are user-scope payload; a repo install carries none.
	es = slices.DeleteFunc(es, func(e archive.Entry) bool { return adapters.IsUserOnlySkillPath(e.Path) })
	for _, root := range archive.Roots {
		if filepath.Ext(root) == "" {
			if err := os.MkdirAll(filepath.Join(repo, root), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, e := range es {
		if install.IsHarnessPath(e.Path) {
			p := filepath.Join(repo, filepath.FromSlash(e.Path))
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, e.Content, 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := driftSnapshot(t, repo)
	if !reflect.DeepEqual(driftMap(driftCollect(t, repo)), driftMap(es)) {
		t.Fatal("baseline archive differs from embedded entries")
	}
	code, p := runVerifyJSON(t, repo, false)
	if code != exitOK || !p.OK || len(driftJSONNonmatches(p)) != 0 {
		t.Fatalf("baseline verify: %d %+v", code, p.Counts)
	}
	if !reflect.DeepEqual(before, driftSnapshot(t, repo)) {
		t.Fatal("baseline readers wrote fixture")
	}
	return repo, target, es
}
func driftJSONNonmatches(p verifyPayload) map[string]string {
	m := map[string]string{}
	for _, a := range p.Assets {
		if a.State != "matches" {
			m[a.Path] = a.State
		}
	}
	return m
}
func driftReportNonmatches(p install.Report) map[string]string {
	m := map[string]string{}
	for _, a := range p.Assets {
		if a.State != install.Matches {
			m[a.Path] = string(a.State)
		}
	}
	return m
}
func driftVerify(t *testing.T, repo string, target install.Target, es []archive.Entry, oldWant, freshWant map[string]string) {
	t.Helper()
	before := driftSnapshot(t, repo)
	code, p := runVerifyJSON(t, repo, false)
	wantCode := exitDrift
	if len(oldWant) == 0 {
		wantCode = exitOK
	}
	if code != wantCode || p.OK != (len(oldWant) == 0) || !reflect.DeepEqual(driftJSONNonmatches(p), oldWant) {
		t.Fatalf("old verify code=%d ok=%v got=%v want=%v", code, p.OK, driftJSONNonmatches(p), oldWant)
	}
	r, err := install.Verify(target, driftExpected(t, es))
	if err != nil {
		t.Fatal(err)
	}
	if r.Clean() != (len(freshWant) == 0) || !reflect.DeepEqual(driftReportNonmatches(r), freshWant) {
		t.Fatalf("fresh verify clean=%v got=%v want=%v", r.Clean(), driftReportNonmatches(r), freshWant)
	}
	if !reflect.DeepEqual(before, driftSnapshot(t, repo)) {
		t.Fatal("verification wrote fixture")
	}
}
func driftEdit(t *testing.T, repo, path, suffix string) {
	t.Helper()
	p := filepath.Join(repo, filepath.FromSlash(path))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, []byte(suffix)...), 0644); err != nil {
		t.Fatal(err)
	}
}
func driftChanged(t *testing.T, repo string, baseline []archive.Entry, want map[string]string) []archive.Entry {
	t.Helper()
	before := driftSnapshot(t, repo)
	changed := driftCollect(t, repo)
	old := driftMap(baseline)
	now := driftMap(changed)
	delta := map[string]string{}
	for p, b := range old {
		n, ok := now[p]
		if !ok {
			delta[p] = "missing"
		} else if b != n {
			delta[p] = "modified"
		}
	}
	for p := range now {
		if _, ok := old[p]; !ok {
			delta[p] = "unexpected"
		}
	}
	if !reflect.DeepEqual(delta, want) {
		t.Fatalf("archive delta=%v want=%v", delta, want)
	}
	b0, _ := driftBuildRead(t, baseline)
	b1, round := driftBuildRead(t, changed)
	if bytes.Equal(b0, b1) != (len(want) == 0) {
		t.Fatal("archive bytes do not reflect delta")
	}
	if !reflect.DeepEqual(before, driftSnapshot(t, repo)) {
		t.Fatal("archive readers wrote fixture")
	}
	return round
}
func TestVerifyPayloadDriftSharesArchiveCause(t *testing.T) {
	cases := []struct{ name, path, state string }{{"script", driftScript, "modified"}, {"formula", driftFormula, "modified"}, {"add", ".lotan/scripts/payload-drift-fixture.py", "unexpected"}, {"delete", driftScript, "missing"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, target, base := driftFixture(t)
			snapshot := driftSnapshot(t, repo)
			_, exists := snapshot[tc.path]
			if exists != (tc.state != "unexpected") {
				t.Fatalf("subject existence %v", exists)
			}
			p := filepath.Join(repo, filepath.FromSlash(tc.path))
			switch tc.state {
			case "modified":
				driftEdit(t, repo, tc.path, "\n# payload drift fixture\n")
			case "unexpected":
				if err := os.WriteFile(p, []byte("# added\n"), 0644); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			want := map[string]string{tc.path: tc.state}
			fresh := driftChanged(t, repo, base, want)
			driftVerify(t, repo, target, fresh, want, map[string]string{})
		})
	}
}
func driftCorruptAdapter(t *testing.T, repo string, es []archive.Entry) {
	t.Helper()
	expected := driftMap(driftExpected(t, es))
	b, err := os.ReadFile(filepath.Join(repo, driftAdapter))
	if err != nil {
		t.Fatal(err)
	}
	if expected[driftAdapter] == "" || string(b) != expected[driftAdapter] {
		t.Fatal("adapter absent or not rendered baseline")
	}
	driftEdit(t, repo, driftAdapter, "\ncorruption\n")
}
func TestVerifyAdapterDriftWithoutPayloadDrift(t *testing.T) {
	repo, target, base := driftFixture(t)
	driftCorruptAdapter(t, repo, base)
	fresh := driftChanged(t, repo, base, map[string]string{})
	want := map[string]string{driftAdapter: "modified"}
	driftVerify(t, repo, target, fresh, want, want)
}
func TestVerifyPayloadDriftDoesNotHideAdapterDrift(t *testing.T) {
	repo, target, base := driftFixture(t)
	if _, ok := driftSnapshot(t, repo)[driftScript]; !ok {
		t.Fatal("missing script subject")
	}
	driftEdit(t, repo, driftScript, "\n# drift\n")
	driftCorruptAdapter(t, repo, base)
	fresh := driftChanged(t, repo, base, map[string]string{driftScript: "modified"})
	driftVerify(t, repo, target, fresh, map[string]string{driftScript: "modified", driftAdapter: "modified"}, map[string]string{driftAdapter: "modified"})
}
