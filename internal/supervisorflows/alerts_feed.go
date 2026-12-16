// Package supervisorflows holds the supervisor's deterministic flows: Go code
// that does the routine work of a supervisor tick without an LLM wake.
//
// The alert feed client for the generic lotan.supervisor.alerts.feed/v1
// contract lives in alerts_feed.go.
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
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// AlertsFeedSchema is the only feed schema version this client accepts.
const AlertsFeedSchema = "lotan.supervisor.alerts.feed/v1"

const (
	// alertsFeedTimeout bounds one HTTP poll and one command run.
	alertsFeedTimeout = 15 * time.Second
	// alertsFeedBodyCap bounds the response body and command stdout.
	alertsFeedBodyCap = 4 << 20
	// alertsFeedLimit is the message limit requested from an HTTP feed.
	alertsFeedLimit = 200
)

// AlertsFeed is one poll's normalized result.
type AlertsFeed struct {
	// Cursor is the opaque watermark to pass as since on the next poll.
	Cursor   string
	Channels []AlertsFeedChannel
	Messages []AlertsFeedMessage
}

// AlertsFeedChannel is one channel the feed names.
type AlertsFeedChannel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AlertsFeedMessage is one alert message. Fingerprint is the optional stable
// dedup key; Title, Body and URL are untrusted text.
type AlertsFeedMessage struct {
	ID          string `json:"id"`
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Timestamp   string `json:"timestamp"`
	Fingerprint string `json:"fingerprint"`
	Severity    string `json:"severity"`
	State       string `json:"state"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	URL         string `json:"url"`
}

// alertsFeedWire is the JSON document both transports return.
type alertsFeedWire struct {
	Schema   string              `json:"schema"`
	Cursor   string              `json:"cursor"`
	Channels []AlertsFeedChannel `json:"channels"`
	Messages []AlertsFeedMessage `json:"messages"`
}

// PollAlertsFeed polls one [supervisor.alerts.sources.<name>] feed from since
// (empty on the first poll) over its configured transport. The "http"
// transport reads CredentialEnv at poll time; the token is never logged,
// persisted or included in a returned error. The "command" transport runs
// Command argv directly, without a shell, with LOTAN_ALERTS_SINCE set.
// Any other transport is an error.
func PollAlertsFeed(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
	switch src.Transport {
	case "http":
		return pollHTTPFeed(ctx, src, since)
	case "command":
		return pollCommandFeed(ctx, src, since)
	default:
		return AlertsFeed{}, fmt.Errorf("alerts feed: transport %q is not an HTTP or command feed", src.Transport)
	}
}

func pollHTTPFeed(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
	u, err := url.Parse(src.Endpoint)
	if err != nil {
		return AlertsFeed{}, errors.New("alerts feed: endpoint is not a valid URL")
	}
	q := u.Query()
	q.Set("since", since)
	q.Set("limit", strconv.Itoa(alertsFeedLimit))
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(ctx, alertsFeedTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return AlertsFeed{}, errors.New("alerts feed: building request failed")
	}
	req.Header.Set("Accept", "application/json")
	if src.CredentialEnv != "" {
		if token := os.Getenv(src.CredentialEnv); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return AlertsFeed{}, pollFailure(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return AlertsFeed{}, fmt.Errorf("alerts feed: HTTP %d", resp.StatusCode)
	}
	body, err := readCapped(resp.Body)
	if err != nil {
		return AlertsFeed{}, err
	}
	return decodeAlertsFeed(body)
}

func pollCommandFeed(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
	if len(src.Command) == 0 {
		return AlertsFeed{}, errors.New("alerts feed: command transport has no command")
	}
	ctx, cancel := context.WithTimeout(ctx, alertsFeedTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, src.Command[0], src.Command[1:]...)
	cmd.Env = append(os.Environ(), "LOTAN_ALERTS_SINCE="+since)
	// Bound how long Wait blocks on pipes held open by grandchildren.
	cmd.WaitDelay = 3 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return AlertsFeed{}, errors.New("alerts feed: command stdout unavailable")
	}
	if err := cmd.Start(); err != nil {
		return AlertsFeed{}, errors.New("alerts feed: command failed to start")
	}
	body, readErr := readCapped(stdout)
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return AlertsFeed{}, readErr
	}
	if waitErr != nil {
		return AlertsFeed{}, errors.New("alerts feed: command exited with an error")
	}
	return decodeAlertsFeed(body)
}

// readCapped reads at most the body cap and fails, rather than truncating,
// when the source holds more.
func readCapped(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, alertsFeedBodyCap+1))
	if err != nil {
		return nil, errors.New("alerts feed: reading response failed")
	}
	if len(body) > alertsFeedBodyCap {
		return nil, fmt.Errorf("alerts feed: response exceeds %d bytes", alertsFeedBodyCap)
	}
	return body, nil
}

// decodeAlertsFeed parses one feed document and refuses any other schema.
func decodeAlertsFeed(body []byte) (AlertsFeed, error) {
	var wire alertsFeedWire
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&wire); err != nil {
		return AlertsFeed{}, errors.New("alerts feed: response is not valid feed JSON")
	}
	if wire.Schema != AlertsFeedSchema {
		return AlertsFeed{}, fmt.Errorf("alerts feed: schema %q, want %q", wire.Schema, AlertsFeedSchema)
	}
	return AlertsFeed{Cursor: wire.Cursor, Channels: wire.Channels, Messages: wire.Messages}, nil
}

// pollFailure reports a transport error without the URL, which carries the
// endpoint and the cursor, and never a header value.
func pollFailure(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("alerts feed: request failed: %w", ue.Err)
	}
	return fmt.Errorf("alerts feed: request failed: %w", err)
}
