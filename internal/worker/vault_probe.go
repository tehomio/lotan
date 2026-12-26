// The run-directory IPC a sandboxed worker pane uses to probe Vault: the pane
// has no route to lotan-server, so it drops a request file in its own run
// directory, the host loop claims it, relays it over the hub Connect stream
// and writes the answer back as a response file. Every file is 0600, written
// by a tmp file plus rename so a reader never sees a partial one, and carries
// key names and booleans only, never a secret value.

package worker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// VaultProbeReqSchema is the schema of a request file.
	VaultProbeReqSchema = "lotan.worker.vault-probe-req/v1"
	// VaultProbeRespSchema is the schema of a response file.
	VaultProbeRespSchema = "lotan.worker.vault-probe-resp/v1"
	// VaultProbeReqPrefix starts the name of every request file.
	VaultProbeReqPrefix = "vault-probe-req-"
	// VaultProbeRespPrefix starts the name of every response file.
	VaultProbeRespPrefix = "vault-probe-resp-"
	// VaultProbeMaxBytes is the largest request or response file accepted.
	VaultProbeMaxBytes = 16 << 10
	// VaultProbeMaxClaimsPerScan caps how many request files one scan claims,
	// bounding host I/O if a pane floods its run directory.
	VaultProbeMaxClaimsPerScan = 16

	// Stable machine-readable refusal/error reasons emitted in
	// VaultProbeIPCResponse.Reason and `lotan vault probe --json`.
	VaultProbeReasonNotConfigured  = "not-configured"
	VaultProbeReasonPathNotAllowed = "path-not-allowed"
	VaultProbeReasonUnavailable    = "unavailable"
	VaultProbeReasonRefused        = "refused"
	VaultProbeReasonInvalid        = "invalid"
	VaultProbeReasonUnsupported    = "unsupported"

	vaultProbeHiddenPrefix = "."
	vaultProbeFileSuffix   = ".json"
	vaultProbeTmpSuffix    = ".tmp"
	vaultProbeInflight     = ".inflight"
	vaultProbeAnyPrefix    = "vault-probe-"
	// vaultProbeDefaultPoll is RequestVaultProbe's poll interval when its
	// caller passes none.
	vaultProbeDefaultPoll = 50 * time.Millisecond
	vaultProbeIDLen       = 16
)

// ErrVaultProbeTooLarge marks a request or response file over
// VaultProbeMaxBytes.
var ErrVaultProbeTooLarge = errors.New("vault probe file exceeds the size cap")

// HeldLeaseDir is one hub lease a worker holds and the run directory its pane
// uses. Both internal/scheduler and internal/hubclient name it, so it lives
// here, where neither import the other.
type HeldLeaseDir struct {
	LeaseID      string
	FencingToken uint32
	RunID        string
	RunDir       string
}

// VaultProbeIPCRequest is the body of a request file. It has no fencing
// token: the host stamps its own record of the lease.
type VaultProbeIPCRequest struct {
	Schema          string   `json:"schema"`
	RequestID       string   `json:"request_id"`
	LeaseID         string   `json:"lease_id"`
	SecretID        string   `json:"secret_id,omitempty"`
	Mount           string   `json:"mount,omitempty"`
	Path            string   `json:"path,omitempty"`
	CheckKeys       bool     `json:"check_keys,omitempty"`
	RequiredKeys    []string `json:"required_keys,omitempty"`
	ReaderPolicy    string   `json:"reader_policy,omitempty"`
	ReaderAuthRole  string   `json:"reader_auth_role,omitempty"`
	ReaderAuthMount string   `json:"reader_auth_mount,omitempty"`
}

// VaultProbeIPCResult is the outcome of a completed probe: key names and
// booleans, never a secret value.
type VaultProbeIPCResult struct {
	Verdict           string   `json:"verdict"`
	Mount             string   `json:"mount,omitempty"`
	Path              string   `json:"path,omitempty"`
	SecretExists      bool     `json:"secret_exists"`
	CurrentVersion    int32    `json:"current_version"`
	KeysChecked       bool     `json:"keys_checked"`
	Keys              []string `json:"keys,omitempty"`
	MissingKeys       []string `json:"missing_keys,omitempty"`
	ReaderChecked     bool     `json:"reader_checked"`
	ReaderExists      bool     `json:"reader_exists"`
	ReaderAllowed     bool     `json:"reader_allowed"`
	EvaluatedPolicies []string `json:"evaluated_policies,omitempty"`
	MissingPolicies   []string `json:"missing_policies,omitempty"`
	EvalError         string   `json:"eval_error,omitempty"`
	Detail            string   `json:"detail,omitempty"`
	Source            string   `json:"source,omitempty"`
}

