package hubserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/security"
)

// maxVaultAuditTargetBytes bounds the Target recorded in vault audit rows.
const maxVaultAuditTargetBytes = 128

// Audit action names for Vault operations.
const (
	actionVaultStatus = "vault.status"
	actionVaultProbe  = "vault.probe"
	actionVaultSeed   = "vault.seed"
)

// VaultSecretSummary is the non-secret summary of a registered Vault secret
// entry visible to a repository.
type VaultSecretSummary struct {
	ID              string                `json:"id"`
	Source          hubvault.SecretSource `json:"source"`
	Mount           string                `json:"mount"`
	Path            string                `json:"path"`
	ReaderPolicy    string                `json:"readerPolicy,omitempty"`
	ReaderAuthRole  string                `json:"readerAuthRole,omitempty"`
	ReaderAuthMount string                `json:"readerAuthMount,omitempty"`
	RequiredKeys    []string              `json:"requiredKeys,omitempty"`
}

// VaultStatus is the non-secret response of GET /api/v1/repos/{repoId}/vault/status.
// It embeds hubvault.StatusResult so callers decoding StatusResult directly
// receive the top-level Vault health and token metadata fields alongside the
// repository's non-secret policy and registry summary.
type VaultStatus struct {
	hubvault.StatusResult
	DefaultMount     string               `json:"defaultMount,omitempty"`
	DefaultAuthMount string               `json:"defaultAuthMount,omitempty"`
	ProbePrefixes    []string             `json:"probePrefixes,omitempty"`
	SeedPrefixes     []string             `json:"seedPrefixes,omitempty"`
	Secrets          []VaultSecretSummary `json:"secrets,omitempty"`
}

// VaultService is the server-side Vault operations backend used by the Vault
// HTTP routes and the lease-fenced worker VaultProbe Connect handler. It is
// satisfied by a thin adapter over *hubvault.Client and *hubvault.PolicyResolver.
type VaultService interface {
	Status(ctx context.Context, repo hubstore.Repo) (VaultStatus, error)
	Probe(ctx context.Context, repo hubstore.Repo, req hubvault.ProbeRequest) (hubvault.ProbeResult, error)
	Seed(ctx context.Context, repo hubstore.Repo, req hubvault.SeedRequest) (hubvault.SeedResult, error)
}

// vaultSeedRequest accepts both the nested hubvault.SeedRequest shape (used by
// `lotan supervisor vault seed`) and flat generator fields (design §3.3).
// Decoded with DisallowUnknownFields so any attempted literal secret field is
// refused with 400 bad-request.
type vaultSeedRequest struct {
	SecretID        string                               `json:"secretId,omitempty"`
	Mount           string                               `json:"mount,omitempty"`
	Path            string                               `json:"path,omitempty"`
	Mode            string                               `json:"mode,omitempty"`
	Spec            *hubvault.SecretGeneratorSpec        `json:"spec,omitempty"`
	Generator       hubvault.GeneratorKind               `json:"generator,omitempty"`
	Encoding        string                               `json:"encoding,omitempty"`
	Length          int                                  `json:"length,omitempty"`
	BcryptCost      int                                  `json:"bcryptCost,omitempty"`
	Comment         string                               `json:"comment,omitempty"`
	PrivateKeyField string                               `json:"privateKeyField,omitempty"`
	PublicKeyField  string                               `json:"publicKeyField,omitempty"`
	ValueField      string                               `json:"valueField,omitempty"`
	PasswordField   string                               `json:"passwordField,omitempty"`
	HashField       string                               `json:"hashField,omitempty"`
	Keys            map[string]hubvault.KeyGeneratorSpec `json:"keys,omitempty"`
}

func (r vaultSeedRequest) toSeedRequest() (hubvault.SeedRequest, error) {
	hasFlat := r.Generator != "" || r.Encoding != "" || r.Length != 0 || r.BcryptCost != 0 ||
		r.Comment != "" || r.PrivateKeyField != "" || r.PublicKeyField != "" ||
		r.ValueField != "" || r.PasswordField != "" || r.HashField != "" || len(r.Keys) > 0
	if r.Spec != nil && hasFlat {
		return hubvault.SeedRequest{}, errors.New("cannot combine spec with top-level generator fields")
	}
	var spec hubvault.SecretGeneratorSpec
	if r.Spec != nil {
		spec = *r.Spec
	} else {
		spec = hubvault.SecretGeneratorSpec{
			Generator:       r.Generator,
			Encoding:        r.Encoding,
			Length:          r.Length,
			BcryptCost:      r.BcryptCost,
			Comment:         r.Comment,
			PrivateKeyField: r.PrivateKeyField,
			PublicKeyField:  r.PublicKeyField,
			ValueField:      r.ValueField,
			PasswordField:   r.PasswordField,
			HashField:       r.HashField,
			Keys:            r.Keys,
		}
	}
	return hubvault.SeedRequest{
		SecretID: strings.TrimSpace(r.SecretID),
		Mount:    strings.TrimSpace(r.Mount),
		Path:     strings.TrimSpace(r.Path),
		Mode:     strings.TrimSpace(r.Mode),
		Spec:     spec,
	}, nil
}

