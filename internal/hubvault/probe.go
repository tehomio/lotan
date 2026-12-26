package hubvault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// VerdictPresent means the secret exists, all required keys (if checked)
	// are present and non-empty, and the reader (if checked) is allowed to read.
	VerdictPresent = "present"
	// VerdictMissing means the secret does not exist (or is deleted/destroyed)
	// or one or more required keys are missing/empty.
	VerdictMissing = "missing"
	// VerdictPolicyDenied means either the probe token was denied by Vault,
	// ACL/auth-role evaluation failed closed, or the reader lacks read access.
	VerdictPolicyDenied = "policy-denied"
	// VerdictReaderMissing means the requested reader auth role or ACL policy
	// does not exist in Vault (404).
	VerdictReaderMissing = "reader-missing"

	defaultVaultMount     = "kv"
	defaultVaultAuthMount = "kubernetes"
	maxVaultMountBytes    = 128
	maxVaultPathBytes     = 512
	maxVaultKeyNameBytes  = 128
)

// ErrUnsupportedKVVersion is returned when a Vault probe or seed targets a
// mount that is not a KV v2 secrets engine (for example KV v1).
var ErrUnsupportedKVVersion = errors.New("hubvault: vault mount is not a KV v2 secrets engine")

// errMountLookupForbidden is returned by requireKVv2Mount when Vault answers
// 403 on /v1/sys/internal/ui/mounts/<mount>/<subpath>. Probe maps this to a
// policy-denied/probe-token verdict while Seed wraps it as ErrVaultPolicyDenied.
var errMountLookupForbidden = errors.New("hubvault: vault sys/internal/ui/mounts: HTTP 403")

// ValidateVaultMount checks that mount is a valid Vault secrets or auth engine
// mount path: non-empty, <= 128 bytes, no leading/trailing '/', no '..' or
// empty segments, with each segment matching ^[A-Za-z0-9][A-Za-z0-9._-]*$.
func ValidateVaultMount(mount string) error {
	if mount == "" {
		return errors.New("hubvault: vault mount is empty")
	}
	if len(mount) > maxVaultMountBytes {
		return fmt.Errorf("hubvault: vault mount exceeds %d bytes", maxVaultMountBytes)
	}
	if strings.HasPrefix(mount, "/") || strings.HasSuffix(mount, "/") {
		return errors.New("hubvault: vault mount must not start or end with '/'")
	}
	if strings.Contains(mount, "//") {
		return errors.New("hubvault: vault mount has an empty segment")
	}
	for seg := range strings.SplitSeq(mount, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
			return fmt.Errorf("hubvault: invalid vault mount segment %q", seg)
		}
		for i := 0; i < len(seg); i++ {
			b := seg[i]
			isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
			if i == 0 {
				if !isAlphaNum {
					return fmt.Errorf("hubvault: vault mount segment %q must start with alphanumeric", seg)
				}
				continue
			}
			if !isAlphaNum && b != '.' && b != '_' && b != '-' {
				return fmt.Errorf("hubvault: vault mount segment %q contains invalid character %q", seg, b)
			}
		}
	}
	return nil
}

// validateSecretPath applies ValidateVaultPath (from rotate.go) plus the 512-byte
// cap required for KV-v2 secret paths.
func validateSecretPath(p string) error {
	if len(p) > maxVaultPathBytes {
		return fmt.Errorf("hubvault: vault path exceeds %d bytes", maxVaultPathBytes)
	}
	return ValidateVaultPath(p)
}

// ValidateVaultKeyName checks that k is a non-empty, <= 128-byte KV-v2 key name
// consisting solely of printable non-control characters.
func ValidateVaultKeyName(k string) error {
	if k == "" {
		return errors.New("hubvault: vault key name is empty")
	}
	if len(k) > maxVaultKeyNameBytes {
		return fmt.Errorf("hubvault: vault key name exceeds %d bytes", maxVaultKeyNameBytes)
	}
	for _, r := range k {
		if !unicode.IsPrint(r) || unicode.IsControl(r) {
			return errors.New("hubvault: vault key name must contain only printable non-control characters")
		}
	}
	return nil
}

