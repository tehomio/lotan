package update

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repo root containing go.mod")
		}
		dir = parent
	}
}

func writeFakeGH(t *testing.T, dir, body string) {
	t.Helper()
	path := filepath.Join(dir, "gh")
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+body), 0o755); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}
}

func TestReleasePruneVersionSelectionWithRCTags(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, ".config", "mise", "scripts", "release_prune.py")

	binDir := t.TempDir()
	releases := strings.Join([]string{
		"v0.19.0 false",
		"v0.19.1-nightly.20261221000000.aaaaaaa true",
		"v0.19.1-nightly.20261222000000.bbbbbbb true",
		"v0.20.0-rc.1.1111111 true",
		"v0.20.0-rc.2.2222222 true",
		"v0.20.0-rc.3.3333333 true",
		"v9.0.0-rc.1.9999999 false",
	}, "\n") + "\n"
	writeFakeGH(t, binDir, "cat <<'EOF'\n"+releases+"EOF\n")

	type pruneEntry struct {
		Version    string `json:"version"`
		ReleaseTag string `json:"release_tag"`
	}
	type prunePlan struct {
		Kind   string       `json:"kind"`
		Keep   []pruneEntry `json:"keep"`
		Remove []pruneEntry `json:"remove"`
	}

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "mise.toml"), nil, 0o644); err != nil {
		t.Fatalf("write empty mise.toml: %v", err)
	}

	runPrune := func(kind string) prunePlan {
		t.Helper()
		cmd := exec.Command("python3", script, "--line", "shachar", "--kind", kind, "--keep", "1", "--dry-run")
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"CI_REPO=tehomio/lotan",
			"GH_TOKEN=test-token",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("release_prune.py --kind %s failed: %v\n%s", kind, err, out)
		}
		var plan prunePlan
		if err := json.Unmarshal(out, &plan); err != nil {
			t.Fatalf("decode prune plan (%s): %v\n%s", kind, err, out)
		}
		return plan
	}

	nightlyPlan := runPrune("nightly")
	if len(nightlyPlan.Keep) != 1 || nightlyPlan.Keep[0].ReleaseTag != "v0.19.1-nightly.20261222000000.bbbbbbb" {
		t.Errorf("nightly keep = %+v; want only newest nightly", nightlyPlan.Keep)
	}
	if len(nightlyPlan.Remove) != 1 || nightlyPlan.Remove[0].ReleaseTag != "v0.19.1-nightly.20261221000000.aaaaaaa" {
		t.Errorf("nightly remove = %+v; want only older nightly (no rc/stable)", nightlyPlan.Remove)
	}

	rcPlan := runPrune("rc")
	if len(rcPlan.Keep) != 1 || rcPlan.Keep[0].ReleaseTag != "v0.20.0-rc.3.3333333" {
		t.Errorf("rc keep = %+v; want only newest prerelease rc", rcPlan.Keep)
	}
	if len(rcPlan.Remove) != 2 ||
		rcPlan.Remove[0].ReleaseTag != "v0.20.0-rc.1.1111111" ||
		rcPlan.Remove[1].ReleaseTag != "v0.20.0-rc.2.2222222" {
		t.Errorf("rc remove = %+v; want only older prerelease rcs", rcPlan.Remove)
	}
}

func TestLotanRCTagNextVersionIgnoresRCTags(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, ".config", "mise", "scripts", "lotan-rc-tag.sh")

	runCase := func(t *testing.T, refsLines []string, wantTagPrefix string) {
		t.Helper()
		tmp := t.TempDir()
		bare := filepath.Join(tmp, "remote.git")
		work := filepath.Join(tmp, "work")
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}

		gitRun := func(dir string, args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GIT_CONFIG_GLOBAL="+os.DevNull,
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}

		gitRun(tmp, "init", "--bare", bare)
		gitRun(work, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(work, "add", "README.md")
		gitRun(work, "commit", "-m", "initial")
		headSHA := gitRun(work, "rev-parse", "HEAD")
		sha7 := headSHA[:7]

		refsPayload := strings.Join(refsLines, "\n")
		if refsPayload != "" {
			refsPayload += "\n"
		}
		writeFakeGH(t, binDir, `
if [[ "$*" == *"commits/main"* ]]; then
  printf '%s\n' "`+headSHA+`"
  exit 0
fi
if [[ "$*" == *"git/matching-refs/tags/"* ]]; then
  cat <<'EOF'
`+refsPayload+`EOF
  exit 0
fi
echo "unexpected gh call: $*" >&2
exit 1
`)

		ghOut := filepath.Join(tmp, "github_output")
		cmd := exec.Command("bash", script)
		cmd.Dir = work
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"CI_REPO=tehomio/lotan",
			"GH_TOKEN=test-token",
			"RC_HEAD_SHA="+headSHA,
			"RC_REF=refs/heads/main",
			"RC_REMOTE_URL="+bare,
			"GITHUB_OUTPUT="+ghOut,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("lotan-rc-tag.sh failed: %v\n%s", err, out)
		}
		rawOut, err := os.ReadFile(ghOut)
		if err != nil {
			t.Fatalf("read GITHUB_OUTPUT: %v", err)
		}
		wantTag := wantTagPrefix + "." + sha7
		if !strings.Contains(string(rawOut), "tag="+wantTag+"\n") {
			t.Fatalf("GITHUB_OUTPUT =\n%s\nwant tag=%s", rawOut, wantTag)
		}
		pushed := gitRun(bare, "rev-parse", "refs/tags/"+wantTag)
		if pushed != headSHA {
			t.Errorf("bare remote refs/tags/%s = %s; want %s", wantTag, pushed, headSHA)
		}
	}

	const otherSHA = "0123456789abcdef0123456789abcdef01234567"

	t.Run("ignores_higher_rc_and_nightly_tags", func(t *testing.T) {
		runCase(t, []string{
			"refs/tags/v9.9.9-rc.5.ccccccc " + otherSHA,
			"refs/tags/v0.19.0 " + otherSHA,
			"refs/tags/v0.19.1-rc.1.aaaaaaa " + otherSHA,
			"refs/tags/v0.19.1-rc.2.bbbbbbb " + otherSHA,
			"refs/tags/v8.0.0-nightly.20261223000000.ddddddd " + otherSHA,
		}, "v0.19.1-rc.3")
	})

	t.Run("no_stable_tags_ignores_rc_tags", func(t *testing.T) {
		runCase(t, []string{
			"refs/tags/v9.9.9-rc.5.ccccccc " + otherSHA,
			"refs/tags/v1.0.0-rc.1.aaaaaaa " + otherSHA,
			"refs/tags/v2.5.0-rc.4.bbbbbbb " + otherSHA,
		}, "v0.0.1-rc.1")
	})
}
