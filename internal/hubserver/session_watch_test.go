package hubserver

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/tehomio/lotan/internal/hubpb"
)

// streamKeepAlive is the fast keepalive (and session re-check) of
// sessionStreamHub.
const streamKeepAlive = 5 * time.Millisecond

// sessionStreamHub is an OIDC hub whose sessions idle out after an hour and
// end four hours after sign-in, re-checked on a fast keepalive.
func sessionStreamHub(t *testing.T, opts Options) *oidcHub {
	t.Helper()
	opts.KeepAlive = streamKeepAlive
	return startOIDCHub(t, `[session]
idle_timeout = "1h"
absolute_timeout = "4h"
`, opts)
}

// openStream opens the event stream at path on host with hdr and returns
// its lines, unbuffered so none is queued ahead of the reader; the channel
// closes when the hub ends the stream.
func (h *oidcHub) openStream(host, path string, hdr map[string]string) <-chan string {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+path, http.NoBody)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		h.t.Fatalf("GET %s = %d, want 200", path, resp.StatusCode)
	}
	lines := make(chan string)
	go func() {
		defer close(lines)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	return lines
}

// keepsStreaming proves the stream is open now: it reads through whatever
// was already in flight and needs a keepalive that arrives at least ten
// keepalive periods later. A stream the hub already ended delivers its
// leftovers at once and then closes, which fails.
func keepsStreaming(t *testing.T, lines <-chan string, what string) {
	t.Helper()
	fresh := time.Now().Add(10 * streamKeepAlive)
	timeout := time.After(5 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("%s: the stream ended, want it open", what)
			}
			if l == ": keepalive" && time.Now().After(fresh) {
				return
			}
		case <-timeout:
			t.Fatalf("%s: no keepalive within 5s", what)
		}
	}
}

// streamEnds waits for the hub to end the stream.
func streamEnds(t *testing.T, lines <-chan string, what string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatalf("%s: the stream is still open after 5s", what)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human sessions expire and can be revoked
func TestOIDCSessionEventStreamEndsOnRevocationAndExpiry(t *testing.T) {
	h := sessionStreamHub(t, Options{})
	admin := map[string]string{"Authorization": "Bearer " + testToken}
	reads := func(cookie string) {
		t.Helper()
		if r, b := h.call(http.MethodGet, hostA, "/api/v1/clients", "", as(cookie, hostA)); r.StatusCode != http.StatusOK {
			t.Fatalf("read = %d %s, want 200", r.StatusCode, b)
		}
	}
	const events, supEvents = "/api/v1/events", "/api/v1/supervisors/sup-1/events"
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/supervisors/heartbeat", `{"supervisorId":"sup-1","host":"box"}`, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("supervisor heartbeat = %d %s", r.StatusCode, b)
	}
	bearer := h.openStream(hostA, events, admin)
	bearerSup := h.openStream(hostA, supEvents, admin)

	// Revoked through the API: the open streams end, not only the next request.
	revoked := h.session(hostA, viewer)
	stream := h.openStream(hostA, events, as(revoked, hostA))
	sup := h.openStream(hostA, supEvents, as(revoked, hostA))
	keepsStreaming(t, stream, "before revocation")
	keepsStreaming(t, sup, "the supervisor stream before revocation")
	if r, b := h.call(http.MethodPost, hostA, "/api/v1/sessions/revoke", `{"subject":"`+viewer.Subject+`"}`, admin); r.StatusCode != http.StatusOK {
		t.Fatalf("revoke = %d %s", r.StatusCode, b)
	}
	streamEnds(t, stream, "after revocation")
	streamEnds(t, sup, "the supervisor stream after revocation")
	keepsStreaming(t, bearerSup, "the admin token's supervisor stream")

	// Revoked in the store by another process (lotan-server session revoke).
	elsewhere := h.session(hostA, viewer)
	stream = h.openStream(hostA, events, as(elsewhere, hostA))
	keepsStreaming(t, stream, "before the out-of-process revocation")
	if _, err := h.st.RevokeSubjectSessions(context.Background(), viewer.Subject, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	streamEnds(t, stream, "after the out-of-process revocation")

	// An open stream is not a use: without requests the session idles out.
	idle := h.session(hostA, viewer)
	stream = h.openStream(hostA, events, as(idle, hostA))
	h.clock.advance(50 * time.Minute)
	keepsStreaming(t, stream, "within the idle time")
	h.clock.advance(11 * time.Minute)
	streamEnds(t, stream, "past the idle time")

	// A session in steady use still ends at its absolute time.
	busy := h.session(hostA, viewer)
	stream = h.openStream(hostA, events, as(busy, hostA))
	for range 4 {
		h.clock.advance(50 * time.Minute)
		reads(busy)
		keepsStreaming(t, stream, "in steady use")
	}
	h.clock.advance(50 * time.Minute)
	streamEnds(t, stream, "past the absolute time")

	keepsStreaming(t, bearer, "the admin token's stream")
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Human sessions expire and can be revoked
func TestOIDCSessionAttachedTerminalClosesOnRevocation(t *testing.T) {
	h := sessionStreamHub(t, Options{})
	hub, closeHub, err := dialAs(h.base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)
	fc := newFakeClient(t, h.srv, hub, registerRequest("repo"), func(req *hubpb.Request) *hubpb.Reply {
		if req.GetTerminalAttach() != nil {
			return &hubpb.Reply{Result: &hubpb.Reply_TerminalAttach{TerminalAttach: &hubpb.TerminalAttachResult{}}}
		}
		return nil
	})
	cookie := h.session(hostA, boss)
	cfg, err := websocket.NewConfig("ws://"+hostA+"/api/v1/clients/"+fc.id()+"/terminals/attach?machine=m&terminal=t&cols=80&rows=24", "http://"+hostA)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Header.Set("Cookie", cookie)
	conn, err := net.Dial("tcp", strings.TrimPrefix(h.base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ws, err := websocket.NewClient(cfg, conn)
	if err != nil {
		t.Fatalf("attach as an OIDC admin: %v", err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	// A socket the hub leaves open fails the test instead of hanging it.
	if err := ws.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	a := recv(t, fc.requests).GetTerminalAttach()

	// Revoked by another process: only the periodic re-check can notice.
	if _, err := h.st.RevokeSubjectSessions(context.Background(), boss.Subject, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	var closed string
	if err := websocket.Message.Receive(ws, &closed); err != nil || closed != `{"type":"closed","reason":"`+ReasonSessionEnded+`","exitCode":0}` {
		t.Fatalf("browser got %q, %v, want the session-ended close", closed, err)
	}
	if tc := recv(t, fc.closes); tc.GetStreamId() != a.GetStreamId() || tc.GetReason() != ReasonSessionEnded {
		t.Fatalf("client got close %v, want the attached terminal closed for the ended session", tc)
	}
	var more []byte
	if err := websocket.Message.Receive(ws, &more); err == nil {
		t.Fatalf("the socket stayed open after the session ended: got %q", more)
	}
}
