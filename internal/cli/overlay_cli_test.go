package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/update"
)

const (
	lifecycleCorePath    = ".lotan/adapters/lifecycle.toml"
	overlayManifest      = ".agents/overlay/overlay.toml"
	overlayFormulaSrc    = ".agents/overlay/formulas/local-job.formula.toml"
	overlayFormulaDst    = ".beads/formulas/local-job.formula.toml"
	overlayFormulaHeader = "# lotan-overlay-source: " + overlayFormulaSrc + "\n"
)

func overlayGit(t *testing.T, repo string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestOverlayInstallUpdateAndVerifyFormulaProvenance(t *testing.T) {
	repo, home := verifyEnv(t)
	overlayGit(t, repo, "init", "-q")
	const workflowOnly = "[workflows.local-flow]\n"
	writeStatusTiersFile(t, repo, overlayManifest, workflowOnly+"[formulas.local-job]\n")
	writeStatusTiersFile(t, repo, ".agents/overlay/workflows/local-flow.md", "# Local workflow\n")
	const first = "formula = 'first'\n"
	const next = "formula = 'next'\n"
	writeStatusTiersFile(t, repo, overlayFormulaSrc, first)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d: %s", c, e)
	}
	read := func(rel string) string {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(repo, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	if got := read(overlayFormulaDst); got != overlayFormulaHeader+first {
		t.Fatalf("installed formula = %q", got)
	}
	const workflowDst = ".agents/skills/local-flow/SKILL.md"
	if got := read(workflowDst); !strings.Contains(got, "Read `.agents/overlay/workflows/local-flow.md`") {
		t.Fatalf("workflow did not render as an adapter: %s", got)
	}
	if _, err := os.Lstat(filepath.Join(home, workflowDst)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("repo install wrote user-scope workflow: %v", err)
	}
	assertFormula := func(want string) {
		t.Helper()
		_, doc := runVerifyJSON(t, repo, false)
		for _, a := range doc.Assets {
			if a.Path == overlayFormulaDst {
				if a.State != want {
					t.Fatalf("verify formula = %+v, want %s", a, want)
				}
				return
			}
		}
		t.Fatalf("verify did not judge %s", overlayFormulaDst)
	}
	assertFormula("matches")
	overlayGit(t, repo, "add", "--", overlayFormulaDst)
	assertFormula("unexpected") // Even its exact bytes cannot exempt a tracked path.
	overlayGit(t, repo, "rm", "--cached", "--", overlayFormulaDst)
	writeStatusTiersFile(t, repo, overlayFormulaSrc, next)
	assertFormula("modified") // The marker alone does not exempt stale bytes.
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if d := updateDecodeAssets(t, out); code != exitOK || !slices.Contains(d.Written, overlayFormulaDst) || read(overlayFormulaDst) != overlayFormulaHeader+next {
		t.Fatalf("update %d stderr=%q doc=%+v", code, errs, d)
	}
	writeStatusTiersFile(t, repo, overlayFormulaDst, "not a managed copy\n")
	code, out, errs = runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if d := updateDecodeAssets(t, out); code != update.ExitRefused || len(d.Refused) != 1 || d.Refused[0].Path != overlayFormulaDst || read(overlayFormulaDst) != "not a managed copy\n" {
		t.Fatalf("unmanaged conflict %d stderr=%q doc=%+v", code, errs, d)
	}
	writeStatusTiersFile(t, repo, overlayFormulaDst, overlayFormulaHeader+next)
	writeStatusTiersFile(t, repo, overlayManifest, workflowOnly)
	if err := os.Remove(filepath.Join(repo, overlayFormulaSrc)); err != nil {
		t.Fatal(err)
	}
	overlayGit(t, repo, "add", "--", overlayFormulaDst)
	assertFormula("unexpected")
	code, out, errs = runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if d := updateDecodeAssets(t, out); code != exitOK || len(d.Removed) != 0 || read(overlayFormulaDst) != overlayFormulaHeader+next {
		t.Fatalf("tracked retired formula was not preserved: %d stderr=%q doc=%+v", code, errs, d)
	}
	overlayGit(t, repo, "rm", "--cached", "--", overlayFormulaDst)
	code, out, errs = runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if d := updateDecodeAssets(t, out); code != exitOK || !slices.Equal(d.Removed, []string{overlayFormulaDst}) {
		t.Fatalf("removal %d stderr=%q doc=%+v", code, errs, d)
	}
	if _, err := os.Lstat(filepath.Join(repo, overlayFormulaDst)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("retired formula still present: %v", err)
	}
	if !strings.Contains(read(workflowDst), "local-flow") {
		t.Fatal("live overlay workflow did not survive reconcile")
	}
}

func TestOverlayRefusalsAgreeBeforeInstallWrites(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"cross-kind", map[string]string{
			overlayManifest:                     "[skills.coexist]\n[workflows.coexist]\n",
			".agents/overlay/skills/coexist.md": "skill", ".agents/overlay/workflows/coexist.md": "workflow",
		}, `destination ".agents/skills/coexist/SKILL.md" already reserved`},
		{"core shadow", map[string]string{
			overlayManifest: "[workflows.lotan-build]\n", ".agents/overlay/workflows/lotan-build.md": "workflow",
		}, `already reserved by "core"`},
		{"unknown tier", map[string]string{
			overlayManifest: "[personas.local]\nrole = 'review'\ntier = 'never-defined'\n", ".agents/overlay/personas/local.md": "persona",
		}, `persona "local" names unknown tier "never-defined"`},
		{"no tier", map[string]string{
			overlayManifest: "[personas.local]\nrole = 'review'\n", ".agents/overlay/personas/local.md": "persona",
		}, `persona "local" must name a tier`},
		{"missing asset", map[string]string{
			overlayManifest: "[skills.absent]\n",
		}, `manifest entry has no asset file`},
		{"invalid overlay parent", map[string]string{
			".agents": "not a directory",
		}, `".agents": must be a directory, not a symlink or file`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			for p, content := range tc.files {
				writeStatusTiersFile(t, repo, p, content)
			}
			writeStatusTiersFile(t, config.UserAssetsDir(home), lifecycleCorePath, testLifecycleCore)
			ic, _, ie := runCapture(t, "--repo", repo, "init", "--yes")
			detail := strings.TrimSuffix(strings.TrimPrefix(ie, "lotan: init: "), "\n")
			if ic == exitOK || !strings.Contains(detail, tc.want) {
				t.Fatalf("init = %d %q; want refusal %s", ic, ie, tc.want)
			}
			assertVerifyFindings(t, repo, verifyFinding{Check: "overlay", Detail: detail})
			if _, err := os.Lstat(filepath.Join(repo, ".lotan/adapters/tiers.toml")); !errors.Is(err, fs.ErrNotExist) {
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
