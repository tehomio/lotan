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
	"google.golang.org/protobuf/proto"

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

func TestDrainStatusReportsFleetIdleWaitingForDecisionsHub(t *testing.T) {
	t.Run("hub mode reports pending questions and needs_you escalations when 0 workable", func(t *testing.T) {
		drainList := &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{{
				BeadId: "ep-1",
				Kind:   "epic",
				Progress: &hubpb.DrainView{
					Id: "ep-1", Kind: "epic", Priority: 1, Total: 3, Closed: 1, Workable: 0,
					NeedsHuman: []string{"ep-1.3"},
					Wedged:     true,
				},
			}},
		}
		clients := &hubpb.ClientList{
			Clients: []*hubpb.ClientInfo{{
				ClientId:  "worker-1",
				HubRepoId: "acme/app",
				Status:    hubpb.ClientStatus_CLIENT_STATUS_LIVE,
			}},
		}
		clientState := &hubpb.RepoState{
			Board: &hubpb.BoardView{
				Fleet: &hubpb.FleetView{
					InProgress: []*hubpb.RunView{{
						Run: "ep-1.2", Bead: "ep-1.2", NeedsInput: true,
					}},
					Questions: []*hubpb.QuestionView{{
						Run: "ep-1.2", QuestionId: "q-1", Question: "Approve $50 spend?",
					}},
				},
			},
		}
		supervisors := &hubpb.SupervisorList{
			Supervisors: []*hubpb.SupervisorInfo{{
				SupervisorId: "sup-1",
				Status:       hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE,
			}},
		}
		supRuntime := &hubpb.SupervisorRuntimeState{
			SupervisorId: "sup-1",
			Escalations: []*hubpb.SupervisorEscalation{
				{
					Id: "esc-1", Repo: "acme/app", BeadId: "ep-1.3",
					Kind: "parked-needs-human", Disposition: "needs_decision",
					Severity: "sev2", NeedsYou: true,
					Summary: "ep-1.3 parked: needs human decision",
				},
				{
					Id: "esc-other", Repo: "other/repo", BeadId: "oth-1",
					Kind: "worker-question", Disposition: "needs_decision",
					NeedsYou: true, Summary: "unrelated repo question",
				},
			},
		}

		srv := startProtoHubRoutes(t, map[string]proto.Message{
			"/api/v1/repos/acme/app/drains":     drainList,
			"/api/v1/repos/acme%2Fapp/drains":   drainList,
			"/api/v1/clients":                   clients,
			"/api/v1/clients/worker-1/state":    clientState,
			"/api/v1/supervisors":               supervisors,
			"/api/v1/supervisors/sup-1/runtime": supRuntime,
		})

		var stdout, stderr bytes.Buffer
		h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
		if code := h.list("", true); code != exitOK {
			t.Fatalf("list(status=true) = %d, stderr=%q", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "the fleet is idle, it waits for: ") {
			t.Fatalf("missing fleet-idle line:\n%s", out)
		}
		if !strings.Contains(out, "Approve $50 spend?") || !strings.Contains(out, "ep-1.3 parked: needs human decision") {
			t.Fatalf("fleet-idle line missing expected decisions:\n%s", out)
		}
		if strings.Contains(out, "unrelated repo question") {
			t.Fatalf("fleet-idle line leaked escalation from another repo:\n%s", out)
		}
	})

	t.Run("hub mode falls back gracefully to progress needs-human/no-auto/blocked on endpoint errors", func(t *testing.T) {
		srv := testHubDrainsServer(t, &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{{
				BeadId: "ep-1",
				Kind:   "epic",
				Progress: &hubpb.DrainView{
					Id: "ep-1", Kind: "epic", Priority: 1, Total: 2, Closed: 0, Workable: 0,
					NeedsHuman: []string{"ep-1.1"},
					NoAuto:     []string{"ep-1.2"},
					Wedged:     true,
				},
			}},
		})
		var stdout, stderr bytes.Buffer
		h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
		if code := h.list("", true); code != exitOK {
			t.Fatalf("list(status=true) = %d, stderr=%q", code, stderr.String())
		}
		out := stdout.String()
		want := "the fleet is idle, it waits for: ep-1.1 (needs-human); ep-1.2 (no-auto)\n"
		if !strings.Contains(out, want) {
			t.Fatalf("fallback output missing %q:\n%s", want, out)
		}
	})

	t.Run("hub mode omits fleet idle line when workable or active non-input run exists", func(t *testing.T) {
		srv := testHubDrainsServer(t, &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{{
				BeadId: "ep-1",
				Kind:   "epic",
				Progress: &hubpb.DrainView{
					Id: "ep-1", Kind: "epic", Priority: 1, Total: 2, Closed: 0, Workable: 1,
					NeedsHuman: []string{"ep-1.2"},
				},
			}},
		})
		var stdout, stderr bytes.Buffer
		h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
		if code := h.list("", true); code != exitOK {
			t.Fatalf("list(status=true) = %d, stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "the fleet is idle, it waits for:") {
			t.Fatalf("workable hub drain must omit fleet-idle line:\n%s", stdout.String())
		}

		// 0 workable, but a live worker has an active non-input run in progress -> omit line.
		drains2 := &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{{
				BeadId: "ep-1", Kind: "epic",
				Progress: &hubpb.DrainView{
					Id: "ep-1", Kind: "epic", Priority: 1, Total: 2, Closed: 0, Workable: 0,
					NeedsHuman: []string{"ep-1.2"},
				},
			}},
		}
		srv2 := startProtoHubRoutes(t, map[string]proto.Message{
			"/api/v1/repos/acme/app/drains":   drains2,
			"/api/v1/repos/acme%2Fapp/drains": drains2,
			"/api/v1/clients": &hubpb.ClientList{
				Clients: []*hubpb.ClientInfo{{
					ClientId: "worker-1", HubRepoId: "acme/app", Status: hubpb.ClientStatus_CLIENT_STATUS_LIVE,
				}},
			},
			"/api/v1/clients/worker-1/state": &hubpb.RepoState{
				Board: &hubpb.BoardView{
					Fleet: &hubpb.FleetView{
						InProgress: []*hubpb.RunView{{Run: "ep-1.1", Bead: "ep-1.1", NeedsInput: false}},
					},
				},
			},
		})

		stdout.Reset()
		stderr.Reset()
		h2 := &hubDrains{base: srv2.URL, repoID: "acme/app", client: srv2.Client(), stdout: &stdout, stderr: &stderr}
		if code := h2.list("", true); code != exitOK {
			t.Fatalf("list(status=true) = %d, stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "the fleet is idle, it waits for:") {
			t.Fatalf("active in-progress hub worker must omit fleet-idle line:\n%s", stdout.String())
		}
	})

	t.Run("filtered hub drain status judges fleet idleness across all active drains", func(t *testing.T) {
		srv := testHubDrainsServer(t, &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{
				{
					BeadId: "A", Kind: "epic",
					Progress: &hubpb.DrainView{
						Id: "A", Kind: "epic", Priority: 1, Total: 1, Closed: 0, Workable: 0,
						NeedsHuman: []string{"a-held"}, Wedged: true,
					},
				},
				{
					BeadId: "B", Kind: "epic",
					Progress: &hubpb.DrainView{
						Id: "B", Kind: "epic", Priority: 1, Total: 2, Closed: 0, Workable: 2,
					},
				},
			},
		})
		var stdout, stderr bytes.Buffer
		h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
		if code := h.list("A", true); code != exitOK {
			t.Fatalf("list(A, status=true) = %d, stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "the fleet is idle, it waits for:") {
			t.Fatalf("filtered hub status A must omit fleet-idle line while drain B has workable work:\n%s", stdout.String())
		}

		// When unrelated drain B has no measured progress (nil), filtered hub
		// status A still exits 0 and omits the fleet-idle line.
		srvUnmeasured := testHubDrainsServer(t, &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{
				{
					BeadId: "A", Kind: "epic",
					Progress: &hubpb.DrainView{
						Id: "A", Kind: "epic", Priority: 1, Total: 1, Closed: 0, Workable: 0,
						NeedsHuman: []string{"a-held"}, Wedged: true,
					},
				},
				{BeadId: "B", Kind: "epic"},
			},
		})
		stdout.Reset()
		stderr.Reset()
		hUnmeasured := &hubDrains{base: srvUnmeasured.URL, repoID: "acme/app", client: srvUnmeasured.Client(), stdout: &stdout, stderr: &stderr}
		if code := hUnmeasured.list("A", true); code != exitOK {
			t.Fatalf("list(A, status=true) with unmeasured B = %d, stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "the fleet is idle, it waits for:") {
			t.Fatalf("filtered hub status A must omit fleet-idle line when drain B has nil progress:\n%s", stdout.String())
		}
	})

	t.Run("hub fallback omits fleet idle line when endpoints fail and drain is not wedged", func(t *testing.T) {
		srv := testHubDrainsServer(t, &hubpb.HubDrainList{
			HubRepoId: "acme/app",
			Drains: []*hubpb.HubDrainEntry{{
				BeadId: "ep-1", Kind: "epic",
				Progress: &hubpb.DrainView{
					Id: "ep-1", Kind: "epic", Priority: 1, Total: 2, Closed: 0, Workable: 0,
					NeedsHuman: []string{"ep-1.1"}, Wedged: false,
				},
			}},
		})
		var stdout, stderr bytes.Buffer
		h := &hubDrains{base: srv.URL, repoID: "acme/app", client: srv.Client(), stdout: &stdout, stderr: &stderr}
		if code := h.list("", true); code != exitOK {
			t.Fatalf("list(status=true) = %d, stderr=%q", code, stderr.String())
		}
		if strings.Contains(stdout.String(), "the fleet is idle, it waits for:") {
			t.Fatalf("unwedged hub fallback must omit fleet-idle line when live endpoints are unreadable:\n%s", stdout.String())
		}
	})
}