// handleVaultStatus serves GET /api/v1/repos/{repoId}/vault/status.
func (s *Server) handleVaultStatus(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionVaultStatus)
	if !ok {
		return
	}
	if s.opts.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "vault is not configured on this hub")
		return
	}
	st, err := s.opts.Vault.Status(r.Context(), repo)
	if err != nil {
		status, code := vaultErrorStatus(err)
		writeError(w, status, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// handleVaultProbe serves POST /api/v1/repos/{repoId}/vault/probe.
func (s *Server) handleVaultProbe(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionVaultProbe)
	if !ok {
		return
	}
	var req hubvault.ProbeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req = trimProbeRequest(req)
	if err := validateProbeRequestInputs(req); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	if s.opts.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "vault is not configured on this hub")
		return
	}
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionVaultProbe,
		Target: vaultTarget(req.SecretID, req.Mount, req.Path),
	}
	res, err := s.opts.Vault.Probe(r.Context(), repo, req)
	if err != nil {
		s.writeVaultError(w, r, ev, err)
		return
	}
	if res.RevokeWarning != "" {
		s.log.Warn("vault probe ephemeral token revoke failed", "repo", repo.HubRepoID, "target", vaultTarget(req.SecretID, res.Mount, res.Path))
	}
	ev.Target = vaultTarget(req.SecretID, res.Mount, res.Path)
	ev.Detail = vaultProbeAuditDetail(req.SecretID, res, nil)
	s.succeed(w, r, ev, http.StatusOK, res)
}

// handleVaultSeed serves POST /api/v1/repos/{repoId}/vault/seed.
func (s *Server) handleVaultSeed(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionVaultSeed)
	if !ok {
		return
	}
	var body vaultSeedRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	req, err := body.toSeedRequest()
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	if err := validateSeedRequestInputs(req); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	if s.opts.Vault == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "vault is not configured on this hub")
		return
	}
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionVaultSeed,
		Target: vaultTarget(req.SecretID, req.Mount, req.Path),
	}
	res, err := s.opts.Vault.Seed(r.Context(), repo, req)
	if err != nil {
		s.writeVaultError(w, r, ev, err)
		return
	}
	if res.RevokeWarning != "" {
		s.log.Warn("vault seed ephemeral token revoke failed", "repo", repo.HubRepoID, "target", vaultTarget(req.SecretID, res.Mount, res.Path))
	}
	ev.Target = vaultTarget(req.SecretID, res.Mount, res.Path)
	ev.Detail = vaultSeedAuditDetail(req.SecretID, res)
	status := http.StatusCreated
	if res.Noop {
		status = http.StatusOK
	}
	s.succeed(w, r, ev, status, res)
}

