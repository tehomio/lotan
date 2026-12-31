package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
)

func statusFleetRegister(t *testing.T, state string, reg fleets.Registration) {
	t.Helper()
	now := events.FormatTS(events.Utcnow())
	reg.RegisteredAt, reg.UpdatedAt = now, now
	if _, err := fleets.Register(state, reg); err != nil {
		t.Fatalf("Register(%s): %v", reg.Domain, err)
	}
}

// statusFleetJSON decodes the status document's one fleet object and reports
// whether the document carries the retired fleets, focus and focuses keys.
func statusFleetJSON(t *testing.T, out []byte) (fleet map[string]json.RawMessage, retired []string) {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("bad JSON: %v\n%s", err, out)
	}
	for _, key := range []string{"fleets", "focus", "focuses", "domain"} {
		if _, ok := doc[key]; ok {
			retired = append(retired, key)
		}
	}
	if _, ok := doc["drains"]; !ok {
		t.Fatalf("status JSON has no drains key:\n%s", out)
	}
	if err := json.Unmarshal(doc["fleet"], &fleet); err != nil {
		t.Fatalf("fleet is not an object or null: %v\n%s", err, doc["fleet"])
	}
	return fleet, retired
}

func statusFleetCheckText(t *testing.T, out []byte, want ...string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) < len(want) {
		t.Fatalf("too few lines: %q", lines)
	}
	got := lines[len(lines)-len(want):]
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#status lists fleets with their effective cutoff
func TestStatusShowsTheOneFleetWithItsEffectiveCutoff(t *testing.T) {
	isolateEnvironment(t)
	pane := "pane-1"
	zero, three := 0, 3
	check := func(t *testing.T, repo, state, line string, fields map[string]string) {
		t.Helper()
		statusFleetCheckText(t, runBoardRead(t, runStatusSubcommand, repo, state, false), line)
		fleet, retired := statusFleetJSON(t, runBoardRead(t, runStatusSubcommand, repo, state, true))
		if len(retired) != 0 {
			t.Errorf("status JSON carries retired keys %v", retired)
		}
		if len(fleet) != len(fields) {
			t.Fatalf("fleet has %d keys, want %d: %v", len(fleet), len(fields), fleet)
		}
		for k, v := range fields {
			if string(fleet[k]) != v {
				t.Errorf("fleet %s = %s, want %s", k, fleet[k], v)
			}
		}
	}
	t.Run("a registration's own cutoff wins over the global one", func(t *testing.T) {
		repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
		state := t.TempDir()
		statusFleetRegister(t, state, fleets.Registration{Domain: "infra", TabBase: "Infra", HomePaneID: &pane, Source: fleets.SourceAttach, MaxPriority: &zero})
		check(t, repo, state, "fleet: tab=Infra pane=pane-1 source=attach cutoff=p0 (attach)", map[string]string{
			"tab_base": `"Infra"`, "home_pane_id": `"pane-1"`, "source": `"attach"`, "max_priority": "0", "effective_max_priority": "0",
		})
	})
	t.Run("a wider attach level than global still wins", func(t *testing.T) {
		repo := writeTempRepo(t, "[selection]\nmax_priority = 1\n")
		state := t.TempDir()
		statusFleetRegister(t, state, fleets.Registration{Domain: "infra", TabBase: "Infra", HomePaneID: &pane, Source: fleets.SourceAttach, MaxPriority: &three})
		check(t, repo, state, "fleet: tab=Infra pane=pane-1 source=attach cutoff=p3 (attach)", map[string]string{
			"tab_base": `"Infra"`, "home_pane_id": `"pane-1"`, "source": `"attach"`, "max_priority": "3", "effective_max_priority": "3",
		})
	})
	t.Run("no own cutoff falls back to the config's, default included", func(t *testing.T) {
		for name, want := range map[string]struct {
			toml string
			p    string
		}{"default": {"", "4"}, "configured": {"[selection]\nmax_priority = 2\n", "2"}} {
			t.Run(name, func(t *testing.T) {
				repo := writeTempRepo(t, want.toml)
				state := t.TempDir()
				statusFleetRegister(t, state, fleets.Registration{Domain: "rust", TabBase: "Rust", Source: fleets.SourceServe})
				check(t, repo, state, "fleet: tab=Rust pane=- source=serve cutoff=p"+want.p+" (global)", map[string]string{
					"tab_base": `"Rust"`, "home_pane_id": "null", "source": `"serve"`, "max_priority": "null", "effective_max_priority": want.p,
				})
			})
		}
	})
	t.Run("no registration shows no fleet and a null fleet object", func(t *testing.T) {
		repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
		state := t.TempDir()
		if out := runBoardRead(t, runStatusSubcommand, repo, state, false); strings.Contains(string(out), "fleet:") {
			t.Fatalf("unexpected fleet line: %s", out)
		}
		fleet, retired := statusFleetJSON(t, runBoardRead(t, runStatusSubcommand, repo, state, true))
		if fleet != nil || len(retired) != 0 {
			t.Fatalf("fleet = %v, retired keys = %v, want a null fleet and none", fleet, retired)
		}
	})
	t.Run("a torn registry file is ignored", func(t *testing.T) {
		repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
		state := t.TempDir()
		statusFleetRegister(t, state, fleets.Registration{Domain: "rust", TabBase: "Rust", Source: fleets.SourceServe})
		if err := os.WriteFile(filepath.Join(fleets.RegistryDir(state), "broken.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		statusFleetCheckText(t, runBoardRead(t, runStatusSubcommand, repo, state, false), "fleet: tab=Rust pane=- source=serve cutoff=p4 (global)")
	})
	t.Run("a registry left holding several shows exactly one fleet", func(t *testing.T) {
		repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
		state := t.TempDir()
		statusFleetRegister(t, state, fleets.Registration{Domain: "rust", TabBase: "Rust", Source: fleets.SourceServe})
		statusFleetRegister(t, state, fleets.Registration{Domain: "infra", TabBase: "Infra", Source: fleets.SourceServe})
		out := string(runBoardRead(t, runStatusSubcommand, repo, state, false))
		if strings.Count(out, "fleet:") != 1 || strings.Contains(out, "fleets:") {
			t.Fatalf("want exactly one fleet line:\n%s", out)
		}
	})
}

func TestStatusScrubsControlsInFleetPaneID(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
	state := t.TempDir()
	pane := "p\x1b]0;pwn\x07\x1b[31mX\u009b2J"
	statusFleetRegister(t, state, fleets.Registration{Domain: "infra", TabBase: "Infra", HomePaneID: &pane, Source: fleets.SourceAttach})
	out := string(runBoardRead(t, runStatusSubcommand, repo, state, false))
	for _, bad := range []string{"\x1b", "\x07", "\u009b"} {
		if strings.Contains(out, bad) {
			t.Fatalf("status output carries control %q: %q", bad, out)
		}
	}
	if !strings.Contains(out, "pane=p") {
		t.Fatalf("fleet line missing: %q", out)
	}
}

// The registry refuses controls in TabBase, so this pins the scrub of the
// whole fleet line rather than a reachable path; HomePaneID's reachable path
// is TestStatusScrubsControlsInFleetPaneID.
func TestRenderStatusScrubsControlsInEveryFleetField(t *testing.T) {
	pane := "p\u009b2J"
	reg := fleets.Registration{Domain: "d", TabBase: "T\x1b[31mX", HomePaneID: &pane, Source: fleets.SourceAttach}
	out := renderStatus(model.Board{}, &reg, 4)
	for _, bad := range []string{"\x1b", "\x07", "\u009b"} {
		if strings.Contains(out, bad) {
			t.Fatalf("status output carries control %q: %q", bad, out)
		}
	}
	// The whole line, so a scrub that truncated a value still fails here
	// instead of passing on "tab=T"/"pane=p".
	want := "fleet: tab=T[31mX pane=p2J source=attach cutoff=p4 (global)"
	if !strings.Contains(out, want) {
		t.Fatalf("output missing scrubbed fleet line %q: %q", want, out)
	}
}

// TestStatusScrubsLineAndBidiControlsInFleetPaneID pins the name-shaped
// policy on home_pane_id: the status document's own scrub keeps LF and TAB
// and passes bidi controls, so a state-dir writer could otherwise forge a
// whole line in the fleet section or reorder its text (tevel-yo2xe5.6).
func TestStatusScrubsLineAndBidiControlsInFleetPaneID(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
	state := t.TempDir()
	pane := "7\nscheduler: HEALTHY \u202eabc\t"
	statusFleetRegister(t, state, fleets.Registration{Domain: "rust", TabBase: "Rust", HomePaneID: &pane, Source: fleets.SourceAttach})
	statusFleetCheckText(t, runBoardRead(t, runStatusSubcommand, repo, state, false),
		"fleet: tab=Rust pane=7scheduler: HEALTHY abc source=attach cutoff=p4 (global)")
}

// TestStatusRendersAnAllControlFleetPaneIDAsAbsent pins that a pane id the
// scrub empties renders as "-", the same as no pane, rather than "pane=".
func TestStatusRendersAnAllControlFleetPaneIDAsAbsent(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, "[selection]\nmax_priority = 4\n")
	state := t.TempDir()
	pane := "\n\u202e\t"
	statusFleetRegister(t, state, fleets.Registration{Domain: "rust", TabBase: "Rust", HomePaneID: &pane, Source: fleets.SourceAttach})
	statusFleetCheckText(t, runBoardRead(t, runStatusSubcommand, repo, state, false),
		"fleet: tab=Rust pane=- source=attach cutoff=p4 (global)")
}
