package usage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"
)

// The Codex request and response shape is pi-multi-pass 1.14.0's
// codexQuotaChecker, parseCodexUsageSnapshot and getCodexTokenMetadata: an
// OAuth usage GET to the ChatGPT backend, with the account id from the stored
// entry or the access token's claim as a request header, answered with
// rate_limit.primary_window and secondary_window classified by their length,
// not their slot. The stock checker lets CHATGPT_BASE_URL override the origin;
// this adapter does not.
const (
	codexUsageURL        = "https://chatgpt.com/backend-api/wham/usage"
	codexOpenAIAuthClaim = "https://api.openai.com/auth"
	codexFiveHourSeconds = int64(5 * 60 * 60)
	codexSevenDaySeconds = int64(7 * 24 * 60 * 60)
)

type codexAdapter struct{}

func (codexAdapter) provider() Provider { return Codex }

func (codexAdapter) request(ctx context.Context, c credential) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, codexUsageURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.access)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pi-multi-pass")
	account := c.accountID
	if account == "" {
		account = codexAccountClaim(c.access)
	}
	if account != "" {
		if !headerSafe(account) {
			return nil, errAuthUnreadable
		}
		req.Header.Set("chatgpt-account-id", account)
	}
	return req, nil
}

// parse maps a usage response observed at observed. Only windows of exactly
// five hours and seven days count; a window of another length is ignored. A
// known window without a numeric used_percent in 0..100, a reset that is not a
// positive epoch-seconds number or lies later than the window length after
// observed, two windows of one length, and a response with no known window are
// invalid.
func (codexAdapter) parse(body []byte, observed time.Time) (Sample, error) {
	var top struct {
		RateLimit *struct {
			Primary   json.RawMessage `json:"primary_window"`
			Secondary json.RawMessage `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal(body, &top); err != nil || top.RateLimit == nil {
		return Sample{}, errInvalidResponse
	}
	sample := Sample{ObservedAt: observed}
	for _, raw := range []json.RawMessage{top.RateLimit.Primary, top.RateLimit.Secondary} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		if err := sample.addCodexWindow(raw, observed); err != nil {
			return Sample{}, err
		}
	}
	if !sample.FiveHour.Present && !sample.SevenDay.Present {
		return Sample{}, errInvalidResponse
	}
	return sample, nil
}

// addCodexWindow classifies one window object by its length and stores it; a
// window of an unknown or non-integral length is ignored.
func (s *Sample) addCodexWindow(raw json.RawMessage, observed time.Time) error {
	var w struct {
		UsedPercent json.RawMessage `json:"used_percent"`
		Seconds     json.RawMessage `json:"limit_window_seconds"`
		ResetAt     json.RawMessage `json:"reset_at"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return errInvalidResponse
	}
	secs, state := rawNumber(w.Seconds)
	if state != isNumber {
		return nil
	}
	dst, length := s.codexSlot(secs)
	if dst == nil {
		return nil
	}
	if dst.Present {
		return errInvalidResponse
	}
	pct, state := rawNumber(w.UsedPercent)
	if state != isNumber || !validPercent(pct) {
		return errInvalidResponse
	}
	win, err := buildWindow(pct, length, observed, func() (int64, bool, error) { return codexReset(w.ResetAt) })
	if err != nil {
		return err
	}
	*dst = win
	return nil
}

// codexSlot is the window of s that a limit_window_seconds of secs names and
// its length; dst is nil for any other length.
func (s *Sample) codexSlot(secs float64) (dst *Window, length time.Duration) {
	switch int64(secs) {
	case codexFiveHourSeconds:
		dst, length = &s.FiveHour, FiveHour
	case codexSevenDaySeconds:
		dst, length = &s.SevenDay, SevenDay
	default:
		return nil, 0
	}
	if secs != math.Trunc(secs) {
		return nil, 0
	}
	return dst, length
}

// codexReset reads a reset_at in epoch seconds as Unix milliseconds; reported
// is false when it is missing or null.
func codexReset(raw json.RawMessage) (ms int64, reported bool, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, nil
	}
	at, state := rawNumber(raw)
	if state != isNumber || at <= 0 || at > maxSafeMillis/1000 {
		return 0, false, errInvalidResponse
	}
	return int64(math.Round(at * 1000)), true, nil
}

// codexAccountClaim reads the chatgpt_account_id claim from an access token's
// payload without verifying it, as the stock decodeJwtPayload does. It returns
// "" for any token it cannot read.
func codexAccountClaim(access string) string {
	parts := strings.Split(access, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	var auth struct {
		AccountID string `json:"chatgpt_account_id"`
	}
	if json.Unmarshal(claims[codexOpenAIAuthClaim], &auth) != nil {
		return ""
	}
	return auth.AccountID
}
