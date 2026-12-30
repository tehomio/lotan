package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fakeHost is a Host whose PATH holds exactly the named binaries, with no
// environment and an unknown executable.
func fakeHost(goos string, present ...string) Host {
	have := map[string]bool{}
	for _, name := range present {
		have[name] = true
	}
	return Host{
		GOOS: goos,
		LookPath: func(name string) (string, error) {
			if have[name] {
				return "/fake/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
		Executable: func() (string, error) { return "", errors.New("no executable") },
		LookupEnv:  envOf(nil),
		ReadFile: func(name string) ([]byte, error) {
			if name == hostResolvConf {
				return []byte("nameserver 192.0.2.53\n"), nil
			}
			return nil, os.ErrNotExist
		},
	}
}

// fakeHome makes a home directory holding the named entries (a trailing "/"
// makes a directory).
func fakeHome(t *testing.T, entries ...string) string {
	t.Helper()
	home := t.TempDir()
	for _, e := range entries {
		p := filepath.Join(home, e)
		if e[len(e)-1] == '/' {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

// fakeGitRepo lays out a Git common dir with hooks, info, config and one
// linked worktree "wt1" whose gitfile points back into it. It returns the
// common dir and the linked worktree.
func fakeGitRepo(t *testing.T) (common, linked string) {
	t.Helper()
	root := t.TempDir()
	common = filepath.Join(root, "repo", ".git")
	linked = filepath.Join(root, "wt1")
	for _, d := range []string{"hooks", "info", "objects", "worktrees/wt1"} {
		if err := os.MkdirAll(filepath.Join(common, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(linked, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		filepath.Join(common, "config"):                              "[core]\n",
		filepath.Join(common, "worktrees", "wt1", "config.worktree"): "",
		filepath.Join(common, "worktrees", "wt1", "commondir"):       "../..\n",
		filepath.Join(linked, ".git"):                                "gitdir: " + filepath.Join(common, "worktrees", "wt1") + "\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return common, linked
}

// fakeAgyHome creates a home directory populated with both allowlisted and
// forbidden ~/.gemini entries plus ~/.pi entries.
func fakeAgyHome(t *testing.T) string {
	t.Helper()
	home := fakeHome(t,
		".gemini/antigravity-cli/antigravity-oauth-token-unified",
		".gemini/antigravity-cli/installation_id",
		".gemini/antigravity-cli/bin/helper",
		".gemini/antigravity-cli/builtin/prompt.txt",
		".gemini/antigravity-cli/conversations/c1.json",
		".gemini/antigravity-cli/brain/b1.md",
		".gemini/antigravity-cli/conversation_summaries.db",
		".gemini/antigravity-cli/history.jsonl",
		".gemini/antigravity-cli/mcp_oauth_tokens.json",
		".gemini/antigravity-cli/daemon/agy.sock",
		".gemini/antigravity-cli/persistent_terminals/t1",
		".gemini/antigravity-cli/log/app.log",
		".gemini/antigravity-cli/annotations/a1.json",
		".gemini/config/plugins/lotan/skills/lotan-build/SKILL.md",
		".gemini/config/config.json",
		".gemini/config/skills.json",
		".gemini/config/mcp_config.json",
		".pi/agent/auth.json",
		".pi/agent/sessions/s1.json",
		".lotan/server.token",
	)
	if err := os.WriteFile(
		filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token-unified"),
		[]byte("super-secret-oauth-token"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	return home
}
