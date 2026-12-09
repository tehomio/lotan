package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
)

// TestObsoleteAdaptersReportedNotDeleted pins the documented contract
// (docs/scheduler-payload.md, bead tevel-m9zu6.207): a marker-bearing file at
// an adapter output path that this binary no longer renders is reported as
// unexpected by verify (and listed by update and init) but never deleted; a
// file without the marker in the same directories is never judged.
func TestObsoleteAdaptersReportedNotDeleted(t *testing.T) {
	repo, _ := verifyEnv(t)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	obsolete := map[string]bool{".agents/agents/zz-obsolete.md": true, ".agents/skills/zz-obsolete/SKILL.md": true}
	files := map[string]string{
		".agents/agents/zz-obsolete.md":       adapters.GeneratedMarker + "\nobsolete persona\n",
		".agents/skills/zz-obsolete/SKILL.md": adapters.GeneratedMarker + "\nobsolete skill\n",
		".agents/skills/zz-foreign/notes.md":  "not ours\n",
		".agents/skills/zz-foreign/SKILL.md":  "not ours either\n",
		".agents/skills/zz-other/README.md":   adapters.GeneratedMarker + "\nnot an adapter output path\n",
		".agents/agents/zz-foreign.md":        "a consumer persona\n",
	}
	for p, c := range files {
		full := filepath.Join(repo, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stray := ".shachar/skills/zz-stray.md"
	strayFull := filepath.Join(repo, filepath.FromSlash(stray))
	if err := os.WriteFile(strayFull, []byte("stray\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, p := runVerifyJSON(t, repo, false)
	got := map[string]bool{}
	for _, a := range p.Assets {
		if _, adapterFile := files[a.Path]; adapterFile || a.Path == stray {
			if a.State != "unexpected" {
				t.Fatalf("%s: state %s, want unexpected", a.Path, a.State)
			}
			got[a.Path] = true
		}
	}
	want := map[string]bool{stray: true}
	for o := range obsolete {
		want[o] = true
	}
	if code != exitDrift || p.OK || p.Counts.Unexpected != len(want) || len(got) != len(want) {
		t.Fatalf("verify: code=%d ok=%v counts=%+v reported=%v, want exactly %v", code, p.OK, p.Counts, got, want)
	}
	for w := range want {
		if !got[w] {
			t.Fatalf("verify did not report %s as unexpected (reported %v)", w, got)
		}
	}

	if err := os.Remove(strayFull); err != nil {
		t.Fatal(err)
	}
	if c, out, e := runCapture(t, "--repo", repo, "--json", "update", "--assets-only"); c != exitOK {
		t.Fatalf("update --assets-only %d %s", c, e)
	} else {
		var u struct {
			Unexpected []string `json:"unexpected"`
		}
		if err := json.Unmarshal([]byte(out), &u); err != nil {
			t.Fatalf("decode update %q: %v", out, err)
		}
		if len(u.Unexpected) != len(obsolete) || !obsolete[u.Unexpected[0]] || !obsolete[u.Unexpected[1]] {
			t.Fatalf("update unexpected = %v, want the obsolete adapters %v", u.Unexpected, obsolete)
		}
	}
	if c, d, e := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes")); c != exitOK {
		t.Fatalf("second init %d %s", c, e)
	} else if len(d.Unexpected) != len(obsolete) || !obsolete[d.Unexpected[0]] || !obsolete[d.Unexpected[1]] {
		t.Fatalf("init unexpected = %v, want the obsolete adapters %v", d.Unexpected, obsolete)
	}
	for p, want := range files {
		got, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(p)))
		if err != nil || string(got) != want {
			t.Fatalf("%s after update+init: %q, %v; want untouched", p, got, err)
		}
	}
}
