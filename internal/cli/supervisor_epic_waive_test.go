package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

const testWaiveSHA = "0123456789abcdef0123456789abcdef01234567"

func TestSupervisorEpicWaiveHubMode(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody map[string]any
	status := http.StatusOK
	reply := acceptance.State{
		SchemaVersion: acceptance.StateSchemaV1,
		Status:        acceptance.StatusWaived,
		HeadSHA:       testWaiveSHA,
		Waiver: &acceptance.Waiver{
			HeadSHA:   testWaiveSHA,
			Actor:     "aaron",
			ActorRole: acceptance.RoleAdmin,
			Reason:    "verified manually",
			WaivedAt:  "2026-12-21T22:00:00Z",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_ = json.NewEncoder(w).Encode(reply)
		} else {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden", "message": "admin only"})
		}
	}))
	defer srv.Close()

	prev := newSupervisorActionClient
	t.Cleanup(func() { newSupervisorActionClient = prev })
	newSupervisorActionClient = func(io.Writer) (*hubAPIClient, error) {
		return &hubAPIClient{
			base:  srv.URL,
			token: func() string { return "admin-secret" },
			http:  srv.Client(),
		}, nil
	}

	var stdout, stderr bytes.Buffer
	code := runSupervisorSubcommand([]string{
		"epic", "waive",
		"--hub-repo", "tehomio/lotan",
		"--head-sha", testWaiveSHA,
		"--reason", "verified manually",
		"--json",
		"lotan-e1",
	}, options{}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/v1/repos/tehomio%2Flotan/epics/lotan-e1/acceptance/waive" && gotPath != "/api/v1/repos/tehomio/lotan/epics/lotan-e1/acceptance/waive" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotAuth != "Bearer admin-secret" {
		t.Errorf("Authorization = %q, want Bearer admin-secret", gotAuth)
	}
	if gotBody["headSha"] != testWaiveSHA || gotBody["reason"] != "verified manually" {
		t.Errorf("body = %v", gotBody)
	}
	var gotState acceptance.State
	if err := json.Unmarshal(stdout.Bytes(), &gotState); err != nil {
		t.Fatalf("unmarshal stdout JSON: %v (%q)", err, stdout.String())
	}
	if !gotState.SatisfiedFor(testWaiveSHA) {
		t.Errorf("returned state %+v does not satisfy %s", gotState, testWaiveSHA)
	}

	// Refused by hub (403) exits 1 (exitHubRefused).
	status = http.StatusForbidden
	stdout.Reset()
	stderr.Reset()
	code = runSupervisorSubcommand([]string{
		"epic", "waive",
		"--hub-repo", "tehomio/lotan",
		"--head-sha", testWaiveSHA,
		"--reason", "not allowed",
		"lotan-e1",
	}, options{}, &stdout, &stderr)
	if code != exitHubRefused {
		t.Fatalf("403 code = %d, want %d (stderr=%q)", code, exitHubRefused, stderr.String())
	}
}

