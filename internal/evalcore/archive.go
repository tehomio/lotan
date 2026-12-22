package evalcore

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// materializeArchive seeds s.work from the fixture's commit: the tree of
// Ref streamed out of git archive and extracted locally (no absolute or
// ".." entry, no symlink resolving outside work), StripPaths removed, the
// Overlays and the spec's Fixtures copied in, and the result committed as
// the single commit HEAD of a fresh repository. So git diff HEAD works in a
// trial while the host's objects, history, refs and remotes are absent, and
// teardown is just removing the scratch directory.
func materializeArchive(s scratch, spec TrialSpec) error {
	wt := spec.Worktree
	if err := extractArchive(wt.RepoRoot, wt.Ref, s.work); err != nil {
		return err
	}
	for _, p := range wt.StripPaths {
		if err := stripPath(s.work, p); err != nil {
			return err
		}
	}
	if err := copyFixtures(s.work, wt.Overlays); err != nil {
		return err
	}
	if err := copyFixtures(s.work, spec.Fixtures); err != nil {
		return err
	}
	ident := []string{"-c", "user.name=bench", "-c", "user.email=bench@local", "-c", "commit.gpgsign=false"}
	for _, step := range []struct {
		name string
		args []string
	}{
		{"init", []string{"-c", "init.templateDir=", "init", "-q", "-b", "bench"}},
		{"add", append(append([]string(nil), ident...), "add", "-A", "-f")},
		{"commit", append(append([]string(nil), ident...), "commit", "-q", "--no-verify", "--allow-empty", "-m", "fixture")},
	} {
		if out, err := git(s.work, step.args...); err != nil {
			return fmt.Errorf("git %s in the trial checkout: %w: %s", step.name, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// extractArchive extracts the tree of ref in repo into the existing
// directory work.
func extractArchive(repo, ref, work string) error {
	cmd := gitCmd(repo, "archive", "--format=tar", ref)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	xerr := extractTar(stdout, work)
	_, _ = io.Copy(io.Discard, stdout) // let git finish before Wait
	werr := cmd.Wait()
	if werr != nil {
		return fmt.Errorf("git archive %s: %w: %s", ref, werr, strings.TrimSpace(stderr.String()))
	}
	return xerr
}

// extractTar writes a tar stream's directories and regular files under
// work, then its symlinks, refusing any entry that is not local to work and
// any symlink that leads out of it. Every write goes through an os.Root on
// work, so nothing is ever written through a symlink out of it. Before a
// symlink is created its parent and its target must resolve, hop by hop
// through the links already extracted, inside work; once all exist each is
// resolved again, so a later link cannot turn an earlier one into an escape.
// A component that does not exist counts lexically, so a dangling link that
// would only lead out once its target appears is refused too.
func extractTar(r io.Reader, work string) error {
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	type link struct{ rel, target string }
	var links []link
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader || h.Typeflag == tar.TypeXHeader {
			continue
		}
		rel := filepath.FromSlash(strings.TrimSuffix(h.Name, "/"))
		if !filepath.IsLocal(rel) {
			return Refusef("worktree: archive entry %q is not local to the checkout", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
				return err
			}
			f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fs.FileMode(h.Mode)&0o700|0o600)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(f, tr)
			if err := errors.Join(cerr, f.Close()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			links = append(links, link{rel, h.Linkname})
		default:
			return Refusef("worktree: archive entry %q has unsupported type %q", h.Name, h.Typeflag)
		}
	}
	for _, l := range links {
		parent, ok := resolveWithin(work, filepath.Dir(l.rel))
		if !ok || filepath.IsAbs(l.target) {
			return Refusef("worktree: symlink %s escapes the checkout", filepath.ToSlash(l.rel))
		}
		hops := 0
		if _, ok := walkWithin(work, parent, l.target, &hops); !ok {
			return Refusef("worktree: symlink %s escapes the checkout", filepath.ToSlash(l.rel))
		}
		if err := root.MkdirAll(parent, 0o700); err != nil {
			return err
		}
		if err := root.Symlink(l.target, filepath.Join(parent, filepath.Base(l.rel))); err != nil {
			return err
		}
	}
	for _, l := range links {
		if _, ok := resolveWithin(work, l.rel); !ok {
			return Refusef("worktree: symlink %s escapes the checkout", filepath.ToSlash(l.rel))
		}
	}
	return nil
}

// maxLinkHops bounds the symlinks followed resolving one path, as the
// kernel's own limit does.
const maxLinkHops = 40

// resolveWithin resolves rel, relative to the symlink-free directory work,
// one component at a time, following each symlink (relative ones only) with
// at most maxLinkHops hops, and returns the result relative to work. It
// reports false as soon as any step leaves work. A component that does not
// exist (or is not a symlink) is taken lexically. rel is never cleaned
// first: "a/.." climbs from wherever a leads.
func resolveWithin(work, rel string) (string, bool) {
	hops := 0
	return walkWithin(work, ".", rel, &hops)
}

func walkWithin(work, cur, rel string, hops *int) (string, bool) {
	for c := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		switch c {
		case "", ".":
		case "..":
			if cur == "." {
				return "", false
			}
			cur = filepath.Dir(cur)
		default:
			next := filepath.Join(cur, c)
			info, err := os.Lstat(filepath.Join(work, next))
			if err != nil || info.Mode()&fs.ModeSymlink == 0 {
				cur = next
				continue
			}
			if *hops++; *hops > maxLinkHops {
				return "", false
			}
			target, err := os.Readlink(filepath.Join(work, next))
			if err != nil || filepath.IsAbs(target) {
				return "", false
			}
			var ok bool
			if cur, ok = walkWithin(work, cur, target, hops); !ok {
				return "", false
			}
		}
	}
	return cur, true
}

// validateWorktree refuses a worktree fixture that cannot be checked out
// safely, before any scratch directory exists.
func validateWorktree(wt *WorktreeFixture) error {
	if wt == nil {
		return nil
	}
	if wt.RepoRoot == "" {
		return Refusef("worktree: empty repository root")
	}
	if wt.Ref == "" || strings.HasPrefix(wt.Ref, "-") {
		return Refusef("worktree: malformed ref %q", wt.Ref)
	}
	for _, p := range wt.StripPaths {
		if _, err := cleanStripPath(p); err != nil {
			return err
		}
	}
	return nil
}

// cleanStripPath is p as a clean relative path strictly inside the worktree.
func cleanStripPath(p string) (string, error) {
	c := filepath.Clean(filepath.FromSlash(p))
	if p == "" || filepath.IsAbs(c) || strings.HasPrefix(p, "/") || c == "." || c == ".." ||
		strings.HasPrefix(c, ".."+string(filepath.Separator)) {
		return "", Refusef("worktree: strip path %q is not strictly inside the worktree", p)
	}
	return c, nil
}

// stripPath removes p inside work, refusing one whose parent resolves
// (through a symlink) outside work. A path that does not exist is a no-op.
func stripPath(work, p string) error {
	c, err := cleanStripPath(p)
	if err != nil {
		return err
	}
	target := filepath.Join(work, c)
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !within(parent, work) {
		return Refusef("worktree: strip path %q escapes the worktree", p)
	}
	return os.RemoveAll(filepath.Join(parent, filepath.Base(target)))
}

// git runs git in repo with hooks disabled and without inherited GIT_*
// variables (a hook's GIT_DIR would otherwise redirect it).
func git(repo string, args ...string) ([]byte, error) {
	return gitCmd(repo, args...).CombinedOutput()
}

func gitCmd(repo string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}
