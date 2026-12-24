package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

const (
	lifecycleCorePath = ".lotan/adapters/lifecycle.toml"
	overlayManifest   = "overlay.toml"
)

func overlayGit(t *testing.T, repo string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestOverlayGlobalFormulaInstallsToHomeAndPerRepoFormulaRefused(t *testing.T) {
	repo, home := verifyEnv(t)
	overlayGit(t, repo, "init", "-q")
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	writePrivate := func(root, rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Global overlay formula lands in ~/.beads/formulas.
	writePrivate(layout.UserLayerDir, overlayManifest, "[formulas.global-job]\n")
	writePrivate(layout.UserLayerDir, "formulas/global-job.formula.toml", "formula = 'global'\n")
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init with global formula %d: %s", c, e)
	}
	formulaDst := filepath.Join(home, ".beads", "formulas", "global-job.formula.toml")
	if body, err := os.ReadFile(formulaDst); err != nil || !strings.Contains(string(body), "formula = 'global'") {
		t.Fatalf("global formula at %s = %q (%v)", formulaDst, body, err)
	}
	// Per-repository overlay formula is refused by init and reported by verify.
	writePrivate(layout.RepoLayerDir, overlayManifest, "[formulas.repo-job]\n")
	writePrivate(layout.RepoLayerDir, "formulas/repo-job.formula.toml", "formula = 'repo'\n")
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c == exitOK || !strings.Contains(e, "per-repository overlay formula") {
		t.Fatalf("init with per-repo formula = %d %q, want refusal", c, e)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "verify")
	var doc verifyPayload
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != exitDrift || errs != "" {
		t.Fatalf("verify = %d stderr=%q err=%v out=%s", code, errs, err, out)
	}
	found := false
	for _, f := range doc.Findings {
		if f.Check == "overlay" && strings.Contains(f.Detail, "per-repository overlay formula") {
			found = true
		}
	}
	if !found {
		t.Errorf("verify findings = %+v, want per-repository overlay formula refusal", doc.Findings)
	}
}

func TestOverlayRefusalsAgreeBeforeInstallWrites(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"cross-kind", map[string]string{
			overlayManifest:        "[skills.coexist]\n[workflows.coexist]\n",
			"skills/coexist.md":    "skill",
			"workflows/coexist.md": "workflow",
		}, `destination ".agents/skills/coexist/SKILL.md" already reserved`},
		{"core shadow", map[string]string{
			overlayManifest:            "[workflows.lotan-build]\n",
			"workflows/lotan-build.md": "workflow",
		}, `already reserved by "core"`},
		{"unknown tier", map[string]string{
			overlayManifest:     "[personas.local]\nrole = 'review'\ntier = 'never-defined'\n",
			"personas/local.md": "persona",
		}, `persona "local" names unknown tier "never-defined"`},
		{"no tier", map[string]string{
			overlayManifest:     "[personas.local]\nrole = 'review'\n",
			"personas/local.md": "persona",
		}, `persona "local" must name a tier`},
		{"missing asset", map[string]string{
			overlayManifest: "[skills.absent]\n",
		}, `manifest entry has no asset file`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			userOverlay := config.UserLayout(home).UserLayerDir
			for p, content := range tc.files {
				writeStatusTiersFile(t, userOverlay, p, content)
			}
			ic, _, ie := runCapture(t, "--repo", repo, "init", "--yes")
			detail := strings.TrimSuffix(strings.TrimPrefix(ie, "lotan: init: "), "\n")
			if ic == exitOK || !strings.Contains(detail, tc.want) {
				t.Fatalf("init = %d %q; want refusal %s", ic, ie, tc.want)
			}
			assertVerifyFindings(t, repo, verifyFinding{Check: "overlay", Detail: detail})
			if _, err := os.Lstat(filepath.Join(config.UserLayout(home).UserCoreRoot, ".lotan/adapters/tiers.toml")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("refusal wrote payload files: %v", err)
			}
		})
	}
}

func assertVerifyFindings(t *testing.T, repo string, want ...verifyFinding) verifyPayload {
	t.Helper()
	code, text, errs := runCapture(t, "--repo", repo, "verify")
	if code != exitDrift || errs != "" {
		t.Fatalf("verify = %d stderr=%q stdout=%q", code, errs, text)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "verify")
	var doc verifyPayload
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != exitDrift || errs != "" || doc.OK || len(doc.Findings) != len(want) {
		t.Fatalf("verify --json = %d stderr=%q decode=%v ok=%v findings=%+v, want %+v", code, errs, err, doc.OK, doc.Findings, want)
	}
	for i, expected := range want {
		got := doc.Findings[i]
		if got.Check != expected.Check || !strings.Contains(got.Detail, expected.Detail) || !strings.Contains(text, "refused ["+got.Check+"]: "+got.Detail) {
			t.Errorf("finding %d = %+v, want %+v in JSON and text (stdout=%q)", i, got, expected, text)
		}
		if got.Check == "overlay" && (len(doc.Assets) != 0 || !strings.Contains(text, "asset checks skipped")) {
			t.Error("asset checks ran without a valid expected render")
		}
	}
	return doc
}