// ValidateVaultPrefix checks that prefix has the form "<mount>/<subpath>/" with
// a valid mount, non-empty valid subpath segments, a trailing '/', and no
// wildcard characters ('*' or '+' segments).
func ValidateVaultPrefix(prefix string) error {
	if prefix == "" {
		return errors.New("hubvault: vault prefix is empty")
	}
	if strings.HasPrefix(prefix, "/") {
		return errors.New("hubvault: vault prefix must not start with '/'")
	}
	if !strings.HasSuffix(prefix, "/") {
		return errors.New("hubvault: vault prefix must end with '/'")
	}
	mount, rest, ok := strings.Cut(prefix, "/")
	if !ok || rest == "" {
		return errors.New("hubvault: vault prefix must have form <mount>/<subpath>/")
	}
	subpath := strings.TrimSuffix(rest, "/")
	if subpath == "" {
		return errors.New("hubvault: vault prefix must include a subpath after mount")
	}
	if err := ValidateVaultMount(mount); err != nil {
		return fmt.Errorf("hubvault: invalid prefix mount: %w", err)
	}
	if err := validateSecretPath(subpath); err != nil {
		return fmt.Errorf("hubvault: invalid prefix subpath: %w", err)
	}
	if strings.Contains(subpath, "*") {
		return errors.New("hubvault: vault prefix must not contain '*'")
	}
	for seg := range strings.SplitSeq(subpath, "/") {
		if seg == "+" {
			return errors.New("hubvault: vault prefix must not contain '+' wildcard segment")
		}
	}
	return nil
}

func escapeVaultPath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

// StatusResult summarizes Vault reachability, seal status, and server token
// metadata without exposing any raw token or accessor.
type StatusResult struct {
	Reachable      bool     `json:"reachable"`
	Initialized    bool     `json:"initialized"`
	Sealed         bool     `json:"sealed"`
	Version        string   `json:"version,omitempty"`
	TokenValid     bool     `json:"tokenValid"`
	TokenRenewable bool     `json:"tokenRenewable"`
	TokenTTLSecs   int      `json:"tokenTtlSeconds"`
	TokenPolicies  []string `json:"tokenPolicies,omitempty"`
	TokenExpireAt  string   `json:"tokenExpireTime,omitempty"`
}

// Status queries Vault's /v1/sys/health and /v1/auth/token/lookup-self
// endpoints and returns a non-secret status summary.
func (c *Client) Status(ctx context.Context) (StatusResult, error) {
	token, tokErr := c.serverToken()

	status, body, err := c.do(ctx, http.MethodGet, "/v1/sys/health?standbyok=true&perfstandbyok=true", nil, token)
	if err != nil {
		return StatusResult{Reachable: false}, err
	}
	switch status {
	case http.StatusOK,
		http.StatusTooManyRequests,
		472, // DR secondary active
		473, // performance standby
		http.StatusNotImplemented,
		http.StatusServiceUnavailable:
	default:
		return StatusResult{}, statusError("sys/health", status)
	}

	var health struct {
		Initialized bool   `json:"initialized"`
		Sealed      bool   `json:"sealed"`
		Version     string `json:"version"`
	}
	if json.Unmarshal(body, &health) != nil {
		return StatusResult{}, errors.New("hubvault: vault sys/health: malformed response")
	}

	res := StatusResult{
		Reachable:   true,
		Initialized: health.Initialized,
		Sealed:      health.Sealed,
		Version:     health.Version,
	}

	if tokErr != nil {
		return res, nil
	}

	lStatus, lBody, lErr := c.do(ctx, http.MethodGet, "/v1/auth/token/lookup-self", nil, token)
	if lErr != nil {
		return res, lErr
	}
	switch lStatus {
	case http.StatusOK:
		var lookup struct {
			Data *struct {
				Renewable  bool     `json:"renewable"`
				TTL        int      `json:"ttl"`
				Policies   []string `json:"policies"`
				ExpireTime string   `json:"expire_time"`
			} `json:"data"`
		}
		if json.Unmarshal(lBody, &lookup) != nil || lookup.Data == nil {
			return StatusResult{}, errors.New("hubvault: vault lookup-self: malformed response")
		}
		res.TokenValid = true
		res.TokenRenewable = lookup.Data.Renewable
		res.TokenTTLSecs = lookup.Data.TTL
		res.TokenPolicies = append([]string(nil), lookup.Data.Policies...)
		res.TokenExpireAt = lookup.Data.ExpireTime
	case http.StatusForbidden, http.StatusServiceUnavailable:
		res.TokenValid = false
	default:
		return StatusResult{}, statusError("lookup-self", lStatus)
	}
	return res, nil
}

