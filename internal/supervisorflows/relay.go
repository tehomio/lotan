package supervisorflows

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/netutil"
)

// Errors an ActionRelay reports, so a flow can tell a loop that is too old or
// that refused the action from a transport failure.
var (
	// ErrRelayUnsupported: the target loop predates the action.
	ErrRelayUnsupported = errors.New("supervisorflows: relay action unsupported by the target loop")
	// ErrRelayRefused: the target loop's guardrails refused the action.
	ErrRelayRefused = errors.New("supervisorflows: relay action refused by the target loop")
	// ErrRelayNotFound: the client, run or bead is unknown.
	ErrRelayNotFound = errors.New("supervisorflows: relay target not found")
)

// ActionRelay performs the three supervisor actions on a lotan loop. clientID
// names the loop; a local relay ignores it. Reason is audit text of at most
// 256 bytes.
type ActionRelay interface {
	ClearExhausted(ctx context.Context, clientID, runID, reason string) error
	DrainAdd(ctx context.Context, clientID, beadID, reason string) error
	KillPane(ctx context.Context, clientID, runID, paneID, reason string) error
}

// LocalActions is what a same-process loop exposes; *hubclient.Actions
// satisfies the first two, and its KillPane needs a herdr-core client that an
// adapter supplies.
type LocalActions interface {
	ClearExhausted(run, reason string) error
	DrainAdd(bead, reason string) error
	KillPane(ctx context.Context, run, paneID, reason string) error
}

// LocalRelay is the ActionRelay for the loop on this host.
type LocalRelay struct{ Actions LocalActions }

// ClearExhausted implements ActionRelay.
func (l LocalRelay) ClearExhausted(_ context.Context, _, runID, reason string) error {
	return l.Actions.ClearExhausted(runID, reason)
}

// DrainAdd implements ActionRelay.
func (l LocalRelay) DrainAdd(_ context.Context, _, beadID, reason string) error {
	return l.Actions.DrainAdd(beadID, reason)
}

// KillPane implements ActionRelay.
func (l LocalRelay) KillPane(ctx context.Context, _, runID, paneID, reason string) error {
	return l.Actions.KillPane(ctx, runID, paneID, reason)
}

const (
	hubRelayTimeout  = 30 * time.Second
	hubRelayBodyCap  = 1 << 20
	hubRelayErrBytes = 256
	headerLotanActor = "X-Lotan-Actor"
)

// HubRelay is the ActionRelay that reaches remote loops through the Hub's
// POST /api/v1/clients/{clientId}/{clear-exhausted,drain-add,kill-pane}
// routes. No SSH is involved.
type HubRelay struct {
	// BaseURL is the Hub's HTTP origin, e.g. "http://127.0.0.1:8787".
	BaseURL string
	// Token returns the bearer token, asked on every call so a rotated token
	// is picked up; "" sends no credentials. It is never logged or placed in
	// an error.
	Token func() string
	// Actor is the optional X-Lotan-Actor hint sent on every request (e.g.
	// "supervisor/<id>"); empty omits the header.
	Actor string
	// HTTP defaults to a netutil client with a 30s timeout that never follows
	// a redirect, so the bearer token cannot travel to a redirect target.
	HTTP *http.Client
}

// ClearExhausted implements ActionRelay.
func (h HubRelay) ClearExhausted(ctx context.Context, clientID, runID, reason string) error {
	return h.post(ctx, clientID, "clear-exhausted", map[string]string{"runId": runID, "reason": reason})
}

// DrainAdd implements ActionRelay.
func (h HubRelay) DrainAdd(ctx context.Context, clientID, beadID, reason string) error {
	return h.post(ctx, clientID, "drain-add", map[string]string{"beadId": beadID, "reason": reason})
}

// KillPane implements ActionRelay.
func (h HubRelay) KillPane(ctx context.Context, clientID, runID, paneID, reason string) error {
	return h.post(ctx, clientID, "kill-pane", map[string]string{"runId": runID, "paneId": paneID, "reason": reason})
}

func (h HubRelay) post(ctx context.Context, clientID, action string, body map[string]string) error {
	if clientID == "" {
		return errors.New("supervisorflows: hub relay needs a client id")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	target := strings.TrimRight(h.BaseURL, "/") + "/api/v1/clients/" + url.PathEscape(clientID) + "/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return errors.New("supervisorflows: hub relay: building request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if h.Token != nil {
		if t := h.Token(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	if h.Actor != "" {
		req.Header.Set(headerLotanActor, h.Actor)
	}
	hc := h.HTTP
	if hc == nil {
		hc = netutil.NewHTTPClient(hubRelayTimeout, true)
	}
	resp, err := hc.Do(req)
	if err != nil {
		// The *url.Error text carries the URL, never the token.
		return fmt.Errorf("supervisorflows: hub relay %s: %w", action, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, hubRelayBodyCap))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &e)
	msg := Scrub(e.Message, hubRelayErrBytes)
	var base error
	switch {
	case resp.StatusCode == http.StatusNotImplemented, e.Error == "unsupported":
		base = ErrRelayUnsupported
	case resp.StatusCode == http.StatusConflict && e.Error == "refused":
		base = ErrRelayRefused
	case resp.StatusCode == http.StatusNotFound:
		base = ErrRelayNotFound
	default:
		return fmt.Errorf("supervisorflows: hub relay %s: HTTP %d %s: %s", action, resp.StatusCode, Scrub(e.Error, 64), msg)
	}
	return fmt.Errorf("%w: %s", base, msg)
}
