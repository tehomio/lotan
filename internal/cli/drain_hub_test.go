package cli

import (
	"bytes"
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

	stdout.Reset()
	h.asJSON = true
	if code := h.list("", false); code != exitOK {
		t.Fatalf("list(--json) exit = %d, stderr = %q", code, stderr.String())
	}
	var got hubpb.HubDrainList
	if err := protojson.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal --json: %v\n%s", err, stdout.String())
	}
	waiting := got.GetDrains()[0].GetProgress().GetWaitingOn()
	if len(waiting) != 2 || waiting[0].GetId() != "ep-9" || waiting[0].GetTitle() != "Release pipeline" {
		t.Errorf("progress.waitingOn = %v, want ep-9 titled Release pipeline then ep-10", waiting)
	}
	if !strings.Contains(stdout.String(), `"waitingOn"`) {
		t.Errorf("--json lacks progress.waitingOn:\n%s", stdout.String())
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
