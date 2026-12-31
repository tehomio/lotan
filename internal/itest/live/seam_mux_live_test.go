//go:build integration_live

package itestlive_test

// IT-LIVE-02: the backend-neutral pane contract against a real tmux server
// and, when hc is installed, a real herdr-core core: the scheduler's own
// multiplexer.Client adapters spawn a worker, read its screen, type into it,
// are found again by a freshly built client (a restarted scheduler adopting
// its panes from the multiplexer's state alone), and tear the worker's
// process group down on close. Each multiplexer runs privately — its own
// tmux socket, its own hc runtime dir — never the operator's.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/tmux"
)

// muxWait bounds one observable pane transition.
const muxWait = 30 * time.Second

// paneTitle is the worker pane's title: a rendered bead title.
const paneTitle = "build: app-live-2 pane contract"

// paneWorker writes the worker every leg spawns, returning its argv. It
// starts a background child in its own process group and records the
// child's pid, tries to retitle its terminal (a workflow's display-only
// rename), prints a ready line, then echoes every line typed into it.
func paneWorker(t *testing.T, dir string) []string {
	t.Helper()
	script := filepath.Join(dir, "worker.sh")
	writeFile(t, script, `#!/bin/sh
dir=$(dirname "$0")
sleep 600 &
echo $! > "$dir/child.pid"
printf '\033]2;hijacked title\007'
echo "worker ready"
while IFS= read -r line; do echo "got:$line"; done
`, 0o755)
	return []string{"/bin/sh", script}
}

// childPid waits for the worker to record its background child and
// returns it.
func childPid(t *testing.T, dir string) int {
	t.Helper()
	var pid int
	WaitFor(t, muxWait, "the worker to record its child", func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "child.pid"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 1
	})
	return pid
}

// exercisePane drives one backend through the contract: spawn, screen,
// typing, adoption by fresh (a second client over the same multiplexer),
// whileLive (when set) and teardown.
func exercisePane(t *testing.T, c multiplexer.Client, fresh func() multiplexer.Client, tab multiplexer.TabID, dir string,
	whileLive func(pane string)) {
	t.Helper()
	if err := c.RequireInside(); err != nil {
		t.Fatalf("RequireInside in the private multiplexer: %v", err)
	}
	pane, err := c.NewPane(tab, paneTitle, paneWorker(t, dir), dir, false)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	child := childPid(t, dir)
	screen := func(want string) {
		t.Helper()
		var last string
		WaitFor(t, muxWait, "pane "+pane+" to show "+want, func() bool {
			last, err = c.DumpScreen(pane)
			if err != nil {
				t.Fatalf("DumpScreen(%s): %v", pane, err)
			}
			return strings.Contains(last, want)
		})
	}
	screen("worker ready")
	if err := c.WriteChars(pane, "hello-live"); err != nil {
		t.Fatalf("WriteChars(%s): %v", pane, err)
	}
	screen("got:hello-live")

	// A restarted scheduler finds its worker from the multiplexer alone,
	// under the title it gave — not the one the program wrote.
	snap, err := fresh().Snapshot()
	if err != nil {
		t.Fatalf("Snapshot from a fresh client: %v", err)
	}
	got, ok := snap.Pane(pane)
	if !ok || got.Title != paneTitle || got.TabID != tab || !got.IsWorkerCandidate {
		t.Fatalf("a fresh client sees pane %s as %+v (found %v), want a worker titled %q in tab %s", pane, got, ok, paneTitle, tab)
	}
	if whileLive != nil {
		whileLive(pane)
	}

	if err := c.ClosePane(pane, ""); err != nil {
		t.Fatalf("ClosePane(%s): %v", pane, err)
	}
	WaitFor(t, muxWait, "the closed pane's background child to die", func() bool { return !pidAlive(child) })
	WaitFor(t, muxWait, "the closed pane to leave the snapshot", func() bool {
		snap, err := c.Snapshot()
		if err != nil {
			t.Fatalf("Snapshot after close: %v", err)
		}
		_, ok := snap.Pane(pane)
		return !ok
	})
	if err := c.ClosePane(pane, ""); err != nil {
		t.Errorf("closing an already closed pane: %v, want success", err)
	}
}

