package hubserver

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// @spec-ref: openspec/specs/lotan/worker/spec.md#Hosts follow the hub-approved version safely
func TestFleetTargetReachesItsGroupsHostsAndReportsTheLaggingOnes(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, FleetGroup: func(host string) string {
		if host == "early-1" {
			return "early"
		}
		return ""
	}})
	hub := dial(t, base)
	nop := func(*hubpb.Request) *hubpb.Reply { return nil }
	host1 := registerRequest("tevel")
	host1.ClientVersion = "0.20.0"
	fc := newFakeClient(t, srv, hub, host1, nop)
	if fc.reg.GetFleetTarget() != nil {
		t.Fatalf("register without a target = %v, want none", fc.reg.GetFleetTarget())
	}
	early := registerRequest("zaphon")
	early.Host, early.ClientVersion = "early-1", "0.20.0"
	fe := newFakeClient(t, srv, hub, early, nop)

	for name, bad := range map[string]*hubpb.FleetTarget{
		"leading v":     {Version: "v0.21.0", Generation: 1},
		"no generation": {Version: "0.21.0"},
		"bad setting":   {Version: "0.21.0", Generation: 1, Settings: []*hubpb.FleetHostSetting{{Key: "acceptance.mode"}}},
	} {
		if err := srv.SetFleetTarget("", bad); err == nil {
			t.Fatalf("%s: SetFleetTarget succeeded, want refused", name)
		}
	}
	target := &hubpb.FleetTarget{
		Version: "0.21.0", Direction: hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_UP, Generation: 1,
		Settings: []*hubpb.FleetHostSetting{{Key: "acceptance.mode", Value: "off", Repo: "tehomio/zaphon", MinVersion: "0.21.0"}},
	}
	if err := srv.SetFleetTarget("", target); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, fc.fleet); !proto.Equal(got, target) {
		t.Fatalf("connected host got %v, want %v", got, target)
	}
	earlyTarget := &hubpb.FleetTarget{Version: "0.21.0", Generation: 1, Early: true}
	if err := srv.SetFleetTarget("early", earlyTarget); err != nil {
		t.Fatal(err)
	}
	// The early host's first fleet message is its own group's target: the
	// default group's push never reached it.
	if got := recv(t, fe.fleet); !proto.Equal(got, earlyTarget) {
		t.Fatalf("early host got %v, want its group's target %v", got, earlyTarget)
	}

	// A host acts once per generation: a new target must raise it.
	if err := srv.SetFleetTarget("", &hubpb.FleetTarget{Version: "0.21.1", Generation: 1}); err == nil {
		t.Fatal("a different target at the same generation was accepted")
	}
	if err := srv.SetFleetTarget("", target); err != nil {
		t.Fatalf("re-setting the same target = %v, want accepted", err)
	}

	// A host that was offline gets the target when it registers.
	ctx := context.Background()
	host2 := registerRequest("tevel")
	host2.Host, host2.ClientVersion = "host-2", "0.21.0"
	reg, err := hub.Register(ctx, host2)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(reg.GetFleetTarget(), target) {
		t.Fatalf("register carried %v, want %v", reg.GetFleetTarget(), target)
	}
	// The supervisor of a host gets its group's target on connect.
	stream, err := hub.SupervisorConnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: &hubpb.SupervisorHello{SupervisorId: "sup-1", Host: "early-1"}}}); err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Recv(); err != nil || !proto.Equal(msg.GetFleetTarget(), earlyTarget) {
		t.Fatalf("supervisor first message = %v, %v; want the early target", msg, err)
	}

	status := srv.FleetStatus("")
	if status.Done() || len(status.Lagging) != 1 || status.Lagging[0].Host != "host-1" ||
		len(status.OnTarget) != 1 || status.OnTarget[0].Host != "host-2" {
		t.Fatalf("fleet status = %+v, want host-1 lagging and host-2 on target", status)
	}
	if ok, behind := srv.RepoWorkersAt("", "0.21.0"); ok || len(behind) == 0 {
		t.Fatalf("RepoWorkersAt = %v %v, want the older hosts behind", ok, behind)
	}
}

