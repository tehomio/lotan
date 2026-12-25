package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func testHubDrainsServer(t *testing.T, list *hubpb.HubDrainList) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repos/acme%2Fapp/drains" && r.URL.Path != "/api/v1/repos/acme/app/drains" {
			http.NotFound(w, r)
			return
		}
		raw, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(list)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHubDrainsStatusPrintsIndentedDetailsAndScrubsOutput(t *testing.T) {
	p2 := int32(2)
	doc := &hubpb.HubDrainList{
		HubRepoId: "acme/app",
		Drains: []*hubpb.HubDrainEntry{
			{
				BeadId: "ep-1",
				Kind:   "epic",
				Closeout: &hubpb.DrainCloseout{
					Stage:    "post-merge",
					PrNumber: 42,
					PrUrl:    "https://github.com/acme/app/pull/42",
					Detail:   "merged to main\x1b",
				},
				Progress: &hubpb.DrainView{
					Id:           "ep-1",
					Kind:         "epic",
					Priority:     1,
					Total:        5,
					Closed:       3,
					Workable:     0,
					Blocked:      []string{"ep-1.4"},
					NeedsHuman:   []string{"ep-1.4"},
					NoAuto:       []string{"ep-1.5"},
					PostMerge:    []string{"ep-1.5"},
					Wedged:       true,
					WedgedReason: "1 blocked, 1 needs-human\x1b",
				},
			},
			{
				BeadId: "ep-2",
				Kind:   "epic",
				Progress: &hubpb.DrainView{
					Id:       "ep-2",
					Kind:     "epic",
					Priority: 2,
					Total:    2,
					Closed:   1,
					Wedged:   true,
				},
			},
			{
				BeadId:      "ep-3",
				Kind:        "epic",
				MaxPriority: &p2,
				Note:        "tracker offline",
				Closeout: &hubpb.DrainCloseout{
					Stage: "pr-open",
					PrUrl: "https://github.com/acme/app/pull/99",
				},
			},
		},
	}
	srv := testHubDrainsServer(t, doc)

	var stdout, stderr bytes.Buffer
	h := &hubDrains{
		base:   srv.URL,
		repoID: "acme/app",
		client: srv.Client(),
		stdout: &stdout,
		stderr: &stderr,
	}
	if code := h.list("", true); code != exitOK {
		t.Fatalf("list(status=true) exit = %d, stderr = %q", code, stderr.String())
	}
	if strings.ContainsRune(stdout.String(), 0x1b) {
		t.Fatalf("output contains terminal escape: %q", stdout.String())
	}
	want := strings.Join([]string{
		"ep-1 [epic] P1 3/5 closed, 0 workable, 1 blocked, 1 need a person",
		"  closeout: post-merge (PR #42 https://github.com/acme/app/pull/42) — merged to main",
		"  blocked: ep-1.4",
		"  needs-human: ep-1.4",
		"  no-auto: ep-1.5",
		"  post-merge: ep-1.5",
		"  wedged: 1 blocked, 1 needs-human",
		"ep-2 [epic] P2 1/2 closed, 0 workable, 0 blocked, 0 need a person",
		"  wedged: yes",
		"ep-3 [epic] ceiling P2 tracker offline",
		"  closeout: pr-open (PR https://github.com/acme/app/pull/99)",
	}, "\n") + "\n"
	if stdout.String() != want {
		t.Fatalf("drain status output mismatch:\ngot:\n%s\nwant:\n%s", stdout.String(), want)
	}

	// `lotan drain list` (status == false) keeps the 1-line summary only.
	stdout.Reset()
	stderr.Reset()
	if code := h.list("", false); code != exitOK {
		t.Fatalf("list(status=false) exit = %d, stderr = %q", code, stderr.String())
	}
	wantList := strings.Join([]string{
		"ep-1 [epic] ceiling none",
		"ep-2 [epic] ceiling none",
		"ep-3 [epic] ceiling P2 tracker offline",
	}, "\n") + "\n"
	if stdout.String() != wantList {
		t.Fatalf("drain list output mismatch:\ngot:\n%s\nwant:\n%s", stdout.String(), wantList)
	}

	// `--json` stays HubDrainList protojson carrying postMerge, wedged, wedgedReason, and closeout.
	stdout.Reset()
	stderr.Reset()
	h.asJSON = true
	if code := h.list("ep-1", true); code != exitOK {
		t.Fatalf("list(--json) exit = %d, stderr = %q", code, stderr.String())
	}
	var got hubpb.HubDrainList
	if err := protojson.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal --json HubDrainList: %v\nraw:\n%s", err, stdout.String())
	}
	if len(got.GetDrains()) != 1 {
		t.Fatalf("drains = %d, want 1", len(got.GetDrains()))
	}
	ep1 := got.GetDrains()[0]
	if ep1.GetCloseout().GetStage() != "post-merge" {
		t.Errorf("closeout stage = %q, want post-merge", ep1.GetCloseout().GetStage())
	}
	p := ep1.GetProgress()
	if !slices.Equal(p.GetPostMerge(), []string{"ep-1.5"}) || !p.GetWedged() || p.GetWedgedReason() == "" {
		t.Errorf("progress = %+v, want postMerge=[ep-1.5], wedged=true, non-empty wedgedReason", p)
	}
}

