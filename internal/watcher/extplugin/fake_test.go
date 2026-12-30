package extplugin_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/extplugin"
)

type fakeExtHTTPServer struct {
	server         *httptest.Server
	expectedBearer string
	returnUnknown  bool
	returnOversize bool
	returnBadVer   bool
}

func newFakeExtHTTPServer(t *testing.T, bearer string) *fakeExtHTTPServer {
	t.Helper()
	f := &fakeExtHTTPServer{expectedBearer: bearer}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.expectedBearer != "" && r.Header.Get("Authorization") != "Bearer "+f.expectedBearer {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized " + f.expectedBearer))
			return
		}
		if f.returnOversize {
			_, _ = w.Write([]byte(strings.Repeat("x", watcher.MaxEvidenceBytes+100)))
			return
		}
		if f.returnUnknown {
			_, _ = w.Write([]byte(`{"schema":"lotan.watcher.plugin.resp/v1","unknown_field":true}`))
			return
		}
		if f.returnBadVer {
			_, _ = w.Write([]byte(`{"schema":"wrong/v99","status":"ok"}`))
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req extplugin.PluginRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Schema != extplugin.RequestSchema {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		capSeg := strings.TrimPrefix(r.URL.Path, "/v1/lotan-watcher/")
		resp := extplugin.PluginResponse{
			Schema:  extplugin.ResponseSchema,
			Status:  watcher.StatusOK,
			Summary: "handled " + capSeg,
		}
		switch capSeg {
		case extplugin.CapChangeQuery:
			resp.Changes = []watcher.ChangeRecord{{
				Kind:      "argocd.sync",
				Name:      "media-app",
				Revision:  "rev-42",
				Summary:   "synced rev-42",
				Timestamp: time.Date(2026, 12, 25, 17, 50, 0, 0, time.UTC),
			}}
		case extplugin.CapLogQuery:
			resp.Entries = []watcher.LogEntry{{Line: "external log line"}}
		case extplugin.CapMetricQuery:
			resp.Samples = []watcher.MetricSample{{Value: 42.5}}
		case extplugin.CapSilence:
			resp.Silenced = true
			resp.SilenceReason = "maintenance window"
		case extplugin.CapRemediatePreCheck, extplugin.CapRemediateExecute, extplugin.CapRemediatePostVerify:
			resp.Passed = true
		case extplugin.CapNotify:
			resp.Delivered = true
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.server.Close)
	return f
}

type fakeMCPCaller struct {
	response string
	lastTool string
	lastArgs map[string]any
}

func (f *fakeMCPCaller) CallTool(_ context.Context, _, tool string, args map[string]any) (string, error) {
	f.lastTool = tool
	f.lastArgs = args
	return f.response, nil
}
