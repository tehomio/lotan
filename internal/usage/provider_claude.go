package usage

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"time"
)

// The Claude request and response shape is pi-multi-pass 1.14.0's
// anthropicQuotaChecker and parseAnthropicUsageSnapshot: an OAuth usage GET
// whose five_hour and seven_day objects carry utilization (a percentage) and
// resets_at (ISO-8601). Profile and model-scoped limits are not base windows.
const (
	claudeUsageURL  = "https://api.anthropic.com/api/oauth/usage"
	claudeOAuthBeta = "oauth-2025-04-20"
)

type claudeAdapter struct{}

func (claudeAdapter) provider() Provider { return Anthropic }

func (claudeAdapter) request(ctx context.Context, c credential) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.access)
	req.Header.Set("anthropic-beta", claudeOAuthBeta)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// parse maps a usage response observed at observed. A window whose
// utilization is not a number is absent, as in the stock parser; a present
// number outside 0..100, a reset that is not ISO-8601 or lies later than the
// window length after observed, and a response with no window are invalid.
func (claudeAdapter) parse(body []byte, observed time.Time) (Sample, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return Sample{}, errInvalidResponse
	}
	sample := Sample{ObservedAt: observed}
	for _, f := range []struct {
		key string
		dst *Window
		len time.Duration
	}{{"five_hour", &sample.FiveHour, FiveHour}, {"seven_day", &sample.SevenDay, SevenDay}} {
		win, present, err := claudeWindow(top[f.key], f.len, observed)
		if err != nil {
			return Sample{}, err
		}
		if present {
			*f.dst = win
		}
	}
	if !sample.FiveHour.Present && !sample.SevenDay.Present {
		return Sample{}, errInvalidResponse
	}
	return sample, nil
}

// claudeWindow maps one window object; present is false for a missing or null
// object and for a utilization that is not a number.
func claudeWindow(raw json.RawMessage, length time.Duration, observed time.Time) (win Window, present bool, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return Window{}, false, nil
	}
	var w struct {
		Utilization json.RawMessage `json:"utilization"`
		ResetsAt    json.RawMessage `json:"resets_at"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return Window{}, false, errInvalidResponse
	}
	pct, state := rawNumber(w.Utilization)
	if state == notNumber {
		return Window{}, false, nil
	}
	if state == badNumber || !validPercent(pct) {
		return Window{}, false, errInvalidResponse
	}
	win, err = buildWindow(pct, length, observed, func() (int64, bool, error) { return claudeReset(w.ResetsAt) })
	if err != nil {
		return Window{}, false, err
	}
	return win, true, nil
}

// claudeReset reads an ISO-8601 resets_at in Unix milliseconds; reported is
// false when it is missing or null.
func claudeReset(raw json.RawMessage) (ms int64, reported bool, err error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false, errInvalidResponse
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false, errInvalidResponse
	}
	return t.UnixMilli(), true, nil
}

// validPercent reports whether pct is a finite number in 0..100.
func validPercent(pct float64) bool {
	return !math.IsNaN(pct) && !math.IsInf(pct, 0) && pct >= 0 && pct <= 100
}

type numberState int

const (
	// notNumber is a missing value or any JSON value that is not a number.
	notNumber numberState = iota
	isNumber
	// badNumber is a number token that float64 cannot hold.
	badNumber
)

// rawNumber reads a JSON number token.
func rawNumber(raw json.RawMessage) (float64, numberState) {
	if len(raw) == 0 {
		return 0, notNumber
	}
	switch raw[0] {
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
	default:
		return 0, notNumber
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return 0, badNumber
	}
	return f, isNumber
}

// buildWindow assembles one present window. reset yields the provider's reset
// in Unix milliseconds, or reported=false when it is missing, which gives the
// nominal reset of observed plus length.
func buildWindow(pct float64, length time.Duration, observed time.Time, reset func() (ms int64, reported bool, err error)) (Window, error) {
	ms, reported, err := reset()
	if err != nil {
		return Window{}, err
	}
	w := Window{Utilization: pct, Present: true}
	limit := observed.UnixMilli() + length.Milliseconds()
	if !reported {
		w.ResetsAt, w.NominalReset = time.UnixMilli(limit).UTC(), true
		return w, nil
	}
	if ms <= 0 || ms > limit {
		return Window{}, errInvalidResponse
	}
	w.ResetsAt = time.UnixMilli(ms).UTC()
	return w, nil
}
