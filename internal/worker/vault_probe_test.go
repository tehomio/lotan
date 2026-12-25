package worker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/worker"
)

// serveVaultProbes plays the host loop: it claims requests and answers each
// with a verdict naming the request's own secret, until ctx is done or the
// returned stop func runs. stop cancels the loop and waits for it to exit, so
// no claim or response is in flight once it returns; it is also registered
// with t.Cleanup and is safe to call more than once.
func serveVaultProbes(ctx context.Context, t *testing.T, runDir string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			claims, err := worker.ClaimVaultProbeRequests(runDir)
			if err != nil {
				return
			}
			for _, c := range claims {
				resp := worker.VaultProbeIPCResponse{}
				if c.Err != nil {
					resp.ErrorCode, resp.ErrorMessage = "invalid", c.Err.Error()
				} else {
					resp.Result = worker.VaultProbeIPCResult{Verdict: "present", Path: c.Request.Path, SecretExists: true}
				}
				c.Remove()
				if err := worker.WriteVaultProbeResponse(runDir, c.RequestID, resp); err != nil {
					t.Errorf("WriteVaultProbeResponse: %v", err)
				}
			}
		}
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
	t.Cleanup(stop)
	return stop
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestRequestVaultProbeRoundTripLeavesNoFiles(t *testing.T) {
	runDir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stop := serveVaultProbes(ctx, t, runDir)

	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{LeaseID: "lease-1", Path: "jellyfin/api"}, time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.Result.Verdict != "present" || resp.Result.Path != "jellyfin/api" || resp.Schema != worker.VaultProbeRespSchema {
		t.Fatalf("response = %+v", resp)
	}
	stop()
	if left := dirNames(t, runDir); len(left) != 0 {
		t.Fatalf("files left after round trip: %v", left)
	}
}

func TestRequestVaultProbeConcurrentRequestsGetTheirOwnAnswers(t *testing.T) {
	runDir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	serveVaultProbes(ctx, t, runDir)

	paths := []string{"a", "b", "c", "d", "e", "f"}
	var wg sync.WaitGroup
	for _, p := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{LeaseID: "lease-1", Path: p}, time.Millisecond)
			if err != nil {
				t.Errorf("RequestVaultProbe(%s): %v", p, err)
				return
			}
			if resp.Result.Path != p {
				t.Errorf("request for %q answered with %q", p, resp.Result.Path)
			}
		}()
	}
	wg.Wait()
}