// ProbeRequest specifies a Vault KV-v2 pre-flight diagnostic probe.
type ProbeRequest struct {
	SecretID        string        `json:"secretId,omitempty"`
	Mount           string        `json:"mount,omitempty"`
	Path            string        `json:"path,omitempty"`
	CheckKeys       bool          `json:"checkKeys,omitempty"`
	RequiredKeys    []string      `json:"requiredKeys,omitempty"`
	ReaderPolicy    string        `json:"readerPolicy,omitempty"`
	ReaderAuthRole  string        `json:"readerAuthRole,omitempty"`
	ReaderAuthMount string        `json:"readerAuthMount,omitempty"`
	OpPolicy        string        `json:"-"`
	OpTTL           time.Duration `json:"-"`
}

// ProbeResult is the non-secret diagnostic result of Client.Probe. It never
// carries any secret value, raw token, or accessor.
type ProbeResult struct {
	Verdict           string       `json:"verdict"`
	Mount             string       `json:"mount"`
	Path              string       `json:"path"`
	SecretExists      bool         `json:"secretExists"`
	CurrentVersion    int          `json:"currentVersion"`
	KeysChecked       bool         `json:"keysChecked"`
	KeysOK            bool         `json:"keysOk"`
	Keys              []string     `json:"keys,omitempty"`
	MissingKeys       []string     `json:"missingKeys,omitempty"`
	ReaderChecked     bool         `json:"readerChecked"`
	ReaderExists      bool         `json:"readerExists"`
	ReaderAllowed     bool         `json:"readerAllowed"`
	EvaluatedPolicies []string     `json:"evaluatedPolicies,omitempty"`
	MissingPolicies   []string     `json:"missingPolicies,omitempty"`
	DeniedActor       string       `json:"deniedActor,omitempty"`
	EvalError         string       `json:"evalError,omitempty"`
	Detail            string       `json:"detail,omitempty"`
	Source            SecretSource `json:"source,omitempty"`
	RevokeWarning     string       `json:"-"`
}

