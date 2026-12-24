package hubclient

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
)

// ModeWorker is RegisterRequest.mode of a hub-worker loop ([server] mode =
// "worker"): it runs only the leases the hub dispatches.
const ModeWorker = "worker"

// dispatchModeHub is RegisterResponse.dispatch_mode when the hub dispatches
// leases to this worker.
const dispatchModeHub = "hub"

// defaultLeaseRenew is the renewal period when neither the operator nor the
// hub names one.
const defaultLeaseRenew = time.Minute

// hubRepoIDFile is the file, under the loop's state directory, holding the
// canonical hub_repo_id the hub last resolved for this repository.
const hubRepoIDFile = "hub-repo-id"

// Worker is the lease seam a worker-mode client drives
// (scheduler.HubWorker): it is handed every lease message the hub sends and
// supplies the capacity to advertise, the leases to renew and the LeaseAck
// and LeaseReport messages to send.
type Worker interface {
	// Lease queues a DispatchLease for the scheduler.
	Lease(*hubpb.DispatchLease)
	// Renewed applies a LeaseRenewed (an invalid one aborts the lease).
	Renewed(*hubpb.LeaseRenewed)
	// Abort orders the lease's run ended without touching the tracker.
	Abort(*hubpb.AbortLease)
	// Capacity is the WorkerCapacity to advertise now.
	Capacity() *hubpb.WorkerCapacity
	// RenewIDs is the lease ids to renew now.
	RenewIDs() []string
	// TakeOutbox removes and returns the messages to send, oldest first.
	TakeOutbox() []*hubpb.ConnectRequest
	// Requeue puts back, at the head, messages a send failed on.
	Requeue([]*hubpb.ConnectRequest)
	// Sent records that one outbox message was sent, so a worker that
	// buffers it durably stops re-sending it after a restart.
	Sent(*hubpb.ConnectRequest)
	// Changed fires when the capacity or the outbox changed.
	Changed() <-chan struct{}
}

// SaveHubRepoID records the hub_repo_id the hub resolved under stateDir.
func SaveHubRepoID(stateDir, id string) error {
	if stateDir == "" || id == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(stateDir, hubRepoIDFile)
	if cur, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(cur)) == id { //nolint:gosec // state-dir file
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadHubRepoID is the hub_repo_id SaveHubRepoID recorded under stateDir, or
// "" when none was.
func LoadHubRepoID(stateDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, hubRepoIDFile)) //nolint:gosec // state-dir file
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// startWorker begins the worker protocol on a session the hub accepted:
// with dispatch mode "hub" it records the hub_repo_id, advertises the
// worker's capacity, flushes the queued acks and reports, and renews the
// held leases; otherwise it warns once and the worker stays idle (it never
// falls back to selecting locally).
func (s *session) startWorker(ctx context.Context, reg *hubpb.RegisterResponse) {
	c := s.c
	if reg.GetDispatchMode() != dispatchModeHub {
		mode := reg.GetDispatchMode()
		if mode == "" {
			mode = "none"
		}
		c.warnOnce(fmt.Sprintf("hub at %s does not dispatch to this worker (dispatch mode %s); "+
			"the worker waits and takes no work of its own", c.o.Address, mode))
		return
	}
	if err := SaveHubRepoID(c.o.Identity.GetStateDir(), reg.GetHubRepoId()); err != nil {
		c.warnOnce(fmt.Sprintf("could not record the hub repository id: %v", err))
	}
	go s.workerLoop(ctx, c.renewInterval(reg))
}

// renewInterval is the operator's override, else the hub's announced
// period, else defaultLeaseRenew.
func (c *client) renewInterval(reg *hubpb.RegisterResponse) time.Duration {
	if c.o.LeaseRenewInterval > 0 {
		return c.o.LeaseRenewInterval
	}
	if d, err := time.ParseDuration(reg.GetLeaseRenewInterval()); err == nil && d > 0 {
		return d
	}
	return defaultLeaseRenew
}

// workerLoop advertises capacity and flushes the outbox now and whenever the
// worker changes, and renews the held leases every interval, until the
// session ends.
func (s *session) workerLoop(ctx context.Context, interval time.Duration) {
	w := s.c.o.Worker
	var last *hubpb.WorkerCapacity
	publish := func() bool {
		capacity := s.c.o.Drain.capacity(w.Capacity())
		if last == nil || !proto.Equal(last, capacity) {
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Capacity{Capacity: capacity}}) != nil {
				return false
			}
			last = capacity
		}
		msgs := w.TakeOutbox()
		for i, m := range msgs {
			if s.send(m) != nil {
				w.Requeue(msgs[i:])
				return false
			}
			w.Sent(m)
		}
		return true
	}
	if !publish() {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.Changed():
			if !publish() {
				return
			}
		case <-s.c.o.Drain.changes():
			if !publish() {
				return
			}
		case <-t.C:
			ids := w.RenewIDs()
			if len(ids) == 0 {
				continue
			}
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseRenew{LeaseRenew: &hubpb.LeaseRenew{LeaseIds: ids}}}) != nil {
				return
			}
		}
	}
}
