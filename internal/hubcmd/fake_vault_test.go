package hubcmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeVault is a loopback Vault token and KV-v2 API fake for hubcmd tests.
type fakeVault struct {
	srv *httptest.Server

	mu        sync.Mutex
	kvData    map[string]map[string]any
	kvVer     map[string]int
	kvDeleted map[string]bool
	written   []string
}

// writtenValues returns a snapshot of string values written through KV-v2.
func (v *fakeVault) writtenValues() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.written)
}

// newFakeVault starts an httptest server that answers health, token lookup,
// renew, create/revoke, and in-memory KV-v2 metadata/data endpoints.
func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{
		kvData:    map[string]map[string]any{},
		kvVer:     map[string]int{},
		kvDeleted: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sys/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"initialized":true,"sealed":false,"version":"1.18.0"}`)
	})
	mux.HandleFunc("GET /v1/auth/token/lookup-self", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"renewable":true,"ttl":3600,"policies":["lotan-broker"]}}`)
	})
	mux.HandleFunc("POST /v1/auth/token/renew-self", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"auth":{"lease_duration":3600,"renewable":true}}`)
	})
	mux.HandleFunc("POST /v1/auth/token/create", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"auth":{"client_token":"hvs.ephemeral-child","accessor":"acc-ephemeral"}}`)
	})
	mux.HandleFunc("POST /v1/auth/token/revoke-accessor", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/sys/internal/ui/mounts/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rest := strings.TrimPrefix(r.URL.Path, "/v1/sys/internal/ui/mounts/")
		mount := rest
		if m, _, ok := strings.Cut(rest, "/metadata/"); ok {
			mount = m
		} else if m, _, ok := strings.Cut(rest, "/data/"); ok {
			mount = m
		} else if m, _, ok := strings.Cut(rest, "/"); ok {
			mount = m
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"path":    mount + "/",
				"type":    "kv",
				"options": map[string]string{"version": "2"},
			},
		})
	})
	mux.HandleFunc("GET /v1/kv/metadata/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		key := strings.TrimPrefix(r.URL.Path, "/v1/kv/metadata/")
		v.mu.Lock()
		ver := v.kvVer[key]
		deleted := v.kvDeleted[key]
		v.mu.Unlock()
		if ver == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"current_version": ver,
				"versions": map[string]any{
					fmt.Sprintf("%d", ver): map[string]any{"destroyed": deleted, "deletion_time": ""},
				},
			},
		})
	})
	mux.HandleFunc("GET /v1/kv/data/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		key := strings.TrimPrefix(r.URL.Path, "/v1/kv/data/")
		v.mu.Lock()
		data, ok := v.kvData[key]
		ver := v.kvVer[key]
		deleted := v.kvDeleted[key]
		v.mu.Unlock()
		if deleted && ver > 0 {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"data":     nil,
					"metadata": map[string]any{"version": ver, "destroyed": true},
				},
			})
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"data":     data,
				"metadata": map[string]any{"version": ver},
			},
		})
	})
	mux.HandleFunc("POST /v1/kv/data/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		key := strings.TrimPrefix(r.URL.Path, "/v1/kv/data/")
		var req struct {
			Options struct {
				CAS *int `json:"cas"`
			} `json:"options"`
			Data map[string]any `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		v.mu.Lock()
		cur := v.kvVer[key]
		if req.Options.CAS != nil && *req.Options.CAS != cur {
			v.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"errors":["check-and-set parameter did not match the current version"]}`)
			return
		}
		v.kvVer[key] = cur + 1
		v.kvData[key] = req.Data
		for _, val := range req.Data {
			if s, ok := val.(string); ok {
				v.written = append(v.written, s)
			}
		}
		newVer := v.kvVer[key]
		v.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": newVer}})
	})
	v.srv = httptest.NewServer(mux)
	t.Cleanup(v.srv.Close)
	return v
}