// Probe checks KV-v2 metadata, optional server-side key-name projection
// (discarding all values immediately), and optional reader auth-role and ACL
// policy read access, returning one canonical verdict.
func (c *Client) Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error) {
	mount := req.Mount
	if mount == "" {
		mount = defaultVaultMount
	}
	if err := ValidateVaultMount(mount); err != nil {
		return ProbeResult{}, err
	}
	if err := validateSecretPath(req.Path); err != nil {
		return ProbeResult{}, err
	}
	for _, k := range req.RequiredKeys {
		if err := ValidateVaultKeyName(k); err != nil {
			return ProbeResult{}, fmt.Errorf("hubvault: invalid required key %q: %w", k, err)
		}
	}
	authMount := req.ReaderAuthMount
	if req.ReaderAuthRole != "" {
		if authMount == "" {
			authMount = defaultVaultAuthMount
		}
		if err := ValidateVaultMount(authMount); err != nil {
			return ProbeResult{}, fmt.Errorf("hubvault: invalid reader auth mount: %w", err)
		}
		if err := validateSegment("reader auth role", req.ReaderAuthRole); err != nil {
			return ProbeResult{}, err
		}
	}
	readerPolicy := strings.ToLower(req.ReaderPolicy)
	if readerPolicy != "" {
		if err := validateSecretPath(readerPolicy); err != nil {
			return ProbeResult{}, fmt.Errorf("hubvault: invalid reader policy: %w", err)
		}
	}

	res := ProbeResult{
		Mount: mount,
		Path:  req.Path,
	}

	revokeWarn, err := c.withOpToken(ctx, req.OpPolicy, "probe", req.OpTTL, func(token string) error {
		probeTokenDenied := false
		if err := c.requireKVv2Mount(ctx, mount, "metadata/"+req.Path, token); err != nil {
			if !errors.Is(err, errMountLookupForbidden) {
				return err
			}
			probeTokenDenied = true
			res.DeniedActor = "probe-token"
			res.Detail = "probe token denied mount lookup"
		}

		// 1. KV-v2 metadata (always, unless probe token was already denied).
		if !probeTokenDenied {
			metaURL := "/v1/" + escapeVaultPath(mount) + "/metadata/" + escapeVaultPath(req.Path)
			status, body, err := c.doLarge(ctx, http.MethodGet, metaURL, nil, token)
			if err != nil {
				return err
			}
			switch status {
			case http.StatusOK:
				var meta struct {
					Data *struct {
						CurrentVersion int `json:"current_version"`
						Versions       map[string]struct {
							Destroyed    bool   `json:"destroyed"`
							DeletionTime string `json:"deletion_time"`
						} `json:"versions"`
					} `json:"data"`
				}
				if json.Unmarshal(body, &meta) != nil || meta.Data == nil {
					return errors.New("hubvault: vault kv metadata: malformed response")
				}
				res.CurrentVersion = meta.Data.CurrentVersion
				if meta.Data.CurrentVersion > 0 {
					v := meta.Data.Versions[strconv.Itoa(meta.Data.CurrentVersion)]
					deleted, err := isVersionDeleted(v.Destroyed, v.DeletionTime, c.now())
					if err != nil {
						return err
					}
					res.SecretExists = !deleted
				}
			case http.StatusNotFound:
				res.SecretExists = false
			case http.StatusForbidden:
				probeTokenDenied = true
				res.DeniedActor = "probe-token"
				res.Detail = "probe token denied metadata read"
			default:
				return statusError("kv/metadata", status)
			}
		}

		// 2. Optional server-side key-name projection (never retaining values).
		if !probeTokenDenied && res.SecretExists && (req.CheckKeys || len(req.RequiredKeys) > 0) {
			res.KeysChecked = true
			dataURL := "/v1/" + escapeVaultPath(mount) + "/data/" + escapeVaultPath(req.Path)
			dStatus, dBody, dErr := c.doLarge(ctx, http.MethodGet, dataURL, nil, token)
			if dErr != nil {
				return dErr
			}
			switch dStatus {
			case http.StatusOK:
				var kv struct {
					Data *struct {
						Data map[string]any `json:"data"`
					} `json:"data"`
				}
				if json.Unmarshal(dBody, &kv) != nil || kv.Data == nil {
					return errors.New("hubvault: vault kv data: malformed response")
				}
				keys := make([]string, 0, len(kv.Data.Data))
				for k := range kv.Data.Data {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				res.Keys = keys

				reqKeys := dedupeSortedStrings(req.RequiredKeys)
				for _, k := range reqKeys {
					v, ok := kv.Data.Data[k]
					if !ok || !isNonEmptySecretValue(v) {
						res.MissingKeys = append(res.MissingKeys, k)
					}
				}
				res.KeysOK = len(res.MissingKeys) == 0
				// Immediately drop all secret values from memory.
				clear(kv.Data.Data)
			case http.StatusNotFound:
				res.SecretExists = false
				res.KeysOK = false
			case http.StatusForbidden:
				probeTokenDenied = true
				res.DeniedActor = "probe-token"
				res.Detail = "probe token denied data read for key-name projection"
			default:
				return statusError("kv/data", dStatus)
			}
		}

		// 3. Optional reader auth-role and ACL policy evaluation.
		if !probeTokenDenied && (readerPolicy != "" || req.ReaderAuthRole != "") {
			res.ReaderChecked = true
			res.ReaderExists = true
			var (
				policySet          []string
				rolePolicyMismatch bool
			)

			if req.ReaderAuthRole != "" {
				roleURL := "/v1/auth/" + escapeVaultPath(authMount) + "/role/" + url.PathEscape(req.ReaderAuthRole)
				rStatus, rBody, rErr := c.doLarge(ctx, http.MethodGet, roleURL, nil, token)
				if rErr != nil {
					return rErr
				}
				switch rStatus {
				case http.StatusOK:
					var roleResp struct {
						Data map[string]json.RawMessage `json:"data"`
					}
					if json.Unmarshal(rBody, &roleResp) != nil || roleResp.Data == nil {
						return errors.New("hubvault: vault auth role: malformed response")
					}
					rawTokenPols, hasTokenPols := roleResp.Data["token_policies"]
					rawLegacyPols, hasLegacyPols := roleResp.Data["policies"]
					if !hasTokenPols && !hasLegacyPols {
						res.EvalError = "unsupported_auth_method"
						res.Detail = "auth role response has neither token_policies nor policies"
					} else {
						var combined []string
						if hasTokenPols && string(rawTokenPols) != "null" {
							var tp []string
							if err := json.Unmarshal(rawTokenPols, &tp); err != nil {
								res.EvalError = "unsupported_auth_method"
								res.Detail = "auth role token_policies is not a string list"
							} else {
								combined = append(combined, tp...)
							}
						}
						if res.EvalError == "" && hasLegacyPols && string(rawLegacyPols) != "null" {
							var lp []string
							if err := json.Unmarshal(rawLegacyPols, &lp); err != nil {
								res.EvalError = "unsupported_auth_method"
								res.Detail = "auth role policies is not a string list"
							} else {
								combined = append(combined, lp...)
							}
						}
						if res.EvalError == "" {
							for i, p := range combined {
								combined[i] = strings.ToLower(p)
							}
							policySet = dedupeSortedStrings(combined)
							if readerPolicy != "" && !slices.Contains(policySet, readerPolicy) {
								rolePolicyMismatch = true
								res.ReaderAllowed = false
								res.Detail = "auth role does not bind expected reader_policy"
							}
						}
					}
				case http.StatusNotFound:
					res.ReaderExists = false
					res.Detail = "reader auth role not found"
				case http.StatusForbidden:
					probeTokenDenied = true
					res.DeniedActor = "probe-token"
					res.Detail = "probe token denied auth role read"
				default:
					return statusError("auth/role", rStatus)
				}
			} else {
				policySet = []string{readerPolicy}
			}

			if !probeTokenDenied && res.ReaderExists && res.EvalError == "" && !rolePolicyMismatch {
				targetPath := mount + "/data/" + req.Path
				parsed := make([]*ACLPolicy, 0, len(policySet))
				for _, polName := range policySet {
					if polName == "root" {
						parsed = append(parsed, &ACLPolicy{
							Rules: []ACLRule{{Path: targetPath, Capabilities: []string{"root"}}},
						})
						res.EvaluatedPolicies = append(res.EvaluatedPolicies, "root")
						continue
					}
					if err := validateSecretPath(polName); err != nil {
						res.EvalError = "invalid_policy_name"
						res.ReaderAllowed = false
						res.Detail = "auth role returned invalid policy name"
						break
					}
					polURL := "/v1/sys/policies/acl/" + escapeVaultPath(polName)
					pStatus, pBody, pErr := c.doLarge(ctx, http.MethodGet, polURL, nil, token)
					if pErr != nil {
						return pErr
					}
					switch pStatus {
					case http.StatusOK:
						var polResp struct {
							Data *struct {
								Policy string `json:"policy"`
							} `json:"data"`
						}
						if json.Unmarshal(pBody, &polResp) != nil || polResp.Data == nil {
							return errors.New("hubvault: vault acl policy: malformed response")
						}
						ap, parseErr := ParseACLPolicy(polResp.Data.Policy)
						if parseErr != nil {
							res.EvalError = "policy_parse_error"
							res.Detail = "failed to parse reader ACL policy"
							break
						}
						parsed = append(parsed, ap)
						res.EvaluatedPolicies = append(res.EvaluatedPolicies, polName)
					case http.StatusNotFound:
						res.MissingPolicies = append(res.MissingPolicies, polName)
					case http.StatusForbidden:
						probeTokenDenied = true
						res.DeniedActor = "probe-token"
						res.Detail = "probe token denied ACL policy read"
					default:
						return statusError("sys/policies/acl", pStatus)
					}
					if probeTokenDenied || res.EvalError != "" {
						break
					}
				}

				if !probeTokenDenied && res.EvalError == "" {
					switch {
					case readerPolicy != "" && slices.Contains(res.MissingPolicies, readerPolicy):
						res.ReaderExists = false
						res.Detail = "reader ACL policy not found"
					case req.ReaderAuthRole != "" && len(policySet) > 0 && len(res.EvaluatedPolicies) == 0 && len(res.MissingPolicies) == len(policySet):
						res.ReaderExists = false
						res.Detail = "all policies bound to reader auth role are missing"
					default:
						_, allowed := EvaluatePolicies(parsed, targetPath)
						res.ReaderAllowed = allowed
						if !allowed {
							res.Detail = "reader policy does not allow read on target secret path"
						}
					}
				}
			}
		}

		// 4. Exact verdict precedence.
		switch {
		case probeTokenDenied:
			res.Verdict = VerdictPolicyDenied
			res.DeniedActor = "probe-token"
		case res.ReaderChecked && !res.ReaderExists:
			res.Verdict = VerdictReaderMissing
		case res.ReaderChecked && (res.EvalError != "" || !res.ReaderAllowed):
			res.Verdict = VerdictPolicyDenied
			res.DeniedActor = "reader"
		case !res.SecretExists:
			res.Verdict = VerdictMissing
		case res.KeysChecked && len(res.MissingKeys) > 0:
			res.Verdict = VerdictMissing
		default:
			res.Verdict = VerdictPresent
		}
		return nil
	})
	if err != nil {
		return ProbeResult{}, err
	}
	res.RevokeWarning = revokeWarn
	return res, nil
}

func isNonEmptySecretValue(v any) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return s != ""
	}
	return true
}

