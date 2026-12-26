package hubvault

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeServerToken = "root-token-secret"

type fakeKVv2Entry struct {
	version      int
	data         map[string]any
	destroyed    bool
	deletionTime string
}

// fakeVault is an httptest Vault API fake supporting token brokering,
// /v1/sys/health, KV-v2 metadata/data (with CAS), ACL policies, and auth roles.
type fakeVault struct {
	*httptest.Server

	mu         sync.Mutex
	renewable  bool
	renews     int
	minted     []mintedToken
	revoked    map[string]bool
	namespaces []string
	createBody map[string]any

	// Extended knobs for Status, Probe, Seed, and ephemeral op-token tests.
	healthStatus     int
	healthBody       map[string]any
	lookupTTL        int
	lookupPolicies   []string
	lookupExpireTime string
	mintErrStatus    int
	revokeErrStatus  int
	allowOpTokens    bool
	seenOpTokens     []string
	denyPaths        map[string]bool
	denyMetadataOnly map[string]bool
	kv               map[string]*fakeKVv2Entry
	aclPolicies      map[string]string
	authRoles        map[string]map[string]any
	mountInfo        map[string]map[string]any
	mountsStatus     map[string]int
	rawHandlers      map[string]http.HandlerFunc
	casFailOnce      bool
	writes           int
	now              func() time.Time
}

