package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func scratchRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, r := range archive.Roots {
		p := filepath.Join(root, filepath.FromSlash(r))
		if strings.HasSuffix(r, ".toml") {
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("k = 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "lotan-x.md"), []byte("x "+r), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range archive.HarnessBundles {
		for _, name := range b.Required {
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(b.Dir), name), []byte("bundle "+name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

func TestGenerateWritesTheArchiveOfTheRepoTree(t *testing.T) {
	repo := scratchRepo(t)
	out := filepath.Join(t.TempDir(), "payload.tar.gz")
	n, size, err := generate(repo, out)
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if size != len(first) {
		t.Fatalf("reported %d bytes, wrote %d", size, len(first))
	}
	want, err := archive.Collect(repo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := archive.Read(first)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(want) || !reflect.DeepEqual(got, want) {
		t.Fatalf("decompressed entries differ from Collect: got %v want %v", got, want)
	}
	if _, _, err := generate(repo, out); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(out)
	if !bytes.Equal(first, second) {
		t.Fatal("second run is not byte-identical")
	}
	assertOnlyArtifact(t, out)
}

// assertOnlyArtifact fails when anything but out sits in out's directory: the
// temp file generate writes through must not be left behind.
func assertOnlyArtifact(t *testing.T, out string) {
	t.Helper()
	ents, err := os.ReadDir(filepath.Dir(out))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.Name() != filepath.Base(out) {
			t.Fatalf("stray file left beside the artifact: %s", e.Name())
		}
	}
}

// tevel-jeb8i: the temp file is unpredictable and exclusively created, so a
// pre-planted out+".tmp" (e.g. a symlink to a file elsewhere) is neither
// written through nor reused.
func TestGenerateDoesNotWriteThroughAPredictableTempName(t *testing.T) {
	repo := scratchRepo(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "payload.tar.gz")
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, out+".tmp"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := generate(repo, out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("generate wrote through the planted %s.tmp symlink", out)
	}
	info, err := os.Lstat(out)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
		t.Fatalf("artifact must be a regular 0644 file, got %v %v", info, err)
	}
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#The harness adapter bundle is generated at build time
func TestGenerateFailsOnAMissingRoot(t *testing.T) {
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	if _, _, err := generate(t.TempDir(), out); err == nil {
		t.Fatal("want an error for an empty repo")
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("artifact written despite error")
	}
}

func TestCheckMatchesWithoutWriting(t *testing.T) {
	repo := scratchRepo(t)
	out := filepath.Join(t.TempDir(), "payload.tar.gz")
	if _, _, err := generate(repo, out); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := check(repo, out); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("check modified archive")
	}
	assertOnlyArtifact(t, out)
}

func TestCheckRejectsDifferencesAndCorruptArchive(t *testing.T) {
	for _, mode := range []string{"missing", "additional", "changed", "corrupt", "corrupt-checksum"} {
		t.Run(mode, func(t *testing.T) {
			repo := scratchRepo(t)
			out := filepath.Join(t.TempDir(), "payload.tar.gz")
			entries, err := archive.Collect(repo)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "missing":
				entries = entries[1:]
			case "additional":
				entries = append(entries, archive.Entry{Path: ".lotan/scripts/shachar-extra.md", Content: []byte("extra")})
			case "changed":
				entries[0].Content = []byte("different")
			}
			var b []byte
			if mode == "corrupt" {
				b = []byte("not a gzip")
			} else {
				b, err = archive.Build(entries)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "corrupt-checksum" {
				b[len(b)-8] ^= 0xff
			}
			if err := os.WriteFile(out, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := check(repo, out); err == nil {
				t.Fatal("check accepted differing archive")
			}
			got, err := os.ReadFile(out)
			if err != nil || !bytes.Equal(got, b) {
				t.Fatal("check changed archive")
			}
		})
	}
}

func TestGenerateExcludesPrivateCandidateEvidence(t *testing.T) {
	repo := scratchRepo(t)
	out := filepath.Join(t.TempDir(), "payload.tar.gz")
	if _, _, err := generate(repo, out); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(repo, ".git", "payload-private")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "gate.log"), []byte("private evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := generate(repo, out); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("private evidence changed payload")
	}
}

// breakBundle removes (or empties) one required file of harness's bundle in repo.
func breakBundle(t *testing.T, repo string, b archive.RuntimeBundle, name string, empty bool) {
	t.Helper()
	p := filepath.Join(repo, filepath.FromSlash(b.Dir), name)
	if empty {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateAndCheckRefuseAnIncompleteHarnessBundle(t *testing.T) {
	for _, b := range archive.HarnessBundles {
		for _, name := range b.Required {
			for _, empty := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/empty=%v", b.Harness, name, empty), func(t *testing.T) {
					repo := scratchRepo(t)
					out := filepath.Join(t.TempDir(), "payload.tar.gz")
					if _, _, err := generate(repo, out); err != nil {
						t.Fatalf("complete bundle refused: %v", err)
					}
					if err := check(repo, out); err != nil {
						t.Fatalf("complete bundle check refused: %v", err)
					}
					breakBundle(t, repo, b, name, empty)
					want := b.Harness + " runtime bundle: " + b.Dir + "/" + name
					// generate refuses the incomplete tree and writes nothing.
					fresh := filepath.Join(t.TempDir(), "payload.tar.gz")
					if _, _, err := generate(repo, fresh); err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("generate error = %v, want it to name %q", err, want)
					}
					if _, err := os.Stat(fresh); err == nil {
						t.Fatal("artifact written for an incomplete bundle")
					}
					// check refuses the incomplete tree even against an archive built from it.
					entries, err := archive.Collect(repo)
					if err != nil {
						t.Fatal(err)
					}
					incomplete, err := archive.Build(entries)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(out, incomplete, 0o644); err != nil {
						t.Fatal(err)
					}
					if err := check(repo, out); err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("check error = %v, want it to name %q", err, want)
					}
					// check refuses an incomplete archive even when the tree is complete.
					if err := check(scratchRepo(t), out); err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("check of an incomplete archive error = %v, want it to name %q", err, want)
					}
				})
			}
		}
	}
}
