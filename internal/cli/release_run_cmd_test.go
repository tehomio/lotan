package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

const (
	releaseRunTestAdminTok = "admin-token-0123456789abcdef0123456789"
	releaseRunTestSupTok   = "super-token-0123456789abcdef0123456789"
	releaseRunTestHead     = "0123456789abcdef0123456789abcdef01234567"
	releaseRunTestRepoPath = "/api/v1/repos/tehomio%2Flotan/release-runs"
)

// releaseRunHub is a fake lotan-server answering the release run routes with
// canned documents and recording every request.
type releaseRunHub struct {
	mu       sync.Mutex
	requests []string // "METHOD uri auth body"
	list     string
	status   int
	errBody  string
}

func (h *releaseRunHub) last() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.requests) == 0 {
		return ""
	}
	return h.requests[len(h.requests)-1]
}

func (h *releaseRunHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

func startReleaseRunHub(t *testing.T, supervisor bool) *releaseRunHub {
	t.Helper()
	h := &releaseRunHub{status: http.StatusOK, list: `{"schema":"lotan.release.run/v1","controlEnabled":true,"runs":[]}`}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, fmt.Sprintf("%s %s %s %s", r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), b))
		status, list, errBody := h.status, h.list, h.errBody
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, errBody)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/tehomio/lotan/release-runs/"):
			_, _ = io.WriteString(w, `{"schema":"lotan.release.run/v1","runId":"run-2","planId":"plan-1","hubRepoId":"tehomio/lotan","attempt":2,"state":"soaking",`+
				`"soak":{"outcome":"soaking","plannedMinutes":60,"endAt":"2026-12-24T11:00:00Z","maxEndAt":"2026-12-24T12:00:00Z","signals":{"restarts":{"status":"ok"},"drains":{"status":"borderline","detail":"no bead closed"}}},`+
				`"steps":[{"stepId":"s1","seq":1,"kind":"merge","status":"succeeded"},{"stepId":"s2","seq":2,"kind":"operator","targetRepo":"tehomio/tevel","status":"waiting"}],`+
				`"openRequests":[{"kind":"confirm","stepId":"s2","summary":"step operator waits for a person"},{"kind":"review","pr":7,"headSha":"`+releaseRunTestHead+`"}],`+
				`"fleet":[{"group":"default","target":{"version":"0.17.0","direction":"up"},"onTarget":[],"lagging":[{"host":"box-1","versions":["0.16.0"]}],"offline":[]}]}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, list)
		default:
			_, _ = io.WriteString(w, `{"run":{"schema":"lotan.release.run/v1","runId":"run-2","hubRepoId":"tehomio/lotan","attempt":2,"state":"soaking"},"warnings":["you are not the release owner"]}`)
		}
	}))
	t.Cleanup(ts.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(supervisorrun.EnvSupervisorRuntime, "")
	if supervisor {
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
	}
	t.Setenv(config.SupervisorTokenFileEnv, "")
	t.Setenv(hubAdminTokenEnv, "")
	adminFile := writeTestTokenFile(t, home, "admin.token", releaseRunTestAdminTok, 0o600)
	supFile := writeTestTokenFile(t, home, "sup.token", releaseRunTestSupTok, 0o600)
	addr := strings.TrimPrefix(ts.URL, "http://")
	writeUserServerConfig(t, home, fmt.Sprintf("[server]\nenabled = true\naddress = %q\nadmin_token_file = %q\nsupervisor_token_file = %q\n", addr, adminFile, supFile))
	return h
}

func TestReleaseRunStatusPicksTheCurrentRunAndPrintsWhatANewSessionNeeds(t *testing.T) {
	hub := startReleaseRunHub(t, true)
	hub.list = `{"controlEnabled":true,"runs":[{"runId":"run-3","state":"released"},{"runId":"run-2","state":"soaking"}]}`

	code, out, errOut := runCapture(t, "release", "run", "status", "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK {
		t.Fatalf("status exit=%d stderr=%s", code, errOut)
	}
	if got := hub.last(); !strings.HasPrefix(got, "GET "+releaseRunTestRepoPath+"/run-2 Bearer "+releaseRunTestSupTok) {
		t.Fatalf("last request = %q, want the in-progress run read with the supervisor token", got)
	}
	var doc struct {
		Schema       string `json:"schema"`
		RunID        string `json:"runId"`
		Attempt      int    `json:"attempt"`
		OpenRequests []any  `json:"openRequests"`
		Fleet        []any  `json:"fleet"`
		Soak         struct {
			EndAt string `json:"endAt"`
		} `json:"soak"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout %q: %v", out, err)
	}
	if doc.Schema != releaseRunSchema || doc.RunID != "run-2" || doc.Attempt != 2 || len(doc.OpenRequests) != 2 || len(doc.Fleet) != 1 || doc.Soak.EndAt == "" {
		t.Fatalf("status doc = %+v, want the hub's run with soak, requests and fleet", doc)
	}

	code, out, errOut = runCapture(t, "release", "run", "status", "--hub-repo", "tehomio/lotan")
	if code != exitOK {
		t.Fatalf("text status exit=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"run-2", "soaking", "attempt 2", "signal drains: borderline (no bead closed)", "2. operator (tehomio/tevel): waiting", "review PR #7", "lagging box-1 (0.16.0)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("text status missing %q:\n%s", want, out)
		}
	}

	hub.mu.Lock()
	hub.list = `{"controlEnabled":true,"runs":[]}`
	hub.mu.Unlock()
	code, out, _ = runCapture(t, "release", "run", "status", "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK || !strings.Contains(out, `"state":"none"`) {
		t.Fatalf("status without runs = %d %q, want state none", code, out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan release run unfreeze` undoes a finished run's freeze
func TestReleaseRunVerbsPostWhatTheHubRoutesExpect(t *testing.T) {
	hub := startReleaseRunHub(t, false)
	hub.list = `{"controlEnabled":true,"runs":[{"runId":"run-2","state":"needs_human"}]}`
	const base = "POST " + releaseRunTestRepoPath + "/run-2"

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"soak extend", []string{"soak", "extend", "--minutes", "30", "--reason", "borderline"}, base + `/soak Bearer ` + releaseRunTestAdminTok + ` {"action":"extend","minutes":30,"reason":"borderline"}`},
		{"soak fail", []string{"soak", "fail", "--reason", "drains stalled"}, base + `/soak Bearer ` + releaseRunTestAdminTok + ` {"action":"fail","reason":"drains stalled"}`},
		{"review", []string{"review", "--pr", "7", "--head", strings.ToUpper(releaseRunTestHead), "--verdict", "fail", "--findings", "gate reads data the other side edits"},
			base + `/reviews Bearer ` + releaseRunTestAdminTok + ` {"findings":"gate reads data the other side edits","headSha":"` + releaseRunTestHead + `","pr":7,"verdict":"fail"}`},
		{"rerun-failed-jobs", []string{"rerun-failed-jobs", "--workflow-run", "9876543210", "--reason", "rc_qualify raced with tag publish"},
			base + `/rerun-failed-jobs Bearer ` + releaseRunTestAdminTok + ` {"reason":"rc_qualify raced with tag publish","workflowRunId":9876543210}`},
		{"resume retry", []string{"resume", "--retry", "--note", "fixes merged"}, base + `/resume Bearer ` + releaseRunTestAdminTok + ` {"note":"fixes merged","retry":true}`},
		{"resume reason alias", []string{"resume", "--reason", "main_ci green now"}, base + `/resume Bearer ` + releaseRunTestAdminTok + ` {"note":"main_ci green now"}`},
		{"cancel", []string{"cancel", "--reason", "wrong plan"}, base + `/cancel Bearer ` + releaseRunTestAdminTok + ` {"reason":"wrong plan"}`},
		{"unfreeze", []string{"unfreeze", "--reason", "run cancelled after the incident"}, base + `/unfreeze Bearer ` + releaseRunTestAdminTok + ` {"reason":"run cancelled after the incident"}`},
		{"confirm the waiting step", []string{"confirm", "--note", "ran it"}, base + `/steps/s2/confirm Bearer ` + releaseRunTestAdminTok + ` {"note":"ran it"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errOut := runCapture(t, append([]string{"release", "run"}, append(tc.args, "--hub-repo", "tehomio/lotan", "--json")...)...)
			if code != exitOK {
				t.Fatalf("exit=%d stderr=%s", code, errOut)
			}
			if got := hub.last(); got != tc.want {
				t.Fatalf("request = %q, want %q", got, tc.want)
			}
			if !strings.Contains(out, `"schema":"lotan.release.run/v1"`) || !strings.Contains(errOut, "you are not the release owner") {
				t.Fatalf("stdout %q stderr %q, want the run document and the hub's owner warning", out, errOut)
			}
		})
	}
}