func TestSupervisorEpicWaiveLocalMode(t *testing.T) {
	repo := t.TempDir()
	stateDir := t.TempDir()
	fakeBeads := beads.NewFake()
	fakeBeads.Records["lotan-e2"] = beads.Record{
		ID:        "lotan-e2",
		Title:     "Local Epic",
		IssueType: "epic",
		Status:    beads.StatusOpen,
		Metadata:  json.RawMessage(`{"openspec_change":"my-change"}`),
	}

	prevBeads := newWaiveBeadsClient
	prevClock := waiveClock
	t.Cleanup(func() {
		newWaiveBeadsClient = prevBeads
		waiveClock = prevClock
	})
	newWaiveBeadsClient = func(config.Config) beads.Client { return fakeBeads }
	waiveClock = func() time.Time { return time.Date(2026, 12, 21, 22, 0, 0, 0, time.UTC) }

	var stdout, stderr bytes.Buffer
	code := runSupervisorSubcommand([]string{
		"epic", "waive",
		"--local",
		"--head-sha", testWaiveSHA,
		"--reason", "Emergency hotfix verified manually",
		"--json",
		"lotan-e2",
	}, options{repo: repo, stateDir: stateDir}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}

	// Sibling metadata key preserved and acceptance_json written with RoleAdmin waiver.
	updated := fakeBeads.Records["lotan-e2"]
	if !strings.Contains(string(updated.Metadata), `"openspec_change":"my-change"`) {
		t.Errorf("sibling openspec_change lost in metadata: %s", string(updated.Metadata))
	}
	st, err := acceptance.ReadState(updated)
	if err != nil || st == nil {
		t.Fatalf("ReadState = %v, %v", st, err)
	}
	if !st.SatisfiedFor(testWaiveSHA) || st.Status != acceptance.StatusWaived {
		t.Fatalf("state = %+v, want waived & satisfied for %s", st, testWaiveSHA)
	}

	// Journalled epic.acceptance_waived on _scheduler.
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = stateDir
	recs, err := journal.Read(store.New(cfg, nil).JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	found := false
	for _, r := range recs {
		if r.Event == events.EpicAcceptanceWaived && r.Data["epic"] == "lotan-e2" && r.Data["head_sha"] == testWaiveSHA {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s event in scheduler journal, got %+v", events.EpicAcceptanceWaived, recs)
	}
}

func TestSupervisorEpicWaiveValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		argv []string
	}{
		{"empty reason", []string{"epic", "waive", "--local", "--head-sha", testWaiveSHA, "--reason", "  ", "lotan-e1"}},
		{"short sha", []string{"epic", "waive", "--local", "--head-sha", "abc123", "--reason", "ok", "lotan-e1"}},
		{"missing mode", []string{"epic", "waive", "--head-sha", testWaiveSHA, "--reason", "ok", "lotan-e1"}},
		{"both modes", []string{"epic", "waive", "--local", "--hub-repo", "r", "--head-sha", testWaiveSHA, "--reason", "ok", "lotan-e1"}},
		{"missing epic", []string{"epic", "waive", "--local", "--head-sha", testWaiveSHA, "--reason", "ok"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := runSupervisorSubcommand(tc.argv, options{}, &stdout, &stderr); code != exitUsage {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, exitUsage, stderr.String())
			}
		})
	}
}

func TestCloseoutAdapterPopulatesAcceptanceFields(t *testing.T) {
	fakeBeads := beads.NewFake()
	waived, err := acceptance.ApplyWaiver(nil, testWaiveSHA, "aaron", acceptance.RoleAdmin, "ok", time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := acceptance.MergeMetadata(json.RawMessage(`{"openspec_change":"feat-x"}`), waived)
	if err != nil {
		t.Fatal(err)
	}
	fakeBeads.Records["lotan-e3"] = beads.Record{
		ID:        "lotan-e3",
		IssueType: "epic",
		Status:    beads.StatusOpen,
		Metadata:  meta,
	}

	src := &prodCloseoutSource{
		beadsFor: func(config.Config) beads.Client { return fakeBeads },
		lifecycle: func(string, []string) (lifecycleconfig.Effective, error) {
			return lifecycleconfig.Effective{
				TerminalGate: lifecycleconfig.TerminalGate{Choice: lifecycleconfig.Choice{Point: lifecycleconfig.Point[string]{Value: "merged-pr", Source: lifecycleconfig.Core}}},
				Acceptance: lifecycleconfig.Acceptance{
					Mode: lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired, Source: lifecycleconfig.Core},
				},
			}, nil
		},
	}

	cfg := config.DefaultConfig(t.TempDir())
	epic, err := src.inFlight(supervisorTarget{Local: true, RepoRoot: cfg.RepoRoot, Config: cfg}, fakeBeads, model.EpicCloseout{
		Epic:  "lotan-e3",
		Stage: model.CloseoutPROpen,
	})
	if err != nil {
		t.Fatalf("inFlight: %v", err)
	}
	if !epic.AcceptanceRequired || epic.AcceptanceStatus != acceptance.StatusWaived || epic.AcceptanceWaivedSHA != testWaiveSHA {
		t.Fatalf("CloseoutEpic acceptance fields = %+v", epic)
	}
}
