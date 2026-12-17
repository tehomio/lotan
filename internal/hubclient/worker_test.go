package hubclient

import (
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubpb"
)

func hubDispatchResponse() *hubpb.RegisterResponse {
	return &hubpb.RegisterResponse{
		ClientId: "c1", SessionId: "s1", ServerVersion: "dev", HeartbeatInterval: "10s",
		DispatchMode: dispatchModeHub, LeaseTtl: "5m0s", LeaseRenewInterval: "30ms", HubRepoId: "org/app",
	}
}

// kinds is the body kinds of msgs, in order, e.g. "hello", "capacity".
func kinds(msgs []*hubpb.ConnectRequest) []string {
	var out []string
	for _, m := range msgs {
		switch m.GetBody().(type) {
		case *hubpb.ConnectRequest_Hello:
			out = append(out, "hello")
		case *hubpb.ConnectRequest_Capacity:
			out = append(out, "capacity")
		case *hubpb.ConnectRequest_LeaseRenew:
			out = append(out, "renew")
		case *hubpb.ConnectRequest_LeaseReport:
			out = append(out, "report")
		case *hubpb.ConnectRequest_LeaseAck:
			out = append(out, "ack")
		}
	}
	return out
}

func TestWorkerRegistersAdvertisesCapacityAndRelaysLeaseTraffic(t *testing.T) {
	hub := newFakeDispatchHub(hubDispatchResponse())
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.renew = []string{"lease-1"}
	stateDir := t.TempDir()
	runWorkerClient(t, addr, w, stateDir, &lines{})

	waitFor(t, "capacity after hello", func() bool {
		k := kinds(hub.messages())
		return len(k) >= 2 && k[0] == "hello" && k[1] == "capacity"
	})
	reg := hub.registrations()[0]
	if reg.GetMode() != ModeWorker || reg.GetCapabilities().GetOs() != "linux" || reg.GetTracker().GetDoltDatabase() != "app" {
		t.Errorf("register = %v, want worker mode with capabilities and tracker", reg)
	}
	if id, err := LoadHubRepoID(stateDir); err != nil || id != "org/app" {
		t.Errorf("recorded hub repo id = %q (%v), want org/app", id, err)
	}

	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DispatchLease{DispatchLease: &hubpb.DispatchLease{LeaseId: "lease-1", BeadId: "t-1"}}}
	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_AbortLease{AbortLease: &hubpb.AbortLease{LeaseId: "lease-0", Reason: "expired"}}}
	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_LeaseRenewed{LeaseRenewed: &hubpb.LeaseRenewed{LeaseId: "lease-9"}}}
	waitFor(t, "lease traffic handed to the worker", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.leases) == 1 && len(w.aborts) == 1 && len(w.renewed) == 1
	})

	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseAck{LeaseAck: &hubpb.LeaseAck{LeaseId: "lease-1", Accepted: true}}})
	waitFor(t, "the ack and a renewal of the held lease", func() bool {
		var renewed bool
		for _, m := range hub.messages() {
			if r := m.GetLeaseRenew(); r != nil && slices.Equal(r.GetLeaseIds(), []string{"lease-1"}) {
				renewed = true
			}
		}
		return renewed && slices.Contains(kinds(hub.messages()), "ack")
	})
}

func TestWorkerDeliversReportsQueuedWhileTheHubWasDown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	w := newFakeWorker()
	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: &hubpb.LeaseReport{
		LeaseId: "lease-1", FencingToken: 2, Outcome: "completed",
	}}})
	warns := &lines{}
	runWorkerClient(t, addr, w, t.TempDir(), warns)
	waitFor(t, "the unreachable warning", func() bool {
		return slices.ContainsFunc(warns.all(), func(s string) bool { return strings.Contains(s, "unreachable") })
	})

	hub := newFakeDispatchHub(hubDispatchResponse())
	serveFakeHub(t, hub, addr)

	waitFor(t, "the queued report after hello and capacity", func() bool {
		return slices.Equal(kinds(hub.messages()), []string{"hello", "capacity", "report"})
	})
}

func TestWorkerStaysIdleWhenTheHubDoesNotDispatch(t *testing.T) {
	resp := hubDispatchResponse()
	resp.DispatchMode, resp.HubRepoId = "", ""
	hub := newFakeDispatchHub(resp)
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.queue(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseReport{LeaseReport: &hubpb.LeaseReport{LeaseId: "lease-1"}}})
	warns := &lines{}
	runWorkerClient(t, addr, w, t.TempDir(), warns)

	waitFor(t, "the no-dispatch warning", func() bool {
		return slices.ContainsFunc(warns.all(), func(s string) bool { return strings.Contains(s, "does not dispatch") })
	})
	if k := kinds(hub.messages()); slices.Contains(k, "capacity") || slices.Contains(k, "report") {
		t.Errorf("sent %v to a hub that does not dispatch; want no capacity and no report", k)
	}
}