func TestHubDrainsStatusShowsWhatAWaitingDrainWaitsOn(t *testing.T) {
	srv := testHubDrainsServer(t, &hubpb.HubDrainList{
		HubRepoId: "acme/app",
		Drains: []*hubpb.HubDrainEntry{{
			BeadId: "ep-1",
			Kind:   "epic",
			Progress: &hubpb.DrainView{
				Id: "ep-1", Kind: "epic", Priority: 1, Total: 4,
				WaitingOn: []*hubpb.DrainBlocker{
					{Id: "ep-9", Status: "open", Priority: 1, Title: "Release pipeline"},
					{Id: "ep-10", Status: "in_progress", Priority: 2},
				},
			},
		}},
	})
	var stdout, stderr bytes.Buffer
	h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}

	if code := h.list("", true); code != exitOK {
		t.Fatalf("list(status=true) exit = %d, stderr = %q", code, stderr.String())
	}
	want := strings.Join([]string{
		"ep-1 [epic] P1 0/4 closed, 0 workable, 0 blocked, 0 need a person",
		`  waiting on: ep-9 "Release pipeline" (open, P1), ep-10 (in_progress, P2)`,
	}, "\n") + "\n"
	if stdout.String() != want {
		t.Fatalf("drain status output mismatch:\ngot:\n%s\nwant:\n%s", stdout.String(), want)
	}
}