// VaultProbeIPCResponse is the body of a response file. A refused or failed
// probe sets ErrorCode (the lower-case hub error class, for example
// "refused"), Reason (the stable machine-readable refusal reason), and
// ErrorMessage and leaves Result empty.
type VaultProbeIPCResponse struct {
	Schema       string              `json:"schema"`
	RequestID    string              `json:"request_id"`
	ErrorCode    string              `json:"error_code,omitempty"`
	Reason       string              `json:"reason,omitempty"`
	ErrorMessage string              `json:"error_message,omitempty"`
	Result       VaultProbeIPCResult `json:"result"`
}

// VaultProbeErrorReason maps a hub or local IPC error code and message to a
// stable machine-readable reason for lotan vault probe --json. It returns ""
// when errorCode is empty.
func VaultProbeErrorReason(errorCode, errorMessage string) string {
	code := strings.ToLower(strings.TrimSpace(errorCode))
	if code == "" {
		return ""
	}
	msg := strings.ToLower(strings.TrimSpace(errorMessage))
	switch code {
	case "unavailable":
		if strings.Contains(msg, "vault is not configured") {
			return VaultProbeReasonNotConfigured
		}
		return VaultProbeReasonUnavailable
	case "refused":
		if strings.Contains(msg, "vault path is not allowed") {
			return VaultProbeReasonPathNotAllowed
		}
		return VaultProbeReasonRefused
	case "invalid":
		return VaultProbeReasonInvalid
	case "unsupported":
		return VaultProbeReasonUnsupported
	default:
		return VaultProbeReasonUnavailable
	}
}

// ClaimedVaultProbe is one request file the host took. Err is set when the
// file was unusable (over the size cap, not a regular file, malformed JSON);
// RequestID, taken from the file name, still lets the host answer it. The
// host removes the claim with Remove once it has answered.
type ClaimedVaultProbe struct {
	RequestID    string
	Request      VaultProbeIPCRequest
	InflightPath string
	Err          error
}

// Remove deletes the claimed request's .inflight file.
func (c ClaimedVaultProbe) Remove() {
	_ = os.Remove(c.InflightPath)
}

func vaultProbeReqPath(runDir, id string) string {
	return filepath.Join(runDir, VaultProbeReqPrefix+id+vaultProbeFileSuffix)
}

func vaultProbeRespPath(runDir, id string) string {
	return filepath.Join(runDir, VaultProbeRespPrefix+id+vaultProbeFileSuffix)
}