// TestITLiveMuxPaneContractOnRealMultiplexers: on a real tmux server (and a
// real herdr-core core when hc is installed) a worker pane spawned through
// the scheduler's adapter shows its output, receives typed input, is adopted
// by a fresh client under the scheduler's title, carries the herdr.space
// label on herdr-core, and closing it ends the worker's whole process group.
func TestITLiveMuxPaneContractOnRealMultiplexers(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-02",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/worker/multiplexer/spec.md#Backend-neutral pane contract (R1)",
			"openspec/specs/lotan/worker/multiplexer/spec.md#Worker pane title and adoption (R6)",
		},
		MaxDuration: 2 * time.Minute,
	})
	t.Run("tmux", func(t *testing.T) { testTmuxPanes(ctx, t) })
	t.Run("herdr-core", func(t *testing.T) { testHerdrCorePanes(ctx, t) })
}

func testTmuxPanes(ctx context.Context, t *testing.T) {
	needTool(t, "tmux", "the tmux multiplexer backend", "-V")
	e := NewEnv(t)
	e.UseContext(ctx)
	sock := filepath.Join(shortTempDir(t, "lit-tmux-"), "s")
	e.Must(e.Root, "tmux", "-S", sock, "-f", os.DevNull, "new-session", "-d", "-s", "live", "-x", "160", "-y", "48", "cat")
	t.Cleanup(func() { e.cleanupRun(e.Root, "tmux", "-S", sock, "kill-server") })
	serverPid := e.Must(e.Root, "tmux", "-S", sock, "display-message", "-p", "-t", "live", "#{pid}")
	home := e.Must(e.Root, "tmux", "-S", sock, "display-message", "-p", "-t", "live", "#{pane_id}")

	// What a pane of this server sees: tmux and lotan find the server, and
	// the home pane, through $TMUX and $TMUX_PANE.
	paneEnv := map[string]string{"TMUX": sock + "," + serverPid + ",0", "TMUX_PANE": home}
	runEnv := e.Vars()
	runEnv["TMUX"] = paneEnv["TMUX"]
	runner := envRunner{env: runEnv, allowed: []string{"tmux"}}
	client := func() multiplexer.Client { return tmux.NewCLI(runner, "", paneEnv, 2) }
	c := client()
	tab, err := c.NewTab("", "live-slaves-1", e.Root)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	exercisePane(t, c, client, tab, e.Root, nil)
}

func testHerdrCorePanes(ctx context.Context, t *testing.T) {
	if _, err := probeTool(t, "hc", "--version"); err != nil {
		notApplicable(t, "hc (herdr-core) is optional and not usable here: %v", err)
	}
	e := NewEnv(t)
	e.UseContext(ctx)
	runtimeDir := shortTempDir(t, "lit-hc-")
	if err := os.Chmod(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	e.Must(e.Root, "hc", "server", "start")
	t.Cleanup(func() { e.cleanupRun(e.Root, "hc", "server", "stop") })
	const space = "space-live"
	var home struct {
		Address string `json:"address"`
	}
	out := e.Must(e.Root, "hc", "run", "--bg", "--json", "--no-parent", "--no-notify",
		"--label=lotan.fleet=live", "--label=herdr.space="+space, "--", "cat")
	if err := json.Unmarshal([]byte(out), &home); err != nil || home.Address == "" {
		t.Fatalf("hc run (home terminal) = %s (%v), want an address", out, err)
	}

	socket := filepath.Join(runtimeDir, "herdr-core", "default.sock")
	paneEnv := map[string]string{herdrcore.EnvTerminalID: home.Address, herdrcore.EnvTerminalSocket: socket}
	runEnv := e.Vars()
	runEnv[herdrcore.EnvTerminalSocket] = socket
	runner := envRunner{env: runEnv, allowed: []string{"hc"}}
	client := func() multiplexer.Client { return herdrcore.NewCLI(runner, paneEnv, 2, nil) }
	c := client()
	group, err := c.NewGroup("live", e.Root)
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	tab, err := c.NewTab(group, "live-slaves-1", e.Root)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	// The worker carries the home terminal's herdr.space, so herdr-app
	// shows it in the operator's space.
	exercisePane(t, c, client, tab, e.Root, func(pane string) {
		var rec struct {
			Labels map[string]string `json:"labels"`
		}
		out := e.Must(e.Root, "hc", "get", "--json", "--", pane)
		if err := json.Unmarshal([]byte(out), &rec); err != nil || rec.Labels["herdr.space"] != space {
			t.Errorf("hc get %s = %s (%v), want herdr.space=%s", pane, out, err, space)
		}
	})
}
