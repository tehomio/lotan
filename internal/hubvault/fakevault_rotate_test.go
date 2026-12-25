package hubvault

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeRotateVault is an httptest Vault with the lease, AppRole and KV v2
// endpoints the rotation primitives call.
type fakeRotateVault struct {
	*httptest.Server

	mu sync.Mutex
	// kv is the KV v2 store keyed by "<mount>/<path>"; versions start at 1.
	kv map[string]*fakeKVSecret
	// casMisses makes the next n KV writes fail as if another writer won.
	casMisses int
	// override forces a status for a request path (e.g. 500, 404).
	override map[string]int
	// casSeen records the options.cas of every KV write.
	casSeen   []int64
	methods   map[string]string
	leases    []string
	destroyed []string
	secretIDs int
	// kvRaw, when set, is served verbatim for every KV GET.
	kvRaw string
	// lastWrite is the data of the last KV write.
	lastWrite map[string]any
}

type fakeKVSecret struct {
	version int64
	data    map[string]any
	// deleted serves the latest version as soft-deleted: 404 with metadata.
	deleted bool
}

func newFakeRotateVault(t *testing.T) *fakeRotateVault {
	t.Helper()
	v := &fakeRotateVault{kv: map[string]*fakeKVSecret{}, override: map[string]int{}, methods: map[string]string{}}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeRotateVault) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.methods[r.URL.Path] = r.Method
	if r.Header.Get("X-Vault-Token") != fakeServerToken {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if st, ok := v.override[r.URL.Path]; ok {
		w.WriteHeader(st)
		_, _ = w.Write([]byte(`{"errors":["boom"]}`))
		return
	}
	var body struct {
		LeaseID  string         `json:"lease_id"`
		Accessor string         `json:"secret_id_accessor"`
		Data     map[string]any `json:"data"`
		Options  struct {
			Cas int64 `json:"cas"`
		} `json:"options"`
	}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	_ = dec.Decode(&body)
	p := r.URL.Path
	switch {
	case p == "/v1/sys/leases/revoke":
		v.leases = append(v.leases, body.LeaseID)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasSuffix(p, "/secret-id"):
		v.secretIDs++
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"secret_id": fmt.Sprintf("new-secret-id-%d", v.secretIDs), "secret_id_accessor": fmt.Sprintf("acc-%d", v.secretIDs),
		}})
	case strings.HasSuffix(p, "/secret-id-accessor/destroy"):
		v.destroyed = append(v.destroyed, body.Accessor)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(p, "/v1/") && strings.Contains(p, "/data/"):
		v.serveKV(w, r, strings.TrimPrefix(p, "/v1/"), body.Data, body.Options.Cas)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (v *fakeRotateVault) serveKV(w http.ResponseWriter, r *http.Request, key string, data map[string]any, cas int64) {
	mount, path, _ := strings.Cut(key, "/data/")
	s := v.kv[mount+"/"+path]
	if r.Method == http.MethodGet {
		if v.kvRaw != "" {
			_, _ = w.Write([]byte(v.kvRaw))
			return
		}
		if s == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if s.deleted {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": nil, "metadata": map[string]any{"version": s.version}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": s.data, "metadata": map[string]any{"version": s.version}}})
		return
	}
	v.casSeen = append(v.casSeen, cas)
	v.lastWrite = data
	var current int64
	if s != nil {
		current = s.version
	}
	if v.casMisses > 0 {
		v.casMisses--
		if s == nil {
			s = &fakeKVSecret{data: map[string]any{}}
			v.kv[mount+"/"+path] = s
		}
		s.version++ // the other writer
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
		return
	}
	if cas != current {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
		return
	}
	v.kv[mount+"/"+path] = &fakeKVSecret{version: current + 1, data: data}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": current + 1}})
}
