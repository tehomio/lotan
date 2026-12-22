package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// actionHubRecorder is an httptest hub that records each request and answers
// with the configured status and body.
type actionHubRecorder struct {
	mu     sync.Mutex
	method string
	uri    string
	auth   string
	body   string
	hits   int
	status int
	reply  string
}

func startActionHub(t *testing.T, status int, reply string) *actionHubRecorder {
	t.Helper()
	rec := &actionHubRecorder{status: status, reply: reply}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.method, rec.uri, rec.auth, rec.body = r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b)
		rec.hits++
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rec.status)
		_, _ = io.WriteString(w, rec.reply)
	}))
	t.Cleanup(ts.Close)
	writeHubConfig(t, strings.TrimPrefix(ts.URL, "http://"), true)
	return rec
}

func (r *actionHubRecorder) got() (method, uri, auth, body string, hits int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.method, r.uri, r.auth, r.body, r.hits
}

func TestSupervisorServerActionsSendTheHubRequestAndPrintItsReply(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantMethod string
		wantURI    string
		wantBody   string // JSON; "" means no body
		reply      string
		wantText   string
	}{
		{
			name: "bead create", wantMethod: "POST", wantURI: "/api/v1/repos/hub%2F1/beads",
			args:     []string{"bead", "create", "--hub-repo", "hub/1", "--title", "Fix it", "--priority", "1", "--label", "a", "--label", "b", "--parent", "p-1", "--blocked-by", "x-1", "--target-host", "box", "--target-tag", "gpu", "--drain", "--description", "why"},
			wantBody: `{"title":"Fix it","description":"why","priority":1,"labels":["a","b"],"parent":"p-1","blockedBy":["x-1"],"targetHost":"box","targetTags":["gpu"],"drain":true}`,
			reply:    `{"bead":{"id":"b-7","title":"Fix it","status":"open"},"drain":{"beadId":"b-7"}}`, wantText: "created b-7: Fix it (drained)",
		},
		{
			name: "bead update", wantMethod: "PATCH", wantURI: "/api/v1/repos/r1/beads/b-7",
			args:     []string{"bead", "update", "--hub-repo", "r1", "--add-label", "l", "--remove-label", "m", "--note", "n", "--block", "waiting", "--dep", "d-1", "--dep", "d-2:parent-child", "b-7"},
			wantBody: `{"addLabels":["l"],"removeLabels":["m"],"note":"n","block":"waiting","deps":[{"dependsOn":"d-1","type":"blocks"},{"dependsOn":"d-2","type":"parent-child"}]}`,
			reply:    `{"id":"b-7","title":"t","status":"blocked"}`, wantText: "updated b-7 (blocked)",
		},
		{
			name: "bead close", wantMethod: "POST", wantURI: "/api/v1/repos/r1/beads/b-7/close",
			args: []string{"bead", "close", "--hub-repo", "r1", "--reason", "done", "b-7"}, wantBody: `{"reason":"done"}`,
			reply: `{"id":"b-7","status":"closed"}`, wantText: "closed b-7",
		},
		{
			name: "bead unblock", wantMethod: "POST", wantURI: "/api/v1/repos/r1/beads/b-7/unblock",
			args:     []string{"bead", "unblock", "--hub-repo", "r1", "--reason", "#3553 merged", "--approval", "ap-1", "b-7"},
			wantBody: `{"reason":"#3553 merged","approvalId":"ap-1"}`,
			reply:    `{"id":"b-7","status":"open","removedLabels":["needs-human"],"abortedLease":"l-1"}`,
			wantText: "unblocked b-7 (open); removed needs-human; aborted lease l-1",
		},
		{
			name: "pr list", wantMethod: "GET", wantURI: "/api/v1/repos/r1/prs",
			args:  []string{"pr", "list", "--hub-repo", "r1"},
			reply: `{"hubRepoId":"r1","mode":"patch-only","releaseHold":false,"prs":[{"number":12,"title":"feat x","headSha":"abc","classification":"capability","mergeAllowed":false,"blockedReason":"patch-only"}]}`, wantText: "#12 feat x [capability] abc held: patch-only",
		},
		{
			name: "pr merge", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/merge",
			args:     []string{"pr", "merge", "--hub-repo", "r1", "--head-sha", "abc", "--method", "rebase", "--bead", "b-7", "12"},
			wantBody: `{"headSha":"abc","method":"rebase","beadId":"b-7"}`,
			reply:    `{"merged":true,"number":12,"method":"rebase"}`, wantText: "merged #12 (rebase)",
		},
		{
			name: "pr closeout", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/closeout",
			args: []string{"pr", "closeout", "--hub-repo", "r1", "--head-sha", "abc", "12"}, wantBody: `{"headSha":"abc"}`,
			reply: `{"accepted":true,"number":12}`, wantText: "closeout of #12 accepted",
		},
		{
			name: "deploy run", wantMethod: "POST", wantURI: "/api/v1/repos/r1/deploy",
			args:     []string{"deploy", "run", "--hub-repo", "r1", "--adapter", "prod", "--bead", "b-7", "--changed-file", "a.go", "--changed-file", "b.go", "--approval", "ap-1"},
			wantBody: `{"adapter":"prod","beadId":"b-7","changedFiles":["a.go","b.go"],"approvalId":"ap-1"}`,
			reply:    `{"adapter":"prod","exitCode":0,"durationMs":2000}`, wantText: "deployed with adapter prod: exit 0 in 2s",
		},
		{
			name: "release-train status", wantMethod: "GET", wantURI: "/api/v1/repos/r1/release-train",
			args:     []string{"release-train", "status", "--hub-repo", "r1"},
			reply:    `{"hubRepoId":"r1","mode":"patch-only","deployHold":true,"releaseHold":false,"holdReason":"freeze","heldPrs":[{"number":3,"title":"feat y","classification":"capability","blockedReason":"patch-only","syncStatus":"conflict","syncError":"merge conflict"}],"dependencyPrs":[{"number":4,"depBumpKind":"patch"},{"number":5,"depBumpKind":"major"}]}`,
			wantText: "r1: mode patch-only, deploy hold true, release hold false (freeze)\nheld #3 feat y [capability]: patch-only sync: conflict (merge conflict)\n2 pending dependency PR(s)",
		},
		{
			name: "pr list deps", wantMethod: "GET", wantURI: "/api/v1/repos/r1/prs?kind=dependencies",
			args:     []string{"pr", "list", "--hub-repo", "r1", "--deps"},
			reply:    `{"mode":"patch-only","releaseHold":false,"prs":[{"number":4,"title":"bump","headSha":"def","classification":"unclassified","mergeAllowed":false,"blockedReason":"patch-only","depBumpKind":"patch","readyToMerge":false,"notReadyReason":"ci-pending","syncStatus":"synced"}]}`,
			wantText: "#4 bump [unclassified] def held: patch-only dep:patch not-ready: ci-pending sync: synced",
		},
		{
			name: "pr list held", wantMethod: "GET", wantURI: "/api/v1/repos/r1/prs?kind=held",
			args:  []string{"pr", "list", "--hub-repo", "r1", "--held"},
			reply: `{"mode":"patch-only","releaseHold":false,"prs":[]}`, wantText: "0 open PR(s)",
		},
		{
			name: "pr merge override", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/merge",
			args:     []string{"pr", "merge", "--hub-repo", "r1", "--head-sha", "abc", "--override", "12"},
			wantBody: `{"headSha":"abc","override":true}`,
			reply:    `{"merged":true,"number":12,"method":"squash"}`, wantText: "merged #12 (squash)",
		},
		{
			name: "pr update-branch", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/update-branch",
			args:     []string{"pr", "update-branch", "--hub-repo", "r1", "--head-sha", "abc", "12"},
			wantBody: `{"headSha":"abc"}`,
			reply:    `{"updated":true,"number":12,"headSha":"abc"}`, wantText: "branch of #12 updated at abc",
		},
		{
			name: "release-train open", wantMethod: "POST", wantURI: "/api/v1/repos/r1/release-train/open",
			args: []string{"release-train", "open", "--hub-repo", "r1", "--note", "go"}, wantBody: `{"note":"go"}`,
			reply: `{"hubRepoId":"r1","mode":"accepting-capabilities"}`, wantText: "mode accepting-capabilities",
		},
		{
			name: "release-train hold", wantMethod: "POST", wantURI: "/api/v1/repos/r1/release-train/holds",
			args:     []string{"release-train", "hold", "--hub-repo", "r1", "--deploy-hold", "--release-hold=false", "--reason", "freeze"},
			wantBody: `{"deployHold":true,"releaseHold":false,"reason":"freeze"}`,
			reply:    `{"hubRepoId":"r1","mode":"patch-only","deployHold":true}`, wantText: "deploy hold true, release hold false",
		},
		{
			name: "branch reset", wantMethod: "POST", wantURI: "/api/v1/clients/c-1/reset-branch",
			args:     []string{"branch", "reset", "--client", "c-1", "--branch", "sched/x", "--base-ref", "origin/dev", "--reason", "dirty", "--override"},
			wantBody: `{"branch":"sched/x","baseRef":"origin/dev","reason":"dirty","override":true}`,
			reply:    `{"reset":true,"headSha":"abc","branch":"sched/x","baseRef":"origin/dev","resets":2,"maxResets":3}`, wantText: "reset sched/x to origin/dev at abc (reset 2 of 3)",
		},
		{
			name: "audit", wantMethod: "GET", wantURI: "/api/v1/audit?action=deploy&hub_repo_id=r1&limit=5&since=2026-01-02T03%3A04%3A05Z",
			args:  []string{"audit", "--hub-repo", "r1", "--action", "deploy", "--since", "2026-01-02T03:04:05Z", "--limit", "5"},
			reply: `{"entries":[{"at":"2026-01-02T03:04:06Z","actorName":"sup","action":"deploy","target":"b-7","outcome":"denied","reason":"hold"}]}`, wantText: "2026-01-02T03:04:06Z sup deploy b-7 denied: hold",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := startActionHub(t, http.StatusOK, tc.reply)

			code, out, errOut := runCapture(t, append([]string{"supervisor"}, tc.args...)...)
			if code != exitOK || errOut != "" {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			if !strings.Contains(out, tc.wantText) {
				t.Errorf("text output %q lacks %q", out, tc.wantText)
			}
			method, uri, auth, body, _ := hub.got()
			if method != tc.wantMethod || uri != tc.wantURI {
				t.Errorf("request = %s %s, want %s %s", method, uri, tc.wantMethod, tc.wantURI)
			}
			if auth != "Bearer "+supervisorTestToken {
				t.Errorf("Authorization = %q, want the hub token", auth)
			}
			if tc.wantBody == "" {
				if body != "" {
					t.Errorf("body = %q, want none", body)
				}
			} else if !jsonEqual(t, body, tc.wantBody) {
				t.Errorf("body = %s, want %s", body, tc.wantBody)
			}

			// --json prints the hub's reply document verbatim.
			code, out, errOut = runCapture(t, append([]string{"--json", "supervisor"}, tc.args...)...)
			if code != exitOK || errOut != "" || !jsonEqual(t, out, tc.reply) {
				t.Errorf("--json = exit %d stdout %q stderr %q, want the hub reply %s", code, out, errOut, tc.reply)
			}
		})
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatalf("not JSON: %q: %v", a, err)
	}
	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatalf("not JSON: %q: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func TestSupervisorServerActionsExitNonZeroWithTheHubsReason(t *testing.T) {
	const refusal = `{"error":"reset-cap-reached","message":"branch sched/x was already reset 3 time(s)"}`
	startActionHub(t, http.StatusConflict, refusal)
	args := []string{"supervisor", "branch", "reset", "--client", "c-1", "--branch", "sched/x", "--reason", "dirty"}

	code, out, errOut := runCapture(t, args...)
	if code != exitHubRefused || out != "" || !strings.Contains(errOut, "reset-cap-reached") || !strings.Contains(errOut, "HTTP 409") || !strings.Contains(errOut, "already reset 3") {
		t.Fatalf("refused = exit %d stdout %q stderr %q, want exit %d naming the hub's code, status and message", code, out, errOut, exitHubRefused)
	}
	// With --json the hub's error document is on stdout for the caller to parse.
	code, out, _ = runCapture(t, append([]string{"--json"}, args...)...)
	if code != exitHubRefused || !jsonEqual(t, out, refusal) {
		t.Fatalf("--json refused = exit %d stdout %q, want exit %d and the hub's error document", code, out, exitHubRefused)
	}

	// A failed deploy keeps its result in the error document.
	startActionHub(t, http.StatusBadGateway, `{"error":"deploy-failed","message":"exit 3","result":{"exitCode":3}}`)
	code, out, errOut = runCapture(t, "--json", "supervisor", "deploy", "run", "--hub-repo", "r1", "--adapter", "prod")
	if code != exitHubRefused || !strings.Contains(out, `"exitCode":3`) || !strings.Contains(errOut, "deploy-failed") {
		t.Fatalf("failed deploy = exit %d stdout %q stderr %q", code, out, errOut)
	}
}