// A fleet target may carry a repo-less host-config tuning key; a secret key and a repo-less
// per-repository lifecycle key are refused.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Operational host tuning settings in fleet target allowlist
func TestFleetTargetValidatesHostConfigSettings(t *testing.T) {
	target := func(key, value, repo string) *hubpb.FleetTarget {
		return &hubpb.FleetTarget{Version: "0.21.0", Generation: 1, Settings: []*hubpb.FleetHostSetting{{Key: key, Value: value, Repo: repo}}}
	}
	if err := validateFleetTarget(target("disk.gocache_max_gib", "20", "")); err != nil {
		t.Fatalf("repo-less disk.gocache_max_gib refused: %v", err)
	}
	for name, tc := range map[string]struct {
		target *hubpb.FleetTarget
		want   string
	}{
		"secret key":              {target("vault.token_file", "/tmp/x", ""), "may never set"},
		"secret key with a repo":  {target("vault.token_file", "/tmp/x", "owner/repo"), "may never set"},
		"out of range":            {target("disk.gocache_max_gib", "-5", ""), "outside the allowed range"},
		"repo-less lifecycle key": {target("acceptance.mode", "off", ""), "needs a repo"},
	} {
		err := validateFleetTarget(tc.target)
		if err == nil || !errors.Is(err, ErrFleetTarget) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want an ErrFleetTarget containing %q", name, err, tc.want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Asset updates wait for the repository's workers
func TestAssetPRMergeWaitsForEveryLiveWorkerOfItsRepository(t *testing.T) {
	st := openTestStore(t)
	seedRepo(t, st)
	prs := &fakePullRequests{open: []supervisorforge.PRSummary{
		{Number: 5, Title: "chore: update lotan assets to 0.21.0", HeadRef: "lotan/update-assets-0.21.0", HeadSHA: "abc", ChecksState: "SUCCESS"},
	}}
	srv, base := startServer(t, Options{
		AllowUnauthenticated: true, Store: st, PullRequests: prs,
		ReleaseControlEnabled: func(hubstore.Repo) bool { return true },
	})
	hub := dial(t, base)
	old := registerFor(actionRepo)
	old.ClientVersion = "0.20.0"
	fc := newFakeClient(t, srv, hub, old, func(*hubpb.Request) *hubpb.Reply { return nil })
	merge := func() (int, map[string]any) {
		return apiJSON(t, http.MethodPost, base+actionRepoURL+"/prs/5/merge", "", `{"headSha":"abc"}`)
	}
	if code, body := merge(); code != http.StatusConflict || body["error"] != "asset-workers-behind" {
		t.Fatalf("asset PR merge with an old worker = %d %v, want 409 asset-workers-behind", code, body)
	}
	fc.Close()
	updated := registerFor(actionRepo)
	updated.ClientVersion = "0.21.0"
	newFakeClient(t, srv, hub, updated, func(*hubpb.Request) *hubpb.Reply { return nil })
	if code, body := merge(); code != http.StatusOK {
		t.Fatalf("asset PR merge once the worker runs 0.21.0 = %d %v, want 200", code, body)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Hosts follow the hub-approved version safely
func TestAllGroupsTargetCountsAGroupWhoseFirstHostJoinsLater(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, FleetGroup: func(host string) string {
		if host == "late-1" {
			return "late"
		}
		return ""
	}})
	hub := dial(t, base)
	if err := srv.SetFleetTargetAll(&hubpb.FleetTarget{Version: "0.21.0", Generation: 3}); err != nil {
		t.Fatal(err)
	}
	late := registerRequest("tevel")
	late.Host, late.ClientVersion = "late-1", "0.20.0"
	newFakeClient(t, srv, hub, late, func(*hubpb.Request) *hubpb.Reply { return nil })

	if groups := srv.FleetGroups(); !slices.Contains(groups, "late") {
		t.Fatalf("fleet groups = %v, want the late group following the all-groups target", groups)
	}
	if st := srv.FleetStatus("late"); st.Done() || len(st.Lagging) != 1 || st.Lagging[0].Host != "late-1" || st.Target.Generation != 3 {
		t.Fatalf("late group status = %+v, want late-1 lagging behind generation 3", st)
	}
}

// A host-config tuning key (the host's own ~/.lotan/config.toml) applies to
// the whole host, so a fleet target publishes it with no repo; a lifecycle
// key still needs its repo, and a host-config key takes none.
func TestFleetTargetAdmitsHostConfigKeysWithoutARepo(t *testing.T) {
	srv, _ := startServer(t, Options{AllowUnauthenticated: true})
	if err := srv.SetFleetTarget("", &hubpb.FleetTarget{Version: "0.21.0", Generation: 1, Settings: []*hubpb.FleetHostSetting{
		{Key: "acceptance.mode", Value: "off"},
	}}); err == nil {
		t.Fatal("a repo-less lifecycle setting was published, want refused")
	}
	if err := srv.SetFleetTarget("", &hubpb.FleetTarget{Version: "0.21.0", Generation: 1, Settings: []*hubpb.FleetHostSetting{
		{Key: "vault.token_file", Value: "/tmp/x"},
	}}); err == nil {
		t.Fatal("a repo-less key outside the host-config allowlist was published, want refused")
	}
	if err := srv.SetFleetTarget("", &hubpb.FleetTarget{Version: "0.21.0", Generation: 1, Settings: []*hubpb.FleetHostSetting{
		{Key: "disk.gocache_max_gib", Value: "20"},
	}}); err != nil {
		t.Fatalf("a repo-less disk.gocache_max_gib setting was refused: %v", err)
	}
	if err := srv.SetFleetTarget("", &hubpb.FleetTarget{Version: "0.21.0", Generation: 2, Settings: []*hubpb.FleetHostSetting{
		{Key: "disk.gocache_max_gib", Value: "20", Repo: "org/repo"},
	}}); err == nil {
		t.Fatal("a host-config key scoped to a repo was published, want refused")
	}
}