// handleWorkerVaultProbe processes a worker's lease-fenced VaultProbeRequest
// off the Connect receive loop. It verifies lease ownership, fencing token,
// live state, and expiry against the store, scopes the probe to the lease's
// repository, records a RoleWorker vault.probe audit row with zero secret
// values, and sends ConnectResponse_VaultProbeResult.
func (s *Server) handleWorkerVaultProbe(ctx context.Context, c *conn, req *hubpb.VaultProbeRequest) {
	reqID := req.GetRequestId()
	send := func(resp *hubpb.VaultProbeResponse) {
		resp.RequestId = reqID
		sctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
		defer cancel()
		if err := c.send(sctx, &hubpb.ConnectResponse{
			Body: &hubpb.ConnectResponse_VaultProbeResult{VaultProbeResult: resp},
		}); err != nil {
			s.log.Debug("worker vault probe response dropped", "client", c.clientID, "request_id", reqID, "err", err)
		}
	}

	if s.opts.Vault == nil {
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
			ErrorMessage: "vault is not configured on this hub",
		})
		return
	}
	if s.opts.Store == nil {
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
			ErrorMessage: "hub store is not configured",
		})
		return
	}

	auditCtx := context.WithValue(ctx, principalKey{}, Principal{Role: RoleWorker, Name: c.clientID})
	audit := func(ev AuditEvent) {
		if err := s.audit(auditCtx, ev); err != nil {
			s.log.Warn("worker vault probe audit failed", "client", c.clientID, "outcome", ev.Outcome, "err", err)
		}
	}

	leaseID := strings.TrimSpace(req.GetLeaseId())
	if leaseID == "" {
		audit(AuditEvent{
			Action: actionVaultProbe, Outcome: AuditDenied, Reason: "lease_id is required",
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_REFUSED,
			ErrorMessage: "lease_id is required",
		})
		return
	}

	lease, err := s.opts.Store.GetLease(ctx, leaseID)
	if errors.Is(err, hubstore.ErrLeaseNotFound) {
		audit(AuditEvent{
			Action: actionVaultProbe, Outcome: AuditDenied, Reason: "lease not found",
			Detail: map[string]any{"leaseId": safeAuditIdentifier(leaseID)},
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_REFUSED,
			ErrorMessage: "lease not found",
		})
		return
	}
	if err != nil {
		audit(AuditEvent{
			Action: actionVaultProbe, Outcome: AuditFailed, Reason: "lease lookup failed",
			Detail: map[string]any{"leaseId": safeAuditIdentifier(leaseID)},
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
			ErrorMessage: "lease lookup failed",
		})
		return
	}

	target := vaultTarget(strings.TrimSpace(req.GetSecretId()), strings.TrimSpace(req.GetMount()), strings.TrimSpace(req.GetPath()))
	leaseDetail := map[string]any{"leaseId": lease.LeaseID, "beadId": lease.BeadID}
	refuse := func(reason string) {
		audit(AuditEvent{
			Repo: lease.HubRepoID, Action: actionVaultProbe, Target: target,
			Outcome: AuditDenied, Reason: reason, Detail: leaseDetail,
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_REFUSED,
			ErrorMessage: reason,
		})
	}
	switch {
	case lease.WorkerClientID != c.clientID:
		refuse("lease is not owned by this worker")
		return
	case lease.FencingToken != req.GetFencingToken():
		refuse("stale fencing token")
		return
	case !isLiveLeaseState(lease.State):
		refuse(fmt.Sprintf("lease is not live (%s)", lease.State))
		return
	case s.auth.now().After(lease.ExpiresAt):
		refuse("lease is expired")
		return
	}

	repo, err := s.opts.Store.GetRepo(ctx, lease.HubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		refuse("lease repository not found")
		return
	}
	if err != nil {
		audit(AuditEvent{
			Repo: lease.HubRepoID, Action: actionVaultProbe, Target: target,
			Outcome: AuditFailed, Reason: "repository lookup failed", Detail: leaseDetail,
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
			ErrorMessage: "repository lookup failed",
		})
		return
	}

	probeReq := trimProbeRequest(hubvault.ProbeRequest{
		SecretID:        req.GetSecretId(),
		Mount:           req.GetMount(),
		Path:            req.GetPath(),
		CheckKeys:       req.GetCheckKeys(),
		RequiredKeys:    slices.Clone(req.GetRequiredKeys()),
		ReaderPolicy:    req.GetReaderPolicy(),
		ReaderAuthRole:  req.GetReaderAuthRole(),
		ReaderAuthMount: req.GetReaderAuthMount(),
	})
	if err := validateProbeRequestInputs(probeReq); err != nil {
		audit(AuditEvent{
			Repo: repo.HubRepoID, Action: actionVaultProbe, Target: target,
			Outcome: AuditDenied, Reason: err.Error(), Detail: leaseDetail,
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_INVALID,
			ErrorMessage: err.Error(),
		})
		return
	}

	res, err := s.opts.Vault.Probe(ctx, repo, probeReq)
	if err != nil {
		if errors.Is(err, hubvault.ErrPathNotAllowed) || errors.Is(err, hubvault.ErrHumanSecretDenied) {
			refuse(err.Error())
			return
		}
		if errors.Is(err, hubvault.ErrInvalidRequest) {
			audit(AuditEvent{
				Repo: repo.HubRepoID, Action: actionVaultProbe, Target: target,
				Outcome: AuditDenied, Reason: err.Error(), Detail: leaseDetail,
			})
			send(&hubpb.VaultProbeResponse{
				ErrorCode:    hubpb.ErrorCode_ERROR_CODE_INVALID,
				ErrorMessage: err.Error(),
			})
			return
		}
		if errors.Is(err, hubvault.ErrUnsupportedKVVersion) {
			audit(AuditEvent{
				Repo: repo.HubRepoID, Action: actionVaultProbe, Target: target,
				Outcome: AuditDenied, Reason: err.Error(), Detail: leaseDetail,
			})
			send(&hubpb.VaultProbeResponse{
				ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED,
				ErrorMessage: err.Error(),
			})
			return
		}
		audit(AuditEvent{
			Repo: repo.HubRepoID, Action: actionVaultProbe, Target: target,
			Outcome: AuditFailed, Reason: err.Error(), Detail: leaseDetail,
		})
		send(&hubpb.VaultProbeResponse{
			ErrorCode:    hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE,
			ErrorMessage: err.Error(),
		})
		return
	}

	if res.RevokeWarning != "" {
		s.log.Warn("worker vault probe ephemeral token revoke failed", "client", c.clientID, "repo", repo.HubRepoID, "target", vaultTarget(probeReq.SecretID, res.Mount, res.Path))
	}
	audit(AuditEvent{
		Repo:    repo.HubRepoID,
		Action:  actionVaultProbe,
		Target:  vaultTarget(probeReq.SecretID, res.Mount, res.Path),
		Outcome: AuditOK,
		Detail:  vaultProbeAuditDetail(probeReq.SecretID, res, leaseDetail),
	})

	var curVer int32
	if res.CurrentVersion > 0 && res.CurrentVersion <= math.MaxInt32 {
		curVer = int32(res.CurrentVersion)
	}
	send(&hubpb.VaultProbeResponse{
		Verdict:           res.Verdict,
		Mount:             res.Mount,
		Path:              res.Path,
		SecretExists:      res.SecretExists,
		CurrentVersion:    curVer,
		KeysChecked:       res.KeysChecked,
		Keys:              slices.Clone(res.Keys),
		MissingKeys:       slices.Clone(res.MissingKeys),
		ReaderChecked:     res.ReaderChecked,
		ReaderExists:      res.ReaderExists,
		ReaderAllowed:     res.ReaderAllowed,
		EvaluatedPolicies: slices.Clone(res.EvaluatedPolicies),
		MissingPolicies:   slices.Clone(res.MissingPolicies),
		EvalError:         res.EvalError,
		Detail:            res.Detail,
		Source:            string(res.Source),
	})
}

