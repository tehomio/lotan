package hubcmd

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// fakeVault is a loopback Vault token API answering lookup-self and renew-self.
type fakeVault struct {
	srv *httptest.Server
}

// newFakeVault starts an httptest server that reports the caller's token as
// renewable and accepts renew-self requests.
func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/auth/token/lookup-self", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"renewable":true}}`))
	})
	mux.HandleFunc("POST /v1/auth/token/renew-self", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"auth":{"lease_duration":3600,"renewable":true}}`))
	})
	v := &fakeVault{srv: httptest.NewServer(mux)}
	t.Cleanup(v.srv.Close)
	return v
}
