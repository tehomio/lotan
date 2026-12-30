package hubclient

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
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

// Vault probe IPC relay defaults and bounds.
const (
	defaultVaultProbeScanInterval = 100 * time.Millisecond
	defaultVaultProbeTimeout      = 15 * time.Second
	vaultProbeMaxConcurrent       = 16
	vaultProbeMaxPerLease         = 4
	vaultProbeMaxClaimsPerScan    = 16
	vaultProbeMaxErrorBytes       = 256
)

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
	// VaultTokenExpiries is the RFC 3339 UTC expiry of the Vault token
	// currently staged on disk per held lease id, or nil/empty when none.
	VaultTokenExpiries() map[string]string
	// HeldLeaseDirs is the run directory and authoritative fencing token of
	// each currently held lease, used to bridge worker Vault probe IPC.
	HeldLeaseDirs() []worker.HeldLeaseDir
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
	go s.vaultProbeLoop(ctx)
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
			req := &hubpb.LeaseRenew{LeaseIds: ids}
			if expiries := w.VaultTokenExpiries(); len(expiries) > 0 {
				req.VaultTokenExpiresAt = expiries
			}
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_LeaseRenew{LeaseRenew: req}}) != nil {
				return
			}
		}
	}
}

// vaultProbeLoop scans every held lease's run directory on a ticker for worker
// Vault probe IPC requests and dispatches each onto a semaphore-bounded
// goroutine so a slow probe never stalls concurrent panes or the Connect loop.
func (s *session) vaultProbeLoop(ctx context.Context) {
	w := s.c.o.Worker
	scanInterval := s.c.o.vaultProbeScanInterval
	if scanInterval <= 0 {
		scanInterval = defaultVaultProbeScanInterval
	}
	probeTimeout := s.c.o.vaultProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultVaultProbeTimeout
	}

	sem := make(chan struct{}, vaultProbeMaxConcurrent)
	var mu sync.Mutex
	inFlight := map[string]int{}

	ticker := time.NewTicker(scanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for _, lease := range w.HeldLeaseDirs() {
			if lease.LeaseID == "" || lease.RunDir == "" {
				continue
			}
			mu.Lock()
			active := inFlight[lease.LeaseID]
			mu.Unlock()
			perLeaseAvail := vaultProbeMaxPerLease - active
			if perLeaseAvail <= 0 {
				continue
			}
			globalAvail := cap(sem) - len(sem)
			if globalAvail <= 0 {
				break
			}
			limit := min(vaultProbeMaxClaimsPerScan, perLeaseAvail, globalAvail)
			claims, err := worker.ClaimVaultProbeRequestsN(lease.RunDir, limit)
			if err != nil {
				continue
			}
			for _, claim := range claims {
				if claim.Err != nil {
					msg := "invalid vault probe request"
					if errors.Is(claim.Err, worker.ErrVaultProbeTooLarge) {
						msg = "vault probe request exceeds size cap"
					}
					_ = worker.WriteVaultProbeResponse(lease.RunDir, claim.RequestID, vaultProbeErrorResponse(hubpb.ErrorCode_ERROR_CODE_INVALID, msg))
					claim.Remove()
					continue
				}
				if claim.Request.LeaseID != lease.LeaseID {
					_ = worker.WriteVaultProbeResponse(lease.RunDir, claim.RequestID, vaultProbeErrorResponse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "lease_id does not match held lease"))
					claim.Remove()
					continue
				}
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					_ = worker.WriteVaultProbeResponse(lease.RunDir, claim.RequestID, vaultProbeErrorResponse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hub session ended before vault probe started"))
					claim.Remove()
					return
				}
				mu.Lock()
				inFlight[lease.LeaseID]++
				mu.Unlock()
				go func(lease worker.HeldLeaseDir, claim worker.ClaimedVaultProbe) {
					defer func() {
						mu.Lock()
						inFlight[lease.LeaseID]--
						if inFlight[lease.LeaseID] <= 0 {
							delete(inFlight, lease.LeaseID)
						}
						mu.Unlock()
						<-sem
					}()
					s.relayVaultProbe(ctx, lease, claim, probeTimeout)
				}(lease, claim)
			}
		}
	}
}