func isLiveLeaseState(st hubstore.LeaseState) bool {
	return st == hubstore.LeasePendingAck || st == hubstore.LeaseActive || st == hubstore.LeaseCompleting
}

func trimProbeRequest(req hubvault.ProbeRequest) hubvault.ProbeRequest {
	req.SecretID = strings.TrimSpace(req.SecretID)
	req.Mount = strings.TrimSpace(req.Mount)
	req.Path = strings.TrimSpace(req.Path)
	req.ReaderPolicy = strings.TrimSpace(req.ReaderPolicy)
	req.ReaderAuthRole = strings.TrimSpace(req.ReaderAuthRole)
	req.ReaderAuthMount = strings.TrimSpace(req.ReaderAuthMount)
	return req
}

func validateProbeRequestInputs(req hubvault.ProbeRequest) error {
	if req.SecretID == "" && req.Path == "" {
		return errors.New("secretId or path is required")
	}
	if req.Mount != "" {
		if err := hubvault.ValidateVaultMount(req.Mount); err != nil {
			return err
		}
	}
	if req.Path != "" {
		if err := hubvault.ValidateVaultPath(req.Path); err != nil {
			return err
		}
	}
	for _, k := range req.RequiredKeys {
		if err := hubvault.ValidateVaultKeyName(k); err != nil {
			return err
		}
	}
	if req.ReaderAuthMount != "" {
		if err := hubvault.ValidateVaultMount(req.ReaderAuthMount); err != nil {
			return err
		}
	}
	return nil
}

func validateSeedRequestInputs(req hubvault.SeedRequest) error {
	if req.SecretID == "" && req.Path == "" {
		return errors.New("secretId or path is required")
	}
	if req.Mount != "" {
		if err := hubvault.ValidateVaultMount(req.Mount); err != nil {
			return err
		}
	}
	if req.Path != "" {
		if err := hubvault.ValidateVaultPath(req.Path); err != nil {
			return err
		}
	}
	if _, err := hubvault.ValidateSeedMode(req.Mode); err != nil {
		return err
	}
	return nil
}

func vaultTarget(secretID, mount, secretPath string) string {
	var raw string
	switch {
	case secretID != "":
		raw = secretID
	case mount != "" && secretPath != "":
		raw = mount + "/" + secretPath
	default:
		raw = secretPath
	}
	return safeAuditIdentifier(raw)
}

