package lifecycleconfig

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// layeredFixture builds the core + repo fixture and two separate home dirs.
func layeredFixture(t *testing.T, global, repo, homeLocal string) ResolveOptions {
	t.Helper()
	root := buildFixture(t, "", ".agents/lifecycle.toml", repo)
	opts := ResolveOptions{CoreRoot: root, RepoRoot: root, GlobalDir: t.TempDir(), RepoHomeDir: t.TempDir()}
	if global != "" {
		writeFixture(t, opts.GlobalDir, "lifecycle.toml", global)
	}
	if homeLocal != "" {
		writeFixture(t, opts.RepoHomeDir, "lifecycle.toml", homeLocal)
	}
	return opts
}

func TestLifecycleLayeredHooksAppendAndReviewMerges(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	opts := layeredFixture(t,
		`[review]
stance = "regulated"
rounds = 3
extra_personas = ["sdet"]
[[hooks.pre_intake]]
kind = "ask"
prompt = "Link a ticket"
options = ["skip"]
[[hooks.pre_pr]]
kind = "skill"
skill = "global-skill"
`,
		`[review]
stance = "enterprise"
extra_personas = ["sdet", "plan-architect"]
[[hooks.pre_pr]]
kind = "command"
command = "touch `+marker+`"
required = false
`,
		`[review]
extra_personas = ["local-reviewer"]
[[hooks.pre_pr]]
kind = "persona"
persona = "test-verifier"
prompt = "check it"
`)

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}

	wantReview := Review{
		Stance:        Point[string]{"enterprise", Repo},
		Rounds:        Point[int]{3, Global},
		ExtraPersonas: Point[[]string]{[]string{"sdet", "plan-architect", "local-reviewer"}, HomeLocal},
	}
	if !reflect.DeepEqual(got.Review, wantReview) {
		t.Fatalf("review = %#v, want %#v", got.Review, wantReview)
	}
	wantHooks := Hooks{
		PreIntake: []Hook{{Kind: "ask", Source: Global, Prompt: "Link a ticket", Options: []string{"skip"}, Required: true, ExemptFromForkLimit: true}},
		PreReview: []Hook{},
		PrePR: []Hook{
			{Kind: "skill", Source: Global, Skill: "global-skill", Required: true},
			{Kind: "command", Source: Repo, Command: "touch " + marker, TimeoutSeconds: 300},
			{Kind: "persona", Source: HomeLocal, Persona: "test-verifier", Prompt: "check it", Required: true},
		},
		PreMerge: []Hook{},
	}
	if !reflect.DeepEqual(got.Hooks, wantHooks) {
		t.Fatalf("hooks = %#v, want %#v", got.Hooks, wantHooks)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("resolving executed a command hook")
	}
}

func TestLifecycleLayerPrecedenceForExistingPoints(t *testing.T) {
	opts := layeredFixture(t,
		"prepare = \"global-prep\"\n[quality_gates]\nlint = \"global lint\"\n[terminal_gate]\ndefault = \"draft-pr\"\n",
		"[quality_gates]\ntest = \"repo test\"\n[security_trigger]\ntokens = [\"repo\"]\n",
		"[terminal_gate]\ndefault = \"ready-pr\"\n[security_trigger]\ntokens = [\"local\"]\n")

	got, err := ResolveLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.TerminalGate.Value != "ready-pr" || got.TerminalGate.Source != HomeLocal {
		t.Errorf("gate = %+v, want ready-pr from home-local", got.TerminalGate.Point)
	}
	if got.Prepare.Source != Global || *got.Prepare.Value != "global-prep" {
		t.Errorf("prepare = %+v", got.Prepare)
	}
	if want := (map[string]string{"test": "repo test", "lint": "global lint", "format": "core-check format"}); !reflect.DeepEqual(got.QualityGates.Value, want) || got.QualityGates.Source != Repo {
		t.Errorf("quality gates = %+v", got.QualityGates)
	}
	if got := got.SecurityTrigger.Value["tokens"]; !reflect.DeepEqual(got, []string{"guard", "repo", "local"}) {
		t.Errorf("security tokens = %v", got)
	}

	opts.Labels = []string{"gate:merged-pr"}
	labeled, err := ResolveLayered(opts)
	if err != nil || labeled.TerminalGate.Value != "merged-pr" || labeled.TerminalGate.Source != Label {
		t.Fatalf("label gate = %+v, %v", labeled.TerminalGate.Point, err)
	}
}

func TestLifecycleLayeredRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, global, repo, home, refusal string
	}{
		{name: "stance", repo: "[review]\nstance = 'lax'\n", refusal: "review.stance"},
		{name: "rounds too high", global: "[review]\nrounds = 6\n", refusal: "between 1 and 5"},
		{name: "rounds not integer", home: "[review]\nrounds = 'two'\n", refusal: "expected integer"},
		{name: "bad persona", repo: "[review]\nextra_personas = ['Bad Name']\n", refusal: "invalid persona name"},
		{name: "unknown stage", repo: "[[hooks.pre_deploy]]\nkind = 'ask'\nprompt = 'x'\n", refusal: `unknown key "pre_deploy"`},
		{name: "unknown kind", repo: "[[hooks.pre_pr]]\nkind = 'webhook'\n", refusal: "hooks.pre_pr[0].kind"},
		{name: "command needs command", repo: "[[hooks.pre_pr]]\nkind = 'command'\n", refusal: "missing command"},
		{name: "field of another kind", global: "[[hooks.pre_pr]]\nkind = 'skill'\nskill = 's'\ncommand = 'x'\n", refusal: `"command" does not apply to kind "skill"`},
		{name: "timeout range", repo: "[[hooks.pre_pr]]\nkind = 'command'\ncommand = 'x'\ntimeout_seconds = 0\n", refusal: "timeout_seconds"},
		{name: "global layer refuses owners", global: "package_owners = []\n", refusal: "must register in"},
		{name: "home-local layer refuses bad toml", home: "[handoff", refusal: "invalid TOML"},
		{name: "layer default must be allowed", global: "[handoff]\nallowed = ['branch']\n", refusal: "must contain the effective default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveLayered(layeredFixture(t, tc.global, tc.repo, tc.home))
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("ResolveLayered() error = %v, want %q", err, tc.refusal)
			}
		})
	}
}

func TestLifecycleResolveIgnoresHomeLayers(t *testing.T) {
	// Resolve is the legacy entry point: it must be hermetic from $HOME.
	t.Setenv("HOME", t.TempDir())
	writeFixture(t, os.Getenv("HOME"), ".shachar/lifecycle.toml", "[review]\nrounds = 4\n")
	got, err := Resolve(buildFixture(t, "", "", ""), nil)
	if err != nil || got.Review.Rounds.Value != 1 {
		t.Fatalf("Resolve() rounds = %d, %v", got.Review.Rounds.Value, err)
	}
}
