package prompts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

const schedulerBody = ".lotan/skills/lotan-scheduler.md"
const researchBody = ".lotan/skills/lotan-research.md"
const schedulerLeaf = ".lotan/skills/lotan-scheduler/references/guide.md"
const researchLeaf = ".lotan/skills/lotan-research/references/guide.md"

func TestCoreReferenceDefaults(t *testing.T) {
	cfg := baseConfig(t)
	core := CoreRoot(cfg)
	write(t, core, schedulerBody, "scheduler")
	write(t, core, researchBody, "research")
	write(t, core, schedulerLeaf, "one")
	write(t, core, researchLeaf, "one")
	write(t, core, ".lotan/workflows/lotan-build.md", "worker")
	before := Resolve(cfg)
	write(t, core, schedulerLeaf, "two")
	after := Resolve(cfg)
	if !after.SupervisorChangedFrom(before.Supervisor) || after.Worker != before.Worker {
		t.Fatalf("scheduler leaf: before=%+v after=%+v", before, after)
	}
	write(t, core, researchLeaf, "two")
	last := Resolve(cfg)
	if last.Supervisor != after.Supervisor || last.Worker == after.Worker {
		t.Fatalf("research leaf: after=%+v last=%+v", after, last)
	}
}

func TestCoreReferencesExplicit(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")
	t.Setenv(config.WorkerCmdEnv, "")
	root := t.TempDir()
	write(t, root, ".agents/lotan.toml", "[prompts]\nsupervisor = [\""+schedulerBody+"\", \""+schedulerLeaf+"\", \"other.md\"]\nworker = [\".lotan/skills/lotan-resear*.md\", \"worker.md\"]\n")
	cfg, err := config.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	core := CoreRoot(cfg)
	for _, p := range []string{schedulerBody, researchBody, schedulerLeaf, researchLeaf} {
		write(t, core, p, "one")
	}
	for _, p := range []string{"other.md", "worker.md"} {
		write(t, root, p, "one")
	}
	a := Resolve(cfg)
	write(t, core, schedulerLeaf, "two")
	b := Resolve(cfg)
	if a.Supervisor == b.Supervisor || a.Worker != b.Worker {
		t.Fatalf("scheduler edit: %+v %+v", a, b)
	}
	if countPath(b.SupervisorPaths, filepath.Join(core, schedulerLeaf)) != 1 || !slices.Contains(b.WorkerPaths, filepath.Join(core, researchLeaf)) {
		t.Fatal("paths missing or duplicated")
	}
	write(t, core, researchLeaf, "two")
	c := Resolve(cfg)
	if b.Supervisor != c.Supervisor || b.Worker == c.Worker {
		t.Fatalf("research edit: %+v %+v", b, c)
	}
	t.Logf("fixture scheduler %s: %s -> %s; research %s: %s -> %s", filepath.Join(core, schedulerLeaf), a.Supervisor, b.Supervisor, filepath.Join(core, researchLeaf), b.Worker, c.Worker)
	write(t, core, researchLeaf, "two")
	if Resolve(cfg).Worker != c.Worker {
		t.Fatal("same bytes changed digest")
	}
	if err := os.Remove(filepath.Join(core, researchLeaf)); err != nil {
		t.Fatal(err)
	}
	d := Resolve(cfg)
	if d.Worker == c.Worker || d.Supervisor != c.Supervisor {
		t.Fatal("removal")
	}
	write(t, core, researchLeaf, "two")
	e := Resolve(cfg)
	if e.Worker != c.Worker || e.Supervisor != c.Supervisor {
		t.Fatal("addition")
	}
	write(t, root, "other.md", "changed")
	if Resolve(cfg).Supervisor == e.Supervisor {
		t.Fatal("unrelated configured input ignored")
	}
}

func countPath(paths []string, path string) int {
	n := 0
	for _, p := range paths {
		if p == path {
			n++
		}
	}
	return n
}

