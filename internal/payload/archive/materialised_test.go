package archive

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/overlay"
)

const overlayFormulas = ".agents/overlay/formulas/"

// materialised is what render writes for an overlay formula: the marker line
// naming the source, then the source's bytes.
func materialised(source, body string) string {
	return overlay.OverlaySourceMarker + source + "\n" + body
}

// gitIn runs a real git in dir (skipped when git is not on PATH) with the
// repository-selection environment cleared.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func collectedPaths(t *testing.T, root string) map[string][]byte {
	t.Helper()
	entries, err := Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]byte{}
	for _, e := range entries {
		got[e.Path] = e.Content
	}
	return got
}

// overlayRepo is a miniTree that is a git repository holding an overlay with
// five formulas. Each materialised copy sits at its own destination:
//
//	lotan-gen      untracked, marker line plus source          (skipped)
//	lotan-tracked  tracked,   marker line plus source          (kept: tracking)
//	lotan-edited   untracked, marker line plus changed bytes   (kept: not the source)
//	lotan-foreign  untracked, marker naming a path off overlay (kept: not an overlay source)
//	lotan-plain    untracked, no marker                        (kept)
func overlayRepo(t *testing.T) string {
	t.Helper()
	root := miniTree(t)
	gitIn(t, root, "init", "--quiet")
	for _, name := range []string{"gen", "tracked", "edited"} {
		writeFile(t, root, overlayFormulas+"lotan-"+name+".formula.toml", "formula = \""+name+"\"\n")
	}
	writeFile(t, root, ".beads/formulas/lotan-gen.formula.toml",
		materialised(overlayFormulas+"lotan-gen.formula.toml", "formula = \"gen\"\n"))
	writeFile(t, root, ".beads/formulas/lotan-tracked.formula.toml",
		materialised(overlayFormulas+"lotan-tracked.formula.toml", "formula = \"tracked\"\n"))
	writeFile(t, root, ".beads/formulas/lotan-edited.formula.toml",
		materialised(overlayFormulas+"lotan-edited.formula.toml", "formula = \"edited\"\n# local edit\n"))
	writeFile(t, root, "elsewhere.formula.toml", "formula = \"foreign\"\n")
	writeFile(t, root, ".beads/formulas/lotan-foreign.formula.toml",
		materialised("elsewhere.formula.toml", "formula = \"foreign\"\n"))
	writeFile(t, root, ".beads/formulas/lotan-plain.formula.toml", "formula = \"plain\"\n")
	gitIn(t, root, "add", "--", ".beads/formulas/lotan-tracked.formula.toml")
	return root
}

func TestCollectLeavesOutOnlyAnUntrackedCopyOfItsOverlaySource(t *testing.T) {
	got := collectedPaths(t, overlayRepo(t))
	for path, want := range map[string]bool{
		".beads/formulas/lotan-gen.formula.toml":     false,
		".beads/formulas/lotan-tracked.formula.toml": true,
		".beads/formulas/lotan-edited.formula.toml":  true,
		".beads/formulas/lotan-foreign.formula.toml": true,
		".beads/formulas/lotan-plain.formula.toml":   true,
		".beads/formulas/lotan-seed.formula.toml":    true,
	} {
		if _, in := got[path]; in != want {
			t.Errorf("%s in the payload = %t, want %t", path, in, want)
		}
	}
}

func TestCollectCarriesTheLifecycleDeclarationAndNoOverlay(t *testing.T) {
	got := collectedPaths(t, overlayRepo(t))
	if _, ok := got[".lotan/adapters/lifecycle.toml"]; !ok {
		t.Error("the core lifecycle declaration is not in the payload")
	}
	for p := range got {
		if strings.HasPrefix(p, overlay.RootPath+"/") {
			t.Errorf("overlay content %s is in the payload", p)
		}
	}
}

func TestCollectNeedsNoGitWithoutAMaterialisedCopy(t *testing.T) {
	// miniTree is no repository: a tree with no marked formula must not ask git.
	if _, err := Collect(miniTree(t)); err != nil {
		t.Fatal(err)
	}
}

func TestCollectRefusesAMaterialisedCopyItCannotPlaceInGit(t *testing.T) {
	root := miniTree(t)
	writeFile(t, root, overlayFormulas+"lotan-gen.formula.toml", "formula = \"gen\"\n")
	writeFile(t, root, ".beads/formulas/lotan-gen.formula.toml",
		materialised(overlayFormulas+"lotan-gen.formula.toml", "formula = \"gen\"\n"))
	// The temp root is outside any repository, so git cannot place the file.
	if _, err := Collect(root); err == nil || !strings.Contains(err.Error(), "tracked by git") {
		t.Fatalf("Collect with an unplaceable materialised copy: want a tracked-by-git error, got %v", err)
	}
}

// Only the lotan source marker marks a copy as its source's materialisation: a
// copy carrying the pre-rename shachar marker is an ordinary formula and stays
// in the payload.
func TestCollectLeavesOutOnlyACopyMarkedWithTheLotanSourceMarker(t *testing.T) {
	root := overlayRepo(t)
	for name, marker := range map[string]string{
		"lotan-gen":      overlay.OverlaySourceMarker,
		"lotan-legacygn": "# shachar-overlay-source: ",
	} {
		source := overlayFormulas + name + ".formula.toml"
		writeFile(t, root, source, "formula = \""+name+"\"\n")
		writeFile(t, root, ".beads/formulas/"+name+".formula.toml", marker+source+"\nformula = \""+name+"\"\n")
	}
	got := collectedPaths(t, root)
	if _, in := got[".beads/formulas/lotan-gen.formula.toml"]; in {
		t.Error("the lotan-marked materialised copy is in the payload")
	}
	if _, in := got[".beads/formulas/lotan-legacygn.formula.toml"]; !in {
		t.Error("a copy with the legacy shachar marker was treated as materialised")
	}
}