type mintedToken struct{ token, accessor string }

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{
		renewable:        true,
		revoked:          map[string]bool{},
		denyPaths:        map[string]bool{},
		denyMetadataOnly: map[string]bool{},
		kv:               map[string]*fakeKVv2Entry{},
		aclPolicies:      map[string]string{},
		authRoles:        map[string]map[string]any{},
		mountInfo:        map[string]map[string]any{},
		mountsStatus:     map[string]int{},
		rawHandlers:      map[string]http.HandlerFunc{},
	}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeVault) isAuthorizedTokenLocked(tok string) bool {
	if tok == fakeServerToken {
		return true
	}
	if !v.allowOpTokens {
		return false
	}
	for _, m := range v.minted {
		if m.token == tok && !v.revoked[m.accessor] {
			return true
		}
	}
	return false
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.namespaces = append(v.namespaces, r.Header.Get("X-Vault-Namespace"))

	if h, ok := v.rawHandlers[r.URL.Path]; ok {
		h(w, r)
		return
	}

	// /v1/sys/health does not require auth in Vault.
	if r.URL.Path == "/v1/sys/health" {
		status := v.healthStatus
		if status == 0 {
			status = http.StatusOK
		}
		hb := v.healthBody
		if hb == nil {
			hb = map[string]any{"initialized": true, "sealed": false, "version": "1.17.0"}
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(hb)
		return
	}

	tok := r.Header.Get("X-Vault-Token")
	if !v.isAuthorizedTokenLocked(tok) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}

	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	switch r.URL.Path {
	case "/v1/auth/token/lookup-self":
		data := map[string]any{"renewable": v.renewable}
		if v.lookupTTL != 0 {
			data["ttl"] = v.lookupTTL
		}
		if len(v.lookupPolicies) > 0 {
			data["policies"] = v.lookupPolicies
		}
		if v.lookupExpireTime != "" {
			data["expire_time"] = v.lookupExpireTime
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		return
	case "/v1/auth/token/renew-self":
		v.renews++
		_, _ = w.Write([]byte(`{"auth":{"lease_duration":3600}}`))
		return
	case "/v1/auth/token/create":
		if tok != fakeServerToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		if v.mintErrStatus != 0 {
			w.WriteHeader(v.mintErrStatus)
			_, _ = w.Write([]byte(`{"errors":["mint denied"]}`))
			return
		}
		v.createBody = body
		n := len(v.minted) + 1
		m := mintedToken{token: fmt.Sprintf("hvs.lease-secret-%d", n), accessor: fmt.Sprintf("acc-%d", n)}
		v.minted = append(v.minted, m)
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{
			"client_token": m.token, "accessor": m.accessor, "lease_duration": 600, "renewable": false,
		}})
		return
	case "/v1/auth/token/revoke-accessor":
		if v.revokeErrStatus != 0 {
			w.WriteHeader(v.revokeErrStatus)
			_, _ = w.Write([]byte(`{"errors":["revoke failed"]}`))
			return
		}
		acc, _ := body["accessor"].(string)
		for _, m := range v.minted {
			if m.accessor == acc {
				v.revoked[acc] = true
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["1 error occurred:\n\t* invalid accessor\n\n"]}`))
		return
	}

	v.seenOpTokens = append(v.seenOpTokens, tok)
	if v.denyPaths[r.URL.Path] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}

	// Mount info: GET /v1/sys/internal/ui/mounts/<mount>/<subpath>
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sys/internal/ui/mounts/"); ok && r.Method == http.MethodGet {
		if v.denyPaths["/v1/"+rest] {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		mount := rest
		if m, _, cut := strings.Cut(rest, "/metadata/"); cut {
			mount = m
		} else if m, _, cut := strings.Cut(rest, "/data/"); cut {
			mount = m
		} else if m, _, cut := strings.Cut(rest, "/"); cut {
			mount = m
		}
		if st, ok := v.mountsStatus[mount]; ok {
			w.WriteHeader(st)
			_, _ = w.Write([]byte(`{"errors":["mount check error"]}`))
			return
		}
		if info, ok := v.mountInfo[mount]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": info})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"path":    mount + "/",
				"type":    "kv",
				"options": map[string]string{"version": "2"},
			},
		})
		return
	}

	// ACL policies: GET /v1/sys/policies/acl/<name>
	if polName, ok := strings.CutPrefix(r.URL.Path, "/v1/sys/policies/acl/"); ok && r.Method == http.MethodGet {
		raw, exists := v.aclPolicies[polName]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"name": polName, "policy": raw},
		})
		return
	}

	// Auth roles: GET /v1/auth/<auth_mount>/role/<role>
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/auth/"); ok && r.Method == http.MethodGet {
		if authMount, role, ok := strings.Cut(rest, "/role/"); ok {
			key := authMount + "/" + role
			roleData, exists := v.authRoles[key]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": roleData})
			return
		}
	}

	// KV-v2 metadata & data: /v1/<mount>/metadata/<path> and /v1/<mount>/data/<path>
	if rest, ok := strings.CutPrefix(r.URL.Path, "/v1/"); ok {
		if mount, secretPath, ok := strings.Cut(rest, "/metadata/"); ok && r.Method == http.MethodGet {
			if v.denyMetadataOnly[r.URL.Path] {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
				return
			}
			v.serveKVMetadataLocked(w, mount+"/"+secretPath)
			return
		}
		if mount, secretPath, ok := strings.Cut(rest, "/data/"); ok {
			v.serveKVDataLocked(w, r.Method, mount+"/"+secretPath, body)
			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
}

func (v *fakeVault) serveKVMetadataLocked(w http.ResponseWriter, coord string) {
	sec, ok := v.kv[coord]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	versions := map[string]any{
		strconv.Itoa(sec.version): map[string]any{
			"destroyed":     sec.destroyed,
			"deletion_time": sec.deletionTime,
		},
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"data": map[string]any{
			"current_version": sec.version,
			"versions":        versions,
		},
	})
}

func (v *fakeVault) serveKVDataLocked(w http.ResponseWriter, method, coord string, body map[string]any) {
	switch method {
	case http.MethodGet:
		sec, ok := v.kv[coord]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var data any = sec.data
		now := time.Now
		if v.now != nil {
			now = v.now
		}
		if sec.destroyed {
			data = nil
		} else if dt := strings.TrimSpace(sec.deletionTime); dt != "" {
			if t, err := time.Parse(time.RFC3339Nano, dt); err == nil && !t.After(now()) {
				data = nil
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data": data,
				"metadata": map[string]any{
					"version":       sec.version,
					"destroyed":     sec.destroyed,
					"deletion_time": sec.deletionTime,
				},
			},
		})
	case http.MethodPost:
		v.writes++
		curVer := 0
		if sec, ok := v.kv[coord]; ok {
			curVer = sec.version
		}
		if v.casFailOnce {
			v.casFailOnce = false
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
			return
		}
		if opts, ok := body["options"].(map[string]any); ok {
			if casRaw, ok := opts["cas"].(float64); ok {
				if int(casRaw) != curVer {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
					return
				}
			}
		}
		dataIn, _ := body["data"].(map[string]any)
		copied := make(map[string]any, len(dataIn))
		for k, val := range dataIn {
			copied[k] = val
		}
		newVer := curVer + 1
		v.kv[coord] = &fakeKVv2Entry{version: newVer, data: copied}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"version": newVer},
		})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (v *fakeVault) isRevoked(accessor string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.revoked[accessor]
}
