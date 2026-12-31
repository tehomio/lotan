package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#User-scope `lotan install` publishes supervisor skills for `agy`
func TestUserScopeInitPublishesSupervisorSkillWrappersForAgy(t *testing.T) {
	repo, home := initBare(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init --user exit %d: %s", code, errs)
	}
	skills := filepath.Join(home, ".gemini", "config", "plugins", "lotan", "skills")
	wrapper := filepath.Join(skills, "lotan-supervisor", "SKILL.md")
	body, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatalf("the lotan-supervisor wrapper is not published for agy: %v", err)
	}
	wantSkill := filepath.Join(home, ".lotan", "user-assets", ".lotan", "skills", "lotan-supervisor.md")
	if !strings.Contains(string(body), "`"+wantSkill+"`") {
		t.Errorf("wrapper does not point at the user-level skill %s:\n%s", wantSkill, body)
	}
	plugins, err := filepath.Glob(filepath.Join(skills, "lotan-supervisor-*", "SKILL.md"))
	if err != nil || len(plugins) == 0 {
		t.Fatalf("no lotan-supervisor-* plugin skill wrapper is published: %v %v", plugins, err)
	}
	if code, _ := runVerifyJSON(t, repo, true); code != exitOK {
		t.Fatalf("verify --user of a fresh install exit %d", code)
	}

	stray := filepath.Join(skills, "lotan-stray", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(stray), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("stray"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, p := runVerifyJSON(t, repo, true)
	if code != exitDrift || p.Counts.Unexpected == 0 {
		t.Fatalf("verify --user with a stray wrapper = %d, counts %+v; want drift with an Unexpected file", code, p.Counts)
	}
	if err := os.Remove(wrapper); err != nil {
		t.Fatal(err)
	}
	if code, p = runVerifyJSON(t, repo, true); code != exitDrift || p.Counts.Missing == 0 {
		t.Fatalf("verify --user with a removed wrapper = %d, counts %+v; want drift with a Missing file", code, p.Counts)
	}
}