func TestClaimVaultProbeRequestsRejectsOversizedRequest(t *testing.T) {
	runDir := t.TempDir()
	const id = "0123456789abcdef"
	big := `{"schema":"` + worker.VaultProbeReqSchema + `","request_id":"` + id + `","path":"` + strings.Repeat("x", worker.VaultProbeMaxBytes) + `"}`
	if err := os.WriteFile(filepath.Join(runDir, worker.VaultProbeReqPrefix+id+".json"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}

	claims, err := worker.ClaimVaultProbeRequests(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 || claims[0].RequestID != id || !errors.Is(claims[0].Err, worker.ErrVaultProbeTooLarge) {
		t.Fatalf("claims = %+v, want one request %s rejected as too large", claims, id)
	}
	again, _ := worker.ClaimVaultProbeRequests(runDir)
	if len(again) != 0 {
		t.Fatalf("a claimed request was claimed again: %+v", again)
	}
}

func TestClaimVaultProbeRequestsRefusesSymlinkedRequest(t *testing.T) {
	runDir := t.TempDir()
	const id = "fedcba9876543210"
	// The target is an otherwise valid request, so only the regular-file
	// guard stands between the symlink and a successfully parsed claim.
	secret := filepath.Join(t.TempDir(), "host-secret")
	valid := `{"schema":"` + worker.VaultProbeReqSchema + `","request_id":"` + id + `","lease_id":"lease-1","path":"host/secret"}`
	if err := os.WriteFile(secret, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(runDir, worker.VaultProbeReqPrefix+id+".json")); err != nil {
		t.Fatal(err)
	}
	claims, err := worker.ClaimVaultProbeRequests(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 || claims[0].RequestID != id {
		t.Fatalf("claims = %+v, want exactly the symlinked request %s", claims, id)
	}
	if claims[0].Err == nil || claims[0].Request.Path != "" {
		t.Fatalf("symlinked request was parsed: err=%v request=%+v", claims[0].Err, claims[0].Request)
	}
}

func TestClaimVaultProbeRequestsRefusesFIFOWithoutBlocking(t *testing.T) {
	runDir := t.TempDir()
	const id = "1122334455667788"
	fifoPath := filepath.Join(runDir, worker.VaultProbeReqPrefix+id+".json")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan []worker.ClaimedVaultProbe, 1)
	go func() {
		claims, err := worker.ClaimVaultProbeRequests(runDir)
		if err != nil {
			t.Errorf("ClaimVaultProbeRequests: %v", err)
			return
		}
		done <- claims
	}()
	select {
	case claims := <-done:
		if len(claims) != 1 || claims[0].RequestID != id || claims[0].Err == nil {
			t.Fatalf("claims = %+v, want one FIFO request rejected with error", claims)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ClaimVaultProbeRequests blocked on a FIFO request file")
	}
}

func TestClaimVaultProbeRequestsNBoundsClaimsPerScan(t *testing.T) {
	runDir := t.TempDir()
	for i := range 5 {
		id := fmt.Sprintf("%016x", i+1)
		body := `{"schema":"` + worker.VaultProbeReqSchema + `","request_id":"` + id + `","lease_id":"lease-1","path":"p"}`
		if err := os.WriteFile(filepath.Join(runDir, worker.VaultProbeReqPrefix+id+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first, err := worker.ClaimVaultProbeRequestsN(runDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 {
		t.Fatalf("first scan claimed %d, want 2", len(first))
	}
	rest, err := worker.ClaimVaultProbeRequestsN(runDir, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest) != 3 {
		t.Fatalf("second scan claimed %d, want 3", len(rest))
	}
}

func TestRequestVaultProbeTimeoutRemovesItsFiles(t *testing.T) {
	runDir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{LeaseID: "lease-1"}, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline exceeded", err)
	}
	if left := dirNames(t, runDir); len(left) != 0 {
		t.Fatalf("files left after timeout: %v", left)
	}
}

func TestWriteVaultProbeResponseIsPrivateAndRefusesBadID(t *testing.T) {
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	// "a/../../escape" resolves out of runDir once the "a" directories below
	// exist, so without the id check the response lands at base/escape.json.
	for _, d := range []string{".vault-probe-resp-a", "vault-probe-resp-a"} {
		if err := os.MkdirAll(filepath.Join(runDir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"a/../../escape", "not-hex", "0011223344556677/", "0011223344556G77"} {
		err := worker.WriteVaultProbeResponse(runDir, bad, worker.VaultProbeIPCResponse{})
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("id %q: err = %v, want a refusal of the id itself", bad, err)
		}
	}
	if got := dirNames(t, base); len(got) != 1 || got[0] != "run" {
		t.Fatalf("a refused id wrote outside runDir: %v", got)
	}
	for _, n := range dirNames(t, runDir) {
		if n != ".vault-probe-resp-a" && n != "vault-probe-resp-a" {
			t.Fatalf("a refused id left %s in runDir", n)
		}
	}
	const id = "0011223344556677"
	if err := worker.WriteVaultProbeResponse(runDir, id, worker.VaultProbeIPCResponse{}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(runDir, worker.VaultProbeRespPrefix+id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("response mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestRemoveVaultProbeFilesKeepsEverythingElse(t *testing.T) {
	runDir := t.TempDir()
	for _, n := range []string{
		"vault-probe-req-0123456789abcdef.json", "vault-probe-req-0123456789abcdef.json.inflight",
		"vault-probe-resp-0123456789abcdef.json", ".vault-probe-req-0123456789abcdef.tmp",
		".vault-probe-resp-0123456789abcdef.tmp", "journal.jsonl",
	} {
		if err := os.WriteFile(filepath.Join(runDir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	worker.RemoveVaultProbeFiles(runDir)
	if left := dirNames(t, runDir); len(left) != 1 || left[0] != "journal.jsonl" {
		t.Fatalf("left = %v, want only journal.jsonl", left)
	}
}

func TestVaultProbeErrorReasonMappingAndJSON(t *testing.T) {
	cases := []struct {
		name string
		code string
		msg  string
		want string
	}{
		{"empty", "", "", ""},
		{"not-configured", "unavailable", "vault is not configured on this hub", worker.VaultProbeReasonNotConfigured},
		{"store-not-configured", "unavailable", "hub store is not configured", worker.VaultProbeReasonUnavailable},
		{"hub-timeout", "unavailable", "vault probe timed out waiting for hub", worker.VaultProbeReasonUnavailable},
		{"vault-error", "unavailable", "hubvault: vault kv metadata: invalid deletion_time", worker.VaultProbeReasonUnavailable},
		{"path-not-allowed", "refused", "hubvault: vault path is not allowed for repository", worker.VaultProbeReasonPathNotAllowed},
		{"stale-fencing", "refused", "stale fencing token", worker.VaultProbeReasonRefused},
		{"lease-mismatch", "refused", "lease_id does not match held lease", worker.VaultProbeReasonRefused},
		{"invalid", "invalid", "secretId or path is required", worker.VaultProbeReasonInvalid},
		{"unsupported", "unsupported", "hubvault: vault mount is not a KV v2 secrets engine", worker.VaultProbeReasonUnsupported},
		{"unknown-code-falls-back", "internal", "boom", worker.VaultProbeReasonUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := worker.VaultProbeErrorReason(tc.code, tc.msg); got != tc.want {
				t.Fatalf("VaultProbeErrorReason(%q, %q) = %q, want %q", tc.code, tc.msg, got, tc.want)
			}
		})
	}

	okJSON, err := json.Marshal(worker.VaultProbeIPCResponse{
		Schema:    worker.VaultProbeRespSchema,
		RequestID: "0123456789abcdef",
		Result:    worker.VaultProbeIPCResult{Verdict: "present"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(okJSON), `"reason"`) {
		t.Fatalf("success JSON must omit reason: %s", okJSON)
	}
	errJSON, err := json.Marshal(worker.VaultProbeIPCResponse{
		Schema:       worker.VaultProbeRespSchema,
		RequestID:    "0123456789abcdef",
		ErrorCode:    "unavailable",
		Reason:       worker.VaultProbeReasonNotConfigured,
		ErrorMessage: "vault is not configured on this hub",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(errJSON), `"reason":"not-configured"`) {
		t.Fatalf("error JSON missing reason: %s", errJSON)
	}
}
