package worker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/worker"
)

// serveVaultProbes plays the host loop: it claims requests and answers each
// with a verdict naming the request's own secret, until ctx is done.
func serveVaultProbes(ctx context.Context, t *testing.T, runDir string) {
	t.Helper()
	go func() {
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
				if err := worker.WriteVaultProbeResponse(runDir, c.RequestID, resp); err != nil {
					t.Errorf("WriteVaultProbeResponse: %v", err)
				}
				c.Remove()
			}
		}
	}()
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
	serveVaultProbes(ctx, t, runDir)

	resp, err := worker.RequestVaultProbe(ctx, runDir, worker.VaultProbeIPCRequest{LeaseID: "lease-1", Path: "jellyfin/api"}, time.Millisecond)
	if err != nil {
		t.Fatalf("RequestVaultProbe: %v", err)
	}
	if resp.Result.Verdict != "present" || resp.Result.Path != "jellyfin/api" || resp.Schema != worker.VaultProbeRespSchema {
		t.Fatalf("response = %+v", resp)
	}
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
	secret := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(secret, []byte(`{"schema":"`+worker.VaultProbeReqSchema+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const id = "fedcba9876543210"
	if err := os.Symlink(secret, filepath.Join(runDir, worker.VaultProbeReqPrefix+id+".json")); err != nil {
		t.Fatal(err)
	}
	claims, err := worker.ClaimVaultProbeRequests(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 || claims[0].Err == nil {
		t.Fatalf("claims = %+v, want the symlinked request rejected", claims)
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
	runDir := t.TempDir()
	if err := worker.WriteVaultProbeResponse(runDir, "../escape", worker.VaultProbeIPCResponse{}); err == nil {
		t.Fatal("a request id with path separators was accepted")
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
