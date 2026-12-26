package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	vaultSubcommand       = "vault"
	defaultVaultProbeTime = 20 * time.Second
)

func vaultUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s vault probe (--secret-id ID | [--mount M] --path P) [--check-keys] [--require-key K]... [--reader-policy P] [--reader-auth-role R] [--reader-auth-mount M] [--timeout 20s] [--require-present] [--run DIR] [--json]\n", config.Program)
}

func runVaultSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		return refuseUsage(stderr, "vault needs a subcommand (probe)", vaultUsage)
	}
	if argv[0] == "-h" || argv[0] == "--help" {
		vaultUsage(stdout)
		return 0
	}
	if argv[0] != "probe" {
		_, _ = fmt.Fprintf(stderr, "vault %s is not available in worker panes; seeding is supervisor/server-only\n", argv[0])
		return 2
	}

	fs := pflag.NewFlagSet("vault probe", pflag.ContinueOnError)
	secretID := fs.String("secret-id", "", "registered vault secret id")
	mount := fs.String("mount", "", "KV-v2 mount (defaults to server default)")
	path := fs.String("path", "", "KV-v2 secret path")
	checkKeys := fs.Bool("check-keys", false, "list secret key names (values never returned)")
	requireKey := fs.StringArray("require-key", nil, "required key name (repeatable)")
	readerPolicy := fs.String("reader-policy", "", "Vault ACL policy name to check read capability")
	readerAuthRole := fs.String("reader-auth-role", "", "Vault auth role name to resolve reader policies")
	readerAuthMount := fs.String("reader-auth-mount", "", "Vault auth mount for --reader-auth-role")
	timeout := fs.Duration("timeout", defaultVaultProbeTime, "probe IPC timeout")
	requirePresent := fs.Bool("require-present", false, "exit 1 unless verdict is present")
	runDirFlag := fs.String("run", "", "worker run directory (defaults to dirname($LOTAN_JOURNAL))")
	jsonFlag := fs.Bool("json", false, "emit JSON response")

	if code, ok := parseSubcommand(fs, argv[1:], vaultUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return refuseUsage(stderr, "vault probe takes no positional arguments", vaultUsage)
	}
	if err := validateVaultTargetFlags(*secretID, *mount, *path); err != nil {
		return refuseUsage(stderr, err.Error(), vaultUsage)
	}

	leaseID := os.Getenv("LOTAN_HUB_LEASE")
	if leaseID == "" {
		_, _ = fmt.Fprintln(stderr, "vault probe requires $LOTAN_HUB_LEASE (must run inside a hub-leased worker pane)")
		return 1
	}
	runDir := resolveVaultRunDir(*runDirFlag)
	if runDir == "" {
		_, _ = fmt.Fprintln(stderr, "vault probe requires a run directory ($LOTAN_JOURNAL or --run)")
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	req := worker.VaultProbeIPCRequest{
		LeaseID:         leaseID,
		SecretID:        *secretID,
		Mount:           *mount,
		Path:            *path,
		CheckKeys:       *checkKeys,
		RequiredKeys:    *requireKey,
		ReaderPolicy:    *readerPolicy,
		ReaderAuthRole:  *readerAuthRole,
		ReaderAuthMount: *readerAuthMount,
	}
	wantJSON := opts.json || *jsonFlag
	resp, err := worker.RequestVaultProbe(ctx, runDir, req, 0)
	if err != nil {
		if wantJSON && errors.Is(err, context.DeadlineExceeded) {
			timeoutResp := worker.VaultProbeIPCResponse{
				Schema:       worker.VaultProbeRespSchema,
				ErrorCode:    "unavailable",
				Reason:       worker.VaultProbeReasonUnavailable,
				ErrorMessage: "vault probe timed out waiting for host",
			}
			enc := json.NewEncoder(stdout)
			enc.SetEscapeHTML(false)
			if encErr := enc.Encode(timeoutResp); encErr != nil {
				_, _ = fmt.Fprintf(stderr, "vault probe: encode json: %v\n", encErr)
			}
		}
		_, _ = fmt.Fprintf(stderr, "vault probe: %v\n", err)
		return 1
	}

	if resp.ErrorCode != "" && resp.Reason == "" {
		resp.Reason = worker.VaultProbeErrorReason(resp.ErrorCode, resp.ErrorMessage)
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			_, _ = fmt.Fprintf(stderr, "vault probe: encode json: %v\n", err)
			return 1
		}
	} else if resp.ErrorCode == "" {
		_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(fmt.Sprintf("vault probe %s/%s: verdict=%s secret_exists=%t version=%d",
			resp.Result.Mount, resp.Result.Path, resp.Result.Verdict, resp.Result.SecretExists, resp.Result.CurrentVersion)))
	}

	if resp.ErrorCode != "" {
		reason := resp.Reason
		if reason == "" {
			reason = resp.ErrorCode
		}
		_, _ = fmt.Fprintln(stderr, term.ScrubTerminalText(fmt.Sprintf("vault probe refused (%s): %s", reason, resp.ErrorMessage)))
		return 1
	}
	if *requirePresent && resp.Result.Verdict != "present" {
		_, _ = fmt.Fprintln(stderr, term.ScrubTerminalText(fmt.Sprintf("vault probe: verdict=%s (require-present)", resp.Result.Verdict)))
		return 1
	}
	return 0
}

func resolveVaultRunDir(flagVal string) string {
	if flagVal != "" {
		return flagVal
	}
	if j := os.Getenv("LOTAN_JOURNAL"); j != "" {
		return filepath.Dir(j)
	}
	return ""
}