func TestHubDrainsSendsDeclaredActorHeader(t *testing.T) {
	stateDir := t.TempDir()
	if err := hubclient.SaveHubRepoID(stateDir, "acme/app"); err != nil {
		t.Fatalf("SaveHubRepoID: %v", err)
	}
	tokenFile := writeTestTokenFile(t, stateDir, "admin.token", hubTestToken, 0o600)
	t.Setenv(hubAdminTokenEnv, "")

	cases := []struct {
		name         string
		runtimeEnv   string
		supervisorID string
		wantFound    bool
		wantValue    string
	}{
		{
			name:         "inside supervisor runtime sends X-Lotan-Actor",
			runtimeEnv:   "1",
			supervisorID: "sup-x",
			wantFound:    true,
			wantValue:    "supervisor/sup-x",
		},
		{
			name:         "outside supervisor runtime omits X-Lotan-Actor even when ID is set",
			runtimeEnv:   "",
			supervisorID: "sup-x",
			wantFound:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(supervisorrun.EnvSupervisorRuntime, tc.runtimeEnv)
			t.Setenv(supervisor.EnvSupervisorID, tc.supervisorID)

			var (
				mu        sync.Mutex
				gotValues []string
				gotFound  bool
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				vals, ok := r.Header[http.CanonicalHeaderKey(hubserver.HeaderLotanActor)]
				gotValues = slices.Clone(vals)
				gotFound = ok
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"hubRepoId":"acme/app"}`))
			}))
			t.Cleanup(srv.Close)

			cfg := config.Config{
				StateDir: stateDir,
				Server: config.Server{
					Mode:           config.ServerModeWorker,
					Address:        strings.TrimPrefix(srv.URL, "http://"),
					AdminTokenFile: tokenFile,
				},
			}
			var stdout, stderr bytes.Buffer
			h, code, handled := hubDrainsFor(cfg, options{}, "", &stdout, &stderr)
			if !handled || code != exitOK || h == nil {
				t.Fatalf("hubDrainsFor() = (proxy=%v, code=%d, handled=%v), stderr=%q; want non-nil proxy, exitOK, handled=true", h != nil, code, handled, stderr.String())
			}
			if code := h.list("", false); code != exitOK {
				t.Fatalf("list exit = %d, stderr = %q", code, stderr.String())
			}

			mu.Lock()
			values, found := slices.Clone(gotValues), gotFound
			mu.Unlock()
			if found != tc.wantFound {
				t.Fatalf("header %s present = %v (values=%v), want %v", hubserver.HeaderLotanActor, found, values, tc.wantFound)
			}
			if tc.wantFound && (len(values) != 1 || values[0] != tc.wantValue) {
				t.Fatalf("header %s = %v, want [%q]", hubserver.HeaderLotanActor, values, tc.wantValue)
			}
		})
	}
}

// holdHub is an httptest hub that records each drain request and answers it
// with the configured status and body.
type holdHub struct {
	mu     sync.Mutex
	method string
	path   string
	body   string
}

func (r *holdHub) got() (method, path, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.method, r.path, r.body
}

func startHoldHub(t *testing.T, status int, reply string) (*hubDrains, *holdHub, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	rec := &holdHub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.method, rec.path, rec.body = r.Method, r.URL.EscapedPath(), string(b)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	var stdout, stderr bytes.Buffer
	h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
	return h, rec, &stdout, &stderr
}

func TestHubDrainAddHoldSendsTheHoldAndReportsIt(t *testing.T) {
	const reply = `{"hubRepoId":"acme/app","beadId":"ep-1","kind":"epic","holdCloseout":true,"holdReason":"manual-only","heldBy":"admin"}`
	h, rec, stdout, stderr := startHoldHub(t, http.StatusCreated, reply)
	if code := h.add("ep-1", "", nil, false, true, "manual-only"); code != exitOK {
		t.Fatalf("add --hold exit = %d, stderr = %q", code, stderr.String())
	}
	method, path, body := rec.got()
	if method != http.MethodPost || path != "/api/v1/repos/acme%2Fapp/drains" {
		t.Fatalf("request = %s %s, want POST the drains path", method, path)
	}
	if !jsonEqual(t, body, `{"beadId":"ep-1","holdCloseout":true,"holdReason":"manual-only"}`) {
		t.Fatalf("body = %s, want the hold and its reason", body)
	}
	if want := "added hub drain ep-1 on acme/app (closeout held: manual-only)\n"; stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}

	// Without --hold the request carries no hold and the text says nothing of one.
	h, rec, stdout, _ = startHoldHub(t, http.StatusCreated, `{"beadId":"ep-2"}`)
	if code := h.add("ep-2", "", nil, false, false, ""); code != exitOK {
		t.Fatalf("add exit = %d", code)
	}
	if _, _, body := rec.got(); strings.Contains(body, "hold") {
		t.Fatalf("plain add body = %s, want no hold fields", body)
	}
	if want := "added hub drain ep-2 on acme/app\n"; stdout.String() != want {
		t.Fatalf("plain add stdout = %q, want %q", stdout.String(), want)
	}

	// --json prints the hub's entry with the hold state.
	h, _, stdout, _ = startHoldHub(t, http.StatusCreated, reply)
	h.asJSON = true
	if code := h.add("ep-1", "", nil, false, true, "manual-only"); code != exitOK {
		t.Fatalf("add --hold --json exit = %d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil || doc["holdCloseout"] != true || doc["holdReason"] != "manual-only" || doc["heldBy"] != "admin" {
		t.Fatalf("add --hold --json = %q (%v), want the held entry", stdout.String(), err)
	}
}

func TestHubDrainHoldAndUnholdPutTheHoldAndReportIt(t *testing.T) {
	h, rec, stdout, stderr := startHoldHub(t, http.StatusOK, `{"beadId":"ep-1","holdCloseout":true,"holdReason":"until cutover","heldBy":"admin"}`)
	if code := h.setHold("ep-1", true, "until cutover"); code != exitOK {
		t.Fatalf("hold exit = %d, stderr = %q", code, stderr.String())
	}
	method, path, body := rec.got()
	if method != http.MethodPut || path != "/api/v1/repos/acme%2Fapp/drains/ep-1/hold" || !jsonEqual(t, body, `{"holdCloseout":true,"reason":"until cutover"}`) {
		t.Fatalf("hold request = %s %s %s", method, path, body)
	}
	if want := "held closeout of hub drain ep-1 on acme/app: until cutover\n"; stdout.String() != want {
		t.Fatalf("hold stdout = %q, want %q", stdout.String(), want)
	}

	h, rec, stdout, stderr = startHoldHub(t, http.StatusOK, `{"beadId":"ep-1"}`)
	if code := h.setHold("ep-1", false, ""); code != exitOK {
		t.Fatalf("unhold exit = %d, stderr = %q", code, stderr.String())
	}
	if method, path, body := rec.got(); method != http.MethodPut || path != "/api/v1/repos/acme%2Fapp/drains/ep-1/hold" || strings.Contains(body, `"holdCloseout":true`) {
		t.Fatalf("unhold request = %s %s %s, want PUT with the hold cleared", method, path, body)
	}
	if want := "released closeout hold of hub drain ep-1 on acme/app\n"; stdout.String() != want {
		t.Fatalf("unhold stdout = %q, want %q", stdout.String(), want)
	}

	h, _, stdout, _ = startHoldHub(t, http.StatusOK, `{"beadId":"ep-1","holdCloseout":true,"holdReason":"r","heldBy":"admin"}`)
	h.asJSON = true
	if code := h.setHold("ep-1", true, "r"); code != exitOK {
		t.Fatalf("hold --json exit = %d", code)
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil || doc["holdCloseout"] != true || doc["heldBy"] != "admin" {
		t.Fatalf("hold --json = %q (%v), want the held entry", stdout.String(), err)
	}
}

func TestHubDrainHoldRefusalsCarryHints(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reply  string
		want   []string
	}{
		{"not a drain", http.StatusNotFound, `{"error":"not-drained","message":"ep-9 is not an active drain of acme/app"}`,
			[]string{"HTTP 404", "ep-9 is not an active drain", "drain list", "drain add ID --hold"}},
		{"supervisor token", http.StatusForbidden, `{"error":"forbidden","message":"only an admin may hold or release a drain"}`,
			[]string{"HTTP 403", "admin token", "--hub-token-file"}},
		{"bad credentials", http.StatusUnauthorized, `{"error":"unauthorized"}`, []string{"HTTP 401", "--hub-token-file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, stdout, stderr := startHoldHub(t, tc.status, tc.reply)
			if code := h.setHold("ep-9", true, ""); code != exitError || stdout.Len() != 0 {
				t.Fatalf("exit = %d stdout = %q, want exit %d and no stdout", code, stdout.String(), exitError)
			}
			for _, w := range tc.want {
				if !strings.Contains(stderr.String(), w) {
					t.Errorf("stderr = %q, want it to contain %q", stderr.String(), w)
				}
			}
		})
	}
}

func TestHubDrainsStatusShowsActiveHolds(t *testing.T) {
	doc := &hubpb.HubDrainList{
		HubRepoId: "acme/app",
		Drains: []*hubpb.HubDrainEntry{
			{BeadId: "ep-1", Kind: "epic", HoldCloseout: true, HoldReason: "manual-only\x1b", HeldBy: "admin",
				Progress: &hubpb.DrainView{Id: "ep-1", Kind: "epic", Priority: 1, Total: 2, Closed: 1}},
			{BeadId: "ep-2", Kind: "epic", Progress: &hubpb.DrainView{Id: "ep-2", Kind: "epic", Priority: 1, Total: 2, Closed: 1, HoldCloseout: true}},
			{BeadId: "ep-3", Kind: "epic", Progress: &hubpb.DrainView{Id: "ep-3", Kind: "epic", Priority: 1, Total: 2, Closed: 1}},
		},
	}
	srv := testHubDrainsServer(t, doc)
	var stdout, stderr bytes.Buffer
	h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
	if code := h.list("", true); code != exitOK {
		t.Fatalf("status exit = %d, stderr = %q", code, stderr.String())
	}
	want := strings.Join([]string{
		"ep-1 [epic] P1 1/2 closed, 0 workable, 0 blocked, 0 need a person",
		"  hold: closeout held by admin: manual-only",
		"ep-2 [epic] P1 1/2 closed, 0 workable, 0 blocked, 0 need a person",
		"  hold: closeout held",
		"ep-3 [epic] P1 1/2 closed, 0 workable, 0 blocked, 0 need a person",
	}, "\n") + "\n"
	if stdout.String() != want {
		t.Fatalf("status output:\ngot:\n%s\nwant:\n%s", stdout.String(), want)
	}

	// --json carries the hold state of each entry.
	stdout.Reset()
	h.asJSON = true
	if code := h.list("ep-1", true); code != exitOK {
		t.Fatalf("status --json exit = %d, stderr = %q", code, stderr.String())
	}
	var got struct {
		Drains []struct {
			BeadID       string `json:"beadId"`
			HoldCloseout bool   `json:"holdCloseout"`
			HoldReason   string `json:"holdReason"`
			HeldBy       string `json:"heldBy"`
		} `json:"drains"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || len(got.Drains) != 1 || !got.Drains[0].HoldCloseout || got.Drains[0].HeldBy != "admin" || !strings.HasPrefix(got.Drains[0].HoldReason, "manual-only") {
		t.Fatalf("status --json = %q (%v), want the held entry", stdout.String(), err)
	}
}

func TestDrainHoldFlagsAreValidatedBeforeAnyHubCall(t *testing.T) {
	long := strings.Repeat("x", maxDrainHoldReasonBytes+1)
	for _, tc := range []struct {
		name string
		argv []string
		want string
	}{
		{"hold-reason without hold", []string{"add", "ep-1", "--hold-reason", "why"}, "--hold-reason: needs --hold"},
		{"hold-reason too long", []string{"add", "ep-1", "--hold", "--hold-reason", long}, "over 256 bytes"},
		{"hold without id", []string{"hold"}, "usage:"},
		{"hold reason too long", []string{"hold", "ep-1", "--reason", long}, "over 256 bytes"},
		{"hold extra args", []string{"hold", "ep-1", "ep-2"}, "usage:"},
		{"unhold without id", []string{"unhold"}, "usage:"},
		{"unhold takes no reason", []string{"unhold", "ep-1", "--reason", "x"}, "unrecognized arguments: --reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := runDrainSubcommand(tc.argv, options{}, &stdout, &stderr); code != exitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit %d stdout %q stderr %q, want exit %d naming %q", code, stdout.String(), stderr.String(), exitUsage, tc.want)
			}
		})
	}
}
