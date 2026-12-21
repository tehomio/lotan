package tracker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBeadTrackerHubLeaseActor verifies that .lotan/scripts/bead_tracker.py
// claims, closes and releases hub-leased beads as lotan-hub even when `bd
// config get actor` names a different local user, while still refusing beads
// held by a third actor (never blanket --force) and keeping standalone runs
// unchanged.
func TestBeadTrackerHubLeaseActor(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", ".lotan", "scripts", "bead_tracker.py"))
	if err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}

	// Fake bd that enforces actor == assignee on claim and close (matching bd
	// v1.3.4) and reports `bd config get actor` as "aaron".
	fakeBD := `#!/usr/bin/env python3
import json, os, sys
from pathlib import Path

state_path = Path(os.environ["FAKE_BD_STATE"])
state = json.loads(state_path.read_text())
args = sys.argv[1:]

def extract_actor(argv):
    for i, a in enumerate(argv):
        if a.startswith("--actor="):
            return a.split("=", 1)[1]
        if a == "--actor" and i + 1 < len(argv):
            return argv[i + 1]
    return os.environ.get("BEADS_ACTOR") or state["config_actor"]

if args[:3] == ["config", "get", "actor"]:
    print(json.dumps({"value": state["config_actor"]}))
    sys.exit(0)
if args[:2] == ["dolt", "status"]:
    print(json.dumps({"mode": "embedded", "running": True}))
    sys.exit(0)
if args and args[0] == "show":
    bead = state["beads"][args[1]]
    print(json.dumps([bead]))
    sys.exit(0)
if args and args[0] == "comment":
    sys.exit(0)
if args and args[0] == "update":
    bead_id = args[1]
    bead = state["beads"][bead_id]
    actor = extract_actor(args)
    if "--claim" in args:
        if bead["status"] == "in_progress" and bead.get("assignee") not in ("", None, actor):
            sys.stderr.write(f"issue already claimed by {bead['assignee']}\n")
            sys.exit(1)
        bead["status"] = "in_progress"
        bead["assignee"] = actor
    elif "--status" in args:
        idx = args.index("--status")
        if bead.get("assignee") not in ("", None, actor):
            sys.stderr.write(f"held by {bead['assignee']!r}, actor is {actor!r}\n")
            sys.exit(1)
        bead["status"] = args[idx + 1]
    state_path.write_text(json.dumps(state))
    sys.exit(0)
if args and args[0] == "close":
    bead_id = args[1]
    bead = state["beads"][bead_id]
    actor = extract_actor(args)
    if bead.get("assignee") not in ("", None, actor):
        sys.stderr.write(f"cannot close {bead_id}: assignee is {bead['assignee']!r}, actor is {actor!r}\n")
        sys.exit(1)
    bead["status"] = "closed"
    state_path.write_text(json.dumps(state))
    sys.exit(0)
sys.stderr.write(f"unexpected bd args: {args}\n")
sys.exit(2)
`

	setup := func(t *testing.T, beads map[string]map[string]any) (repo, binDir, statePath string) {
		t.Helper()
		tmp := t.TempDir()
		repo = filepath.Join(tmp, "repo")
		if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agents", "scheduler.toml"), []byte("[tracker]\nshape = \"local\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		binDir = filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBD), 0o755); err != nil {
			t.Fatal(err)
		}
		statePath = filepath.Join(tmp, "state.json")
		raw, err := json.Marshal(map[string]any{"config_actor": "aaron", "beads": beads})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return repo, binDir, statePath
	}

	run := func(t *testing.T, repo, binDir, statePath string, extraEnv []string, args ...string) (int, string) {
		t.Helper()
		cmd := exec.Command(python, append([]string{script, "--repo", repo}, args...)...)
		// Isolate PATH so shachar is not found and fake bd is used.
		env := []string{
			"PATH=" + binDir + string(os.PathListSeparator) + "/usr/bin:/bin",
			"FAKE_BD_STATE=" + statePath,
			"TEVEL_SHACHAR_BIN=",
		}
		cmd.Env = append(env, extraEnv...)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec bead_tracker.py: %v", err)
			}
		}
		return code, string(out)
	}

	t.Run("hub-leased claim and close succeed despite local bd config actor", func(t *testing.T) {
		repo, binDir, statePath := setup(t, map[string]map[string]any{
			"lotan-h1": {"id": "lotan-h1", "status": "in_progress", "assignee": "lotan-hub", "labels": []string{}},
		})
		leaseEnv := []string{"LOTAN_HUB_LEASE=lease-1", "BEADS_ACTOR=lotan-hub"}

		if code, out := run(t, repo, binDir, statePath, leaseEnv, "claim", "--bead", "lotan-h1"); code != 0 {
			t.Fatalf("hub-leased claim exited %d:\n%s", code, out)
		}
		if code, out := run(t, repo, binDir, statePath, leaseEnv, "close", "--bead", "lotan-h1", "--reason", "merged"); code != 0 {
			t.Fatalf("hub-leased close exited %d:\n%s", code, out)
		}
		var st struct {
			Beads map[string]struct {
				Status string `json:"status"`
			} `json:"beads"`
		}
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		if st.Beads["lotan-h1"].Status != "closed" {
			t.Fatalf("lotan-h1 status = %q, want closed", st.Beads["lotan-h1"].Status)
		}
	})

	t.Run("hub-leased claim still refuses bead held by a third actor", func(t *testing.T) {
		repo, binDir, statePath := setup(t, map[string]map[string]any{
			"lotan-h2": {"id": "lotan-h2", "status": "in_progress", "assignee": "bob", "labels": []string{}},
		})
		leaseEnv := []string{"LOTAN_HUB_LEASE=lease-2", "BEADS_ACTOR=lotan-hub"}

		code, out := run(t, repo, binDir, statePath, leaseEnv, "claim", "--bead", "lotan-h2")
		if code != 4 || !strings.Contains(out, "claim-refused") {
			t.Fatalf("claim of bob's bead = exit %d:\n%s\nwant exit 4 claim-refused", code, out)
		}
	})

	t.Run("standalone close without LOTAN_HUB_LEASE is refused on lotan-hub assignee", func(t *testing.T) {
		repo, binDir, statePath := setup(t, map[string]map[string]any{
			"lotan-h3": {"id": "lotan-h3", "status": "in_progress", "assignee": "lotan-hub", "labels": []string{}},
		})
		code, out := run(t, repo, binDir, statePath, nil, "close", "--bead", "lotan-h3")
		if code != 4 || !strings.Contains(out, "close-failed") {
			t.Fatalf("standalone close = exit %d:\n%s\nwant exit 4 close-failed", code, out)
		}
	})
}