func TestReleaseRunRefusesBadInputBeforeAnyHubCallAndWordsHubRefusals(t *testing.T) {
	hub := startReleaseRunHub(t, true)
	for _, args := range [][]string{
		{"run"},
		{"run", "bogus"},
		{"run", "soak", "pass", "--reason", "x"},
		{"run", "soak", "extend", "--reason", "x"},
		{"run", "soak", "fail", "--minutes", "5", "--reason", "x"},
		{"run", "soak", "fail"},
		{"run", "review", "--pr", "7", "--head", "abc123", "--verdict", "pass"},
		{"run", "review", "--pr", "7", "--head", releaseRunTestHead, "--verdict", "fail"},
		{"run", "review", "--head", releaseRunTestHead, "--verdict", "pass"},
		{"run", "review", "--pr", "7", "--head", releaseRunTestHead, "--verdict", "maybe"},
	} {
		code, _, errOut := runCapture(t, append([]string{"release"}, append(args, "--hub-repo", "tehomio/lotan")...)...)
		if code != exitUsage {
			t.Fatalf("release %v = %d stderr=%q, want %d", args, code, errOut, exitUsage)
		}
	}
	if n := hub.count(); n != 0 {
		t.Fatalf("hub saw %d requests for refused input, want none", n)
	}

	// A supervisor session that tries a human-only verb is told why.
	hub.mu.Lock()
	hub.list = `{"controlEnabled":true,"runs":[{"runId":"run-2","state":"needs_human"}]}`
	hub.mu.Unlock()
	refuse := func(status int, body string) {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		hub.status, hub.errBody = status, body
	}
	refuse(http.StatusForbidden, `{"error":"forbidden","message":"admin token required"}`)
	for _, verbArgs := range [][]string{
		{"resume", "--retry"},
		{"cancel"},
		{"unfreeze"},
		{"confirm", "--step", "s2"},
	} {
		code, _, errOut := runCapture(t, append([]string{"release", "run"}, append(verbArgs, "--hub-repo", "tehomio/lotan")...)...)
		if code != exitHubRefused || !strings.Contains(errOut, "needs an admin token") {
			t.Fatalf("supervisor %v = %d %q, want a hub refusal naming the admin token", verbArgs, code, errOut)
		}
	}
	refuse(http.StatusConflict, `{"error":"release-owned-by-other","message":"an admin owns the release"}`)
	code, _, errOut := runCapture(t, "release", "run", "soak", "fail", "--reason", "r", "--hub-repo", "tehomio/lotan")
	if code != exitHubRefused || !strings.Contains(errOut, "release-owned-by-other") || !strings.Contains(errOut, "do not retry") {
		t.Fatalf("owned soak = %d %q, want the owner refusal with its hint", code, errOut)
	}
	refuse(http.StatusNotFound, "404 page not found\n")
	code, _, errOut = runCapture(t, "release", "run", "status", "--hub-repo", "tehomio/lotan")
	if code != exitHubRefused || !strings.Contains(errOut, "hub does not support release runs") {
		t.Fatalf("older hub = %d %q, want unsupported", code, errOut)
	}
}

