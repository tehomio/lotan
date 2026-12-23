package hubserver

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/hubpb"
)

const (
	defaultBenchLimit = 50
	maxBenchLimit     = 200
)

// handleBenchList relays a read-only listing of the client's benchmark
// snapshots and stored runs.
func (s *Server) handleBenchList(w http.ResponseWriter, r *http.Request) {
	limit := defaultBenchLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxBenchLimit {
			writeError(w, http.StatusBadRequest, "bad-request", "limit must be an integer in 1..200")
			return
		}
		limit = n
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_BenchList{
		BenchList: &hubpb.BenchListRequest{Limit: int32(limit)}, // bounded to 1..200 above
	}})
	if reply == nil {
		return
	}
	if res := reply.GetBenchList(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

// handleBenchRun relays a read of one benchmark run or snapshot.
func (s *Server) handleBenchRun(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	switch kind {
	case "", "run", "snapshot":
	default:
		writeError(w, http.StatusBadRequest, "bad-request", "kind must be run or snapshot")
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_BenchRun{
		BenchRun: &hubpb.BenchRunRequest{Id: r.PathValue("runId"), Kind: kind},
	}})
	if reply == nil {
		return
	}
	if res := reply.GetBenchRun(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

// handleBenchCompare relays a comparison of two benchmark runs or snapshots.
func (s *Server) handleBenchCompare(w http.ResponseWriter, r *http.Request) {
	base, head := r.URL.Query().Get("base"), r.URL.Query().Get("head")
	if base == "" || head == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "base and head are required")
		return
	}
	allowVersionMismatch := false
	switch strings.ToLower(r.URL.Query().Get("allow_version_mismatch")) {
	case "", "0", "false":
	case "1", "true":
		allowVersionMismatch = true
	default:
		writeError(w, http.StatusBadRequest, "bad-request", "allow_version_mismatch must be a boolean (0, 1, false, true)")
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_BenchCompare{
		BenchCompare: &hubpb.BenchCompareRequest{BaseId: base, HeadId: head, AllowVersionMismatch: allowVersionMismatch},
	}})
	if reply == nil {
		return
	}
	if res := reply.GetBenchCompare(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}
