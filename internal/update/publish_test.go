package update

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
)

// Repo-scope publishing is judged against REAL git (a temporary worktree,
// a bare remote) and a fake gh on PATH: what matters is what git leaves in the
// primary checkout and the remote, and which pull-request calls are made.

const fakePRURL = "https://github.test/o/r/pull/7"

// fakeGH puts a gh script on PATH that logs each call to <dir>/calls and
// answers auth status, pr list, pr create and pr merge. The files <dir>/auth
// and <dir>/merge, when present, hold the exit status of those subcommands.
func fakeGH(t *testing.T) string {
	t.Helper()
	bin, dir := t.TempDir(), t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
d='%s'
echo "$*" >> "$d/calls"
case "$1 $2" in
"auth status") exit "$(cat "$d/auth" 2>/dev/null || echo 0)" ;;
"pr list") cat "$d/prs" 2>/dev/null || echo '[]' ;;
"pr create") echo '[{"number":7,"url":"%s"}]' > "$d/prs"; echo '%s' ;;
"pr merge") exit "$(cat "$d/merge" 2>/dev/null || echo 0)" ;;
esac
`, dir, fakePRURL, fakePRURL)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// ghCalls is every fake gh call so far.
func ghCalls(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func ghSet(t *testing.T, dir, name, status string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(status), 0o644); err != nil {
		t.Fatal(err)
	}
}

func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
}

// gitIn runs git in dir with a pinned test identity and returns trimmed stdout.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	argv := append([]string{"git", "-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)
	res, err := process.Default.Run(argv, process.Options{})
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(res.Stdout)
}

// publishRepo is a checkout on main, pushed to a bare origin, with the repo
// scope installed and committed; when stale, one committed asset differs
// from the payload. It returns the checkout's target, the remote, and the
// stale asset's path (relative to the root) and payload content.
func publishRepo(t *testing.T, stale bool) (tg install.Target, remote, rel, want string) {
	t.Helper()
	requireGit(t)
	isolateHome(t)
	isolateState(t)
	base := t.TempDir()
	remote = filepath.Join(base, "origin.git")
	work := filepath.Join(base, "work")
	gitIn(t, base, "init", "--quiet", "--bare", "-b", "main", remote)
	gitIn(t, base, "init", "--quiet", "-b", "main", work)
	tg = install.Target{Scope: install.ScopeRepo, Root: work}
	entries := installPayload(t, tg)
	rel, want = entries[0].Path, string(entries[0].Content)
	if stale {
		if err := os.WriteFile(tg.Path(rel), []byte("stale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "--quiet", "-m", "install")
	gitIn(t, work, "remote", "add", "origin", remote)
	gitIn(t, work, "push", "--quiet", "-u", "origin", "main")
	return tg, remote, rel, want
}

// assertPristine fails unless the checkout is clean, still on main at head,
// and has no linked worktree left behind.
func assertPristine(t *testing.T, root, head string) {
	t.Helper()
	assertPristineFrom(t, root, head, "")
}

// assertPristineFrom is assertPristine for a checkout whose status was already
// status before the publish.
func assertPristineFrom(t *testing.T, root, head, status string) {
	t.Helper()
	if s := gitIn(t, root, "status", "--porcelain"); s != status {
		t.Fatalf("primary checkout dirtied:\n%s", s)
	}
	if b := gitIn(t, root, "symbolic-ref", "--short", "HEAD"); b != "main" {
		t.Fatalf("primary checkout switched to %s", b)
	}
	if h := gitIn(t, root, "rev-parse", "HEAD"); h != head {
		t.Fatalf("primary HEAD moved %s -> %s", head, h)
	}
	if wt := gitIn(t, root, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("temporary worktree left behind:\n%s", wt)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Repo-scoped `lotan update` publishes asset updates via temporary worktree PR
func TestPublishRepoAssetsOpensAndReusesPRWithoutTouchingCheckout(t *testing.T) {
	tg, remote, rel, want := publishRepo(t, true)
	gh := fakeGH(t)
	head := gitIn(t, tg.Root, "rev-parse", "HEAD")
	branch := "lotan/update-assets-1.3.0"

	for run := 1; run <= 2; run++ {
		res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if res.PRURL != fakePRURL || res.Branch != branch || !res.AutoMerge || res.Fallback != "" || res.Warning != "" {
			t.Fatalf("run %d: result %+v", run, res)
		}
		assertPristine(t, tg.Root, head)
		if got := readString(t, tg.Path(rel)); got != "stale\n" {
			t.Fatalf("run %d: primary asset rewritten: %q", run, got)
		}
		if got := gitIn(t, remote, "show", branch+":"+rel); got != strings.TrimSpace(want) {
			t.Fatalf("run %d: pushed %s holds %q", run, rel, got)
		}
		if got := recorded(t, tg); got != "1.3.0" {
			t.Fatalf("run %d: record %q", run, got)
		}
	}
	calls := ghCalls(t, gh)
	if n := countPrefix(calls, "pr create --base main --head "+branch); n != 1 {
		t.Fatalf("pr create ran %d times: %v", n, calls)
	}
	if n := countPrefix(calls, "pr merge 7 --auto --squash"); n != 2 {
		t.Fatalf("auto-merge requested %d times: %v", n, calls)
	}
}

func TestPublishRepoAssetsAutoMergeRefusedKeepsPROpen(t *testing.T) {
	tg, _, _, _ := publishRepo(t, true)
	gh := fakeGH(t)
	ghSet(t, gh, "merge", "1")
	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.PRURL != fakePRURL || res.AutoMerge || res.Fallback != "" || !strings.Contains(res.Warning, "auto-merge") {
		t.Fatalf("result %+v", res)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record %q", got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Repo-scoped `lotan update` publishes asset updates via temporary worktree PR
func TestPublishRepoAssetsNoOpWhenAssetsMatch(t *testing.T) {
	tg, remote, _, _ := publishRepo(t, false)
	gh := fakeGH(t)
	head := gitIn(t, tg.Root, "rev-parse", "HEAD")
	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Branch != "" || res.PRURL != "" || res.Fallback != "" || len(res.Reconcile.Written) != 0 {
		t.Fatalf("result %+v", res)
	}
	assertPristine(t, tg.Root, head)
	if refs := gitIn(t, remote, "for-each-ref", "refs/heads/lotan"); refs != "" {
		t.Fatalf("branch pushed: %s", refs)
	}
	if calls := ghCalls(t, gh); countPrefix(calls, "pr ") != 0 {
		t.Fatalf("gh pr calls: %v", calls)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record %q", got)
	}
}

func TestPublishRepoAssetsKeepsLocalBranchWhenUnpublishable(t *testing.T) {
	for name, cut := range map[string]func(t *testing.T, tg install.Target, gh string){
		"gh unauthenticated": func(t *testing.T, _ install.Target, gh string) { ghSet(t, gh, "auth", "1") },
		"offline": func(t *testing.T, tg install.Target, _ string) {
			gitIn(t, tg.Root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			tg, remote, rel, want := publishRepo(t, true)
			gh := fakeGH(t)
			cut(t, tg, gh)
			head := gitIn(t, tg.Root, "rev-parse", "HEAD")
			branch := "lotan/update-assets-1.3.0"
			res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Fallback != FallbackLocalBranch || res.PRURL != "" || res.Branch != branch ||
				!strings.Contains(res.Warning, "push origin "+branch) || !strings.Contains(res.Warning, "gh pr create") {
				t.Fatalf("result %+v", res)
			}
			assertPristine(t, tg.Root, head)
			if got := gitIn(t, tg.Root, "show", branch+":"+rel); got != strings.TrimSpace(want) {
				t.Fatalf("local branch holds %q", got)
			}
			if refs := gitIn(t, remote, "for-each-ref", "refs/heads/lotan"); refs != "" {
				t.Fatalf("branch pushed: %s", refs)
			}
			if calls := ghCalls(t, gh); countPrefix(calls, "pr ") != 0 {
				t.Fatalf("gh pr calls: %v", calls)
			}
			if got := recorded(t, tg); got != "" {
				t.Fatalf("unpublished update recorded %q", got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Repo-scoped `lotan update` publishes asset updates via temporary worktree PR
func TestPublishRepoAssetsReconcilesNonGitRootInPlace(t *testing.T) {
	isolateHome(t)
	isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	entries := installPayload(t, tg)
	p := tg.Path(entries[0].Path)
	if err := os.WriteFile(p, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Fallback != FallbackInPlaceNonGit || res.PRURL != "" || readString(t, p) != string(entries[0].Content) {
		t.Fatalf("result %+v", res)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record %q", got)
	}
}

func TestPublishRepoAssetsCommitsRetiredLegacyPersonas(t *testing.T) {
	tg, remote, _, _ := publishRepo(t, false)
	gh := fakeGH(t)
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	var legacy string
	for _, e := range entries {
		if legacy = adapters.LegacyPiPersonaPath(e); legacy != "" {
			break
		}
	}
	if legacy == "" {
		t.Skip("payload has no generated persona with a legacy Pi path")
	}
	writeAt(t, tg, archive.Entry{Path: legacy, Content: []byte(adapters.GeneratedMarker + "\nold\n")})
	gitIn(t, tg.Root, "add", "-A")
	gitIn(t, tg.Root, "commit", "--quiet", "-m", "legacy persona")
	gitIn(t, tg.Root, "push", "--quiet", "origin", "main")
	head := gitIn(t, tg.Root, "rev-parse", "HEAD")

	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	branch := "lotan/update-assets-1.3.0"
	if res.PRURL != fakePRURL || res.Branch != branch || !slices.Contains(res.Reconcile.Retired, legacy) {
		t.Fatalf("result %+v", res)
	}
	assertPristine(t, tg.Root, head)
	if got := gitIn(t, remote, "ls-tree", "--name-only", branch, "--", legacy); got != "" {
		t.Fatalf("retired %s still on the published branch", legacy)
	}
	if calls := ghCalls(t, gh); countPrefix(calls, "pr create") != 1 {
		t.Fatalf("gh calls: %v", calls)
	}
}

// A tracked legacy .lotan/agy-agents agent is retired on the published branch
// only; the primary checkout keeps the tracked file.
func TestPublishRepoAssetsRetiresTrackedLegacyAgyAgentOnBranchOnly(t *testing.T) {
	tg, remote, _, _ := publishRepo(t, false)
	fakeGH(t)
	const legacy = ".lotan/agy-agents/agy-mid-engineer.md"
	writeAt(t, tg, archive.Entry{Path: legacy, Content: []byte(adapters.GeneratedMarker + "\nold\n")})
	gitIn(t, tg.Root, "add", "-A")
	gitIn(t, tg.Root, "commit", "--quiet", "-m", "legacy agy agent")
	gitIn(t, tg.Root, "push", "--quiet", "origin", "main")
	head := gitIn(t, tg.Root, "rev-parse", "HEAD")

	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Reconcile.Retired, []string{legacy}) {
		t.Fatalf("retired %v, want %s", res.Reconcile.Retired, legacy)
	}
	assertPristine(t, tg.Root, head)
	if _, err := os.Stat(tg.Path(legacy)); err != nil {
		t.Fatalf("tracked legacy agent touched in the primary checkout: %v", err)
	}
	if got := gitIn(t, remote, "ls-tree", "--name-only", res.Branch, "--", legacy); got != "" {
		t.Fatalf("retired %s still on the published branch", legacy)
	}
}

// In a split install (gitignored .lotan/) the legacy agent is a local copy and
// is retired in place, with nothing committed.
func TestPublishRepoAssetsRetiresGitignoredLegacyAgyAgentInPlace(t *testing.T) {
	requireGit(t)
	isolateHome(t)
	isolateState(t)
	base := t.TempDir()
	remote, work := filepath.Join(base, "origin.git"), filepath.Join(base, "work")
	gitIn(t, base, "init", "--quiet", "--bare", "-b", "main", remote)
	gitIn(t, base, "init", "--quiet", "-b", "main", work)
	tg := install.Target{Scope: install.ScopeRepo, Root: work}
	installPayload(t, tg)
	const legacy = ".lotan/agy-agents/agy-mid-engineer.md"
	writeAt(t, tg, archive.Entry{Path: legacy, Content: []byte(adapters.GeneratedMarker + "\nold\n")})
	if err := os.WriteFile(filepath.Join(work, ".gitignore"), []byte(".lotan/\n.beads/formulas/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "--quiet", "-m", "install adapters")
	gitIn(t, work, "remote", "add", "origin", remote)
	gitIn(t, work, "push", "--quiet", "-u", "origin", "main")
	head := gitIn(t, work, "rev-parse", "HEAD")
	fakeGH(t)

	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Reconcile.Retired, []string{legacy}) {
		t.Fatalf("retired %v, want %s", res.Reconcile.Retired, legacy)
	}
	assertPristine(t, work, head)
	if _, err := os.Lstat(tg.Path(legacy)); !os.IsNotExist(err) {
		t.Fatalf("gitignored legacy agent still present: %v", err)
	}
}

func TestPublishRepoAssetsLeavesTrackedCheckoutAloneWithoutBaseInstall(t *testing.T) {
	requireGit(t)
	isolateHome(t)
	isolateState(t)
	base := t.TempDir()
	remote, work := filepath.Join(base, "origin.git"), filepath.Join(base, "work")
	gitIn(t, base, "init", "--quiet", "--bare", "-b", "main", remote)
	gitIn(t, base, "init", "--quiet", "-b", "main", work)
	gitIn(t, work, "commit", "--quiet", "--allow-empty", "-m", "root")
	gitIn(t, work, "remote", "add", "origin", remote)
	gitIn(t, work, "push", "--quiet", "-u", "origin", "main")
	gitIn(t, work, "switch", "--quiet", "-c", "feature")
	tg := install.Target{Scope: install.ScopeRepo, Root: work}
	entries := installPayload(t, tg)
	rel := entries[0].Path
	if err := os.WriteFile(tg.Path(rel), []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "--quiet", "-m", "install")
	head := gitIn(t, work, "rev-parse", "HEAD")
	fakeGH(t)

	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Fallback != FallbackNotPublished || res.Published() || res.Warning == "" || res.Branch != "" {
		t.Fatalf("result %+v", res)
	}
	if _, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0", BaseRef: "origin/missing"}); err == nil {
		t.Fatal("unresolvable explicit base ref: no error")
	}
	if s := gitIn(t, work, "status", "--porcelain"); s != "" {
		t.Fatalf("primary checkout dirtied:\n%s", s)
	}
	if h := gitIn(t, work, "rev-parse", "HEAD"); h != head || readString(t, tg.Path(rel)) != "stale\n" {
		t.Fatalf("primary checkout modified (HEAD %s)", h)
	}
	if got := recorded(t, tg); got != "" {
		t.Fatalf("unpublished update recorded %q", got)
	}
}

// A consumer repo that gitignores its payload roots (.lotan/, the core
// formulas) but tracks the rendered adapters: the base ref carries only the
// adapters, yet it holds an install. The stale tracked adapter is published
// as a pull request, never written in the primary checkout, and the ignored
// payload is reconciled in place, never committed: a stale file is
// refreshed, a missing one (a fresh clone, `git clean -fdx`) written, and a
// symlinked .lotan refused rather than written through.
func TestPublishRepoAssetsSplitsGitignoredPayloadFromTrackedAdapters(t *testing.T) {
	for _, local := range []string{"stale", "absent", "symlinked"} {
		t.Run(local, func(t *testing.T) { testPublishSplitInstall(t, local) })
	}
}

func testPublishSplitInstall(t *testing.T, localState string) {
	requireGit(t)
	isolateHome(t)
	isolateState(t)
	base := t.TempDir()
	remote, work := filepath.Join(base, "origin.git"), filepath.Join(base, "work")
	gitIn(t, base, "init", "--quiet", "--bare", "-b", "main", remote)
	gitIn(t, base, "init", "--quiet", "-b", "main", work)
	tg := install.Target{Scope: install.ScopeRepo, Root: work}
	installPayload(t, tg)
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	var adapter, local archive.Entry
	for _, e := range entries {
		switch {
		case adapter.Path == "" && strings.HasPrefix(e.Path, ".agents/") && strings.Contains(string(e.Content), adapters.GeneratedMarker):
			adapter = e
		case local.Path == "" && strings.HasPrefix(e.Path, ".lotan/"):
			local = e
		}
	}
	if adapter.Path == "" || local.Path == "" {
		t.Fatalf("payload lacks a rendered adapter (%q) or a .lotan file (%q)", adapter.Path, local.Path)
	}
	staleAdapter := string(adapter.Content) + "stale\n"
	writeAt(t, tg, archive.Entry{Path: adapter.Path, Content: []byte(staleAdapter)})
	writeAt(t, tg, archive.Entry{Path: local.Path, Content: []byte("stale\n")})
	if err := os.WriteFile(filepath.Join(work, ".gitignore"), []byte(".lotan/\n.beads/formulas/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "--quiet", "-m", "install adapters")
	gitIn(t, work, "remote", "add", "origin", remote)
	gitIn(t, work, "push", "--quiet", "-u", "origin", "main")
	head := gitIn(t, work, "rev-parse", "HEAD")
	outside := filepath.Join(base, "shared-lotan")
	switch localState {
	case "absent":
		gitIn(t, work, "clean", "--quiet", "-fdx")
		if _, err := os.Lstat(tg.Path(".lotan")); !os.IsNotExist(err) {
			t.Fatalf("git clean left .lotan: %v", err)
		}
	case "symlinked":
		if err := os.Rename(tg.Path(".lotan"), outside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, tg.Path(".lotan")); err != nil {
			t.Fatal(err)
		}
	}
	// .lotan/ matches no symlink, so a symlinked .lotan shows as untracked.
	status := gitIn(t, work, "status", "--porcelain")
	gh := fakeGH(t)

	res, err := PublishRepoAssets(PublishRequest{Target: tg, Version: "1.3.0"})
	if err != nil {
		t.Fatal(err)
	}
	branch := "lotan/update-assets-1.3.0"
	if res.PRURL != fakePRURL || res.Branch != branch || !res.AutoMerge || res.Fallback != "" || res.Warning != "" {
		t.Fatalf("result %+v", res)
	}
	assertPristineFrom(t, work, head, status)
	if got := readString(t, tg.Path(adapter.Path)); got != staleAdapter {
		t.Fatalf("tracked adapter rewritten in the primary checkout: %q", got)
	}
	if localState == "symlinked" {
		if got := readString(t, filepath.Join(outside, filepath.FromSlash(strings.TrimPrefix(local.Path, ".lotan/")))); got != "stale\n" {
			t.Fatalf("%s written through the .lotan symlink: %q", local.Path, got)
		}
		if !slices.ContainsFunc(res.Reconcile.Refused, func(r install.Refusal) bool { return r.Path == local.Path }) {
			t.Fatalf("%s behind the .lotan symlink not refused: %+v", local.Path, res.Reconcile.Refused)
		}
	} else if got := readString(t, tg.Path(local.Path)); got != string(local.Content) {
		t.Fatalf("ignored %s not reconciled in place: %q", local.Path, got)
	}
	if got := gitIn(t, remote, "show", branch+":"+adapter.Path); got != strings.TrimSpace(string(adapter.Content)) {
		t.Fatalf("pushed %s holds %q", adapter.Path, got)
	}
	if got := gitIn(t, remote, "ls-tree", "-r", "--name-only", branch, "--", ".lotan", ".beads"); got != "" {
		t.Fatalf("ignored paths committed:\n%s", got)
	}
	if calls := ghCalls(t, gh); countPrefix(calls, "pr create --base main --head "+branch) != 1 {
		t.Fatalf("gh calls: %v", calls)
	}
	// A refusal is surfaced, not fatal: the release is recorded regardless.
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record %q", got)
	}
}
