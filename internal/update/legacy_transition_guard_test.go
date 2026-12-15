package update

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestRecordedOperationsDoNotAdvanceOnLegacyConflict(t *testing.T) {
	for name, op := range recordedOps() {
		t.Run(name, func(t *testing.T) {
			isolateState(t)
			pi := t.TempDir()
			legacy := filepath.Join(pi, "extensions", "tevel-telemetry")
			if err := os.MkdirAll(legacy, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(legacy, "index.js"), []byte("unknown"), 0600); err != nil {
				t.Fatal(err)
			}
			target := install.Target{Scope: install.ScopeUser, Root: t.TempDir(), Harness: install.HarnessDirs{Pi: pi}}
			entries := []archive.Entry{{Path: harnessBundlePath, Content: []byte("new")}}
			op(t, target, entries)
			if got := recorded(t, target); got != "" {
				t.Fatalf("unexpected recorded release: %s", got)
			}
		})
	}
}

func TestRecordedRetryAfterUnsafeSharedAncestor(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "install", true: "automatic"}[automatic], func(t *testing.T) {
			isolateState(t)
			pi, root, outside := t.TempDir(), t.TempDir(), t.TempDir()
			target := install.Target{Scope: install.ScopeUser, Root: root, Harness: install.HarnessDirs{Pi: pi}}
			entries := []archive.Entry{{Path: ".shachar/skills/example/SKILL.md", Content: []byte("existing")}, {Path: harnessBundlePath, Content: []byte("new")}}
			if _, err := install.Install(target, entries[:1]); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(pi, "extensions")
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			run := func() {
				if automatic {
					v, err := ParseVersion("1.2.0")
					if err != nil {
						t.Fatal(err)
					}
					_, ran, err := reconcileIfBehind(target, v, func() ([]archive.Entry, error) { return entries, nil }, install.Reconcile)
					if err != nil || !ran {
						t.Fatalf("automatic: ran=%v err=%v", ran, err)
					}
				} else if _, err := InstallRecorded(target, "1.2.0", entries); err != nil {
					t.Fatal(err)
				}
			}
			run()
			if got := recorded(t, target); got != "" {
				t.Fatalf("record advanced on refusal: %s", got)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			run()
			if got := recorded(t, target); got != "1.2.0" {
				t.Fatalf("retry record = %q", got)
			}
			if b, err := os.ReadFile(filepath.Join(pi, "extensions/lotan/index.js")); err != nil || string(b) != "new" {
				t.Fatalf("retry payload = %q, %v", b, err)
			}
		})
	}
}

func TestPersonaCollisionDoesNotAdvanceReleaseRecord(t *testing.T) {
	isolateState(t)
	target := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	entries := []archive.Entry{
		{Path: ".agents/agents/alpha.md", Content: []byte(adapters.GeneratedMarker)},
		{Path: ".shachar/personas/alpha.md", Content: []byte("source")},
	}
	if _, err := install.Install(target, entries[1:]); err != nil {
		t.Fatal(err)
	}
	old := target.Path(".pi/agents/alpha.md")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("custom"), 0o644); err != nil {
		t.Fatal(err)
	}
	v, err := ParseVersion("1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	run := func() install.ReconcileReport {
		rep, ran, err := reconcileIfBehind(target, v, func() ([]archive.Entry, error) { return entries, nil }, install.Reconcile)
		if err != nil || !ran {
			t.Fatalf("reconcile: ran=%v err=%v", ran, err)
		}
		return rep
	}
	if rep := run(); rep.OK() || recorded(t, target) != "" {
		t.Fatalf("release recorded despite a legacy collision: %+v", rep)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if rep := run(); !rep.OK() || recorded(t, target) != "1.2.0" {
		t.Fatalf("release did not record after resolving the collision: %+v", rep)
	}
}

func TestLegacyLotanIncomplete(t *testing.T) {
	const legacy = ".shachar/harness/pi/extensions/tevel-telemetry"
	for _, tc := range []struct {
		name string
		rep  install.ReconcileReport
		want bool
	}{
		{"clean", install.ReconcileReport{}, false},
		{"legacy refusal", install.ReconcileReport{Refused: []install.Refusal{{Path: legacy}}}, true},
		{"legacy remains", install.ReconcileReport{After: install.Report{Assets: []install.Asset{{Path: legacy, State: install.Modified}}}}, true},
		{"lotan refused", install.ReconcileReport{Refused: []install.Refusal{{Path: harnessBundlePath}}}, true},
		{"lotan missing after retirement", install.ReconcileReport{After: install.Report{Assets: []install.Asset{{Path: harnessBundlePath, State: install.Missing}}}}, true},
		{"unrelated refusal", install.ReconcileReport{Refused: []install.Refusal{{Path: "other"}}}, false},
		{".lotan legacy refusal", install.ReconcileReport{Refused: []install.Refusal{{Path: ".lotan/harness/pi/extensions/tevel-telemetry"}}}, true},
		{".lotan bundle missing", install.ReconcileReport{After: install.Report{Assets: []install.Asset{{Path: ".lotan/harness/pi/extensions/lotan/index.js", State: install.Missing}}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := assetTransitionIncomplete(tc.rep); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