func TestCoreReferencesDoNotWiden(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	cfg := config.DefaultConfig(root)
	write(t, root, schedulerBody, "body")
	write(t, root, researchBody, "body")
	write(t, root, ".lotan/skills/lotan-scheduler/references/nested/deep.md", "one")
	target := write(t, outside, "leaf.md", "one")
	if err := os.Symlink(target, filepath.Join(root, ".lotan/skills/lotan-scheduler/references/link.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".lotan/skills/lotan-research"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".lotan/skills/lotan-research/references")); err != nil {
		t.Fatal(err)
	}
	cfg.Prompts.Supervisor = []string{schedulerBody}
	cfg.Prompts.Worker = []string{researchBody}
	before := Resolve(cfg)
	write(t, root, ".lotan/skills/lotan-scheduler/references/nested/deep.md", "two")
	write(t, outside, "leaf.md", "two")
	after := Resolve(cfg)
	if before.Supervisor != after.Supervisor || before.Worker != after.Worker {
		t.Fatal("nested or symlink reference watched")
	}
	cfg.Prompts.Supervisor = nil
	cfg.Prompts.Worker = nil
	empty := Resolve(cfg)
	if empty.Supervisor != "" || len(empty.SupervisorPaths) != 0 || len(empty.WorkerPaths) != 0 {
		t.Fatal("empty lists widened")
	}
	write(t, root, "other/lotan-scheduler.md", "body")
	write(t, root, "other/lotan-scheduler/references/guide.md", "one")
	cfg.Prompts.Supervisor = []string{"other/lotan-scheduler.md"}
	same := Resolve(cfg)
	write(t, root, "other/lotan-scheduler/references/guide.md", "two")
	if Resolve(cfg).Supervisor != same.Supervisor {
		t.Fatal("non-core same-name body widened")
	}
}

// Discovery and digest are deliberately separate to exercise replacements in between.
func TestCoreReferenceDigestRefusesReplacements(t *testing.T) {
	for _, kind := range []string{"leaf", "directory"} {
		t.Run(kind, func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			write(t, root, schedulerBody, "body")
			leaf := write(t, root, schedulerLeaf, "original")
			paths, reads := resolvePaths(root, root, filepath.Join(root, ".beads", "formulas"), []string{schedulerBody}, false)
			paths, leaves := withCoreReferences(root, paths, reads)
			if leaves[leaf] != schedulerLeaf {
				t.Fatal("leaf not discovered")
			}
			target := write(t, outside, "guide.md", "external one")
			replaced, dest := leaf, target
			if kind == "directory" {
				replaced, dest = filepath.Dir(leaf), outside
			}
			if err := os.RemoveAll(replaced); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dest, replaced); err != nil {
				t.Fatal(err)
			}
			_, err := readCoreReference(root, schedulerLeaf)
			if err == nil {
				t.Fatal("replacement was followed")
			}
			got := digest(paths, nil, reads, root, leaves)
			want := referenceMarkerDigest(t, paths, leaf, err)
			if got != want {
				t.Fatal("refusal did not contribute unreadable marker")
			}
			write(t, outside, "guide.md", "external two")
			if digest(paths, nil, reads, root, leaves) != got {
				t.Fatal("external bytes affected digest")
			}
		})
	}
}

func TestCoreReferenceDigestReadLimit(t *testing.T) {
	root := t.TempDir()
	write(t, root, schedulerBody, "body")
	leaf := write(t, root, schedulerLeaf, "original")
	paths, reads := resolvePaths(root, root, filepath.Join(root, ".beads", "formulas"), []string{schedulerBody}, false)
	paths, leaves := withCoreReferences(root, paths, reads)
	if leaves[leaf] != schedulerLeaf {
		t.Fatal("leaf not discovered")
	}
	if err := os.WriteFile(leaf, bytes.Repeat([]byte("x"), maxDigestBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := readCoreReference(root, schedulerLeaf)
	if err == nil || !strings.Contains(err.Error(), "read cap") {
		t.Fatalf("expected cap refusal: %v", err)
	}
	got := digest(paths, nil, reads, root, leaves)
	if got != referenceMarkerDigest(t, paths, leaf, err) {
		t.Fatal("oversized leaf did not contribute unreadable marker")
	}
	if err := os.WriteFile(leaf, bytes.Repeat([]byte("x"), maxDigestBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if digest(paths, nil, reads, root, leaves) == got {
		t.Fatal("at-limit content treated as unreadable")
	}
}

func TestCoreReferencesFollowAbsolutePathsBelowCoreRoot(t *testing.T) {
	cfg := baseConfig(t)
	home := os.Getenv("HOME")
	core := CoreRoot(cfg)
	formulas := filepath.Join(home, ".beads", "formulas")
	persona := write(t, core, ".lotan/personas/mid-engineer.md", "persona v1")
	outside := write(t, t.TempDir(), "escape.md", "outside v1")
	if err := os.Symlink(outside, filepath.Join(core, ".lotan/personas/link.md")); err != nil {
		t.Fatal(err)
	}
	write(t, formulas, "lotan-research.formula.toml",
		"Read "+filepath.ToSlash(persona)+" and "+filepath.ToSlash(filepath.Join(core, ".lotan/personas/link.md"))+".\n")

	before := Resolve(cfg)
	if !slices.Contains(before.WorkerPaths, persona) {
		t.Fatalf("WorkerPaths = %v, want absolute core reference %s", before.WorkerPaths, persona)
	}
	write(t, core, ".lotan/personas/mid-engineer.md", "persona v2")
	after := Resolve(cfg)
	if after.Worker == before.Worker {
		t.Fatal("editing an absolute core reference below CoreRoot did not move the worker fingerprint")
	}
	write(t, filepath.Dir(outside), "escape.md", "outside v2")
	if Resolve(cfg).Worker != after.Worker {
		t.Fatal("editing a symlinked target outside CoreRoot moved the worker fingerprint")
	}
}

func referenceMarkerDigest(t *testing.T, paths []string, leaf string, readErr error) string {
	t.Helper()
	h := sha256.New()
	for _, path := range paths {
		h.Write([]byte(path))
		if path == leaf {
			_, _ = fmt.Fprintf(h, "<unreadable: %v>", readErr)
		} else {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			h.Write(data)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
