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

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Server-backed PR override merge, branch sync, and dependency filters in `lotan supervisor pr`
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Server-backed `lotan supervisor pr ready` CLI verb
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Thin supervisor read-only inspection and governed remediation CLI verbs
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
			args:     []string{"bead", "create", "--hub-repo", "hub/1", "--title", "Fix it", "--priority", "1", "--label", "a", "--label", "b", "--parent", "p-1", "--blocked-by", "x-1", "--caused-by", "e-1", "--caused-by", "e-2", "--metadata", `{"defect_origin":{"origin_epic":"e-1"}}`, "--target-host", "box", "--target-tag", "gpu", "--drain", "--description", "why"},
			wantBody: `{"title":"Fix it","description":"why","priority":1,"labels":["a","b"],"parent":"p-1","blockedBy":["x-1"],"causedBy":["e-1","e-2"],"metadata":{"defect_origin":{"origin_epic":"e-1"}},"targetHost":"box","targetTags":["gpu"],"drain":true}`,
			reply:    `{"bead":{"id":"b-7","title":"Fix it","status":"open"},"drain":{"beadId":"b-7"}}`, wantText: "created b-7: Fix it (drained)",
		},
		{
			name: "bead update", wantMethod: "PATCH", wantURI: "/api/v1/repos/r1/beads/b-7",
			args:     []string{"bead", "update", "--hub-repo", "r1", "--add-label", "l", "--remove-label", "m", "--note", "n", "--block", "waiting", "--dep", "d-1", "--dep", "d-2:parent-child", "--dep", "d-3:caused-by", "--caused-by", "e-1", "--metadata", `{"k":"v"}`, "b-7"},
			wantBody: `{"addLabels":["l"],"removeLabels":["m"],"note":"n","block":"waiting","deps":[{"dependsOn":"d-1","type":"blocks"},{"dependsOn":"d-2","type":"parent-child"},{"dependsOn":"d-3","type":"caused-by"}],"causedBy":["e-1"],"metadata":{"k":"v"}}`,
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
			name: "pr ready", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/ready",
			args:     []string{"pr", "ready", "--hub-repo", "r1", "--head-sha", "abcdef1", "--reason", "green after fix", "--bead", "b-7", "--approval", "pr-ready-0123456789abcdef", "12"},
			wantBody: `{"headSha":"abcdef1","reason":"green after fix","beadId":"b-7","approvalId":"pr-ready-0123456789abcdef"}`,
			reply:    `{"ready":true,"number":12,"headSha":"abcdef1","alreadyReady":false,"beadId":"b-7","approvalId":"pr-ready-0123456789abcdef"}`,
			wantText: "marked #12 ready at abcdef1",
		},
		{
			name: "pr ready already", wantMethod: "POST", wantURI: "/api/v1/repos/r1/prs/12/ready",
			args:     []string{"pr", "ready", "--hub-repo", "r1", "--head-sha", "abcdef1", "--reason", "confirm", "12"},
			wantBody: `{"headSha":"abcdef1","reason":"confirm"}`,
			reply:    `{"ready":true,"number":12,"headSha":"abcdef1","alreadyReady":true}`,
			wantText: "#12 was already ready at abcdef1",
		},
		{
			name: "deploy run", wantMethod: "POST", wantURI: "/api/v1/repos/r1/deploy",
			args:     []string{"deploy", "run", "--hub-repo", "r1", "--adapter", "prod", "--bead", "b-7", "--deploy-sha", "abcdef1", "--changed-file", "a.go", "--changed-file", "b.go", "--approval", "ap-1"},
			wantBody: `{"adapter":"prod","beadId":"b-7","deploySha":"abcdef1","changedFiles":["a.go","b.go"],"approvalId":"ap-1"}`,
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
			name: "bead create fix bead", wantMethod: "POST", wantURI: "/api/v1/repos/r1/beads",
			args:     []string{"bead", "create", "--hub-repo", "r1", "--title", "Fix it", "--type", "bug", "--dedup-key", "fix-for:b-1:x", "--fixes-bead", "b-1", "--override", "--drain"},
			wantBody: `{"title":"Fix it","issueType":"bug","drain":true,"dedupKey":"fix-for:b-1:x","fixesBead":"b-1","override":true}`,
			reply:    `{"bead":{"id":"b-8","title":"Fix it","status":"open"}}`, wantText: "created b-8: Fix it",
		},
		{
			name: "bead create chore with a due date", wantMethod: "POST", wantURI: "/api/v1/repos/r1/beads",
			args:     []string{"bead", "create", "--hub-repo", "r1", "--title", "Reboot greenboi", "--type", "chore", "--label", "ops", "--metadata", `{"k":"v"}`, "--due", "2027-01-05"},
			wantBody: `{"title":"Reboot greenboi","issueType":"chore","labels":["ops","human-chore"],"metadata":{"due_at":"2027-01-06T00:00:00Z","k":"v"}}`,
			reply:    `{"bead":{"id":"b-9","title":"Reboot greenboi","status":"open"}}`, wantText: "created b-9: Reboot greenboi",
		},
		{
			name: "bead list", wantMethod: "GET", wantURI: "/api/v1/repos/r1/beads?label=bug&limit=5&parent=e-1&q=wedge&status=all&type=task",
			args:  []string{"bead", "list", "--hub-repo", "r1", "--status", "all", "--label", "bug", "--type", "task", "--parent", "e-1", "--query", "wedge", "--limit", "5"},
			reply: `{"hubRepoId":"r1","beads":[{"id":"b-1","title":"wedged \u001b[31mred","status":"open","issueType":"bug","priority":1,"labels":["bug","dedup:k"]}]}`, wantText: "b-1 [open] P1 bug wedged [31mred {bug,dedup:k}",
		},
		{
			name: "bead show", wantMethod: "GET", wantURI: "/api/v1/repos/r1/beads/b-1",
			args:     []string{"bead", "show", "--hub-repo", "r1", "b-1"},
			reply:    `{"id":"b-1","title":"t","status":"open","issueType":"bug","labels":["bug"],"description":"why","notes":"n","dependencies":[{"id":"b-0","type":"blocks","status":"open"}],"metadata":null,"comments":[{"id":"c1","author":"bob","text":"looked","createdAt":"2026-01-01T00:00:00Z"}]}`,
			wantText: "dep: b-0 (blocks, open)",
		},
		{
			name: "fleet", wantMethod: "GET", wantURI: "/api/v1/clients",
			args:  []string{"fleet"},
			reply: `{"clients":[{"clientId":"c-1","repoName":"o/r","host":"box","status":"CLIENT_STATUS_LIVE","mode":"worker","freeSlots":2,"activeLeases":1}]}`, wantText: "c-1 o/r host=box LIVE mode=worker free-slots=2 leases=1",
		},
		{
			name: "fleet client", wantMethod: "GET", wantURI: "/api/v1/clients/c-1/state",
			args:  []string{"fleet", "--client", "c-1"},
			reply: `{"board":{"mode":"drain","fleet":{"inProgress":[{"run":"run-1","bead":"b-1","stage":"impl","lifecycle":"running","pane":"p1","title":"t"}],"questions":[{"run":"run-1","questionId":"q1","question":"which?","askedBy":"w"}]}}}`, wantText: "in-progress run-1 bead=b-1 impl/running pane=p1 t\nquestion q1 run=run-1 asked-by=w: which?",
		},
		{
			name: "repos", wantMethod: "GET", wantURI: "/api/v1/repos",
			args:  []string{"repos"},
			reply: `{"repos":[{"hubRepoId":"h1","repoName":"o/r","defaultBranch":"main","tracker":{"ok":false,"error":"dolt down"}}]}`, wantText: "h1 o/r branch=main tracker down: dolt down",
		},
		{
			name: "drains", wantMethod: "GET", wantURI: "/api/v1/repos/r1/drains",
			args:  []string{"drains", "--hub-repo", "r1"},
			reply: `{"hubRepoId":"r1","drains":[{"beadId":"e-1","kind":"epic","rank":1,"note":"go","progress":{"title":"Epic","status":"open","total":4,"closed":1}}]}`, wantText: "#1 e-1 [epic] Epic 1/4 closed (open) note: go",
		},
		{
			name: "leases", wantMethod: "GET", wantURI: "/api/v1/leases?hub_repo_id=r1&state=active&state=expired",
			args:  []string{"leases", "--hub-repo", "r1", "--state", "active", "--state", "expired"},
			reply: `{"leases":[{"leaseId":"l-1","hubRepoId":"r1","beadId":"b-1","workerClientId":"c-1","state":"active","expiresAt":"2026-01-01T00:00:00Z"}]}`, wantText: "l-1 repo=r1 bead=b-1 worker=c-1 active",
		},
		{
			name: "run pane", wantMethod: "GET", wantURI: "/api/v1/clients/c-1/runs/run-1/pane-tail?lines=80",
			args:  []string{"run", "pane", "--client", "c-1", "--lines", "80", "run-1"},
			reply: `{"runId":"run-1","paneId":"p1","text":"building\u001b[2J done","truncated":true}`, wantText: "building[2J done\n[truncated]",
		},
		{
			name: "run logs", wantMethod: "GET", wantURI: "/api/v1/clients/c-1/runs/run-1/events?limit=20",
			args:  []string{"run", "logs", "--client", "c-1", "--limit", "20", "run-1"},
			reply: `{"runId":"run-1","events":[{"seq":3,"ts":"2026-01-01T00:00:00Z","actor":"loop","event":"stage","dataJson":"{\"a\":1}"}]}`, wantText: `3 2026-01-01T00:00:00Z loop stage {"a":1}`,
		},
		{
			name: "drain add hub repo", wantMethod: "POST", wantURI: "/api/v1/repos/r1/drains",
			args:     []string{"drain", "add", "--hub-repo", "r1", "--note", "n", "--max-priority", "1", "--if-absent", "b-9"},
			wantBody: `{"beadId":"b-9","note":"n","maxPriority":1,"ifAbsent":true}`,
			reply:    `{"hubRepoId":"r1","beadId":"b-9"}`, wantText: "drain of b-9 accepted",
		},
		{
			name: "drain add client", wantMethod: "POST", wantURI: "/api/v1/clients/c-1/drain-add",
			args:     []string{"drain", "add", "--client", "c-1", "--reason", "fix", "b-9"},
			wantBody: `{"beadId":"b-9","reason":"fix"}`,
			reply:    `{"admitted":true}`, wantText: "admitted b-9 as a drain",
		},
		{
			name: "clear-exhausted", wantMethod: "POST", wantURI: "/api/v1/clients/c-1/clear-exhausted",
			args:     []string{"clear-exhausted", "--client", "c-1", "--reason", "transient", "--override", "run-1"},
			wantBody: `{"runId":"run-1","reason":"transient","override":true}`,
			reply:    `{"cleared":true}`, wantText: "cleared exhausted state of run-1",
		},
		{
			name: "kill-pane", wantMethod: "POST", wantURI: "/api/v1/clients/c-1/kill-pane",
			args:     []string{"kill-pane", "--client", "c-1", "--pane", "p1", "--reason", "hung", "run-1"},
			wantBody: `{"runId":"run-1","paneId":"p1","reason":"hung"}`,
			reply:    `{"killed":true}`, wantText: "killed the pane of run-1",
		},
		{
			name: "lease abort", wantMethod: "POST", wantURI: "/api/v1/leases/l-1/abort",
			args:     []string{"lease", "abort", "--reason", "wedged", "--override", "l-1"},
			wantBody: `{"reason":"wedged","override":true}`,
			reply:    `{"leaseId":"l-1","state":"aborted"}`, wantText: "aborted lease l-1 (aborted)",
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
			if strings.Contains(out, "\x1b") {
				t.Errorf("text output %q carries a terminal escape", out)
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

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Thin supervisor read-only inspection and governed remediation CLI verbs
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

	// approval-required refusal prints a hint naming the approval id.
	startActionHub(t, http.StatusConflict, `{"error":"approval-required","message":"PR #12 carries gate:draft-pr","approvalId":"pr-ready-0123456789abcdef","approval":"pending"}`)
	code, out, errOut = runCapture(t, "supervisor", "pr", "ready", "--hub-repo", "r1", "--head-sha", "abcdef1", "--reason", "green", "12")
	if code != exitHubRefused || out != "" || !strings.Contains(errOut, "approval-required") || !strings.Contains(errOut, "pr-ready-0123456789abcdef") {
		t.Fatalf("approval-required = exit %d stdout %q stderr %q, want exit %d naming approval-required and approvalId", code, out, errOut, exitHubRefused)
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

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Server-backed PR override merge, branch sync, and dependency filters in `lotan supervisor pr`
// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Thin supervisor read-only inspection and governed remediation CLI verbs
func TestSupervisorServerActionsRefuseMalformedCommandsBeforeCallingTheHub(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{}`)
	for _, args := range [][]string{
		{"bead"},
		{"bead", "frobnicate"},
		{"bead", "create", "--title", "t"},            // no --hub-repo
		{"bead", "create", "--hub-repo", "r1"},        // no title
		{"bead", "update", "--hub-repo", "r1", "b-1"}, // nothing to update
		{"bead", "close", "--hub-repo", "r1", "b-1"},  // no reason
		{"bead", "create", "--hub-repo", "r1", "--title", "t", "--metadata", "[1]"},     // metadata is not an object
		{"bead", "create", "--hub-repo", "r1", "--title", "t", "--due", "next tuesday"}, // due is not a date
		{"bead", "unblock", "--hub-repo", "r1", "b-1"},                                  // no reason
		{"pr", "ready", "--hub-repo", "r1", "--head-sha", "abc", "12"},                  // no reason
		{"pr", "ready", "--hub-repo", "r1", "--reason", "ok", "12"},                     // no head-sha
		{"pr", "ready", "--head-sha", "abc", "--reason", "ok", "12"},                    // no hub-repo
		{"pr", "ready", "--hub-repo", "r1", "--head-sha", "abc", "--reason", "ok", "0"}, // non-positive PR number
		{"bead", "unblock", "--hub-repo", "r1", "--reason", "go"},                       // no bead
		{"pr", "merge", "--hub-repo", "r1", "--head-sha", "abc", "not-a-number"},        // bad PR number
		{"pr", "merge", "--hub-repo", "r1", "12"},                                       // no head sha
		{"pr", "list", "--hub-repo", "r1", "--held", "--deps"},                          // mutually exclusive filters
		{"release-train", "hold", "--hub-repo", "r1"},                                   // no hold chosen
		{"branch", "reset", "--client", "c", "--branch", "b"},                           // no reason
		{"deploy", "run", "--hub-repo", "r1"},                                           // no adapter
		{"audit", "extra"},                                                              // stray positional
		{"audit", "--bogus"},                                                            // unknown flag
		{"bead", "list"},                                                                // no --hub-repo
		{"bead", "list", "--hub-repo", "r1", "--limit", "501"},                          // limit out of range
		{"bead", "show", "--hub-repo", "r1"},                                            // no bead
		{"fleet", "extra"},                                                              // stray positional
		{"drains"},                                                                      // no --hub-repo
		{"run", "pane", "--client", "c"},                                                // no run id
		{"run", "pane", "--lines", "5", "run-1"},                                        // no client
		{"run", "pane", "--client", "c", "--lines", "501", "run-1"},                     // lines out of range
		{"run", "logs", "--client", "c", "--limit", "0", "run-1"},                       // limit out of range
		{"drain"},               // no subcommand
		{"drain", "add", "b-1"}, // neither --hub-repo nor --client
		{"drain", "add", "--hub-repo", "r", "--client", "c", "b-1"},       // both
		{"drain", "add", "--client", "c", "b-1"},                          // client form needs a reason
		{"drain", "add", "--hub-repo", "r", "--max-priority", "9", "b-1"}, // priority out of range
		{"clear-exhausted", "--client", "c", "run-1"},                     // no reason
		{"clear-exhausted", "--reason", "x", "run-1"},                     // no client
		{"kill-pane", "--client", "c", "--reason", "x"},                   // no run id
		{"lease", "abort", "l-1"},                                         // no reason
		{"lease", "abort", "--reason", "x"},                               // no lease id
		{"lease", "frobnicate"},
	} {
		if code, out, _ := runCapture(t, append([]string{"supervisor"}, args...)...); code != exitUsage || out != "" {
			t.Errorf("%q = exit %d stdout %q, want exit %d", args, code, out, exitUsage)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 0 {
		t.Fatalf("the hub took %d request(s) from malformed commands, want 0", hits)
	}
	// `deploy` and `vault` alone are still the built-in plugin's read-only configuration view.
	if code, _, errOut := runCapture(t, "supervisor", "deploy", "--json"); code != exitOK {
		t.Fatalf("supervisor deploy --json = exit %d stderr %q, want the plugin view", code, errOut)
	}
	if code, _, errOut := runCapture(t, "supervisor", "vault", "--json"); code != exitOK {
		t.Fatalf("supervisor vault --json = exit %d stderr %q, want the plugin view", code, errOut)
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

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Thin supervisor read-only inspection and governed remediation CLI verbs
func TestSupervisorRunVerbsDoNotShadowTheRuntime(t *testing.T) {
	hub := startActionHub(t, http.StatusOK, `{"text":"x"}`)
	// `run pane|logs` go to the hub; any other `run` argv is still the runtime's.
	if code, _, errOut := runCapture(t, "supervisor", "run", "pane", "--client", "c", "run-1"); code != exitOK || errOut != "" {
		t.Fatalf("run pane = exit %d stderr %q", code, errOut)
	}
	if _, uri, _, _, hits := hub.got(); hits != 1 || uri != "/api/v1/clients/c/runs/run-1/pane-tail" {
		t.Fatalf("run pane reached the hub as %q (%d hit(s))", uri, hits)
	}
	for _, args := range [][]string{{"run", "--bogus"}, {"run", "stray"}, {"run", "--id"}} {
		if code, _, errOut := runCapture(t, append([]string{"supervisor"}, args...)...); code != exitUsage || !strings.Contains(errOut, "usage:") {
			t.Errorf("%q = exit %d stderr %q, want the runtime's usage refusal", args, code, errOut)
		}
	}
	if _, _, _, _, hits := hub.got(); hits != 1 {
		t.Fatalf("hub hits = %d, want 1 (only `run pane`)", hits)
	}
}

func TestSupervisorGovernedVerbsHintOnTheRefusalsASupervisorCanActOn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		reply    string
		args     []string
		wantHint []string
	}{
		{
			name: "budget exceeded", status: http.StatusConflict,
			reply:    `{"error":"budget-exceeded","message":"spent","action":"clear_exhausted","target":"run-1","used":1,"limit":1,"windowHours":24}`,
			args:     []string{"clear-exhausted", "--client", "c", "--reason", "x", "run-1"},
			wantHint: []string{"budget-exceeded", "hint:", "clear_exhausted budget for run-1 is spent (1 of 1 in 24h)", "escalate to a human"},
		},
		{
			name: "guardrail blocked", status: http.StatusConflict,
			reply:    `{"error":"guardrail-blocked","message":"b-1 is labelled needs-human"}`,
			args:     []string{"drain", "add", "--hub-repo", "r1", "b-1"},
			wantHint: []string{"guardrail-blocked", "hint:", "escalate to a human instead"},
		},
		{
			name: "duplicate fix bead", status: http.StatusConflict,
			reply:    `{"error":"duplicate-fix-bead","message":"dup","existingBeadId":"b-77"}`,
			args:     []string{"bead", "create", "--hub-repo", "r1", "--title", "t", "--dedup-key", "k"},
			wantHint: []string{"duplicate-fix-bead", "hint: bead b-77 is already open", "bead update --dep"},
		},
		{
			name: "unsupported worker", status: http.StatusNotImplemented,
			reply:    `{"error":"unsupported","message":"worker too old"}`,
			args:     []string{"run", "pane", "--client", "c", "run-1"},
			wantHint: []string{"HTTP 501", "hint:", "does not support this relay"},
		},
		{
			name: "commit not on default branch", status: http.StatusConflict,
			reply:    `{"error":"commit-not-on-default-branch","message":"commit abcdef1 is not an ancestor of origin/main"}`,
			args:     []string{"deploy", "run", "--hub-repo", "r1", "--adapter", "prod", "--deploy-sha", "abcdef1"},
			wantHint: []string{"commit-not-on-default-branch", "hint:", "deploys run only from commits already on the default branch", "merge the branch first or defer to a post-merge bead"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startActionHub(t, tc.status, tc.reply)
			code, out, errOut := runCapture(t, append([]string{"supervisor"}, tc.args...)...)
			if code != exitHubRefused || out != "" {
				t.Fatalf("exit %d stdout %q, want exit %d and no stdout", code, out, exitHubRefused)
			}
			for _, w := range tc.wantHint {
				if !strings.Contains(errOut, w) {
					t.Errorf("stderr %q lacks %q", errOut, w)
				}
			}
			// --json keeps the hub's error document on stdout for the caller to parse.
			if code, out, _ := runCapture(t, append([]string{"--json", "supervisor"}, tc.args...)...); code != exitHubRefused || !jsonEqual(t, out, tc.reply) {
				t.Errorf("--json = exit %d stdout %q, want exit %d and the hub's document", code, out, exitHubRefused)
			}
		})
	}
}

func TestSupervisorVaultServerActionsAndBarePluginRegression(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantMethod string
		wantURI    string
		wantBody   string
		reply      string
	}{
		{
			name:       "vault status",
			args:       []string{"vault", "status", "--hub-repo", "org/repo", "--json"},
			wantMethod: http.MethodGet,
			wantURI:    "/api/v1/repos/org%2Frepo/vault/status",
			reply:      `{"reachable":true,"initialized":true,"sealed":false,"tokenValid":true,"tokenTtlSeconds":3600}`,
		},
		{
			name:       "vault probe",
			args:       []string{"vault", "probe", "--hub-repo", "org/repo", "--secret-id", "app-ssh", "--check-keys", "--require-key", "public_key", "--reader-auth-role", "app", "--json"},
			wantMethod: http.MethodPost,
			wantURI:    "/api/v1/repos/org%2Frepo/vault/probe",
			wantBody:   `{"secretId":"app-ssh","checkKeys":true,"requiredKeys":["public_key"],"readerAuthRole":"app"}`,
			reply:      `{"verdict":"present","mount":"kv","path":"app/ssh","secretExists":true,"currentVersion":1}`,
		},
		{
			name:       "vault seed",
			args:       []string{"vault", "seed", "--hub-repo", "org/repo", "--mount", "kv", "--path", "app/token", "--generator", "random", "--encoding", "hex", "--length", "32", "--mode", "create-only", "--json"},
			wantMethod: http.MethodPost,
			wantURI:    "/api/v1/repos/org%2Frepo/vault/seed",
			wantBody:   `{"mount":"kv","path":"app/token","mode":"create-only","spec":{"generator":"random","encoding":"hex","length":32}}`,
			reply:      `{"mount":"kv","path":"app/token","mode":"create-only","version":1,"noop":false}`,
		},
		{
			name:       "deploy run with preflight",
			args:       []string{"deploy", "run", "--hub-repo", "org/repo", "--adapter", "prod", "--preflight-secret", "app-ssh", "--preflight-auto-seed", "--json"},
			wantMethod: http.MethodPost,
			wantURI:    "/api/v1/repos/org%2Frepo/deploy",
			wantBody:   `{"adapter":"prod","preflightVault":[{"secretId":"app-ssh","autoSeedMechanical":true}]}`,
			reply:      `{"adapter":"prod","exitCode":0,"durationMs":100}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := startActionHub(t, http.StatusOK, tc.reply)
			code, out, errOut := runCapture(t, append([]string{"supervisor"}, tc.args...)...)
			if code != 0 {
				t.Fatalf("exit %d stderr %q", code, errOut)
			}
			method, uri, _, body, hits := rec.got()
			if hits != 1 || method != tc.wantMethod || uri != tc.wantURI {
				t.Fatalf("got (%s %s, hits=%d), want (%s %s, hits=1)", method, uri, hits, tc.wantMethod, tc.wantURI)
			}
			if tc.wantBody != "" && !jsonEqual(t, body, tc.wantBody) {
				t.Fatalf("body = %s, want %s", body, tc.wantBody)
			}
			if !jsonEqual(t, out, tc.reply) {
				t.Fatalf("stdout = %s, want %s", out, tc.reply)
			}
		})
	}

	t.Run("vault status text output", func(t *testing.T) {
		startActionHub(t, http.StatusOK, `{"reachable":true,"initialized":true,"sealed":false,"tokenValid":true,"tokenTtlSeconds":3600}`)
		code, out, errOut := runCapture(t, "supervisor", "vault", "status", "--hub-repo", "org/repo")
		if code != 0 {
			t.Fatalf("exit %d stderr %q", code, errOut)
		}
		want := "vault reachable=true initialized=true sealed=false token_valid=true ttl=3600s"
		if strings.TrimSpace(out) != want {
			t.Fatalf("stdout = %q, want %q", strings.TrimSpace(out), want)
		}
	})
}