func safeAuditIdentifier(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > maxVaultAuditTargetBytes {
		return redact.Placeholder
	}
	return security.SafeIdentifier(s, maxVaultAuditTargetBytes)
}

func vaultErrorStatus(err error) (status int, code string) {
	switch {
	case errors.Is(err, hubvault.ErrInvalidRequest):
		return http.StatusBadRequest, "bad-request"
	case errors.Is(err, hubvault.ErrHumanSecretDenied):
		return http.StatusForbidden, "human-secret-denied"
	case errors.Is(err, hubvault.ErrPathNotAllowed):
		return http.StatusForbidden, "path-not-allowed"
	case errors.Is(err, hubvault.ErrAddMissingKeysUnregistered):
		return http.StatusForbidden, "seed-mode-not-allowed"
	case errors.Is(err, hubvault.ErrVaultPolicyDenied):
		return http.StatusForbidden, "policy-denied"
	case errors.Is(err, hubvault.ErrAlreadyExists):
		return http.StatusConflict, "already-exists"
	case errors.Is(err, hubvault.ErrCASConflict):
		return http.StatusConflict, "cas-conflict"
	case errors.Is(err, hubvault.ErrPartialPairExists):
		return http.StatusConflict, "partial-pair-exists"
	case errors.Is(err, hubvault.ErrSecretDeleted):
		return http.StatusConflict, "secret-deleted"
	case errors.Is(err, hubvault.ErrUnsupportedKVVersion):
		return http.StatusUnprocessableEntity, "unsupported-kv-version"
	case errors.Is(err, hubvault.ErrReauth):
		return http.StatusServiceUnavailable, "unavailable"
	default:
		return http.StatusBadGateway, "vault-error"
	}
}

func (s *Server) writeVaultError(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	status, code := vaultErrorStatus(err)
	if status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusConflict || status == http.StatusUnprocessableEntity {
		s.deny(w, r, ev, status, code, err.Error())
		return
	}
	s.fail(w, r, ev, status, code, err.Error())
}

func vaultProbeAuditDetail(secretID string, res hubvault.ProbeResult, extra map[string]any) map[string]any {
	d := map[string]any{
		"verdict":        res.Verdict,
		"mount":          safeAuditIdentifier(res.Mount),
		"path":           safeAuditIdentifier(res.Path),
		"secretExists":   res.SecretExists,
		"currentVersion": res.CurrentVersion,
	}
	for k, v := range extra {
		d[k] = v
	}
	if secretID != "" {
		d["secretId"] = safeAuditIdentifier(secretID)
	}
	if res.Source != "" {
		d["source"] = res.Source
	}
	if res.KeysChecked {
		d["keysChecked"] = true
		d["keysOk"] = res.KeysOK
		if len(res.Keys) > 0 {
			d["keys"] = res.Keys
		}
		if len(res.MissingKeys) > 0 {
			d["missingKeys"] = res.MissingKeys
		}
	}
	if res.ReaderChecked {
		d["readerChecked"] = true
		d["readerExists"] = res.ReaderExists
		d["readerAllowed"] = res.ReaderAllowed
		if len(res.EvaluatedPolicies) > 0 {
			d["evaluatedPolicies"] = res.EvaluatedPolicies
		}
		if len(res.MissingPolicies) > 0 {
			d["missingPolicies"] = res.MissingPolicies
		}
	}
	if res.DeniedActor != "" {
		d["deniedActor"] = res.DeniedActor
	}
	if res.EvalError != "" {
		d["evalError"] = res.EvalError
	}
	return d
}

func vaultSeedAuditDetail(secretID string, res hubvault.SeedResult) map[string]any {
	d := map[string]any{
		"mount":   safeAuditIdentifier(res.Mount),
		"path":    safeAuditIdentifier(res.Path),
		"mode":    res.Mode,
		"version": res.Version,
		"noop":    res.Noop,
	}
	if secretID != "" {
		d["secretId"] = safeAuditIdentifier(secretID)
	}
	if res.PublicKey != "" {
		d["publicKey"] = res.PublicKey
	}
	if res.Fingerprint != "" {
		d["fingerprint"] = res.Fingerprint
	}
	if len(res.GeneratedKeys) > 0 {
		d["generatedKeys"] = res.GeneratedKeys
	}
	if len(res.ExistingKeys) > 0 {
		d["existingKeys"] = res.ExistingKeys
	}
	return d
}
