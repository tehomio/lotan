package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
)

var deployAuthT0 = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// deployAuthEnv pins what the deploy-auth verb reads from its environment: no
// worker pane ($LOTAN_RUN), no hub lease, and a clock the test moves by
// assigning to the returned time (never by sleeping).
func deployAuthEnv(t *testing.T, now time.Time) *time.Time {
	t.Helper()
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "")
	t.Setenv(worker.EnvHubLease, "")
	clock := now
	prev := deployAuthNow
	deployAuthNow = func() time.Time { return clock }
	t.Cleanup(func() { deployAuthNow = prev })
	return &clock
}

// deployAuthDoc runs `drain deploy-auth --json args...` through the standalone
// verb entry and decodes the lotan.drain.deploy-auth/v1 document.
func deployAuthDoc(t *testing.T, opts options, args ...string) deployAuthDocument {
	t.Helper()
	code, out, errOut := drainCmd(opts, append([]string{"deploy-auth", "--json"}, args...)...)
	if code != exitOK {
		t.Fatalf("deploy-auth %v = %d: %q", args, code, errOut)
	}
	var doc deployAuthDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if doc.Schema != "lotan.drain.deploy-auth/v1" {
		t.Fatalf("schema = %q", doc.Schema)
	}
	return doc
}

func deployAuthEvents(t *testing.T, opts options) []events.Event {
	t.Helper()
	var out []events.Event
	for _, e := range admissionJournal(t, opts) {
		if strings.HasPrefix(e.Event, "deploy_auth.") {
			out = append(out, e)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#lotan drain deploy-auth manages repo-level blanket deploy authorization
func TestDeployAuthStandaloneGrantExtendRevokeInspect(t *testing.T) {
	clock := deployAuthEnv(t, deployAuthT0)
	opts := drainOptions(t, "")

	if doc := deployAuthDoc(t, opts); doc.Source != "standalone" || doc.Status != "none" || doc.Active || doc.Effective || doc.Grant != nil {
		t.Fatalf("before any grant: %+v", doc)
	}

	granted := deployAuthDoc(t, opts, "--for", "4h", "--note", "maint window")
	if !granted.Active || !granted.Effective || granted.Status != "active" || granted.Grant == nil ||
		granted.Grant.GrantID == "" || granted.Grant.ExpiresAt != "2030-01-02T07:04:05Z" || granted.Grant.Note != "maint window" || granted.Grant.NoExpiry {
		t.Fatalf("after --for 4h: %+v grant %+v", granted, granted.Grant)
	}
	if again := deployAuthDoc(t, opts); again.Grant == nil || again.Grant.GrantID != granted.Grant.GrantID || !again.Effective {
		t.Fatalf("inspect after the grant: %+v", again)
	}
	if evs := deployAuthEvents(t, opts); len(evs) != 1 || evs[0].Event != events.DeployAuthGranted || evs[0].Actor != events.ActorHuman {
		t.Fatalf("journal after the grant: %+v", evs)
	}

	extended := deployAuthDoc(t, opts, "--expires", "2030-01-02T11:04:05Z")
	if extended.Grant.GrantID == granted.Grant.GrantID || extended.Grant.ExpiresAt != "2030-01-02T11:04:05Z" || !extended.Effective {
		t.Fatalf("re-grant must replace the grant under a new id: %+v", extended.Grant)
	}

	*clock = deployAuthT0.Add(9 * time.Hour)
	if expired := deployAuthDoc(t, opts); expired.Status != "expired" || expired.Active || expired.Effective || !strings.Contains(expired.Reason, "expired") {
		t.Fatalf("past the expiry: %+v", expired)
	}

	forever := deployAuthDoc(t, opts, "--no-expiry")
	if !forever.Effective || forever.Grant == nil || !forever.Grant.NoExpiry || forever.Grant.ExpiresAt != "" {
		t.Fatalf("--no-expiry: %+v grant %+v", forever, forever.Grant)
	}

	revoked := deployAuthDoc(t, opts, "--revoke", "--note", "window over")
	if revoked.Status != "revoked" || revoked.Active || revoked.Effective || revoked.RevokedAt == "" || revoked.RevokeNote != "window over" || revoked.RevokedBy == "" {
		t.Fatalf("after --revoke: %+v", revoked)
	}
	n := len(deployAuthEvents(t, opts))
	if again := deployAuthDoc(t, opts, "--revoke"); again.Status != "revoked" || len(deployAuthEvents(t, opts)) != n {
		t.Fatalf("a second revoke must change nothing: %+v", again)
	}

	text := mustDrain(t, opts, "deploy-auth")
	if !strings.HasPrefix(text, "deploy-auth: revoked, effective false") {
		t.Fatalf("text = %q", text)
	}
}

func TestDeployAuthRefusalsExitTwoAndWriteNothing(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	opts := drainOptions(t, "")
	longNote := strings.Repeat("x", 257)
	for _, argv := range [][]string{
		{"--for", "0s"},
		{"--for", "-1h"},
		{"--for", "soon"},
		{"--expires", "2020-01-01T00:00:00Z"},
		{"--expires", "tomorrow"},
		{"--for", "1h", "--no-expiry"},
		{"--for", "1h", "--expires", "2031-01-01T00:00:00Z"},
		{"--revoke", "--for", "1h"},
		{"--revoke", "--no-expiry"},
		{"--note", "no lifetime"},
		{"--for", "1h", "--note", longNote},
	} {
		if code, out, errOut := drainCmd(opts, append([]string{"deploy-auth"}, argv...)...); code != exitUsage || out != "" || errOut == "" {
			t.Errorf("deploy-auth %v = %d stdout=%q stderr=%q, want exit 2 with a diagnostic", argv, code, out, errOut)
		}
	}
	if evs := deployAuthEvents(t, opts); len(evs) != 0 {
		t.Fatalf("refusals wrote %+v", evs)
	}

	// --repo and a positional repo are mutually exclusive.
	if code, _, _ := drainCmd(opts, "deploy-auth", "--for", "1h", "some-repo"); code != exitUsage {
		t.Errorf("--repo plus a positional repo = %d, want 2", code)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-pane lotan-deploy enforces live blanket deploy authorization and deploy_hold
func TestDeployAuthWorkerPaneMayInspectButNotMutate(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	opts := drainOptions(t, "")
	deployAuthDoc(t, opts, "--for", "1h")

	t.Setenv(worker.EnvRun, "pane-run")
	for _, argv := range [][]string{{"--for", "1h"}, {"--expires", "2031-01-01T00:00:00Z"}, {"--no-expiry"}, {"--revoke"}, {"--note", "x"}} {
		code, out, errOut := drainCmd(opts, append([]string{"deploy-auth"}, argv...)...)
		if code != exitUsage || out != "" || !strings.Contains(errOut, worker.EnvRun) {
			t.Errorf("deploy-auth %v in a pane = %d stdout=%q stderr=%q, want exit 2 naming $%s", argv, code, out, errOut, worker.EnvRun)
		}
	}
	if n := len(deployAuthEvents(t, opts)); n != 1 {
		t.Fatalf("a pane mutation reached the journal: %d deploy_auth events", n)
	}
	if doc := deployAuthDoc(t, opts); !doc.Effective || doc.Source != "standalone" {
		t.Fatalf("read-only inspect in a pane: %+v", doc)
	}
}

func TestDeployAuthPositionalRepoResolvesThroughTheRegistry(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "tevel", "git@github.com:acme/tevel.git")
	mustRun(t, "repo", "register", repo, "--alias", "tev")

	mustRun(t, "drain", "deploy-auth", "--for", "8h", "tev")
	var doc deployAuthDocument
	if err := json.Unmarshal([]byte(mustRun(t, "--json", "drain", "deploy-auth", "tev")), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.RepoRoot != repo || !doc.Effective || doc.Grant == nil || doc.Grant.ExpiresAt != "2030-01-02T11:04:05Z" {
		t.Fatalf("doc = %+v", doc)
	}
	if code, _, _ := runCapture(t, "--repo", repo, "drain", "deploy-auth", "tev"); code != exitUsage {
		t.Errorf("--repo plus a positional repo = %d, want 2", code)
	}
}

// mirrorState is a hub DeployAuthState a connected worker host mirrored.
func mirrorState(mut func(*hubpb.DeployAuthState)) *hubpb.DeployAuthState {
	s := &hubpb.DeployAuthState{
		HubRepoId: "acme/app", GrantId: "g1", GrantedBy: "ops", GrantedAt: "2030-01-02T00:00:00Z", ExpiresAt: "2030-01-02T09:00:00Z",
		Note: "overnight", Active: true, Effective: true, Status: "active",
	}
	if mut != nil {
		mut(s)
	}
	return s
}

func TestDeployAuthHubMirrorFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		write     func(t *testing.T, stateDir string)
		now       time.Time
		status    string
		active    bool
		effective bool
		hold      bool
		reason    string
	}{
		{name: "fresh active grant is effective", status: "active", active: true, effective: true, now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "30s", deployAuthT0.Add(-time.Minute))
		}},
		{name: "stale_after widens the ceiling", status: "active", active: true, effective: true, now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "5m", deployAuthT0.Add(-9*time.Minute))
		}},
		{name: "missing", status: "unavailable", reason: "missing", now: deployAuthT0, write: func(*testing.T, string) {}},
		{name: "disconnected", status: "unavailable", reason: "disconnected", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "30s", deployAuthT0)
			if err := hubclient.MarkDeployAuthDisconnected(dir, deployAuthT0); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable", status: "unavailable", reason: "unreadable", now: deployAuthT0, write: func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Dir(hubclient.DeployAuthMirrorPath(dir)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(hubclient.DeployAuthMirrorPath(dir), []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stale", status: "unavailable", reason: "stale", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "30s", deployAuthT0.Add(-3*time.Minute))
		}},
		{name: "observed in the future", status: "unavailable", reason: "future", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "30s", deployAuthT0.Add(time.Hour))
		}},
		{name: "future observed_at still reports the hold", status: "unavailable", hold: true, reason: "future", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(func(s *hubpb.DeployAuthState) { s.DeployHold, s.HoldReason, s.Effective = true, "change freeze", false }), "30s", deployAuthT0.Add(time.Hour))
		}},
		{name: "deploy_hold", status: "active", active: true, hold: true, reason: "held: change freeze", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(func(s *hubpb.DeployAuthState) { s.DeployHold, s.HoldReason, s.Effective = true, "change freeze", false }), "30s", deployAuthT0)
		}},
		{name: "expired since the mirror was written", status: "expired", reason: "expired", now: deployAuthT0.Add(10 * time.Hour), write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(nil), "10h", deployAuthT0.Add(10*time.Hour))
		}},
		{name: "revoked", status: "revoked", reason: "revoked", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, mirrorState(func(s *hubpb.DeployAuthState) {
				s.Active, s.Effective, s.Status, s.RevokedAt, s.RevokedBy = false, false, "revoked", "2030-01-02T01:00:00Z", "ops"
			}), "30s", deployAuthT0)
		}},
		{name: "no grant", status: "none", reason: "no blanket", now: deployAuthT0, write: func(t *testing.T, dir string) {
			saveMirror(t, dir, &hubpb.DeployAuthState{HubRepoId: "acme/app", Status: "none"}, "30s", deployAuthT0)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deployAuthEnv(t, tc.now)
			t.Setenv(worker.EnvHubLease, "lease-1")
			opts := drainOptions(t, "")
			tc.write(t, opts.stateDir)
			doc := deployAuthDoc(t, opts)
			if doc.Source != "hub-mirror" || doc.Status != tc.status || doc.Active != tc.active || doc.Effective != tc.effective || doc.DeployHold != tc.hold {
				t.Fatalf("doc = %+v", doc)
			}
			if !strings.Contains(doc.Reason, tc.reason) {
				t.Fatalf("reason = %q, want it to mention %q", doc.Reason, tc.reason)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#lotan drain deploy-auth manages repo-level blanket deploy authorization
func TestDeployAuthHonoursHubReportedNotEffective(t *testing.T) {
	const reason = "lotan-server reports the grant not in effect"
	t.Run("mirror", func(t *testing.T) {
		deployAuthEnv(t, deployAuthT0)
		t.Setenv(worker.EnvHubLease, "lease-1")
		opts := drainOptions(t, "")
		saveMirror(t, opts.stateDir, mirrorState(func(s *hubpb.DeployAuthState) { s.Effective = false }), "30s", deployAuthT0)
		doc := deployAuthDoc(t, opts)
		if doc.Effective || !doc.Active || !strings.Contains(doc.Reason, reason) {
			t.Fatalf("doc = %+v", doc)
		}
		saveMirror(t, opts.stateDir, mirrorState(nil), "30s", deployAuthT0)
		if doc := deployAuthDoc(t, opts); !doc.Effective || strings.Contains(doc.Reason, reason) {
			t.Fatalf("control doc = %+v", doc)
		}
	})
	t.Run("hub", func(t *testing.T) {
		deployAuthEnv(t, deployAuthT0)
		hub := startFakeDeployAuthHub(t)
		hub.status = &hubpb.HubDeployAuthStatus{
			HubRepoId: "acme/app", Active: true, Effective: false, Status: "active",
			Grant: &hubpb.HubDeployAuthGrant{GrantId: "g1", ExpiresAt: "2030-01-02T09:00:00Z"},
		}
		code, out, errOut := runCapture(t, "--repo", hub.root, "--json", "drain", "deploy-auth")
		if code != exitOK {
			t.Fatalf("deploy-auth = %d: %q", code, errOut)
		}
		var doc deployAuthDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		if doc.Source != "hub" || doc.Effective || !doc.Active || !strings.Contains(doc.Reason, reason) {
			t.Fatalf("doc = %+v", doc)
		}
	})
}

func saveMirror(t *testing.T, stateDir string, s *hubpb.DeployAuthState, staleAfter string, observed time.Time) {
	t.Helper()
	if err := hubclient.SaveDeployAuthMirror(stateDir, s, staleAfter, observed); err != nil {
		t.Fatal(err)
	}
}

func TestDeployAuthHubModeGrantExtendRevokeInspect(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	hub := startFakeDeployAuthHub(t)
	run := func(args ...string) deployAuthDocument {
		t.Helper()
		code, out, errOut := runCapture(t, append([]string{"--repo", hub.root, "--json", "drain", "deploy-auth"}, args...)...)
		if code != exitOK {
			t.Fatalf("deploy-auth %v = %d: %q", args, code, errOut)
		}
		var doc deployAuthDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		return doc
	}
	hub.status = &hubpb.HubDeployAuthStatus{
		HubRepoId: "acme/app", Active: true, Effective: false, Status: "active", DeployHold: true, HoldReason: "freeze",
		Grant: &hubpb.HubDeployAuthGrant{GrantId: "g9", GrantedBy: "ops", GrantedAt: "2030-01-02T00:00:00Z", ExpiresAt: "2030-01-02T09:00:00Z", Note: "n"},
	}
	if doc := run(); doc.Source != "hub" || doc.HubRepoID != "acme/app" || !doc.Active || doc.Effective || !doc.DeployHold || doc.HoldReason != "freeze" || doc.Grant == nil || doc.Grant.GrantID != "g9" {
		t.Fatalf("inspect = %+v", doc)
	}

	hub.status = &hubpb.HubDeployAuthStatus{HubRepoId: "acme/app", Active: true, Effective: true, Status: "active", Grant: &hubpb.HubDeployAuthGrant{GrantId: "g10", ExpiresAt: "2030-01-02T07:04:05Z"}}
	if doc := run("--for", "4h", "--note", "maint"); !doc.Effective || doc.Grant.GrantID != "g10" {
		t.Fatalf("grant = %+v", doc)
	}
	run("--expires", "2031-01-01T00:00:00Z")
	run("--no-expiry")
	hub.status = &hubpb.HubDeployAuthStatus{HubRepoId: "acme/app", Status: "revoked", RevokedBy: "ops", RevokedAt: "2030-01-02T05:00:00Z", Grant: &hubpb.HubDeployAuthGrant{GrantId: "g10"}}
	if doc := run("--revoke", "--note", "done"); doc.Status != "revoked" || doc.Effective || doc.RevokedBy != "ops" {
		t.Fatalf("revoke = %+v", doc)
	}

	reqs := hub.requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %+v", reqs)
	}
	for i, want := range []struct {
		method, duration, expires, note string
		noExpiry                        bool
	}{
		{method: http.MethodGet},
		{method: http.MethodPut, duration: "4h", note: "maint"},
		{method: http.MethodPut, expires: "2031-01-01T00:00:00Z"},
		{method: http.MethodPut, noExpiry: true},
	} {
		var got hubpb.HubDeployAuthGrantRequest
		if reqs[i].method != want.method || reqs[i].uri != "/api/v1/repos/acme%2Fapp/deploy-auth" {
			t.Fatalf("request %d = %+v", i, reqs[i])
		}
		if reqs[i].body != "" {
			if err := protojson.Unmarshal([]byte(reqs[i].body), &got); err != nil {
				t.Fatal(err)
			}
		}
		if got.GetDuration() != want.duration || got.GetExpiresAt() != want.expires || got.GetNoExpiry() != want.noExpiry || got.GetNote() != want.note {
			t.Fatalf("request %d body = %q, want %+v", i, reqs[i].body, want)
		}
	}
	var revoke hubpb.HubDeployAuthRevokeRequest
	if reqs[4].method != http.MethodDelete || protojson.Unmarshal([]byte(reqs[4].body), &revoke) != nil || revoke.GetNote() != "done" {
		t.Fatalf("revoke request = %+v", reqs[4])
	}
}

func TestDeployAuthHubModeRefusalsReachNoHubAndDeniedMutationFails(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	hub := startFakeDeployAuthHub(t)
	if code, _, _ := runCapture(t, "--repo", hub.root, "drain", "deploy-auth", "--for", "0s"); code != exitUsage {
		t.Errorf("bad TTL = %d, want 2", code)
	}
	t.Setenv(worker.EnvRun, "pane")
	if code, _, _ := runCapture(t, "--repo", hub.root, "drain", "deploy-auth", "--revoke"); code != exitUsage {
		t.Errorf("pane revoke = %d, want 2", code)
	}
	if reqs := hub.requests(); len(reqs) != 0 {
		t.Fatalf("refused requests reached the hub: %+v", reqs)
	}

	t.Setenv(worker.EnvRun, "")
	hub.denyMutations = http.StatusForbidden
	code, _, errOut := runCapture(t, "--repo", hub.root, "drain", "deploy-auth", "--for", "1h")
	if code != exitError || !strings.Contains(errOut, "403") {
		t.Fatalf("a hub 403 = %d stderr=%q, want exit 2 (exitError) naming it", code, errOut)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#status and drain status surface active deploy authorization
func TestStatusAndDrainStatusSurfaceAnActiveGrant(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	opts := drainOptions(t, "")
	drainFake(t)

	// No grant: neither JSON document carries deploy_auth, neither text a line.
	jsonOpts := opts
	jsonOpts.json = true
	for _, verb := range [][]string{{"status"}, {"drain", "status"}} {
		code, out, errOut := drainRun(jsonOpts, verb...)
		var doc map[string]any
		if code != exitOK || json.Unmarshal([]byte(out), &doc) != nil {
			t.Fatalf("%v --json = %d: %q %q", verb, code, out, errOut)
		}
		if _, ok := doc["deploy_auth"]; ok {
			t.Fatalf("%v --json without a grant carries deploy_auth: %v", verb, doc["deploy_auth"])
		}
		if _, out, _ := drainRun(opts, verb...); strings.Contains(out, "deploy-auth") {
			t.Fatalf("%v text without a grant mentions deploy-auth:\n%s", verb, out)
		}
	}

	granted := deployAuthDoc(t, opts, "--for", "4h", "--note", "maint window")
	line := "deploy-auth: active, expires 2030-01-02T07:04:05Z [" + granted.Grant.GrantID + "] — maint window"

	// drain status shows it with zero drains active, in text and JSON.
	if got, want := mustDrain(t, opts, "status"), "no drain is active\n"+line+"\n"; got != want {
		t.Fatalf("drain status text = %q, want %q", got, want)
	}
	if code, out, errOut := drainRun(opts, "status"); code != exitOK || !strings.Contains(out, "\n"+line+"\n") {
		t.Fatalf("status text = %d %q %q, want the line", code, out, errOut)
	}
	for _, verb := range [][]string{{"status"}, {"drain", "status"}} {
		code, out, errOut := drainRun(jsonOpts, verb...)
		var doc struct {
			DeployAuth *struct {
				GrantID   string `json:"grant_id"`
				Active    bool   `json:"active"`
				Effective bool   `json:"effective"`
				Note      string `json:"note"`
			} `json:"deploy_auth"`
		}
		if code != exitOK || json.Unmarshal([]byte(out), &doc) != nil {
			t.Fatalf("%v --json = %d: %q %q", verb, code, out, errOut)
		}
		if a := doc.DeployAuth; a == nil || a.GrantID != granted.Grant.GrantID || !a.Active || !a.Effective || a.Note != "maint window" {
			t.Fatalf("%v --json deploy_auth = %+v", verb, a)
		}
	}

	// A revoked grant stops surfacing.
	deployAuthDoc(t, opts, "--revoke")
	if _, out, _ := drainRun(opts, "status"); strings.Contains(out, "deploy-auth") {
		t.Fatalf("status after the revoke mentions deploy-auth:\n%s", out)
	}
}

func TestHubDrainStatusSurfacesDeployAuthEvenWithNoDrains(t *testing.T) {
	deployAuthEnv(t, deployAuthT0)
	hub := startFakeDeployAuthHub(t)
	active := &hubpb.HubDeployAuthStatus{
		HubRepoId: "acme/app", Active: true, Effective: true, Status: "active",
		Grant: &hubpb.HubDeployAuthGrant{GrantId: "g7", ExpiresAt: "2030-01-02T07:04:05Z", Note: "overnight"},
	}
	hub.drains = &hubpb.HubDrainList{HubRepoId: "acme/app", DeployAuth: active}
	text := mustRun(t, "--repo", hub.root, "drain", "status")
	if want := "no hub drain is active on acme/app\ndeploy-auth: active, expires 2030-01-02T07:04:05Z [g7] — overnight\n"; text != want {
		t.Fatalf("text = %q, want %q", text, want)
	}
	var doc struct {
		DeployAuth struct {
			Active bool `json:"active"`
			Grant  struct {
				GrantID string `json:"grantId"`
			} `json:"grant"`
		} `json:"deployAuth"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--repo", hub.root, "--json", "drain", "status")), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.DeployAuth.Active || doc.DeployAuth.Grant.GrantID != "g7" {
		t.Fatalf("json deployAuth = %+v", doc.DeployAuth)
	}

	active.DeployHold, active.HoldReason, active.Effective = true, "freeze", false
	if text := mustRun(t, "--repo", hub.root, "drain", "status"); !strings.Contains(text, "deploy-auth: BLOCKED BY DEPLOY HOLD (freeze); grant active, expires 2030-01-02T07:04:05Z [g7]") {
		t.Fatalf("held text = %q", text)
	}
	hub.drains = &hubpb.HubDrainList{HubRepoId: "acme/app", DeployAuth: &hubpb.HubDeployAuthStatus{HubRepoId: "acme/app", Status: "none", DeployHold: true, HoldReason: "freeze"}}
	if text := mustRun(t, "--repo", hub.root, "drain", "status"); !strings.Contains(text, "deploy-auth: BLOCKED BY DEPLOY HOLD (freeze)") || strings.Contains(text, "grant active") {
		t.Fatalf("held-without-grant text = %q", text)
	}
	hub.drains = &hubpb.HubDrainList{HubRepoId: "acme/app", DeployAuth: &hubpb.HubDeployAuthStatus{HubRepoId: "acme/app", Status: "none"}}
	if text := mustRun(t, "--repo", hub.root, "drain", "status"); strings.Contains(text, "deploy-auth") {
		t.Fatalf("text without a grant = %q", text)
	}
}