// isVersionDeleted reports whether a KV-v2 version is destroyed or past its
// deletion_time relative to now. A future deletion_time is live; an unparsable
// deletion_time fails closed with a zero-echo error.
func isVersionDeleted(destroyed bool, deletionTime string, now time.Time) (bool, error) {
	if destroyed {
		return true, nil
	}
	dt := strings.TrimSpace(deletionTime)
	if dt == "" {
		return false, nil
	}
	t, err := time.Parse(time.RFC3339Nano, dt)
	if err != nil {
		return false, errors.New("hubvault: vault kv metadata: invalid deletion_time")
	}
	return !t.After(now), nil
}

// requireKVv2Mount verifies via Vault's /v1/sys/internal/ui/mounts/<mount>/<subpath>
// endpoint that mount is a KV v2 secrets engine. HTTP 403 returns
// errMountLookupForbidden (which Probe maps to policy-denied/probe-token and
// Seed maps to ErrVaultPolicyDenied); other non-200 statuses fail closed with
// statusError; a 200 whose type != "kv", options["version"] != "2", or
// mismatched data.path returns ErrUnsupportedKVVersion.
func (c *Client) requireKVv2Mount(ctx context.Context, mount, subpath, token string) error {
	mountURL := "/v1/sys/internal/ui/mounts/" + escapeVaultPath(mount) + "/" + escapeVaultPath(subpath)
	status, body, err := c.do(ctx, http.MethodGet, mountURL, nil, token)
	if err != nil {
		return err
	}
	if status == http.StatusForbidden {
		return errMountLookupForbidden
	}
	if status != http.StatusOK {
		return statusError("sys/internal/ui/mounts", status)
	}
	var resp struct {
		Data *struct {
			Path    string            `json:"path"`
			Type    string            `json:"type"`
			Options map[string]string `json:"options"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Data == nil {
		return errors.New("hubvault: vault sys/internal/ui/mounts: malformed response")
	}
	if resp.Data.Path != "" && resp.Data.Path != mount+"/" {
		return ErrUnsupportedKVVersion
	}
	if resp.Data.Type != "kv" || resp.Data.Options["version"] != "2" {
		return ErrUnsupportedKVVersion
	}
	return nil
}