func TestSelfReleaseRunRefusesWhenTheHubControlsTheRepositoryReleases(t *testing.T) {
	hub := startReleaseRunHub(t, false)
	repo := gitRepoAt(t, t.TempDir(), "lotan", "git@github.com:tehomio/lotan.git")

	selfRelease := func() (int, string) {
		code, _, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run")
		return code, errOut
	}
	code, errOut := selfRelease()
	if code != exitError || !strings.Contains(errOut, "lotan-server controls releases of tehomio/lotan") ||
		!strings.Contains(errOut, "no tag was created") || !strings.Contains(errOut, "release run status --hub-repo tehomio/lotan") {
		t.Fatalf("self-release under release control = %d %q, want a refusal naming the hub's release run", code, errOut)
	}
	if got := hub.last(); !strings.HasPrefix(got, "GET "+releaseRunTestRepoPath+"?limit=1 ") {
		t.Fatalf("hub request = %q, want one release-runs read", got)
	}

	// Without release control the flow is not refused by the guard (it
	// stops later, on this repository having no self-release setup).
	hub.mu.Lock()
	hub.list = `{"controlEnabled":false,"runs":[]}`
	hub.mu.Unlock()
	if code, errOut := selfRelease(); strings.Contains(errOut, "controls releases") {
		t.Fatalf("self-release without release control = %d %q, want no hub refusal", code, errOut)
	}

	// A hub that cannot answer fails closed: no second release path.
	hub.mu.Lock()
	hub.status, hub.errBody = http.StatusInternalServerError, `{"error":"internal"}`
	hub.mu.Unlock()
	if code, errOut := selfRelease(); code != exitError || !strings.Contains(errOut, "cannot tell whether lotan-server controls releases") {
		t.Fatalf("self-release with a failing hub = %d %q, want a fail-closed refusal", code, errOut)
	}

	// An older hub without the routes has nothing to defer to.
	hub.mu.Lock()
	hub.status, hub.errBody = http.StatusNotFound, "404 page not found\n"
	hub.mu.Unlock()
	if code, errOut := selfRelease(); strings.Contains(errOut, "controls releases") || strings.Contains(errOut, "cannot tell") {
		t.Fatalf("self-release against an older hub = %d %q, want no hub refusal", code, errOut)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan release run` shows and steers release runs
// @spec-drift-reviewed: lotan-cxpa7.19
func TestReleaseRunAttachSendsThePlansControlDocumentWithTheSupervisorToken(t *testing.T) {
	hub := startReleaseRunHub(t, true)
	dir := t.TempDir()
	controlFile := dir + "/control.json"
	if err := os.WriteFile(controlFile, []byte("{\"items\": [{\"pr\": 10, \"coupling\": \"none\"}]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := dir + "/bad.json"
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--control-file", controlFile},
		{"--plan", "plan-1"},
		{"--plan", "plan-1", "--control-file", bad},
		{"--plan", "plan-1", "--control-file", controlFile, "--run", "run-2"},
	} {
		code, _, errOut := runCapture(t, append([]string{"release", "run", "attach", "--hub-repo", "tehomio/lotan"}, args...)...)
		if code != exitUsage {
			t.Fatalf("attach %v = %d %q, want %d", args, code, errOut, exitUsage)
		}
	}
	if n := hub.count(); n != 0 {
		t.Fatalf("hub saw %d requests for refused input, want none", n)
	}

	code, out, errOut := runCapture(t, "release", "run", "attach", "--plan", "plan-1", "--control-file", controlFile, "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK {
		t.Fatalf("attach exit=%d stderr=%s", code, errOut)
	}
	want := `POST /api/v1/repos/tehomio%2Flotan/release-plans/plan-1/control Bearer ` + releaseRunTestSupTok + ` {"control":{"items":[{"pr":10,"coupling":"none"}]}}`
	if got := hub.last(); got != want {
		t.Fatalf("request = %q, want %q", got, want)
	}
	if !strings.Contains(out, `"schema":"lotan.release.run/v1"`) {
		t.Fatalf("stdout %q, want the run document", out)
	}

	hub.mu.Lock()
	hub.status, hub.errBody = http.StatusConflict, `{"error":"release-contents-approved","message":"the release run's contents are approved"}`
	hub.mu.Unlock()
	code, _, errOut = runCapture(t, "release", "run", "attach", "--plan", "plan-1", "--control-file", controlFile, "--hub-repo", "tehomio/lotan")
	if code != exitHubRefused || !strings.Contains(errOut, "cancels the run") {
		t.Fatalf("attach after approval = %d %q, want a refusal saying how to change approved contents", code, errOut)
	}
}

func TestReleaseRunRerunFailedJobsAndSupervisorResume(t *testing.T) {
	hub := startReleaseRunHub(t, true)
	hub.list = `{"controlEnabled":true,"runs":[{"runId":"run-2","state":"retrying"}]}`

	// Bad input is refused with exit 2 before any hub request.
	for _, args := range [][]string{
		{"rerun-failed-jobs"},
		{"rerun-failed-jobs", "--workflow-run", "0", "--reason", "flake"},
		{"rerun-failed-jobs", "--workflow-run", "-5", "--reason", "flake"},
		{"rerun-failed-jobs", "--workflow-run", "42"},
		{"rerun-failed-jobs", "--workflow-run", "42", "--reason", "   "},
		{"resume", "--note", "a", "--reason", "b"},
	} {
		code, _, errOut := runCapture(t, append([]string{"release", "run"}, append(args, "--hub-repo", "tehomio/lotan")...)...)
		if code != exitUsage {
			t.Fatalf("release run %v = %d stderr=%q, want %d", args, code, errOut, exitUsage)
		}
	}
	if n := hub.count(); n != 0 {
		t.Fatalf("hub saw %d requests for refused input, want none", n)
	}

	const base = "POST " + releaseRunTestRepoPath + "/run-2"

	// Supervisor rerun-failed-jobs uses the supervisor token and posts workflowRunId + reason.
	code, out, errOut := runCapture(t, "release", "run", "rerun-failed-jobs",
		"--workflow-run", "9876543210", "--reason", "transient race", "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK {
		t.Fatalf("rerun-failed-jobs exit=%d stderr=%s", code, errOut)
	}
	wantRerun := base + `/rerun-failed-jobs Bearer ` + releaseRunTestSupTok + ` {"reason":"transient race","workflowRunId":9876543210}`
	if got := hub.last(); got != wantRerun {
		t.Fatalf("request = %q, want %q", got, wantRerun)
	}
	if !strings.Contains(out, `"schema":"lotan.release.run/v1"`) || !strings.Contains(errOut, "you are not the release owner") {
		t.Fatalf("stdout=%q stderr=%q, want run document and warning", out, errOut)
	}

	// Supervisor resume without --retry uses the supervisor token and maps --reason to body "note".
	code, out, errOut = runCapture(t, "release", "run", "resume",
		"--reason", "main_ci at abc is green now", "--hub-repo", "tehomio/lotan", "--json")
	if code != exitOK {
		t.Fatalf("supervisor resume exit=%d stderr=%s", code, errOut)
	}
	wantResume := base + `/resume Bearer ` + releaseRunTestSupTok + ` {"note":"main_ci at abc is green now"}`
	if got := hub.last(); got != wantResume {
		t.Fatalf("request = %q, want %q", got, wantResume)
	}
	if !strings.Contains(out, `"schema":"lotan.release.run/v1"`) {
		t.Fatalf("stdout=%q, want run document", out)
	}

	refuse := func(status int, body string) {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		hub.status, hub.errBody = status, body
	}

	// Supervisor resume without --retry surfaces 403/409/400 refusals verbatim without the stale admin-token hint.
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantSub string
	}{
		{"403 wrong state", http.StatusForbidden, `{"error":"release-run-supervisor-denied","message":"release run run-2 is in state soaking (supervisor may resume only from retrying or needs_human)"}`, "supervisor may resume only from retrying or needs_human"},
		{"409 gate not green", http.StatusConflict, `{"error":"release-run-gate-not-green","message":"main_ci at abc is still failing"}`, "main_ci at abc is still failing"},
		{"400 missing reason", http.StatusBadRequest, `{"error":"bad-request","message":"reason is required"}`, "reason is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refuse(tc.status, tc.body)
			code, _, errOut := runCapture(t, "release", "run", "resume", "--reason", "checking", "--hub-repo", "tehomio/lotan")
			if code != exitHubRefused || !strings.Contains(errOut, tc.wantSub) {
				t.Fatalf("resume %s = %d %q, want %q", tc.name, code, errOut, tc.wantSub)
			}
			if strings.Contains(errOut, "needs an admin token") {
				t.Fatalf("resume without --retry should not append stale admin-token hint: %q", errOut)
			}
		})
	}

	// Supervisor rerun-failed-jobs surfaces hub refusals verbatim.
	refuse(http.StatusConflict, `{"error":"release-run-rerun-exhausted","message":"attempt 1 already reran workflow run 9876543210"}`)
	code, _, errOut = runCapture(t, "release", "run", "rerun-failed-jobs",
		"--workflow-run", "9876543210", "--reason", "try again", "--hub-repo", "tehomio/lotan")
	if code != exitHubRefused || !strings.Contains(errOut, "release-run-rerun-exhausted") || !strings.Contains(errOut, "attempt 1 already reran workflow run 9876543210") {
		t.Fatalf("rerun refusal = %d %q, want verbatim refusal", code, errOut)
	}
	if strings.Contains(errOut, "needs an admin token") {
		t.Fatalf("rerun-failed-jobs should not append admin-token hint: %q", errOut)
	}

	// Usage text documents rerun-failed-jobs and resume --reason.
	code, out, _ = runCapture(t, "release", "run", "--help")
	if code != exitOK || !strings.Contains(out, "rerun-failed-jobs --workflow-run ID --reason TEXT") || !strings.Contains(out, "--reason TEXT") {
		t.Fatalf("help = %d %q, want rerun-failed-jobs and --reason in usage", code, out)
	}
}
