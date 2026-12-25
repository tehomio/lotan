package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/worker"
)

func TestVaultSubcommandRefusesSeedAndRequiresHubLease(t *testing.T) {
	t.Run("refuses seed with exit 2", func(t *testing.T) {
		code, _, errOut := runCapture(t, "vault", "seed")
		if code != 2 {
			t.Fatalf("exit %d, want 2 (stderr=%q)", code, errOut)
		}
		if !strings.Contains(errOut, "supervisor/server-only") {
			t.Fatalf("stderr %q, want supervisor/server-only", errOut)
		}
	})

	t.Run("requires LOTAN_HUB_LEASE", func(t *testing.T) {
		t.Setenv("LOTAN_HUB_LEASE", "")
		t.Setenv("LOTAN_JOURNAL", filepath.Join(t.TempDir(), "journal.jsonl"))
		code, _, errOut := runCapture(t, "vault", "probe", "--secret-id", "app-ssh")
		if code != 1 {
			t.Fatalf("exit %d, want 1 (stderr=%q)", code, errOut)
		}
		if !strings.Contains(errOut, "LOTAN_HUB_LEASE") {
			t.Fatalf("stderr %q, want LOTAN_HUB_LEASE", errOut)
		}
	})
}

func TestVaultProbeIPC(t *testing.T) {
	startHostResponder := func(t *testing.T, runDir string, reply worker.VaultProbeIPCResponse) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			<-done
		})
		go func() {
			defer close(done)
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				claimed, _ := worker.ClaimVaultProbeRequests(runDir)
				for _, c := range claimed {
					resp := reply
					resp.Schema = worker.VaultProbeRespSchema
					resp.RequestID = c.RequestID
					_ = worker.WriteVaultProbeResponse(runDir, c.RequestID, resp)
					c.Remove()
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}

	t.Run("present json", func(t *testing.T) {
		runDir := t.TempDir()
		t.Setenv("LOTAN_HUB_LEASE", "lease-1")
		t.Setenv("LOTAN_JOURNAL", filepath.Join(runDir, "journal.jsonl"))
		startHostResponder(t, runDir, worker.VaultProbeIPCResponse{
			Result: worker.VaultProbeIPCResult{
				Verdict:        "present",
				Mount:          "kv",
				Path:           "app/ssh",
				SecretExists:   true,
				CurrentVersion: 2,
			},
		})
		code, out, errOut := runCapture(t, "vault", "probe", "--secret-id", "app-ssh", "--require-present", "--json")
		if code != 0 {
			t.Fatalf("exit %d, stderr=%q", code, errOut)
		}
		var got worker.VaultProbeIPCResponse
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", out, err)
		}
		if got.Result.Verdict != "present" || got.Result.CurrentVersion != 2 {
			t.Fatalf("unexpected result: %+v", got.Result)
		}
		if strings.Contains(out, `"reason"`) {
			t.Fatalf("present JSON must omit reason: %s", out)
		}
	})

	t.Run("require-present fails on missing", func(t *testing.T) {
		runDir := t.TempDir()
		t.Setenv("LOTAN_HUB_LEASE", "lease-1")
		t.Setenv("LOTAN_JOURNAL", filepath.Join(runDir, "journal.jsonl"))
		startHostResponder(t, runDir, worker.VaultProbeIPCResponse{
			Result: worker.VaultProbeIPCResult{
				Verdict: "missing",
				Mount:   "kv",
				Path:    "app/ssh",
			},
		})
		code, _, _ := runCapture(t, "vault", "probe", "--secret-id", "app-ssh", "--require-present")
		if code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
	})

	t.Run("hub refusal exits 1", func(t *testing.T) {
		runDir := t.TempDir()
		t.Setenv("LOTAN_HUB_LEASE", "lease-1")
		t.Setenv("LOTAN_JOURNAL", filepath.Join(runDir, "journal.jsonl"))
		startHostResponder(t, runDir, worker.VaultProbeIPCResponse{
			ErrorCode:    "refused",
			ErrorMessage: "stale fencing token",
		})
		code, _, errOut := runCapture(t, "vault", "probe", "--secret-id", "app-ssh")
		if code != 1 {
			t.Fatalf("exit %d, want 1", code)
		}
		if !strings.Contains(errOut, "refused") {
			t.Fatalf("stderr %q, want refused", errOut)
		}
	})

	t.Run("json refusal reasons", func(t *testing.T) {
		cases := []struct {
			name       string
			reply      worker.VaultProbeIPCResponse
			wantReason string
		}{
			{
				name: "not-configured",
				reply: worker.VaultProbeIPCResponse{
					ErrorCode:    "unavailable",
					ErrorMessage: "vault is not configured on this hub",
				},
				wantReason: worker.VaultProbeReasonNotConfigured,
			},
			{
				name: "path-not-allowed",
				reply: worker.VaultProbeIPCResponse{
					ErrorCode:    "refused",
					ErrorMessage: "hubvault: vault path is not allowed for repository",
				},
				wantReason: worker.VaultProbeReasonPathNotAllowed,
			},
			{
				name: "hub-timeout",
				reply: worker.VaultProbeIPCResponse{
					ErrorCode:    "unavailable",
					ErrorMessage: "vault probe timed out waiting for hub",
				},
				wantReason: worker.VaultProbeReasonUnavailable,
			},
			{
				name: "stale-fencing",
				reply: worker.VaultProbeIPCResponse{
					ErrorCode:    "refused",
					ErrorMessage: "stale fencing token",
				},
				wantReason: worker.VaultProbeReasonRefused,
			},
			{
				name: "unsupported-kv1",
				reply: worker.VaultProbeIPCResponse{
					ErrorCode:    "unsupported",
					ErrorMessage: "hubvault: vault mount is not a KV v2 secrets engine",
				},
				wantReason: worker.VaultProbeReasonUnsupported,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				runDir := t.TempDir()
				t.Setenv("LOTAN_HUB_LEASE", "lease-1")
				t.Setenv("LOTAN_JOURNAL", filepath.Join(runDir, "journal.jsonl"))
				startHostResponder(t, runDir, tc.reply)
				code, out, errOut := runCapture(t, "vault", "probe", "--secret-id", "app-ssh", "--json")
				if code != 1 {
					t.Fatalf("exit %d, want 1 (stdout=%q stderr=%q)", code, out, errOut)
				}
				var got worker.VaultProbeIPCResponse
				if err := json.Unmarshal([]byte(out), &got); err != nil {
					t.Fatalf("unmarshal stdout %q: %v", out, err)
				}
				if got.Reason != tc.wantReason {
					t.Fatalf("Reason = %q, want %q (got=%+v)", got.Reason, tc.wantReason, got)
				}
				if !strings.Contains(errOut, "("+tc.wantReason+")") {
					t.Fatalf("stderr %q does not contain reason (%s)", errOut, tc.wantReason)
				}
			})
		}
	})

	t.Run("local timeout emits unavailable json", func(t *testing.T) {
		runDir := t.TempDir()
		t.Setenv("LOTAN_HUB_LEASE", "lease-1")
		t.Setenv("LOTAN_JOURNAL", filepath.Join(runDir, "journal.jsonl"))
		code, out, errOut := runCapture(t, "vault", "probe", "--secret-id", "app-ssh", "--timeout", "30ms", "--json")
		if code != 1 {
			t.Fatalf("exit %d, want 1 (stdout=%q stderr=%q)", code, out, errOut)
		}
		var got worker.VaultProbeIPCResponse
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", out, err)
		}
		if got.ErrorCode != "unavailable" || got.Reason != worker.VaultProbeReasonUnavailable {
			t.Fatalf("got = %+v, want error_code=unavailable reason=unavailable", got)
		}
	})
}
