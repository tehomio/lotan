package cli

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestRepoRegisterAliasAutostartAndUnregister(t *testing.T) {
	home := daemonHome(t)
	parent := t.TempDir()
	repo := gitRepoAt(t, parent, "lotan", "https://github.com/Acme/Lotan.git")
	other := gitRepoAt(t, parent, "other", "")

	reg := decodeJSON[repoEntryResult](t, mustRun(t, "repo", "register", repo, "--alias", "lot", "--autostart", "--json"))
	if reg.Schema != repoEntrySchema || reg.Repo.Root != repo || reg.Repo.OwnerRepo != "acme/lotan" ||
		reg.Repo.Basename != "lotan" || !slices.Equal(reg.Repo.Aliases, []string{"lot"}) || !reg.Repo.Autostart {
		t.Fatalf("register = %+v", reg)
	}
	if fi, err := os.Stat(home + "/.lotan/repos.json"); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("repos.json: %v, %v", fi, err)
	}

	// Aliases are globally unique; aliasing an unregistered checkout registers it.
	if code, _, errOut := runCapture(t, "repo", "alias", other, "lot"); code != exitError || !strings.Contains(errOut, repo) {
		t.Fatalf("duplicate alias = %d (stderr %q), want 2 naming %s", code, errOut, repo)
	}
	mustRun(t, "repo", "alias", other, "oth")
	mustRun(t, "repo", "autostart", "lot", "off")

	list := decodeJSON[repoListDocument](t, mustRun(t, "repo", "list", "--json"))
	if list.Schema != repoListSchema || len(list.Repos) != 2 {
		t.Fatalf("list = %+v", list)
	}
	for _, r := range list.Repos {
		if r.Running || r.ActiveDrains == nil || *r.ActiveDrains != 0 || r.Autostart {
			t.Errorf("row = %+v, want stopped, 0 drains, no autostart", r)
		}
	}

	mustRun(t, "repo", "unregister", "oth")
	list = decodeJSON[repoListDocument](t, mustRun(t, "repo", "list", "--json"))
	if len(list.Repos) != 1 || list.Repos[0].Root != repo {
		t.Fatalf("after unregister = %+v", list)
	}
	if code, _, _ := runCapture(t, "repo", "autostart", "lot", "maybe"); code != exitUsage {
		t.Fatalf("autostart maybe = %d, want 2", code)
	}
}
