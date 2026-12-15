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
//	shachar-gen      untracked, marker line plus source          (skipped)
//	shachar-tracked  tracked,   marker line plus source          (kept: tracking)
//	shachar-edited   untracked, marker line plus changed bytes   (kept: not the source)
//	shachar-foreign  untracked, marker naming a path off overlay (kept: not an overlay source)
//	shachar-plain    untracked, no marker                        (kept)
func overlayRepo(t *testing.T) string {
	t.Helper()
	root := miniTree(t)
	gitIn(t, root, "init", "--quiet")
	for _, name := range []string{"gen", "tracked", "edited"} {
		writeFile(t, root, overlayFormulas+"shachar-"+name+".formula.toml", "formula = \""+name+"\"\n")
	}
	writeFile(t, root, ".beads/formulas/shachar-gen.formula.toml",
		materialised(overlayFormulas+"shachar-gen.formula.toml", "formula = \"gen\"\n"))
	writeFile(t, root, ".beads/formulas/shachar-tracked.formula.toml",
		materialised(overlayFormulas+"shachar-tracked.formula.toml", "formula = \"tracked\"\n"))
	writeFile(t, root, ".beads/formulas/shachar-edited.formula.toml",
		materialised(overlayFormulas+"shachar-edited.formula.toml", "formula = \"edited\"\n# local edit\n"))
	writeFile(t, root, "elsewhere.formula.toml", "formula = \"foreign\"\n")
	writeFile(t, root, ".beads/formulas/shachar-foreign.formula.toml",
		materialised("elsewhere.formula.toml", "formula = \"foreign\"\n"))
	writeFile(t, root, ".beads/formulas/shachar-plain.formula.toml", "formula = \"plain\"\n")
	gitIn(t, root, "add", "--", ".beads/formulas/shachar-tracked.formula.toml")
	return root
}

func TestCollectLeavesOutOnlyAnUntrackedCopyOfItsOverlaySource(t *testing.T) {
	got := collectedPaths(t, overlayRepo(t))
	for path, want := range map[string]bool{
		".beads/formulas/shachar-gen.formula.toml":     false,
		".beads/formulas/shachar-tracked.formula.toml": true,
		".beads/formulas/shachar-edited.formula.toml":  true,
		".beads/formulas/shachar-foreign.formula.toml": true,
		".beads/formulas/shachar-plain.formula.toml":   true,
		".beads/formulas/shachar-seed.formula.toml":    true,
	} {
		if _, in := got[path]; in != want {
			t.Errorf("%s in the payload = %t, want %t", path, in, want)
		}
	}
}

func TestCollectCarriesTheLifecycleDeclarationAndNoOverlay(t *testing.T) {
	got := collectedPaths(t, overlayRepo(t))
	if _, ok := got[".shachar/adapters/lifecycle.toml"]; !ok {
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
	writeFile(t, root, overlayFormulas+"shachar-gen.formula.toml", "formula = \"gen\"\n")
	writeFile(t, root, ".beads/formulas/shachar-gen.formula.toml",
		materialised(overlayFormulas+"shachar-gen.formula.toml", "formula = \"gen\"\n"))
	// The temp root is outside any repository, so git cannot place the file.
	if _, err := Collect(root); err == nil || !strings.Contains(err.Error(), "tracked by git") {
		t.Fatalf("Collect with an unplaceable materialised copy: want a tracked-by-git error, got %v", err)
	}
}

// The shorter lotan marker is trimmed by its own length, not the legacy one's,
// so a copy marked either way is recognised as its source's materialisation.
func TestCollectLeavesOutACopyMarkedWithEitherSourceMarker(t *testing.T) {
	root := overlayRepo(t)
	for name, marker := range map[string]string{
		"lotan-gen":        overlay.LotanOverlaySourceMarker,
		"shachar-legacygn": overlay.LegacyOverlaySourceMarker,
	} {
		source := overlayFormulas + name + ".formula.toml"
		writeFile(t, root, source, "formula = \""+name+"\"\n")
		writeFile(t, root, ".beads/formulas/"+name+".formula.toml", marker+source+"\nformula = \""+name+"\"\n")
	}
	got := collectedPaths(t, root)
	for _, name := range []string{"lotan-gen", "shachar-legacygn"} {
		if _, in := got[".beads/formulas/"+name+".formula.toml"]; in {
			t.Errorf("the materialised copy %s is in the payload", name)
		}
	}
}
