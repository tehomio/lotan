package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/update"
)

// rollbackHostState points the host rollback state at a private directory and
// captures one snapshot of a stand-in binary into it.
func rollbackHostState(t *testing.T) update.SnapshotManifest {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe := filepath.Join(t.TempDir(), "lotan")
	if err := os.WriteFile(exe, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := update.CaptureSnapshot(update.SnapshotOptions{Version: "1.2.0", ExePath: exe})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRollbackHostStatusListAndClearHold(t *testing.T) {
	snap := rollbackHostState(t)

	code, out, errOut := runCapture(t, "--json", "rollback", "status", "--host")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["schema"] != "lotan.rollback/v1" || doc["target"] != "host" ||
		doc["held"] != false || doc["snapshots"] != float64(1) || doc["latest_snapshot"].(map[string]any)["snapshot_id"] != snap.SnapshotID {
		t.Fatalf("status = exit %d %v stderr %q", code, doc, errOut)
	}

	if err := update.WriteHold(update.RollbackHold{BlockedVersion: "1.3.0", RestoredVersion: "1.2.0", SnapshotID: snap.SnapshotID, Reason: "health failed"}); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runCapture(t, "rollback", "status", "--host")
	if code != exitOK || !strings.Contains(out, "hold: version 1.3.0 is blocked, restored 1.2.0: health failed") {
		t.Fatalf("held status = exit %d %q", code, out)
	}
	code, out, _ = runCapture(t, "--json", "rollback", "list", "--host")
	doc = decodeDoc(t, out)
	if code != exitOK || len(doc["snapshots"].([]any)) != 1 {
		t.Fatalf("list = exit %d %v", code, doc)
	}

	code, out, _ = runCapture(t, "--json", "rollback", "clear-hold", "--host")
	doc = decodeDoc(t, out)
	if code != exitOK || doc["cleared"] != true || doc["hold"].(map[string]any)["blocked_version"] != "1.3.0" {
		t.Fatalf("clear-hold = exit %d %v", code, doc)
	}
	if _, held, err := update.ReadHold(); err != nil || held {
		t.Fatalf("hold after clear: held=%v err=%v", held, err)
	}
	code, out, _ = runCapture(t, "--json", "rollback", "clear-hold", "--host")
	if doc = decodeDoc(t, out); code != exitOK || doc["cleared"] != false {
		t.Fatalf("second clear-hold = exit %d %v", code, doc)
	}
}

func TestRollbackHostApplyRestoresASnapshotAndPinsTheRunningVersion(t *testing.T) {
	updateSetVersion(t, "1.3.0")
	// hostApply refreshes installed services for the restored binary: keep that off the real host.
	daemonHome(t)
	installFakeDaemons(t)
	var got []update.RollbackRequest
	old := rollbackHost
	t.Cleanup(func() { rollbackHost = old })
	rollbackHost = func(_ context.Context, req update.RollbackRequest) (update.RollbackResult, error) {
		got = append(got, req)
		return update.RollbackResult{SnapshotID: "s1", RestoredVersion: "1.2.0", BlockedVersion: req.BlockedVersion, Exe: "/bin/lotan",
			RolledBack: true, AssetsReset: true, HealthOK: true, HoldWritten: true}, nil
	}
	code, out, errOut := runCapture(t, "--json", "rollback", "apply", "--host", "--snapshot", "s1", "--reason", "bad release")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["rolled_back"] != true || doc["restored_version"] != "1.2.0" || doc["blocked_version"] != "1.3.0" {
		t.Fatalf("apply = exit %d %v stderr %q", code, doc, errOut)
	}
	if len(got) != 1 || got[0].SnapshotID != "s1" || got[0].BlockedVersion != "1.3.0" || got[0].Reason != "bad release" {
		t.Fatalf("request = %+v", got)
	}

	rollbackHost = func(context.Context, update.RollbackRequest) (update.RollbackResult, error) {
		return update.RollbackResult{SnapshotID: "s1", FailedRollback: true, Error: "verify failed"}, errors.New("rollback failed post-restore verification")
	}
	code, out, errOut = runCapture(t, "--json", "rollback", "apply", "--host")
	doc = decodeDoc(t, out)
	if code != exitHubRefused || doc["failed_rollback"] != true || doc["error"] != "verify failed" || !strings.Contains(errOut, "post-restore verification") {
		t.Fatalf("failed apply = exit %d %v stderr %q", code, doc, errOut)
	}
}

const rollbackSoaksReply = `{"hubRepoId":"r1","soaks":[` +
	`{"soakId":"sk-3","adapter":"staging","deploySha":"c3","previousSha":"c2","status":"soaking"},` +
	`{"soakId":"sk-2","adapter":"prod","deploySha":"c2","previousSha":"c1","status":"rolled_back","rollbackReason":"smoke"},` +
	`{"soakId":"sk-1","adapter":"prod","deploySha":"c1","previousSha":"c0","status":"healthy"}]}`

func TestRollbackHubStatusAndList(t *testing.T) {
	hub := startRoutedHub(t, map[string]fakeHubReply{
		"GET /api/v1/repos/r1/soaks":         {http.StatusOK, rollbackSoaksReply},
		"GET /api/v1/repos/r1/release-train": {http.StatusOK, `{"hubRepoId":"r1","mode":"patch-only","deployHold":true,"releaseHold":true,"holdReason":"rollback of c2"}`},
	})
	code, out, errOut := runCapture(t, "--json", "rollback", "status", "--hub-repo", "r1", "--adapter", "prod")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["deploy_hold"] != true || doc["soaks"] != float64(2) || doc["adapter"] != "prod" ||
		doc["latest_soak"].(map[string]any)["soak_id"] != "sk-2" {
		t.Fatalf("status = exit %d %v stderr %q", code, doc, errOut)
	}
	code, out, _ = runCapture(t, "--json", "rollback", "list", "--hub-repo", "r1", "--limit", "3")
	doc = decodeDoc(t, out)
	if code != exitOK || len(doc["soaks"].([]any)) != 3 {
		t.Fatalf("list = exit %d %v", code, doc)
	}
	if reqs := hub.requests(); reqs[len(reqs)-1].uri != "/api/v1/repos/r1/soaks?limit=3" {
		t.Errorf("list request = %+v", reqs[len(reqs)-1])
	}
}

// TestRollbackHubListAdapterFilterReadsTheHubMaximum pins that the adapter
// filter (which the hub cannot apply) runs over the hub's largest page and the
// limit truncates the filtered result, so a busy neighbouring adapter cannot
// hide the named one's soaks.
func TestRollbackHubListAdapterFilterReadsTheHubMaximum(t *testing.T) {
	hub := startRoutedHub(t, map[string]fakeHubReply{"GET /api/v1/repos/r1/soaks": {http.StatusOK,
		`{"soaks":[{"soakId":"s5","adapter":"web","status":"healthy"},{"soakId":"s4","adapter":"web","status":"healthy"},` +
			`{"soakId":"s3","adapter":"prod","status":"healthy"},{"soakId":"s2","adapter":"prod","status":"healthy"},{"soakId":"s1","adapter":"prod","status":"healthy"}]}`}})
	code, out, errOut := runCapture(t, "--json", "rollback", "list", "--hub-repo", "r1", "--adapter", "prod", "--limit", "2")
	doc := decodeDoc(t, out)
	soaks, _ := doc["soaks"].([]any)
	if code != exitOK || errOut != "" || len(soaks) != 2 || soaks[0].(map[string]any)["soak_id"] != "s3" || soaks[1].(map[string]any)["soak_id"] != "s2" {
		t.Fatalf("list = exit %d %v stderr %q", code, doc, errOut)
	}
	if reqs := hub.requests(); reqs[len(reqs)-1].uri != "/api/v1/repos/r1/soaks?limit=500" {
		t.Errorf("list request = %+v, want the hub's maximum page", reqs[len(reqs)-1])
	}
}

func TestRollbackHubApplyPicksTheAdaptersNewestSoakNotYetRolledBack(t *testing.T) {
	hub := startRoutedHub(t, map[string]fakeHubReply{
		"GET /api/v1/repos/r1/soaks": {http.StatusOK, rollbackSoaksReply},
		"POST /api/v1/repos/r1/rollback": {http.StatusOK, `{"soak":{"soakId":"sk-1","adapter":"prod","deploySha":"c1","previousSha":"c0","status":"rolled_back"},` +
			`"rollback":{"exitCode":0},"verify":{"exitCode":0}}`},
	})
	code, out, errOut := runCapture(t, "--json", "rollback", "apply", "--hub-repo", "r1", "--adapter", "prod", "--reason", "regression")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["rolled_back"] != true || doc["verify_exit_code"] != float64(0) || doc["soak"].(map[string]any)["soak_id"] != "sk-1" {
		t.Fatalf("apply = exit %d %v stderr %q", code, doc, errOut)
	}
	reqs := hub.requests()
	post := reqs[len(reqs)-1]
	if post.method != "POST" || post.uri != "/api/v1/repos/r1/rollback" || !jsonEqual(t, post.body, `{"soakId":"sk-1","reason":"regression"}`) {
		t.Fatalf("rollback request = %+v", post)
	}

	// An adapter with every soak already rolled back has nothing to roll back.
	code, _, errOut = runCapture(t, "rollback", "apply", "--hub-repo", "r1", "--adapter", "unknown")
	if code != exitHubRefused || !strings.Contains(errOut, `no deploy soak of adapter "unknown"`) {
		t.Fatalf("unknown adapter = exit %d stderr %q", code, errOut)
	}
	// A hub refusal exits 1 with its reason.
	startRoutedHub(t, map[string]fakeHubReply{"POST /api/v1/repos/r1/rollback": {http.StatusConflict, `{"error":"no-rollback-command","message":"no rollback_command"}`}})
	code, _, errOut = runCapture(t, "rollback", "apply", "--hub-repo", "r1", "--soak-id", "sk-1")
	if code != exitHubRefused || !strings.Contains(errOut, "no-rollback-command") {
		t.Fatalf("refused = exit %d stderr %q", code, errOut)
	}
}

func TestRollbackHubClearHoldLiftsBothHolds(t *testing.T) {
	hub := startRoutedHub(t, map[string]fakeHubReply{
		"POST /api/v1/repos/r1/release-train/holds": {http.StatusOK, `{"hubRepoId":"r1","mode":"patch-only","deployHold":false,"releaseHold":false}`},
	})
	code, out, errOut := runCapture(t, "--json", "rollback", "clear-hold", "--hub-repo", "r1", "--reason", "fixed forward")
	doc := decodeDoc(t, out)
	if code != exitOK || errOut != "" || doc["cleared"] != true || doc["deploy_hold"] != false || doc["release_hold"] != false {
		t.Fatalf("clear-hold = exit %d %v stderr %q", code, doc, errOut)
	}
	if reqs := hub.requests(); len(reqs) != 1 || !jsonEqual(t, reqs[0].body, `{"deployHold":false,"releaseHold":false,"reason":"fixed forward"}`) {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestRollbackRefusesMalformedCommandsBeforeActing(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{}`)
	rollbackHostState(t)
	old := rollbackHost
	t.Cleanup(func() { rollbackHost = old })
	rollbackHost = func(context.Context, update.RollbackRequest) (update.RollbackResult, error) {
		t.Error("a malformed command reached the host rollback")
		return update.RollbackResult{}, nil
	}
	for _, args := range [][]string{
		{"rollback"},
		{"rollback", "frobnicate", "--host"},
		{"rollback", "status"},                                                        // no target
		{"rollback", "status", "--host", "--hub-repo", "r1"},                          // both targets
		{"rollback", "status", "--host", "--adapter", "prod"},                         // hub-only flag
		{"rollback", "apply", "--hub-repo", "r1", "--snapshot", "s1"},                 // host-only flag
		{"rollback", "apply", "--hub-repo", "r1", "--adapter", "a", "--soak-id", "s"}, // exclusive
		{"rollback", "status", "--host", "--reason", "x"},                             // --reason is apply's
		{"rollback", "list", "--host", "--limit", "0"},
		{"rollback", "list", "--host", "extra"},
		{"rollback", "clear-hold", "--host", "--reason", "x"}, // a host hold takes no reason
		{"rollback", "status", "--host", "--hub-repo", "  "},  // blank still names both targets
	} {
		if code, out, _ := runCapture(t, args...); code != exitUsage || out != "" {
			t.Errorf("%q = exit %d stdout %q, want exit %d", args, code, out, exitUsage)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 0 {
		t.Fatalf("the hub took %d request(s), want 0", hits)
	}
}