// validVaultProbeID reports whether id is a 16-char lower-hex request id, so
// one taken from a file name can never steer a path out of the run directory.
func validVaultProbeID(id string) bool {
	if len(id) != vaultProbeIDLen {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func newVaultProbeID() (string, error) {
	var b [vaultProbeIDLen / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// writeVaultProbeFile writes data to final through a 0600 tmp file in the
// same directory, fsynced, then renamed, so final appears whole or not at all.
func writeVaultProbeFile(tmp, final string, data []byte) error {
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // run-dir path built from a validated id
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// readVaultProbeFile reads a regular file of at most VaultProbeMaxBytes. It
// opens once with O_NOFOLLOW|O_NONBLOCK and requires the descriptor to be a
// regular file, so a symlink cannot redirect the read, a FIFO cannot hang the
// caller, and there is no Lstat/Open race.
func readVaultProbeFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // run-dir path built from a validated id
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("vault probe file %s is not a regular file", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, VaultProbeMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > VaultProbeMaxBytes {
		return nil, ErrVaultProbeTooLarge
	}
	return data, nil
}

// RequestVaultProbe is the pane's half: it files req in runDir under a fresh
// request id (setting req.Schema and req.RequestID), then polls every poll
// (50ms when poll <= 0) for the host's response until ctx is done. Its own
// request and response files are removed on every exit.
func RequestVaultProbe(ctx context.Context, runDir string, req VaultProbeIPCRequest, poll time.Duration) (VaultProbeIPCResponse, error) {
	id, err := newVaultProbeID()
	if err != nil {
		return VaultProbeIPCResponse{}, err
	}
	req.Schema = VaultProbeReqSchema
	req.RequestID = id
	data, err := json.Marshal(req)
	if err != nil {
		return VaultProbeIPCResponse{}, err
	}
	if len(data) > VaultProbeMaxBytes {
		return VaultProbeIPCResponse{}, ErrVaultProbeTooLarge
	}
	reqPath, respPath := vaultProbeReqPath(runDir, id), vaultProbeRespPath(runDir, id)
	tmp := filepath.Join(runDir, vaultProbeHiddenPrefix+VaultProbeReqPrefix+id+vaultProbeTmpSuffix)
	if err := writeVaultProbeFile(tmp, reqPath, data); err != nil {
		return VaultProbeIPCResponse{}, err
	}
	defer func() {
		_ = os.Remove(reqPath)
		_ = os.Remove(respPath)
	}()

	if poll <= 0 {
		poll = vaultProbeDefaultPoll
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return VaultProbeIPCResponse{}, ctx.Err()
		case <-ticker.C:
		}
		body, err := readVaultProbeFile(respPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return VaultProbeIPCResponse{}, err
		}
		var resp VaultProbeIPCResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return VaultProbeIPCResponse{}, fmt.Errorf("decode vault probe response: %w", err)
		}
		if resp.RequestID != id {
			return VaultProbeIPCResponse{}, fmt.Errorf("vault probe response is for request %q, not %q", resp.RequestID, id)
		}
		return resp, nil
	}
}

// ClaimVaultProbeRequests is the host's half: it takes up to
// VaultProbeMaxClaimsPerScan request files in runDir by renaming each to
// <name>.inflight, so a second scan never sees it, and parses each. A request
// that cannot be used comes back with Err set. The returned error is only for
// an unreadable runDir.
func ClaimVaultProbeRequests(runDir string) ([]ClaimedVaultProbe, error) {
	return ClaimVaultProbeRequestsN(runDir, VaultProbeMaxClaimsPerScan)
}

// ClaimVaultProbeRequestsN is ClaimVaultProbeRequests bounded to at most
// maxClaims files per call (VaultProbeMaxClaimsPerScan when maxClaims <= 0).
func ClaimVaultProbeRequestsN(runDir string, maxClaims int) ([]ClaimedVaultProbe, error) {
	if maxClaims <= 0 {
		maxClaims = VaultProbeMaxClaimsPerScan
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return nil, err
	}
	var claimed []ClaimedVaultProbe
	for _, e := range entries {
		if len(claimed) >= maxClaims {
			break
		}
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, VaultProbeReqPrefix) || !strings.HasSuffix(name, vaultProbeFileSuffix) {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, VaultProbeReqPrefix), vaultProbeFileSuffix)
		if !validVaultProbeID(id) {
			continue
		}
		inflight := filepath.Join(runDir, name+vaultProbeInflight)
		if err := os.Rename(filepath.Join(runDir, name), inflight); err != nil {
			continue // another scan claimed it, or the pane withdrew it
		}
		c := ClaimedVaultProbe{RequestID: id, InflightPath: inflight}
		data, err := readVaultProbeFile(inflight)
		if err == nil {
			if err = json.Unmarshal(data, &c.Request); err != nil {
				err = fmt.Errorf("decode vault probe request: %w", err)
			} else if c.Request.Schema != VaultProbeReqSchema {
				err = fmt.Errorf("vault probe request has schema %q, want %q", c.Request.Schema, VaultProbeReqSchema)
			} else if c.Request.RequestID != id {
				err = fmt.Errorf("vault probe request id %q does not match its file name", c.Request.RequestID)
			}
		}
		c.Err = err
		claimed = append(claimed, c)
	}
	return claimed, nil
}

// WriteVaultProbeResponse files resp as requestID's response in runDir,
// atomically and 0600, setting resp.Schema and resp.RequestID.
func WriteVaultProbeResponse(runDir, requestID string, resp VaultProbeIPCResponse) error {
	if !validVaultProbeID(requestID) {
		return fmt.Errorf("invalid vault probe request id %q", requestID)
	}
	resp.Schema = VaultProbeRespSchema
	resp.RequestID = requestID
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if len(data) > VaultProbeMaxBytes {
		return ErrVaultProbeTooLarge
	}
	tmp := filepath.Join(runDir, vaultProbeHiddenPrefix+VaultProbeRespPrefix+requestID+vaultProbeTmpSuffix)
	return writeVaultProbeFile(tmp, vaultProbeRespPath(runDir, requestID), data)
}

// RemoveVaultProbeFiles removes every vault-probe-* and .vault-probe-* file
// left in runDir, so none is stranded in the archive.
func RemoveVaultProbeFiles(runDir string) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := strings.TrimPrefix(e.Name(), vaultProbeHiddenPrefix)
		if !e.IsDir() && strings.HasPrefix(name, vaultProbeAnyPrefix) {
			_ = os.Remove(filepath.Join(runDir, e.Name()))
		}
	}
}