func TestSupervisorServerActionsFailWithoutAReachableHub(t *testing.T) {
	ts := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(ts.URL, "http://")
	ts.Close()
	for name, enabled := range map[string]bool{"unreachable hub": true, "server disabled": false} {
		t.Run(name, func(t *testing.T) {
			writeHubConfig(t, addr, enabled)
			code, out, errOut := runCapture(t, "supervisor", "pr", "list", "--hub-repo", "r1")
			if code != exitHubRefused || out != "" || !strings.Contains(errOut, "supervisor pr list:") {
				t.Fatalf("exit %d stdout %q stderr %q, want exit %d", code, out, errOut, exitHubRefused)
			}
		})
	}
}

func TestSupervisorServerActionsRefuseMalformedCommandsBeforeCallingTheHub(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{}`)
	for _, args := range [][]string{
		{"bead"},
		{"bead", "frobnicate"},
		{"bead", "create", "--title", "t"},                                       // no --hub-repo
		{"bead", "create", "--hub-repo", "r1"},                                   // no title
		{"bead", "update", "--hub-repo", "r1", "b-1"},                            // nothing to update
		{"bead", "close", "--hub-repo", "r1", "b-1"},                             // no reason
		{"bead", "unblock", "--hub-repo", "r1", "b-1"},                           // no reason
		{"bead", "unblock", "--hub-repo", "r1", "--reason", "go"},                // no bead
		{"pr", "merge", "--hub-repo", "r1", "--head-sha", "abc", "not-a-number"}, // bad PR number
		{"pr", "merge", "--hub-repo", "r1", "12"},                                // no head sha
		{"pr", "list", "--hub-repo", "r1", "--held", "--deps"},                   // mutually exclusive filters
		{"release-train", "hold", "--hub-repo", "r1"},                            // no hold chosen
		{"branch", "reset", "--client", "c", "--branch", "b"},                    // no reason
		{"deploy", "run", "--hub-repo", "r1"},                                    // no adapter
		{"audit", "extra"},                                                       // stray positional
		{"audit", "--bogus"},                                                     // unknown flag
	} {
		if code, out, _ := runCapture(t, append([]string{"supervisor"}, args...)...); code != exitUsage || out != "" {
			t.Errorf("%q = exit %d stdout %q, want exit %d", args, code, out, exitUsage)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 0 {
		t.Fatalf("the hub took %d request(s) from malformed commands, want 0", hits)
	}
	// `deploy` alone is still the built-in plugin's read-only configuration view.
	if code, _, errOut := runCapture(t, "supervisor", "deploy", "--json"); code != exitOK {
		t.Fatalf("supervisor deploy --json = exit %d stderr %q, want the plugin view", code, errOut)
	}
}

func TestSupervisorActionVerbHelpPrintsUsageToStdout(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{}`)
	for _, verb := range []string{"bead", "pr", "release-train", "branch", "deploy"} {
		if code, out, _ := runCapture(t, "supervisor", verb, "--help"); code != exitOK || !strings.Contains(out, "supervisor") {
			t.Errorf("supervisor %s --help = exit %d stdout %q, want exit 0 with usage", verb, code, out)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 0 {
		t.Fatalf("--help reached the hub %d time(s)", hits)
	}
}
