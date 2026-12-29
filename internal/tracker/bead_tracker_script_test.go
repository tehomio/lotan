package tracker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestBeadTrackerHubLeaseActor verifies that .lotan/scripts/bead_tracker.py
// claims, closes and releases hub-leased beads as lotan-hub even when `bd
// config get actor` names a different local user, while still refusing beads
// held by a third actor (never blanket --force) and keeping standalone runs
// unchanged, and that close sweeps the matching session handoffs.
// @spec-ref: openspec/specs/lotan/payload/bundled-suites/spec.md#Best-effort bead-close handoff cleanup in `bead_tracker.py`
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
if os.environ.get("FAKE_BD_CALL_LOG"):
    with open(os.environ["FAKE_BD_CALL_LOG"], "a") as f:
        f.write(" ".join(args) + "\n")
if os.environ.get("FAKE_BD_ENV_LOG") and args and args[0] in ("update", "close"):
    with open(os.environ["FAKE_BD_ENV_LOG"], "a") as f:
        f.write(json.dumps({"args": args, "beads_actor": os.environ.get("BEADS_ACTOR", "")}) + "\n")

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
        if "--assignee" in args:
            bead["assignee"] = args[args.index("--assignee") + 1]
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

	// fakeLotan records its argv to $FAKE_LOTAN_LOG (when set) and reports a
	// durable commit: the tracker identity is lotan's to resolve.
	const fakeLotan = `#!/usr/bin/env python3
import json, os, sys
if os.environ.get("FAKE_LOTAN_LOG"):
    with open(os.environ["FAKE_LOTAN_LOG"], "a") as f:
        f.write(" ".join(sys.argv[1:]) + "\n")
print(json.dumps({"durable": True, "reason": ""}))
`
	// setup makes a repository whose committed policy still carries a local
	// [tracker] shape (which nothing reads any more), a fake bd and a fake
	// lotan on PATH.
	setup := func(t *testing.T, beads map[string]map[string]any) (repo, binDir, statePath string) {
		t.Helper()
		tmp := t.TempDir()
		repo = filepath.Join(tmp, "repo")
		if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte("[tracker]\nshape = \"local\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		binDir = filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBD), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "lotan"), []byte(fakeLotan), 0o755); err != nil {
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
		// Isolate PATH so lotan is not found and fake bd is used.
		// HOME defaults to a per-test temp dir so the script never inspects the
		// operator's real ~/.lotan/handoffs; extraEnv can override it.
		env := []string{
			"HOME=" + t.TempDir(),
			"PATH=" + binDir + string(os.PathListSeparator) + "/usr/bin:/bin",
			"FAKE_BD_STATE=" + statePath,
			"TEVEL_SHACHAR_BIN=",
			"LOTAN_BIN=",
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

	installLotan := func(t *testing.T, dir, name string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(fakeLotan), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	readBead := func(t *testing.T, statePath, id string) (status, assignee string) {
		t.Helper()
		raw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var st struct {
			Beads map[string]struct {
				Status   string `json:"status"`
				Assignee string `json:"assignee"`
			} `json:"beads"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			t.Fatal(err)
		}
		return st.Beads[id].Status, st.Beads[id].Assignee
	}
	heldBead := func(id, assignee string) map[string]map[string]any {
		return map[string]map[string]any{
			id: {"id": id, "status": "in_progress", "assignee": assignee, "labels": []string{}},
		}
	}

	t.Run("replicate invokes lotan tracker commit via LOTAN_BIN or PATH", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			// install places the fake binary and returns the extra env.
			install func(t *testing.T, binDir, logPath string) []string
		}{
			{"LOTAN_BIN override", func(t *testing.T, binDir, logPath string) []string {
				bin := installLotan(t, filepath.Join(filepath.Dir(binDir), "elsewhere"), "custom-lotan")
				return []string{"LOTAN_BIN=" + bin, "FAKE_LOTAN_LOG=" + logPath}
			}},
			{"lotan on PATH", func(t *testing.T, binDir, logPath string) []string {
				installLotan(t, binDir, "lotan")
				return []string{"FAKE_LOTAN_LOG=" + logPath}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, binDir, statePath := setup(t, heldBead("lotan-l1", "aaron"))
				logPath := filepath.Join(filepath.Dir(statePath), "lotan.log")
				env := tc.install(t, binDir, logPath)
				code, out := run(t, repo, binDir, statePath, env, "claim", "--bead", "lotan-l1")
				if code != 0 {
					t.Fatalf("claim exited %d:\n%s", code, out)
				}
				logged, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatalf("fake lotan was not invoked: %v\n%s", err, out)
				}
				if got := string(logged); !strings.HasPrefix(got, "tracker commit --repo ") || !strings.Contains(got, "--bead lotan-l1") {
					t.Fatalf("lotan argv = %q, want tracker commit ... --bead lotan-l1", got)
				}
			})
		}
	})

	t.Run("without lotan the claim fails closed as identity-unavailable and probes nothing", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			lotan  string // the binary left at binDir/lotan; "" removes it
			reason string
		}{
			{"no lotan binary", "", "lotan-unavailable"},
			{"lotan too old", "#!/bin/sh\necho 'usage: lotan'\n", "lotan-too-old"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, binDir, statePath := setup(t, heldBead("lotan-p1", "aaron"))
				if err := os.Remove(filepath.Join(binDir, "lotan")); err != nil {
					t.Fatal(err)
				}
				if tc.lotan != "" {
					if err := os.WriteFile(filepath.Join(binDir, "lotan"), []byte(tc.lotan), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				calls := filepath.Join(t.TempDir(), "bd-calls.log")
				code, out := run(t, repo, binDir, statePath, []string{"FAKE_BD_CALL_LOG=" + calls}, "claim", "--bead", "lotan-p1")
				var doc struct {
					Replicated bool   `json:"replicated"`
					Reason     string `json:"reason"`
					Failure    string `json:"failure"`
				}
				if err := json.Unmarshal([]byte(out), &doc); err != nil {
					t.Fatalf("claim printed %q: %v", out, err)
				}
				if code != 2 || doc.Replicated || doc.Reason != "identity-unavailable" || !strings.Contains(doc.Failure, tc.reason) {
					t.Fatalf("claim = exit %d %+v, want exit 2, not replicated, identity-unavailable after %s", code, doc, tc.reason)
				}
				logged, err := os.ReadFile(calls)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(logged), "dolt") {
					t.Fatalf("bd calls %q include a dolt probe; the fallback must probe nothing", logged)
				}
			})
		}
	})

	t.Run("hub lease actor applies only to the leased bead", func(t *testing.T) {
		// Real hub-leased panes export BEADS_ACTOR=lotan-hub alongside the lease.
		leaseFor := func(run, envLog string) []string {
			return []string{"LOTAN_HUB_LEASE=lease-3", "BEADS_ACTOR=lotan-hub", "LOTAN_RUN=" + run, "FAKE_BD_ENV_LOG=" + envLog}
		}
		repo, binDir, statePath := setup(t, heldBead("lotan-g1", "lotan-hub"))
		envLog := filepath.Join(t.TempDir(), "bd-env.jsonl")
		code, out := run(t, repo, binDir, statePath, leaseFor("lotan-other", envLog), "close", "--bead", "lotan-g1")
		if code != 4 || !strings.Contains(out, "close-failed") {
			t.Fatalf("close under another bead's lease = exit %d:\n%s\nwant exit 4 close-failed", code, out)
		}
		raw, err := os.ReadFile(envLog)
		if err != nil {
			t.Fatalf("fake bd did not record the foreign close: %v", err)
		}
		if got := string(raw); !strings.Contains(got, `"beads_actor": ""`) || strings.Contains(got, "lotan-hub") {
			t.Fatalf("foreign bead's bd call kept the hub actor:\n%s", got)
		}
		if err := os.Remove(envLog); err != nil {
			t.Fatal(err)
		}
		if code, out := run(t, repo, binDir, statePath, leaseFor("lotan-g1", envLog), "close", "--bead", "lotan-g1"); code != 0 {
			t.Fatalf("close under its own lease exited %d:\n%s", code, out)
		}
		raw, err = os.ReadFile(envLog)
		if err != nil {
			t.Fatalf("fake bd did not record the leased close: %v", err)
		}
		if got := string(raw); !strings.Contains(got, "--actor=lotan-hub") || !strings.Contains(got, `"beads_actor": "lotan-hub"`) {
			t.Fatalf("leased bead's bd call did not act as lotan-hub:\n%s", got)
		}
		if status, _ := readBead(t, statePath, "lotan-g1"); status != "closed" {
			t.Fatalf("lotan-g1 status = %q, want closed", status)
		}
	})

	t.Run("release to open clears the assignee", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			assignee string
			env      []string
		}{
			{"local assignee", "aaron", nil},
			{"hub assignee", "lotan-hub", []string{"LOTAN_HUB_LEASE=lease-4", "BEADS_ACTOR=lotan-hub"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, binDir, statePath := setup(t, heldBead("lotan-r1", tc.assignee))
				note := filepath.Join(t.TempDir(), "note.md")
				if err := os.WriteFile(note, []byte("handing back\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				code, out := run(t, repo, binDir, statePath, tc.env, "release", "--bead", "lotan-r1", "--status", "open", "--note-file", note)
				if code != 0 {
					t.Fatalf("release exited %d:\n%s", code, out)
				}
				if status, assignee := readBead(t, statePath, "lotan-r1"); status != "open" || assignee != "" {
					t.Fatalf("after release status=%q assignee=%q, want open and empty", status, assignee)
				}
			})
		}
	})

	// Bead-close handoff cleanup: HOME is pointed at a per-case temp dir.
	const handoffBead = "lotan-l18ck.2"
	closeWithHome := func(t *testing.T, home string) (int, string) {
		t.Helper()
		repo, binDir, statePath := setup(t, heldBead(handoffBead, "aaron"))
		return run(t, repo, binDir, statePath, []string{"HOME=" + home}, "close", "--bead", handoffBead)
	}
	writeFile := func(t *testing.T, path, content string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	exists := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}
	handoffDoc := func(beadLine string) string {
		return "---\nschema: 1\n" + beadLine + "\ncreated: 2026-01-02\n---\n# Handoff\n"
	}

	type closeResult struct {
		HandoffsRemoved      []string `json:"handoffs_removed"`
		HandoffCleanupErrors []string `json:"handoff_cleanup_errors"`
	}
	decodeClose := func(t *testing.T, out string) closeResult {
		t.Helper()
		var res closeResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("close output is not JSON: %v\n%s", err, out)
		}
		return res
	}

	t.Run("close removes only handoffs whose frontmatter bead matches exactly", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			rel     string
			content string
			removed bool
		}{
			{"active unquoted", "proj/a.md", handoffDoc("bead: lotan-l18ck.2"), true},
			{"archived unquoted", "proj/archive/a.md", handoffDoc("bead: lotan-l18ck.2"), true},
			{"double quoted", "proj/dq.md", handoffDoc(`bead: "lotan-l18ck.2"`), true},
			{"single quoted", "proj/sq.md", handoffDoc("bead: 'lotan-l18ck.2'"), true},
			{"inline comment and CRLF", "proj/c.md", "---\r\nbead: lotan-l18ck.2 # note\r\n...\r\nbody\r\n", true},
			{"longer sibling id", "proj/p1.md", handoffDoc("bead: lotan-l18ck.20"), false},
			{"shorter parent id", "proj/p2.md", handoffDoc("bead: lotan-l18ck"), false},
			{"quoted child sub-bead id in archive", "proj/archive/p3.md", handoffDoc(`bead: "lotan-l18ck.2.1"`), false},
			{"no frontmatter", "proj/nofm.md", "bead: lotan-l18ck.2\n# Handoff\n", false},
			{"bead only in body", "proj/body.md", "---\nschema: 1\n---\nbead: lotan-l18ck.2\n", false},
			{"nested bead key", "proj/nested.md", handoffDoc("meta:\n  bead: lotan-l18ck.2"), false},
			{"unterminated frontmatter", "proj/unterminated.md", "---\nbead: lotan-l18ck.2\n# Handoff, no closing delimiter\n", false},
			{"closing delimiter beyond read cap", "proj/capped.md", "---\nbead: lotan-l18ck.2\npad: " + strings.Repeat("x", 9000) + "\n---\n", false},
			{"bead value cut by read cap", "proj/cut.md", "---\npad: " + strings.Repeat("x", 8192-len("---\npad: \nbead: lotan-l18ck.2")) + "\nbead: lotan-l18ck.20\n---\n", false},
			{"delimiters with trailing whitespace", "proj/ws.md", "--- \nbead: lotan-l18ck.2\n---\t\nbody\n", true},
			{"non-md file", "proj/a.txt", handoffDoc("bead: lotan-l18ck.2"), false},
			{"too deep", "proj/archive/old/deep.md", handoffDoc("bead: lotan-l18ck.2"), false},
			{"no project dir", "loose.md", handoffDoc("bead: lotan-l18ck.2"), false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				path := writeFile(t, filepath.Join(home, ".lotan", "handoffs", filepath.FromSlash(tc.rel)), tc.content)
				code, out := closeWithHome(t, home)
				if code != 0 {
					t.Fatalf("close exited %d:\n%s", code, out)
				}
				if got := !exists(path); got != tc.removed {
					t.Fatalf("removed = %v, want %v\n%s", got, tc.removed, out)
				}
				res := decodeClose(t, out)
				wantRemoved := []string(nil)
				if tc.removed {
					wantRemoved = []string{path}
				}
				if !slices.Equal(res.HandoffsRemoved, wantRemoved) {
					t.Fatalf("handoffs_removed = %v, want %v\n%s", res.HandoffsRemoved, wantRemoved, out)
				}
				if len(res.HandoffCleanupErrors) != 0 {
					t.Fatalf("unexpected handoff_cleanup_errors: %v\n%s", res.HandoffCleanupErrors, out)
				}
			})
		}
	})

	t.Run("close without a handoffs directory omits cleanup keys", func(t *testing.T) {
		code, out := closeWithHome(t, t.TempDir())
		if code != 0 {
			t.Fatalf("close exited %d:\n%s", code, out)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatalf("close output is not JSON: %v\n%s", err, out)
		}
		for _, key := range []string{"handoffs_removed", "handoff_cleanup_errors"} {
			if _, ok := raw[key]; ok {
				t.Fatalf("close output has unexpected key %q:\n%s", key, out)
			}
		}
	})

	t.Run("close refuses symlinks and leaves their targets untouched", func(t *testing.T) {
		const match = "bead: lotan-l18ck.2"
		for _, tc := range []struct {
			name string
			// seed returns the external target file that must survive.
			seed func(t *testing.T, home, external string) string
		}{
			{"symlinked leaf file", func(t *testing.T, home, external string) string {
				target := writeFile(t, filepath.Join(external, "t.md"), handoffDoc(match))
				if err := os.MkdirAll(filepath.Join(home, ".lotan", "handoffs", "proj"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(home, ".lotan", "handoffs", "proj", "link.md")); err != nil {
					t.Fatal(err)
				}
				return target
			}},
			{"symlinked archive dir", func(t *testing.T, home, external string) string {
				target := writeFile(t, filepath.Join(external, "t.md"), handoffDoc(match))
				if err := os.MkdirAll(filepath.Join(home, ".lotan", "handoffs", "proj"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, filepath.Join(home, ".lotan", "handoffs", "proj", "archive")); err != nil {
					t.Fatal(err)
				}
				return target
			}},
			{"symlinked project dir", func(t *testing.T, home, external string) string {
				target := writeFile(t, filepath.Join(external, "t.md"), handoffDoc(match))
				if err := os.MkdirAll(filepath.Join(home, ".lotan", "handoffs"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, filepath.Join(home, ".lotan", "handoffs", "proj")); err != nil {
					t.Fatal(err)
				}
				return target
			}},
			{"symlinked handoffs root", func(t *testing.T, home, external string) string {
				target := writeFile(t, filepath.Join(external, "proj", "t.md"), handoffDoc(match))
				if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(external, filepath.Join(home, ".lotan", "handoffs")); err != nil {
					t.Fatal(err)
				}
				return target
			}},
			{"symlinked .lotan dir", func(t *testing.T, home, external string) string {
				target := writeFile(t, filepath.Join(external, "handoffs", "proj", "t.md"), handoffDoc(match))
				if err := os.Symlink(external, filepath.Join(home, ".lotan")); err != nil {
					t.Fatal(err)
				}
				return target
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				target := tc.seed(t, home, t.TempDir())
				code, out := closeWithHome(t, home)
				if code != 0 {
					t.Fatalf("close exited %d:\n%s", code, out)
				}
				if raw, err := os.ReadFile(target); err != nil || string(raw) != handoffDoc(match) {
					t.Fatalf("symlink target was touched: err=%v content=%q", err, raw)
				}
				res := decodeClose(t, out)
				if len(res.HandoffsRemoved) != 0 || len(res.HandoffCleanupErrors) == 0 {
					t.Fatalf("want a refusal in handoff_cleanup_errors and nothing removed:\n%s", out)
				}
			})
		}
	})

	t.Run("handoff cleanup errors never change close's exit code", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("directory permissions do not bind root")
		}
		home := t.TempDir()
		root := filepath.Join(home, ".lotan", "handoffs")
		locked := filepath.Join(root, "locked")
		stuck := writeFile(t, filepath.Join(locked, "stuck.md"), handoffDoc("bead: "+handoffBead))
		free := writeFile(t, filepath.Join(root, "open", "free.md"), handoffDoc("bead: "+handoffBead))
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

		code, out := closeWithHome(t, home)
		if code != 0 {
			t.Fatalf("close exited %d:\n%s", code, out)
		}
		if !exists(stuck) || exists(free) {
			t.Fatalf("stuck exists=%v (want true), free exists=%v (want false)\n%s", exists(stuck), exists(free), out)
		}
		res := decodeClose(t, out)
		if len(res.HandoffsRemoved) != 1 || res.HandoffsRemoved[0] != free {
			t.Fatalf("handoffs_removed = %v, want [%s]\n%s", res.HandoffsRemoved, free, out)
		}
		if len(res.HandoffCleanupErrors) != 1 || !strings.Contains(res.HandoffCleanupErrors[0], locked) {
			t.Fatalf("handoff_cleanup_errors = %v, want one error naming the locked dir\n%s", res.HandoffCleanupErrors, out)
		}
	})
}
