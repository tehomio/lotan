package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/net/websocket"

	"github.com/tehomio/lotan/internal/hubpb"
)

const maxTerminalDim = 1000

// wsFrame is one WebSocket message with its frame type.
type wsFrame struct {
	typ  byte
	data []byte
}

// frameCodec sends and receives whole messages keeping their frame type, so
// binary terminal bytes and text control messages can be told apart.
var frameCodec = websocket.Codec{
	Marshal: func(v any) ([]byte, byte, error) {
		f, _ := v.(wsFrame)
		return f.data, f.typ, nil
	},
	Unmarshal: func(data []byte, typ byte, v any) error {
		if f, ok := v.(*wsFrame); ok {
			f.typ, f.data = typ, data
		}
		return nil
	},
}

// wsControl is a text control message: from the browser
// {"type":"resize","cols":N,"rows":N}; to the browser
// {"type":"closed","reason":R,"exitCode":N} before the socket closes.
type wsControl struct {
	Type     string `json:"type"`
	Cols     uint32 `json:"cols,omitempty"`
	Rows     uint32 `json:"rows,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ExitCode int32  `json:"exitCode"`
}

func dimension(v string) (uint32, bool) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxTerminalDim {
		return 0, false
	}
	return uint32(n), true
}

func validDim(n uint32) bool { return n >= 1 && n <= maxTerminalDim }

// handleAttach relays a client terminal over a WebSocket:
// GET /api/v1/clients/{clientId}/terminals/attach?machine=&terminal=&cols=&rows=.
// The Origin is checked first (403 unless same-origin or in AllowedOrigins,
// with or without authentication; credentials were already checked by the
// /api/ guard), then the query is validated and the terminal attached before
// the upgrade, so errors are ordinary JSON responses and a refused browser
// never opens a terminal. Binary messages carry terminal bytes
// both ways; text messages carry resize (in) and closed (out) control.
func (s *Server) handleAttach(w http.ResponseWriter, r *http.Request) {
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "forbidden-origin", "terminal attach needs a same-origin Origin header (or one in --allowed-origins)")
		return
	}
	p, err := s.auth.httpPrincipal(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthenticated", ErrUnauthenticated.Error())
		return
	} else if p.Role != RoleAdmin {
		msg := errForbiddenWorker.Error()
		if p.Role == RoleSupervisor {
			msg = errForbiddenSupervisor.Error()
		}
		writeError(w, http.StatusForbidden, "forbidden", msg)
		return
	}
	q := r.URL.Query()
	cols, okCols := dimension(q.Get("cols"))
	rows, okRows := dimension(q.Get("rows"))
	if q.Get("machine") == "" || q.Get("terminal") == "" || !okCols || !okRows {
		writeError(w, http.StatusBadRequest, "bad-request", "machine and terminal are required; cols and rows must be integers in 1..1000")
		return
	}
	if r.ProtoMajor != 1 || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeError(w, http.StatusBadRequest, "bad-request", "terminal attach needs an HTTP/1.1 WebSocket upgrade")
		return
	}
	// The attached terminal is closed when the OIDC session that opened it
	// is revoked or expires (session_watch.go).
	session, stop := s.sessionBound(r.Context(), p)
	defer stop()
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.RelayTimeout)
	ts, err := s.svc.OpenTerminal(ctx, r.PathValue("clientId"), &hubpb.TerminalAttach{
		Machine:  q.Get("machine"),
		Terminal: q.Get("terminal"),
		Cols:     cols,
		Rows:     rows,
	})
	cancel()
	ev := AuditEvent{Action: actionTermAttach, Target: r.PathValue("clientId"), Outcome: AuditOK,
		Detail: map[string]any{"machine": q.Get("machine"), "terminal": q.Get("terminal")}}
	if err != nil {
		ev.Outcome, ev.Reason = AuditFailed, err.Error()
		s.auditTerminal(r, ev)
		writeErr(w, err)
		return
	}
	s.auditTerminal(r, ev)
	upgraded := false
	websocket.Server{Handshake: s.checkWSOrigin, Handler: func(ws *websocket.Conn) {
		upgraded = true
		pumpTerminal(session, ws, ts)
	}}.ServeHTTP(w, r)
	if !upgraded {
		ts.Close(ReasonBrowserClosed)
	}
}

// pumpTerminal relays until the terminal closes, the browser goes or
// session ends; an ended session closes the terminal with ReasonSessionEnded.
func pumpTerminal(session context.Context, ws *websocket.Conn, ts *TerminalStream) {
	ws.MaxPayloadBytes = maxBodyBytes
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			var f wsFrame
			if err := frameCodec.Receive(ws, &f); err != nil {
				ts.Close(ReasonBrowserClosed)
				return
			}
			switch f.typ {
			case websocket.BinaryFrame:
				if ts.Send(f.data) != nil {
					return
				}
			case websocket.TextFrame:
				var c wsControl
				if json.Unmarshal(f.data, &c) == nil && c.Type == "resize" {
					if validDim(c.Cols) && validDim(c.Rows) {
						_ = ts.Resize(c.Cols, c.Rows)
					}
				}
			}
		}
	}()
	defer func() {
		_ = ws.Close()
		<-readDone
	}()
	ended := session.Done()
	for {
		select {
		case <-ended:
			ended = nil
			ts.Close(ReasonSessionEnded) // Closed() then tells the browser why
		case b := <-ts.Recv():
			if frameCodec.Send(ws, wsFrame{typ: websocket.BinaryFrame, data: b}) != nil {
				ts.Close(ReasonBrowserClosed)
				return
			}
		case tc := <-ts.Closed():
		drain:
			for {
				select {
				case b := <-ts.Recv():
					if frameCodec.Send(ws, wsFrame{typ: websocket.BinaryFrame, data: b}) != nil {
						return
					}
				default:
					break drain
				}
			}
			msg, _ := json.Marshal(wsControl{Type: "closed", Reason: tc.GetReason(), ExitCode: tc.GetExitCode()})
			_ = frameCodec.Send(ws, wsFrame{typ: websocket.TextFrame, data: msg})
			return
		}
	}
}