// relayVaultProbe forwards one verified worker Vault probe request over the
// Connect stream, stamping the host's authoritative LeaseID and FencingToken,
// and writes the hub's response (or a disconnect/timeout error) back to the
// run directory.
func (s *session) relayVaultProbe(ctx context.Context, lease worker.HeldLeaseDir, claim worker.ClaimedVaultProbe, timeout time.Duration) {
	defer claim.Remove()
	writeErr := func(code hubpb.ErrorCode, msg string) {
		_ = worker.WriteVaultProbeResponse(lease.RunDir, claim.RequestID, vaultProbeErrorResponse(code, msg))
	}

	ch, ok := s.registerVaultProbe(claim.RequestID)
	if !ok {
		writeErr(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hub session unavailable for vault probe")
		return
	}
	defer s.unregisterVaultProbe(claim.RequestID)

	req := &hubpb.VaultProbeRequest{
		RequestId:       claim.RequestID,
		LeaseId:         lease.LeaseID,
		FencingToken:    lease.FencingToken,
		SecretId:        claim.Request.SecretID,
		Mount:           claim.Request.Mount,
		Path:            claim.Request.Path,
		CheckKeys:       claim.Request.CheckKeys,
		RequiredKeys:    slices.Clone(claim.Request.RequiredKeys),
		ReaderPolicy:    claim.Request.ReaderPolicy,
		ReaderAuthRole:  claim.Request.ReaderAuthRole,
		ReaderAuthMount: claim.Request.ReaderAuthMount,
	}
	if err := s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_VaultProbe{VaultProbe: req}}); err != nil {
		writeErr(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hub connection failed while sending vault probe")
		return
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok || resp == nil {
			writeErr(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hub connection closed before vault probe completed")
			return
		}
		_ = worker.WriteVaultProbeResponse(lease.RunDir, claim.RequestID, vaultProbeIPCResponseFromProto(resp))
	case <-timer.C:
		writeErr(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "vault probe timed out waiting for hub")
	case <-ctx.Done():
		writeErr(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hub session ended before vault probe completed")
	}
}

func vaultProbeErrorResponse(code hubpb.ErrorCode, msg string) worker.VaultProbeIPCResponse {
	errCode := vaultProbeErrorCode(code)
	return worker.VaultProbeIPCResponse{
		ErrorCode:    errCode,
		Reason:       worker.VaultProbeErrorReason(errCode, msg),
		ErrorMessage: msg,
	}
}

func vaultProbeIPCResponseFromProto(resp *hubpb.VaultProbeResponse) worker.VaultProbeIPCResponse {
	if resp.GetErrorCode() != hubpb.ErrorCode_ERROR_CODE_UNSPECIFIED {
		return vaultProbeErrorResponse(resp.GetErrorCode(), sanitizeVaultProbeError(resp.GetErrorMessage()))
	}
	return worker.VaultProbeIPCResponse{
		Result: worker.VaultProbeIPCResult{
			Verdict:           resp.GetVerdict(),
			Mount:             resp.GetMount(),
			Path:              resp.GetPath(),
			SecretExists:      resp.GetSecretExists(),
			CurrentVersion:    resp.GetCurrentVersion(),
			KeysChecked:       resp.GetKeysChecked(),
			Keys:              slices.Clone(resp.GetKeys()),
			MissingKeys:       slices.Clone(resp.GetMissingKeys()),
			ReaderChecked:     resp.GetReaderChecked(),
			ReaderExists:      resp.GetReaderExists(),
			ReaderAllowed:     resp.GetReaderAllowed(),
			EvaluatedPolicies: slices.Clone(resp.GetEvaluatedPolicies()),
			MissingPolicies:   slices.Clone(resp.GetMissingPolicies()),
			EvalError:         sanitizeVaultProbeError(resp.GetEvalError()),
			Detail:            sanitizeVaultProbeError(resp.GetDetail()),
			Source:            resp.GetSource(),
		},
	}
}

func vaultProbeErrorCode(code hubpb.ErrorCode) string {
	switch code {
	case hubpb.ErrorCode_ERROR_CODE_UNSPECIFIED:
		return ""
	case hubpb.ErrorCode_ERROR_CODE_REFUSED:
		return "refused"
	case hubpb.ErrorCode_ERROR_CODE_NOT_FOUND:
		return "not_found"
	case hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE:
		return "unavailable"
	case hubpb.ErrorCode_ERROR_CODE_INVALID:
		return "invalid"
	case hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED:
		return "unsupported"
	case hubpb.ErrorCode_ERROR_CODE_INTERNAL:
		return "internal"
	default:
		return strings.ToLower(strings.TrimPrefix(code.String(), "ERROR_CODE_"))
	}
}

// sanitizeVaultProbeError strips control characters and bounds length so
// error/detail strings relayed to a pane stay single-line and bounded.
func sanitizeVaultProbeError(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if len(s) > vaultProbeMaxErrorBytes {
		return s[:vaultProbeMaxErrorBytes]
	}
	return s
}
