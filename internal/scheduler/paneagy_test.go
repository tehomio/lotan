package scheduler

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestPiWorkerBindingsGateSpawnAndRevive(t *testing.T) {
	for _, tc := range []struct{ lane, bead, executable, prompt, badBinding, badValue string }{
		{"Build", "tevel-a1", "pi", "/build ", "command", "agy"},
		{"Research", researchBead, "/opt/bin/pi", "/research ", "research_command", "agy"},
		{"Build env override", "tevel-a1", "pi", "/build ", config.WorkerCmdEnv, "agy '/build {bead}'"},
	} {
		t.Run(tc.lane, func(t *testing.T) {
			w := newDrainsWorld(t, worldHeadless())
			root := t.TempDir() // config fixture is separate from the world's .scheduler state
			path := filepath.Join(root, "operator.toml")
			home := t.TempDir()
			if err := os.Chmod(home, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			const body = `
[worker]
harness = 'agy'
command = ['pi', '/build {bead}']
research_command = ['/opt/bin/pi', '/research {bead}']
wrapper = ['wrap']
`
			load := func(invalid bool) {
				t.Helper()
				text, override := body, ""
				if invalid && tc.badBinding == config.WorkerCmdEnv {
					override = tc.badValue
				} else if invalid {
					text = strings.Replace(text, "['"+tc.executable+"',", "['"+tc.badValue+"',", 1)
				}
				t.Setenv(config.WorkerCmdEnv, override)
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load(root, path)
				if err != nil {
					t.Fatal(err)
				}
				w.S.Config.Worker = cfg.Worker
			}
			if tc.bead == researchBead {
				w.Beads.Records[tc.bead] = researchNeedsSpecBead(tc.bead, "Prepare a plan")
				w.requestResearch(tc.bead, "Prepare a plan", headlessDomain)
			} else {
				w.Beads.Records[tc.bead] = seniorBead(tc.bead)
				w.ready(seniorBead(tc.bead))
			}
			seedWorktree(t, w, tc.bead)
			check := func(action string) {
				t.Helper()
				if report := w.tickAs(headlessContext(), nil); !hasAction(report, action) {
					t.Fatalf("no %s: actions=%v errors=%v", action, report.Actions, report.Errors)
				}
				argv := w.lastSpawnArgv()
				sep := slices.Index(argv, "--")
				if sep < 0 || !slices.Equal(argv[sep+1:], []string{tc.executable, tc.prompt + tc.bead}) {
					t.Errorf("%s worker argv = %q, want Pi with %q", action, argv, tc.prompt+tc.bead)
				}
				if run := w.run(tc.bead); run.WorkerHarness == "agy" || strings.HasPrefix(run.Provider, "agy-") {
					t.Errorf("%s recorded Antigravity launch: harness=%q provider=%q", action, run.WorkerHarness, run.Provider)
				}
			}
			refused := func() {
				t.Helper()
				claims, panes := len(w.Beads.ClaimCalls), len(w.Zellij.Spawns)
				report := w.tickAs(headlessContext(), nil)
				if len(w.Beads.ClaimCalls) != claims || len(w.Zellij.Spawns) != panes ||
					!slices.ContainsFunc(report.Errors, func(err string) bool {
						return strings.Contains(err, tc.badBinding) && strings.Contains(err, "must start with pi")
					}) {
					t.Fatalf("non-Pi binding was not held: claims=%v panes=%d errors=%v", w.Beads.ClaimCalls, len(w.Zellij.Spawns), report.Errors)
				}
			}
			load(true)
			refused()
			load(false)
			check(SpawnedKind)
			w.Beads.ReadyBeads = nil
			w.Zellij.RemovePane(paneOrEmpty(w.run(tc.bead).PaneID))
			load(true)
			refused()
			load(false)
			check("revived")
		})
	}
}
